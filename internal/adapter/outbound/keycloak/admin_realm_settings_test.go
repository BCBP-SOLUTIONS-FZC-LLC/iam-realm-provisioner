package keycloak

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/Nerzal/gocloak/v15"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/iam-realm-provisioner/internal/core/domain"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/iam-realm-provisioner/internal/core/port"
)

// --- RealmConfigFromEnv ---

func lookup(m map[string]string) func(string) string { return func(k string) string { return m[k] } }

func TestRealmConfigFromLookup_UnsetIsUnmanaged(t *testing.T) {
	cfg, err := realmConfigFromLookup(lookup(map[string]string{"SMTP_PORT": "587", "SMTP_STARTTLS": "true"}))
	require.NoError(t, err)
	assert.Nil(t, cfg.SMTP, "no SMTP_HOST, no SMTP: realms keep their own")
	assert.Empty(t, cfg.LoginTheme)
}

func TestRealmConfigFromLookup_Full(t *testing.T) {
	cfg, err := realmConfigFromLookup(lookup(map[string]string{
		"SMTP_HOST": "email-smtp.ap-south-1.amazonaws.com", "SMTP_PORT": "2587", "SMTP_FROM": "no-reply@example.com",
		"SMTP_FROM_DISPLAY_NAME": "Tenders", "SMTP_REPLY_TO": "help@example.com", "SMTP_USER": "AKIA", "SMTP_PASSWORD": "pw",
		"KEYCLOAK_LOGIN_THEME": "tender", "KEYCLOAK_EMAIL_THEME": "tender-email",
	}))
	require.NoError(t, err)
	assert.Equal(t, "tender", cfg.LoginTheme)
	assert.Equal(t, "tender-email", cfg.EmailTheme)
	assert.Equal(t, map[string]string{
		"host": "email-smtp.ap-south-1.amazonaws.com", "port": "2587", "from": "no-reply@example.com",
		"fromDisplayName": "Tenders", "replyTo": "help@example.com", "starttls": "true", "ssl": "false",
		"auth": "true", "user": "AKIA", "password": "pw",
	}, cfg.SMTP.smtpServer())
}

func TestRealmConfigFromLookup_NoAuthRelay(t *testing.T) {
	cfg, err := realmConfigFromLookup(lookup(map[string]string{"SMTP_HOST": "mailpit", "SMTP_FROM": "a@b.c", "SMTP_STARTTLS": "false", "SMTP_PORT": "1025"}))
	require.NoError(t, err)
	m := cfg.SMTP.smtpServer()
	assert.Equal(t, "false", m["auth"])
	assert.NotContains(t, m, "user")
	assert.NotContains(t, m, "password")
}

func TestRealmConfigFromLookup_Rejects(t *testing.T) {
	for name, env := range map[string]map[string]string{
		"from without host":     {"SMTP_FROM": "a@b.c"},
		"user without host":     {"SMTP_USER": "u"},
		"host without from":     {"SMTP_HOST": "h"},
		"from not an address":   {"SMTP_HOST": "h", "SMTP_FROM": "nobody"},
		"user without password": {"SMTP_HOST": "h", "SMTP_FROM": "a@b.c", "SMTP_USER": "u"},
		"password without user": {"SMTP_HOST": "h", "SMTP_FROM": "a@b.c", "SMTP_PASSWORD": "p"},
		"bad port":              {"SMTP_HOST": "h", "SMTP_FROM": "a@b.c", "SMTP_PORT": "smtp"},
		"port out of range":     {"SMTP_HOST": "h", "SMTP_FROM": "a@b.c", "SMTP_PORT": "70000"},
		"bad bool":              {"SMTP_HOST": "h", "SMTP_FROM": "a@b.c", "SMTP_SSL": "yes please"},
		"starttls and ssl":      {"SMTP_HOST": "h", "SMTP_FROM": "a@b.c", "SMTP_SSL": "true"},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := realmConfigFromLookup(lookup(env))
			require.Error(t, err)
		})
	}
}

func TestRealmConfigFromEnv(t *testing.T) {
	t.Setenv("SMTP_HOST", "h")
	t.Setenv("SMTP_FROM", "a@b.c")
	cfg, err := RealmConfigFromEnv()
	require.NoError(t, err)
	assert.Equal(t, 587, cfg.SMTP.Port)
	assert.True(t, cfg.SMTP.StartTLS)
}

// --- applyRealmSettings ---

func TestApplyRealmSettings_EnvironmentSettings(t *testing.T) {
	var got map[string]any
	a := newFakeAdmin(t, nil, func(mux *http.ServeMux) { tokenSettingsHandler(mux, "acme", &got) })
	a.cfg.Realm = RealmConfig{LoginTheme: "tender", EmailTheme: "tender-email", SMTP: &SMTPConfig{Host: "h", Port: 587, From: "a@b.c", StartTLS: true}}
	require.NoError(t, a.applyRealmSettings(context.Background(), "tok", "acme", "tender-browser"))
	assert.Equal(t, "tender", got["loginTheme"])
	assert.Equal(t, "tender-email", got["emailTheme"])
	assert.Equal(t, "tender-browser", got["browserFlow"])
	assert.Equal(t, true, got["resetPasswordAllowed"], "password reset is converged, not only set at create")
	// HLD §11.4 / G-5: the lockout thresholds converge onto existing realms too.
	assert.Equal(t, true, got["bruteForceProtected"])
	assert.Equal(t, false, got["permanentLockout"], "an explicit false must be sent, not omitted")
	assert.Equal(t, 10.0, got["failureFactor"])
	assert.Equal(t, 60.0, got["waitIncrementSeconds"])
	assert.Equal(t, 900.0, got["maxFailureWaitSeconds"])
	assert.Equal(t, 43200.0, got["maxDeltaTimeSeconds"])
	assert.Equal(t, 1000.0, got["quickLoginCheckMilliSeconds"])
	smtp, _ := got["smtpServer"].(map[string]any)
	assert.Equal(t, "h", smtp["host"])
}

func TestApplyRealmSettings_EnvOnlyWithBareTemplate(t *testing.T) {
	p := t.TempDir() + "/tpl.json"
	require.NoError(t, os.WriteFile(p, []byte(`{"sslRequired":"external"}`), 0o600))
	t.Setenv("REALM_TEMPLATE_PATH", p)
	var got map[string]any
	a := newFakeAdmin(t, nil, func(mux *http.ServeMux) { tokenSettingsHandler(mux, "acme", &got) })
	a.cfg.Realm = RealmConfig{LoginTheme: "tender"}
	require.NoError(t, a.applyRealmSettings(context.Background(), "tok", "acme", ""))
	assert.Equal(t, map[string]any{"loginTheme": "tender"}, got)
}

func TestApplyRealmSettings_TemplateDecodeError(t *testing.T) {
	p := t.TempDir() + "/tpl.json"
	require.NoError(t, os.WriteFile(p, []byte(`{"resetPasswordAllowed":"yes"}`), 0o600))
	t.Setenv("REALM_TEMPLATE_PATH", p)
	a := newFakeAdmin(t, nil, nil)
	require.Error(t, a.applyRealmSettings(context.Background(), "tok", "acme", ""))
}

// --- ensureMFAFlow ---

func newFlowAdmin(t *testing.T, f *fakeAuthFlows) *Admin {
	t.Helper()
	return newFakeAdmin(t, nil, func(mux *http.ServeMux) { f.register(mux, "acme") })
}

func TestEnsureMFAFlow_BuildsTheFlowOnceAndConverges(t *testing.T) {
	f := newFakeAuthFlows()
	a := newFlowAdmin(t, f)
	alias, err := a.ensureMFAFlow(context.Background(), "tok", "acme")
	require.NoError(t, err)
	assert.Equal(t, "tender-browser", alias)

	type row struct {
		level              int
		name, req, cfgRole string
		negate             string
	}
	var rows []row
	for _, e := range f.execs("tender-browser") {
		name, _ := e["displayName"].(string)
		if p, _ := e["providerId"].(string); p != "" {
			name = p
		}
		r := row{level: e["level"].(int), name: name, req: e["requirement"].(string)}
		if id, _ := e["authenticationConfig"].(string); id != "" {
			cfg := f.configs[id]["config"].(map[string]any)
			r.cfgRole, r.negate = cfg["condUserRole"].(string), cfg["negate"].(string)
		}
		rows = append(rows, r)
	}
	assert.Equal(t, []row{
		{0, "auth-cookie", "ALTERNATIVE", "", ""},
		{0, "tender-browser forms", "ALTERNATIVE", "", ""},
		{1, "auth-username-password-form", "REQUIRED", "", ""},
		{1, "tender-browser Browser - Conditional OTP", "CONDITIONAL", "", ""},
		{2, "conditional-user-configured", "REQUIRED", "", ""},
		{2, "auth-otp-form", "REQUIRED", "", ""},
		{2, "conditional-user-role", "REQUIRED", "requires-mfa", "true"},
		{1, "tender-browser requires-mfa", "CONDITIONAL", "", ""},
		{2, "conditional-user-role", "REQUIRED", "requires-mfa", "false"},
		{2, "auth-otp-form", "REQUIRED", "", ""},
	}, rows)

	// A second run changes nothing but the two condition configs (which are
	// rewritten to their wanted value every time).
	writes := f.writes
	_, err = a.ensureMFAFlow(context.Background(), "tok", "acme")
	require.NoError(t, err)
	assert.Equal(t, writes+2, f.writes)
	assert.Equal(t, 1, f.copies)
	assert.Len(t, f.execs("tender-browser"), len(rows))
}

func TestEnsureMFAFlow_UnrecognisedFlowIsAnError(t *testing.T) {
	t.Run("no forms subflow", func(t *testing.T) {
		f := newFakeAuthFlows()
		f.flows["tender-browser"] = []*fakeExec{{id: "x", display: "Cookie", provider: "auth-cookie", requirement: "ALTERNATIVE"}}
		_, err := newFlowAdmin(t, f).ensureMFAFlow(context.Background(), "tok", "acme")
		require.ErrorContains(t, err, "no forms subflow")
	})
	t.Run("no conditional OTP subflow", func(t *testing.T) {
		f := newFakeAuthFlows()
		f.flows["tender-browser"] = []*fakeExec{{id: "x", display: "tender-browser forms", requirement: "ALTERNATIVE", subflow: "tender-browser forms"}}
		f.flows["tender-browser forms"] = nil
		_, err := newFlowAdmin(t, f).ensureMFAFlow(context.Background(), "tok", "acme")
		require.ErrorContains(t, err, "no Conditional OTP subflow")
	})
}

func TestEnsureMFAFlow_DecodeAndTransportErrors(t *testing.T) {
	a := newFakeAdmin(t, nil, func(mux *http.ServeMux) {
		mux.HandleFunc("GET "+realmPath("acme", "authentication", "flows"), func(w http.ResponseWriter, _ *http.Request) {
			writeJSON(w, http.StatusOK, `not json`)
		})
	})
	_, err := a.ensureMFAFlow(context.Background(), "tok", "acme")
	require.ErrorContains(t, err, "decode")

	b := newFakeAdmin(t, nil, func(mux *http.ServeMux) {
		mux.HandleFunc("GET "+realmPath("acme", "authentication", "flows"), hijackAndClose(t))
	})
	_, err = b.ensureMFAFlow(context.Background(), "tok", "acme")
	require.Error(t, err)
}

// A provider that Keycloak accepts but never lists (a broken server) is
// reported rather than looped on.
func TestEnsureChildExec_MissingAfterAdd(t *testing.T) {
	f := newFakeAuthFlows()
	f.copyBrowser("tender-browser")
	f.dropAdds = true
	_, err := newFlowAdmin(t, f).ensureChildExec(context.Background(), "tok", "acme", "tender-browser forms", "made-up-provider", "REQUIRED")
	require.ErrorContains(t, err, "missing")
}

func TestEnsureRequirement_NotFound(t *testing.T) {
	f := newFakeAuthFlows()
	f.copyBrowser("tender-browser")
	err := newFlowAdmin(t, f).ensureRequirement(context.Background(), "tok", "acme", func(flowExecution) bool { return false }, "REQUIRED")
	require.ErrorContains(t, err, "not found")
}

func TestSubflowChildren_NotFound(t *testing.T) {
	f := newFakeAuthFlows()
	f.copyBrowser("tender-browser")
	_, err := newFlowAdmin(t, f).subflowChildren(context.Background(), "tok", "acme", "nope")
	require.ErrorContains(t, err, "not found")
}

// Two replicas converging at once can both add the same execution
// (Keycloak accepts duplicates). An unconfigured duplicate role condition
// never matches and would switch MFA off, so extras are deleted, keeping
// the configured one.
func TestEnsureMFAFlow_RemovesDuplicateExecutions(t *testing.T) {
	f := newFakeAuthFlows()
	a := newFlowAdmin(t, f)
	_, err := a.ensureMFAFlow(context.Background(), "tok", "acme")
	require.NoError(t, err)
	want := len(f.execs("tender-browser"))

	// The losing replica's adds: an unconfigured role condition first in
	// each subflow, and a second OTP Form.
	f.mu.Lock()
	for _, alias := range []string{"tender-browser Browser - Conditional OTP", "tender-browser requires-mfa"} {
		f.flows[alias] = append([]*fakeExec{{id: f.id(), provider: providerConditionUserRole, requirement: "DISABLED"}}, f.flows[alias]...)
	}
	f.flows["tender-browser requires-mfa"] = append(f.flows["tender-browser requires-mfa"], &fakeExec{id: f.id(), provider: providerOTPForm, requirement: "DISABLED"})
	f.mu.Unlock()

	_, err = a.ensureMFAFlow(context.Background(), "tok", "acme")
	require.NoError(t, err)
	execs := f.execs("tender-browser")
	assert.Len(t, execs, want, "every duplicate removed")
	for _, e := range execs {
		if e["providerId"] == providerConditionUserRole {
			assert.NotEmpty(t, e["authenticationConfig"], "the configured condition is the one kept")
		}
	}
}

func TestDeleteExecution_Error(t *testing.T) {
	a := newFakeAdmin(t, nil, func(mux *http.ServeMux) {
		mux.HandleFunc("DELETE "+realmPath("acme", "authentication", "executions", "x1"), func(w http.ResponseWriter, _ *http.Request) {
			writeJSON(w, http.StatusInternalServerError, `{}`)
		})
	})
	err := a.deleteExecution(context.Background(), "tok", "acme", flowExecution{raw: map[string]any{"id": "x1", "displayName": "c"}})
	require.ErrorContains(t, err, "mfa_flow: delete")
}

// --- ConvergeRealm ---

func TestConvergeRealm_DedicatedRealm(t *testing.T) {
	f := driftedSharedRealm()
	a := newFakeAdmin(t, nil, func(mux *http.ServeMux) { f.register(t, mux, "tenant-acme") })
	a.cfg.Web = webCfg()
	a.cfg.Realm = RealmConfig{SMTP: &SMTPConfig{Host: "h", Port: 587, From: "a@b.c", StartTLS: true}}
	require.NoError(t, a.ConvergeRealm(context.Background(), "tenant-acme"))
	assertHardenedWebClient(t, f.updated[0])
	for k := range f.mapperCreates {
		assert.False(t, strings.HasSuffix(k, "/tenant_id"), "a dedicated realm gets no tenant_id mapper: %s", k)
	}
	assert.Equal(t, "tender-browser", f.tokenSettings["browserFlow"])
	assert.NotNil(t, f.tokenSettings["smtpServer"])
}

func TestConvergeRealm_Errors(t *testing.T) {
	t.Run("no web config", func(t *testing.T) {
		a := newFakeAdmin(t, nil, nil)
		require.ErrorContains(t, a.ConvergeRealm(context.Background(), "tenant-acme"), "web client config")
	})
	t.Run("token", func(t *testing.T) {
		a := newFakeAdmin(t, []tokenResponse{failTokenResponse()}, nil)
		a.cfg.Web = webCfg()
		require.ErrorContains(t, a.ConvergeRealm(context.Background(), "tenant-acme"), "converge_realm: token")
	})
}

// --- MigrateUser recovery (G-2) ---

func migrateFixture(t *testing.T, importStatus int, targetHasUser bool, restoreStatus int) (*Admin, *int32) {
	t.Helper()
	userID := "11111111-1111-1111-1111-111111111111"
	var restores int32
	a := newFakeAdmin(t, nil, func(mux *http.ServeMux) {
		mux.HandleFunc("GET "+realmPath("trial", "users", userID), func(w http.ResponseWriter, _ *http.Request) {
			writeJSON(w, http.StatusOK, `{"id":"`+userID+`","username":"a@example.com"}`)
		})
		mux.HandleFunc("GET "+realmPath("trial", "users", userID, "credentials"), func(w http.ResponseWriter, _ *http.Request) {
			writeJSON(w, http.StatusOK, `[]`)
		})
		mux.HandleFunc("DELETE "+realmPath("trial", "users", userID), func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusNoContent)
		})
		mux.HandleFunc("POST "+realmPath("acme", "partialImport"), func(w http.ResponseWriter, _ *http.Request) {
			writeJSON(w, importStatus, `{"added":1}`)
		})
		mux.HandleFunc("GET "+realmPath("acme", "users", userID), func(w http.ResponseWriter, _ *http.Request) {
			if targetHasUser {
				writeJSON(w, http.StatusOK, `{"id":"`+userID+`"}`)
				return
			}
			writeJSON(w, http.StatusNotFound, `{}`)
		})
		mux.HandleFunc("POST "+realmPath("trial", "partialImport"), func(w http.ResponseWriter, r *http.Request) {
			atomic.AddInt32(&restores, 1)
			var body struct{ Users []gocloak.User }
			_ = json.NewDecoder(r.Body).Decode(&body)
			// The delete took the credentials, so the restored user needs the
			// same set-up action as a migrated one.
			assert.Equal(t, []string{"UPDATE_PASSWORD"}, body.Users[0].RequiredActions)
			writeJSON(w, restoreStatus, `{"added":1}`)
		})
	})
	return a, &restores
}

func TestMigrateUser_LostImportResponseIsSuccess(t *testing.T) {
	a, restores := migrateFixture(t, http.StatusInternalServerError, true, http.StatusOK)
	_, err := a.MigrateUser(context.Background(), "trial", "acme", uuid.MustParse("11111111-1111-1111-1111-111111111111"))
	require.NoError(t, err)
	assert.Zero(t, *restores)
}

func TestMigrateUser_FailedImportRestoresSource(t *testing.T) {
	a, restores := migrateFixture(t, http.StatusBadRequest, false, http.StatusOK)
	_, err := a.MigrateUser(context.Background(), "trial", "acme", uuid.MustParse("11111111-1111-1111-1111-111111111111"))
	require.ErrorContains(t, err, "source user restored")
	require.ErrorIs(t, err, port.ErrSourceUserRestored, "the caller emails a restored user")
	var de *domain.Error
	require.ErrorAs(t, err, &de, "still a domain error for the caller's mapping")
	assert.EqualValues(t, 1, *restores)
}

func TestMigrateUser_FailedImportAndRestore(t *testing.T) {
	a, _ := migrateFixture(t, http.StatusBadRequest, false, http.StatusInternalServerError)
	_, err := a.MigrateUser(context.Background(), "trial", "acme", uuid.MustParse("11111111-1111-1111-1111-111111111111"))
	require.ErrorContains(t, err, "source restore also failed")
	require.NotErrorIs(t, err, port.ErrSourceUserRestored)
}

// --- CreateTrialUser honors SHARED_TRIAL_REALM ---

func TestCreateTrialUser_UsesConfiguredSharedRealm(t *testing.T) {
	var created, verified int32
	a := newFakeAdmin(t, nil, func(mux *http.ServeMux) {
		mux.HandleFunc("POST "+realmPath("trial-eu", "users"), func(w http.ResponseWriter, _ *http.Request) {
			atomic.AddInt32(&created, 1)
			writeLocation(w, "22222222-2222-2222-2222-222222222222")
			writeJSON(w, http.StatusCreated, `{}`)
		})
		mux.HandleFunc("PUT "+realmPath("trial-eu", "users", "22222222-2222-2222-2222-222222222222", "send-verify-email"), func(w http.ResponseWriter, _ *http.Request) {
			atomic.AddInt32(&verified, 1)
			w.WriteHeader(http.StatusNoContent)
		})
	})
	a.cfg.SharedRealm = "trial-eu"
	_, err := a.CreateTrialUser(context.Background(), port.CreateUserRequest{Email: "a@example.com", FullName: "A", TenantID: uuid.New()})
	require.NoError(t, err)
	assert.EqualValues(t, 1, created)
	assert.EqualValues(t, 1, verified)
}

// G-3: MigrateUser signs out only the user it moves, right before the
// delete — and not at all when it fails before deleting anyone.
func TestMigrateUser_SignsOutOnlyThisUserBeforeTheDelete(t *testing.T) {
	userID := "33333333-3333-3333-3333-333333333333"
	var calls []string
	a := newFakeAdmin(t, nil, func(mux *http.ServeMux) {
		mux.HandleFunc("GET "+realmPath("trial", "users", userID), func(w http.ResponseWriter, _ *http.Request) {
			writeJSON(w, http.StatusOK, `{"id":"`+userID+`"}`)
		})
		mux.HandleFunc("GET "+realmPath("trial", "users", userID, "credentials"), func(w http.ResponseWriter, _ *http.Request) {
			writeJSON(w, http.StatusOK, `[]`)
		})
		mux.HandleFunc("POST "+realmPath("trial", "users", userID, "logout"), func(w http.ResponseWriter, _ *http.Request) {
			calls = append(calls, "logout")
			writeJSON(w, http.StatusBadRequest, `{}`) // best-effort: a failure does not stop the move
		})
		mux.HandleFunc("DELETE "+realmPath("trial", "users", userID), func(w http.ResponseWriter, _ *http.Request) {
			calls = append(calls, "delete")
			w.WriteHeader(http.StatusNoContent)
		})
		mux.HandleFunc("POST "+realmPath("acme", "partialImport"), func(w http.ResponseWriter, _ *http.Request) {
			writeJSON(w, http.StatusOK, `{"added":1}`)
		})
	})
	_, err := a.MigrateUser(context.Background(), "trial", "acme", uuid.MustParse(userID))
	require.NoError(t, err)
	assert.Equal(t, []string{"logout", "delete"}, calls)
}

// A tenant's users are read page by page: Keycloak returns at most `max`
// per call, so one call missed everyone past the first 100.
func TestListUsersByTenant_ReadsEveryPage(t *testing.T) {
	tenant := uuid.New()
	total := usersPageSize*2 + 7
	var firsts []string
	a := newFakeAdmin(t, nil, func(mux *http.ServeMux) {
		mux.HandleFunc("GET "+realmPath("trial", "users"), func(w http.ResponseWriter, r *http.Request) {
			first, _ := strconv.Atoi(r.URL.Query().Get("first"))
			max, _ := strconv.Atoi(r.URL.Query().Get("max"))
			firsts = append(firsts, r.URL.Query().Get("first"))
			var users []string
			for i := first; i < total && i < first+max; i++ {
				users = append(users, fmt.Sprintf(`{"id":"%s"}`, uuid.NewSHA1(uuid.Nil, []byte(strconv.Itoa(i)))))
			}
			writeJSON(w, http.StatusOK, "["+strings.Join(users, ",")+"]")
		})
	})
	ids, err := a.ListUsersByTenant(context.Background(), "trial", tenant)
	require.NoError(t, err)
	assert.Len(t, ids, total)
	assert.Equal(t, []string{"0", "100", "200"}, firsts)
}
