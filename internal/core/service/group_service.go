package service

import (
	"context"
	"regexp"
	"strings"

	"github.com/google/uuid"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/iam-realm-provisioner/internal/core/domain"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/iam-realm-provisioner/internal/core/port"
)

// validGroupName is the naming rule enforced by Validation 1 (hand-off §V1):
// 3–64 characters, lowercase ASCII letters, digits, underscores; must start
// with a letter. Rejects whitespace, special characters, uppercase, and
// digits as the first character.
var validGroupName = regexp.MustCompile(`^[a-z][a-z0-9_]{2,63}$`)

// GroupService implements RP-18..RP-23 (group management hand-off).
//
// Ordering discipline:
//   - RP-18/21/22: Keycloak-effect-first. The Keycloak mutation runs before
//     the Postgres commit so a committed local row always reflects a real
//     Keycloak state, never the reverse (§9.1).
//   - RP-20: local-state-first for the state machine (DELETING reservation in
//     Postgres), then GM reference check, then Keycloak deletion, then DELETED
//     commit — the deletion-protection protocol (hand-off §3).
//   - RP-19/23: read-only, no ordering constraint.
//
// Open decisions at hand-off date (24 Dec 2026):
//   - Decision 1 (Name vs ID): Option A (name-based) used for now.
//   - Decision 2 (Permit coordination): Option C (check-then-delete, no permits).
//     There is a small race window between the GM reference check and the Keycloak
//     deletion: GM-5 could create a mapping after the check but before the delete.
//     This is acceptable while volume is low; a reconciler job should alert on
//     orphaned mappings. Add the permit protocol when Decision 2 is approved.
//   - Decision 3 (Flat vs Nested): Option A (flat only), enforced by Keycloak
//     top-level group operations.
type GroupService struct {
	realms   port.TenantRealmRepository
	groups   port.GroupRepository
	keycloak port.KeycloakAdmin
	tx       port.TxRunner
	gmClient port.GroupMappingClient // nil when GROUP_MAPPING_BASE_URL is unset
	log      port.SlogStyleLogger
}

// NewGroupService wires GroupService's dependencies.
func NewGroupService(
	realms port.TenantRealmRepository,
	groups port.GroupRepository,
	keycloak port.KeycloakAdmin,
	tx port.TxRunner,
) *GroupService {
	return &GroupService{realms: realms, groups: groups, keycloak: keycloak, tx: tx}
}

// WithGroupMappingClient wires the GM-REF-1 client for RP-20 deletion protection.
// When not set, DeleteGroup returns ErrGroupMappingUnavailable (fail closed).
func (s *GroupService) WithGroupMappingClient(gm port.GroupMappingClient) *GroupService {
	s.gmClient = gm
	return s
}

// WithLogger attaches a structured logger.
func (s *GroupService) WithLogger(log port.Logger) *GroupService {
	s.log = port.NewSlogStyleLogger(log)
	return s
}

// ── Result types ──────────────────────────────────────────────────────────

// GroupResult is the RP-18/RP-19 response shape for a single group.
type GroupResult struct {
	ID          string `json:"id"`
	Name        string `json:"name"`
	DisplayName string `json:"display_name"`
	State       string `json:"state"`
	MemberCount int    `json:"member_count"`
	CreatedAt   string `json:"created_at"`
}

// ListGroupsResult is the RP-19 response body.
type ListGroupsResult struct {
	Groups []GroupResult `json:"groups"`
}

// GroupStateResult is the RP-23 response body (GM-5 existence check).
type GroupStateResult struct {
	ID    string `json:"id"` // Keycloak group UUID
	Name  string `json:"name"`
	State string `json:"state"` // ACTIVE | DELETING | DELETED
}

// CreateGroupRequest is the RP-18 request body.
type CreateGroupRequest struct {
	Name        string
	DisplayName string
}

// ── RP-18 ─────────────────────────────────────────────────────────────────

// CreateGroup creates a managed Keycloak group for tenantID (RP-18).
//
// Validations (Validation 1, hand-off §V1):
//  1. Name matches ^[a-z][a-z0-9_]{2,63}$ (normalized: leading/trailing
//     whitespace trimmed first).
//  2. No ACTIVE/DELETING group with this name already exists in Postgres.
//  3. Keycloak's own 409 on CreateGroup is the atomic duplicate-rejection
//     gate for concurrent creates that both pass the Postgres check.
//
// Ordering: Keycloak-effect-first. Keycloak mutation runs outside the
// Postgres transaction; only on success does RunInTx insert the row.
func (s *GroupService) CreateGroup(ctx context.Context, tenantID uuid.UUID, req CreateGroupRequest) (*GroupResult, error) {
	name := strings.TrimSpace(req.Name)
	if !validGroupName.MatchString(name) {
		return nil, domain.NewError(domain.ErrInvalidGroupName,
			"group name must match ^[a-z][a-z0-9_]{2,63}$ (lowercase, start with letter, 3-64 chars)").
			WithDetails(map[string]any{"name": name})
	}

	realm, err := s.realms.FindByTenantID(ctx, tenantID)
	if err != nil {
		return nil, err
	}
	if !realm.IsDedicated() {
		return nil, domain.NewError(domain.ErrGroupRequiresDedicatedRealm,
			"group management requires a dedicated realm; trial tenants must convert first")
	}
	if realm.IsOffboarded() {
		return nil, domain.NewError(domain.ErrTenantOffboarded, "tenant is offboarded")
	}

	// Postgres pre-check for a name that already exists (not strictly atomic
	// — Keycloak's 409 on CreateGroup is the final gate for concurrent races).
	existing, findErr := s.groups.FindByName(ctx, tenantID, name)
	if findErr == nil && existing.State != domain.GroupStateDeleted {
		return nil, domain.NewError(domain.ErrGroupAlreadyExists,
			"a group with this name already exists in the realm").
			WithDetails(map[string]any{"name": name})
	}

	displayName := req.DisplayName
	if displayName == "" {
		displayName = name
	}

	// Keycloak-effect-first: create in Keycloak before writing to Postgres.
	keycloakID, err := s.keycloak.CreateGroup(ctx, realm.RealmName, name, displayName)
	if err != nil {
		return nil, err // ErrGroupAlreadyExists or ErrKeycloakUnavailable
	}

	g := &domain.KeycloakGroup{
		TenantID:    tenantID,
		RealmName:   realm.RealmName,
		KeycloakID:  keycloakID,
		Name:        name,
		DisplayName: displayName,
		State:       domain.GroupStateActive,
	}
	if err := s.tx.RunInTx(ctx, func(txCtx context.Context) error {
		return s.groups.Insert(txCtx, g)
	}); err != nil {
		return nil, err
	}

	return groupToResult(g), nil
}

// ── RP-19 ─────────────────────────────────────────────────────────────────

// ListGroups returns all ACTIVE groups for tenantID with cached member counts
// (RP-19). Member counts reflect in-service mutations; direct Keycloak changes
// are not reflected until the realm-converge reconciler runs.
func (s *GroupService) ListGroups(ctx context.Context, tenantID uuid.UUID) (*ListGroupsResult, error) {
	realm, err := s.realms.FindByTenantID(ctx, tenantID)
	if err != nil {
		return nil, err
	}
	if !realm.IsDedicated() {
		return nil, domain.NewError(domain.ErrGroupRequiresDedicatedRealm,
			"group management requires a dedicated realm")
	}

	groups, err := s.groups.ListActive(ctx, tenantID)
	if err != nil {
		return nil, err
	}

	result := &ListGroupsResult{Groups: make([]GroupResult, 0, len(groups))}
	for _, g := range groups {
		result.Groups = append(result.Groups, *groupToResult(g))
	}
	return result, nil
}

// ── RP-20 ─────────────────────────────────────────────────────────────────

// DeleteGroup deletes a managed Keycloak group (RP-20, deletion-protection
// protocol, hand-off §3). Uses Decision 2 Option C: check-then-delete without
// a write-permit protocol. The small race window (GM-5 could map between the
// reference check and the Keycloak delete) is acceptable while volume is low.
//
// Protocol:
//  1. Mark group DELETING in Postgres (exclusive reservation).
//  2. Call GM-REF-1 to check active mappings (fail closed).
//     3a. If mappings exist: restore ACTIVE, return 409 GROUP_IN_USE.
//     3b. If no mappings: delete in Keycloak, then mark DELETED.
func (s *GroupService) DeleteGroup(ctx context.Context, tenantID uuid.UUID, groupName string) error {
	realm, err := s.realms.FindByTenantID(ctx, tenantID)
	if err != nil {
		return err
	}
	if !realm.IsDedicated() {
		return domain.NewError(domain.ErrGroupRequiresDedicatedRealm, "group management requires a dedicated realm")
	}

	g, err := s.groups.FindByName(ctx, tenantID, groupName)
	if err != nil {
		return err // ErrGroupNotFound or DB error
	}
	if !g.IsActive() {
		if g.State == domain.GroupStateDeleting {
			return domain.NewError(domain.ErrGroupDeleting, "group deletion is already in progress")
		}
		return domain.NewError(domain.ErrGroupNotFound, "group not found or already deleted")
	}

	// Step 1: Acquire deletion reservation (ACTIVE → DELETING).
	ok, err := s.groups.TransitionToDeleting(ctx, g.ID)
	if err != nil {
		return err
	}
	if !ok {
		return domain.NewError(domain.ErrGroupDeleting, "group deletion already in progress (concurrent request)")
	}

	// Step 2: Check GM references (fail closed).
	if s.gmClient == nil {
		// GROUP_MAPPING_BASE_URL not configured — restore and fail closed.
		_ = s.groups.RestoreActive(ctx, g.ID)
		return domain.NewError(domain.ErrGroupMappingUnavailable,
			"group mapping service is not configured; cannot verify references before deletion")
	}

	refs, err := s.gmClient.GetGroupMappingReferences(ctx, tenantID, groupName)
	if err != nil {
		// GM unavailable — restore ACTIVE and fail closed (hand-off §GD-05).
		_ = s.groups.RestoreActive(ctx, g.ID)
		return err
	}

	// Step 3a: Active mappings block deletion.
	if refs.Referenced {
		if restoreErr := s.groups.RestoreActive(ctx, g.ID); restoreErr != nil {
			s.log.WarnContext(ctx, "group deletion aborted (mappings exist) but RestoreActive failed — group stuck in DELETING", map[string]any{
				"group_id": g.ID, "error": restoreErr.Error(),
			})
		}
		return domain.NewError(domain.ErrGroupInUse, "cannot delete group: active role mappings exist").
			WithDetails(map[string]any{
				"code":               "GROUP_IN_USE",
				"group":              groupName,
				"activeMappingCount": refs.ActiveMappingCount,
			})
	}

	// Step 3b: No mappings — delete in Keycloak (Keycloak-effect first within
	// the deletion protocol).
	if err := s.keycloak.DeleteGroup(ctx, realm.RealmName, g.KeycloakID); err != nil {
		// Keycloak deletion failed — group stays DELETING for operator review.
		// hand-off §failure: "Keycloak timeout/unknown outcome → keep pending;
		// reconcile before reopening writes."
		s.log.WarnContext(ctx, "keycloak DeleteGroup failed; group left in DELETING for reconciliation", map[string]any{
			"group_id": g.ID, "keycloak_id": g.KeycloakID, "error": err.Error(),
		})
		return err
	}

	// Step 7: Persist DELETED.
	if err := s.groups.TransitionToDeleted(ctx, g.ID); err != nil {
		s.log.WarnContext(ctx, "group deleted in Keycloak but TransitionToDeleted failed — group stuck in DELETING", map[string]any{
			"group_id": g.ID, "error": err.Error(),
		})
		return err
	}
	return nil
}

// ── RP-21 ─────────────────────────────────────────────────────────────────

// AddGroupMember adds a user to a group (RP-21).
// Ordering: Keycloak-effect-first. The member_count increment in Postgres
// runs only after the Keycloak AddUserToGroup succeeds.
func (s *GroupService) AddGroupMember(ctx context.Context, tenantID uuid.UUID, groupName string, userID uuid.UUID) error {
	realm, err := s.realms.FindByTenantID(ctx, tenantID)
	if err != nil {
		return err
	}

	g, err := s.groups.FindByName(ctx, tenantID, groupName)
	if err != nil {
		return err
	}
	if !g.IsActive() {
		return domain.NewError(domain.ErrGroupNotFound, "group is not active")
	}

	// Pre-check for ALREADY_MEMBER (not strictly atomic — acceptable since
	// Keycloak's AddUserToGroup is idempotent and won't double-add).
	inGroup, err := s.keycloak.IsUserInGroup(ctx, realm.RealmName, g.KeycloakID, userID)
	if err != nil {
		return err
	}
	if inGroup {
		return domain.NewError(domain.ErrUserAlreadyInGroup, "user is already a member of this group").
			WithDetails(map[string]any{"user_id": userID, "group": groupName})
	}

	// Keycloak-effect-first.
	if err := s.keycloak.AddGroupMember(ctx, realm.RealmName, g.KeycloakID, userID); err != nil {
		return err
	}

	// Increment cached count after Keycloak succeeds.
	if err := s.groups.IncrementMemberCount(ctx, g.ID); err != nil {
		s.log.WarnContext(ctx, "user added to Keycloak group but IncrementMemberCount failed", map[string]any{
			"group_id": g.ID, "user_id": userID, "error": err.Error(),
		})
	}
	return nil
}

// ── RP-22 ─────────────────────────────────────────────────────────────────

// RemoveGroupMember removes a user from a group (RP-22).
// Ordering: Keycloak-effect-first. The member_count decrement in Postgres
// runs only after the Keycloak RemoveGroupMember succeeds.
func (s *GroupService) RemoveGroupMember(ctx context.Context, tenantID uuid.UUID, groupName string, userID uuid.UUID) error {
	realm, err := s.realms.FindByTenantID(ctx, tenantID)
	if err != nil {
		return err
	}

	g, err := s.groups.FindByName(ctx, tenantID, groupName)
	if err != nil {
		return err
	}
	if !g.IsActive() {
		return domain.NewError(domain.ErrGroupNotFound, "group is not active")
	}

	// Keycloak-effect-first (RemoveGroupMember is idempotent for absent members).
	if err := s.keycloak.RemoveGroupMember(ctx, realm.RealmName, g.KeycloakID, userID); err != nil {
		return err
	}

	// Decrement cached count.
	if err := s.groups.DecrementMemberCount(ctx, g.ID); err != nil {
		s.log.WarnContext(ctx, "user removed from Keycloak group but DecrementMemberCount failed", map[string]any{
			"group_id": g.ID, "user_id": userID, "error": err.Error(),
		})
	}
	return nil
}

// ── RP-23 ─────────────────────────────────────────────────────────────────

// GetGroupState returns the lifecycle state of a group by name (RP-23).
// Called by GM-5 to validate that a group exists and is ACTIVE before saving
// a role mapping (Validation 2, hand-off §V2). Returns the Keycloak group UUID
// so GM-5 can store an immutable reference if Decision 1 is later approved.
//
// GM-5 must treat:
//   - ACTIVE  → mapping allowed (acquire write permit then save)
//   - DELETING → reject mapping (GROUP_DELETING)
//   - DELETED  → reject mapping (GROUP_NOT_FOUND)
func (s *GroupService) GetGroupState(ctx context.Context, tenantID uuid.UUID, groupName string) (*GroupStateResult, error) {
	_, err := s.realms.FindByTenantID(ctx, tenantID)
	if err != nil {
		return nil, err
	}

	g, err := s.groups.FindByName(ctx, tenantID, groupName)
	if err != nil {
		return nil, err // ErrGroupNotFound
	}
	if g.State == domain.GroupStateDeleted {
		return nil, domain.NewError(domain.ErrGroupNotFound, "group has been deleted")
	}
	return &GroupStateResult{
		ID:    g.KeycloakID,
		Name:  g.Name,
		State: string(g.State),
	}, nil
}

// ── helpers ───────────────────────────────────────────────────────────────

func groupToResult(g *domain.KeycloakGroup) *GroupResult {
	return &GroupResult{
		ID:          g.KeycloakID,
		Name:        g.Name,
		DisplayName: g.DisplayName,
		State:       string(g.State),
		MemberCount: g.MemberCount,
		CreatedAt:   g.CreatedAt.UTC().Format("2006-01-02T15:04:05Z"),
	}
}
