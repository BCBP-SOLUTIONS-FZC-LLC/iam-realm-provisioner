package keycloak

import (
	"context"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/iam-realm-provisioner/internal/core/port"
)

// A concurrent replica may already have deleted the duplicate: 404 is done.
func TestDeleteExecution_NotFoundIsDone(t *testing.T) {
	a := newFakeAdmin(t, nil, func(mux *http.ServeMux) {
		mux.HandleFunc("DELETE "+realmPath("acme", "authentication", "executions", "x1"), func(w http.ResponseWriter, _ *http.Request) {
			writeJSON(w, http.StatusNotFound, `{}`)
		})
	})
	require.NoError(t, a.deleteExecution(context.Background(), "tok", "acme", flowExecution{raw: map[string]any{"id": "x1"}}))
}

// Failures before the import leave the target untouched, so the caller may
// still tear down a target no earlier user reached.
func TestMigrateUser_EarlyFailureLeavesTargetUntouched(t *testing.T) {
	userID := uuid.New()
	a := newFakeAdmin(t, nil, func(mux *http.ServeMux) {
		mux.HandleFunc("GET "+realmPath("trial", "users", userID.String()), func(w http.ResponseWriter, _ *http.Request) {
			writeJSON(w, http.StatusBadRequest, `{}`)
		})
	})
	_, err := a.MigrateUser(context.Background(), "trial", "acme", userID)
	require.ErrorIs(t, err, port.ErrTargetUntouched)
}

// A restored user is not in the target either.
func TestMigrateUser_RestoredLeavesTargetUntouched(t *testing.T) {
	a, _ := migrateFixture(t, http.StatusBadRequest, false, http.StatusOK)
	_, err := a.MigrateUser(context.Background(), "trial", "acme", uuid.MustParse("11111111-1111-1111-1111-111111111111"))
	require.ErrorIs(t, err, port.ErrTargetUntouched)
}

// When the restore fails too, the user may be in neither realm: the
// target must never be torn down.
func TestMigrateUser_FailedImportAndRestoreIsNotUntouched(t *testing.T) {
	a, _ := migrateFixture(t, http.StatusBadRequest, false, http.StatusInternalServerError)
	_, err := a.MigrateUser(context.Background(), "trial", "acme", uuid.MustParse("11111111-1111-1111-1111-111111111111"))
	require.NotErrorIs(t, err, port.ErrTargetUntouched)
}

// The offboarding export reads every page of users: the realm is deleted on
// the strength of it, so a truncated export loses users for good.
func TestExportRealm_ReadsEveryPageOfUsers(t *testing.T) {
	total := usersPageSize + 3
	a := newFakeAdmin(t, nil, func(mux *http.ServeMux) {
		mux.HandleFunc("GET "+realmPath("acme"), func(w http.ResponseWriter, _ *http.Request) {
			writeJSON(w, http.StatusOK, `{"realm":"acme"}`)
		})
		mux.HandleFunc("GET "+realmPath("acme", "users"), func(w http.ResponseWriter, r *http.Request) {
			first, _ := strconv.Atoi(r.URL.Query().Get("first"))
			max, _ := strconv.Atoi(r.URL.Query().Get("max"))
			var users []string
			for i := first; i < total && i < first+max; i++ {
				users = append(users, fmt.Sprintf(`{"id":"u%d"}`, i))
			}
			writeJSON(w, http.StatusOK, "["+strings.Join(users, ",")+"]")
		})
		mux.HandleFunc("GET "+realmPath("acme", "users", "{id}", "credentials"), func(w http.ResponseWriter, _ *http.Request) {
			writeJSON(w, http.StatusOK, `[]`)
		})
		mux.HandleFunc("GET "+realmPath("acme", "identity-provider", "instances"), func(w http.ResponseWriter, _ *http.Request) {
			writeJSON(w, http.StatusOK, `[]`)
		})
	})
	raw, err := a.ExportRealm(context.Background(), "acme")
	require.NoError(t, err)
	assert.Equal(t, total, strings.Count(string(raw), `"id":"u`))
}
