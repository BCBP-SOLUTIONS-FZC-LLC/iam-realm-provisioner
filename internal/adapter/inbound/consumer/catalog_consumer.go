package consumer

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/google/uuid"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/iam-realm-provisioner/internal/adapter/outbound/metrics"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/iam-realm-provisioner/internal/core/domain"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/iam-realm-provisioner/internal/core/port"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/platform-events/v2/pkg/events"
)

// roleHolderFetcher is the narrow O&M dependency the catalog consumer needs
// to list users who hold a given role.
type roleHolderFetcher interface {
	ListRoleHolders(ctx context.Context, tenantID, roleID uuid.UUID) ([]uuid.UUID, error)
}

// tenantLister is the narrow TenantRealmRepository dependency used to page
// through all live tenants when fanning out for platform-default roles.
type tenantLister interface {
	ListLiveRealms(ctx context.Context, afterTenantID uuid.UUID, limit int) ([]*domain.TenantRealm, error)
}

// cacheInvalidator is the optional cache-invalidation hook implemented by
// catalog.Client — called before the fan-out so the next GetRole call fetches
// the updated value from CAT-I3.
type cacheInvalidator interface {
	Invalidate(roleID uuid.UUID)
}

// catalogFanoutPageSize is the keyset-pagination page size used by
// syncAcrossAllTenants. A var (not const) so tests can override it.
var catalogFanoutPageSize = 100

// CatalogConsumer handles catalog-realm-q (§5.10, ADR-0009 Option C):
// RoleCatalogChanged -> MFA sync for all current holders of the changed role.
//
// Logic per change_type:
//   - created: no current holders — no-op.
//   - updated: fan out to all holders and call SyncRequiresMfa with the new
//     requires_mfa value. For tenant-scoped roles: one tenant only. For
//     platform-default roles (tenant_id = null): iterate all live tenants.
//   - retired: same fan-out as updated with requires_mfa=false — holders keep
//     requires-mfa if they still hold another qualifying role or dept level
//     (the residual check in SyncRequiresMfa handles this).
type CatalogConsumer struct {
	mfa     mfaSyncer
	holders roleHolderFetcher
	tenants tenantLister
	cache   cacheInvalidator // may be nil — cache invalidation is best-effort
	inbox   port.Inbox
	log     port.Logger
}

// NewCatalogConsumer constructs a CatalogConsumer for catalog-realm-q.
// cache may be nil; when non-nil its Invalidate is called before the fan-out
// so subsequent GetRole calls fetch the refreshed value.
func NewCatalogConsumer(
	mfa mfaSyncer,
	holders roleHolderFetcher,
	tenants tenantLister,
	cache cacheInvalidator,
	inbox port.Inbox,
	log port.Logger,
) *CatalogConsumer {
	return &CatalogConsumer{
		mfa:     mfa,
		holders: holders,
		tenants: tenants,
		cache:   cache,
		inbox:   inbox,
		log:     log,
	}
}

// Handle implements events.Handler.
func (c *CatalogConsumer) Handle(ctx context.Context, env events.Envelope[json.RawMessage]) error {
	if env.Type != domain.EventRoleCatalogChanged {
		if err := ackUnknown(ctx, c.inbox, c.log, domain.ConsumerCatalog, env); err != nil {
			return fmt.Errorf("catalog consumer: %w", err)
		}
		return nil
	}

	processed, err := skipDuplicate(ctx, c.inbox, domain.ConsumerCatalog, env.ID)
	if err != nil {
		return fmt.Errorf("catalog consumer: check processed_events: %w", err)
	}
	if processed {
		return nil
	}

	var p domain.RoleCatalogChangedPayload
	if err := json.Unmarshal(env.Payload, &p); err != nil {
		return fmt.Errorf("catalog consumer: decode %s: %w", env.Type, err)
	}

	// created: no holders yet — nothing to sync.
	if p.ChangeType == domain.RoleCatalogChangeCreated {
		return processOnce(ctx, c.inbox, domain.ConsumerCatalog, env, noLocalWrite)
	}

	// Invalidate cache so the next GetRole call returns the updated value.
	if c.cache != nil {
		c.cache.Invalidate(p.RoleID)
	}

	// For updated/retired: sync MFA for all current holders.
	// requires_mfa value: for updated, use event's value; for retired, false.
	grantMFA := p.RequiresMFA && p.ChangeType == domain.RoleCatalogChangeUpdated

	scope := "platform"
	if p.TenantID != nil {
		scope = "tenant"
	}

	var handleErr error
	if p.TenantID != nil {
		// Tenant-scoped role: one tenant only.
		handleErr = c.syncRoleHolders(ctx, *p.TenantID, p.RoleID, grantMFA)
	} else {
		// Platform-default role: fan out across all live tenants.
		handleErr = c.syncAcrossAllTenants(ctx, p.RoleID, grantMFA)
	}

	// Record the fan-out outcome (ADR-0009 Option C, Tier 3).
	if metrics.CatalogRoleSyncTotal != nil {
		result := "success"
		if handleErr != nil {
			result = "failure"
		}
		metrics.CatalogRoleSyncTotal.WithLabelValues(p.ChangeType, scope, result).Inc()
	}

	if handleErr != nil {
		return fmt.Errorf("catalog consumer: %s role %s: %w", p.ChangeType, p.RoleID, handleErr)
	}
	if err := processOnce(ctx, c.inbox, domain.ConsumerCatalog, env, noLocalWrite); err != nil {
		return fmt.Errorf("catalog consumer: %w", err)
	}
	return nil
}

// syncRoleHolders lists all holders of roleID in tenantID and calls
// SyncRequiresMfa(grant=grantMFA) for each.
func (c *CatalogConsumer) syncRoleHolders(ctx context.Context, tenantID, roleID uuid.UUID, grantMFA bool) error {
	userIDs, err := c.holders.ListRoleHolders(ctx, tenantID, roleID)
	if err != nil {
		return fmt.Errorf("list role holders (tenant %s): %w", tenantID, err)
	}
	for _, userID := range userIDs {
		if err := c.mfa.SyncRequiresMfa(withTenantGUC(ctx, tenantID), tenantID, userID, grantMFA); err != nil {
			return fmt.Errorf("sync mfa for user %s: %w", userID, err)
		}
	}
	return nil
}

// syncAcrossAllTenants pages through all live tenant realms and runs
// syncRoleHolders for each — used for platform-default role fan-out.
func (c *CatalogConsumer) syncAcrossAllTenants(ctx context.Context, roleID uuid.UUID, grantMFA bool) error {
	after := uuid.Nil
	for {
		page, err := c.tenants.ListLiveRealms(ctx, after, catalogFanoutPageSize)
		if err != nil {
			return fmt.Errorf("list live realms: %w", err)
		}
		for _, realm := range page {
			if err := c.syncRoleHolders(ctx, realm.TenantID, roleID, grantMFA); err != nil {
				return err
			}
			after = realm.TenantID
		}
		if len(page) < catalogFanoutPageSize {
			break
		}
	}
	return nil
}
