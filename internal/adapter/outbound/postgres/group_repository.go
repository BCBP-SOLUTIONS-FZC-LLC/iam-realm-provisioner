package postgres

import (
	"context"
	"errors"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/iam-realm-provisioner/internal/core/domain"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/platform-pgcommon/v2/pkg/pgcommon"
	"github.com/google/uuid"
)

const groupColumns = `id, tenant_id, realm_name, keycloak_id, name, display_name, state, member_count, created_at, updated_at`

// GroupRepository implements port.GroupRepository (RP-18..RP-23).
type GroupRepository struct {
	pool *pgcommon.Pool
}

// NewGroupRepository constructs a GroupRepository backed by pool.
func NewGroupRepository(pool *pgcommon.Pool) *GroupRepository {
	return &GroupRepository{pool: pool}
}

func scanGroup(row pgcommon.Row) (*domain.KeycloakGroup, error) {
	var g domain.KeycloakGroup
	if err := row.Scan(
		&g.ID, &g.TenantID, &g.RealmName, &g.KeycloakID,
		&g.Name, &g.DisplayName, &g.State, &g.MemberCount,
		&g.CreatedAt, &g.UpdatedAt,
	); err != nil {
		return nil, err
	}
	return &g, nil
}

// FindByName returns the group with the given name for tenantID, including
// non-ACTIVE states so callers can check lifecycle (e.g. DELETING for RP-23).
func (r *GroupRepository) FindByName(ctx context.Context, tenantID uuid.UUID, name string) (*domain.KeycloakGroup, error) {
	var out *domain.KeycloakGroup
	err := withPool(ctx, r.pool, func(tx pgcommon.Tx) error {
		row := tx.QueryRow(ctx,
			`SELECT `+groupColumns+` FROM keycloak_groups WHERE tenant_id = $1 AND name = $2 LIMIT 1`,
			tenantID, name,
		)
		found, err := scanGroup(row)
		if err != nil {
			if errors.Is(err, pgcommon.ErrNoRows) {
				return domain.NewError(domain.ErrGroupNotFound, "group not found")
			}
			return err
		}
		out = found
		return nil
	})
	return out, err
}

// FindByKeycloakID returns the group whose keycloak_id matches for tenantID.
func (r *GroupRepository) FindByKeycloakID(ctx context.Context, tenantID uuid.UUID, keycloakID string) (*domain.KeycloakGroup, error) {
	var out *domain.KeycloakGroup
	err := withPool(ctx, r.pool, func(tx pgcommon.Tx) error {
		row := tx.QueryRow(ctx,
			`SELECT `+groupColumns+` FROM keycloak_groups WHERE tenant_id = $1 AND keycloak_id = $2 LIMIT 1`,
			tenantID, keycloakID,
		)
		found, err := scanGroup(row)
		if err != nil {
			if errors.Is(err, pgcommon.ErrNoRows) {
				return domain.NewError(domain.ErrGroupNotFound, "group not found by keycloak id")
			}
			return err
		}
		out = found
		return nil
	})
	return out, err
}

// ListActive returns all ACTIVE groups for tenantID ordered by name (RP-19).
func (r *GroupRepository) ListActive(ctx context.Context, tenantID uuid.UUID) ([]*domain.KeycloakGroup, error) {
	var out []*domain.KeycloakGroup
	err := withPool(ctx, r.pool, func(tx pgcommon.Tx) error {
		rows, err := tx.Query(ctx,
			`SELECT `+groupColumns+` FROM keycloak_groups WHERE tenant_id = $1 AND state = 'ACTIVE' ORDER BY name`,
			tenantID,
		)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			g, err := scanGroup(rows)
			if err != nil {
				return err
			}
			out = append(out, g)
		}
		return rows.Err()
	})
	return out, err
}

// Insert persists a new keycloak_groups row (RP-18 create).
// The unique index on (realm_name, name) WHERE state != 'DELETED' enforces
// no-duplicate-name at the DB layer for concurrent creates.
func (r *GroupRepository) Insert(ctx context.Context, g *domain.KeycloakGroup) error {
	return withPool(ctx, r.pool, func(tx pgcommon.Tx) error {
		return tx.QueryRow(ctx, `
			INSERT INTO keycloak_groups
				(tenant_id, realm_name, keycloak_id, name, display_name, state, member_count)
			VALUES ($1, $2, $3, $4, $5, $6, 0)
			RETURNING id, created_at, updated_at`,
			g.TenantID, g.RealmName, g.KeycloakID, g.Name, g.DisplayName, g.State,
		).Scan(&g.ID, &g.CreatedAt, &g.UpdatedAt)
	})
}

// TransitionToDeleting atomically moves state from ACTIVE to DELETING (RP-20
// step 2 — the exclusive deletion reservation). Returns ok=false when the
// group is not in ACTIVE state (concurrent delete already claimed it, or it
// is already DELETED).
func (r *GroupRepository) TransitionToDeleting(ctx context.Context, id uuid.UUID) (ok bool, err error) {
	err = withPool(ctx, r.pool, func(tx pgcommon.Tx) error {
		tag, e := tx.Exec(ctx,
			`UPDATE keycloak_groups SET state = 'DELETING', updated_at = now() WHERE id = $1 AND state = 'ACTIVE'`,
			id,
		)
		if e != nil {
			return e
		}
		ok = tag.RowsAffected() == 1
		return nil
	})
	return ok, err
}

// TransitionToDeleted marks the group DELETED after a confirmed Keycloak
// deletion (RP-20 step 7).
func (r *GroupRepository) TransitionToDeleted(ctx context.Context, id uuid.UUID) error {
	return withPool(ctx, r.pool, func(tx pgcommon.Tx) error {
		_, err := tx.Exec(ctx,
			`UPDATE keycloak_groups SET state = 'DELETED', updated_at = now() WHERE id = $1 AND state = 'DELETING'`,
			id,
		)
		return err
	})
}

// RestoreActive restores the group to ACTIVE after the deletion was aborted
// (RP-20 step 5: active mappings block deletion).
func (r *GroupRepository) RestoreActive(ctx context.Context, id uuid.UUID) error {
	return withPool(ctx, r.pool, func(tx pgcommon.Tx) error {
		_, err := tx.Exec(ctx,
			`UPDATE keycloak_groups SET state = 'ACTIVE', updated_at = now() WHERE id = $1 AND state = 'DELETING'`,
			id,
		)
		return err
	})
}

// IncrementMemberCount increments member_count by 1 for the group (RP-21).
func (r *GroupRepository) IncrementMemberCount(ctx context.Context, id uuid.UUID) error {
	return withPool(ctx, r.pool, func(tx pgcommon.Tx) error {
		_, err := tx.Exec(ctx,
			`UPDATE keycloak_groups SET member_count = member_count + 1, updated_at = now() WHERE id = $1`,
			id,
		)
		return err
	})
}

// DecrementMemberCount decrements member_count by 1 (floored at 0) for the
// group (RP-22). The GREATEST prevents the CHECK constraint from firing if
// the count is already 0 (e.g. a direct Keycloak removal was counted).
func (r *GroupRepository) DecrementMemberCount(ctx context.Context, id uuid.UUID) error {
	return withPool(ctx, r.pool, func(tx pgcommon.Tx) error {
		_, err := tx.Exec(ctx,
			`UPDATE keycloak_groups SET member_count = GREATEST(member_count - 1, 0), updated_at = now() WHERE id = $1`,
			id,
		)
		return err
	})
}
