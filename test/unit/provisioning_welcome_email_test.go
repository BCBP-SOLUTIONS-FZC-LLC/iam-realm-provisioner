package unit_test

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/iam-realm-provisioner/internal/core/port"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/iam-realm-provisioner/internal/core/service"
)

// fakeWorkspaceResolver answers PUB-1 with realms in turn, repeating the
// last one, and records how often it was asked.
type fakeWorkspaceResolver struct {
	mu      sync.Mutex
	answers []string
	calls   int
}

func (f *fakeWorkspaceResolver) ResolveWorkspaceRealm(_ context.Context, slug string) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	i := min(f.calls-1, len(f.answers)-1)
	return f.answers[i], nil
}

func (f *fakeWorkspaceResolver) callCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls
}

// convertWithOneUser runs a successful RP-3 for a tenant with one user and
// returns a channel that receives the time the welcome email was sent.
func convertWithOneUser(t *testing.T, svc *service.ProvisioningService, kc *mockKeycloakAdmin, realms *mockTenantRealmRepository, key string) <-chan time.Time {
	t.Helper()
	tenantID := uuid.New()
	seedSharedRealm(realms, tenantID)
	stubConvertKeycloak(kc)
	user := uuid.New()
	kc.ListUsersByTenantFn = func(ctx context.Context, realmName string, tid uuid.UUID) ([]uuid.UUID, error) {
		return []uuid.UUID{user}, nil
	}
	kc.MigrateUserFn = func(ctx context.Context, src, dst string, uid uuid.UUID) (bool, error) { return false, nil }
	sent := make(chan time.Time, 1)
	kc.SendActionsEmailFn = func(ctx context.Context, realmName string, uid uuid.UUID, actions []string, lifespan time.Duration, link *port.ActionLink) error {
		assert.Equal(t, "tenant-acme", realmName)
		sent <- time.Now()
		return nil
	}
	_, err := svc.Convert(context.Background(), key, tenantID, service.ConvertRequest{Plan: "pro"})
	require.NoError(t, err)
	return sent
}

// RP-D27: the welcome emails wait until PUB-1 names the new realm, so a
// link clicked at once never opens the old trial realm.
func TestConvert_WelcomeEmailWaitsForPUB1Switch(t *testing.T) {
	svc, kc, realms, _, _ := newProvisioningTestService(t)
	pub1 := &fakeWorkspaceResolver{answers: []string{"trial", "trial", "tenant-acme"}}
	svc.WithWorkspaceResolver(pub1, 5*time.Second, 10*time.Millisecond)
	sent := convertWithOneUser(t, svc, kc, realms, "conv-key-pub1-switch")
	select {
	case <-sent:
	case <-time.After(3 * time.Second):
		t.Fatal("welcome email not sent after PUB-1 switched")
	}
	assert.Equal(t, 3, pub1.callCount(), "sent only once PUB-1 answered the new realm")
}

// PUB-1 that never switches delays the emails by the wait, never drops them.
func TestConvert_WelcomeEmailSentWhenPUB1WaitIsSpent(t *testing.T) {
	svc, kc, realms, _, _ := newProvisioningTestService(t)
	pub1 := &fakeWorkspaceResolver{answers: []string{"trial"}}
	const wait = 100 * time.Millisecond
	svc.WithWorkspaceResolver(pub1, wait, 10*time.Millisecond)
	start := time.Now()
	sent := convertWithOneUser(t, svc, kc, realms, "conv-key-pub1-timeout")
	select {
	case at := <-sent:
		assert.GreaterOrEqual(t, at.Sub(start), wait)
	case <-time.After(3 * time.Second):
		t.Fatal("welcome email not sent after the PUB-1 wait was spent")
	}
}

// At shutdown the wait stops and the emails go at once, so Drain is not
// held for the whole wait.
func TestConvert_WelcomeEmailWaitStopsAtDrain(t *testing.T) {
	svc, kc, realms, _, _ := newProvisioningTestService(t)
	svc.WithWorkspaceResolver(&fakeWorkspaceResolver{answers: []string{"trial"}}, time.Hour, 10*time.Millisecond)
	sent := convertWithOneUser(t, svc, kc, realms, "conv-key-pub1-drain")
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	require.NoError(t, svc.Drain(ctx))
	select {
	case <-sent:
	default:
		t.Fatal("Drain returned before the welcome email was sent")
	}
}

// RP-4: the emails wait for PUB-1 to name the shared realm again (O&M
// resets it when it projects TrialReactivated, LLD §16 RP-14).
func TestRevertConversion_WelcomeEmailWaitsForPUB1Switch(t *testing.T) {
	svc, kc, realms, _, _ := newProvisioningTestService(t)
	pub1 := &fakeWorkspaceResolver{answers: []string{"tenant-acme", "tenant-acme", "trial"}}
	svc.WithWorkspaceResolver(pub1, 5*time.Second, 10*time.Millisecond)
	tenantID := uuid.New()
	convertedAt := time.Now().UTC().Add(-time.Hour)
	seedDedicatedRealm(realms, tenantID, &convertedAt)
	slug := "acme"
	realms.rows[tenantID].TenantSlug = &slug
	kc.ListUsersByTenantFn = func(ctx context.Context, realmName string, tid uuid.UUID) ([]uuid.UUID, error) {
		return []uuid.UUID{uuid.New()}, nil
	}
	kc.MigrateUserFn = func(ctx context.Context, src, dst string, uid uuid.UUID) (bool, error) { return false, nil }
	kc.DeleteRealmIfExistsFn = func(ctx context.Context, realmName string) error { return nil }
	sent := make(chan string, 1)
	kc.SendActionsEmailFn = func(ctx context.Context, realmName string, uid uuid.UUID, actions []string, lifespan time.Duration, link *port.ActionLink) error {
		sent <- realmName
		return nil
	}
	_, err := svc.RevertConversion(context.Background(), "rev-pub1-switch", tenantID, "", 7, 14)
	require.NoError(t, err)
	select {
	case realm := <-sent:
		assert.Equal(t, "trial", realm)
	case <-time.After(3 * time.Second):
		t.Fatal("welcome email not sent after PUB-1 switched back")
	}
	assert.Equal(t, 3, pub1.callCount(), "sent only once PUB-1 answered the shared realm")
}
