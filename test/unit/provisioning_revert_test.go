package unit_test

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/iam-realm-provisioner/internal/core/domain"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/iam-realm-provisioner/internal/core/port"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/iam-realm-provisioner/internal/core/service"
)

func seedDedicatedRealm(realms *mockTenantRealmRepository, tenantID uuid.UUID, convertedAt *time.Time) {
	shard := "kc-shard-1"
	realms.rows[tenantID] = &domain.TenantRealm{
		TenantID: tenantID, RealmName: "tenant-abcd1234", Strategy: domain.RealmStrategyDedicated,
		KeycloakShard: &shard, Status: domain.RealmStatusActive, ConvertedAt: convertedAt, RecordVersion: 1,
	}
}

// RP-4: within the revert window, RevertConversion migrates users back to
// the shared realm and tears down the dedicated realm.
func TestRevertConversion_Success(t *testing.T) {
	svc, kc, realms, _, pub := newProvisioningTestService(t)
	tenantID := uuid.New()
	convertedAt := time.Now().UTC().Add(-24 * time.Hour)
	seedDedicatedRealm(realms, tenantID, &convertedAt)

	user1 := uuid.New()
	var migratedFrom, migratedTo string
	var deletedRealm string
	kc.ListUsersByTenantFn = func(ctx context.Context, realmName string, tid uuid.UUID) ([]uuid.UUID, error) {
		// The dedicated realm lists the users to move back; "trial", after
		// the commit, the users to send the welcome email (G-2).
		assert.Contains(t, []string{"tenant-abcd1234", "trial"}, realmName)
		return []uuid.UUID{user1}, nil
	}
	var emailed []string
	kc.SendActionsEmailFn = func(ctx context.Context, realmName string, uid uuid.UUID, actions []string, lifespan time.Duration, link *port.ActionLink) error {
		assert.Equal(t, []string{"UPDATE_PASSWORD"}, actions)
		emailed = append(emailed, realmName+"/"+uid.String())
		return nil
	}
	kc.MigrateUserFn = func(ctx context.Context, sourceRealm, targetRealm string, uid uuid.UUID) (bool, error) {
		migratedFrom, migratedTo = sourceRealm, targetRealm
		return false, nil
	}
	kc.DeleteRealmIfExistsFn = func(ctx context.Context, realmName string) error {
		deletedRealm = realmName
		return nil
	}

	result, err := svc.RevertConversion(context.Background(), "rev-1", tenantID, 7, 14)
	require.NoError(t, err)
	assert.Equal(t, "trial", result.Realm)
	assert.Equal(t, "shared", result.Strategy)
	assert.Equal(t, "tenant-abcd1234", migratedFrom)
	assert.Equal(t, "trial", migratedTo)
	assert.Equal(t, "tenant-abcd1234", deletedRealm)
	require.NoError(t, svc.Drain(context.Background()), "the welcome emails run in the background")
	assert.Equal(t, []string{"trial/" + user1.String()}, emailed)

	row, err := realms.FindByTenantID(context.Background(), tenantID)
	require.NoError(t, err)
	assert.Equal(t, domain.RealmStrategyShared, row.Strategy)
	assert.Equal(t, "trial", row.RealmName)
	assert.Nil(t, row.KeycloakShard)
	assert.Nil(t, row.ConvertedAt)
	require.NotNil(t, row.TrialEndsAt)

	require.Len(t, pub.events, 1)
	assert.Equal(t, domain.EventTrialReactivated, pub.events[0].Type)
	assert.Equal(t, domain.TrialReactivatedReasonConversionRevert, pub.events[0].Data.(domain.TrialReactivatedPayload).Reason, "O&M tells a revert from a reactivation by it")
}

// §2.5/RP-17: RevertConversion deletes the dedicated realm (and the
// platform-automation client that lived in it), so the tenant must get a
// fresh tenant-scoped client minted back in the shared realm — otherwise
// the row would keep pointing at a client/realm that no longer exists.
func TestRevertConversion_Success_ReMintsSharedRealmServiceAccount(t *testing.T) {
	svc, kc, realms, _, _ := newProvisioningTestService(t)
	tenantID := uuid.New()
	convertedAt := time.Now().UTC().Add(-24 * time.Hour)
	seedDedicatedRealm(realms, tenantID, &convertedAt)
	kc.ListUsersByTenantFn = func(ctx context.Context, realmName string, tid uuid.UUID) ([]uuid.UUID, error) { return nil, nil }
	kc.DeleteRealmIfExistsFn = func(ctx context.Context, realmName string) error { return nil }
	var gotRealm, gotClientID string
	kc.CreateServiceAccountClientFn = func(ctx context.Context, realmName, clientID, jwksURL string) (uuid.UUID, bool, error) {
		gotRealm, gotClientID = realmName, clientID
		return uuid.New(), true, nil
	}

	_, err := svc.RevertConversion(context.Background(), "rev-remint", tenantID, 7, 14)
	require.NoError(t, err)
	assert.Equal(t, "trial", gotRealm)
	assert.Equal(t, "platform-automation-"+tenantID.String(), gotClientID)

	row, err := realms.FindByTenantID(context.Background(), tenantID)
	require.NoError(t, err)
	require.NotNil(t, row.ServiceAccountPrincipalID)
	require.NotNil(t, row.ServiceAccountKeycloakClientID)
	assert.Equal(t, "platform-automation-"+tenantID.String(), *row.ServiceAccountKeycloakClientID)
}

// A mint failure fails the whole revert — the local row is left untouched
// (still dedicated) rather than committing a revert with no working
// platform-automation credential.
func TestRevertConversion_MintPlatformAutomationFails_NoLocalCommit(t *testing.T) {
	svc, kc, realms, idem, pub := newProvisioningTestService(t)
	tenantID := uuid.New()
	convertedAt := time.Now().UTC().Add(-24 * time.Hour)
	seedDedicatedRealm(realms, tenantID, &convertedAt)
	kc.ListUsersByTenantFn = func(ctx context.Context, realmName string, tid uuid.UUID) ([]uuid.UUID, error) { return nil, nil }
	kc.DeleteRealmIfExistsFn = func(ctx context.Context, realmName string) error { return nil }
	kc.CreateServiceAccountClientFn = func(ctx context.Context, realmName, clientID, jwksURL string) (uuid.UUID, bool, error) {
		return uuid.Nil, false, domain.NewError(domain.ErrKeycloakUnavailable, "boom")
	}

	_, err := svc.RevertConversion(context.Background(), "rev-mint-fail", tenantID, 7, 14)
	require.Error(t, err)
	de, ok := err.(*domain.Error)
	require.True(t, ok)
	assert.Equal(t, domain.ErrConversionFailed, de.Code)
	assert.Empty(t, pub.events)
	assert.Equal(t, domain.OpStatusFailed, idem.rows["rev-mint-fail"].Status)

	row, err := realms.FindByTenantID(context.Background(), tenantID)
	require.NoError(t, err)
	assert.Equal(t, domain.RealmStrategyDedicated, row.Strategy, "row must be untouched on a mint failure")
}

func TestRevertConversion_NotDedicated_Returns400(t *testing.T) {
	svc, _, realms, idem, _ := newProvisioningTestService(t)
	tenantID := uuid.New()
	seedSharedRealm(realms, tenantID)

	_, err := svc.RevertConversion(context.Background(), "rev-2", tenantID, 7, 14)
	require.Error(t, err)
	de, ok := err.(*domain.Error)
	require.True(t, ok)
	assert.Equal(t, domain.ErrInvalidRequest, de.Code)
	assert.Equal(t, domain.OpStatusFailed, idem.rows["rev-2"].Status)
}

// RP-4: past the window (using .details.converted_at shape).
func TestRevertConversion_WindowExpired_ReturnsConvertedAtDetail(t *testing.T) {
	svc, _, realms, _, _ := newProvisioningTestService(t)
	tenantID := uuid.New()
	convertedAt := time.Now().UTC().AddDate(0, 0, -10)
	seedDedicatedRealm(realms, tenantID, &convertedAt)

	_, err := svc.RevertConversion(context.Background(), "rev-3", tenantID, 7, 14)
	require.Error(t, err)
	de, ok := err.(*domain.Error)
	require.True(t, ok)
	assert.Equal(t, domain.ErrRevertWindowExpired, de.Code)
	assert.Equal(t, 409, de.Status())
	require.NotNil(t, de.Details)
	assert.Equal(t, convertedAt.Format(time.RFC3339), de.Details["converted_at"])
}

// A dedicated tenant with no recorded ConvertedAt is treated as
// past-the-window (defensive — should never happen in practice) and the
// detail is an empty string rather than panicking on a nil dereference.
func TestRevertConversion_NilConvertedAt_TreatedAsExpired(t *testing.T) {
	svc, _, realms, _, _ := newProvisioningTestService(t)
	tenantID := uuid.New()
	seedDedicatedRealm(realms, tenantID, nil)

	_, err := svc.RevertConversion(context.Background(), "rev-4", tenantID, 7, 14)
	require.Error(t, err)
	de, ok := err.(*domain.Error)
	require.True(t, ok)
	assert.Equal(t, domain.ErrRevertWindowExpired, de.Code)
	assert.Equal(t, "", de.Details["converted_at"])
}

func TestRevertConversion_ListUsersFails_Returns502(t *testing.T) {
	svc, kc, realms, _, _ := newProvisioningTestService(t)
	tenantID := uuid.New()
	convertedAt := time.Now().UTC().Add(-time.Hour)
	seedDedicatedRealm(realms, tenantID, &convertedAt)
	kc.ListUsersByTenantFn = func(ctx context.Context, realmName string, tid uuid.UUID) ([]uuid.UUID, error) {
		return nil, domain.NewError(domain.ErrKeycloakUnavailable, "boom")
	}

	_, err := svc.RevertConversion(context.Background(), "rev-5", tenantID, 7, 14)
	require.Error(t, err)
	de, ok := err.(*domain.Error)
	require.True(t, ok)
	assert.Equal(t, domain.ErrConversionFailed, de.Code)
}

func TestRevertConversion_MigrateUserFails_Returns502(t *testing.T) {
	svc, kc, realms, _, pub := newProvisioningTestService(t)
	tenantID := uuid.New()
	convertedAt := time.Now().UTC().Add(-time.Hour)
	seedDedicatedRealm(realms, tenantID, &convertedAt)
	kc.ListUsersByTenantFn = func(ctx context.Context, realmName string, tid uuid.UUID) ([]uuid.UUID, error) {
		return []uuid.UUID{uuid.New()}, nil
	}
	kc.MigrateUserFn = func(ctx context.Context, sourceRealm, targetRealm string, uid uuid.UUID) (bool, error) {
		return false, domain.NewError(domain.ErrKeycloakUnavailable, "boom")
	}

	_, err := svc.RevertConversion(context.Background(), "rev-6", tenantID, 7, 14)
	require.Error(t, err)
	de, ok := err.(*domain.Error)
	require.True(t, ok)
	assert.Equal(t, domain.ErrConversionFailed, de.Code)
	assert.Empty(t, pub.events)

	row, err := realms.FindByTenantID(context.Background(), tenantID)
	require.NoError(t, err)
	assert.Equal(t, domain.RealmStrategyDedicated, row.Strategy, "row must be untouched on failure")
}

func TestRevertConversion_DeleteRealmFails_PropagatesRawError(t *testing.T) {
	svc, kc, realms, idem, _ := newProvisioningTestService(t)
	tenantID := uuid.New()
	convertedAt := time.Now().UTC().Add(-time.Hour)
	seedDedicatedRealm(realms, tenantID, &convertedAt)
	kc.ListUsersByTenantFn = func(ctx context.Context, realmName string, tid uuid.UUID) ([]uuid.UUID, error) {
		return nil, nil
	}
	deleteErr := domain.NewError(domain.ErrKeycloakUnavailable, "delete failed")
	kc.DeleteRealmIfExistsFn = func(ctx context.Context, realmName string) error { return deleteErr }

	_, err := svc.RevertConversion(context.Background(), "rev-7", tenantID, 7, 14)
	require.Error(t, err)
	assert.Same(t, deleteErr, err)
	assert.Equal(t, domain.OpStatusFailed, idem.rows["rev-7"].Status)
}

// CRITICAL (§9.1): a retry after DeleteRealmIfExists succeeded but the
// local commit failed (see TestRevertConversion_UpdateFails_MarksIdempotencyFailed)
// must resume rather than getting permanently stuck — the local row still
// says Strategy=dedicated pointing at a realm that no longer exists in
// Keycloak. ListUsersByTenant returning ErrTenantRealmNotFound is the
// signal that migration and deletion already happened; the retry must
// skip straight to fixing up the local row, never re-attempt MigrateUser
// or DeleteRealmIfExists against the now-absent realm.
func TestRevertConversion_DedicatedRealmAlreadyGone_ResumesToLocalCommit(t *testing.T) {
	svc, kc, realms, _, pub := newProvisioningTestService(t)
	tenantID := uuid.New()
	convertedAt := time.Now().UTC().Add(-time.Hour)
	seedDedicatedRealm(realms, tenantID, &convertedAt)
	kc.ListUsersByTenantFn = func(ctx context.Context, realmName string, tid uuid.UUID) ([]uuid.UUID, error) {
		return nil, domain.NewError(domain.ErrTenantRealmNotFound, "keycloak realm not found")
	}
	kc.MigrateUserFn = func(ctx context.Context, sourceRealm, targetRealm string, uid uuid.UUID) (bool, error) {
		t.Fatal("must not attempt to migrate users out of a realm that no longer exists")
		return false, nil
	}
	kc.DeleteRealmIfExistsFn = func(ctx context.Context, realmName string) error {
		t.Fatal("must not re-attempt deleting a realm that is already gone")
		return nil
	}

	result, err := svc.RevertConversion(context.Background(), "rev-resume", tenantID, 7, 14)
	require.NoError(t, err)
	assert.Equal(t, "shared", result.Strategy)

	row, err := realms.FindByTenantID(context.Background(), tenantID)
	require.NoError(t, err)
	assert.Equal(t, domain.RealmStrategyShared, row.Strategy)
	assert.Equal(t, "trial", row.RealmName)
	require.Len(t, pub.events, 1)
	assert.Equal(t, domain.EventTrialReactivated, pub.events[0].Type)
}

func TestRevertConversion_IdempotentReplay(t *testing.T) {
	svc, kc, realms, _, _ := newProvisioningTestService(t)
	tenantID := uuid.New()
	convertedAt := time.Now().UTC().Add(-time.Hour)
	seedDedicatedRealm(realms, tenantID, &convertedAt)
	calls := 0
	kc.ListUsersByTenantFn = func(ctx context.Context, realmName string, tid uuid.UUID) ([]uuid.UUID, error) {
		calls++
		return nil, nil
	}
	kc.DeleteRealmIfExistsFn = func(ctx context.Context, realmName string) error { return nil }

	first, err := svc.RevertConversion(context.Background(), "rev-8", tenantID, 7, 14)
	require.NoError(t, err)
	second, err := svc.RevertConversion(context.Background(), "rev-8", tenantID, 7, 14)
	require.NoError(t, err)
	require.NoError(t, svc.Drain(context.Background()))
	assert.Equal(t, 2, calls, "the first run lists the users to move back and, after commit, the users to email; the replay neither")
	assert.Equal(t, first, second)
}

func TestRevertConversion_TenantNotFound(t *testing.T) {
	svc, _, _, idem, _ := newProvisioningTestService(t)
	tenantID := uuid.New()

	_, err := svc.RevertConversion(context.Background(), "rev-9", tenantID, 7, 14)
	require.Error(t, err)
	assert.Equal(t, domain.OpStatusFailed, idem.rows["rev-9"].Status)
}

// A hard ledger failure from idempotency.Begin propagates immediately — no
// tenant lookup, no Keycloak calls.
func TestRevertConversion_BeginError_Propagates(t *testing.T) {
	svc, kc, _, idem, _ := newProvisioningTestService(t)
	idem.BeginErr = errors.New("ledger unavailable")
	kc.ListUsersByTenantFn = func(ctx context.Context, realmName string, tid uuid.UUID) ([]uuid.UUID, error) {
		t.Fatal("Keycloak must not be called when Begin itself fails")
		return nil, nil
	}

	_, err := svc.RevertConversion(context.Background(), "rev-10", uuid.New(), 7, 14)
	require.Error(t, err)
}

// The local-commit tx's realms.Update failing (after the dedicated realm
// was already deleted and its users migrated back) marks the idempotency
// key failed and enqueues no events.
func TestRevertConversion_UpdateFails_MarksIdempotencyFailed(t *testing.T) {
	svc, kc, realms, idem, pub := newProvisioningTestService(t)
	realms.UpdateErr = errors.New("db down")
	tenantID := uuid.New()
	convertedAt := time.Now().UTC().Add(-time.Hour)
	seedDedicatedRealm(realms, tenantID, &convertedAt)
	kc.ListUsersByTenantFn = func(ctx context.Context, realmName string, tid uuid.UUID) ([]uuid.UUID, error) { return nil, nil }
	kc.DeleteRealmIfExistsFn = func(ctx context.Context, realmName string) error { return nil }

	_, err := svc.RevertConversion(context.Background(), "rev-11", tenantID, 7, 14)
	require.Error(t, err)
	assert.Empty(t, pub.events)
	assert.Equal(t, domain.OpStatusFailed, idem.rows["rev-11"].Status)
}

// When the tx runner wires no event publisher into ctx, the local commit
// still lands and the call still succeeds — just with no event enqueued.
func TestRevertConversion_NoEventPublisherInContext_StillCommitsLocally(t *testing.T) {
	kc := &mockKeycloakAdmin{}
	ts := wirePlatformAutomationHappyPath(kc)
	realms := newMockTenantRealmRepository()
	idem := newMockIdempotencyStore()
	tx := newMockTxRunnerNoPublisher()
	svc := service.NewProvisioningService(realms, idem, kc, ts, tx, &mockPendingAuditEntryRepository{}, "trial", nil).WithShardLoads(realms)
	tenantID := uuid.New()
	convertedAt := time.Now().UTC().Add(-time.Hour)
	seedDedicatedRealm(realms, tenantID, &convertedAt)
	kc.ListUsersByTenantFn = func(ctx context.Context, realmName string, tid uuid.UUID) ([]uuid.UUID, error) { return nil, nil }
	kc.DeleteRealmIfExistsFn = func(ctx context.Context, realmName string) error { return nil }

	result, err := svc.RevertConversion(context.Background(), "rev-12", tenantID, 7, 14)
	require.NoError(t, err)
	assert.Equal(t, "shared", result.Strategy)

	row, err := realms.FindByTenantID(context.Background(), tenantID)
	require.NoError(t, err)
	assert.Equal(t, domain.RealmStrategyShared, row.Strategy)
}

// RP-D32: RP-4 records its `succeeded` ledger row inside the revert's own
// transaction, so a ledger failure fails the revert's local commit (the
// real transaction rolls back — test/postgres pins that) instead of being
// logged while the tenant is reverted. The key is left failed, and the
// caller's same-key retry resumes the revert: the dedicated realm is
// already gone, so it goes straight to the local commit, which now records
// the 200 that every later retry replays.
func TestRevertConversion_LedgerWriteFails_FailsTheRevertAndRetryResumes(t *testing.T) {
	svc, kc, realms, idem, pub := newProvisioningTestService(t)
	idem.CompleteErr = errors.New("ledger unavailable")
	tenantID := uuid.New()
	convertedAt := time.Now().UTC().Add(-time.Hour)
	seedDedicatedRealm(realms, tenantID, &convertedAt)
	realmGone := false
	kc.ListUsersByTenantFn = func(ctx context.Context, realmName string, tid uuid.UUID) ([]uuid.UUID, error) {
		if realmGone && realmName == "tenant-abcd1234" {
			return nil, domain.NewError(domain.ErrTenantRealmNotFound, "realm not found")
		}
		return nil, nil
	}
	kc.DeleteRealmIfExistsFn = func(ctx context.Context, realmName string) error {
		realmGone = true
		return nil
	}

	_, err := svc.RevertConversion(context.Background(), "rev-13", tenantID, 7, 14)
	require.Error(t, err, "a revert whose ledger row cannot be written is not reported as done")
	assert.Equal(t, domain.OpStatusFailed, idem.rows["rev-13"].Status, "the key is reclaimable by the retry")

	// The mock transaction does not roll back; reset the row as Postgres
	// would have left it (still dedicated), with the realm already deleted.
	seedDedicatedRealm(realms, tenantID, &convertedAt)
	pub.events = nil
	idem.CompleteErr = nil

	result, err := svc.RevertConversion(context.Background(), "rev-13", tenantID, 7, 14)
	require.NoError(t, err, "the retry resumes the revert and commits it")
	assert.Equal(t, string(domain.RealmStrategyShared), result.Strategy)
	assert.Equal(t, domain.OpStatusSucceeded, idem.rows["rev-13"].Status)
	require.Len(t, pub.events, 1, "TrialReactivated is emitted by the commit that lands, once")

	replay, err := svc.RevertConversion(context.Background(), "rev-13", tenantID, 7, 14)
	require.NoError(t, err, "every later retry replays the stored 200")
	assert.Equal(t, result, replay)
	require.NoError(t, svc.Drain(context.Background()))
}

// R-1 (Billing compatibility check): RP-4 is O(users) Keycloak calls, so it
// runs detached from the request like RP-3. Users × per-user delay here
// outlast the request: the first call answers 409 operation_in_progress,
// the revert completes in the background (realm shared, every user moved,
// TrialReactivated{conversion_revert} emitted once), and a retry with the
// same key replays the stored 200 without running anything twice.
func TestRevertConversion_RequestDoneFirst_ReturnsInProgress_RevertCompletes(t *testing.T) {
	svc, kc, realms, idem, pub := newProvisioningTestService(t)
	tenantID := uuid.New()
	convertedAt := time.Now().UTC().Add(-time.Hour)
	seedDedicatedRealm(realms, tenantID, &convertedAt)

	users := []uuid.UUID{uuid.New(), uuid.New(), uuid.New()}
	listed := 0
	kc.ListUsersByTenantFn = func(ctx context.Context, realmName string, tid uuid.UUID) ([]uuid.UUID, error) {
		listed++
		return users, nil
	}
	var migrated atomic.Int32
	kc.MigrateUserFn = func(ctx context.Context, src, dst string, uid uuid.UUID) (bool, error) {
		time.Sleep(20 * time.Millisecond) // users × delay > the request deadline below
		assert.NoError(t, ctx.Err(), "the migration must not run on the request's expired context")
		migrated.Add(1)
		return false, nil
	}
	deleted := 0
	kc.DeleteRealmIfExistsFn = func(ctx context.Context, realmName string) error {
		deleted++
		return nil
	}

	reqCtx, cancel := context.WithTimeout(context.Background(), 25*time.Millisecond)
	defer cancel()
	_, err := svc.RevertConversion(reqCtx, "rev-slow", tenantID, 7, 14)
	var de *domain.Error
	require.ErrorAs(t, err, &de)
	assert.Equal(t, domain.ErrOperationInProgress, de.Code)

	require.NoError(t, svc.Drain(context.Background()))
	assert.Equal(t, domain.OpStatusSucceeded, idem.rows["rev-slow"].Status, "the detached revert finished and recorded its outcome")
	row, err := realms.FindByTenantID(context.Background(), tenantID)
	require.NoError(t, err)
	assert.Equal(t, domain.RealmStrategyShared, row.Strategy)
	assert.Equal(t, int32(len(users)), migrated.Load())
	require.Len(t, pub.events, 1)
	assert.Equal(t, domain.EventTrialReactivated, pub.events[0].Type)
	assert.Equal(t, domain.TrialReactivatedReasonConversionRevert, pub.events[0].Data.(domain.TrialReactivatedPayload).Reason)

	listedBefore := listed
	result, err := svc.RevertConversion(context.Background(), "rev-slow", tenantID, 7, 14)
	require.NoError(t, err, "the retry replays the stored result")
	assert.Equal(t, "trial", result.Realm)
	assert.Equal(t, string(domain.RealmStrategyShared), result.Strategy)
	require.NoError(t, svc.Drain(context.Background()))
	assert.Equal(t, listedBefore, listed, "the replay touches Keycloak not at all")
	assert.Equal(t, int32(len(users)), migrated.Load())
	assert.Equal(t, 1, deleted)
	assert.Len(t, pub.events, 1, "TrialReactivated is emitted once")
}

// A revert longer than its own budget is cut off and recorded failed
// (retryable), never left in_progress.
func TestRevertConversion_DetachedBudgetExceeded_FailsTheKey(t *testing.T) {
	svc, kc, realms, idem, _ := newProvisioningTestService(t)
	svc.WithConvertTimeout(50 * time.Millisecond)
	tenantID := uuid.New()
	convertedAt := time.Now().UTC().Add(-time.Hour)
	seedDedicatedRealm(realms, tenantID, &convertedAt)
	kc.ListUsersByTenantFn = func(ctx context.Context, realmName string, tid uuid.UUID) ([]uuid.UUID, error) {
		<-ctx.Done()
		return nil, ctx.Err()
	}

	_, err := svc.RevertConversion(context.Background(), "rev-budget", tenantID, 7, 14)
	require.Error(t, err)
	assert.Equal(t, domain.OpStatusFailed, idem.rows["rev-budget"].Status)
}

// A panic inside the detached revert must not crash the process: it is
// recovered, the key is recorded failed (retryable) and the caller gets an
// error.
func TestRevertConversion_DetachedPanic_RecoveredAndFailsTheKey(t *testing.T) {
	svc, kc, realms, idem, _ := newProvisioningTestService(t)
	tenantID := uuid.New()
	convertedAt := time.Now().UTC().Add(-time.Hour)
	seedDedicatedRealm(realms, tenantID, &convertedAt)
	kc.ListUsersByTenantFn = func(ctx context.Context, realmName string, tid uuid.UUID) ([]uuid.UUID, error) {
		panic("keycloak adapter bug")
	}

	_, err := svc.RevertConversion(context.Background(), "rev-panic", tenantID, 7, 14)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "keycloak adapter bug")
	assert.Equal(t, domain.OpStatusFailed, idem.rows["rev-panic"].Status)
	require.NoError(t, svc.Drain(context.Background()))
}
