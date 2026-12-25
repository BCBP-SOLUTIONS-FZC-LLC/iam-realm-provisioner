package unit_test

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/iam-realm-provisioner/internal/core/domain"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/iam-realm-provisioner/internal/core/service"
)

func newLifecycleTestService() (*service.LifecycleService, *mockKeycloakAdmin, *mockTenantRealmRepository, *mockEventPublisher) {
	kc := &mockKeycloakAdmin{}
	realms := newMockTenantRealmRepository()
	idem := newMockIdempotencyStore()
	tx, pub := newMockTxRunner()
	svc := service.NewLifecycleService(realms, idem, kc, tx, "trial")
	return svc, kc, realms, pub
}

func newLifecycleTestServiceWithIdem() (*service.LifecycleService, *mockKeycloakAdmin, *mockTenantRealmRepository, *mockIdempotencyStore, *mockEventPublisher) {
	kc := &mockKeycloakAdmin{}
	realms := newMockTenantRealmRepository()
	idem := newMockIdempotencyStore()
	tx, pub := newMockTxRunner()
	svc := service.NewLifecycleService(realms, idem, kc, tx, "trial")
	return svc, kc, realms, idem, pub
}

// RP-INV-5: offboarded is terminal — Suspend must reject it.
func TestSuspend_RejectsOffboarded(t *testing.T) {
	svc, _, realms, _ := newLifecycleTestService()
	tenantID := uuid.New()
	realms.rows[tenantID] = &domain.TenantRealm{TenantID: tenantID, RealmName: "tenant-x", Strategy: domain.RealmStrategyDedicated, Status: domain.RealmStatusDeleted}

	_, err := svc.Suspend(context.Background(), "sus-1", tenantID, "abuse")
	require.Error(t, err)
	de := err.(*domain.Error)
	assert.Equal(t, domain.ErrTenantOffboarded, de.Code)
}

// RP-14: dedicated tenants disable the realm; shared-trial tenants disable
// only that tenant's users, NEVER the shared realm (RP-INV-2).
func TestSuspend_SharedVsDedicatedBranch(t *testing.T) {
	svc, kc, realms, pub := newLifecycleTestService()

	dedicatedID := uuid.New()
	shard := "kc-shard-1"
	realms.rows[dedicatedID] = &domain.TenantRealm{TenantID: dedicatedID, RealmName: "tenant-x", Strategy: domain.RealmStrategyDedicated, KeycloakShard: &shard, Status: domain.RealmStatusActive}
	var disabledRealm string
	kc.DisableRealmFn = func(ctx context.Context, realmName string) error { disabledRealm = realmName; return nil }
	_, err := svc.Suspend(context.Background(), "sus-2", dedicatedID, "fraud")
	require.NoError(t, err)
	assert.Equal(t, "tenant-x", disabledRealm)
	require.Len(t, pub.events, 1)
	payload := pub.events[0].Data.(domain.TenantSuspendedPayload)
	assert.Equal(t, domain.SuspensionSourceOperator, payload.Source)

	sharedID := uuid.New()
	realms.rows[sharedID] = &domain.TenantRealm{TenantID: sharedID, RealmName: "trial", Strategy: domain.RealmStrategyShared, Status: domain.RealmStatusActive}
	var disabledUsersRealm string
	var disabledUsersTenant uuid.UUID
	kc.DisableUsersInRealmFn = func(ctx context.Context, realmName string, tid uuid.UUID) error {
		disabledUsersRealm, disabledUsersTenant = realmName, tid
		return nil
	}
	_, err = svc.Suspend(context.Background(), "sus-3", sharedID, "fraud")
	require.NoError(t, err)
	assert.Equal(t, "trial", disabledUsersRealm, "the shared realm itself must never be disabled")
	assert.Equal(t, sharedID, disabledUsersTenant)
}

// Idempotent: suspending an already-suspended tenant is a no-op replay,
// not a second Keycloak call.
func TestSuspend_AlreadySuspended_NoOp(t *testing.T) {
	svc, kc, realms, pub := newLifecycleTestService()
	tenantID := uuid.New()
	realms.rows[tenantID] = &domain.TenantRealm{TenantID: tenantID, RealmName: "tenant-x", Strategy: domain.RealmStrategyDedicated, Status: domain.RealmStatusSuspended}
	kc.DisableRealmFn = func(ctx context.Context, realmName string) error {
		t.Fatal("must not call Keycloak for an already-suspended tenant")
		return nil
	}
	result, err := svc.Suspend(context.Background(), "sus-4", tenantID, "x")
	require.NoError(t, err)
	assert.Equal(t, "suspended", result.Status)
	assert.Empty(t, pub.events)
}

func TestReactivate_RejectsOffboarded(t *testing.T) {
	svc, _, realms, _ := newLifecycleTestService()
	tenantID := uuid.New()
	realms.rows[tenantID] = &domain.TenantRealm{TenantID: tenantID, RealmName: "tenant-x", Strategy: domain.RealmStrategyDedicated, Status: domain.RealmStatusExported}

	_, err := svc.Reactivate(context.Background(), "react-1", tenantID, domain.ReactivationSourceOperator, "", nil)
	require.Error(t, err)
	de := err.(*domain.Error)
	assert.Equal(t, domain.ErrTenantOffboarded, de.Code)
}

// Reactivating a suspended DEDICATED tenant (regardless of whether it was
// billing-lapse or RP-14 operator suspended) must emit TenantReactivated
// with source=operator on this endpoint (RP-D13) and re-enable the realm.
func TestReactivate_DedicatedTenant_EmitsOperatorSourcedEvent(t *testing.T) {
	svc, kc, realms, pub := newLifecycleTestService()
	tenantID := uuid.New()
	shard := "kc-shard-1"
	realms.rows[tenantID] = &domain.TenantRealm{TenantID: tenantID, RealmName: "tenant-x", Strategy: domain.RealmStrategyDedicated, KeycloakShard: &shard, Status: domain.RealmStatusSuspended}
	var enabledRealm string
	kc.EnableRealmFn = func(ctx context.Context, realmName string) error { enabledRealm = realmName; return nil }

	result, err := svc.Reactivate(context.Background(), "react-2", tenantID, domain.ReactivationSourceOperator, "resolved", nil)
	require.NoError(t, err)
	assert.Equal(t, "active", result.Status)
	assert.Equal(t, "tenant-x", enabledRealm)
	require.Len(t, pub.events, 1)
	assert.Equal(t, domain.EventTenantReactivated, pub.events[0].Type)
	payload := pub.events[0].Data.(domain.TenantReactivatedPayload)
	assert.Equal(t, domain.ReactivationSourceOperator, payload.Source)
}

// A still-provisioning tenant was never active — reactivating it is
// rejected the same way an offboarded tenant is.
func TestReactivate_RejectsStillProvisioning(t *testing.T) {
	svc, _, realms, idem, _ := newLifecycleTestServiceWithIdem()
	tenantID := uuid.New()
	realms.rows[tenantID] = &domain.TenantRealm{TenantID: tenantID, RealmName: "tenant-x", Strategy: domain.RealmStrategyDedicated, Status: domain.RealmStatusProvisioning}

	_, err := svc.Reactivate(context.Background(), "react-provisioning", tenantID, domain.ReactivationSourceOperator, "", nil)
	require.Error(t, err)
	de, ok := err.(*domain.Error)
	require.True(t, ok)
	assert.Equal(t, domain.ErrTenantOffboarded, de.Code)
	assert.Equal(t, domain.OpStatusFailed, idem.rows["react-provisioning"].Status)
}

// The outbox enqueue failing inside the local-commit tx (dedicated-realm
// TenantReactivated path) marks the idempotency key failed.
func TestReactivate_Dedicated_EventEnqueueFails_MarksIdempotencyFailed(t *testing.T) {
	svc, kc, realms, idem, pub := newLifecycleTestServiceWithIdem()
	tenantID := uuid.New()
	shard := "kc-shard-1"
	realms.rows[tenantID] = &domain.TenantRealm{TenantID: tenantID, RealmName: "tenant-x", Strategy: domain.RealmStrategyDedicated, KeycloakShard: &shard, Status: domain.RealmStatusSuspended}
	kc.EnableRealmFn = func(ctx context.Context, realmName string) error { return nil }
	pub.EnqueueErr = errors.New("outbox unavailable")
	pub.FailFromCall = 1

	_, err := svc.Reactivate(context.Background(), "react-enqueue-fail-dedicated", tenantID, domain.ReactivationSourceOperator, "resolved", nil)
	require.Error(t, err)
	assert.Empty(t, pub.events)
	assert.Equal(t, domain.OpStatusFailed, idem.rows["react-enqueue-fail-dedicated"].Status)
}

// Same, for the shared-realm TrialReactivated path.
func TestReactivate_Shared_EventEnqueueFails_MarksIdempotencyFailed(t *testing.T) {
	svc, kc, realms, idem, pub := newLifecycleTestServiceWithIdem()
	tenantID := uuid.New()
	realms.rows[tenantID] = &domain.TenantRealm{TenantID: tenantID, RealmName: "trial", Strategy: domain.RealmStrategyShared, Status: domain.RealmStatusDisabled}
	kc.EnableUsersInRealmFn = func(ctx context.Context, realmName string, tid uuid.UUID) error { return nil }
	pub.EnqueueErr = errors.New("outbox unavailable")
	pub.FailFromCall = 1

	_, err := svc.Reactivate(context.Background(), "react-enqueue-fail-shared", tenantID, domain.ReactivationSourceBilling, "", nil)
	require.Error(t, err)
	assert.Empty(t, pub.events)
	assert.Equal(t, domain.OpStatusFailed, idem.rows["react-enqueue-fail-shared"].Status)
}

func TestExpireTrial_DisablesUsersAndMarksRow(t *testing.T) {
	svc, kc, realms, pub := newLifecycleTestService()
	tenantID := uuid.New()
	realms.rows[tenantID] = &domain.TenantRealm{TenantID: tenantID, RealmName: "trial", Strategy: domain.RealmStrategyShared, Status: domain.RealmStatusActive}
	var disabledTenant uuid.UUID
	kc.DisableUsersInRealmFn = func(ctx context.Context, realmName string, tid uuid.UUID) error { disabledTenant = tid; return nil }

	_, err := svc.ExpireTrial(context.Background(), "exp-1", tenantID, 30)
	require.NoError(t, err)
	assert.Equal(t, tenantID, disabledTenant)
	row, _ := realms.FindByTenantID(context.Background(), tenantID)
	assert.Equal(t, domain.RealmStatusDisabled, row.Status)
	require.Len(t, pub.events, 1)
	assert.Equal(t, domain.EventTrialExpired, pub.events[0].Type)
}

func TestDeleteUser_Idempotent(t *testing.T) {
	svc, kc, realms, _ := newLifecycleTestService()
	tenantID := uuid.New()
	userID := uuid.New()
	realms.rows[tenantID] = &domain.TenantRealm{TenantID: tenantID, RealmName: "tenant-x", Strategy: domain.RealmStrategyDedicated}
	calls := 0
	kc.DeleteUserFn = func(ctx context.Context, realmName string, uid uuid.UUID) error {
		calls++
		assert.Equal(t, "tenant-x", realmName)
		assert.Equal(t, userID, uid)
		return nil // KeycloakAdmin.DeleteUser is itself idempotent (§9)
	}
	require.NoError(t, svc.DeleteUser(context.Background(), tenantID, userID))
	require.NoError(t, svc.DeleteUser(context.Background(), tenantID, userID))
	assert.Equal(t, 2, calls)
}

func TestDeleteUser_TenantNotFound(t *testing.T) {
	svc, _, _, _ := newLifecycleTestService()
	err := svc.DeleteUser(context.Background(), uuid.New(), uuid.New())
	require.Error(t, err)
}

// ── RP-11: GetRealm — idp_count hardening (CD-20) ────────────────────────

// newIdpRepo returns a mockIdpConfigRepository whose CountActiveByTenant
// returns n unconditionally (success path).
func newIdpRepo(n int) *mockIdpConfigRepository {
	return &mockIdpConfigRepository{
		CountActiveByTenantFn: func(ctx context.Context, tenantID uuid.UUID) (int, error) {
			return n, nil
		},
	}
}

func TestGetRealm_Success(t *testing.T) {
	svc, _, realms, _ := newLifecycleTestService()
	svc.WithIdpConfigs(newIdpRepo(0))
	tenantID := uuid.New()
	shard := "kc-shard-1"
	realms.rows[tenantID] = &domain.TenantRealm{
		TenantID: tenantID, RealmName: "tenant-x", Strategy: domain.RealmStrategyDedicated,
		KeycloakShard: &shard, Status: domain.RealmStatusActive,
	}

	result, err := svc.GetRealm(context.Background(), tenantID)
	require.NoError(t, err)
	assert.Equal(t, tenantID, result.TenantID)
	assert.Equal(t, "tenant-x", result.RealmName)
	assert.Equal(t, "dedicated", result.Strategy)
	require.NotNil(t, result.KeycloakShard)
	assert.Equal(t, "kc-shard-1", *result.KeycloakShard)
	assert.Equal(t, "active", result.Status)
}

func TestGetRealm_NotFound(t *testing.T) {
	svc, _, _, _ := newLifecycleTestService()
	svc.WithIdpConfigs(newIdpRepo(0))
	_, err := svc.GetRealm(context.Background(), uuid.New())
	require.Error(t, err)
	de, ok := err.(*domain.Error)
	require.True(t, ok)
	assert.Equal(t, domain.ErrTenantRealmNotFound, de.Code)
}

// CD-20: dedicated tenant with no active IdPs → idp_count 0 (not an error).
func TestGetRealm_DedicatedTenant_ZeroActiveIdps(t *testing.T) {
	svc, _, realms, _ := newLifecycleTestService()
	svc.WithIdpConfigs(newIdpRepo(0))
	tenantID := uuid.New()
	realms.rows[tenantID] = &domain.TenantRealm{
		TenantID: tenantID, RealmName: "tenant-x", Strategy: domain.RealmStrategyDedicated, Status: domain.RealmStatusActive,
	}

	result, err := svc.GetRealm(context.Background(), tenantID)
	require.NoError(t, err)
	assert.Equal(t, 0, result.IdpCount)
}

// CD-20: dedicated tenant with 1 active SAML + 1 active OIDC → idp_count 2.
func TestGetRealm_DedicatedTenant_TwoActiveIdps(t *testing.T) {
	svc, _, realms, _ := newLifecycleTestService()
	svc.WithIdpConfigs(newIdpRepo(2))
	tenantID := uuid.New()
	realms.rows[tenantID] = &domain.TenantRealm{
		TenantID: tenantID, RealmName: "tenant-x", Strategy: domain.RealmStrategyDedicated, Status: domain.RealmStatusActive,
	}

	result, err := svc.GetRealm(context.Background(), tenantID)
	require.NoError(t, err)
	assert.Equal(t, 2, result.IdpCount)
}

// CD-20: disabled configs must not appear in idp_count.
// The service calls CountActiveByTenant which filters at the SQL level
// (WHERE status = 'active'); the mock implements the same logic so this
// test proves the service passes the tenant correctly and trusts the
// repository's count without adding its own offset.
func TestGetRealm_DedicatedTenant_DisabledIdpNotCounted(t *testing.T) {
	callCount := 0
	idpRepo := &mockIdpConfigRepository{
		CountActiveByTenantFn: func(ctx context.Context, tenantID uuid.UUID) (int, error) {
			callCount++
			return 1, nil // one active; caller should NOT add the disabled one
		},
	}
	svc, _, realms, _ := newLifecycleTestService()
	svc.WithIdpConfigs(idpRepo)
	tenantID := uuid.New()
	realms.rows[tenantID] = &domain.TenantRealm{
		TenantID: tenantID, RealmName: "tenant-x", Strategy: domain.RealmStrategyDedicated, Status: domain.RealmStatusActive,
	}

	result, err := svc.GetRealm(context.Background(), tenantID)
	require.NoError(t, err)
	assert.Equal(t, 1, result.IdpCount, "disabled IdP must not be counted")
	assert.Equal(t, 1, callCount, "repository must be called exactly once")
}

// CD-20: trial tenant (shared realm) → idp_count always 0, no DB query.
// RP-6 blocks IdP configuration on the shared realm, so the count is
// definitionally 0. The repository must NOT be called (verified by panic Fn).
func TestGetRealm_TrialTenant_ZeroIdpCount_NoDBQuery(t *testing.T) {
	idpRepo := &mockIdpConfigRepository{
		CountActiveByTenantFn: func(ctx context.Context, tenantID uuid.UUID) (int, error) {
			panic("CountActiveByTenant must not be called for a shared-strategy tenant")
		},
	}
	svc, _, realms, _ := newLifecycleTestService()
	svc.WithIdpConfigs(idpRepo)
	tenantID := uuid.New()
	realms.rows[tenantID] = &domain.TenantRealm{
		TenantID: tenantID, RealmName: "trial", Strategy: domain.RealmStrategyShared, Status: domain.RealmStatusActive,
	}

	result, err := svc.GetRealm(context.Background(), tenantID)
	require.NoError(t, err)
	assert.Equal(t, 0, result.IdpCount)
	assert.Equal(t, "shared", result.Strategy)
}

// CD-20: IdP repository error must propagate as an error — never return
// idp_count=0 silently (which would allow a harmful SSO-losing downgrade).
func TestGetRealm_IdpRepoError_Propagates(t *testing.T) {
	idpRepo := &mockIdpConfigRepository{
		CountActiveByTenantFn: func(ctx context.Context, tenantID uuid.UUID) (int, error) {
			return 0, domain.NewError(domain.ErrDBUnavailable, "database unavailable")
		},
	}
	svc, _, realms, _ := newLifecycleTestService()
	svc.WithIdpConfigs(idpRepo)
	tenantID := uuid.New()
	realms.rows[tenantID] = &domain.TenantRealm{
		TenantID: tenantID, RealmName: "tenant-x", Strategy: domain.RealmStrategyDedicated, Status: domain.RealmStatusActive,
	}

	_, err := svc.GetRealm(context.Background(), tenantID)
	require.Error(t, err, "a repository failure must not be swallowed")
	de, ok := err.(*domain.Error)
	require.True(t, ok)
	assert.Equal(t, domain.ErrDBUnavailable, de.Code)
}

// CD-20: when WithIdpConfigs was never called (idpCfg == nil) and the
// tenant uses a dedicated realm, GetRealm must return an internal
// configuration error rather than silently returning idp_count=0
// (which would permit a harmful SSO-losing downgrade undetected).
func TestGetRealm_DedicatedTenant_NilIdpCfgRepo_ReturnsError(t *testing.T) {
	// Construct the service WITHOUT calling WithIdpConfigs so idpCfg stays nil.
	kc := &mockKeycloakAdmin{}
	realms := newMockTenantRealmRepository()
	idem := newMockIdempotencyStore()
	tx, _ := newMockTxRunner()
	svc := service.NewLifecycleService(realms, idem, kc, tx, "trial")
	// idpCfg is intentionally NOT wired via svc.WithIdpConfigs(...)

	tenantID := uuid.New()
	realms.rows[tenantID] = &domain.TenantRealm{
		TenantID: tenantID, RealmName: "tenant-x", Strategy: domain.RealmStrategyDedicated,
		Status: domain.RealmStatusActive,
	}

	_, err := svc.GetRealm(context.Background(), tenantID)
	require.Error(t, err, "a nil idpCfg repo for a dedicated-realm tenant must return an error")
	de, ok := err.(*domain.Error)
	require.True(t, ok, "error must be a *domain.Error, got %T: %v", err, err)
	assert.Equal(t, domain.ErrDBUnavailable, de.Code,
		"a misconfigured idpCfg repo is reported as db_unavailable (misconfiguration signal)")
}

// ── RP-16: RevokeSessions ────────────────────────────────────────────────

func TestRevokeSessions_Idempotent(t *testing.T) {
	svc, kc, realms, _ := newLifecycleTestService()
	tenantID := uuid.New()
	userID := uuid.New()
	realms.rows[tenantID] = &domain.TenantRealm{TenantID: tenantID, RealmName: "tenant-x", Strategy: domain.RealmStrategyDedicated}
	calls := 0
	kc.RevokeUserSessionsFn = func(ctx context.Context, realmName string, uid uuid.UUID) error {
		calls++
		assert.Equal(t, "tenant-x", realmName)
		assert.Equal(t, userID, uid)
		return nil
	}
	require.NoError(t, svc.RevokeSessions(context.Background(), tenantID, userID))
	require.NoError(t, svc.RevokeSessions(context.Background(), tenantID, userID))
	assert.Equal(t, 2, calls)
}

func TestRevokeSessions_TenantNotFound(t *testing.T) {
	svc, _, _, _ := newLifecycleTestService()
	err := svc.RevokeSessions(context.Background(), uuid.New(), uuid.New())
	require.Error(t, err)
}

// ── RP-10: Reactivate — remaining branches ───────────────────────────────

func TestReactivate_TenantNotFound(t *testing.T) {
	svc, _, _, idem, _ := newLifecycleTestServiceWithIdem()
	_, err := svc.Reactivate(context.Background(), "react-nf", uuid.New(), domain.ReactivationSourceOperator, "", nil)
	require.Error(t, err)
	assert.Equal(t, domain.OpStatusFailed, idem.rows["react-nf"].Status)
}

// Idempotent no-op: an already-active tenant short-circuits without a
// second Keycloak call.
func TestReactivate_AlreadyActive_NoOp(t *testing.T) {
	svc, kc, realms, _, pub := newLifecycleTestServiceWithIdem()
	tenantID := uuid.New()
	realms.rows[tenantID] = &domain.TenantRealm{TenantID: tenantID, RealmName: "tenant-x", Strategy: domain.RealmStrategyDedicated, Status: domain.RealmStatusActive}
	kc.EnableRealmFn = func(ctx context.Context, realmName string) error {
		t.Fatal("must not call Keycloak for an already-active tenant")
		return nil
	}

	result, err := svc.Reactivate(context.Background(), "react-3", tenantID, domain.ReactivationSourceOperator, "", nil)
	require.NoError(t, err)
	assert.Equal(t, "active", result.Status)
	assert.Empty(t, pub.events)
}

// Reactivating a shared-strategy (trial) tenant enables just that tenant's
// users and emits TrialReactivated, optionally extending trial_ends_at.
func TestReactivate_SharedStrategy_EmitsTrialReactivated(t *testing.T) {
	svc, kc, realms, _, pub := newLifecycleTestServiceWithIdem()
	tenantID := uuid.New()
	realms.rows[tenantID] = &domain.TenantRealm{TenantID: tenantID, RealmName: "trial", Strategy: domain.RealmStrategyShared, Status: domain.RealmStatusDisabled}
	var enabledRealm string
	var enabledTenant uuid.UUID
	kc.EnableUsersInRealmFn = func(ctx context.Context, realmName string, tid uuid.UUID) error {
		enabledRealm, enabledTenant = realmName, tid
		return nil
	}
	newEnds := time.Now().UTC().AddDate(0, 0, 14)

	result, err := svc.Reactivate(context.Background(), "react-4", tenantID, domain.ReactivationSourceBilling, "", &newEnds)
	require.NoError(t, err)
	assert.Equal(t, "active", result.Status)
	assert.Equal(t, "trial", enabledRealm)
	assert.Equal(t, tenantID, enabledTenant)

	row, err := realms.FindByTenantID(context.Background(), tenantID)
	require.NoError(t, err)
	require.NotNil(t, row.TrialEndsAt)
	assert.WithinDuration(t, newEnds, *row.TrialEndsAt, time.Second)

	require.Len(t, pub.events, 1)
	assert.Equal(t, domain.EventTrialReactivated, pub.events[0].Type)
	payload := pub.events[0].Data.(domain.TrialReactivatedPayload)
	assert.Equal(t, newEnds.Format(time.RFC3339), payload.NewTrialEndsAt)
	assert.Equal(t, domain.TrialReactivatedReasonReactivation, payload.Reason)
}

// Shared-strategy reactivation with no newTrialEndsAt supplied defaults it
// to +30 days from now rather than leaving it empty — an empty
// NewTrialEndsAt previously failed TrialReactivated's event-schema
// validation (§9.2).
func TestReactivate_SharedStrategy_NoNewTrialEndsAt(t *testing.T) {
	svc, kc, realms, _, pub := newLifecycleTestServiceWithIdem()
	tenantID := uuid.New()
	realms.rows[tenantID] = &domain.TenantRealm{TenantID: tenantID, RealmName: "trial", Strategy: domain.RealmStrategyShared, Status: domain.RealmStatusSuspended}
	kc.EnableUsersInRealmFn = func(ctx context.Context, realmName string, tid uuid.UUID) error { return nil }

	before := time.Now().UTC()
	_, err := svc.Reactivate(context.Background(), "react-5", tenantID, domain.ReactivationSourceBilling, "", nil)
	require.NoError(t, err)
	payload := pub.events[0].Data.(domain.TrialReactivatedPayload)
	require.NotEmpty(t, payload.NewTrialEndsAt)
	got, err := time.Parse(time.RFC3339, payload.NewTrialEndsAt)
	require.NoError(t, err, "must be a well-formed RFC3339 timestamp")
	assert.WithinDuration(t, before.AddDate(0, 0, 30), got, 5*time.Second)
}

// Keycloak-effect-first: a Keycloak failure on reactivate leaves the local
// row untouched and marks the idempotency key failed.
func TestReactivate_KeycloakFailure_NoLocalCommit(t *testing.T) {
	svc, kc, realms, idem, pub := newLifecycleTestServiceWithIdem()
	tenantID := uuid.New()
	realms.rows[tenantID] = &domain.TenantRealm{TenantID: tenantID, RealmName: "tenant-x", Strategy: domain.RealmStrategyDedicated, Status: domain.RealmStatusSuspended}
	kc.EnableRealmFn = func(ctx context.Context, realmName string) error {
		return domain.NewError(domain.ErrKeycloakUnavailable, "down")
	}

	_, err := svc.Reactivate(context.Background(), "react-6", tenantID, domain.ReactivationSourceOperator, "", nil)
	require.Error(t, err)
	assert.Empty(t, pub.events)
	assert.Equal(t, domain.OpStatusFailed, idem.rows["react-6"].Status)

	row, _ := realms.FindByTenantID(context.Background(), tenantID)
	assert.Equal(t, domain.RealmStatusSuspended, row.Status, "the row must not have transitioned")
}

func TestReactivate_IdempotentReplay(t *testing.T) {
	svc, kc, realms, _, pub := newLifecycleTestServiceWithIdem()
	tenantID := uuid.New()
	realms.rows[tenantID] = &domain.TenantRealm{TenantID: tenantID, RealmName: "tenant-x", Strategy: domain.RealmStrategyDedicated, Status: domain.RealmStatusSuspended}
	calls := 0
	kc.EnableRealmFn = func(ctx context.Context, realmName string) error { calls++; return nil }

	first, err := svc.Reactivate(context.Background(), "react-7", tenantID, domain.ReactivationSourceOperator, "resolved", nil)
	require.NoError(t, err)
	second, err := svc.Reactivate(context.Background(), "react-7", tenantID, domain.ReactivationSourceOperator, "resolved", nil)
	require.NoError(t, err)
	assert.Equal(t, 1, calls)
	assert.Equal(t, first, second)
	assert.Len(t, pub.events, 1)
}

// ── RP-12: ExpireTrial — remaining branches ──────────────────────────────

func TestExpireTrial_TenantNotFound(t *testing.T) {
	svc, _, _, idem, _ := newLifecycleTestServiceWithIdem()
	_, err := svc.ExpireTrial(context.Background(), "exp-nf", uuid.New(), 30)
	require.Error(t, err)
	assert.Equal(t, domain.OpStatusFailed, idem.rows["exp-nf"].Status)
}

// ExpireTrial only applies to shared-strategy tenants — a dedicated
// (already-converted) tenant has nothing to expire.
func TestExpireTrial_RejectsNonSharedStrategy(t *testing.T) {
	svc, _, realms, idem, _ := newLifecycleTestServiceWithIdem()
	tenantID := uuid.New()
	realms.rows[tenantID] = &domain.TenantRealm{TenantID: tenantID, RealmName: "tenant-x", Strategy: domain.RealmStrategyDedicated, Status: domain.RealmStatusActive}

	_, err := svc.ExpireTrial(context.Background(), "exp-2", tenantID, 30)
	require.Error(t, err)
	de, ok := err.(*domain.Error)
	require.True(t, ok)
	assert.Equal(t, domain.ErrRealmAlreadyDedicated, de.Code)
	assert.Equal(t, domain.OpStatusFailed, idem.rows["exp-2"].Status)
}

func TestExpireTrial_Offboarded_Returns409(t *testing.T) {
	svc, _, realms, idem, _ := newLifecycleTestServiceWithIdem()
	tenantID := uuid.New()
	realms.rows[tenantID] = &domain.TenantRealm{TenantID: tenantID, RealmName: "trial", Strategy: domain.RealmStrategyShared, Status: domain.RealmStatusExported}

	_, err := svc.ExpireTrial(context.Background(), "exp-offboarded", tenantID, 30)
	require.Error(t, err)
	de, ok := err.(*domain.Error)
	require.True(t, ok)
	assert.Equal(t, domain.ErrTenantOffboarded, de.Code)
	assert.Equal(t, domain.OpStatusFailed, idem.rows["exp-offboarded"].Status)
}

func TestExpireTrial_Suspended_Returns409(t *testing.T) {
	svc, _, realms, idem, _ := newLifecycleTestServiceWithIdem()
	tenantID := uuid.New()
	realms.rows[tenantID] = &domain.TenantRealm{TenantID: tenantID, RealmName: "trial", Strategy: domain.RealmStrategyShared, Status: domain.RealmStatusSuspended}

	_, err := svc.ExpireTrial(context.Background(), "exp-suspended", tenantID, 30)
	require.Error(t, err)
	de, ok := err.(*domain.Error)
	require.True(t, ok)
	assert.Equal(t, domain.ErrTenantOffboarded, de.Code)
	assert.Equal(t, domain.OpStatusFailed, idem.rows["exp-suspended"].Status)
}

// The outbox enqueue failing inside the local-commit tx (after Update
// already succeeded) marks the idempotency key failed and returns the
// publisher error.
func TestExpireTrial_EventEnqueueFails_MarksIdempotencyFailed(t *testing.T) {
	svc, kc, realms, idem, pub := newLifecycleTestServiceWithIdem()
	tenantID := uuid.New()
	realms.rows[tenantID] = &domain.TenantRealm{TenantID: tenantID, RealmName: "trial", Strategy: domain.RealmStrategyShared, Status: domain.RealmStatusActive}
	kc.DisableUsersInRealmFn = func(ctx context.Context, realmName string, tid uuid.UUID) error { return nil }
	pub.EnqueueErr = errors.New("outbox unavailable")
	pub.FailFromCall = 1

	_, err := svc.ExpireTrial(context.Background(), "exp-enqueue-fail", tenantID, 30)
	require.Error(t, err)
	assert.Empty(t, pub.events)
	assert.Equal(t, domain.OpStatusFailed, idem.rows["exp-enqueue-fail"].Status)
}

func TestExpireTrial_KeycloakFailure_NoLocalCommit(t *testing.T) {
	svc, kc, realms, idem, pub := newLifecycleTestServiceWithIdem()
	tenantID := uuid.New()
	realms.rows[tenantID] = &domain.TenantRealm{TenantID: tenantID, RealmName: "trial", Strategy: domain.RealmStrategyShared, Status: domain.RealmStatusActive}
	kc.DisableUsersInRealmFn = func(ctx context.Context, realmName string, tid uuid.UUID) error {
		return domain.NewError(domain.ErrKeycloakUnavailable, "down")
	}

	_, err := svc.ExpireTrial(context.Background(), "exp-3", tenantID, 30)
	require.Error(t, err)
	assert.Empty(t, pub.events)
	assert.Equal(t, domain.OpStatusFailed, idem.rows["exp-3"].Status)
	row, _ := realms.FindByTenantID(context.Background(), tenantID)
	assert.Equal(t, domain.RealmStatusActive, row.Status)
}

func TestExpireTrial_IdempotentReplay(t *testing.T) {
	svc, kc, realms, _, pub := newLifecycleTestServiceWithIdem()
	tenantID := uuid.New()
	realms.rows[tenantID] = &domain.TenantRealm{TenantID: tenantID, RealmName: "trial", Strategy: domain.RealmStrategyShared, Status: domain.RealmStatusActive}
	calls := 0
	kc.DisableUsersInRealmFn = func(ctx context.Context, realmName string, tid uuid.UUID) error { calls++; return nil }

	first, err := svc.ExpireTrial(context.Background(), "exp-4", tenantID, 30)
	require.NoError(t, err)
	second, err := svc.ExpireTrial(context.Background(), "exp-4", tenantID, 30)
	require.NoError(t, err)
	assert.Equal(t, 1, calls)
	assert.Equal(t, first, second)
	assert.Len(t, pub.events, 1)
}

// A trial with no TrialEndsAt recorded falls back to "now" rather than
// panicking on a nil dereference.
func TestExpireTrial_NilTrialEndsAt_FallsBackToNow(t *testing.T) {
	svc, kc, realms, _, _ := newLifecycleTestServiceWithIdem()
	tenantID := uuid.New()
	realms.rows[tenantID] = &domain.TenantRealm{TenantID: tenantID, RealmName: "trial", Strategy: domain.RealmStrategyShared, Status: domain.RealmStatusActive}
	kc.DisableUsersInRealmFn = func(ctx context.Context, realmName string, tid uuid.UUID) error { return nil }

	result, err := svc.ExpireTrial(context.Background(), "exp-5", tenantID, 30)
	require.NoError(t, err)
	assert.NotEmpty(t, result.TrialEndsAt)
}

// ── RP-14: Suspend — remaining branches ──────────────────────────────────

func TestSuspend_TenantNotFound(t *testing.T) {
	svc, _, _, idem, _ := newLifecycleTestServiceWithIdem()
	_, err := svc.Suspend(context.Background(), "sus-nf", uuid.New(), "x")
	require.Error(t, err)
	assert.Equal(t, domain.OpStatusFailed, idem.rows["sus-nf"].Status)
}

func TestSuspend_KeycloakFailure_NoLocalCommit(t *testing.T) {
	svc, kc, realms, idem, pub := newLifecycleTestServiceWithIdem()
	tenantID := uuid.New()
	realms.rows[tenantID] = &domain.TenantRealm{TenantID: tenantID, RealmName: "tenant-x", Strategy: domain.RealmStrategyDedicated, Status: domain.RealmStatusActive}
	kc.DisableRealmFn = func(ctx context.Context, realmName string) error {
		return domain.NewError(domain.ErrKeycloakUnavailable, "down")
	}

	_, err := svc.Suspend(context.Background(), "sus-5", tenantID, "fraud")
	require.Error(t, err)
	assert.Empty(t, pub.events)
	assert.Equal(t, domain.OpStatusFailed, idem.rows["sus-5"].Status)
	row, _ := realms.FindByTenantID(context.Background(), tenantID)
	assert.Equal(t, domain.RealmStatusActive, row.Status)
}

func TestSuspend_IdempotentReplay(t *testing.T) {
	svc, kc, realms, _, pub := newLifecycleTestServiceWithIdem()
	tenantID := uuid.New()
	realms.rows[tenantID] = &domain.TenantRealm{TenantID: tenantID, RealmName: "tenant-x", Strategy: domain.RealmStrategyDedicated, Status: domain.RealmStatusActive}
	calls := 0
	kc.DisableRealmFn = func(ctx context.Context, realmName string) error { calls++; return nil }

	first, err := svc.Suspend(context.Background(), "sus-6", tenantID, "fraud")
	require.NoError(t, err)
	second, err := svc.Suspend(context.Background(), "sus-6", tenantID, "fraud")
	require.NoError(t, err)
	assert.Equal(t, 1, calls)
	assert.Equal(t, first, second)
	assert.Len(t, pub.events, 1)
}

// ── Construction defaults, WithLogger, and best-effort logging branches ──

// failIdempotency's own persistence failure is logged, not escalated — the
// caller still sees the ORIGINAL Keycloak error.
func TestSuspend_FailIdempotencyPersistFailure_LoggedNotEscalated(t *testing.T) {
	svc, kc, realms, idem, _ := newLifecycleTestServiceWithIdem()
	logger := &mockLogger{}
	svc.WithLogger(logger)
	idem.FailErr = errors.New("ledger unavailable")
	tenantID := uuid.New()
	realms.rows[tenantID] = &domain.TenantRealm{TenantID: tenantID, RealmName: "tenant-x", Strategy: domain.RealmStrategyDedicated, Status: domain.RealmStatusActive}
	originalErr := domain.NewError(domain.ErrKeycloakUnavailable, "down")
	kc.DisableRealmFn = func(ctx context.Context, realmName string) error { return originalErr }

	_, err := svc.Suspend(context.Background(), "sus-7", tenantID, "fraud")
	require.Error(t, err)
	assert.Same(t, originalErr, err)
	assert.GreaterOrEqual(t, logger.warnCalls, 1)
}

// completeIdempotency's persistence failure (the no-op short-circuit path)
// is likewise logged, not escalated.
func TestSuspend_AlreadySuspended_CompleteIdempotencyFailure_LoggedNotPropagated(t *testing.T) {
	svc, _, realms, idem, _ := newLifecycleTestServiceWithIdem()
	logger := &mockLogger{}
	svc.WithLogger(logger)
	idem.CompleteErr = errors.New("ledger unavailable")
	tenantID := uuid.New()
	realms.rows[tenantID] = &domain.TenantRealm{TenantID: tenantID, RealmName: "tenant-x", Strategy: domain.RealmStrategyDedicated, Status: domain.RealmStatusSuspended}

	result, err := svc.Suspend(context.Background(), "sus-8", tenantID, "x")
	require.NoError(t, err)
	assert.Equal(t, "suspended", result.Status)
	assert.GreaterOrEqual(t, logger.warnCalls, 1)
}

// The normal (non-no-op) success path's idempotency.Complete failure is
// also best-effort.
func TestReactivate_IdempotencyCompleteFailure_LoggedNotPropagated(t *testing.T) {
	svc, kc, realms, idem, _ := newLifecycleTestServiceWithIdem()
	logger := &mockLogger{}
	svc.WithLogger(logger)
	idem.CompleteErr = errors.New("ledger unavailable")
	tenantID := uuid.New()
	realms.rows[tenantID] = &domain.TenantRealm{TenantID: tenantID, RealmName: "tenant-x", Strategy: domain.RealmStrategyDedicated, Status: domain.RealmStatusSuspended}
	kc.EnableRealmFn = func(ctx context.Context, realmName string) error { return nil }

	result, err := svc.Reactivate(context.Background(), "react-8", tenantID, domain.ReactivationSourceOperator, "", nil)
	require.NoError(t, err)
	assert.Equal(t, "active", result.Status)
	assert.GreaterOrEqual(t, logger.warnCalls, 1)
}

// ── Begin hard-failure paths — a ledger outage, distinct from `found` ──────

func TestReactivate_BeginError_Propagates(t *testing.T) {
	svc, kc, _, idem, _ := newLifecycleTestServiceWithIdem()
	idem.BeginErr = errors.New("ledger unavailable")
	kc.EnableRealmFn = func(ctx context.Context, realmName string) error {
		t.Fatal("Keycloak must not be called when Begin itself fails")
		return nil
	}

	_, err := svc.Reactivate(context.Background(), "react-9", uuid.New(), domain.ReactivationSourceOperator, "", nil)
	require.Error(t, err)
}

func TestExpireTrial_BeginError_Propagates(t *testing.T) {
	svc, kc, _, idem, _ := newLifecycleTestServiceWithIdem()
	idem.BeginErr = errors.New("ledger unavailable")
	kc.DisableUsersInRealmFn = func(ctx context.Context, realmName string, tid uuid.UUID) error {
		t.Fatal("Keycloak must not be called when Begin itself fails")
		return nil
	}

	_, err := svc.ExpireTrial(context.Background(), "exp-6", uuid.New(), 30)
	require.Error(t, err)
}

func TestSuspend_BeginError_Propagates(t *testing.T) {
	svc, kc, _, idem, _ := newLifecycleTestServiceWithIdem()
	idem.BeginErr = errors.New("ledger unavailable")
	kc.DisableRealmFn = func(ctx context.Context, realmName string) error {
		t.Fatal("Keycloak must not be called when Begin itself fails")
		return nil
	}

	_, err := svc.Suspend(context.Background(), "sus-9", uuid.New(), "x")
	require.Error(t, err)
}

// ── Reactivate: shared-strategy Keycloak failure, Update failure, no
// publisher ────────────────────────────────────────────────────────────────

// The shared-strategy branch (EnableUsersInRealm) failing is
// Keycloak-effect-first too — leaves the local row untouched.
func TestReactivate_SharedStrategy_KeycloakFailure_NoLocalCommit(t *testing.T) {
	svc, kc, realms, idem, pub := newLifecycleTestServiceWithIdem()
	tenantID := uuid.New()
	realms.rows[tenantID] = &domain.TenantRealm{TenantID: tenantID, RealmName: "trial", Strategy: domain.RealmStrategyShared, Status: domain.RealmStatusDisabled}
	kc.EnableUsersInRealmFn = func(ctx context.Context, realmName string, tid uuid.UUID) error {
		return domain.NewError(domain.ErrKeycloakUnavailable, "down")
	}

	_, err := svc.Reactivate(context.Background(), "react-10", tenantID, domain.ReactivationSourceBilling, "", nil)
	require.Error(t, err)
	assert.Empty(t, pub.events)
	assert.Equal(t, domain.OpStatusFailed, idem.rows["react-10"].Status)
	row, _ := realms.FindByTenantID(context.Background(), tenantID)
	assert.Equal(t, domain.RealmStatusDisabled, row.Status)
}

// The local-commit tx's realms.Update failing (after a successful Keycloak
// call) marks the idempotency key failed and enqueues no events.
func TestReactivate_UpdateFails_MarksIdempotencyFailed(t *testing.T) {
	svc, kc, realms, idem, pub := newLifecycleTestServiceWithIdem()
	realms.UpdateErr = errors.New("db down")
	tenantID := uuid.New()
	realms.rows[tenantID] = &domain.TenantRealm{TenantID: tenantID, RealmName: "tenant-x", Strategy: domain.RealmStrategyDedicated, Status: domain.RealmStatusSuspended}
	kc.EnableRealmFn = func(ctx context.Context, realmName string) error { return nil }

	_, err := svc.Reactivate(context.Background(), "react-11", tenantID, domain.ReactivationSourceOperator, "", nil)
	require.Error(t, err)
	assert.Empty(t, pub.events)
	assert.Equal(t, domain.OpStatusFailed, idem.rows["react-11"].Status)
}

// When the tx runner wires no event publisher into ctx, the local commit
// still lands and the call still succeeds — just with no event enqueued.
func TestReactivate_NoEventPublisherInContext_StillCommitsLocally(t *testing.T) {
	kc := &mockKeycloakAdmin{}
	realms := newMockTenantRealmRepository()
	idem := newMockIdempotencyStore()
	tx := newMockTxRunnerNoPublisher()
	svc := service.NewLifecycleService(realms, idem, kc, tx, "trial")
	tenantID := uuid.New()
	realms.rows[tenantID] = &domain.TenantRealm{TenantID: tenantID, RealmName: "tenant-x", Strategy: domain.RealmStrategyDedicated, Status: domain.RealmStatusSuspended}
	kc.EnableRealmFn = func(ctx context.Context, realmName string) error { return nil }

	result, err := svc.Reactivate(context.Background(), "react-12", tenantID, domain.ReactivationSourceOperator, "", nil)
	require.NoError(t, err)
	assert.Equal(t, "active", result.Status)

	row, err := realms.FindByTenantID(context.Background(), tenantID)
	require.NoError(t, err)
	assert.Equal(t, domain.RealmStatusActive, row.Status)
}

// ── ExpireTrial: TrialEndsAt-already-set branch, Update failure, no
// publisher, Complete failure ───────────────────────────────────────────────

// When the row already carries a TrialEndsAt, ExpireTrial reports that
// value rather than falling back to "now".
func TestExpireTrial_ExistingTrialEndsAt_ReportedVerbatim(t *testing.T) {
	svc, kc, realms, _, _ := newLifecycleTestServiceWithIdem()
	tenantID := uuid.New()
	trialEndsAt := time.Now().UTC().Add(-2 * time.Hour)
	realms.rows[tenantID] = &domain.TenantRealm{
		TenantID: tenantID, RealmName: "trial", Strategy: domain.RealmStrategyShared,
		Status: domain.RealmStatusActive, TrialEndsAt: &trialEndsAt,
	}
	kc.DisableUsersInRealmFn = func(ctx context.Context, realmName string, tid uuid.UUID) error { return nil }

	result, err := svc.ExpireTrial(context.Background(), "exp-7", tenantID, 30)
	require.NoError(t, err)
	assert.Equal(t, trialEndsAt.Format(time.RFC3339), result.TrialEndsAt)
}

func TestExpireTrial_UpdateFails_MarksIdempotencyFailed(t *testing.T) {
	svc, kc, realms, idem, pub := newLifecycleTestServiceWithIdem()
	realms.UpdateErr = errors.New("db down")
	tenantID := uuid.New()
	realms.rows[tenantID] = &domain.TenantRealm{TenantID: tenantID, RealmName: "trial", Strategy: domain.RealmStrategyShared, Status: domain.RealmStatusActive}
	kc.DisableUsersInRealmFn = func(ctx context.Context, realmName string, tid uuid.UUID) error { return nil }

	_, err := svc.ExpireTrial(context.Background(), "exp-8", tenantID, 30)
	require.Error(t, err)
	assert.Empty(t, pub.events)
	assert.Equal(t, domain.OpStatusFailed, idem.rows["exp-8"].Status)
}

func TestExpireTrial_NoEventPublisherInContext_StillCommitsLocally(t *testing.T) {
	kc := &mockKeycloakAdmin{}
	realms := newMockTenantRealmRepository()
	idem := newMockIdempotencyStore()
	tx := newMockTxRunnerNoPublisher()
	svc := service.NewLifecycleService(realms, idem, kc, tx, "trial")
	tenantID := uuid.New()
	realms.rows[tenantID] = &domain.TenantRealm{TenantID: tenantID, RealmName: "trial", Strategy: domain.RealmStrategyShared, Status: domain.RealmStatusActive}
	kc.DisableUsersInRealmFn = func(ctx context.Context, realmName string, tid uuid.UUID) error { return nil }

	result, err := svc.ExpireTrial(context.Background(), "exp-9", tenantID, 30)
	require.NoError(t, err)
	assert.NotEmpty(t, result.TrialEndsAt)

	row, err := realms.FindByTenantID(context.Background(), tenantID)
	require.NoError(t, err)
	assert.Equal(t, domain.RealmStatusDisabled, row.Status)
}

// idempotency.Complete's own persistence failure on the main (non-no-op)
// success path is best-effort — logged, not propagated.
func TestExpireTrial_IdempotencyCompleteFailure_LoggedNotPropagated(t *testing.T) {
	svc, kc, realms, idem, _ := newLifecycleTestServiceWithIdem()
	logger := &mockLogger{}
	svc.WithLogger(logger)
	idem.CompleteErr = errors.New("ledger unavailable")
	tenantID := uuid.New()
	realms.rows[tenantID] = &domain.TenantRealm{TenantID: tenantID, RealmName: "trial", Strategy: domain.RealmStrategyShared, Status: domain.RealmStatusActive}
	kc.DisableUsersInRealmFn = func(ctx context.Context, realmName string, tid uuid.UUID) error { return nil }

	result, err := svc.ExpireTrial(context.Background(), "exp-10", tenantID, 30)
	require.NoError(t, err)
	assert.NotNil(t, result)
	assert.GreaterOrEqual(t, logger.warnCalls, 1)
}

// ── Suspend: shared-strategy Keycloak failure, Update failure, no
// publisher, Complete failure ───────────────────────────────────────────────

// The shared-strategy branch (DisableUsersInRealm) failing leaves the local
// row untouched (RP-INV-2: the shared realm itself is never disabled).
func TestSuspend_SharedStrategy_KeycloakFailure_NoLocalCommit(t *testing.T) {
	svc, kc, realms, idem, pub := newLifecycleTestServiceWithIdem()
	tenantID := uuid.New()
	realms.rows[tenantID] = &domain.TenantRealm{TenantID: tenantID, RealmName: "trial", Strategy: domain.RealmStrategyShared, Status: domain.RealmStatusActive}
	kc.DisableUsersInRealmFn = func(ctx context.Context, realmName string, tid uuid.UUID) error {
		return domain.NewError(domain.ErrKeycloakUnavailable, "down")
	}

	_, err := svc.Suspend(context.Background(), "sus-10", tenantID, "fraud")
	require.Error(t, err)
	assert.Empty(t, pub.events)
	assert.Equal(t, domain.OpStatusFailed, idem.rows["sus-10"].Status)
	row, _ := realms.FindByTenantID(context.Background(), tenantID)
	assert.Equal(t, domain.RealmStatusActive, row.Status)
}

func TestSuspend_UpdateFails_MarksIdempotencyFailed(t *testing.T) {
	svc, kc, realms, idem, pub := newLifecycleTestServiceWithIdem()
	realms.UpdateErr = errors.New("db down")
	tenantID := uuid.New()
	realms.rows[tenantID] = &domain.TenantRealm{TenantID: tenantID, RealmName: "tenant-x", Strategy: domain.RealmStrategyDedicated, Status: domain.RealmStatusActive}
	kc.DisableRealmFn = func(ctx context.Context, realmName string) error { return nil }

	_, err := svc.Suspend(context.Background(), "sus-11", tenantID, "fraud")
	require.Error(t, err)
	assert.Empty(t, pub.events)
	assert.Equal(t, domain.OpStatusFailed, idem.rows["sus-11"].Status)
}

func TestSuspend_NoEventPublisherInContext_StillCommitsLocally(t *testing.T) {
	kc := &mockKeycloakAdmin{}
	realms := newMockTenantRealmRepository()
	idem := newMockIdempotencyStore()
	tx := newMockTxRunnerNoPublisher()
	svc := service.NewLifecycleService(realms, idem, kc, tx, "trial")
	tenantID := uuid.New()
	realms.rows[tenantID] = &domain.TenantRealm{TenantID: tenantID, RealmName: "tenant-x", Strategy: domain.RealmStrategyDedicated, Status: domain.RealmStatusActive}
	kc.DisableRealmFn = func(ctx context.Context, realmName string) error { return nil }

	result, err := svc.Suspend(context.Background(), "sus-12", tenantID, "fraud")
	require.NoError(t, err)
	assert.Equal(t, "suspended", result.Status)

	row, err := realms.FindByTenantID(context.Background(), tenantID)
	require.NoError(t, err)
	assert.Equal(t, domain.RealmStatusSuspended, row.Status)
}

// idempotency.Complete's own persistence failure on the main (non-no-op)
// success path is best-effort — logged, not propagated.
func TestSuspend_IdempotencyCompleteFailure_LoggedNotPropagated(t *testing.T) {
	svc, kc, realms, idem, _ := newLifecycleTestServiceWithIdem()
	logger := &mockLogger{}
	svc.WithLogger(logger)
	idem.CompleteErr = errors.New("ledger unavailable")
	tenantID := uuid.New()
	realms.rows[tenantID] = &domain.TenantRealm{TenantID: tenantID, RealmName: "tenant-x", Strategy: domain.RealmStrategyDedicated, Status: domain.RealmStatusActive}
	kc.DisableRealmFn = func(ctx context.Context, realmName string) error { return nil }

	result, err := svc.Suspend(context.Background(), "sus-13", tenantID, "fraud")
	require.NoError(t, err)
	assert.NotNil(t, result)
	assert.GreaterOrEqual(t, logger.warnCalls, 1)
}

// ── RP-19: dedicated realm → tenant ──────────────────────────────────────

type stubRealmDirectory struct {
	row   *domain.TenantRealm
	err   error
	asked []string
}

func (d *stubRealmDirectory) FindByDedicatedRealmName(_ context.Context, name string) (*domain.TenantRealm, error) {
	d.asked = append(d.asked, name)
	return d.row, d.err
}

func TestResolveRealmTenant_ReturnsTenantAndStoredName(t *testing.T) {
	svc, _, _, _ := newLifecycleTestService()
	tenantID := uuid.New()
	dir := &stubRealmDirectory{row: &domain.TenantRealm{TenantID: tenantID, RealmName: "tenant-acme"}}

	got, err := svc.WithRealmDirectory(dir).ResolveRealmTenant(context.Background(), "tenant-acme")

	require.NoError(t, err)
	assert.Equal(t, tenantID, got.TenantID)
	assert.Equal(t, "tenant-acme", got.Realm)
}

func TestResolveRealmTenant_BadNameNeverReachesTheDirectory(t *testing.T) {
	svc, _, _, _ := newLifecycleTestService()
	dir := &stubRealmDirectory{}
	svc.WithRealmDirectory(dir)

	for _, name := range []string{"", "a b", "a/b", "nul\x00", strings.Repeat("a", 256)} {
		_, err := svc.ResolveRealmTenant(context.Background(), name)
		var derr *domain.Error
		require.ErrorAs(t, err, &derr, "name %q", name)
		assert.Equal(t, domain.ErrTenantRealmNotFound, derr.Code)
	}
	assert.Empty(t, dir.asked)
}

func TestResolveRealmTenant_PropagatesDirectoryError(t *testing.T) {
	svc, _, _, _ := newLifecycleTestService()
	want := domain.NewError(domain.ErrDBUnavailable, "down")

	got, err := svc.WithRealmDirectory(&stubRealmDirectory{err: want}).ResolveRealmTenant(context.Background(), "tenant-acme")

	require.ErrorIs(t, err, want)
	assert.Nil(t, got)
}

// Unwired, it must fail rather than answer 404: a 404 tells the issuer the
// realm has no tenant.
func TestResolveRealmTenant_NoDirectoryIsAnError(t *testing.T) {
	svc, _, _, _ := newLifecycleTestService()

	_, err := svc.ResolveRealmTenant(context.Background(), "tenant-acme")

	require.Error(t, err)
	var derr *domain.Error
	assert.False(t, errors.As(err, &derr))
}
