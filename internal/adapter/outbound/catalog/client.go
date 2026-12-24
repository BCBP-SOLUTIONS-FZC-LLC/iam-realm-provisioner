// Package catalog implements port.CatalogClient — the outbound HTTP dependency
// on the Catalog / Admin Config service's CAT-I3 endpoint under ADR-0009
// (Option C). Results are cached in-process for 60 s; RoleCatalogChanged
// events are the primary invalidation signal (each delivery causes the
// handler to re-fetch and re-cache when it next needs the role).
//
// Observability follows the keycloak instrumentation pattern (§11.2, §11.3):
//   - Every HTTP call opens a "catalog.<op>" client span via gincommon.NewTracer
//     so the full IAM trace (MFA check → catalog lookup) stays connected.
//   - Span errors are recorded via gincommon.RecordSpanError.
//   - Call latency + outcome is recorded into the shared Tier 1
//     platform_dependency_request_seconds{dependency="catalog"} histogram.
//   - Cache hits and invalidations are counted by the Tier 3 counters in the
//     metrics package.
package catalog

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"sync"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"

	"github.com/google/uuid"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/iam-realm-provisioner/internal/adapter/outbound/httpx"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/iam-realm-provisioner/internal/adapter/outbound/metrics"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/iam-realm-provisioner/internal/core/domain"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/iam-realm-provisioner/internal/core/port"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/platform-gincommon/v2/pkg/gincommon"
)

const (
	cacheTTL    = 60 * time.Second
	tracerScope = "iam-realm-provisioner/catalog"
)

// roleResponse is the subset of CAT-I3's response body that this service reads.
type roleResponse struct {
	ID          uuid.UUID  `json:"id"`
	Name        string     `json:"name"`
	TenantID    *uuid.UUID `json:"tenant_id"`
	RequiresMFA bool       `json:"requires_mfa"`
	IsActive    bool       `json:"is_active"`
}

type cacheEntry struct {
	role      *port.CatalogRole
	expiresAt time.Time
}

// Client implements port.CatalogClient.
type Client struct {
	baseURL string
	http    *http.Client
	log     port.Logger
	tracer  trace.Tracer // from gincommon.NewTracer — platform-gincommon's TracerProvider
	mu      sync.Mutex
	cache   map[uuid.UUID]cacheEntry
}

var _ port.CatalogClient = (*Client)(nil)

// New constructs a Client calling the Catalog service's internal API at
// baseURL. timeout is the per-request deadline (defaults to 5 s).
func New(baseURL string, timeout time.Duration, log port.Logger) *Client {
	if timeout <= 0 {
		timeout = 5 * time.Second
	}
	return &Client{
		baseURL: baseURL,
		http:    httpx.NewClient(timeout),
		log:     log,
		tracer:  gincommon.NewTracer(tracerScope),
		cache:   make(map[uuid.UUID]cacheEntry),
	}
}

// GetRole returns the role for roleID. It returns a cached result when the
// entry is still within its 60 s TTL (incrementing CatalogCacheHitsTotal);
// otherwise it opens a "catalog.get_role" client span via gincommon's tracer,
// fetches from CAT-I3, and records latency + outcome into
// platform_dependency_request_seconds{dependency="catalog"}.
func (c *Client) GetRole(ctx context.Context, roleID uuid.UUID) (role *port.CatalogRole, err error) {
	if cached := c.fromCache(roleID); cached != nil {
		if metrics.CatalogCacheHitsTotal != nil {
			metrics.CatalogCacheHitsTotal.Inc()
		}
		return cached, nil
	}

	ctx, done := c.begin(ctx, "get_role")
	defer func() { done(err) }()

	role, err = c.fetchRole(ctx, roleID)
	if err == nil {
		c.store(roleID, role)
	}
	return
}

// begin opens the observability scope for one logical CAT-I3 operation: a
// "catalog.<op>" client span (via platform-gincommon's TracerProvider so the
// trace stays connected to the calling IAM handler or consumer span) plus a
// latency timer. The returned done function must be deferred with the
// method's named error:
//
//	ctx, done := c.begin(ctx, "get_role")
//	defer func() { done(err) }()
//
// done records latency into platform_dependency_request_seconds and closes
// the span. On error it also calls gincommon.RecordSpanError so the span
// carries the error details.
func (c *Client) begin(ctx context.Context, op string) (opCtx context.Context, done func(error)) {
	ctx, span := c.tracer.Start(ctx, "catalog."+op,
		trace.WithSpanKind(trace.SpanKindClient),
		trace.WithAttributes(attribute.String("catalog.operation", op)),
	)
	start := time.Now()
	return ctx, func(err error) {
		dur := time.Since(start).Seconds()
		outcome := "success"
		if err != nil {
			outcome = "error"
		}
		if metrics.DependencyRequestDuration != nil {
			metrics.DependencyRequestDuration.WithLabelValues("catalog", op, outcome).Observe(dur)
		}
		if err != nil {
			gincommon.RecordSpanError(ctx, err, err.Error())
		}
		span.End()
	}
}

// fetchRole performs the actual HTTP call to CAT-I3 — called only on cache
// miss, inside a "catalog.get_role" span opened by begin.
func (c *Client) fetchRole(ctx context.Context, roleID uuid.UUID) (*port.CatalogRole, error) {
	url := fmt.Sprintf("%s/api/v1/internal/roles/%s", c.baseURL, roleID)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, http.NoBody)
	if err != nil {
		return nil, err
	}
	req.Header.Set("x-user-id", domain.SystemActorID)
	req.Header.Set("x-tenant-id", uuid.Nil.String())
	req.Header.Set("x-tenant-roles", "iam-system")

	resp, err := c.http.Do(req) //nolint:bodyclose // closed via httpx.CloseBody
	if err != nil {
		return nil, domain.NewError(domain.ErrCatalogUnavailable, "catalog unavailable").WithDetails(map[string]any{"error": err.Error()})
	}
	defer httpx.CloseBody(c.log, resp.Body)

	if resp.StatusCode == http.StatusNotFound {
		return nil, domain.NewError(domain.ErrCatalogRoleNotFound, "catalog role not found").WithDetails(map[string]any{"role_id": roleID})
	}
	if resp.StatusCode >= 500 {
		return nil, domain.NewError(domain.ErrCatalogUnavailable, "catalog unavailable").WithDetails(map[string]any{"status": resp.StatusCode})
	}
	if resp.StatusCode >= 300 {
		return nil, fmt.Errorf("catalog: unexpected status %d from CAT-I3", resp.StatusCode)
	}

	var body roleResponse
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		return nil, fmt.Errorf("catalog: decode CAT-I3 response: %w", err)
	}

	return &port.CatalogRole{
		ID:          body.ID,
		Name:        body.Name,
		TenantID:    body.TenantID,
		RequiresMFA: body.RequiresMFA,
		IsActive:    body.IsActive,
	}, nil
}

// Invalidate removes roleID from the cache, forcing the next GetRole call to
// fetch from CAT-I3. Called by the RoleCatalogChanged consumer on receipt.
func (c *Client) Invalidate(roleID uuid.UUID) {
	c.mu.Lock()
	delete(c.cache, roleID)
	c.mu.Unlock()
	if metrics.CatalogCacheInvalidationsTotal != nil {
		metrics.CatalogCacheInvalidationsTotal.Inc()
	}
}

func (c *Client) fromCache(roleID uuid.UUID) *port.CatalogRole {
	c.mu.Lock()
	defer c.mu.Unlock()
	entry, ok := c.cache[roleID]
	if !ok || time.Now().After(entry.expiresAt) {
		return nil
	}
	return entry.role
}

func (c *Client) store(roleID uuid.UUID, role *port.CatalogRole) {
	c.mu.Lock()
	c.cache[roleID] = cacheEntry{role: role, expiresAt: time.Now().Add(cacheTTL)}
	c.mu.Unlock()
}
