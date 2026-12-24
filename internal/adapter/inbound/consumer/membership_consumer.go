package consumer

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/google/uuid"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/iam-realm-provisioner/internal/core/domain"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/iam-realm-provisioner/internal/core/port"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/platform-events/v2/pkg/events"
)

// mfaSyncer is the narrow service-layer dependency this consumer needs —
// kept as an interface so this package doesn't import internal/core/service.
type mfaSyncer interface {
	SyncRequiresMfa(ctx context.Context, tenantID, userID uuid.UUID, grant bool) error
}

// catalogRoleFetcher is the narrow catalog dependency — mirrors port.CatalogClient
// but kept local so this package does not import the catalog adapter directly.
type catalogRoleFetcher interface {
	GetRole(ctx context.Context, roleID uuid.UUID) (*port.CatalogRole, error)
}

// MembershipConsumer handles membership-realm-q (§7.1, §8.6, RP-EVT-6):
// DepartmentMembershipGranted, DepartmentMembershipLevelChanged,
// TenantRoleGranted, TenantRoleRevoked -> MfaService.SyncRequiresMfa.
//
// Under ADR-0009 (Option C), TenantRoleGranted and TenantRoleRevoked use a
// dynamic catalog lookup (requires_mfa flag on the role) instead of the
// hardcoded domain.MFARequiringTenantRole set. Dept level checks remain
// hardcoded (dept_role enum unchanged). When no catalog client is wired
// (pre-Option-C), the consumer falls back to the hardcoded check.
//
// Unlike TenantConsumer and BillingConsumer, this handler's only side effect
// is a Keycloak realm-role mutation — it writes nothing to Postgres. There
// is therefore no local write for the processed_events claim to be atomic
// with: the inbox claim commits on its own after the Keycloak call (never
// around it — §9.1 keeps Keycloak calls outside database transactions). A
// crash between the Keycloak call and the claim replays the handler, and
// SyncRequiresMfa is written as a reconcile (assign-if-absent /
// revoke-if-present, RP-EVT-6) precisely so replay is a no-op.
type MembershipConsumer struct {
	mfa     mfaSyncer
	catalog catalogRoleFetcher // nil until WithCatalogClient is called
	inbox   port.Inbox
	log     port.Logger
}

// NewMembershipConsumer constructs a MembershipConsumer for
// membership-realm-q.
func NewMembershipConsumer(mfa mfaSyncer, inbox port.Inbox, log port.Logger) *MembershipConsumer {
	return &MembershipConsumer{mfa: mfa, inbox: inbox, log: log}
}

// WithCatalogClient enables ADR-0009 (Option C) dynamic MFA-rule evaluation
// for TenantRoleGranted and TenantRoleRevoked events.
func (c *MembershipConsumer) WithCatalogClient(catalog catalogRoleFetcher) *MembershipConsumer {
	c.catalog = catalog
	return c
}

// roleRequiresMFA reports whether a role requires MFA. When a catalog client
// is wired and roleID is non-nil, it consults the catalog (ADR-0009 Option C).
// Otherwise it falls back to the hardcoded domain.MFARequiringTenantRole check
// using roleCode for backward compat. Fail closed: returns an error if the
// catalog is wired but unavailable.
func (c *MembershipConsumer) roleRequiresMFA(ctx context.Context, roleID uuid.UUID, roleCode string) (bool, error) {
	if c.catalog != nil && roleID != uuid.Nil {
		role, err := c.catalog.GetRole(ctx, roleID)
		if err != nil {
			return false, err
		}
		return role.RequiresMFA, nil
	}
	return domain.MFARequiringTenantRole(roleCode), nil
}

// Handle implements events.Handler.
func (c *MembershipConsumer) Handle(ctx context.Context, env events.Envelope[json.RawMessage]) error {
	switch env.Type {
	case domain.EventDepartmentMembershipGranted,
		domain.EventDepartmentMembershipLevelChanged,
		domain.EventTenantRoleGranted,
		domain.EventTenantRoleRevoked:
	default:
		if err := ackUnknown(ctx, c.inbox, c.log, domain.ConsumerMembership, env); err != nil {
			return fmt.Errorf("membership consumer: %w", err)
		}
		return nil
	}

	processed, err := skipDuplicate(ctx, c.inbox, domain.ConsumerMembership, env.ID)
	if err != nil {
		return fmt.Errorf("membership consumer: check processed_events: %w", err)
	}
	if processed {
		return nil
	}

	var handleErr error
	switch env.Type {
	case domain.EventDepartmentMembershipGranted:
		var p domain.DepartmentMembershipGrantedPayload
		if err := json.Unmarshal(env.Payload, &p); err != nil {
			return fmt.Errorf("membership consumer: decode %s: %w", env.Type, err)
		}
		if domain.MFARequiringDeptLevel(p.Level) {
			handleErr = c.mfa.SyncRequiresMfa(withTenantGUC(ctx, p.TenantID), p.TenantID, p.UserID, true)
		}
	case domain.EventDepartmentMembershipLevelChanged:
		var p domain.DepartmentMembershipLevelChangedPayload
		if err := json.Unmarshal(env.Payload, &p); err != nil {
			return fmt.Errorf("membership consumer: decode %s: %w", env.Type, err)
		}
		if domain.MFARequiringDeptLevel(p.NewLevel) {
			handleErr = c.mfa.SyncRequiresMfa(withTenantGUC(ctx, p.TenantID), p.TenantID, p.UserID, true)
		}
		// A de-elevation (approver -> preparator) is NOT a drop trigger
		// (§7.1: "the only drop trigger is TenantRoleRevoked") — no else
		// branch here by design.
	case domain.EventTenantRoleGranted:
		var p domain.TenantRoleGrantedPayload
		if err := json.Unmarshal(env.Payload, &p); err != nil {
			return fmt.Errorf("membership consumer: decode %s: %w", env.Type, err)
		}
		// Under ADR-0009 (Option C): use catalog when RoleID is set.
		// Fall back to hardcoded set for backward compat (pre-Option-C events
		// or environments without catalog wired).
		if requiresMFA, err := c.roleRequiresMFA(ctx, p.RoleID, p.RoleCode); err != nil {
			handleErr = fmt.Errorf("catalog lookup for TenantRoleGranted: %w", err)
		} else if requiresMFA {
			handleErr = c.mfa.SyncRequiresMfa(withTenantGUC(ctx, p.TenantID), p.TenantID, p.UserID, true)
		}
	case domain.EventTenantRoleRevoked:
		var p domain.TenantRoleRevokedPayload
		if err := json.Unmarshal(env.Payload, &p); err != nil {
			return fmt.Errorf("membership consumer: decode %s: %w", env.Type, err)
		}
		// Under ADR-0009: only trigger the residual check when the revoked role
		// actually required MFA — avoids a round trip to O&M for every revoke.
		if requiresMFA, err := c.roleRequiresMFA(ctx, p.RoleID, p.RoleCode); err != nil {
			handleErr = fmt.Errorf("catalog lookup for TenantRoleRevoked: %w", err)
		} else if requiresMFA {
			handleErr = c.mfa.SyncRequiresMfa(withTenantGUC(ctx, p.TenantID), p.TenantID, p.UserID, false)
		}
	}
	if handleErr != nil {
		return fmt.Errorf("membership consumer: %s: %w", env.Type, handleErr)
	}
	if err := processOnce(ctx, c.inbox, domain.ConsumerMembership, env, noLocalWrite); err != nil {
		return fmt.Errorf("membership consumer: %w", err)
	}
	return nil
}
