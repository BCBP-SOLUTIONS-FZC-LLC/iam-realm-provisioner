// Package orgmembership implements port.OrgMembershipClient and
// port.SubscriptionLapseReader — this service's two outbound HTTP
// dependencies on Org & Membership: the I-8 residual-MFA-requirement check
// (consulted only on the TenantRoleRevoked drop path, §8.6, RP-1) and I-16's
// subscription-lapse poll (RP-C3's suspend-phase trigger, §16 RP-C3 of the
// RP↔O&M alignment review).
package orgmembership

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	neturl "net/url"
	"time"

	"github.com/google/uuid"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/iam-realm-provisioner/internal/adapter/outbound/httpx"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/iam-realm-provisioner/internal/core/domain"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/iam-realm-provisioner/internal/core/port"
)

// membershipProjection is the subset of O&M's I-8 MembershipProjection this
// client reads (§18.3 cross-check against iam-org-membership's
// AuthZService.MembershipProjection).
// Under ADR-0009 (Option C), O&M's I-8 response includes RoleIDs alongside
// the existing Roles (names) field.
type membershipProjection struct {
	Roles       []string    `json:"roles"`
	RoleIDs     []uuid.UUID `json:"role_ids"` // ADR-0009: catalog role UUIDs
	Departments []struct {
		Level string `json:"role_level"`
	} `json:"departments"`
}

// Client implements port.OrgMembershipClient.
type Client struct {
	baseURL string
	http    *http.Client
	log     port.Logger
}

var _ port.OrgMembershipClient = (*Client)(nil)
var _ port.SubscriptionLapseReader = (*Client)(nil)
var _ port.WorkspaceResolver = (*Client)(nil)

// New constructs a Client calling O&M's internal API at baseURL.
// timeout is the per-request deadline (ORG_MEMBERSHIP_TIMEOUT_MS env var in
// cmd/; defaults to 5s when callers pass 0 or a negative value).
func New(baseURL string, timeout time.Duration, log port.Logger) *Client {
	if timeout <= 0 {
		timeout = 5 * time.Second
	}
	return &Client{baseURL: baseURL, http: httpx.NewClient(timeout), log: log}
}

// HasResidualMFARequirement calls O&M's I-8 and reports whether userID still
// holds a role or department level in the hardcoded MFA-required set
// (domain.MFARequiringTenantRole / MFARequiringDeptLevel, RP-D35). Kept for
// callers that have not yet adopted the catalog-based check; under ADR-0009
// prefer ListMemberRoles + CatalogClient.GetRole.
func (c *Client) HasResidualMFARequirement(ctx context.Context, tenantID, userID uuid.UUID) (bool, error) {
	proj, err := c.fetchMembership(ctx, tenantID, userID)
	if err != nil {
		return false, err
	}
	if proj == nil {
		return false, nil // no active membership — no residual requirement
	}
	for _, r := range proj.Roles {
		if domain.MFARequiringTenantRole(r) {
			return true, nil
		}
	}
	for _, d := range proj.Departments {
		if domain.MFARequiringDeptLevel(d.Level) {
			return true, nil
		}
	}
	return false, nil
}

// fetchMembership is the shared I-8 caller used by HasResidualMFARequirement
// and ListMemberRoles.
func (c *Client) fetchMembership(ctx context.Context, tenantID, userID uuid.UUID) (*membershipProjection, error) {
	url := fmt.Sprintf("%s/api/v1/internal/users/%s/memberships?tenant_id=%s", c.baseURL, userID, tenantID)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, http.NoBody)
	if err != nil {
		return nil, err
	}
	req.Header.Set("x-user-id", domain.SystemActorID)
	req.Header.Set("x-tenant-id", tenantID.String())
	req.Header.Set("x-tenant-roles", "iam-system")

	resp, err := c.http.Do(req) //nolint:bodyclose // closed via the shared httpx.CloseBody helper below
	if err != nil {
		return nil, domain.NewError(domain.ErrOrgMembershipUnavailable, "org membership unavailable").WithDetails(map[string]any{"error": err.Error()})
	}
	defer httpx.CloseBody(c.log, resp.Body)

	if resp.StatusCode == http.StatusNotFound {
		return nil, nil // no active membership
	}
	if resp.StatusCode >= 500 {
		return nil, domain.NewError(domain.ErrOrgMembershipUnavailable, "org membership unavailable").WithDetails(map[string]any{"status": resp.StatusCode})
	}
	if resp.StatusCode >= 300 {
		return nil, fmt.Errorf("orgmembership: unexpected status %d from I-8", resp.StatusCode)
	}
	var proj membershipProjection
	if err := json.NewDecoder(resp.Body).Decode(&proj); err != nil {
		return nil, fmt.Errorf("orgmembership: decode I-8 response: %w", err)
	}
	return &proj, nil
}

// ListMemberRoles calls O&M's I-8 and returns the user's remaining role IDs
// (ADR-0009 field) and department levels, for the revoke-path MFA check
// under Option C.
func (c *Client) ListMemberRoles(ctx context.Context, tenantID, userID uuid.UUID) ([]uuid.UUID, []string, error) {
	proj, err := c.fetchMembership(ctx, tenantID, userID)
	if err != nil {
		return nil, nil, err
	}
	if proj == nil {
		return nil, nil, nil
	}
	levels := make([]string, 0, len(proj.Departments))
	for _, d := range proj.Departments {
		levels = append(levels, d.Level)
	}
	return proj.RoleIDs, levels, nil
}

// roleHoldersResponse is the subset of O&M's ADR-0009 role-member response
// that this client reads (GET /internal/tenants/:id/roles/:role_id/members,
// MembersByRoleResponse — {members:[{user_id, role_id, role_name, granted_at}]}).
type roleHoldersResponse struct {
	Members []struct {
		UserID uuid.UUID `json:"user_id"`
	} `json:"members"`
}

// ListRoleHolders calls O&M's ADR-0009 role-member endpoint
// GET /api/v1/internal/tenants/:id/roles/:role_id/members (iam-system,
// MembersByRoleResponse) and returns the Keycloak user IDs of all current
// holders of roleID in tenantID. Used by the RoleCatalogChanged consumer
// to fan out SyncRequiresMfa when a role's requires_mfa flag changes.
//
// NOTE: do NOT call the query-param form /members?role_id= (I-21) —
// that route is restricted to notification-system as of O&M rev 2.74.
func (c *Client) ListRoleHolders(ctx context.Context, tenantID, roleID uuid.UUID) ([]uuid.UUID, error) {
	url := fmt.Sprintf("%s/api/v1/internal/tenants/%s/roles/%s/members", c.baseURL, tenantID, roleID)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, http.NoBody)
	if err != nil {
		return nil, err
	}
	req.Header.Set("x-user-id", domain.SystemActorID)
	req.Header.Set("x-tenant-id", tenantID.String())
	req.Header.Set("x-tenant-roles", "iam-system")

	resp, err := c.http.Do(req) //nolint:bodyclose // closed via the shared httpx.CloseBody helper below
	if err != nil {
		return nil, domain.NewError(domain.ErrOrgMembershipUnavailable, "org membership unavailable").WithDetails(map[string]any{"error": err.Error()})
	}
	defer httpx.CloseBody(c.log, resp.Body)

	if resp.StatusCode == http.StatusNotFound {
		return nil, nil // no members with this role
	}
	if resp.StatusCode >= 500 {
		return nil, domain.NewError(domain.ErrOrgMembershipUnavailable, "org membership unavailable").WithDetails(map[string]any{"status": resp.StatusCode})
	}
	if resp.StatusCode >= 300 {
		return nil, fmt.Errorf("orgmembership: unexpected status %d from member-list", resp.StatusCode)
	}

	var body roleHoldersResponse
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		return nil, fmt.Errorf("orgmembership: decode member-list response: %w", err)
	}
	ids := make([]uuid.UUID, len(body.Members))
	for i, m := range body.Members {
		ids[i] = m.UserID
	}
	return ids, nil
}

// subscriptionLapseItem mirrors O&M's I-16 SubscriptionLapseItem DTO
// (its dto.go): a dedicated- or shared-realm tenant already cancelled past
// O&M's own SUBSCRIPTION_GRACE_DAYS.
type subscriptionLapseItem struct {
	TenantID    uuid.UUID `json:"tenant_id"`
	RealmID     string    `json:"realm_id"`
	RealmType   string    `json:"realm_type"`
	CancelledAt time.Time `json:"cancelled_at"`
}

type subscriptionLapseListResponse struct {
	Tenants []subscriptionLapseItem `json:"tenants"`
}

// ListLapsedSubscriptions calls O&M's I-16
// GET /api/v1/internal/subscription-lapses (§16 RP-C3) — deliberately
// cross-tenant (no :id, no x-tenant-id header), so unlike
// HasResidualMFARequirement it carries only the system-principal identity
// headers. Self-idempotent on O&M's side: a tenant this service suspends
// drops off the next poll.
func (c *Client) ListLapsedSubscriptions(ctx context.Context) ([]port.LapsedSubscription, error) {
	url := c.baseURL + "/api/v1/internal/subscription-lapses"
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, http.NoBody)
	if err != nil {
		return nil, err
	}
	req.Header.Set("x-user-id", domain.SystemActorID)
	req.Header.Set("x-tenant-roles", "iam-system")
	// O&M's shared gincommon auth middleware (RequireAuth) requires
	// x-tenant-id to be present on every /api/v1 route, including this one
	// — there is no way to opt a single route out of that platform-wide
	// contract. This call is genuinely cross-tenant (O&M's I-16 handler
	// queries its own BYPASSRLS sysPool unconditionally and never reads
	// this value), so a sentinel nil UUID satisfies the header-presence
	// check without claiming any real tenant scope.
	req.Header.Set("x-tenant-id", uuid.Nil.String())

	resp, err := c.http.Do(req) //nolint:bodyclose // closed via the shared httpx.CloseBody helper below, which the linter's cross-package analysis doesn't trace
	if err != nil {
		return nil, domain.NewError(domain.ErrOrgMembershipUnavailable, "org membership unavailable").WithDetails(map[string]any{"error": err.Error()})
	}
	defer httpx.CloseBody(c.log, resp.Body)

	if resp.StatusCode >= 500 {
		return nil, domain.NewError(domain.ErrOrgMembershipUnavailable, "org membership unavailable").WithDetails(map[string]any{"status": resp.StatusCode})
	}
	if resp.StatusCode >= 300 {
		return nil, fmt.Errorf("orgmembership: unexpected status %d from I-16", resp.StatusCode)
	}

	var body subscriptionLapseListResponse
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		return nil, fmt.Errorf("orgmembership: decode I-16 response: %w", err)
	}
	out := make([]port.LapsedSubscription, len(body.Tenants))
	for i, t := range body.Tenants {
		out[i] = port.LapsedSubscription{
			TenantID:    t.TenantID,
			RealmID:     t.RealmID,
			RealmType:   t.RealmType,
			CancelledAt: t.CancelledAt,
		}
	}
	return out, nil
}

// publicResolveResponse is the subset of O&M's PUB-1 PublicTenantResolveResponse
// this client reads (its dto.go): {"found":false} for no match.
type publicResolveResponse struct {
	Found bool   `json:"found"`
	Realm string `json:"realm"`
}

// SetAutomationPrincipalID calls O&M's I-23
// PUT /api/v1/internal/tenants/:id/automation-principal to store the Keycloak
// service-account user UUID (sub) so I-8 can return a synthetic projection
// for automated callers (Option A, §6.2.3.10). Fail-open: callers log a
// warning on error but must not block provisioning.
func (c *Client) SetAutomationPrincipalID(ctx context.Context, tenantID, keycloakSub uuid.UUID) error {
	url := fmt.Sprintf("%s/api/v1/internal/tenants/%s/automation-principal", c.baseURL, tenantID)
	body, err := json.Marshal(map[string]string{"keycloak_sub": keycloakSub.String()})
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPut, url, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("x-user-id", domain.SystemActorID)
	req.Header.Set("x-tenant-id", tenantID.String())
	req.Header.Set("x-tenant-roles", "iam-system")

	resp, err := c.http.Do(req) //nolint:bodyclose // closed by httpx.CloseBody below
	if err != nil {
		return domain.NewError(domain.ErrOrgMembershipUnavailable, "org membership unavailable").WithDetails(map[string]any{"error": err.Error()})
	}
	defer httpx.CloseBody(c.log, resp.Body)

	if resp.StatusCode == http.StatusNoContent {
		return nil
	}
	// 404 is expected during RP-1/RP-2: O&M's tenant row may not exist yet
	// when SetAutomationPrincipalID races with TenantIdentityProvisioned
	// consumer. The LLD (rev 1.64 §2.5) explicitly says this is "expected
	// and silently ignored". Callers are already fail-open (they log a warn
	// and continue), but returning an error here caused spurious WARN logs
	// on every RP-1/RP-2 invocation.
	if resp.StatusCode == http.StatusNotFound {
		return nil
	}
	return domain.NewError(domain.ErrOrgMembershipUnavailable, "set automation principal failed").WithDetails(map[string]any{"status": resp.StatusCode})
}

// ResolveWorkspaceRealm calls O&M's PUB-1
// GET /api/v1/public/tenants/resolve?identifier=<slug> — the same anonymous
// lookup the web shell makes before a sign-in to /t/<slug>/ — and returns
// the realm it names, or "" when it finds no workspace. RP-3 and RP-4 wait on it
// before the welcome emails (LLD RP-D27). The route takes no identity
// headers.
func (c *Client) ResolveWorkspaceRealm(ctx context.Context, slug string) (string, error) {
	u := c.baseURL + "/api/v1/public/tenants/resolve?identifier=" + neturl.QueryEscape(slug)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, http.NoBody)
	if err != nil {
		return "", err
	}
	resp, err := c.http.Do(req) //nolint:bodyclose // closed via the shared httpx.CloseBody helper below, which the linter's cross-package analysis doesn't trace
	if err != nil {
		return "", domain.NewError(domain.ErrOrgMembershipUnavailable, "org membership unavailable").WithDetails(map[string]any{"error": err.Error()})
	}
	defer httpx.CloseBody(c.log, resp.Body)
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("orgmembership: unexpected status %d from PUB-1", resp.StatusCode)
	}
	var body publicResolveResponse
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		return "", fmt.Errorf("orgmembership: decode PUB-1 response: %w", err)
	}
	if !body.Found {
		return "", nil
	}
	return body.Realm, nil
}
