package keycloak

import (
	"context"
	"fmt"

	"github.com/Nerzal/gocloak/v15"
	"github.com/google/uuid"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/iam-realm-provisioner/internal/core/domain"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/iam-realm-provisioner/internal/core/port"
)

// ── Group management (RP-18..RP-22, hand-off) ────────────────────────────
//
// All operations are flat-only (Decision 3: top-level groups only). Keycloak
// returns top-level groups from GetGroups by default; nested groups inside
// returned items are ignored. RP-INV-1: these are the ONLY methods in the
// platform permitted to call gocloak group endpoints.

// CreateGroup creates a top-level group named name in realmName and returns
// the new group's Keycloak UUID (RP-18). Returns ErrGroupAlreadyExists when
// Keycloak returns 409 — this is the atomic duplicate-rejection gate
// (hand-off §V1.4: "use Keycloak's own creation to detect duplicates").
func (a *Admin) CreateGroup(ctx context.Context, realmName, name, displayName string) (groupID string, err error) {
	ctx, done := a.begin(ctx, "create_group")
	defer func() { done(err) }()

	tok, err := a.token(ctx)
	if err != nil {
		return "", wrapErr("create_group: token", err)
	}

	attrs := map[string][]string{}
	if displayName != "" && displayName != name {
		attrs["display_name"] = []string{displayName}
	}

	group := gocloak.Group{
		Name:       new(name),
		Attributes: attrs,
	}

	id, err := a.client.CreateGroup(ctx, tok, realmName, group)
	if err != nil {
		if isConflict(err) {
			return "", domain.NewError(domain.ErrGroupAlreadyExists, fmt.Sprintf("group %q already exists in realm %q", name, realmName))
		}
		return "", wrapErr("create_group", err)
	}
	return id, nil
}

// GetGroupByName looks up a single top-level group by exact name in realmName
// (RP-23 and RP-20). Uses Keycloak's exact search to avoid substring matches.
// Returns ErrGroupNotFound when no match, ErrAmbiguousGroup when multiple
// top-level groups share the name (should not occur under flat-only scope but
// detected defensively).
func (a *Admin) GetGroupByName(ctx context.Context, realmName, name string) (rec *port.GroupRecord, err error) {
	ctx, done := a.begin(ctx, "get_group_by_name")
	defer func() { done(err) }()

	tok, err := a.token(ctx)
	if err != nil {
		return nil, wrapErr("get_group_by_name: token", err)
	}

	max := 2 // fetch at most 2 to detect ambiguity without over-fetching
	groups, err := a.client.GetGroups(ctx, tok, realmName, gocloak.GetGroupsParams{
		Search: new(name),
		Exact:  new(true),
		Max:    &max,
	})
	if err != nil {
		return nil, wrapErr("get_group_by_name", err)
	}

	// Filter to top-level groups matching the exact name (Keycloak's exact
	// flag should already enforce this, but we double-check for safety).
	var matches []*gocloak.Group
	for _, g := range groups {
		if g.Name != nil && *g.Name == name {
			matches = append(matches, g)
		}
	}

	switch len(matches) {
	case 0:
		return nil, domain.NewError(domain.ErrGroupNotFound, fmt.Sprintf("group %q not found in realm %q", name, realmName))
	case 1:
		g := matches[0]
		if g.ID == nil {
			return nil, wrapErr("get_group_by_name", fmt.Errorf("keycloak returned group with nil ID"))
		}
		return &port.GroupRecord{ID: *g.ID, Name: name}, nil
	default:
		return nil, domain.NewError(domain.ErrAmbiguousGroup, fmt.Sprintf("multiple groups named %q found in realm %q", name, realmName))
	}
}

// DeleteGroup removes the group identified by groupID from realmName (RP-20
// step 6). Idempotent: a Keycloak 404 is treated as success.
func (a *Admin) DeleteGroup(ctx context.Context, realmName, groupID string) (err error) {
	ctx, done := a.begin(ctx, "delete_group")
	defer func() { done(err) }()

	tok, err := a.token(ctx)
	if err != nil {
		return wrapErr("delete_group: token", err)
	}

	if err := a.client.DeleteGroup(ctx, tok, realmName, groupID); err != nil {
		if isNotFound(err) {
			return nil // idempotent — already gone
		}
		return wrapErr("delete_group", err)
	}
	return nil
}

// IsUserInGroup reports whether keycloakUserID is currently a member of
// groupID in realmName (RP-21 pre-check for ALREADY_MEMBER detection).
// Uses GetUserGroups (O(user's groups)) rather than GetGroupMembers
// (O(group size)) since users typically belong to fewer groups than a large
// group has members.
func (a *Admin) IsUserInGroup(ctx context.Context, realmName, groupID string, keycloakUserID uuid.UUID) (inGroup bool, err error) {
	ctx, done := a.begin(ctx, "is_user_in_group")
	defer func() { done(err) }()

	tok, err := a.token(ctx)
	if err != nil {
		return false, wrapErr("is_user_in_group: token", err)
	}

	userGroups, err := a.client.GetUserGroups(ctx, tok, realmName, keycloakUserID.String(), gocloak.GetGroupsParams{})
	if err != nil {
		if isNotFound(err) {
			return false, domain.NewError(domain.ErrKeycloakUserNotFound, "user not found in realm")
		}
		return false, wrapErr("is_user_in_group", err)
	}

	for _, g := range userGroups {
		if g.ID != nil && *g.ID == groupID {
			return true, nil
		}
	}
	return false, nil
}

// AddGroupMember adds keycloakUserID to groupID in realmName (RP-21).
func (a *Admin) AddGroupMember(ctx context.Context, realmName, groupID string, keycloakUserID uuid.UUID) (err error) {
	ctx, done := a.begin(ctx, "add_group_member")
	defer func() { done(err) }()

	tok, err := a.token(ctx)
	if err != nil {
		return wrapErr("add_group_member: token", err)
	}

	if err := a.client.AddUserToGroup(ctx, tok, realmName, keycloakUserID.String(), groupID); err != nil {
		if isNotFound(err) {
			return domain.NewError(domain.ErrKeycloakUserNotFound, "user not found in realm")
		}
		return wrapErr("add_group_member", err)
	}
	return nil
}

// RemoveGroupMember removes keycloakUserID from groupID in realmName (RP-22).
// Idempotent: a Keycloak 404 is treated as success.
func (a *Admin) RemoveGroupMember(ctx context.Context, realmName, groupID string, keycloakUserID uuid.UUID) (err error) {
	ctx, done := a.begin(ctx, "remove_group_member")
	defer func() { done(err) }()

	tok, err := a.token(ctx)
	if err != nil {
		return wrapErr("remove_group_member: token", err)
	}

	if err := a.client.DeleteUserFromGroup(ctx, tok, realmName, keycloakUserID.String(), groupID); err != nil {
		if isNotFound(err) {
			return nil // idempotent
		}
		return wrapErr("remove_group_member", err)
	}
	return nil
}
