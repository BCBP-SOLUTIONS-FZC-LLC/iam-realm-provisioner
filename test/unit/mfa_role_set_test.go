package unit_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/iam-realm-provisioner/internal/adapter/outbound/orgmembership"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/iam-realm-provisioner/internal/core/domain"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/iam-realm-provisioner/internal/core/service"
)

// The MFA-required role set (RP-D35): owner, admin, tender_admin, reviewer
// and approver; nothing else.
func TestMFARequiredRoleSet(t *testing.T) {
	for _, role := range []string{"tenant_owner", "tenant_admin", "tender_admin"} {
		assert.True(t, domain.MFARequiringTenantRole(role), role)
	}
	for _, role := range []string{"member", "", "platform_operator", "tenant_billing", "TENANT_OWNER"} {
		assert.False(t, domain.MFARequiringTenantRole(role), "%q must not require MFA", role)
	}
	for _, level := range []string{"reviewer", "approver"} {
		assert.True(t, domain.MFARequiringDeptLevel(level), level)
	}
	for _, level := range []string{"preparator", "contributor", "", "tenant_owner"} {
		assert.False(t, domain.MFARequiringDeptLevel(level), "%q must not require MFA", level)
	}
}

// The original defect, end to end through the real O&M adapter: a user whose
// only MFA-requiring role is tender_admin must keep requires-mfa when an
// unrelated TenantRoleRevoked arrives. Before RP-D35 the residual check did
// not count tender_admin and the role was silently dropped.
func TestSyncRequiresMfa_TenderAdminOnly_SurvivesAnUnrelatedRevoke(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"roles":["member","tender_admin"],"departments":[]}`))
	}))
	defer srv.Close()

	kc := &mockKeycloakAdmin{}
	realms := newMockTenantRealmRepository()
	tenantID, userID := uuid.New(), uuid.New()
	realms.rows[tenantID] = &domain.TenantRealm{TenantID: tenantID, RealmName: "tenant-x", Strategy: domain.RealmStrategyDedicated}
	kc.RevokeRequiresMFAFn = func(context.Context, string, uuid.UUID) error {
		t.Fatal("a tender_admin holder must keep requires-mfa")
		return nil
	}
	svc := service.NewMfaService(realms, kc, orgmembership.New(srv.URL, 5*time.Second, &mockLogger{}))

	require.NoError(t, svc.SyncRequiresMfa(context.Background(), tenantID, userID, false))
}
