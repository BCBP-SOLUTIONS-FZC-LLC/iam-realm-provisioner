package consumer

import (
	"context"
	"errors"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/iam-realm-provisioner/internal/core/domain"
)

// ── stubs ─────────────────────────────────────────────────────────────────────

type stubRoleHolderFetcher struct {
	holders map[uuid.UUID][]uuid.UUID // roleID -> userIDs (for first tenant arg only)
	err     error
}

func (s *stubRoleHolderFetcher) ListRoleHolders(_ context.Context, _ uuid.UUID, roleID uuid.UUID) ([]uuid.UUID, error) {
	if s.err != nil {
		return nil, s.err
	}
	return s.holders[roleID], nil
}

type stubTenantLister struct {
	pages [][]uuid.UUID // each inner slice is one page of tenant IDs
	err   error
	calls int
}

func (s *stubTenantLister) ListLiveRealms(_ context.Context, _ uuid.UUID, limit int) ([]*domain.TenantRealm, error) {
	if s.err != nil {
		return nil, s.err
	}
	if s.calls >= len(s.pages) {
		return nil, nil
	}
	page := s.pages[s.calls]
	s.calls++
	out := make([]*domain.TenantRealm, len(page))
	for i, id := range page {
		out[i] = &domain.TenantRealm{TenantID: id}
	}
	return out, nil
}

type stubCacheInvalidator struct {
	invalidated []uuid.UUID
}

func (s *stubCacheInvalidator) Invalidate(roleID uuid.UUID) {
	s.invalidated = append(s.invalidated, roleID)
}

// newTestCatalog builds a CatalogConsumer wired with the provided stubs.
// cache must be passed as the cacheInvalidator interface (not a concrete
// pointer) so that nil is a true nil interface and the consumer's nil check
// works correctly.
func newTestCatalog(
	mfa *stubMfaSyncer,
	holders *stubRoleHolderFetcher,
	tenants *stubTenantLister,
	cache cacheInvalidator, // interface — nil here is a nil interface, not (*stubCacheInvalidator)(nil)
	dedup *stubDedup,
) *CatalogConsumer {
	return NewCatalogConsumer(mfa, holders, tenants, cache, newFakeTxRunner(nil, dedup), stubLogger{})
}

// ── created: no-op ────────────────────────────────────────────────────────────

func TestCatalogConsumer_Created_IsNoOp(t *testing.T) {
	mfa := &stubMfaSyncer{}
	dedup := newStubDedup()
	holders := &stubRoleHolderFetcher{holders: map[uuid.UUID][]uuid.UUID{}}
	c := newTestCatalog(mfa, holders, &stubTenantLister{}, nil, dedup)

	roleID := uuid.New()
	tenantID := uuid.New()
	env := envelope(t, domain.EventRoleCatalogChanged, domain.RoleCatalogChangedPayload{
		RoleID:      roleID,
		TenantID:    &tenantID,
		Name:        "custom-role",
		RequiresMFA: true,
		IsActive:    true,
		ChangeType:  domain.RoleCatalogChangeCreated,
	})

	require.NoError(t, c.Handle(context.Background(), env))
	assert.Empty(t, mfa.calls, "created change_type must not trigger any MFA sync")
	assert.Len(t, dedup.marked, 1, "even a no-op must be recorded in processed_events")
}

// ── updated: tenant-scoped role, requires_mfa = true ─────────────────────────

func TestCatalogConsumer_Updated_RequiresMFATrue_TenantScoped_AssignsMFAToHolders(t *testing.T) {
	roleID := uuid.New()
	tenantID := uuid.New()
	user1, user2 := uuid.New(), uuid.New()

	mfa := &stubMfaSyncer{}
	dedup := newStubDedup()
	holders := &stubRoleHolderFetcher{holders: map[uuid.UUID][]uuid.UUID{roleID: {user1, user2}}}
	cache := &stubCacheInvalidator{}
	c := newTestCatalog(mfa, holders, &stubTenantLister{}, cache, dedup)

	env := envelope(t, domain.EventRoleCatalogChanged, domain.RoleCatalogChangedPayload{
		RoleID:      roleID,
		TenantID:    &tenantID,
		RequiresMFA: true,
		IsActive:    true,
		ChangeType:  domain.RoleCatalogChangeUpdated,
	})

	require.NoError(t, c.Handle(context.Background(), env))

	require.Len(t, mfa.calls, 2, "both holders must be synced")
	for _, call := range mfa.calls {
		assert.True(t, call.grant, "requires_mfa=true must issue a grant")
		assert.Equal(t, tenantID, call.tenantID)
	}
	assert.Equal(t, []uuid.UUID{user1, user2}, []uuid.UUID{mfa.calls[0].userID, mfa.calls[1].userID})
	// Cache must be invalidated before the fan-out.
	assert.Equal(t, []uuid.UUID{roleID}, cache.invalidated)
}

// ── updated: tenant-scoped role, requires_mfa = false ────────────────────────

func TestCatalogConsumer_Updated_RequiresMFAFalse_TenantScoped_RevokesMFAFromHolders(t *testing.T) {
	roleID := uuid.New()
	tenantID := uuid.New()
	user1 := uuid.New()

	mfa := &stubMfaSyncer{}
	dedup := newStubDedup()
	holders := &stubRoleHolderFetcher{holders: map[uuid.UUID][]uuid.UUID{roleID: {user1}}}
	c := newTestCatalog(mfa, holders, &stubTenantLister{}, nil, dedup)

	env := envelope(t, domain.EventRoleCatalogChanged, domain.RoleCatalogChangedPayload{
		RoleID:      roleID,
		TenantID:    &tenantID,
		RequiresMFA: false,
		IsActive:    true,
		ChangeType:  domain.RoleCatalogChangeUpdated,
	})

	require.NoError(t, c.Handle(context.Background(), env))
	require.Len(t, mfa.calls, 1)
	assert.False(t, mfa.calls[0].grant, "requires_mfa=false must issue a revoke check")
	assert.Equal(t, user1, mfa.calls[0].userID)
}

// ── retired: treat as revoke for all holders ──────────────────────────────────

func TestCatalogConsumer_Retired_RevokeMFAFromAllHolders(t *testing.T) {
	roleID := uuid.New()
	tenantID := uuid.New()
	user1, user2 := uuid.New(), uuid.New()

	mfa := &stubMfaSyncer{}
	dedup := newStubDedup()
	holders := &stubRoleHolderFetcher{holders: map[uuid.UUID][]uuid.UUID{roleID: {user1, user2}}}
	cache := &stubCacheInvalidator{}
	c := newTestCatalog(mfa, holders, &stubTenantLister{}, cache, dedup)

	env := envelope(t, domain.EventRoleCatalogChanged, domain.RoleCatalogChangedPayload{
		RoleID:      roleID,
		TenantID:    &tenantID,
		RequiresMFA: true, // was true before retirement — but retired means grant=false
		IsActive:    false,
		ChangeType:  domain.RoleCatalogChangeRetired,
	})

	require.NoError(t, c.Handle(context.Background(), env))
	require.Len(t, mfa.calls, 2)
	for _, call := range mfa.calls {
		assert.False(t, call.grant, "retired role must trigger revoke check regardless of requires_mfa value")
	}
	assert.Equal(t, []uuid.UUID{roleID}, cache.invalidated)
}

// ── updated: platform-default role (tenant_id = null) → fan-out ──────────────

func TestCatalogConsumer_Updated_PlatformDefault_FansOutAcrossAllTenants(t *testing.T) {
	// Use page size = 2 so 2-tenant page is exactly full (not early-terminated).
	orig := catalogFanoutPageSize
	catalogFanoutPageSize = 2
	t.Cleanup(func() { catalogFanoutPageSize = orig })

	roleID := uuid.New()
	tenant1, tenant2 := uuid.New(), uuid.New()
	user1, user2 := uuid.New(), uuid.New()

	mfa := &stubMfaSyncer{}
	dedup := newStubDedup()
	realFetcher := &tenantAwareHolderFetcher{
		perTenant: map[uuid.UUID]uuid.UUID{tenant1: user1, tenant2: user2},
		roleID:    roleID,
	}

	// Page 1: exactly 2 tenants (== pageSize). Page 2: empty → loop exits.
	tenants := &stubTenantLister{
		pages: [][]uuid.UUID{{tenant1, tenant2}},
	}
	cache := &stubCacheInvalidator{}

	c := NewCatalogConsumer(mfa, realFetcher, tenants, cache, newFakeTxRunner(nil, dedup), stubLogger{})

	env := envelope(t, domain.EventRoleCatalogChanged, domain.RoleCatalogChangedPayload{
		RoleID:      roleID,
		TenantID:    nil, // platform-default
		RequiresMFA: true,
		IsActive:    true,
		ChangeType:  domain.RoleCatalogChangeUpdated,
	})

	require.NoError(t, c.Handle(context.Background(), env))
	require.Len(t, mfa.calls, 2, "one SyncRequiresMfa call per holder across all tenants")
	assert.True(t, mfa.calls[0].grant)
	assert.True(t, mfa.calls[1].grant)
	seenTenants := map[uuid.UUID]bool{mfa.calls[0].tenantID: true, mfa.calls[1].tenantID: true}
	assert.True(t, seenTenants[tenant1])
	assert.True(t, seenTenants[tenant2])
}

// tenantAwareHolderFetcher returns a different user for each tenant.
type tenantAwareHolderFetcher struct {
	perTenant map[uuid.UUID]uuid.UUID
	roleID    uuid.UUID
	err       error
}

func (f *tenantAwareHolderFetcher) ListRoleHolders(_ context.Context, tenantID, roleID uuid.UUID) ([]uuid.UUID, error) {
	if f.err != nil {
		return nil, f.err
	}
	if roleID != f.roleID {
		return nil, nil
	}
	if u, ok := f.perTenant[tenantID]; ok {
		return []uuid.UUID{u}, nil
	}
	return nil, nil
}

// ── platform-default: multi-page sweep ───────────────────────────────────────

func TestCatalogConsumer_PlatformDefault_MultiPage_AllTenantsVisited(t *testing.T) {
	// Override page size to 2 so a 2-tenant first page fills the page exactly
	// and the loop continues to page 2 with 1 remaining tenant.
	orig := catalogFanoutPageSize
	catalogFanoutPageSize = 2
	t.Cleanup(func() { catalogFanoutPageSize = orig })

	roleID := uuid.New()
	tenant1, tenant2, tenant3 := uuid.New(), uuid.New(), uuid.New()

	mfa := &stubMfaSyncer{}
	dedup := newStubDedup()
	fetcher := &tenantAwareHolderFetcher{
		perTenant: map[uuid.UUID]uuid.UUID{tenant1: uuid.New(), tenant2: uuid.New(), tenant3: uuid.New()},
		roleID:    roleID,
	}
	// Page 1 returns exactly 2 (== pageSize) → loop continues. Page 2 returns
	// 1 (< pageSize) → loop exits. Total: 3 tenants visited.
	tenants := &stubTenantLister{
		pages: [][]uuid.UUID{{tenant1, tenant2}, {tenant3}},
	}

	c := NewCatalogConsumer(mfa, fetcher, tenants, nil, newFakeTxRunner(nil, dedup), stubLogger{})

	env := envelope(t, domain.EventRoleCatalogChanged, domain.RoleCatalogChangedPayload{
		RoleID:      roleID,
		TenantID:    nil,
		RequiresMFA: true,
		IsActive:    true,
		ChangeType:  domain.RoleCatalogChangeUpdated,
	})

	require.NoError(t, c.Handle(context.Background(), env))
	assert.Len(t, mfa.calls, 3, "all 3 tenants across 2 pages must be visited")
}

// ── tenant with no holders: not an error ─────────────────────────────────────

func TestCatalogConsumer_Updated_NoHolders_IsNoOp(t *testing.T) {
	roleID := uuid.New()
	tenantID := uuid.New()

	mfa := &stubMfaSyncer{}
	dedup := newStubDedup()
	holders := &stubRoleHolderFetcher{holders: map[uuid.UUID][]uuid.UUID{}} // empty
	c := newTestCatalog(mfa, holders, &stubTenantLister{}, nil, dedup)

	env := envelope(t, domain.EventRoleCatalogChanged, domain.RoleCatalogChangedPayload{
		RoleID:      roleID,
		TenantID:    &tenantID,
		RequiresMFA: true,
		IsActive:    true,
		ChangeType:  domain.RoleCatalogChangeUpdated,
	})

	require.NoError(t, c.Handle(context.Background(), env))
	assert.Empty(t, mfa.calls)
	assert.Len(t, dedup.marked, 1)
}

// ── unknown event type → acked ────────────────────────────────────────────────

func TestCatalogConsumer_UnknownEventType_Acknowledged(t *testing.T) {
	mfa := &stubMfaSyncer{}
	dedup := newStubDedup()
	c := newTestCatalog(mfa, &stubRoleHolderFetcher{}, &stubTenantLister{}, nil, dedup)

	env := envelope(t, "DepartmentCatalogChanged", map[string]any{"id": "some-dept"})
	require.NoError(t, c.Handle(context.Background(), env))
	assert.Empty(t, mfa.calls)
	assert.Len(t, dedup.marked, 1, "unknown event must still be recorded in processed_events")
}

// ── duplicate delivery → no second fan-out ────────────────────────────────────

func TestCatalogConsumer_Duplicate_IsNoOp(t *testing.T) {
	roleID := uuid.New()
	tenantID := uuid.New()
	user1 := uuid.New()

	mfa := &stubMfaSyncer{}
	dedup := newStubDedup()
	holders := &stubRoleHolderFetcher{holders: map[uuid.UUID][]uuid.UUID{roleID: {user1}}}
	c := newTestCatalog(mfa, holders, &stubTenantLister{}, nil, dedup)

	env := envelope(t, domain.EventRoleCatalogChanged, domain.RoleCatalogChangedPayload{
		RoleID:      roleID,
		TenantID:    &tenantID,
		RequiresMFA: true,
		IsActive:    true,
		ChangeType:  domain.RoleCatalogChangeUpdated,
	})

	require.NoError(t, c.Handle(context.Background(), env))
	require.NoError(t, c.Handle(context.Background(), env)) // redelivery

	assert.Len(t, mfa.calls, 1, "a redelivered event must not re-execute the fan-out")
}

// ── ListRoleHolders error propagates and event is not marked processed ────────

func TestCatalogConsumer_ListRoleHolders_Error_Propagates(t *testing.T) {
	roleID := uuid.New()
	tenantID := uuid.New()

	mfa := &stubMfaSyncer{}
	dedup := newStubDedup()
	holders := &stubRoleHolderFetcher{err: errors.New("org membership down")}
	c := newTestCatalog(mfa, holders, &stubTenantLister{}, nil, dedup)

	env := envelope(t, domain.EventRoleCatalogChanged, domain.RoleCatalogChangedPayload{
		RoleID:      roleID,
		TenantID:    &tenantID,
		RequiresMFA: true,
		IsActive:    true,
		ChangeType:  domain.RoleCatalogChangeUpdated,
	})

	err := c.Handle(context.Background(), env)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "org membership down")
	assert.Empty(t, dedup.marked, "a failed event must not be recorded as processed")
}

// ── SyncRequiresMfa error propagates ─────────────────────────────────────────

func TestCatalogConsumer_SyncMfaError_Propagates(t *testing.T) {
	roleID := uuid.New()
	tenantID := uuid.New()
	user1 := uuid.New()

	mfa := &stubMfaSyncer{err: errors.New("keycloak unavailable")}
	dedup := newStubDedup()
	holders := &stubRoleHolderFetcher{holders: map[uuid.UUID][]uuid.UUID{roleID: {user1}}}
	c := newTestCatalog(mfa, holders, &stubTenantLister{}, nil, dedup)

	env := envelope(t, domain.EventRoleCatalogChanged, domain.RoleCatalogChangedPayload{
		RoleID:      roleID,
		TenantID:    &tenantID,
		RequiresMFA: true,
		IsActive:    true,
		ChangeType:  domain.RoleCatalogChangeUpdated,
	})

	err := c.Handle(context.Background(), env)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "keycloak unavailable")
	assert.Empty(t, dedup.marked)
}

// ── ListLiveRealms error propagates (platform-default) ───────────────────────

func TestCatalogConsumer_PlatformDefault_ListLiveRealmsError_Propagates(t *testing.T) {
	roleID := uuid.New()

	mfa := &stubMfaSyncer{}
	dedup := newStubDedup()
	holders := &stubRoleHolderFetcher{holders: map[uuid.UUID][]uuid.UUID{}}
	tenants := &stubTenantLister{err: errors.New("database unavailable")}
	c := newTestCatalog(mfa, holders, tenants, nil, dedup)

	env := envelope(t, domain.EventRoleCatalogChanged, domain.RoleCatalogChangedPayload{
		RoleID:      roleID,
		TenantID:    nil, // platform-default
		RequiresMFA: true,
		IsActive:    true,
		ChangeType:  domain.RoleCatalogChangeUpdated,
	})

	err := c.Handle(context.Background(), env)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "database unavailable")
	assert.Empty(t, dedup.marked)
}

// ── cache invalidated before the sync, not after ─────────────────────────────

func TestCatalogConsumer_CacheInvalidated_BeforeSync(t *testing.T) {
	roleID := uuid.New()
	tenantID := uuid.New()
	user1 := uuid.New()

	var invalidateSeenFirst bool
	mfa := &stubMfaSyncer{}
	cache := &stubCacheInvalidator{}

	// Instrument: record whether cache.Invalidate was called before mfa.SyncRequiresMfa.
	type event struct{ what string }
	var sequence []event
	instrCache := &instrumentedInvalidator{fn: func(id uuid.UUID) {
		sequence = append(sequence, event{"invalidate"})
	}}
	instrMfa := &instrumentedMfaSyncer{fn: func() {
		sequence = append(sequence, event{"sync"})
	}, delegate: mfa}
	_ = invalidateSeenFirst
	_ = cache

	dedup := newStubDedup()
	holders := &stubRoleHolderFetcher{holders: map[uuid.UUID][]uuid.UUID{roleID: {user1}}}
	c := NewCatalogConsumer(instrMfa, holders, &stubTenantLister{}, instrCache, newFakeTxRunner(nil, dedup), stubLogger{})

	env := envelope(t, domain.EventRoleCatalogChanged, domain.RoleCatalogChangedPayload{
		RoleID:      roleID,
		TenantID:    &tenantID,
		RequiresMFA: true,
		IsActive:    true,
		ChangeType:  domain.RoleCatalogChangeUpdated,
	})

	require.NoError(t, c.Handle(context.Background(), env))
	require.Len(t, sequence, 2)
	assert.Equal(t, "invalidate", sequence[0].what, "cache must be invalidated before the MFA sync")
	assert.Equal(t, "sync", sequence[1].what)
}

type instrumentedInvalidator struct{ fn func(uuid.UUID) }

func (i *instrumentedInvalidator) Invalidate(id uuid.UUID) { i.fn(id) }

type instrumentedMfaSyncer struct {
	fn       func()
	delegate *stubMfaSyncer
}

func (i *instrumentedMfaSyncer) SyncRequiresMfa(ctx context.Context, tenantID, userID uuid.UUID, grant bool) error {
	i.fn()
	return i.delegate.SyncRequiresMfa(ctx, tenantID, userID, grant)
}

// ── ackUnknown failure propagates ────────────────────────────────────────────

func TestCatalogConsumer_UnknownEventType_MarkProcessedFailurePropagates(t *testing.T) {
	mfa := &stubMfaSyncer{}
	dedup := newStubDedup()
	dedup.markProcessErr = errors.New("dedup write failed")
	c := newTestCatalog(mfa, &stubRoleHolderFetcher{}, &stubTenantLister{}, nil, dedup)

	env := envelope(t, "DepartmentCatalogChanged", map[string]any{"id": "dept"})
	err := c.Handle(context.Background(), env)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "catalog consumer")
}

// ── skipDuplicate error propagates ───────────────────────────────────────────

func TestCatalogConsumer_IsProcessedErrorPropagates(t *testing.T) {
	mfa := &stubMfaSyncer{}
	dedup := newStubDedup()
	dedup.isProcessedErr = errors.New("dedup store unreachable")
	c := newTestCatalog(mfa, &stubRoleHolderFetcher{}, &stubTenantLister{}, nil, dedup)

	roleID := uuid.New()
	tenantID := uuid.New()
	env := envelope(t, domain.EventRoleCatalogChanged, domain.RoleCatalogChangedPayload{
		RoleID: roleID, TenantID: &tenantID, RequiresMFA: true, IsActive: true,
		ChangeType: domain.RoleCatalogChangeUpdated,
	})
	err := c.Handle(context.Background(), env)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "check processed_events")
	assert.Empty(t, mfa.calls)
}

// ── processOnce failure propagates ───────────────────────────────────────────

func TestCatalogConsumer_ProcessOnceFails_ErrorPropagates(t *testing.T) {
	roleID := uuid.New()
	tenantID := uuid.New()

	mfa := &stubMfaSyncer{}
	dedup := newStubDedup()
	dedup.markProcessErr = errors.New("dedup write failed")
	holders := &stubRoleHolderFetcher{holders: map[uuid.UUID][]uuid.UUID{roleID: {}}}
	c := newTestCatalog(mfa, holders, &stubTenantLister{}, nil, dedup)

	env := envelope(t, domain.EventRoleCatalogChanged, domain.RoleCatalogChangedPayload{
		RoleID: roleID, TenantID: &tenantID, RequiresMFA: true, IsActive: true,
		ChangeType: domain.RoleCatalogChangeUpdated,
	})
	err := c.Handle(context.Background(), env)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "dedup write failed")
}

// ── malformed payload → decode error ─────────────────────────────────────────

func TestCatalogConsumer_MalformedPayload_DecodeError(t *testing.T) {
	mfa := &stubMfaSyncer{}
	dedup := newStubDedup()
	c := newTestCatalog(mfa, &stubRoleHolderFetcher{}, &stubTenantLister{}, nil, dedup)

	env := envelope(t, domain.EventRoleCatalogChanged, map[string]any{"role_id": "not-a-uuid"})
	err := c.Handle(context.Background(), env)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "decode RoleCatalogChanged")
	assert.Empty(t, mfa.calls)
	assert.Empty(t, dedup.marked, "a decode failure must not mark the event as processed")
}

// ── syncAcrossAllTenants: syncRoleHolders error mid-sweep propagates ──────────

func TestCatalogConsumer_PlatformDefault_SyncRoleHoldersError_Propagates(t *testing.T) {
	orig := catalogFanoutPageSize
	catalogFanoutPageSize = 2
	t.Cleanup(func() { catalogFanoutPageSize = orig })

	roleID := uuid.New()
	tenant1, tenant2 := uuid.New(), uuid.New()

	mfa := &stubMfaSyncer{err: errors.New("keycloak unavailable")}
	dedup := newStubDedup()
	fetcher := &tenantAwareHolderFetcher{
		perTenant: map[uuid.UUID]uuid.UUID{tenant1: uuid.New(), tenant2: uuid.New()},
		roleID:    roleID,
	}
	tenants := &stubTenantLister{pages: [][]uuid.UUID{{tenant1, tenant2}}}
	c := NewCatalogConsumer(mfa, fetcher, tenants, nil, newFakeTxRunner(nil, dedup), stubLogger{})

	env := envelope(t, domain.EventRoleCatalogChanged, domain.RoleCatalogChangedPayload{
		RoleID: roleID, TenantID: nil, RequiresMFA: true, IsActive: true,
		ChangeType: domain.RoleCatalogChangeUpdated,
	})

	err := c.Handle(context.Background(), env)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "keycloak unavailable")
	assert.Empty(t, dedup.marked)
}

// ── nil cache: no panic when no cache is wired ────────────────────────────────

func TestCatalogConsumer_NilCache_NoopInvalidate_NoPanic(t *testing.T) {
	roleID := uuid.New()
	tenantID := uuid.New()
	user1 := uuid.New()

	mfa := &stubMfaSyncer{}
	dedup := newStubDedup()
	holders := &stubRoleHolderFetcher{holders: map[uuid.UUID][]uuid.UUID{roleID: {user1}}}
	c := newTestCatalog(mfa, holders, &stubTenantLister{}, nil /* cache = nil */, dedup)

	env := envelope(t, domain.EventRoleCatalogChanged, domain.RoleCatalogChangedPayload{
		RoleID:      roleID,
		TenantID:    &tenantID,
		RequiresMFA: true,
		IsActive:    true,
		ChangeType:  domain.RoleCatalogChangeUpdated,
	})
	assert.NotPanics(t, func() {
		require.NoError(t, c.Handle(context.Background(), env))
	})
	require.Len(t, mfa.calls, 1)
}
