package domain

import (
	"time"

	"github.com/google/uuid"
)

// GroupState is the managed lifecycle state of a Keycloak group (RP-20
// deletion-protection protocol, hand-off §3.2).
type GroupState string

const (
	GroupStateActive   GroupState = "ACTIVE"
	GroupStateDeleting GroupState = "DELETING"
	GroupStateDeleted  GroupState = "DELETED"
)

// KeycloakGroup is this service's local record of a managed Keycloak group
// (keycloak_groups table, RP-18..RP-23). It tracks the group lifecycle state
// to coordinate deletions and GM-5 mapping writes.
//
// Groups are flat-only (Decision 3: top-level, no nesting). Name is unique
// within a realm among non-DELETED groups (Decision 1: name-based for now;
// switching to Keycloak UUID is deferred to Decision 1 approval).
type KeycloakGroup struct {
	ID          uuid.UUID
	TenantID    uuid.UUID
	RealmName   string
	KeycloakID  string // Keycloak group UUID
	Name        string
	DisplayName string
	State       GroupState
	MemberCount int
	CreatedAt   time.Time
	UpdatedAt   time.Time
}

// IsActive reports whether the group is in the ACTIVE state (writable).
func (g *KeycloakGroup) IsActive() bool { return g.State == GroupStateActive }

// Audit entry type constants for group management operations.
// Not yet in emittedEntries (audit_entry_types_test.go) — these entry types
// must first be registered in Audit Log's taxonomy and given a retention tier
// before this service starts enqueuing them.
// TODO: Register config.keycloak.group.* in Audit Log taxonomy, move to
// audit_entry.go, add to emittedEntries, and wire enqueue calls in GroupService.
const (
	AuditEntryTypeGroupCreated       = "config.keycloak.group.created"
	AuditEntryTypeGroupDeleted       = "config.keycloak.group.deleted"
	AuditEntryTypeGroupDeleteBlocked = "config.keycloak.group.delete_blocked"
	AuditEntryTypeGroupMemberAdded   = "config.keycloak.group.member_added"
	AuditEntryTypeGroupMemberRemoved = "config.keycloak.group.member_removed"
)
