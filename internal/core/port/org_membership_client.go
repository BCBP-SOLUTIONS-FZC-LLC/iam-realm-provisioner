package port

import (
	"context"

	"github.com/google/uuid"
)

// OrgMembershipClient serves outbound dependencies this service has on
// Org & Membership: the I-8 residual-MFA-requirement check and the I-23
// automation-principal registration after every mintPlatformAutomation.
type OrgMembershipClient interface {
	// HasResidualMFARequirement reports whether userID still holds any
	// MFA-requiring role or department level (the set in
	// domain.MFARequiringTenantRole / MFARequiringDeptLevel: tenant_owner,
	// tenant_admin, tender_admin, reviewer, approver) after a TenantRoleRevoked
	// event — used to decide whether requires-mfa may be safely revoked.
	HasResidualMFARequirement(ctx context.Context, tenantID, userID uuid.UUID) (bool, error)

	// SetAutomationPrincipalID registers the Keycloak service-account user UUID
	// (sub) of the tenant's platform-automation principal with Org & Membership
	// (I-23 PUT /api/v1/internal/tenants/:id/automation-principal) so I-8 can
	// return a synthetic projection for it (Option A, §6.2.3.10). Called
	// after every mintPlatformAutomation succeeds; fail-open — a failure here
	// must not block provisioning; callers log a warning and continue.
	SetAutomationPrincipalID(ctx context.Context, tenantID, keycloakSub uuid.UUID) error
}
