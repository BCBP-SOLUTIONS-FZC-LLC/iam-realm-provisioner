package port

import (
	"context"

	"github.com/google/uuid"
)

// CatalogRole holds the fields Realm Provisioner reads from CAT-I3 (§5.10,
// ADR-0009 Option C).
type CatalogRole struct {
	ID          uuid.UUID
	Name        string
	TenantID    *uuid.UUID // nil for platform-default roles
	RequiresMFA bool
	IsActive    bool
}

// CatalogClient is the outbound dependency on the Catalog / Admin Config
// service's CAT-I3 endpoint (GET /api/v1/internal/roles/:role_id), used for
// MFA-flag lookups under ADR-0009 (Option C). Results are cached for 60 s;
// RoleCatalogChanged events are the primary invalidation signal.
//
// Callers must fail closed: do not assign or revoke MFA without confirmed data
// from this client.
type CatalogClient interface {
	// GetRole returns the role for roleID. May return a cached result (TTL
	// 60 s). Returns an error when the catalog is unavailable.
	GetRole(ctx context.Context, roleID uuid.UUID) (*CatalogRole, error)
}
