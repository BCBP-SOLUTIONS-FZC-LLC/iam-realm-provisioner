//go:build e2e

package e2e_test

import (
	"context"
	"net/http"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/iam-realm-provisioner/internal/core/service"
)

// A4: against a real Keycloak, the owner RP-1 / RP-2 create already holds
// requires-mfa when the call returns — no O&M event is involved.

func TestProvisionTrial_OwnerHoldsRequiresMFA(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	tenantID := newTenantID()
	slug := "e2e-mfa-" + uuid.NewString()[:8]
	req := provisionTrialBody{
		TenantID: tenantID, TenantName: "E2E MFA Co", TenantSlug: slug,
		AdminEmail: slug + "@example.com", AdminName: "Trial Owner", Plan: "starter", TermsAcceptance: e2eTerms(),
	}
	var result service.ProvisionTrialResult
	resp := doJSON(t, http.MethodPost, "/api/v1/internal/tenants/provision-trial",
		withHeader(sysHeaders(tenantID), "Idempotency-Key", newIdempotencyKey()), req, &result)
	require.Equal(t, http.StatusCreated, resp.StatusCode)

	has, err := kcAdmin.HasRequiresMFA(ctx, result.Realm, result.KeycloakUserID)
	require.NoError(t, err)
	assert.True(t, has, "the trial owner must hold requires-mfa as soon as RP-1 returns")
}

func TestProvisionDirect_OwnerHoldsRequiresMFA(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	tenantID := newTenantID()
	slug := "e2e-mfad-" + uuid.NewString()[:8]
	req := provisionDirectBody{
		TenantID: tenantID, TenantName: "E2E MFA Direct", TenantSlug: slug,
		AdminEmail: slug + "@example.com", AdminName: "Direct Owner", Plan: "pro", TermsAcceptance: e2eTerms(),
	}
	var result service.ProvisionDirectResult
	resp := doJSON(t, http.MethodPost, "/api/v1/internal/tenants/provision-direct",
		withHeader(sysHeaders(tenantID), "Idempotency-Key", newIdempotencyKey()), req, &result)
	require.Equal(t, http.StatusCreated, resp.StatusCode)

	has, err := kcAdmin.HasRequiresMFA(ctx, result.Realm, result.KeycloakUserID)
	require.NoError(t, err)
	assert.True(t, has, "the direct-paid owner must hold requires-mfa as soon as RP-2 returns")
}
