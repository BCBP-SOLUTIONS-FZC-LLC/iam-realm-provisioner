package unit_test

import (
	"context"
	"errors"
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

// Once Drain has begun, RP-4's welcome emails are sent in the request
// rather than in a goroutine nobody would wait for.
func TestRevertConversion_EmailsInlineWhileDraining(t *testing.T) {
	svc, kc, realms, _, _ := newProvisioningTestService(t)
	tenantID := uuid.New()
	convertedAt := time.Now().UTC().Add(-time.Hour)
	seedDedicatedRealm(realms, tenantID, &convertedAt)
	user := uuid.New()
	kc.ListUsersByTenantFn = func(ctx context.Context, realmName string, tid uuid.UUID) ([]uuid.UUID, error) {
		return []uuid.UUID{user}, nil
	}
	kc.MigrateUserFn = func(ctx context.Context, src, dst string, uid uuid.UUID) (bool, error) { return false, nil }
	kc.DeleteRealmIfExistsFn = func(ctx context.Context, realmName string) error { return nil }
	sent := 0
	kc.SendActionsEmailFn = func(ctx context.Context, realmName string, uid uuid.UUID, actions []string, lifespan time.Duration, link *port.ActionLink) error {
		sent++
		return nil
	}
	require.NoError(t, svc.Drain(context.Background()))
	_, err := svc.RevertConversion(context.Background(), "rev-draining", tenantID, "", 7, 14)
	require.NoError(t, err)
	assert.Equal(t, 1, sent, "sent before RevertConversion returned")
}
