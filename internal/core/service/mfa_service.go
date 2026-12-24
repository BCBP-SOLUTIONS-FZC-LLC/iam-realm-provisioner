package service

import (
	"context"

	"github.com/google/uuid"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/iam-realm-provisioner/internal/adapter/outbound/metrics"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/iam-realm-provisioner/internal/core/domain"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/iam-realm-provisioner/internal/core/port"
)

// MfaService implements RP-9 (§8.6, HLD §8.2.6) and the membership-realm-q
// consumer's requires-mfa sync (SyncRequiresMfa, §8.6/RP-EVT-6).
type MfaService struct {
	realms  port.TenantRealmRepository
	kc      port.KeycloakAdmin
	orgMem  port.OrgMembershipClient
	catalog port.CatalogClient // nil until WithCatalogClient is called
	log     port.SlogStyleLogger
}

// NewMfaService wires MfaService's dependencies.
func NewMfaService(realms port.TenantRealmRepository, kc port.KeycloakAdmin, orgMem port.OrgMembershipClient) *MfaService {
	return &MfaService{realms: realms, kc: kc, orgMem: orgMem}
}

// WithCatalogClient enables ADR-0009 (Option C) dynamic MFA-rule evaluation:
// on the revoke path, SyncRequiresMfa checks each remaining role against the
// Catalog instead of the hardcoded domain.MFARequiringTenantRole set.
func (s *MfaService) WithCatalogClient(c port.CatalogClient) *MfaService {
	s.catalog = c
	return s
}

// WithLogger attaches a logger and returns s for chaining.
func (s *MfaService) WithLogger(log port.Logger) *MfaService {
	s.log = port.NewSlogStyleLogger(log)
	return s
}

// ResetMFA implements RP-9: resolves the realm from tenant_realms, removes
// every OTP/WebAuthn credential, and re-adds CONFIGURE_TOTP if the user
// still holds requires-mfa. Idempotent (absent-credential reset -> success,
// no error). Fail-closed — persists nothing locally, no reconciler.
func (s *MfaService) ResetMFA(ctx context.Context, tenantID, keycloakUserID uuid.UUID) error {
	row, err := s.realms.FindByTenantID(ctx, tenantID)
	if err != nil {
		metrics.MfaResetTotal.WithLabelValues("fail").Inc()
		return err
	}
	requiresMFA, err := s.kc.HasRequiresMFA(ctx, row.RealmName, keycloakUserID)
	if err != nil {
		metrics.MfaResetTotal.WithLabelValues("fail").Inc()
		return err
	}
	if err := s.kc.ResetMFA(ctx, row.RealmName, keycloakUserID, requiresMFA); err != nil {
		metrics.MfaResetTotal.WithLabelValues("fail").Inc()
		return err
	}
	metrics.MfaResetTotal.WithLabelValues("success").Inc()
	return nil
}

// SyncRequiresMfa implements the membership-realm-q consumer's core logic
// (§8.6, RP-EVT-6): a *reconcile*, not an apply-a-delta, so
// redelivery/out-of-order convergence is automatic.
//
//   - grant: assign-if-absent, unconditional (DepartmentMembershipGranted at
//     reviewer/approver, DepartmentMembershipLevelChanged elevating to
//     those levels, TenantRoleGranted).
//   - revoke: revoke-if-present, ONLY on TenantRoleRevoked, and only after
//     confirming (via O&M's I-8) the user holds no other MFA-requiring
//     role/level.
func (s *MfaService) SyncRequiresMfa(ctx context.Context, tenantID, userID uuid.UUID, grant bool) error {
	row, err := s.realms.FindByTenantID(ctx, tenantID)
	if err != nil {
		return err
	}
	if grant {
		if err := s.kc.AssignRequiresMFA(ctx, row.RealmName, userID); err != nil {
			return err
		}
		metrics.MfaRoleSyncTotal.WithLabelValues("assign").Inc()
		return nil
	}

	// Drop path: check whether the user still holds any MFA-requiring role or
	// department level before revoking — RP holds no membership state of its
	// own (§8.6). Under ADR-0009 (Option C), use ListMemberRoles + catalog for
	// the role check; fall back to HasResidualMFARequirement when catalog is
	// not wired (pre-Option-C environments).
	residual, err := s.hasResidualMFARequirement(ctx, tenantID, userID)
	if err != nil {
		return err
	}
	if residual {
		s.log.DebugContext(ctx, "sync_requires_mfa: residual MFA requirement found — not revoking", "tenant_id", tenantID, "user_id", userID)
		return nil
	}
	if err := s.kc.RevokeRequiresMFA(ctx, row.RealmName, userID); err != nil {
		return err
	}
	metrics.MfaRoleSyncTotal.WithLabelValues("revoke").Inc()
	return nil
}

// hasResidualMFARequirement checks whether userID still qualifies for
// requires-mfa after a role revoke. When catalog is set it uses
// ListMemberRoles + GetRole (ADR-0009 Option C); otherwise it falls back to
// HasResidualMFARequirement (hardcoded role set, RP-D35).
func (s *MfaService) hasResidualMFARequirement(ctx context.Context, tenantID, userID uuid.UUID) (bool, error) {
	if s.catalog == nil {
		return s.orgMem.HasResidualMFARequirement(ctx, tenantID, userID)
	}

	roleIDs, deptLevels, err := s.orgMem.ListMemberRoles(ctx, tenantID, userID)
	if err != nil {
		return false, err
	}

	// Dept levels are still checked hardcoded — the dept_role enum is
	// unchanged under Option C.
	for _, l := range deptLevels {
		if domain.MFARequiringDeptLevel(l) {
			return true, nil
		}
	}

	// Fail closed: if any catalog lookup fails, we cannot safely revoke.
	for _, rid := range roleIDs {
		role, err := s.catalog.GetRole(ctx, rid)
		if err != nil {
			return false, err
		}
		if role.RequiresMFA {
			return true, nil
		}
	}
	return false, nil
}
