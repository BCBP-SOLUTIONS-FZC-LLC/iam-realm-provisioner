package keycloak

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/Nerzal/gocloak/v15"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// --- WebClientConfig (tender-web hardening, HLD §11.3) ---

func TestNewWebClientConfig_BaseAndExtras(t *testing.T) {
	cfg, err := NewWebClientConfig("tender-web", "https://app.example/", " https://staging.example , ,https://app.example,http://localhost:5173")
	require.NoError(t, err)
	assert.Equal(t, "tender-web", cfg.ClientID)
	assert.Equal(t, []string{"https://app.example", "https://staging.example", "http://localhost:5173"}, cfg.BaseURLs,
		"trimmed, de-duplicated, canonical base first")
}

func TestNewWebClientConfig_Rejects(t *testing.T) {
	for name, tc := range map[string]struct{ clientID, base, extra string }{
		"empty client id":       {"", "https://app.example", ""},
		"no base URL":           {"tender-web", "", " , "},
		"path":                  {"tender-web", "https://app.example/t/acme", ""},
		"query":                 {"tender-web", "https://app.example?x=1", ""},
		"plain http non-local":  {"tender-web", "http://app.example", ""},
		"wildcard host":         {"tender-web", "https://*.example", ""},
		"relative":              {"tender-web", "app.example", ""},
		"bad extra":             {"tender-web", "https://app.example", "ftp://files.example"},
		"userinfo":              {"tender-web", "https://u:p@app.example", ""},
		"fragment":              {"tender-web", "https://app.example#x", ""},
		"unparseable extra url": {"tender-web", "https://app.example", "https://bad host"},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := NewWebClientConfig(tc.clientID, tc.base, tc.extra)
			require.Error(t, err)
		})
	}
}

func TestWebClientConfigFromEnv(t *testing.T) {
	t.Setenv("WEB_CLIENT_ID", "")
	t.Setenv("WEB_APP_BASE_URL", "")
	t.Setenv("WEB_APP_EXTRA_BASE_URLS", "")
	cfg, err := WebClientConfigFromEnv()
	require.NoError(t, err)
	assert.Equal(t, WebClientConfig{ClientID: "tender-web", BaseURLs: []string{"https://app.bcbpsolutions.com"}}, cfg, "defaults")

	t.Setenv("WEB_APP_BASE_URL", "https://app.staging.example")
	t.Setenv("WEB_APP_EXTRA_BASE_URLS", "http://localhost:3000")
	cfg, err = WebClientConfigFromEnv()
	require.NoError(t, err)
	assert.Equal(t, []string{"https://app.staging.example", "http://localhost:3000"}, cfg.BaseURLs)

	t.Setenv("WEB_APP_BASE_URL", "https://*.example")
	_, err = WebClientConfigFromEnv()
	require.Error(t, err)
}

func TestWebClientConfig_Apply_ExactURIsKeepsOtherAttributes(t *testing.T) {
	cfg := WebClientConfig{ClientID: "tender-web", BaseURLs: []string{"https://app.example", "https://staging.example"}}
	c := gocloak.Client{Attributes: map[string]string{"pkce.code.challenge.method": "S256"}}
	cfg.apply(&c)
	assert.Equal(t, []string{"https://app.example/*", "https://staging.example/*"}, c.RedirectURIs)
	assert.Equal(t, []string{"https://app.example", "https://staging.example"}, c.WebOrigins)
	assert.Equal(t, "https://app.example/*##https://staging.example/*", c.Attributes["post.logout.redirect.uris"])
	assert.Equal(t, "S256", c.Attributes["pkce.code.challenge.method"])
}

// The image ships deploy/keycloak/realm-template.json (REALM_TEMPLATE_PATH)
// and the binary embeds this package's copy; they must never diverge.
func TestRealmTemplate_DeployCopyMatchesEmbedded(t *testing.T) {
	deployed, err := os.ReadFile("../../../../deploy/keycloak/realm-template.json")
	require.NoError(t, err)
	embedded, err := embeddedTemplateFS.ReadFile("realm-template.json")
	require.NoError(t, err)
	assert.JSONEq(t, string(embedded), string(deployed))
}

// The template carries the hardened tender-web flow settings and the
// HLD §11.3 lifetimes; only the URIs come from config.
func TestRealmTemplate_TenderWebHardened(t *testing.T) {
	rep, err := loadRealmTemplate()
	require.NoError(t, err)
	web := templateClient(rep, "tender-web")
	require.NotNil(t, web)
	assert.True(t, *web.PublicClient)
	assert.True(t, *web.StandardFlowEnabled)
	assert.False(t, *web.ImplicitFlowEnabled)
	assert.False(t, *web.DirectAccessGrantsEnabled)
	assert.False(t, *web.ServiceAccountsEnabled)
	assert.Empty(t, web.RedirectURIs, "no wildcard redirect in the template")
	assert.Empty(t, web.WebOrigins, `no "+" web origin in the template`)
	assert.Equal(t, "S256", web.Attributes["pkce.code.challenge.method"])

	raw, err := readRealmTemplate()
	require.NoError(t, err)
	var s realmTokenSettings
	require.NoError(t, json.Unmarshal(raw, &s))
	assert.Equal(t, 300, *s.AccessTokenLifespan)        // 5 min
	assert.Equal(t, 43200, *s.SsoSessionIdleTimeout)    // SSO 12h idle
	assert.Equal(t, 86400, *s.SsoSessionMaxLifespan)    // SSO 24h max
	assert.Equal(t, 28800, *s.ClientSessionIdleTimeout) // refresh 8h idle
	assert.Equal(t, 43200, *s.ClientSessionMaxLifespan) // refresh 12h absolute
	assert.True(t, *s.RevokeRefreshToken)               // rotating
	assert.Equal(t, 0, *s.RefreshTokenMaxReuse)
}

// HLD §11.4 / gap G-5: the template carries the per-account lockout values
// (10 failures, 60 s wait doubling to 900 s, temporary only), both in the
// realm the create call posts (gocloak's RealmRepresentation) and in the
// partial realm PUT struct that converges existing realms.
func TestRealmTemplate_BruteForceThresholds(t *testing.T) {
	rep, err := loadRealmTemplate()
	require.NoError(t, err)
	assert.True(t, *rep.BruteForceProtected)
	assert.False(t, *rep.PermanentLockout, "permanent lockout is a DoS-on-legitimate-user pattern")
	assert.Equal(t, 10, *rep.FailureFactor)
	assert.Equal(t, 60, *rep.WaitIncrementSeconds)
	assert.Equal(t, 900, *rep.MaxFailureWaitSeconds)
	assert.Equal(t, 43200, *rep.MaxDeltaTimeSeconds)
	assert.Equal(t, 1000, *rep.QuickLoginCheckMilliSeconds)

	raw, err := readRealmTemplate()
	require.NoError(t, err)
	var flags realmTemplateFlags
	require.NoError(t, json.Unmarshal(raw, &flags))
	assert.True(t, *flags.BruteForceProtected)
	assert.False(t, *flags.PermanentLockout)
	assert.Equal(t, 10, *flags.FailureFactor)
	assert.Equal(t, 60, *flags.WaitIncrementSeconds)
	assert.Equal(t, 900, *flags.MaxFailureWaitSeconds)
	assert.Equal(t, 43200, *flags.MaxDeltaTimeSeconds)
	assert.Equal(t, 1000, *flags.QuickLoginCheckMilliSeconds)
}

// --- a stateful fake realm for the create/converge paths ---

type fakeRealm struct {
	mu            sync.Mutex
	exists        bool
	createStatus  int // POST /admin/realms/ status when set
	created       map[string]any
	tokenSettings map[string]any
	profile       map[string]any
	clients       map[string]*gocloak.Client // by internal id
	updated       []gocloak.Client
	mapperCreates map[string]int // "<internal client id>/<mapper name>" -> count
	mapperUpdates int
	scopeMoves    []string
	auth          *fakeAuthFlows // "<internal client id>/<scope name>" moved from default to optional
}

// defaultScopes is a client's default scopes as Keycloak would list them:
// its own list when it was created with one, else Keycloak 26's built-in
// defaults (profile and email included). Moved scopes are gone.
func (f *fakeRealm) defaultScopes(id string) []gocloak.ClientScope {
	names := []string{"web-origins", "acr", "profile", "roles", "basic", "email"}
	if c := f.clients[id]; c != nil && c.DefaultClientScopes != nil {
		names = c.DefaultClientScopes
	}
	out := []gocloak.ClientScope{}
	for _, n := range names {
		if !slices.Contains(f.scopeMoves, id+"/"+n) {
			out = append(out, gocloak.ClientScope{ID: new("scope-" + n), Name: new(n)})
		}
	}
	return out
}

func newFakeRealm(exists bool, clients ...gocloak.Client) *fakeRealm {
	f := &fakeRealm{exists: exists, clients: map[string]*gocloak.Client{}, mapperCreates: map[string]int{}, auth: newFakeAuthFlows(),
		profile: map[string]any{"attributes": []any{
			map[string]any{"name": "username"},
			map[string]any{"name": "tenant_id", "permissions": map[string]any{"view": []any{"admin", "user"}, "edit": []any{"admin", "user"}}},
		}}}
	for _, c := range clients {
		f.clients[*c.ID] = &c
	}
	return f
}

func (f *fakeRealm) register(t *testing.T, mux *http.ServeMux, realm string) {
	t.Helper()
	f.auth.register(mux, realm)
	mux.HandleFunc("GET "+realmPath(realm), func(w http.ResponseWriter, _ *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		if !f.exists {
			writeJSON(w, http.StatusNotFound, `{"error":"Realm not found."}`)
			return
		}
		writeJSON(w, http.StatusOK, `{"realm":"`+realm+`"}`)
	})
	mux.HandleFunc("POST /admin/realms/", func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		if f.createStatus != 0 {
			writeJSON(w, f.createStatus, `{"errorMessage":"Conflict detected"}`)
			f.exists = true
			return
		}
		require.NoError(t, json.NewDecoder(r.Body).Decode(&f.created))
		f.exists = true
		// The created realm carries the template's clients.
		raw, _ := json.Marshal(f.created["clients"])
		var cs []gocloak.Client
		_ = json.Unmarshal(raw, &cs)
		for i := range cs {
			id := "id-" + *cs[i].ClientID
			cs[i].ID = &id
			f.clients[id] = &cs[i]
		}
		writeLocation(w, realm)
		writeJSON(w, http.StatusCreated, `{}`)
	})
	mux.HandleFunc("POST "+realmPath(realm, "roles"), func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusConflict, `{"errorMessage":"exists"}`)
	})
	mux.HandleFunc("GET "+realmPath(realm, "users", "profile"), func(w http.ResponseWriter, _ *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		b, _ := json.Marshal(f.profile)
		writeJSON(w, http.StatusOK, string(b))
	})
	mux.HandleFunc("PUT "+realmPath(realm, "users", "profile"), func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		f.profile = nil
		require.NoError(t, json.NewDecoder(r.Body).Decode(&f.profile))
		writeJSON(w, http.StatusOK, `{}`)
	})
	tokenSettingsHandler(mux, realm, &f.tokenSettings)
	mux.HandleFunc("GET "+realmPath(realm, "clients"), func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		out := []gocloak.Client{}
		for _, c := range f.clients {
			if q := r.URL.Query().Get("clientId"); q == "" || q == *c.ClientID {
				out = append(out, *c)
			}
		}
		b, _ := json.Marshal(out)
		writeJSON(w, http.StatusOK, string(b))
	})
	mux.HandleFunc("POST "+realmPath(realm, "clients"), func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		var c gocloak.Client
		require.NoError(t, json.NewDecoder(r.Body).Decode(&c))
		id := "id-" + *c.ClientID
		c.ID = &id
		f.clients[id] = &c
		writeLocation(w, id)
		writeJSON(w, http.StatusCreated, `{}`)
	})
	mux.HandleFunc("GET "+realmPath(realm, "clients", "{id}"), func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		b, _ := json.Marshal(f.clients[r.PathValue("id")])
		writeJSON(w, http.StatusOK, string(b))
	})
	mux.HandleFunc("PUT "+realmPath(realm, "clients", "{id}"), func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		var c gocloak.Client
		require.NoError(t, json.NewDecoder(r.Body).Decode(&c))
		f.updated = append(f.updated, c)
		writeJSON(w, http.StatusNoContent, ``)
	})
	mux.HandleFunc("POST "+realmPath(realm, "clients", "{id}", "protocol-mappers", "models"), func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		var m gocloak.ProtocolMapperRepresentation
		require.NoError(t, json.NewDecoder(r.Body).Decode(&m))
		switch *m.Name {
		case tenantIDMapperName:
			assert.Equal(t, tenantIDMapper(), m)
		case audienceMapperName:
			assert.Equal(t, audienceMapper(*f.clients[r.PathValue("id")].ClientID), m)
		case idTokenNameMapperName:
			assert.Equal(t, idTokenNameMapper(), m)
		case idTokenEmailMapperName:
			assert.Equal(t, idTokenEmailMapper(), m)
		default:
			t.Errorf("unexpected mapper %q", *m.Name)
		}
		f.mapperCreates[r.PathValue("id")+"/"+*m.Name]++
		writeLocation(w, "mapper-id")
		writeJSON(w, http.StatusCreated, `{}`)
	})
	mux.HandleFunc("PUT "+realmPath(realm, "clients", "{id}", "protocol-mappers", "models", "{mid}"), func(w http.ResponseWriter, _ *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		f.mapperUpdates++
		writeJSON(w, http.StatusNoContent, ``)
	})
	mux.HandleFunc("GET "+realmPath(realm, "clients", "{id}", "default-client-scopes"), func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		b, _ := json.Marshal(f.defaultScopes(r.PathValue("id")))
		writeJSON(w, http.StatusOK, string(b))
	})
	mux.HandleFunc("DELETE "+realmPath(realm, "clients", "{id}", "default-client-scopes", "{sid}"), func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		f.scopeMoves = append(f.scopeMoves, r.PathValue("id")+"/"+strings.TrimPrefix(r.PathValue("sid"), "scope-"))
		writeJSON(w, http.StatusNoContent, ``)
	})
	mux.HandleFunc("PUT "+realmPath(realm, "clients", "{id}", "optional-client-scopes", "{sid}"), func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		assert.Contains(t, f.scopeMoves, r.PathValue("id")+"/"+strings.TrimPrefix(r.PathValue("sid"), "scope-"),
			"a scope becomes optional only after leaving the defaults")
		writeJSON(w, http.StatusNoContent, ``)
	})
}

func webCfg() WebClientConfig {
	return WebClientConfig{ClientID: "tender-web", BaseURLs: []string{"https://app.example"}}
}

func newSharedRealmAdmin(t *testing.T, realm string, f *fakeRealm) *Admin {
	t.Helper()
	a := newFakeAdmin(t, nil, func(mux *http.ServeMux) { f.register(t, mux, realm) })
	a.cfg.Web = webCfg()
	return a
}

// tenantIDDecl returns the profile's tenant_id declaration(s).
func tenantIDDecl(profile map[string]any) []map[string]any {
	var out []map[string]any
	attrs, _ := profile["attributes"].([]any)
	for _, a := range attrs {
		if m, ok := a.(map[string]any); ok && m["name"] == "tenant_id" {
			out = append(out, m)
		}
	}
	return out
}

func assertAdminOnlyTenantID(t *testing.T, profile map[string]any) {
	t.Helper()
	assert.Equal(t, "ENABLED", profile["unmanagedAttributePolicy"])
	decl := tenantIDDecl(profile)
	require.Len(t, decl, 1, "exactly one tenant_id declaration, the earlier one replaced")
	assert.Equal(t, map[string]any{"view": []any{"admin"}, "edit": []any{"admin"}}, decl[0]["permissions"])
	attrs, _ := profile["attributes"].([]any)
	assert.Contains(t, attrs, map[string]any{"name": "username"}, "other attributes are kept")
}

func assertHardenedWebClient(t *testing.T, c gocloak.Client) {
	t.Helper()
	assert.Equal(t, []string{"https://app.example/*"}, c.RedirectURIs)
	assert.Equal(t, []string{"https://app.example"}, c.WebOrigins)
	assert.Equal(t, "S256", c.Attributes["pkce.code.challenge.method"])
	assert.Equal(t, "https://app.example/*", c.Attributes["post.logout.redirect.uris"])
	assert.True(t, *c.PublicClient)
	assert.False(t, *c.ImplicitFlowEnabled)
	assert.False(t, *c.DirectAccessGrantsEnabled)
}

// --- CreateRealmFromTemplate with a web config ---

func TestCreateRealmFromTemplate_WebClientFromConfigAndTokenSettings(t *testing.T) {
	f := newFakeRealm(false)
	a := newSharedRealmAdmin(t, "tenant-acme", f)

	require.NoError(t, a.CreateRealmFromTemplate(context.Background(), "tenant-acme", "v1"))

	require.Contains(t, f.clients, "id-tender-web")
	assertHardenedWebClient(t, *f.clients["id-tender-web"])
	assert.Equal(t, map[string]any{
		"accessTokenLifespan": 300.0, "ssoSessionIdleTimeout": 43200.0, "ssoSessionMaxLifespan": 86400.0,
		"clientSessionIdleTimeout": 28800.0, "clientSessionMaxLifespan": 43200.0,
		"revokeRefreshToken": true, "refreshTokenMaxReuse": 0.0,
		"resetPasswordAllowed": true, "registrationAllowed": false, "loginWithEmailAllowed": true,
		"duplicateEmailsAllowed": false, "editUsernameAllowed": false, "bruteForceProtected": true,
		"permanentLockout": false, "failureFactor": 10.0, "waitIncrementSeconds": 60.0,
		"maxFailureWaitSeconds": 900.0, "maxDeltaTimeSeconds": 43200.0, "quickLoginCheckMilliSeconds": 1000.0,
		"browserFlow": "tender-browser",
	}, f.tokenSettings, "template settings, login flags and the MFA flow binding; no SMTP or theme when unset")
	assertAdminOnlyTenantID(t, f.profile)
	assert.Empty(t, f.mapperCreates, "a dedicated realm's tenant is its iss — no tenant_id mapper")
	assertCreatedWithPublicClientClaims(t, f)
}

// assertCreatedWithPublicClientClaims checks that the realm was created with
// each public client naming itself in aud, name and email in the ID token
// only, and profile/email optional; tender-gateway gets none of it.
func assertCreatedWithPublicClientClaims(t *testing.T, f *fakeRealm) {
	t.Helper()
	for _, id := range []string{"tender-web", "tender-mobile"} {
		c := f.clients["id-"+id]
		require.NotNil(t, c, id)
		require.NotNil(t, c.ProtocolMappers, id)
		assert.Contains(t, c.ProtocolMappers, audienceMapper(id), "%s puts itself in aud", id)
		assert.Contains(t, c.ProtocolMappers, idTokenNameMapper(), id)
		assert.Contains(t, c.ProtocolMappers, idTokenEmailMapper(), id)
		require.NotNil(t, c.DefaultClientScopes, id)
		assert.NotContains(t, c.DefaultClientScopes, "profile", id)
		assert.NotContains(t, c.DefaultClientScopes, "email", id)
		assert.Contains(t, c.OptionalClientScopes, "profile", id)
		assert.Contains(t, c.OptionalClientScopes, "email", id)
	}
	gw := f.clients["id-tender-gateway"]
	assert.Nil(t, gw.ProtocolMappers, "the confidential client gets no public-client mapper")
	assert.Nil(t, gw.DefaultClientScopes, "the confidential client keeps the realm's default scopes")
}

func TestApplyRealmTokenSettings_TemplateWithoutSettingsIsNoop(t *testing.T) {
	p := t.TempDir() + "/tpl.json"
	require.NoError(t, os.WriteFile(p, []byte(`{"sslRequired":"external"}`), 0o600))
	t.Setenv("REALM_TEMPLATE_PATH", p)
	a := newFakeAdmin(t, nil, nil) // any realm PUT would 404
	require.NoError(t, a.applyRealmSettings(context.Background(), "tok", "acme", ""))
}

func TestApplyRealmTokenSettings_PutError(t *testing.T) {
	a := newFakeAdmin(t, nil, func(mux *http.ServeMux) {
		mux.HandleFunc("PUT "+realmPath("acme"), func(w http.ResponseWriter, _ *http.Request) {
			writeJSON(w, http.StatusForbidden, `{}`)
		})
	})
	err := a.applyRealmSettings(context.Background(), "tok", "acme", "")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "update realm")
}

// --- EnsureSharedRealm (shared trial realm, RP-INV-2) ---

func TestEnsureSharedRealm_CreatesWhenAbsent(t *testing.T) {
	f := newFakeRealm(false)
	a := newSharedRealmAdmin(t, "trial", f)

	require.NoError(t, a.EnsureSharedRealm(context.Background(), "trial"))

	require.NotNil(t, f.created, "the realm was created from the template")
	assert.Equal(t, "trial", f.created["realm"])
	require.NotEmpty(t, f.updated)
	assertHardenedWebClient(t, f.updated[0])
	assert.Equal(t, map[string]int{"id-tender-web/tenant_id": 1, "id-tender-mobile/tenant_id": 1}, f.mapperCreates,
		"tenant_id mapper on every public client, not on tender-gateway; the others came with the create")
	assert.Empty(t, f.scopeMoves, "a realm created with the public-client scope lists needs no move")
	assertCreatedWithPublicClientClaims(t, f)
	assertAdminOnlyTenantID(t, f.profile)
	assert.Equal(t, 300.0, f.tokenSettings["accessTokenLifespan"])
}

// An existing realm with the old wildcard client and a drifted mapper is
// converged in place: URIs replaced, unrelated attributes kept, mapper
// rewritten, nothing re-created.
func TestEnsureSharedRealm_ConvergesExisting(t *testing.T) {
	webID, mobileID := "id-tender-web", "id-tender-mobile"
	f := newFakeRealm(true,
		gocloak.Client{ID: &webID, ClientID: new("tender-web"), PublicClient: new(true),
			DirectAccessGrantsEnabled: new(true),
			RedirectURIs:              []string{"https://*.bcbpsolutions.com/*"}, WebOrigins: []string{"+"},
			Attributes: map[string]string{"custom": "kept"},
			ProtocolMappers: []gocloak.ProtocolMapperRepresentation{{
				ID: new("m1"), Name: new("tenant_id"),
				ProtocolMapper: new("oidc-usermodel-attribute-mapper"),
				Config:         map[string]string{"user.attribute": "tenant_id", "claim.name": "tenant_id"},
			}}},
		gocloak.Client{ID: &mobileID, ClientID: new("tender-mobile"), PublicClient: new(true),
			ProtocolMappers: []gocloak.ProtocolMapperRepresentation{func() gocloak.ProtocolMapperRepresentation {
				m := tenantIDMapper()
				m.ID = new("m2")
				return m
			}()}},
	)
	a := newSharedRealmAdmin(t, "trial", f)

	require.NoError(t, a.EnsureSharedRealm(context.Background(), "trial"))

	assert.Nil(t, f.created, "an existing realm is never re-created")
	require.Len(t, f.updated, 1)
	assertHardenedWebClient(t, f.updated[0])
	assert.Equal(t, "kept", f.updated[0].Attributes["custom"])
	assert.Equal(t, 1, f.mapperUpdates, "the drifted tender-web mapper is rewritten")
	assert.Equal(t, map[string]int{
		"id-tender-web/audience": 1, "id-tender-mobile/audience": 1,
		"id-tender-web/id_token_name": 1, "id-tender-mobile/id_token_name": 1,
		"id-tender-web/id_token_email": 1, "id-tender-mobile/id_token_email": 1,
	}, f.mapperCreates, "the missing mappers are added; the correct tender-mobile tenant_id mapper is left alone")
	assert.ElementsMatch(t, []string{
		"id-tender-web/profile", "id-tender-web/email", "id-tender-mobile/profile", "id-tender-mobile/email",
	}, f.scopeMoves, "profile and email move from default to optional; other scopes stay")
}

// Two replicas booting together: the loser's create gets 409 and it
// converges the winner's realm instead of failing.
func TestEnsureSharedRealm_CreateRaceConverges(t *testing.T) {
	f := newFakeRealm(false)
	f.createStatus = http.StatusConflict
	a := newSharedRealmAdmin(t, "trial", f)

	require.NoError(t, a.EnsureSharedRealm(context.Background(), "trial"))
	require.Contains(t, f.clients, "id-tender-web", "the missing web client is created")
	assertHardenedWebClient(t, *f.clients["id-tender-web"])
}

func TestEnsureSharedRealm_RequiresWebConfig(t *testing.T) {
	a := newFakeAdmin(t, nil, nil)
	err := a.EnsureSharedRealm(context.Background(), "trial")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "web client config")
}

func TestEnsureSharedRealm_GetRealmError(t *testing.T) {
	a := newFakeAdmin(t, nil, func(mux *http.ServeMux) {
		mux.HandleFunc("GET "+realmPath("trial"), func(w http.ResponseWriter, _ *http.Request) {
			writeJSON(w, http.StatusForbidden, `{}`)
		})
	})
	a.cfg.Web = webCfg()
	err := a.EnsureSharedRealm(context.Background(), "trial")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "get_realm")
}

func TestEnsureSharedRealm_UpdateClientError(t *testing.T) {
	webID := "id-tender-web"
	f := newFakeRealm(true, gocloak.Client{ID: &webID, ClientID: new("tender-web")})
	a := newFakeAdmin(t, nil, func(mux *http.ServeMux) {
		mux.HandleFunc("PUT "+realmPath("trial", "clients", webID), func(w http.ResponseWriter, _ *http.Request) {
			writeJSON(w, http.StatusBadRequest, `{"errorMessage":"invalid redirect"}`)
		})
		f.register(t, mux, "trial")
	})
	a.cfg.Web = webCfg()
	err := a.EnsureSharedRealm(context.Background(), "trial")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "web_client")
}

// --- ensureOptionalOnlyScopes failure paths ---

func TestEnsureOptionalOnlyScopes_ClientAbsentIsSkipped(t *testing.T) {
	f := newFakeRealm(true)
	a := newSharedRealmAdmin(t, "trial", f)
	require.NoError(t, a.ensureOptionalOnlyScopes(context.Background(), "tok", "trial", "tender-mobile"))
	assert.Empty(t, f.scopeMoves)
}

func TestEnsureOptionalOnlyScopes_Errors(t *testing.T) {
	webID := "id-tender-web"
	for _, tc := range []struct{ name, method, path, want string }{
		{"list clients", "GET", realmPath("trial", "clients"), "get_clients"},
		{"list default scopes", "GET", realmPath("trial", "clients", webID, "default-client-scopes"), "get_default_scopes"},
		{"remove default", "DELETE", realmPath("trial", "clients", webID, "default-client-scopes", "scope-profile"), "remove_default_scope profile"},
		{"add optional", "PUT", realmPath("trial", "clients", webID, "optional-client-scopes", "scope-profile"), "add_optional_scope profile"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFakeRealm(true, gocloak.Client{ID: &webID, ClientID: new("tender-web"), PublicClient: new(true)})
			a := newFakeAdmin(t, nil, func(mux *http.ServeMux) {
				mux.HandleFunc(tc.method+" "+tc.path, func(w http.ResponseWriter, _ *http.Request) {
					writeJSON(w, http.StatusForbidden, `{}`)
				})
				if tc.want != "get_clients" { // the same pattern cannot be registered twice
					f.register(t, mux, "trial")
				}
			})
			err := a.ensureOptionalOnlyScopes(context.Background(), "tok", "trial", "tender-web")
			require.Error(t, err)
			assert.Contains(t, err.Error(), tc.want)
		})
	}
}

// --- EnsureSharedRealm failure injection ---

// driftedSharedRealm is ConvergesExisting's realm: tender-web with an old
// wildcard client and a drifted tenant_id mapper, tender-mobile with a
// correct one. Converging it exercises every Keycloak call.
func driftedSharedRealm() *fakeRealm {
	webID, mobileID := "id-tender-web", "id-tender-mobile"
	return newFakeRealm(true,
		gocloak.Client{ID: &webID, ClientID: new("tender-web"), PublicClient: new(true),
			ProtocolMappers: []gocloak.ProtocolMapperRepresentation{{
				ID: new("m1"), Name: new("tenant_id"),
				ProtocolMapper: new("oidc-usermodel-attribute-mapper"),
				Config:         map[string]string{"user.attribute": "tenant_id", "claim.name": "tenant_id"},
			}}},
		gocloak.Client{ID: &mobileID, ClientID: new("tender-mobile"), PublicClient: new(true)},
	)
}

// faultInjector answers the nth request matching method and the path
// pattern (path.Match, '*' = one segment) with status, and forwards every
// other request to next.
type faultInjector struct {
	method, pattern string
	nth, status     int
	seen            int32
	next            http.Handler
}

func (fi *faultInjector) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if ok, _ := path.Match(fi.pattern, r.URL.Path); ok && r.Method == fi.method {
		if int(atomic.AddInt32(&fi.seen, 1)) == fi.nth {
			writeJSON(w, fi.status, `{"errorMessage":"injected"}`)
			return
		}
	}
	fi.next.ServeHTTP(w, r)
}

// newFaultySharedRealmAdmin is newSharedRealmAdmin with fi in front of the
// fake realm.
func newFaultySharedRealmAdmin(t *testing.T, f *fakeRealm, fi *faultInjector, tokens ...tokenResponse) *Admin {
	t.Helper()
	if len(tokens) == 0 {
		tokens = []tokenResponse{okTokenResponse()}
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/realms/master/protocol/openid-connect/token", sequencedTokenHandler(tokens))
	f.register(t, mux, "trial")
	fi.next = mux
	srv := httptest.NewServer(fi)
	t.Cleanup(srv.Close)
	a := New(Config{BaseURL: srv.URL, AdminRealm: "master", ClientID: "cid", ClientSecret: "secret"}, nopLogger{})
	a.cfg.Web = webCfg()
	return a
}

// Every Keycloak call of the converge path fails the whole ensure (the
// retry loop in cmd/server retries it), naming the step that failed.
func TestEnsureSharedRealm_EveryStepFailureSurfaces(t *testing.T) {
	const clients = "/admin/realms/trial/clients"
	for _, tc := range []struct {
		name, method, pattern string
		nth                   int
		want                  string
	}{
		{"web client: get clients", http.MethodGet, clients, 1, "web_client"},
		{"web client: get client", http.MethodGet, clients + "/*", 1, "web_client"},
		{"tenant_id mapper: get clients", http.MethodGet, clients, 2, "tenant_id_mapper"},
		{"tenant_id mapper: get client", http.MethodGet, clients + "/*", 2, "tenant_id_mapper"},
		{"tenant_id mapper: update", http.MethodPut, clients + "/*/protocol-mappers/models/*", 1, "tenant_id_mapper"},
		{"audience mapper: create", http.MethodPost, clients + "/*/protocol-mappers/models", 1, "_mapper"},
		{"client scopes: get clients", http.MethodGet, clients, 6, "client_scopes"},
		{"client scopes: list defaults", http.MethodGet, clients + "/*/default-client-scopes", 1, "client_scopes"},
		{"client scopes: remove default", http.MethodDelete, clients + "/*/default-client-scopes/*", 1, "client_scopes"},
		{"client scopes: add optional", http.MethodPut, clients + "/*/optional-client-scopes/*", 1, "client_scopes"},
		{"user profile: get", http.MethodGet, "/admin/realms/trial/users/profile", 1, ""},
		{"user profile: put", http.MethodPut, "/admin/realms/trial/users/profile", 1, ""},
		{"requires-mfa role", http.MethodPost, "/admin/realms/trial/roles", 1, ""},
		{"mfa flow: list flows", http.MethodGet, "/admin/realms/trial/authentication/flows", 1, "mfa_flow"},
		{"mfa flow: copy browser", http.MethodPost, "/admin/realms/trial/authentication/flows/browser/copy", 1, "mfa_flow"},
		{"mfa flow: executions", http.MethodGet, "/admin/realms/trial/authentication/flows/tender-browser/executions", 1, "mfa_flow"},
		{"mfa flow: add execution", http.MethodPost, "/admin/realms/trial/authentication/flows/*/executions/execution", 1, "mfa_flow"},
		{"mfa flow: add subflow", http.MethodPost, "/admin/realms/trial/authentication/flows/*/executions/flow", 1, "mfa_flow"},
		{"mfa flow: set requirement", http.MethodPut, "/admin/realms/trial/authentication/flows/tender-browser/executions", 1, "mfa_flow"},
		{"mfa flow: condition config", http.MethodPost, "/admin/realms/trial/authentication/executions/*/config", 1, "mfa_flow"},
		{"realm settings", http.MethodPut, "/admin/realms/trial", 1, "realm_settings"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fi := &faultInjector{method: tc.method, pattern: tc.pattern, nth: tc.nth, status: http.StatusBadRequest}
			a := newFaultySharedRealmAdmin(t, driftedSharedRealm(), fi)
			err := a.EnsureSharedRealm(context.Background(), "trial")
			require.Error(t, err)
			assert.Contains(t, err.Error(), tc.want)
		})
	}
}

// The web client is absent: ensureClient creates it, and a failed create
// fails the ensure.
func TestEnsureSharedRealm_CreateWebClientFailure(t *testing.T) {
	fi := &faultInjector{method: http.MethodPost, pattern: "/admin/realms/trial/clients", nth: 1, status: http.StatusBadRequest}
	a := newFaultySharedRealmAdmin(t, newFakeRealm(true), fi)
	err := a.EnsureSharedRealm(context.Background(), "trial")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "web_client")
}

// A create that fails for a reason other than a lost race is returned as is;
// a lost race whose fresh token cannot be minted fails on the token.
func TestEnsureSharedRealm_CreateFailures(t *testing.T) {
	t.Run("create rejected", func(t *testing.T) {
		f := newFakeRealm(false)
		f.createStatus = http.StatusBadRequest
		a := newSharedRealmAdmin(t, "trial", f)
		require.Error(t, a.EnsureSharedRealm(context.Background(), "trial"))
	})
	t.Run("token after lost race", func(t *testing.T) {
		f := newFakeRealm(false)
		f.createStatus = http.StatusConflict
		a := newFaultySharedRealmAdmin(t, f, &faultInjector{}, okTokenResponse(), failTokenResponse())
		err := a.EnsureSharedRealm(context.Background(), "trial")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "ensure_shared_realm: token")
	})
	t.Run("token at start", func(t *testing.T) {
		a := newFaultySharedRealmAdmin(t, driftedSharedRealm(), &faultInjector{}, failTokenResponse())
		err := a.EnsureSharedRealm(context.Background(), "trial")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "ensure_shared_realm: token")
	})
}
