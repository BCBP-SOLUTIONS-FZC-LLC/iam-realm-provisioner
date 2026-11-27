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

// A MigrateUser failure that left the target untouched, before any user
// reached the new realm, tears the realm down (no orphan realm if the
// caller never retries); once a user is in, or when the failure may have
// left the user only in the target, the realm is kept.
func TestConvert_MigrationFailure_TeardownOnlyWhileTargetEmpty(t *testing.T) {
	untouched := errors.Join(domain.NewError(domain.ErrKeycloakUnavailable, "get credentials failed"), port.ErrTargetUntouched)
	ambiguous := domain.NewError(domain.ErrKeycloakUnavailable, "restore also failed")
	for _, tc := range []struct {
		name       string
		failAt     int // index of the failing user
		err        error
		wantDelete bool
	}{
		{"first user, target untouched", 0, untouched, true},
		{"first user, ambiguous", 0, ambiguous, false},
		{"second user, target untouched", 1, untouched, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			svc, kc, realms, _, _ := newProvisioningTestService(t)
			tenantID := uuid.New()
			seedSharedRealm(realms, tenantID)
			stubConvertKeycloak(kc)
			users := []uuid.UUID{uuid.New(), uuid.New()}
			kc.ListUsersByTenantFn = func(ctx context.Context, realmName string, tid uuid.UUID) ([]uuid.UUID, error) {
				return users, nil
			}
			kc.MigrateUserFn = func(ctx context.Context, src, dst string, uid uuid.UUID) (bool, error) {
				if uid == users[tc.failAt] {
					return false, tc.err
				}
				return false, nil
			}
			deleted := false
			kc.DeleteRealmIfExistsFn = func(ctx context.Context, realmName string) error {
				deleted = true
				return nil
			}
			_, err := svc.Convert(context.Background(), "conv-key-teardown-"+tc.name, tenantID, service.ConvertRequest{Plan: "pro"})
			require.Error(t, err)
			assert.Equal(t, tc.wantDelete, deleted)
		})
	}
}

// Once Drain has begun, no new conversion starts (a WaitGroup must not be
// Added to while Wait runs): the caller is told to retry.
func TestConvert_RefusedWhileDraining(t *testing.T) {
	svc, kc, realms, idem, _ := newProvisioningTestService(t)
	tenantID := uuid.New()
	seedSharedRealm(realms, tenantID)
	stubConvertKeycloak(kc)
	require.NoError(t, svc.Drain(context.Background()))
	_, err := svc.Convert(context.Background(), "conv-key-draining", tenantID, service.ConvertRequest{Plan: "pro"})
	var de *domain.Error
	require.ErrorAs(t, err, &de)
	assert.Equal(t, domain.ErrOperationInProgress, de.Code)
	assert.Equal(t, domain.OpStatusFailed, idem.rows["conv-key-draining"].Status, "the key is reclaimable by the retry")
}

// Once Drain has begun, no new revert starts (RP-4 runs detached like RP-3,
// so a WaitGroup must not be Added to while Wait runs): the caller is told
// to retry, and the key is reclaimable. Keycloak is never touched.
func TestRevertConversion_RefusedWhileDraining(t *testing.T) {
	svc, _, realms, idem, _ := newProvisioningTestService(t)
	tenantID := uuid.New()
	convertedAt := time.Now().UTC().Add(-time.Hour)
	seedDedicatedRealm(realms, tenantID, &convertedAt)
	require.NoError(t, svc.Drain(context.Background()))
	_, err := svc.RevertConversion(context.Background(), "rev-draining", tenantID, 7, 14)
	var de *domain.Error
	require.ErrorAs(t, err, &de)
	assert.Equal(t, domain.ErrOperationInProgress, de.Code)
	assert.Equal(t, domain.OpStatusFailed, idem.rows["rev-draining"].Status, "the key is reclaimable by the retry")
}

// Once Drain begins while a revert is mid-flight, the revert still finishes
// and its welcome emails go out inline, not in a goroutine nobody would
// wait for.
func TestRevertConversion_DrainMidFlight_EmailsInline(t *testing.T) {
	svc, kc, realms, idem, _ := newProvisioningTestService(t)
	tenantID := uuid.New()
	convertedAt := time.Now().UTC().Add(-time.Hour)
	seedDedicatedRealm(realms, tenantID, &convertedAt)
	user := uuid.New()
	kc.ListUsersByTenantFn = func(ctx context.Context, realmName string, tid uuid.UUID) ([]uuid.UUID, error) {
		return []uuid.UUID{user}, nil
	}
	started, release := make(chan struct{}), make(chan struct{})
	kc.MigrateUserFn = func(ctx context.Context, src, dst string, uid uuid.UUID) (bool, error) {
		close(started)
		<-release
		return false, nil
	}
	kc.DeleteRealmIfExistsFn = func(ctx context.Context, realmName string) error { return nil }
	var sent atomic.Int32
	kc.SendActionsEmailFn = func(ctx context.Context, realmName string, uid uuid.UUID, actions []string, lifespan time.Duration, link *port.ActionLink) error {
		sent.Add(1)
		return nil
	}

	errc := make(chan error, 1)
	go func() {
		_, err := svc.RevertConversion(context.Background(), "rev-drain-mid", tenantID, 7, 14)
		errc <- err
	}()
	<-started
	drained := make(chan error, 1)
	go func() { drained <- svc.Drain(context.Background()) }()
	// Release the revert only once draining is visible, so its post-commit
	// track() is refused and the emails take the inline path: a probe
	// revert for an unknown tenant is refused 409 operation_in_progress only
	// once Drain has begun (before that it fails 404 on the lookup).
	require.Eventually(t, func() bool {
		_, err := svc.RevertConversion(context.Background(), "probe-"+uuid.NewString(), uuid.New(), 7, 14)
		var de *domain.Error
		return errors.As(err, &de) && de.Code == domain.ErrOperationInProgress
	}, 2*time.Second, time.Millisecond)
	// Drain must wait for the in-flight revert.
	select {
	case <-drained:
		t.Fatal("Drain returned while the revert was still running")
	default:
	}
	close(release)
	require.NoError(t, <-errc)
	require.NoError(t, <-drained)
	assert.Equal(t, int32(1), sent.Load(), "sent inline before the revert returned")
	assert.Equal(t, domain.OpStatusSucceeded, idem.rows["rev-drain-mid"].Status)
}
