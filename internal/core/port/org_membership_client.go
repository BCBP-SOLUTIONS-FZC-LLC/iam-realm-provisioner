package port

import (
	"context"

	"github.com/google/uuid"
)

// OrgMembershipClient serves outbound dependencies this service has on
// Org & Membership: the I-8 residual-MFA-requirement check, the I-23
// automation-principal registration, and the Option C ADR-0009 role-holder
// and membership-role queries.
type OrgMembershipClient interface {
	// HasResidualMFARequirement reports whether userID still holds any
	// MFA-requiring role or department level (the set in
	// domain.MFARequiringTenantRole / MFARequiringDeptLevel: tenant_owner,
	// tenant_admin, tender_admin, reviewer, approver) after a TenantRoleRevoked
	// event — used to decide whether requires-mfa may be safely revoked.
	// Deprecated under ADR-0009: prefer ListMemberRoles + catalog lookup.
	HasResidualMFARequirement(ctx context.Context, tenantID, userID uuid.UUID) (bool, error)

	// ListMemberRoles calls O&M's I-8 and returns the user's remaining role
	// IDs (from the ADR-0009 updated projection) and department levels. Used
	// on the TenantRoleRevoked revoke path (Option C) so MfaService can check
	// each role's requires_mfa flag via the CatalogClient.
	ListMemberRoles(ctx context.Context, tenantID, userID uuid.UUID) (roleIDs []uuid.UUID, deptLevels []string, err error)

	// ListRoleHolders calls O&M's ADR-0009 role-member endpoint
	// GET /api/v1/internal/tenants/:id/roles/:role_id/members (iam-system)
	// and returns the Keycloak user IDs of all current holders of roleID in
	// tenantID. Used by the RoleCatalogChanged consumer to sync MFA across
	// all role holders when a role's requires_mfa flag changes.
	ListRoleHolders(ctx context.Context, tenantID, roleID uuid.UUID) ([]uuid.UUID, error)

	// SetAutomationPrincipalID registers the Keycloak service-account user UUID
	// (sub) of the tenant's platform-automation principal with Org & Membership
	// (I-23 PUT /api/v1/internal/tenants/:id/automation-principal) so I-8 can
	// return a synthetic projection for it (Option A, §6.2.3.10). Called
	// after every mintPlatformAutomation succeeds; fail-open — a failure here
	// must not block provisioning; callers log a warning and continue.
	SetAutomationPrincipalID(ctx context.Context, tenantID, keycloakSub uuid.UUID) error
}
