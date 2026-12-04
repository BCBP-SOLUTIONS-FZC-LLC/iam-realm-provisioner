package unit_test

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

// A4: the owner holds requires-mfa from creation, so the first sign-in
// enrolls TOTP without waiting for O&M's TenantRoleGranted.

func TestProvisionTrial_AssignsRequiresMFAToOwner(t *testing.T) {
	svc, kc, _, _, _ := newProvisioningTestService(t)
	ownerID := uuid.New()
	kc.CreateTrialUserFn = func(ctx context.Context, req port.CreateUserRequest) (uuid.UUID, error) { return ownerID, nil }
	var gotRealm string
	var gotUser uuid.UUID
	kc.AssignRequiresMFAFn = func(ctx context.Context, realmName string, userID uuid.UUID) error {
		gotRealm, gotUser = realmName, userID
		return nil
	}

	_, err := svc.ProvisionTrial(context.Background(), "mfa-1", service.ProvisionTrialRequest{
		Terms: validTerms(), TenantID: uuid.New(), TenantSlug: "acme", AdminEmail: "o@acme.example", AdminName: "O",
	})
	require.NoError(t, err)
	assert.Equal(t, "trial", gotRealm)
	assert.Equal(t, ownerID, gotUser)
}

func TestProvisionTrial_AssignRequiresMFAFails_NoLocalCommit(t *testing.T) {
	svc, kc, realms, idem, pub := newProvisioningTestService(t)
	tenantID := uuid.New()
	kc.CreateTrialUserFn = func(ctx context.Context, req port.CreateUserRequest) (uuid.UUID, error) { return uuid.New(), nil }
	kc.AssignRequiresMFAFn = func(ctx context.Context, realmName string, userID uuid.UUID) error {
		return domain.NewError(domain.ErrKeycloakUnavailable, "boom")
	}

	_, err := svc.ProvisionTrial(context.Background(), "mfa-2", service.ProvisionTrialRequest{
		Terms: validTerms(), TenantID: tenantID, TenantSlug: "acme", AdminEmail: "o@acme.example", AdminName: "O",
	})
	require.Error(t, err)
	_, findErr := realms.FindByTenantID(context.Background(), tenantID)
	assert.Error(t, findErr, "no tenant_realms row without the MFA assignment")
	assert.Empty(t, pub.events)
	require.NotNil(t, idem.rows["mfa-2"])
	assert.Equal(t, domain.OpStatusFailed, idem.rows["mfa-2"].Status, "key reclaimable so a retry re-assigns")
}

func TestProvisionDirect_AssignsRequiresMFAToOwner(t *testing.T) {
	svc, kc, _, _, _ := newProvisioningTestService(t)
	ownerID := uuid.New()
	kc.CreateRealmFromTemplateFn = func(ctx context.Context, realmName, v string) error { return nil }
	kc.RegisterOIDCClientsFn = func(ctx context.Context, realmName, slug string) ([]string, error) {
		return []string{"tender-web"}, nil
	}
	kc.CreateInvitedUserFn = func(ctx context.Context, realmName string, req port.CreateUserRequest) (uuid.UUID, error) {
		return ownerID, nil
	}
	var gotRealm string
	var gotUser uuid.UUID
	kc.AssignRequiresMFAFn = func(ctx context.Context, realmName string, userID uuid.UUID) error {
		gotRealm, gotUser = realmName, userID
		return nil
	}

	_, err := svc.ProvisionDirect(context.Background(), "mfa-3", service.ProvisionDirectRequest{
		Terms: validTerms(), TenantID: uuid.New(), TenantSlug: "acme", AdminEmail: "o@acme.example", AdminName: "O",
	})
	require.NoError(t, err)
	assert.Equal(t, "tenant-acme", gotRealm)
	assert.Equal(t, ownerID, gotUser)
}

func TestProvisionDirect_AssignRequiresMFAFails_TeardownCalled(t *testing.T) {
	svc, kc, realms, _, _ := newProvisioningTestService(t)
	tenantID := uuid.New()
	var deleted string
	kc.CreateRealmFromTemplateFn = func(ctx context.Context, realmName, v string) error { return nil }
	kc.RegisterOIDCClientsFn = func(ctx context.Context, realmName, slug string) ([]string, error) {
		return []string{"tender-web"}, nil
	}
	kc.CreateInvitedUserFn = func(ctx context.Context, realmName string, req port.CreateUserRequest) (uuid.UUID, error) {
		return uuid.New(), nil
	}
	kc.AssignRequiresMFAFn = func(ctx context.Context, realmName string, userID uuid.UUID) error {
		return domain.NewError(domain.ErrKeycloakUnavailable, "boom")
	}
	kc.DeleteRealmIfExistsFn = func(ctx context.Context, realmName string) error { deleted = realmName; return nil }

	_, err := svc.ProvisionDirect(context.Background(), "mfa-4", service.ProvisionDirectRequest{
		Terms: validTerms(), TenantID: tenantID, TenantSlug: "acme", AdminEmail: "o@acme.example", AdminName: "O",
	})
	require.Error(t, err)
	assert.Equal(t, "tenant-acme", deleted)
	_, findErr := realms.FindByTenantID(context.Background(), tenantID)
	assert.Error(t, findErr)
}

// A resolved same-tenant email conflict (lost-response retry) resumes with
// the existing owner, who must get the role too: the first attempt may have
// died between creating the user and assigning it.
func TestProvisionTrial_ConflictResume_AssignsRequiresMFAToExistingOwner(t *testing.T) {
	svc, kc, _, _, _ := newProvisioningTestService(t)
	tenantID := uuid.New()
	existingID := uuid.New()
	kc.CreateTrialUserFn = func(ctx context.Context, req port.CreateUserRequest) (uuid.UUID, error) {
		return uuid.Nil, domain.NewError(domain.ErrUserEmailConflict, "exists")
	}
	kc.FindUserByEmailFn = func(ctx context.Context, realmName, email string) (*port.ExistingUser, error) {
		return &port.ExistingUser{ID: existingID, TenantID: tenantID}, nil
	}
	var gotUser uuid.UUID
	kc.AssignRequiresMFAFn = func(ctx context.Context, realmName string, userID uuid.UUID) error { gotUser = userID; return nil }

	_, err := svc.ProvisionTrial(context.Background(), "mfa-5", service.ProvisionTrialRequest{
		Terms: validTerms(), TenantID: tenantID, TenantSlug: "acme", AdminEmail: "o@acme.example", AdminName: "O",
	})
	require.NoError(t, err)
	assert.Equal(t, existingID, gotUser)
}

func TestProvisionDirect_ConflictResume_AssignsRequiresMFAToExistingOwner(t *testing.T) {
	svc, kc, _, _, _ := newProvisioningTestService(t)
	tenantID := uuid.New()
	existingID := uuid.New()
	kc.CreateRealmFromTemplateFn = func(ctx context.Context, realmName, v string) error { return nil }
	kc.RegisterOIDCClientsFn = func(ctx context.Context, realmName, slug string) ([]string, error) {
		return []string{"tender-web"}, nil
	}
	kc.CreateInvitedUserFn = func(ctx context.Context, realmName string, req port.CreateUserRequest) (uuid.UUID, error) {
		return uuid.Nil, domain.NewError(domain.ErrUserEmailConflict, "exists")
	}
	kc.FindUserByEmailFn = func(ctx context.Context, realmName, email string) (*port.ExistingUser, error) {
		return &port.ExistingUser{ID: existingID, TenantID: tenantID}, nil
	}
	var gotUser uuid.UUID
	kc.AssignRequiresMFAFn = func(ctx context.Context, realmName string, userID uuid.UUID) error { gotUser = userID; return nil }

	_, err := svc.ProvisionDirect(context.Background(), "mfa-6", service.ProvisionDirectRequest{
		Terms: validTerms(), TenantID: tenantID, TenantSlug: "acme", AdminEmail: "o@acme.example", AdminName: "O",
	})
	require.NoError(t, err)
	assert.Equal(t, existingID, gotUser)
}

// The role is assigned BEFORE the platform-automation mint: a failed
// assignment must not leave a minted client or principal behind.
func TestProvisionTrial_AssignRequiresMFAFails_NoMint(t *testing.T) {
	svc, kc, _, _, _ := newProvisioningTestService(t)
	kc.CreateTrialUserFn = func(ctx context.Context, req port.CreateUserRequest) (uuid.UUID, error) { return uuid.New(), nil }
	kc.AssignRequiresMFAFn = func(ctx context.Context, realmName string, userID uuid.UUID) error {
		return domain.NewError(domain.ErrKeycloakUnavailable, "boom")
	}
	minted := false
	kc.CreateServiceAccountClientFn = func(ctx context.Context, realmName, clientID, jwksURL string) (uuid.UUID, bool, error) {
		minted = true
		return uuid.New(), true, nil
	}

	_, err := svc.ProvisionTrial(context.Background(), "mfa-7", service.ProvisionTrialRequest{
		Terms: validTerms(), TenantID: uuid.New(), TenantSlug: "acme", AdminEmail: "o@acme.example", AdminName: "O",
	})
	require.Error(t, err)
	assert.False(t, minted, "no Keycloak client is minted when the role assignment failed")
}

// A failed assignment leaves the key reclaimable: the retry under the same
// Idempotency-Key re-runs the whole flow and assigns the role.
func TestProvisionTrial_AssignRequiresMFAFails_RetrySameKeySucceeds(t *testing.T) {
	svc, kc, realms, idem, _ := newProvisioningTestService(t)
	tenantID := uuid.New()
	ownerID := uuid.New()
	kc.CreateTrialUserFn = func(ctx context.Context, req port.CreateUserRequest) (uuid.UUID, error) { return ownerID, nil }
	calls := 0
	kc.AssignRequiresMFAFn = func(ctx context.Context, realmName string, userID uuid.UUID) error {
		calls++
		if calls == 1 {
			return domain.NewError(domain.ErrKeycloakUnavailable, "boom")
		}
		return nil
	}
	req := service.ProvisionTrialRequest{
		Terms: validTerms(), TenantID: tenantID, TenantSlug: "acme", AdminEmail: "o@acme.example", AdminName: "O",
	}

	_, err := svc.ProvisionTrial(context.Background(), "mfa-8", req)
	require.Error(t, err)
	_, err = svc.ProvisionTrial(context.Background(), "mfa-8", req)
	require.NoError(t, err)
	assert.Equal(t, 2, calls)
	_, findErr := realms.FindByTenantID(context.Background(), tenantID)
	require.NoError(t, findErr)
	assert.Equal(t, domain.OpStatusSucceeded, idem.rows["mfa-8"].Status)
}
