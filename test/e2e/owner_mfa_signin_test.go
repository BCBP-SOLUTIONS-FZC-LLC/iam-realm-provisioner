//go:build e2e

package e2e_test

import (
	"context"
	"html"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"regexp"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/iam-realm-provisioner/internal/core/service"
)

var ownerLoginFormAction = regexp.MustCompile(`<form[^>]*id="kc-form-login"[^>]*action="([^"]+)"`)

// firstSignInPage signs in as user through tender-mobile's Auth Code + PKCE
// flow in a fresh browser and returns the first page Keycloak serves after
// the password form ("" and the app redirect when the sign-in completes).
func firstSignInPage(t *testing.T, realm, user, password string) (page, appRedirect string) {
	t.Helper()
	jar, err := cookiejar.New(nil)
	require.NoError(t, err)
	browser := &http.Client{Jar: jar, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	// tender-web has no redirect URI until the environment sets a web host,
	// which this harness does not; tender-mobile ships one in the template and
	// runs through the same browser flow.
	redirectURI := "tender-mobile://callback"
	authURL := kcBaseURL + "/realms/" + realm + "/protocol/openid-connect/auth?" + url.Values{
		"client_id": {"tender-mobile"}, "response_type": {"code"}, "scope": {"openid"},
		"redirect_uri": {redirectURI}, "state": {uuid.NewString()},
		"code_challenge": {"E9Melhoa2OwvFrEMTJguCHaoeK1t8URWbuGJSstw-cM"}, "code_challenge_method": {"S256"},
	}.Encode()
	resp, err := browser.Get(authURL)
	require.NoError(t, err)
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	m := ownerLoginFormAction.FindSubmatch(body)
	require.NotNil(t, m, "login form not found (status %d): %s", resp.StatusCode, body)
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
			loc = kcBaseURL + loc
		}
		resp, err = browser.Get(loc)
		require.NoError(t, err)
	}
	t.Fatalf("too many redirects")
	return "", ""
}

// A4, end to end: the owner RP-1 / RP-2 provision is asked to enroll TOTP at
// the very first sign-in, with no O&M event in between.
func TestProvisionOwner_FirstSignInEnrolsTOTP(t *testing.T) {
	t.Parallel()
	const password = "Owner-first-signin-1!"
	cases := []struct {
		name      string
		provision func(t *testing.T, slug string, tenantID uuid.UUID) (realm string, owner uuid.UUID, email string)
	}{
		{"trial", func(t *testing.T, slug string, tenantID uuid.UUID) (string, uuid.UUID, string) {
			email := slug + "@example.com"
			var r service.ProvisionTrialResult
			resp := doJSON(t, http.MethodPost, "/api/v1/internal/tenants/provision-trial",
				withHeader(sysHeaders(tenantID), "Idempotency-Key", newIdempotencyKey()),
				provisionTrialBody{TenantID: tenantID, TenantName: "E2E", TenantSlug: slug, AdminEmail: email, AdminName: "Owner", Plan: "starter", TermsAcceptance: e2eTerms()}, &r)
			require.Equal(t, http.StatusCreated, resp.StatusCode)
			return r.Realm, r.KeycloakUserID, email
		}},
		{"direct", func(t *testing.T, slug string, tenantID uuid.UUID) (string, uuid.UUID, string) {
			email := slug + "@example.com"
			var r service.ProvisionDirectResult
			resp := doJSON(t, http.MethodPost, "/api/v1/internal/tenants/provision-direct",
				withHeader(sysHeaders(tenantID), "Idempotency-Key", newIdempotencyKey()),
				provisionDirectBody{TenantID: tenantID, TenantName: "E2E", TenantSlug: slug, AdminEmail: email, AdminName: "Owner", Plan: "pro", TermsAcceptance: e2eTerms()}, &r)
			require.Equal(t, http.StatusCreated, resp.StatusCode)
			return r.Realm, r.KeycloakUserID, email
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ctx := context.Background()
			slug := "e2e-signin-" + uuid.NewString()[:8]
			realm, owner, email := tc.provision(t, slug, newTenantID())

			// The seed password and the verification email are not what is
			// under test: give the owner a known password and a verified
			// address, so the first page after the password form is decided
			// by requires-mfa alone.
			client, tok, err := rawKeycloakClient(ctx)
			require.NoError(t, err)
			require.NoError(t, client.SetPassword(ctx, tok, realm, owner.String(), password, false))
			u, err := client.GetUserByID(ctx, tok, realm, owner.String())
			require.NoError(t, err)
			u.EmailVerified = new(true)
			u.RequiredActions = []string{}
			require.NoError(t, client.UpdateUser(ctx, tok, realm, *u))

			page, redirect := firstSignInPage(t, realm, email, password)
			require.Empty(t, redirect, "the owner must not reach the app without enrolling a second factor")
			require.Contains(t, page, `id="kc-totp-settings-form"`, "the first sign-in must ask the owner to set up TOTP")
		})
	}
}
