package keycloak

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// fakeWebClients is a small in-memory Keycloak client store for the platform
// realm's operator client: list-by-clientId, get, create, update, protocol
// mappers and the default/optional scope moves. fail[<route>] makes a route
// answer 400; routes: get_clients, get_client, create_client, update_client,
// create_mapper, update_mapper, list_default_scopes, remove_default_scope,
// add_optional_scope.
type fakeWebClients struct {
	mu       sync.Mutex
	client   map[string]any // nil = absent
	fail     map[string]bool
	calls    int
	optional []string
	defaults []string
}

const (
	platformWebID  = "platform-web"
	platformWebUID = "uuid-platform-web"
)

func newFakeWebClients() *fakeWebClients {
	return &fakeWebClients{fail: map[string]bool{}, defaults: []string{"web-origins", "profile", "email"}}
}

func (f *fakeWebClients) failed(route string, w http.ResponseWriter) bool {
	if f.fail[route] {
		writeJSON(w, http.StatusBadRequest, `{"errorMessage":"`+route+`"}`)
		return true
	}
	return false
}

func (f *fakeWebClients) register(mux *http.ServeMux) {
	base := realmPath(platformRealmName, "clients")
	mux.HandleFunc("GET "+base, func(w http.ResponseWriter, _ *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		f.calls++
		if f.failed("get_clients", w) {
			return
		}
		if f.client == nil {
			writeJSON(w, http.StatusOK, `[]`)
			return
		}
		b, _ := json.Marshal([]map[string]any{{"id": platformWebUID, "clientId": platformWebID}})
		writeJSON(w, http.StatusOK, string(b))
	})
	mux.HandleFunc("GET "+base+"/{id}", func(w http.ResponseWriter, _ *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		if f.failed("get_client", w) {
			return
		}
		b, _ := json.Marshal(f.client)
		writeJSON(w, http.StatusOK, string(b))
	})
	mux.HandleFunc("POST "+base, func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		f.calls++
		if f.failed("create_client", w) {
			return
		}
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		body["id"] = platformWebUID
		f.client = body
		writeLocation(w, platformWebUID)
		w.WriteHeader(http.StatusCreated)
	})
	mux.HandleFunc("PUT "+base+"/{id}", func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		if f.failed("update_client", w) {
			return
		}
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		if f.client != nil {
			if m, ok := f.client["protocolMappers"]; ok {
				body["protocolMappers"] = m
			}
		}
		f.client = body
		w.WriteHeader(http.StatusNoContent)
	})
	mux.HandleFunc("POST "+base+"/{id}/protocol-mappers/models", func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		if f.failed("create_mapper", w) {
			return
		}
		var m map[string]any
		_ = json.NewDecoder(r.Body).Decode(&m)
		ms, _ := f.client["protocolMappers"].([]any)
		f.client["protocolMappers"] = append(ms, m)
		writeLocation(w, "mapper-"+m["name"].(string))
		w.WriteHeader(http.StatusCreated)
	})
	mux.HandleFunc("PUT "+base+"/{id}/protocol-mappers/models/{mid}", func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		if f.failed("update_mapper", w) {
			return
		}
		var m map[string]any
		_ = json.NewDecoder(r.Body).Decode(&m)
		ms, _ := f.client["protocolMappers"].([]any)
		for i, e := range ms {
			if e.(map[string]any)["name"] == m["name"] {
				ms[i] = m
			}
		}
		w.WriteHeader(http.StatusNoContent)
	})
	mux.HandleFunc("GET "+base+"/{id}/default-client-scopes", func(w http.ResponseWriter, _ *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		if f.failed("list_default_scopes", w) {
			return
		}
		var out []map[string]string
		for _, n := range f.defaults {
			out = append(out, map[string]string{"id": "sc-" + n, "name": n})
		}
		b, _ := json.Marshal(out)
		writeJSON(w, http.StatusOK, string(b))
	})
	mux.HandleFunc("DELETE "+base+"/{id}/default-client-scopes/{sid}", func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		if f.failed("remove_default_scope", w) {
			return
		}
		sid := strings.TrimPrefix(r.PathValue("sid"), "sc-")
		for i, n := range f.defaults {
			if n == sid {
				f.defaults = append(f.defaults[:i], f.defaults[i+1:]...)
				break
			}
		}
		w.WriteHeader(http.StatusNoContent)
	})
	mux.HandleFunc("PUT "+base+"/{id}/optional-client-scopes/{sid}", func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		if f.failed("add_optional_scope", w) {
			return
		}
		f.optional = append(f.optional, strings.TrimPrefix(r.PathValue("sid"), "sc-"))
		w.WriteHeader(http.StatusNoContent)
	})
}

func newPlatformWebAdmin(t *testing.T, f *fakeWebClients, web WebClientConfig) *Admin {
	t.Helper()
	a := newFakeAdmin(t, nil, func(mux *http.ServeMux) {
		(&fakePlatformRealm{}).register(mux)
		f.register(mux)
	})
	a.cfg.PlatformWeb = web
	return a
}

func mustWeb(t *testing.T, base, extra string) WebClientConfig {
	t.Helper()
	cfg, err := NewWebClientConfig("platform-web", base, extra)
	require.NoError(t, err)
	return cfg
}

func strs(v any) []string {
	var out []string
	for _, e := range v.([]any) {
		out = append(out, e.(string))
	}
	return out
}

// PLATFORM_WEB_BASE_URL unset: no client route is touched and the realm
// still converges.
func TestEnsurePlatformRealm_WebClientDisabled_TouchesNoClientRoute(t *testing.T) {
	f := newFakeWebClients()
	a := newPlatformWebAdmin(t, f, WebClientConfig{})
	require.NoError(t, a.EnsurePlatformRealm(context.Background(), platformRealmName))
	assert.Zero(t, f.calls)
	assert.Nil(t, f.client)
}

// An absent client is created with exact URIs, PKCE S256, no implicit,
// direct-grant or service-account flow, then gets the three public-client
// mappers and profile/email moved to optional.
func TestEnsurePlatformRealm_WebClientCreated(t *testing.T) {
	f := newFakeWebClients()
	a := newPlatformWebAdmin(t, f, mustWeb(t, "https://ops.example.test", "http://localhost:5174"))
	require.NoError(t, a.EnsurePlatformRealm(context.Background(), platformRealmName))

	c := f.client
	require.NotNil(t, c)
	assert.Equal(t, true, c["publicClient"])
	assert.Equal(t, true, c["standardFlowEnabled"])
	assert.Equal(t, false, c["implicitFlowEnabled"])
	assert.Equal(t, false, c["directAccessGrantsEnabled"])
	assert.Equal(t, false, c["serviceAccountsEnabled"])
	assert.Equal(t, []string{"https://ops.example.test/auth/callback", "http://localhost:5174/auth/callback"}, strs(c["redirectUris"]))
	assert.Equal(t, []string{"https://ops.example.test", "http://localhost:5174"}, strs(c["webOrigins"]))
	attrs := c["attributes"].(map[string]any)
	assert.Equal(t, "S256", attrs["pkce.code.challenge.method"])
	assert.Equal(t, "https://ops.example.test/##http://localhost:5174/", attrs["post.logout.redirect.uris"])

	var names []string
	for _, m := range c["protocolMappers"].([]any) {
		mm := m.(map[string]any)
		names = append(names, mm["name"].(string))
		if mm["name"] == audienceMapperName {
			assert.Equal(t, "platform-web", mm["config"].(map[string]any)["included.client.audience"])
		}
	}
	assert.ElementsMatch(t, []string{audienceMapperName, idTokenNameMapperName, idTokenEmailMapperName}, names)
	assert.ElementsMatch(t, []string{"profile", "email"}, f.optional, "name and email never default into access tokens")
	assert.Equal(t, []string{"web-origins"}, f.defaults)
}

// A drifted existing client (wildcard redirect, implicit on, old origin) is
// corrected, and a second run changes nothing further.
func TestEnsurePlatformRealm_WebClientDriftCorrectedAndIdempotent(t *testing.T) {
	f := newFakeWebClients()
	f.client = map[string]any{
		"id": platformWebUID, "clientId": platformWebID, "publicClient": false,
		"standardFlowEnabled": true, "implicitFlowEnabled": true, "directAccessGrantsEnabled": true,
		"redirectUris": []any{"https://old.example.test/*"}, "webOrigins": []any{"*"},
		"attributes": map[string]any{"pkce.code.challenge.method": "plain", "custom": "keep"},
	}
	a := newPlatformWebAdmin(t, f, mustWeb(t, "https://ops.example.test", ""))
	require.NoError(t, a.EnsurePlatformRealm(context.Background(), platformRealmName))
	require.NoError(t, a.EnsurePlatformRealm(context.Background(), platformRealmName))

	c := f.client
	assert.Equal(t, true, c["publicClient"])
	assert.Equal(t, false, c["implicitFlowEnabled"])
	assert.Equal(t, false, c["directAccessGrantsEnabled"])
	assert.Equal(t, []string{"https://ops.example.test/auth/callback"}, strs(c["redirectUris"]), "the old and wildcard URIs are replaced")
	assert.Equal(t, []string{"https://ops.example.test"}, strs(c["webOrigins"]))
	attrs := c["attributes"].(map[string]any)
	assert.Equal(t, "S256", attrs["pkce.code.challenge.method"])
	assert.Equal(t, "keep", attrs["custom"], "attributes this service does not own are kept")
	assert.Len(t, c["protocolMappers"], 3, "mappers are not duplicated by a second run")
}

// Every Keycloak call of the client converge fails the whole ensure, naming
// the step; the 30 s retry loop in cmd/server then retries it.
func TestEnsurePlatformRealm_WebClientStepFailuresSurface(t *testing.T) {
	for _, tc := range []struct {
		name, route, want string
		existing          bool
	}{
		{"get clients", "get_clients", "web_client", false},
		{"create client", "create_client", "web_client", false},
		{"get client", "get_client", "web_client", true},
		{"update client", "update_client", "web_client", true},
		{"create mapper", "create_mapper", "_mapper", false},
		{"list default scopes", "list_default_scopes", "client_scopes", false},
		{"remove default scope", "remove_default_scope", "client_scopes", false},
		{"add optional scope", "add_optional_scope", "client_scopes", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFakeWebClients()
			if tc.existing {
				f.client = map[string]any{"id": platformWebUID, "clientId": platformWebID}
			}
			f.fail[tc.route] = true
			a := newPlatformWebAdmin(t, f, mustWeb(t, "https://ops.example.test", ""))
			err := a.EnsurePlatformRealm(context.Background(), platformRealmName)
			require.Error(t, err)
			assert.Contains(t, err.Error(), "ensure_platform_realm")
			assert.Contains(t, err.Error(), tc.want)
		})
	}
}

// A drifted mapper (wrong audience) is rewritten, not duplicated.
func TestEnsurePlatformRealm_WebClientMapperDriftRewritten(t *testing.T) {
	f := newFakeWebClients()
	f.client = map[string]any{
		"id": platformWebUID, "clientId": platformWebID,
		"protocolMappers": []any{map[string]any{
			"id": "mapper-" + audienceMapperName, "name": audienceMapperName,
			"protocol": "openid-connect", "protocolMapper": "oidc-audience-mapper",
			"config": map[string]any{"included.client.audience": "wrong", "access.token.claim": "true"},
		}},
	}
	a := newPlatformWebAdmin(t, f, mustWeb(t, "https://ops.example.test", ""))
	require.NoError(t, a.EnsurePlatformRealm(context.Background(), platformRealmName))
	for _, m := range f.client["protocolMappers"].([]any) {
		mm := m.(map[string]any)
		if mm["name"] == audienceMapperName {
			assert.Equal(t, "platform-web", mm["config"].(map[string]any)["included.client.audience"])
		}
	}
}
