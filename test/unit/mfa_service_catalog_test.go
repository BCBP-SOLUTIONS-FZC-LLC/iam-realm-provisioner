package unit_test

// Tests for MfaService.SyncRequiresMfa revoke path under ADR-0009 Option C
// (catalog-based residual MFA check). These complement mfa_service_test.go.

import (
	"context"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/iam-realm-provisioner/internal/core/domain"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/iam-realm-provisioner/internal/core/port"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/iam-realm-provisioner/internal/core/service"
)

// mockCatalogClient is a simple in-memory mock for port.CatalogClient.
type mockCatalogClient struct {
	roles map[uuid.UUID]*port.CatalogRole
	err   error
}

func (m *mockCatalogClient) GetRole(_ context.Context, roleID uuid.UUID) (*port.CatalogRole, error) {
	if m.err != nil {
		return nil, m.err
	}
	r, ok := m.roles[roleID]
	if !ok {
		return nil, domain.NewError(domain.ErrCatalogRoleNotFound, "role not found")
	}
	return r, nil
}

// newMfaCatalogService wires an MfaService with a catalog client.
func newMfaCatalogService(catalog port.CatalogClient) (*service.MfaService, *mockKeycloakAdmin, *mockTenantRealmRepository, *mockOrgMembershipClient) {
	kc := &mockKeycloakAdmin{}
	realms := newMockTenantRealmRepository()
	orgMem := &mockOrgMembershipClient{}
	svc := service.NewMfaService(realms, kc, orgMem).WithCatalogClient(catalog)
	return svc, kc, realms, orgMem
}

// helper: set up a realm row and a default "revoke succeeds" Keycloak mock.
func setupRevokeScenario(t *testing.T, kc *mockKeycloakAdmin, realms *mockTenantRealmRepository) (tenantID, userID uuid.UUID) {
	t.Helper()
	tenantID, userID = uuid.New(), uuid.New()
	realms.rows[tenantID] = &domain.TenantRealm{TenantID: tenantID, RealmName: "tenant-x", Strategy: domain.RealmStrategyDedicated}
	kc.RevokeRequiresMFAFn = func(ctx context.Context, realmName string, uid uuid.UUID) error { return nil }
	return
}

// ── Revoke path: no remaining roles / no dept levels → revoke ─────────────────

func TestSyncRequiresMfa_Catalog_NoRemainingRoles_Revokes(t *testing.T) {
	cat := &mockCatalogClient{roles: map[uuid.UUID]*port.CatalogRole{}}
	svc, kc, realms, orgMem := newMfaCatalogService(cat)
	tenantID, userID := setupRevokeScenario(t, kc, realms)

	orgMem.ListMemberRolesFn = func(_ context.Context, _, _ uuid.UUID) ([]uuid.UUID, []string, error) {
		return nil, nil, nil // no remaining roles or dept levels
	}

	var revoked bool
	kc.RevokeRequiresMFAFn = func(_ context.Context, _ string, _ uuid.UUID) error { revoked = true; return nil }

	require.NoError(t, svc.SyncRequiresMfa(context.Background(), tenantID, userID, false))
	assert.True(t, revoked, "with no remaining MFA-qualifying roles or dept levels, MFA must be revoked")
}

// ── Revoke path: remaining role with requires_mfa = true → keep MFA ───────────

func TestSyncRequiresMfa_Catalog_RemainingRoleRequiresMFA_KeepsMFA(t *testing.T) {
	remainingRoleID := uuid.New()
	cat := &mockCatalogClient{roles: map[uuid.UUID]*port.CatalogRole{
		remainingRoleID: {ID: remainingRoleID, Name: "director", RequiresMFA: true, IsActive: true},
	}}
	svc, kc, realms, orgMem := newMfaCatalogService(cat)
	tenantID, userID := setupRevokeScenario(t, kc, realms)

	orgMem.ListMemberRolesFn = func(_ context.Context, _, _ uuid.UUID) ([]uuid.UUID, []string, error) {
		return []uuid.UUID{remainingRoleID}, nil, nil
	}
	kc.RevokeRequiresMFAFn = func(_ context.Context, _ string, _ uuid.UUID) error {
		t.Fatal("must not revoke when a remaining role still requires MFA")
		return nil
	}

	require.NoError(t, svc.SyncRequiresMfa(context.Background(), tenantID, userID, false))
}

// ── Revoke path: remaining role with requires_mfa = false → revoke ─────────────

func TestSyncRequiresMfa_Catalog_RemainingRoleNoMFA_Revokes(t *testing.T) {
	remainingRoleID := uuid.New()
	cat := &mockCatalogClient{roles: map[uuid.UUID]*port.CatalogRole{
		remainingRoleID: {ID: remainingRoleID, Name: "tender_admin", RequiresMFA: false, IsActive: true},
	}}
	svc, kc, realms, orgMem := newMfaCatalogService(cat)
	tenantID, userID := setupRevokeScenario(t, kc, realms)

	orgMem.ListMemberRolesFn = func(_ context.Context, _, _ uuid.UUID) ([]uuid.UUID, []string, error) {
		return []uuid.UUID{remainingRoleID}, nil, nil
	}

	var revoked bool
	kc.RevokeRequiresMFAFn = func(_ context.Context, _ string, _ uuid.UUID) error { revoked = true; return nil }

	require.NoError(t, svc.SyncRequiresMfa(context.Background(), tenantID, userID, false))
	assert.True(t, revoked, "remaining role with requires_mfa=false must not block revoke")
}

// ── Revoke path: multiple roles, only one requires MFA → keep ─────────────────

func TestSyncRequiresMfa_Catalog_MultipleRoles_OneRequiresMFA_KeepsMFA(t *testing.T) {
	roleNoMFA := uuid.New()
	roleMFA := uuid.New()
	cat := &mockCatalogClient{roles: map[uuid.UUID]*port.CatalogRole{
		roleNoMFA: {ID: roleNoMFA, RequiresMFA: false},
		roleMFA:   {ID: roleMFA, RequiresMFA: true},
	}}
	svc, kc, realms, orgMem := newMfaCatalogService(cat)
	tenantID, userID := setupRevokeScenario(t, kc, realms)

	orgMem.ListMemberRolesFn = func(_ context.Context, _, _ uuid.UUID) ([]uuid.UUID, []string, error) {
		return []uuid.UUID{roleNoMFA, roleMFA}, nil, nil
	}
	kc.RevokeRequiresMFAFn = func(_ context.Context, _ string, _ uuid.UUID) error {
		t.Fatal("must not revoke when at least one remaining role requires MFA")
		return nil
	}

	require.NoError(t, svc.SyncRequiresMfa(context.Background(), tenantID, userID, false))
}

// ── Revoke path: dept level = approver → keep MFA (hardcoded, unchanged) ──────

func TestSyncRequiresMfa_Catalog_DeptLevelApprover_KeepsMFA(t *testing.T) {
	cat := &mockCatalogClient{roles: map[uuid.UUID]*port.CatalogRole{}}
	svc, kc, realms, orgMem := newMfaCatalogService(cat)
	tenantID, userID := setupRevokeScenario(t, kc, realms)

	orgMem.ListMemberRolesFn = func(_ context.Context, _, _ uuid.UUID) ([]uuid.UUID, []string, error) {
		return nil, []string{"approver"}, nil // no catalog roles, but still an approver
	}
	kc.RevokeRequiresMFAFn = func(_ context.Context, _ string, _ uuid.UUID) error {
		t.Fatal("approver dept level must still block revoke (hardcoded)")
		return nil
	}

	require.NoError(t, svc.SyncRequiresMfa(context.Background(), tenantID, userID, false))
}

// ── Revoke path: dept level = reviewer → keep MFA (hardcoded) ─────────────────

func TestSyncRequiresMfa_Catalog_DeptLevelReviewer_KeepsMFA(t *testing.T) {
	cat := &mockCatalogClient{roles: map[uuid.UUID]*port.CatalogRole{}}
	svc, kc, realms, orgMem := newMfaCatalogService(cat)
	tenantID, userID := setupRevokeScenario(t, kc, realms)

	orgMem.ListMemberRolesFn = func(_ context.Context, _, _ uuid.UUID) ([]uuid.UUID, []string, error) {
		return nil, []string{"reviewer"}, nil
	}
	kc.RevokeRequiresMFAFn = func(_ context.Context, _ string, _ uuid.UUID) error {
		t.Fatal("reviewer dept level must still block revoke (hardcoded)")
		return nil
	}

	require.NoError(t, svc.SyncRequiresMfa(context.Background(), tenantID, userID, false))
}

// ── Revoke path: preparator dept level → revoke (not MFA-required) ────────────

func TestSyncRequiresMfa_Catalog_DeptLevelPreparator_Revokes(t *testing.T) {
	cat := &mockCatalogClient{roles: map[uuid.UUID]*port.CatalogRole{}}
	svc, kc, realms, orgMem := newMfaCatalogService(cat)
	tenantID, userID := setupRevokeScenario(t, kc, realms)

	orgMem.ListMemberRolesFn = func(_ context.Context, _, _ uuid.UUID) ([]uuid.UUID, []string, error) {
		return nil, []string{"preparator"}, nil
	}

	var revoked bool
	kc.RevokeRequiresMFAFn = func(_ context.Context, _ string, _ uuid.UUID) error { revoked = true; return nil }

	require.NoError(t, svc.SyncRequiresMfa(context.Background(), tenantID, userID, false))
	assert.True(t, revoked)
}

// ── Revoke path: catalog unavailable → fail closed, no revoke ─────────────────

func TestSyncRequiresMfa_Catalog_CatalogUnavailable_FailClosed(t *testing.T) {
	cat := &mockCatalogClient{err: domain.NewError(domain.ErrCatalogUnavailable, "catalog down")}
	svc, kc, realms, orgMem := newMfaCatalogService(cat)
	tenantID, userID := setupRevokeScenario(t, kc, realms)

	remainingRoleID := uuid.New()
	orgMem.ListMemberRolesFn = func(_ context.Context, _, _ uuid.UUID) ([]uuid.UUID, []string, error) {
		return []uuid.UUID{remainingRoleID}, nil, nil
	}
	kc.RevokeRequiresMFAFn = func(_ context.Context, _ string, _ uuid.UUID) error {
		t.Fatal("must not revoke when catalog lookup fails")
		return nil
	}

	err := svc.SyncRequiresMfa(context.Background(), tenantID, userID, false)
	require.Error(t, err, "catalog unavailability must surface as an error, not silently revoke or keep MFA")

	var domErr *domain.Error
	require.ErrorAs(t, err, &domErr)
	assert.Equal(t, domain.ErrCatalogUnavailable, domErr.Code)
}

// ── Revoke path: ListMemberRoles error propagates ─────────────────────────────

func TestSyncRequiresMfa_Catalog_ListMemberRolesError_Propagates(t *testing.T) {
	cat := &mockCatalogClient{roles: map[uuid.UUID]*port.CatalogRole{}}
	svc, kc, realms, orgMem := newMfaCatalogService(cat)
	tenantID, userID := setupRevokeScenario(t, kc, realms)

	orgMem.ListMemberRolesFn = func(_ context.Context, _, _ uuid.UUID) ([]uuid.UUID, []string, error) {
		return nil, nil, domain.NewError(domain.ErrOrgMembershipUnavailable, "org membership down")
	}
	kc.RevokeRequiresMFAFn = func(_ context.Context, _ string, _ uuid.UUID) error {
		t.Fatal("must not revoke when O&M membership query fails")
		return nil
	}

	err := svc.SyncRequiresMfa(context.Background(), tenantID, userID, false)
	require.Error(t, err)
	var domErr *domain.Error
	require.ErrorAs(t, err, &domErr)
	assert.Equal(t, domain.ErrOrgMembershipUnavailable, domErr.Code)
}

// ── Grant path: catalog has no effect (grant is unconditional) ────────────────

func TestSyncRequiresMfa_Catalog_Grant_CatalogNotConsulted(t *testing.T) {
	// Even with catalog wired, the grant path must NOT call catalog —
	// the consumer decides whether to grant, not the service.
	cat := &mockCatalogClient{err: domain.NewError(domain.ErrCatalogUnavailable, "must not be called")}
	svc, kc, realms, orgMem := newMfaCatalogService(cat)
	tenantID, userID := uuid.New(), uuid.New()
	realms.rows[tenantID] = &domain.TenantRealm{TenantID: tenantID, RealmName: "tenant-x", Strategy: domain.RealmStrategyDedicated}

	orgMem.ListMemberRolesFn = func(_ context.Context, _, _ uuid.UUID) ([]uuid.UUID, []string, error) {
		t.Fatal("grant path must not call ListMemberRoles")
		return nil, nil, nil
	}

	var assigned bool
	kc.AssignRequiresMFAFn = func(_ context.Context, _ string, _ uuid.UUID) error { assigned = true; return nil }

	require.NoError(t, svc.SyncRequiresMfa(context.Background(), tenantID, userID, true))
	assert.True(t, assigned)
}

// ── WithCatalogClient returns receiver for chaining ───────────────────────────

func TestMfaService_WithCatalogClient_ReturnsReceiver(t *testing.T) {
	kc := &mockKeycloakAdmin{}
	realms := newMockTenantRealmRepository()
	orgMem := &mockOrgMembershipClient{}
	svc := service.NewMfaService(realms, kc, orgMem)
	cat := &mockCatalogClient{}
	got := svc.WithCatalogClient(cat)
	assert.Same(t, svc, got, "WithCatalogClient must return the same *MfaService for chaining")
}

// ── Fallback: catalog nil → uses HasResidualMFARequirement (pre-Option-C) ─────

func TestSyncRequiresMfa_NoCatalog_FallsBackToHasResidual(t *testing.T) {
	// Existing behaviour preserved: without a catalog, HasResidualMFARequirement
	// is the gating check.
	svc, kc, realms, orgMem := newMfaTestService() // no catalog
	tenantID, userID := uuid.New(), uuid.New()
	realms.rows[tenantID] = &domain.TenantRealm{TenantID: tenantID, RealmName: "tenant-x", Strategy: domain.RealmStrategyDedicated}

	orgMem.HasResidualFn = func(_ context.Context, _, _ uuid.UUID) (bool, error) { return true, nil }
	kc.RevokeRequiresMFAFn = func(_ context.Context, _ string, _ uuid.UUID) error {
		t.Fatal("must not revoke when residual requirement found via hardcoded check")
		return nil
	}

	require.NoError(t, svc.SyncRequiresMfa(context.Background(), tenantID, userID, false))
}
