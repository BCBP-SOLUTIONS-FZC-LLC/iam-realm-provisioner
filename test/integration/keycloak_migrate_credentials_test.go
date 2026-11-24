//go:build integration

package integration_test

import (
	"context"
	"testing"

	"github.com/Nerzal/gocloak/v13"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

// TestKeycloakAdmin_MigrateUser_CredentialBranches exercises MigrateUser
// against a real Keycloak (§8.3, RP-3; HLD gap G-2). Credentials never move
// (the Admin API returns no secrets; WebAuthn is realm-bound): every
// migrated user gets UPDATE_PASSWORD, plus CONFIGURE_TOTP for a TOTP user
// and webauthn-register for a passkey user, prior required actions kept.
// A failed import restores the source user.
func TestKeycloakAdmin_MigrateUser_CredentialBranches(t *testing.T) {
	t.Parallel()
	admin, baseURL := setupKeycloakWithURL(t)
	ctx := context.Background()

	sourceRealm := "tenant-src-" + uuid.NewString()[:8]
	targetRealm := "tenant-dst-" + uuid.NewString()[:8]
	require.NoError(t, admin.CreateRealmFromTemplate(ctx, sourceRealm, "v1"))
	t.Cleanup(func() { _ = admin.DeleteRealmIfExists(ctx, sourceRealm) })
	require.NoError(t, admin.CreateRealmFromTemplate(ctx, targetRealm, "v1"))
	t.Cleanup(func() { _ = admin.DeleteRealmIfExists(ctx, targetRealm) })

	// The bootstrap service account is only granted admin rights on a realm
	// AFTER that realm's CreateRealm call returns (admin.go's own
	// enableUnmanagedAttributes/CreateRealmRole follow-ups rely on the same
	// re-mint) — a raw client token must therefore be minted here, after
	// both realms above already exist, or every raw call below 403s.
	raw, tok := rawAdminClient(t, baseURL)

	migrate := func(t *testing.T, name string, required []string, creds ...gocloak.CredentialRepresentation) (string, bool) {
		t.Helper()
		email := name + "-" + uuid.NewString()[:8] + "@example.com"
		u := gocloak.User{Username: &email, Email: &email, Enabled: gocloak.BoolP(true)}
		if len(required) > 0 {
			u.RequiredActions = &required
		}
		if len(creds) > 0 {
			u.Credentials = &creds
		}
		id, err := raw.CreateUser(ctx, tok, sourceRealm, u)
		require.NoError(t, err)
		require.NoError(t, raw.SetPassword(ctx, tok, id, sourceRealm, "Migrate-pass-1!", false))

		reenroll, err := admin.MigrateUser(ctx, sourceRealm, targetRealm, uuid.MustParse(id))
		require.NoError(t, err)

		target, err := raw.GetUserByID(ctx, tok, targetRealm, id)
		require.NoError(t, err, "sub preserved")
		gotCreds, err := raw.GetCredentials(ctx, tok, targetRealm, id)
		require.NoError(t, err)
		require.Empty(t, gotCreds, "no credential (password, otp, webauthn) can move across realms")
		_, err = raw.GetUserByID(ctx, tok, sourceRealm, id)
		require.Error(t, err, "the source user is gone")
		require.NotNil(t, target.RequiredActions)
		t.Logf("required actions: %v", *target.RequiredActions)
		return id, reenroll
	}
	actionsOf := func(t *testing.T, id string) []string {
		u, err := raw.GetUserByID(ctx, tok, targetRealm, id)
		require.NoError(t, err)
		return *u.RequiredActions
	}

	t.Run("password_only", func(t *testing.T) {
		id, reenroll := migrate(t, "pw", nil)
		require.False(t, reenroll)
		require.ElementsMatch(t, []string{"UPDATE_PASSWORD"}, actionsOf(t, id))
	})
	t.Run("totp", func(t *testing.T) {
		id, reenroll := migrate(t, "totp", nil, otpCredential())
		require.False(t, reenroll)
		require.ElementsMatch(t, []string{"UPDATE_PASSWORD", "CONFIGURE_TOTP"}, actionsOf(t, id))
	})
	t.Run("webauthn_keeps_prior_actions", func(t *testing.T) {
		id, reenroll := migrate(t, "webauthn", []string{"VERIFY_EMAIL"}, webauthnCredential())
		require.True(t, reenroll, "a source WebAuthn credential must flag re-enrollment")
		require.ElementsMatch(t, []string{"VERIFY_EMAIL", "UPDATE_PASSWORD", "webauthn-register"}, actionsOf(t, id))
	})
	t.Run("totp_and_webauthn", func(t *testing.T) {
		id, reenroll := migrate(t, "both", nil, otpCredential(), webauthnCredential())
		require.True(t, reenroll)
		require.ElementsMatch(t, []string{"UPDATE_PASSWORD", "CONFIGURE_TOTP", "webauthn-register"}, actionsOf(t, id))
	})

	t.Run("requires_mfa_role_moves_with_the_user", func(t *testing.T) {
		email := "mfa-" + uuid.NewString()[:8] + "@example.com"
		id, err := raw.CreateUser(ctx, tok, sourceRealm, gocloak.User{Username: &email, Email: &email, Enabled: gocloak.BoolP(true)})
		require.NoError(t, err)
		require.NoError(t, admin.AssignRequiresMFA(ctx, sourceRealm, uuid.MustParse(id)))
		_, err = admin.MigrateUser(ctx, sourceRealm, targetRealm, uuid.MustParse(id))
		require.NoError(t, err)
		has, err := admin.HasRequiresMFA(ctx, targetRealm, uuid.MustParse(id))
		require.NoError(t, err)
		require.True(t, has, "the MFA browser flow depends on requires-mfa, so it must survive the move")
	})

	t.Run("source_user_absent", func(t *testing.T) {
		_, err := admin.MigrateUser(ctx, sourceRealm, targetRealm, uuid.New())
		require.Error(t, err, "migrating a nonexistent source user must fail at GetUserByID")
	})

	t.Run("target_realm_absent", func(t *testing.T) {
		email := "orphan-" + uuid.NewString()[:8] + "@example.com"
		id, err := raw.CreateUser(ctx, tok, sourceRealm, gocloak.User{
			Username: &email, Email: &email, Enabled: gocloak.BoolP(true),
		})
		require.NoError(t, err)
		userID := uuid.MustParse(id)

		_, err = admin.MigrateUser(ctx, sourceRealm, "does-not-exist-"+uuid.NewString()[:8], userID)
		require.Error(t, err, "partialImport against a nonexistent realm must surface an error")

		restored, getErr := raw.GetUserByID(ctx, tok, sourceRealm, id)
		require.NoError(t, getErr, "a failed import restores the source user (same id), so a failed conversion loses nobody")
		require.Equal(t, email, *restored.Email)
		require.Contains(t, *restored.RequiredActions, "UPDATE_PASSWORD", "the delete took the password, so the restored user must set one")
	})
}
