package catalog

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/iam-realm-provisioner/internal/core/domain"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/iam-realm-provisioner/internal/core/port"
)

type noopLogger struct{}

func (noopLogger) Debug(string, map[string]any) {}
func (noopLogger) Info(string, map[string]any)  {}
func (noopLogger) Warn(string, map[string]any)  {}
func (noopLogger) Error(string, map[string]any) {}

func goodResponse(roleID uuid.UUID, tenantID *uuid.UUID, name string, requiresMFA, isActive bool) roleResponse {
	return roleResponse{
		ID:          roleID,
		Name:        name,
		TenantID:    tenantID,
		RequiresMFA: requiresMFA,
		IsActive:    isActive,
	}
}

func newServer(t *testing.T, handler http.HandlerFunc) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)
	return srv
}

// ── New: timeout defaulting ───────────────────────────────────────────────────

func TestNew_ZeroTimeout_DefaultsTo5s(t *testing.T) {
	c := New("http://catalog.internal", 0, noopLogger{})
	require.NotNil(t, c.http)
	assert.Equal(t, 5*time.Second, c.http.Timeout, "zero timeout must default to 5 s")
}

func TestNew_NegativeTimeout_DefaultsTo5s(t *testing.T) {
	c := New("http://catalog.internal", -1*time.Second, noopLogger{})
	require.NotNil(t, c.http)
	assert.Equal(t, 5*time.Second, c.http.Timeout, "negative timeout must default to 5 s")
}

func TestNew_ExplicitTimeout_IsPreserved(t *testing.T) {
	c := New("http://catalog.internal", 10*time.Second, noopLogger{})
	require.NotNil(t, c.http)
	assert.Equal(t, 10*time.Second, c.http.Timeout)
}

// ── GetRole: malformed base URL fails request construction ───────────────────

func TestGetRole_MalformedBaseURL_FailsRequestConstruction(t *testing.T) {
	c := New("http://\x7f-invalid", 5*time.Second, noopLogger{})
	_, err := c.GetRole(context.Background(), uuid.New())
	require.Error(t, err, "a malformed base URL must fail at request construction")
}

// ── GetRole: request shape and headers ───────────────────────────────────────

func TestGetRole_RequestShape_CorrectPathAndHeaders(t *testing.T) {
	roleID := uuid.New()
	var gotPath string
	var gotHeaders http.Header
	srv := newServer(t, func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		gotHeaders = r.Header.Clone()
		body, _ := json.Marshal(goodResponse(roleID, nil, "director", true, true))
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(body)
	})

	c := New(srv.URL, 5*time.Second, noopLogger{})
	role, err := c.GetRole(context.Background(), roleID)
	require.NoError(t, err)
	require.NotNil(t, role)

	assert.Equal(t, fmt.Sprintf("/api/v1/internal/roles/%s", roleID), gotPath)
	assert.Equal(t, domain.SystemActorID, gotHeaders.Get("x-user-id"))
	assert.Equal(t, "iam-system", gotHeaders.Get("x-tenant-roles"))
}

// ── GetRole: success — fields parsed correctly ────────────────────────────────

func TestGetRole_Success_PlatformDefault_FieldsParsed(t *testing.T) {
	roleID := uuid.New()
	srv := newServer(t, func(w http.ResponseWriter, r *http.Request) {
		body, _ := json.Marshal(goodResponse(roleID, nil, "director", true, true))
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(body)
	})

	c := New(srv.URL, 5*time.Second, noopLogger{})
	role, err := c.GetRole(context.Background(), roleID)
	require.NoError(t, err)
	require.NotNil(t, role)
	assert.Equal(t, roleID, role.ID)
	assert.Equal(t, "director", role.Name)
	assert.Nil(t, role.TenantID)
	assert.True(t, role.RequiresMFA)
	assert.True(t, role.IsActive)
}

func TestGetRole_Success_TenantScoped_FieldsParsed(t *testing.T) {
	roleID, tenantID := uuid.New(), uuid.New()
	srv := newServer(t, func(w http.ResponseWriter, r *http.Request) {
		body, _ := json.Marshal(goodResponse(roleID, &tenantID, "custom-approver", false, true))
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(body)
	})

	c := New(srv.URL, 5*time.Second, noopLogger{})
	role, err := c.GetRole(context.Background(), roleID)
	require.NoError(t, err)
	require.NotNil(t, role.TenantID)
	assert.Equal(t, tenantID, *role.TenantID)
	assert.False(t, role.RequiresMFA)
}

// ── GetRole: 60 s TTL cache ───────────────────────────────────────────────────

func TestGetRole_CacheHit_SecondCallDoesNotHitServer(t *testing.T) {
	roleID := uuid.New()
	var requestCount int32
	srv := newServer(t, func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&requestCount, 1)
		body, _ := json.Marshal(goodResponse(roleID, nil, "director", true, true))
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(body)
	})

	c := New(srv.URL, 5*time.Second, noopLogger{})

	role1, err := c.GetRole(context.Background(), roleID)
	require.NoError(t, err)
	role2, err := c.GetRole(context.Background(), roleID)
	require.NoError(t, err)

	assert.Equal(t, int32(1), atomic.LoadInt32(&requestCount), "only the first call should hit the server")
	assert.Equal(t, role1, role2)
}

func TestGetRole_DifferentRoleIDs_EachFetchedSeparately(t *testing.T) {
	roleA, roleB := uuid.New(), uuid.New()
	var requestCount int32
	srv := newServer(t, func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&requestCount, 1)
		parts := strings.Split(r.URL.Path, "/")
		id, _ := uuid.Parse(parts[len(parts)-1])
		body, _ := json.Marshal(goodResponse(id, nil, "role", false, true))
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(body)
	})

	c := New(srv.URL, 5*time.Second, noopLogger{})
	_, err := c.GetRole(context.Background(), roleA)
	require.NoError(t, err)
	_, err = c.GetRole(context.Background(), roleB)
	require.NoError(t, err)

	assert.Equal(t, int32(2), atomic.LoadInt32(&requestCount))
}

// ── Invalidate: forces a re-fetch ────────────────────────────────────────────

func TestInvalidate_ForcesRefetchOnNextGetRole(t *testing.T) {
	roleID := uuid.New()
	var requestCount int32
	srv := newServer(t, func(w http.ResponseWriter, r *http.Request) {
		n := atomic.AddInt32(&requestCount, 1)
		body, _ := json.Marshal(goodResponse(roleID, nil, "director", n > 1, true))
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(body)
	})

	c := New(srv.URL, 5*time.Second, noopLogger{})

	role1, err := c.GetRole(context.Background(), roleID)
	require.NoError(t, err)
	assert.False(t, role1.RequiresMFA, "first fetch: requires_mfa=false")

	c.Invalidate(roleID)

	role2, err := c.GetRole(context.Background(), roleID)
	require.NoError(t, err)
	assert.True(t, role2.RequiresMFA, "after invalidate the second fetch must return the updated value")
	assert.Equal(t, int32(2), atomic.LoadInt32(&requestCount))
}

func TestInvalidate_UnknownRoleID_IsNoOp(t *testing.T) {
	c := New("http://unused.invalid", 5*time.Second, noopLogger{})
	assert.NotPanics(t, func() { c.Invalidate(uuid.New()) })
}

// ── GetRole: 404 → ErrCatalogRoleNotFound ────────────────────────────────────

func TestGetRole_404_ReturnsCatalogRoleNotFound(t *testing.T) {
	srv := newServer(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
	})

	c := New(srv.URL, 5*time.Second, noopLogger{})
	_, err := c.GetRole(context.Background(), uuid.New())
	require.Error(t, err)

	var domErr *domain.Error
	require.ErrorAs(t, err, &domErr)
	assert.Equal(t, domain.ErrCatalogRoleNotFound, domErr.Code)
	assert.Equal(t, 404, domErr.Status())
}

// ── GetRole: 5xx → ErrCatalogUnavailable ─────────────────────────────────────

func TestGetRole_5xx_ReturnsCatalogUnavailable(t *testing.T) {
	for _, status := range []int{http.StatusInternalServerError, http.StatusServiceUnavailable, http.StatusBadGateway} {
		status := status
		t.Run(fmt.Sprintf("%d", status), func(t *testing.T) {
			srv := newServer(t, func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(status)
			})

			c := New(srv.URL, 5*time.Second, noopLogger{})
			_, err := c.GetRole(context.Background(), uuid.New())
			require.Error(t, err)

			var domErr *domain.Error
			require.ErrorAs(t, err, &domErr)
			assert.Equal(t, domain.ErrCatalogUnavailable, domErr.Code)
			assert.Equal(t, 503, domErr.Status())
		})
	}
}

// ── GetRole: transport error → ErrCatalogUnavailable ─────────────────────────

func TestGetRole_TransportError_ReturnsCatalogUnavailable(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	srv.Close() // force connection refused

	c := New(srv.URL, 5*time.Second, noopLogger{})
	_, err := c.GetRole(context.Background(), uuid.New())
	require.Error(t, err)

	var domErr *domain.Error
	require.ErrorAs(t, err, &domErr)
	assert.Equal(t, domain.ErrCatalogUnavailable, domErr.Code)
}

// ── GetRole: unexpected 3xx → plain error ────────────────────────────────────

func TestGetRole_Unexpected3xx_ReturnsPlainError(t *testing.T) {
	srv := newServer(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusFound)
	})

	c := New(srv.URL, 5*time.Second, noopLogger{})
	_, err := c.GetRole(context.Background(), uuid.New())
	require.Error(t, err)

	var domErr *domain.Error
	assert.NotErrorAs(t, err, &domErr)
	assert.Contains(t, err.Error(), "unexpected status 302")
}

// ── GetRole: malformed JSON → decode error ────────────────────────────────────

func TestGetRole_MalformedJSON_ReturnsDecodeError(t *testing.T) {
	srv := newServer(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`not-json`))
	})

	c := New(srv.URL, 5*time.Second, noopLogger{})
	_, err := c.GetRole(context.Background(), uuid.New())
	require.Error(t, err)
	assert.Contains(t, err.Error(), "decode CAT-I3 response")
}

// ── GetRole: 404 is not cached (no pollution of future retries) ───────────────

func TestGetRole_404NotCached_NextSuccessIsReturned(t *testing.T) {
	roleID := uuid.New()
	var requestCount int32
	srv := newServer(t, func(w http.ResponseWriter, r *http.Request) {
		if atomic.AddInt32(&requestCount, 1) == 1 {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		body, _ := json.Marshal(goodResponse(roleID, nil, "director", true, true))
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(body)
	})

	c := New(srv.URL, 5*time.Second, noopLogger{})

	_, err := c.GetRole(context.Background(), roleID)
	require.Error(t, err) // first call: 404

	role, err := c.GetRole(context.Background(), roleID)
	require.NoError(t, err) // second call: 200 — role not cached from the error
	assert.Equal(t, roleID, role.ID)
	assert.Equal(t, int32(2), atomic.LoadInt32(&requestCount))
}

// ── TTL expiry: stale entry is re-fetched ────────────────────────────────────

func TestGetRole_ExpiredCacheEntry_IsRefetched(t *testing.T) {
	roleID := uuid.New()
	var requestCount int32
	srv := newServer(t, func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&requestCount, 1)
		body, _ := json.Marshal(goodResponse(roleID, nil, "director", true, true))
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(body)
	})

	c := New(srv.URL, 5*time.Second, noopLogger{})

	// Seed an already-expired cache entry directly.
	c.mu.Lock()
	c.cache[roleID] = cacheEntry{
		role:      &port.CatalogRole{ID: roleID, Name: "stale"},
		expiresAt: time.Now().Add(-1 * time.Second),
	}
	c.mu.Unlock()

	role, err := c.GetRole(context.Background(), roleID)
	require.NoError(t, err)
	assert.Equal(t, "director", role.Name, "expired entry must be replaced by a fresh fetch")
	assert.Equal(t, int32(1), atomic.LoadInt32(&requestCount))
}
