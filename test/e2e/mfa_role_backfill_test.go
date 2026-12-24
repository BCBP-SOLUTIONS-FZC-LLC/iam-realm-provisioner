//go:build e2e

package e2e_test

import (
	"context"
	"net/http"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/iam-realm-provisioner/cmd/reconciler/jobs"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/iam-realm-provisioner/internal/core/port"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/iam-realm-provisioner/internal/core/service"
)

// backfillOrgMembership answers I-8 for the owners a scenario names.
type backfillOrgMembership struct{ needs map[uuid.UUID]bool }

func (o backfillOrgMembership) HasResidualMFARequirement(_ context.Context, _, userID uuid.UUID) (bool, error) {
	return o.needs[userID], nil
}

func (backfillOrgMembership) SetAutomationPrincipalID(context.Context, uuid.UUID, uuid.UUID) error {
	return nil
}

func (backfillOrgMembership) ListMemberRoles(_ context.Context, _, _ uuid.UUID) ([]uuid.UUID, []string, error) {
	return nil, nil, nil
}

func (backfillOrgMembership) ListRoleHolders(_ context.Context, _, _ uuid.UUID) ([]uuid.UUID, error) {
	return nil, nil
}

// A4 backfill, against a real Keycloak and Postgres: an owner created before
// RP-1/RP-2 assigned requires-mfa (simulated by removing it) gets it back,
// in both the shared trial realm and a dedicated realm; a user O&M says
// needs nothing is left alone; a dry run writes nothing; a re-run is a no-op.
func TestMfaRoleBackfill_RestoresMissingOwnerRole(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	trialTenant, directTenant := newTenantID(), newTenantID()
	slug := "e2e-bf-" + uuid.NewString()[:8]
	var trial service.ProvisionTrialResult
	resp := doJSON(t, http.MethodPost, "/api/v1/internal/tenants/provision-trial",
		withHeader(sysHeaders(trialTenant), "Idempotency-Key", newIdempotencyKey()),
		provisionTrialBody{TenantID: trialTenant, TenantName: "E2E", TenantSlug: slug, AdminEmail: slug + "@example.com", AdminName: "Owner", Plan: "starter", TermsAcceptance: e2eTerms()}, &trial)
	require.Equal(t, http.StatusCreated, resp.StatusCode)
	var direct service.ProvisionDirectResult
	resp = doJSON(t, http.MethodPost, "/api/v1/internal/tenants/provision-direct",
		withHeader(sysHeaders(directTenant), "Idempotency-Key", newIdempotencyKey()),
		provisionDirectBody{TenantID: directTenant, TenantName: "E2E", TenantSlug: slug + "d", AdminEmail: slug + "d@example.com", AdminName: "Owner", Plan: "pro", TermsAcceptance: e2eTerms()}, &direct)
	require.Equal(t, http.StatusCreated, resp.StatusCode)

	// Pre-fix owners: no role. The trial realm's other users (from parallel
	// scenarios) get no requirement from this O&M, so they are left alone.
	require.NoError(t, kcAdmin.RevokeRequiresMFA(ctx, trial.Realm, trial.KeycloakUserID))
	require.NoError(t, kcAdmin.RevokeRequiresMFA(ctx, direct.Realm, direct.KeycloakUserID))

	jctx := &jobs.Context{
		TenantRealms:  sysRealms,
		Keycloak:      kcAdmin,
		OrgMembership: backfillOrgMembership{needs: map[uuid.UUID]bool{trial.KeycloakUserID: true, direct.KeycloakUserID: true}},
		Logger:        port.NewSlogStyleLogger(noopLogger{}),
		BatchLimit:    50,
	}
	holds := func(realm string, id uuid.UUID) bool {
		has, err := kcAdmin.HasRequiresMFA(ctx, realm, id)
		require.NoError(t, err)
		return has
	}

	jctx.DryRun = true
	_, err := jobs.MfaRoleBackfill(ctx, jctx)
	require.NoError(t, err)
	assert.False(t, holds(trial.Realm, trial.KeycloakUserID), "a dry run writes nothing")
	assert.False(t, holds(direct.Realm, direct.KeycloakUserID), "a dry run writes nothing")

	jctx.DryRun = false
	res, err := jobs.MfaRoleBackfill(ctx, jctx)
	require.NoError(t, err)
	assert.GreaterOrEqual(t, res.Succeeded, 2)
	assert.True(t, holds(trial.Realm, trial.KeycloakUserID), "the shared-realm owner gets the role back")
	assert.True(t, holds(direct.Realm, direct.KeycloakUserID), "the dedicated-realm owner gets the role back")

	res, err = jobs.MfaRoleBackfill(ctx, jctx)
	require.NoError(t, err)
	assert.Zero(t, res.Succeeded, "a re-run assigns nothing")
	assert.True(t, holds(trial.Realm, trial.KeycloakUserID))
}
