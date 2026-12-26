package port

import (
	"context"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/iam-realm-provisioner/internal/core/domain"
	"github.com/google/uuid"
)

// GroupRepository persists keycloak_groups (RP-18..RP-23). Every method
// binds the RLS GUC transaction-locally via the caller's ctx (RLS-6).
type GroupRepository interface {
	// FindByName returns the group with the given name for tenantID, including
	// DELETING and DELETED states so callers can inspect lifecycle status.
	// Returns ErrGroupNotFound when no row exists.
	FindByName(ctx context.Context, tenantID uuid.UUID, name string) (*domain.KeycloakGroup, error)

	// FindByKeycloakID returns the group whose keycloak_id matches, for
	// tenantID. Used when Keycloak returns an ID and we need the local record.
	FindByKeycloakID(ctx context.Context, tenantID uuid.UUID, keycloakID string) (*domain.KeycloakGroup, error)

	// ListActive returns all ACTIVE groups for tenantID, ordered by name.
	ListActive(ctx context.Context, tenantID uuid.UUID) ([]*domain.KeycloakGroup, error)

	// Insert persists a new group row. The caller sets all fields; the DB
	// generates id and timestamps via DEFAULT if ID is uuid.Nil.
	Insert(ctx context.Context, g *domain.KeycloakGroup) error

	// TransitionToDeleting atomically updates state from ACTIVE to DELETING
	// for the row with id. Returns ok=false (no error) when the row is not
	// ACTIVE (concurrent delete already in progress, or already DELETED).
	TransitionToDeleting(ctx context.Context, id uuid.UUID) (ok bool, err error)

	// TransitionToDeleted sets state to DELETED for the row with id when it
	// is in DELETING state (RP-20 step 7: Keycloak deletion confirmed).
	TransitionToDeleted(ctx context.Context, id uuid.UUID) error

	// RestoreActive restores state to ACTIVE for the row with id when it is
	// in DELETING state (RP-20 step 5: active mappings block deletion).
	RestoreActive(ctx context.Context, id uuid.UUID) error

	// IncrementMemberCount increments member_count by 1 for the row with id
	// (RP-21: user added to group). The DB CHECK ensures it never goes < 0.
	IncrementMemberCount(ctx context.Context, id uuid.UUID) error

	// DecrementMemberCount decrements member_count by 1 (floored at 0) for
	// the row with id (RP-22: user removed from group).
	DecrementMemberCount(ctx context.Context, id uuid.UUID) error
}

// GroupMappingClient is the port for the Group Mapping service reference API
// (GM-REF-1). Called by RP-20 during the deletion workflow (step 4) to check
// whether a group has active role mappings.
//
// Fail closed: a 503 or any unavailability MUST abort the deletion and return
// ErrGroupMappingUnavailable — RP-20 never deletes a group without a
// confirmed "no active mappings" response from Group Mapping.
type GroupMappingClient interface {
	GetGroupMappingReferences(ctx context.Context, tenantID uuid.UUID, groupName string) (*GroupMappingReferences, error)
}

// GroupMappingReferences is the GM-REF-1 response shape.
type GroupMappingReferences struct {
	GroupName          string
	Referenced         bool
	ActiveMappingCount int
}
