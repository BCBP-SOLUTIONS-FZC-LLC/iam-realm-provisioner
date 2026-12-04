package domain

// The MFA-required role set (LLD rev 1.60, RP-D35): the one place that says
// who must hold the requires-mfa realm role. The consumer's assign and
// revoke checks, the adapter's pre-revoke I-8 check and the
// mfa-role-backfill job all read it, so the rule cannot drift between them
// (it had: tender_admin was assigned on grant but not counted before a
// revoke). Adding or dropping a role or level is a change here and nowhere
// else.
//
// Vocabulary is O&M's: tenant roles from tenant_roles (member is derived at
// read time and never stored, so it is not here) and department levels from
// dept_memberships.
const (
	TenantRoleOwner       = "tenant_owner"
	TenantRoleAdmin       = "tenant_admin"
	TenantRoleTenderAdmin = "tender_admin"

	DeptLevelReviewer = "reviewer"
	DeptLevelApprover = "approver"
)

var (
	mfaRequiringTenantRoles = map[string]bool{
		TenantRoleOwner: true, TenantRoleAdmin: true, TenantRoleTenderAdmin: true,
	}
	mfaRequiringDeptLevels = map[string]bool{
		DeptLevelReviewer: true, DeptLevelApprover: true,
	}
)

// MFARequiringTenantRole reports whether holding the tenant role code
// requires MFA.
func MFARequiringTenantRole(role string) bool { return mfaRequiringTenantRoles[role] }

// MFARequiringDeptLevel reports whether holding the department level
// requires MFA.
func MFARequiringDeptLevel(level string) bool { return mfaRequiringDeptLevels[level] }
