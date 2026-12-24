package jobs

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/iam-realm-provisioner/internal/adapter/outbound/orgmembership"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/iam-realm-provisioner/internal/core/domain"
)

type fakeOrgMembership struct {
	needs map[uuid.UUID]bool
	err   map[uuid.UUID]error
}

func (f *fakeOrgMembership) HasResidualMFARequirement(_ context.Context, _, userID uuid.UUID) (bool, error) {
	return f.needs[userID], f.err[userID]
}

func (f *fakeOrgMembership) SetAutomationPrincipalID(_ context.Context, _, _ uuid.UUID) error {
	return nil
}

func (f *fakeOrgMembership) ListMemberRoles(_ context.Context, _, _ uuid.UUID) ([]uuid.UUID, []string, error) {
	return nil, nil, nil
}

func (f *fakeOrgMembership) ListRoleHolders(_ context.Context, _, _ uuid.UUID) ([]uuid.UUID, error) {
	return nil, nil
}

type backfillWorld struct {
	jctx     *Context
	om       *fakeOrgMembership
	users    map[uuid.UUID][]uuid.UUID // tenant -> users
	holds    map[uuid.UUID]bool        // user -> already holds requires-mfa
	assigned []uuid.UUID
	rows     []*domain.TenantRealm
}

func newBackfillWorld() *backfillWorld {
	jctx, kc, realms, _, _, _ := newTestContext()
	w := &backfillWorld{
		jctx:  jctx,
		om:    &fakeOrgMembership{needs: map[uuid.UUID]bool{}, err: map[uuid.UUID]error{}},
		users: map[uuid.UUID][]uuid.UUID{},
		holds: map[uuid.UUID]bool{},
	}
	jctx.OrgMembership = w.om
	realms.ListLiveRealmsFn = func(_ context.Context, after uuid.UUID, limit int) ([]*domain.TenantRealm, error) {
		start := 0
		for i, r := range w.rows {
			if r.TenantID == after {
				start = i + 1
			}
		}
		return w.rows[start:min(start+limit, len(w.rows))], nil
	}
	kc.ListUsersByTenantFn = func(_ context.Context, _ string, tenantID uuid.UUID) ([]uuid.UUID, error) {
		return w.users[tenantID], nil
	}
	kc.HasRequiresMFAFn = func(_ context.Context, _ string, userID uuid.UUID) (bool, error) { return w.holds[userID], nil }
	kc.AssignRequiresMFAFn = func(_ context.Context, _ string, userID uuid.UUID) error {
		w.assigned = append(w.assigned, userID)
		w.holds[userID] = true
		return nil
	}
	return w
}

func (w *backfillWorld) tenant(realm string, strategy domain.RealmStrategy, users ...uuid.UUID) uuid.UUID {
	id := uuid.New()
	w.rows = append(w.rows, &domain.TenantRealm{TenantID: id, RealmName: realm, Strategy: strategy})
	w.users[id] = users
	return id
}

// Only users O&M says need MFA and who lack the role are assigned, in both
// shared and dedicated realms; the rest are skipped.
func TestMfaRoleBackfill_AssignsOnlyWhereNeededAndMissing(t *testing.T) {
	w := newBackfillWorld()
	owner, member, owner2, admin := uuid.New(), uuid.New(), uuid.New(), uuid.New()
	w.tenant("trial", domain.RealmStrategyShared, owner, member)
	w.tenant("tenant-acme", domain.RealmStrategyDedicated, owner2, admin)
	w.om.needs[owner], w.om.needs[owner2], w.om.needs[admin] = true, true, true
	w.holds[owner2] = true // event path already assigned it

	res, err := MfaRoleBackfill(context.Background(), w.jctx)
	require.NoError(t, err)
	assert.ElementsMatch(t, []uuid.UUID{owner, admin}, w.assigned)
	assert.Equal(t, Result{Attempted: 4, Succeeded: 2, Skipped: 2}, res)
}

// Re-running assigns nothing more.
func TestMfaRoleBackfill_Idempotent(t *testing.T) {
	w := newBackfillWorld()
	owner := uuid.New()
	w.tenant("trial", domain.RealmStrategyShared, owner)
	w.om.needs[owner] = true

	_, err := MfaRoleBackfill(context.Background(), w.jctx)
	require.NoError(t, err)
	res, err := MfaRoleBackfill(context.Background(), w.jctx)
	require.NoError(t, err)
	assert.Equal(t, []uuid.UUID{owner}, w.assigned, "assigned once across both runs")
	assert.Equal(t, Result{Attempted: 1, Skipped: 1}, res)
}

// A dry run reports the same count and writes nothing.
func TestMfaRoleBackfill_DryRun_WritesNothing(t *testing.T) {
	w := newBackfillWorld()
	owner := uuid.New()
	w.tenant("tenant-acme", domain.RealmStrategyDedicated, owner)
	w.om.needs[owner] = true
	w.jctx.DryRun = true

	res, err := MfaRoleBackfill(context.Background(), w.jctx)
	require.NoError(t, err)
	assert.Empty(t, w.assigned)
	assert.Equal(t, Result{Attempted: 1, Succeeded: 1}, res)
}

// It never revokes: a holder O&M no longer lists is left alone.
func TestMfaRoleBackfill_NeverRevokes(t *testing.T) {
	w := newBackfillWorld()
	user := uuid.New()
	w.tenant("trial", domain.RealmStrategyShared, user)
	w.holds[user] = true // holds the role, O&M says no requirement
	w.jctx.Keycloak.(*mockKeycloakAdmin).RevokeRequiresMFAFn = func(context.Context, string, uuid.UUID) error {
		t.Fatal("backfill must never revoke")
		return nil
	}

	res, err := MfaRoleBackfill(context.Background(), w.jctx)
	require.NoError(t, err)
	assert.Equal(t, Result{Attempted: 1, Skipped: 1}, res)
	assert.True(t, w.holds[user])
}

// A user or tenant that fails is counted and never stops the sweep; O&M
// being unreachable for one user must not be read as "no requirement".
func TestMfaRoleBackfill_FailuresAreCountedAndSweepContinues(t *testing.T) {
	w := newBackfillWorld()
	badOM, badAssign, good, other := uuid.New(), uuid.New(), uuid.New(), uuid.New()
	w.tenant("trial", domain.RealmStrategyShared, badOM, badAssign, good)
	brokenTenant := w.tenant("tenant-broken", domain.RealmStrategyDedicated)
	w.tenant("tenant-ok", domain.RealmStrategyDedicated, other)
	w.om.err[badOM] = errors.New("O&M down")
	w.om.needs[badAssign], w.om.needs[good], w.om.needs[other] = true, true, true
	kc := w.jctx.Keycloak.(*mockKeycloakAdmin)
	assign := kc.AssignRequiresMFAFn
	kc.AssignRequiresMFAFn = func(ctx context.Context, realm string, id uuid.UUID) error {
		if id == badAssign {
			return errors.New("keycloak down")
		}
		return assign(ctx, realm, id)
	}
	list := kc.ListUsersByTenantFn
	kc.ListUsersByTenantFn = func(ctx context.Context, realm string, id uuid.UUID) ([]uuid.UUID, error) {
		if id == brokenTenant {
			return nil, errors.New("keycloak down")
		}
		return list(ctx, realm, id)
	}

	res, err := MfaRoleBackfill(context.Background(), w.jctx)
	require.NoError(t, err)
	assert.ElementsMatch(t, []uuid.UUID{good, other}, w.assigned)
	assert.Equal(t, Result{Attempted: 4, Succeeded: 2, Failed: 3}, res, "badOM + badAssign + the tenant whose users could not be listed")
}

// Pages through every live realm.
func TestMfaRoleBackfill_PagesThroughEveryRealm(t *testing.T) {
	w := newBackfillWorld()
	w.jctx.BatchLimit = 2
	for range 5 {
		u := uuid.New()
		w.tenant("tenant-x", domain.RealmStrategyDedicated, u)
		w.om.needs[u] = true
	}

	res, err := MfaRoleBackfill(context.Background(), w.jctx)
	require.NoError(t, err)
	assert.Len(t, w.assigned, 5)
	assert.Equal(t, Result{Attempted: 5, Succeeded: 5}, res)
}

// Without the O&M client it refuses to run rather than assign nothing.
func TestMfaRoleBackfill_NoOrgMembership_Errors(t *testing.T) {
	jctx, _, _, _, _, _ := newTestContext()
	_, err := MfaRoleBackfill(context.Background(), jctx)
	require.Error(t, err)
}

// The backfill reads the same MFA-required set as the consumer and the
// revoke check (RP-D35), through the real O&M adapter: owner, admin,
// tender_admin, reviewer and approver are assigned; a plain member is not.
func TestMfaRoleBackfill_UsesTheSharedRoleSet_ThroughTheRealOrgMembershipClient(t *testing.T) {
	roleOf := map[uuid.UUID]string{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id, err := uuid.Parse(r.URL.Path[len("/api/v1/internal/users/") : len("/api/v1/internal/users/")+36])
		if err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		body := roleOf[id]
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(body))
	}))
	defer srv.Close()

	w := newBackfillWorld()
	w.jctx.OrgMembership = orgmembership.New(srv.URL, 5*time.Second, &mockLogger{})
	want := map[string]bool{}
	var users []uuid.UUID
	for name, body := range map[string]string{
		"owner":        `{"roles":["member","tenant_owner"],"departments":[]}`,
		"admin":        `{"roles":["member","tenant_admin"],"departments":[]}`,
		"tender_admin": `{"roles":["member","tender_admin"],"departments":[]}`,
		"reviewer":     `{"roles":["member"],"departments":[{"role_level":"reviewer"}]}`,
		"approver":     `{"roles":["member"],"departments":[{"role_level":"approver"}]}`,
		"member":       `{"roles":["member"],"departments":[{"role_level":"preparator"}]}`,
	} {
		id := uuid.New()
		roleOf[id] = body
		users = append(users, id)
		want[id.String()] = name != "member"
	}
	w.tenant("tenant-acme", domain.RealmStrategyDedicated, users...)

	res, err := MfaRoleBackfill(context.Background(), w.jctx)
	require.NoError(t, err)
	assert.Equal(t, Result{Attempted: 6, Succeeded: 5, Skipped: 1}, res)
	for _, id := range w.assigned {
		assert.True(t, want[id.String()], "a plain member must not be assigned")
	}
	assert.Len(t, w.assigned, 5)
}
