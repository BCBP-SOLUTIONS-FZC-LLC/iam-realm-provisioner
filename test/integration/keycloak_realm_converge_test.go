//go:build integration

package integration_test

import (
	"context"
	"html"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/Nerzal/gocloak/v13"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	keycloakadapter "github.com/BCBP-SOLUTIONS-FZC-LLC/iam-realm-provisioner/internal/adapter/outbound/keycloak"
)

// setupKeycloakWithRealmConfig is setupKeycloakWithWeb plus environment
// realm settings (SMTP relay, themes left default).
func setupKeycloakWithRealmConfig(t *testing.T, realmCfg keycloakadapter.RealmConfig) (*keycloakadapter.Admin, string) {
	t.Helper()
	baseURL := startKeycloakContainer(t)
	web, err := keycloakadapter.NewWebClientConfig("tender-web", "https://app.example.test", "")
	require.NoError(t, err)
	admin := keycloakadapter.New(keycloakadapter.Config{
		BaseURL: baseURL, AdminRealm: "master", ClientID: kcClientID, ClientSecret: kcClientSecret,
		RateLimitRPS: 50, Timeout: 10 * time.Second, Web: web, Realm: realmCfg,
	}, noopLogger{})
	require.NoError(t, admin.Ready(context.Background()))
	return admin, baseURL
}

// signInPage drives tender-web's Auth Code + PKCE sign-in in a fresh
// browser up to the first page after the password form: it follows
// Keycloak's own redirects and stops at a page (returning its HTML) or at
// the redirect back to the app (returning "" and that location).
func signInPage(t *testing.T, baseURL, realm, user, password string) (page, appRedirect string) {
	t.Helper()
	jar, err := cookiejar.New(nil)
	require.NoError(t, err)
	browser := &http.Client{Jar: jar, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	redirectURI := "https://app.example.test/t/acme/"
	authURL := baseURL + "/realms/" + realm + "/protocol/openid-connect/auth?" + url.Values{
		"client_id": {"tender-web"}, "response_type": {"code"}, "scope": {"openid"},
		"redirect_uri": {redirectURI}, "state": {uuid.NewString()},
		"code_challenge": {"E9Melhoa2OwvFrEMTJguCHaoeK1t8URWbuGJSstw-cM"}, "code_challenge_method": {"S256"},
	}.Encode()
	resp, err := browser.Get(authURL)
	require.NoError(t, err)
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	m := loginFormAction.FindSubmatch(body)
	require.NotNil(t, m, "login form not found: %s", body)
	resp, err = browser.PostForm(html.UnescapeString(string(m[1])), url.Values{"username": {user}, "password": {password}, "credentialId": {""}})
	require.NoError(t, err)
	for range 5 {
		body, _ = io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != http.StatusFound {
			require.Equal(t, http.StatusOK, resp.StatusCode, "%s", body)
			return string(body), ""
		}
		loc := resp.Header.Get("Location")
		if strings.HasPrefix(loc, redirectURI) {
			return "", loc
		}
		if !strings.HasPrefix(loc, "http") {
			loc = baseURL + loc
		}
		resp, err = browser.Get(loc)
		require.NoError(t, err)
	}
	t.Fatalf("too many redirects")
	return "", ""
}

const (
	totpSetupForm = `id="kc-totp-settings-form"`
	otpLoginForm  = `id="kc-otp-login-form"`
)

// HLD G-5 / web-shell RP-2: a requires-mfa holder (owner, admin, approver)
// must enroll TOTP before the sign-in completes, and is asked for it after;
// everyone else keeps the built-in behavior. Also: password reset on, the
// SMTP relay applied, and a second converge
// changes nothing.
func TestKeycloak_RealmConverge_MFAFlowAndSettings(t *testing.T) {
	t.Parallel()
	admin, baseURL := setupKeycloakWithRealmConfig(t, keycloakadapter.RealmConfig{SMTP: &keycloakadapter.SMTPConfig{
		Host: "smtp.example.test", Port: 587, From: "no-reply@example.test", User: "ses-user", Password: "ses-pass", StartTLS: true,
	}})
	ctx := context.Background()
	realm := "tenant-mfa-" + uuid.NewString()[:8]
	t.Cleanup(func() { _ = admin.DeleteRealmIfExists(ctx, realm) })
	require.NoError(t, admin.CreateRealmFromTemplate(ctx, realm, "v1"))

	client, tok := rawAdminClient(t, baseURL)

	// Converge twice more: idempotent, and the flow does not grow.
	countExecs := func() int {
		execs, err := client.GetAuthenticationExecutions(ctx, tok, realm, "tender-browser")
		require.NoError(t, err)
		return len(execs)
	}
	before := countExecs()
	require.NoError(t, admin.ConvergeRealm(ctx, realm))
	require.NoError(t, admin.ConvergeRealm(ctx, realm))
	require.Equal(t, before, countExecs(), "converge must not add executions twice")

	rep := rawJSON(t, client, tok, baseURL+"/admin/realms/"+realm)
	require.Equal(t, "tender-browser", rep["browserFlow"])
	require.Equal(t, true, rep["resetPasswordAllowed"])
	smtp, _ := rep["smtpServer"].(map[string]any)
	require.Equal(t, "smtp.example.test", smtp["host"])
	require.Equal(t, "no-reply@example.test", smtp["from"])
	require.Equal(t, "true", smtp["auth"])

	const password = "Mfa-test-pass-1!"
	newUser := func(name string, withOTP bool) string {
		email := name + "-" + uuid.NewString()[:6] + "@example.com"
		u := gocloak.User{
			Username: &email, Email: &email, FirstName: gocloak.StringP("A"), LastName: gocloak.StringP("B"),
			Enabled: gocloak.BoolP(true), EmailVerified: gocloak.BoolP(true),
		}
		if withOTP {
			u.Credentials = &[]gocloak.CredentialRepresentation{otpCredential()}
		}
		id, err := client.CreateUser(ctx, tok, realm, u)
		require.NoError(t, err)
		require.NoError(t, client.SetPassword(ctx, tok, id, realm, password, false))
		return email
	}
	assign := func(email string) {
		users, err := client.GetUsers(ctx, tok, realm, gocloak.GetUsersParams{Email: &email, Exact: gocloak.BoolP(true)})
		require.NoError(t, err)
		require.Len(t, users, 1)
		require.NoError(t, admin.AssignRequiresMFA(ctx, realm, uuid.MustParse(*users[0].ID)))
	}

	t.Run("member without requires-mfa signs straight in", func(t *testing.T) {
		page, redirect := signInPage(t, baseURL, realm, newUser("member", false), password)
		require.NotEmpty(t, redirect, "expected the redirect back to the app, got a page: %s", page)
	})
	t.Run("member who enrolled voluntarily is asked for the code", func(t *testing.T) {
		page, _ := signInPage(t, baseURL, realm, newUser("voluntary", true), password)
		require.Contains(t, page, otpLoginForm)
	})
	t.Run("requires-mfa holder without OTP must enroll", func(t *testing.T) {
		owner := newUser("owner", false)
		assign(owner)
		page, _ := signInPage(t, baseURL, realm, owner, password)
		require.Contains(t, page, totpSetupForm, "a requires-mfa holder must enroll TOTP before the sign-in completes")
	})
	t.Run("requires-mfa holder with OTP is asked for it once", func(t *testing.T) {
		admin2 := newUser("admin", true)
		assign(admin2)
		page, _ := signInPage(t, baseURL, realm, admin2, password)
		require.Contains(t, page, otpLoginForm)
		require.NotContains(t, page, totpSetupForm)
	})
}

// A shared trial realm created without password reset (by hand or by an
// import) gets it at the next server start (web-shell RP-1).
func TestKeycloak_EnsureSharedRealm_TurnsOnPasswordReset(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	realm := "trial-reset-" + uuid.NewString()[:8]
	baseURL := startKeycloakContainer(t)
	client, tok := rawAdminClient(t, baseURL)
	_, err := client.CreateRealm(ctx, tok, gocloak.RealmRepresentation{
		Realm: &realm, Enabled: gocloak.BoolP(true), ResetPasswordAllowed: gocloak.BoolP(false),
	})
	require.NoError(t, err)
	// The adapter's first token is minted after the create, so it carries
	// the service account's admin grant on the new realm.
	admin, _ := setupKeycloakWithRealmConfig(t, keycloakadapter.RealmConfig{})
	t.Cleanup(func() { _ = admin.DeleteRealmIfExists(ctx, realm) })
	require.NoError(t, admin.EnsureSharedRealm(ctx, realm))

	client, tok = rawAdminClient(t, baseURL) // re-mint: the realm's admin grant postdates the first token
	rep := rawJSON(t, client, tok, baseURL+"/admin/realms/"+realm)
	require.Equal(t, true, rep["resetPasswordAllowed"])
	require.Equal(t, "tender-browser", rep["browserFlow"])
}
