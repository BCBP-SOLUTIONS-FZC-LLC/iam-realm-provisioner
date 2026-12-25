//go:build e2e

package e2e_test

import (
	"net/http"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/iam-realm-provisioner/internal/core/service"
)

// issuerHeaders are exactly what platform-token-issuer sends on RP-19: the
// three identity headers, with the all-zero tenant.
func issuerHeaders(role string) map[string]string {
	return map[string]string{
		"x-user-id":      "00000000-0000-0000-0000-0000000000a1",
		"x-tenant-id":    uuid.Nil.String(),
		"x-tenant-roles": role,
	}
}

// TestRealmTenantLookup drives RP-19 for a realm provisioned by RP-2, as the
// token issuer under both principals it may use.
func TestRealmTenantLookup(t *testing.T) {
	t.Parallel()
	tenantID, realm := provisionDedicatedTenant(t)

	for _, role := range []string{"iam-system", "token-issuer-system"} {
		var got service.RealmTenantResult
		resp := doJSON(t, http.MethodGet, "/api/v1/internal/realms/"+realm+"/tenant", issuerHeaders(role), nil, &got)
		require.Equal(t, http.StatusOK, resp.StatusCode, role)
		require.Equal(t, tenantID, got.TenantID, role)
		require.Equal(t, realm, got.Realm, role)

		for _, unknown := range []string{sharedRealm, "tenant-unknown"} {
			resp, problem := decodeErrorBody(t, http.MethodGet, "/api/v1/internal/realms/"+unknown+"/tenant", issuerHeaders(role), nil)
			require.Equal(t, http.StatusNotFound, resp.StatusCode, unknown)
			require.Equal(t, "TENANT_REALM_NOT_FOUND", problem.ErrorCode)
		}
	}

	headers := issuerHeaders("token-issuer-system")
	headers["x-tenant-id"] = tenantID.String()
	resp, problem := decodeErrorBody(t, http.MethodGet, "/api/v1/internal/tenants/"+tenantID.String()+"/realm", headers, nil)
	require.Equal(t, http.StatusForbidden, resp.StatusCode)
	require.Equal(t, "INSUFFICIENT_ROLE", problem.ErrorCode)
}

// TestRealmTenantLookup_SuspendedTenantStillResolves: the issuer must still
// learn which tenant a suspended realm belongs to, to read its status from
// Org & Membership.
func TestRealmTenantLookup_SuspendedTenantStillResolves(t *testing.T) {
	t.Parallel()
	tenantID, realm := provisionDedicatedTenant(t)

	resp := doJSON(t, http.MethodPost, "/api/v1/internal/tenants/"+tenantID.String()+"/suspend",
		withHeader(operatorHeaders(tenantID), "Idempotency-Key", newIdempotencyKey()),
		suspendBody{Reason: "e2e RP-19 suspended tenant"}, nil)
	require.Equal(t, http.StatusOK, resp.StatusCode)

	var got service.RealmTenantResult
	resp = doJSON(t, http.MethodGet, "/api/v1/internal/realms/"+realm+"/tenant", issuerHeaders("iam-system"), nil, &got)
	require.Equal(t, http.StatusOK, resp.StatusCode)
	require.Equal(t, tenantID, got.TenantID)
}
