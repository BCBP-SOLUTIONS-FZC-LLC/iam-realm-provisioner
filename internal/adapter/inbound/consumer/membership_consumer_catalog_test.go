package consumer

// Tests for MembershipConsumer's ADR-0009 (Option C) dynamic catalog path:
// TenantRoleGranted / TenantRoleRevoked with a catalog client wired.

import (
	"context"
	"errors"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/iam-realm-provisioner/internal/core/domain"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/iam-realm-provisioner/internal/core/port"
)

// stubCatalogFetcher is a local implementation of catalogRoleFetcher for
// membership consumer tests.
type stubCatalogFetcher struct {
	roles map[uuid.UUID]*port.CatalogRole
	err   error
}

func (s *stubCatalogFetcher) GetRole(_ context.Context, roleID uuid.UUID) (*port.CatalogRole, error) {
	if s.err != nil {
		return nil, s.err
	}
	r, ok := s.roles[roleID]
	if !ok {
		return nil, domain.NewError(domain.ErrCatalogRoleNotFound, "not found")
	}
	return r, nil
}

// newMembershipWithCatalog builds a MembershipConsumer with a catalog client.
func newMembershipWithCatalog(mfa *stubMfaSyncer, cat *stubCatalogFetcher, dedup *stubDedup) *MembershipConsumer {
	return NewMembershipConsumer(mfa, newFakeTxRunner(nil, dedup), stubLogger{}).
		WithCatalogClient(cat)
}

// ── TenantRoleGranted: catalog wired, requires_mfa = true → assigns ───────────

func TestMembershipConsumer_Catalog_TenantRoleGranted_RequiresMFATrue_Assigns(t *testing.T) {
	roleID := uuid.New()
	mfa := &stubMfaSyncer{}
	cat := &stubCatalogFetcher{roles: map[uuid.UUID]*port.CatalogRole{
		roleID: {ID: roleID, Name: "director", RequiresMFA: true, IsActive: true},
	}}
	dedup := newStubDedup()
	c := newMembershipWithCatalog(mfa, cat, dedup)

	userID := uuid.New()
	env := envelope(t, domain.EventTenantRoleGranted, domain.TenantRoleGrantedPayload{
		UserID: userID, TenantID: uuid.New(), RoleID: roleID, RoleCode: "director", ActorID: uuid.New(),
	})

	require.NoError(t, c.Handle(context.Background(), env))
	require.Len(t, mfa.calls, 1)
	assert.True(t, mfa.calls[0].grant)
	assert.Equal(t, userID, mfa.calls[0].userID)
}

// ── TenantRoleGranted: catalog says requires_mfa = false → no-op ─────────────

func TestMembershipConsumer_Catalog_TenantRoleGranted_RequiresMFAFalse_NoOp(t *testing.T) {
	roleID := uuid.New()
	mfa := &stubMfaSyncer{}
	cat := &stubCatalogFetcher{roles: map[uuid.UUID]*port.CatalogRole{
		roleID: {ID: roleID, Name: "tender_admin", RequiresMFA: false, IsActive: true},
	}}
	dedup := newStubDedup()
	c := newMembershipWithCatalog(mfa, cat, dedup)

	env := envelope(t, domain.EventTenantRoleGranted, domain.TenantRoleGrantedPayload{
		UserID: uuid.New(), TenantID: uuid.New(), RoleID: roleID, RoleCode: "tender_admin", ActorID: uuid.New(),
	})

	require.NoError(t, c.Handle(context.Background(), env))
	assert.Empty(t, mfa.calls, "a role with requires_mfa=false must not assign MFA")
	assert.Len(t, dedup.marked, 1, "event must still be recorded as processed")
}

// ── TenantRoleGranted: custom role (not in hardcoded set) requires MFA ────────

func TestMembershipConsumer_Catalog_TenantRoleGranted_CustomRoleRequiresMFA_Assigns(t *testing.T) {
	roleID := uuid.New()
	mfa := &stubMfaSyncer{}
	cat := &stubCatalogFetcher{roles: map[uuid.UUID]*port.CatalogRole{
		roleID: {ID: roleID, Name: "managing_director", RequiresMFA: true, IsActive: true},
	}}
	dedup := newStubDedup()
	c := newMembershipWithCatalog(mfa, cat, dedup)

	userID := uuid.New()
	env := envelope(t, domain.EventTenantRoleGranted, domain.TenantRoleGrantedPayload{
		UserID: userID, TenantID: uuid.New(), RoleID: roleID, RoleCode: "managing_director", ActorID: uuid.New(),
	})

	require.NoError(t, c.Handle(context.Background(), env))
	require.Len(t, mfa.calls, 1)
	assert.True(t, mfa.calls[0].grant)
}

// ── TenantRoleGranted: catalog unavailable → fail closed (error returned) ─────

func TestMembershipConsumer_Catalog_TenantRoleGranted_CatalogUnavailable_FailClosed(t *testing.T) {
	roleID := uuid.New()
	mfa := &stubMfaSyncer{}
	cat := &stubCatalogFetcher{err: domain.NewError(domain.ErrCatalogUnavailable, "catalog down")}
	dedup := newStubDedup()
	c := newMembershipWithCatalog(mfa, cat, dedup)

	env := envelope(t, domain.EventTenantRoleGranted, domain.TenantRoleGrantedPayload{
		UserID: uuid.New(), TenantID: uuid.New(), RoleID: roleID, RoleCode: "director", ActorID: uuid.New(),
	})

	err := c.Handle(context.Background(), env)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "catalog lookup")
	assert.Empty(t, mfa.calls, "must not grant MFA when catalog is unavailable")
	assert.Empty(t, dedup.marked, "must not mark event as processed when catalog lookup fails")
}

// ── TenantRoleGranted: nil RoleID → falls back to hardcoded check ─────────────

func TestMembershipConsumer_Catalog_TenantRoleGranted_NilRoleID_FallsBackToHardcoded(t *testing.T) {
	mfa := &stubMfaSyncer{}
	// Catalog would return error for uuid.Nil but should never be called.
	cat := &stubCatalogFetcher{err: errors.New("must not be called")}
	dedup := newStubDedup()
	c := newMembershipWithCatalog(mfa, cat, dedup)

	userID := uuid.New()
	// RoleID is uuid.Nil → consumer falls back to hardcoded domain.MFARequiringTenantRole
	env := envelope(t, domain.EventTenantRoleGranted, domain.TenantRoleGrantedPayload{
		UserID: userID, TenantID: uuid.New(), RoleID: uuid.Nil, RoleCode: "tenant_owner", ActorID: uuid.New(),
	})

	require.NoError(t, c.Handle(context.Background(), env))
	require.Len(t, mfa.calls, 1, "hardcoded fallback: tenant_owner requires MFA")
	assert.True(t, mfa.calls[0].grant)
}

// ── TenantRoleGranted: nil RoleID + non-MFA role → no-op via hardcoded ───────

func TestMembershipConsumer_Catalog_TenantRoleGranted_NilRoleID_NonMFARole_NoOp(t *testing.T) {
	mfa := &stubMfaSyncer{}
	cat := &stubCatalogFetcher{err: errors.New("must not be called")}
	dedup := newStubDedup()
	c := newMembershipWithCatalog(mfa, cat, dedup)

	env := envelope(t, domain.EventTenantRoleGranted, domain.TenantRoleGrantedPayload{
		UserID: uuid.New(), TenantID: uuid.New(), RoleID: uuid.Nil, RoleCode: "member", ActorID: uuid.New(),
	})

	require.NoError(t, c.Handle(context.Background(), env))
	assert.Empty(t, mfa.calls, "member role does not require MFA via hardcoded fallback")
}

// ── TenantRoleRevoked: catalog says role required MFA → triggers residual ─────

func TestMembershipConsumer_Catalog_TenantRoleRevoked_RequiresMFATrue_TriggersDrop(t *testing.T) {
	roleID := uuid.New()
	mfa := &stubMfaSyncer{}
	cat := &stubCatalogFetcher{roles: map[uuid.UUID]*port.CatalogRole{
		roleID: {ID: roleID, Name: "director", RequiresMFA: true, IsActive: true},
	}}
	dedup := newStubDedup()
	c := newMembershipWithCatalog(mfa, cat, dedup)

	userID := uuid.New()
	env := envelope(t, domain.EventTenantRoleRevoked, domain.TenantRoleRevokedPayload{
		UserID: userID, TenantID: uuid.New(), RoleID: roleID, RoleCode: "director", ActorID: uuid.New(),
	})

	require.NoError(t, c.Handle(context.Background(), env))
	require.Len(t, mfa.calls, 1)
	assert.False(t, mfa.calls[0].grant, "must issue a revoke check when an MFA-requiring role is revoked")
	assert.Equal(t, userID, mfa.calls[0].userID)
}

// ── TenantRoleRevoked: catalog says role did not require MFA → skip I-8 ───────

func TestMembershipConsumer_Catalog_TenantRoleRevoked_RequiresMFAFalse_NoOp(t *testing.T) {
	roleID := uuid.New()
	mfa := &stubMfaSyncer{}
	cat := &stubCatalogFetcher{roles: map[uuid.UUID]*port.CatalogRole{
		roleID: {ID: roleID, Name: "tender_admin", RequiresMFA: false, IsActive: true},
	}}
	dedup := newStubDedup()
	c := newMembershipWithCatalog(mfa, cat, dedup)

	env := envelope(t, domain.EventTenantRoleRevoked, domain.TenantRoleRevokedPayload{
		UserID: uuid.New(), TenantID: uuid.New(), RoleID: roleID, RoleCode: "tender_admin", ActorID: uuid.New(),
	})

	require.NoError(t, c.Handle(context.Background(), env))
	assert.Empty(t, mfa.calls, "revoking a role that does not require MFA must skip the residual check")
}

// ── TenantRoleRevoked: catalog unavailable → fail closed ──────────────────────

func TestMembershipConsumer_Catalog_TenantRoleRevoked_CatalogUnavailable_FailClosed(t *testing.T) {
	roleID := uuid.New()
	mfa := &stubMfaSyncer{}
	cat := &stubCatalogFetcher{err: domain.NewError(domain.ErrCatalogUnavailable, "catalog down")}
	dedup := newStubDedup()
	c := newMembershipWithCatalog(mfa, cat, dedup)

	env := envelope(t, domain.EventTenantRoleRevoked, domain.TenantRoleRevokedPayload{
		UserID: uuid.New(), TenantID: uuid.New(), RoleID: roleID, RoleCode: "director", ActorID: uuid.New(),
	})

	err := c.Handle(context.Background(), env)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "catalog lookup")
	assert.Empty(t, mfa.calls)
	assert.Empty(t, dedup.marked)
}

// ── DepartmentMembership events: catalog is irrelevant (hardcoded check) ───────

func TestMembershipConsumer_Catalog_DepartmentGrant_ApproverLevel_StillAssignsWithCatalogWired(t *testing.T) {
	mfa := &stubMfaSyncer{}
	// Cat would error but must never be consulted for dept events.
	cat := &stubCatalogFetcher{err: errors.New("must not be called")}
	dedup := newStubDedup()
	c := newMembershipWithCatalog(mfa, cat, dedup)

	userID := uuid.New()
	env := envelope(t, domain.EventDepartmentMembershipGranted, domain.DepartmentMembershipGrantedPayload{
		UserID: userID, TenantID: uuid.New(), DepartmentID: uuid.New(), Level: "approver", ActorID: uuid.New(),
	})

	require.NoError(t, c.Handle(context.Background(), env))
	require.Len(t, mfa.calls, 1, "approver-level grant is still hardcoded regardless of catalog")
	assert.True(t, mfa.calls[0].grant)
}

func TestMembershipConsumer_Catalog_DepartmentGrant_PreparatorLevel_NoOp(t *testing.T) {
	mfa := &stubMfaSyncer{}
	cat := &stubCatalogFetcher{err: errors.New("must not be called")}
	dedup := newStubDedup()
	c := newMembershipWithCatalog(mfa, cat, dedup)

	env := envelope(t, domain.EventDepartmentMembershipGranted, domain.DepartmentMembershipGrantedPayload{
		UserID: uuid.New(), TenantID: uuid.New(), DepartmentID: uuid.New(), Level: "preparator", ActorID: uuid.New(),
	})

	require.NoError(t, c.Handle(context.Background(), env))
	assert.Empty(t, mfa.calls)
}

// ── WithCatalogClient returns the same pointer (chaining) ─────────────────────

func TestMembershipConsumer_WithCatalogClient_ReturnsReceiver(t *testing.T) {
	mfa := &stubMfaSyncer{}
	c := NewMembershipConsumer(mfa, newFakeTxRunner(nil, newStubDedup()), stubLogger{})
	got := c.WithCatalogClient(&stubCatalogFetcher{})
	assert.Same(t, c, got, "WithCatalogClient must return the same *MembershipConsumer for chaining")
}

// ── Redelivery with catalog is a no-op (dedup still works) ───────────────────

func TestMembershipConsumer_Catalog_Redelivery_IsNoOp(t *testing.T) {
	roleID := uuid.New()
	mfa := &stubMfaSyncer{}
	cat := &stubCatalogFetcher{roles: map[uuid.UUID]*port.CatalogRole{
		roleID: {ID: roleID, RequiresMFA: true, IsActive: true},
	}}
	dedup := newStubDedup()
	c := newMembershipWithCatalog(mfa, cat, dedup)

	env := envelope(t, domain.EventTenantRoleGranted, domain.TenantRoleGrantedPayload{
		UserID: uuid.New(), TenantID: uuid.New(), RoleID: roleID, RoleCode: "director", ActorID: uuid.New(),
	})

	require.NoError(t, c.Handle(context.Background(), env))
	require.NoError(t, c.Handle(context.Background(), env)) // redelivery
	assert.Len(t, mfa.calls, 1, "a redelivered event must not re-execute the effect")
}
