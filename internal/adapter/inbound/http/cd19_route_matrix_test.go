package http

import (
	"net/http"
	"strings"
	"testing"

	"github.com/google/uuid"
)

// cd19CommercialRoutes is the CD-19 app-layer allow-list for the
// commercial-system principal (Billing): RP-3, RP-4 and RP-11. It must match
// the Istio AuthorizationPolicy's Billing rule, which
// .github/scripts/check-cd19-access-matrix.py asserts against the rendered
// prod and staging charts (and against router.go) in CI.
var cd19CommercialRoutes = map[string]bool{
	"POST /api/v1/internal/tenants/:id/convert":           true, // RP-3
	"POST /api/v1/internal/tenants/:id/revert-conversion": true, // RP-4
	"GET /api/v1/internal/tenants/:id/realm":              true, // RP-11
}

// TestCD19_CommercialSystem_RouteMatrix walks EVERY registered
// /api/v1/internal route and calls it as commercial-system: exactly the
// three allow-listed routes get past the role gate; every other route is
// 403 INSUFFICIENT_ROLE. A route added to the commercial group, or a role
// gate loosened, fails here even if no per-route test exists for it.
func TestCD19_CommercialSystem_RouteMatrix(t *testing.T) {
	d := newServiceDeps()
	router := NewRouter(RouterConfig{GinConfig: testGinConfig, Handlers: d.handler()})

	reached := map[string]bool{}
	internalRoutes := 0
	for _, rt := range router.engine.Routes() {
		if !strings.HasPrefix(rt.Path, "/api/v1/internal/") {
			continue
		}
		internalRoutes++
		key := rt.Method + " " + rt.Path
		path := concretePath(rt.Path)
		headers := withHeader(commercialHeaders(), "Idempotency-Key", "cd19-matrix-"+uuid.NewString())
		rec := doRequest(router.Handler(), rt.Method, path, headers, "{}")

		denied := rec.Code == http.StatusForbidden && decodeError(t, rec).ErrorCode == "INSUFFICIENT_ROLE"
		if cd19CommercialRoutes[key] {
			if denied {
				t.Errorf("%s: commercial-system must pass the role gate (CD-19 allow-list), got 403 INSUFFICIENT_ROLE", key)
			}
			reached[key] = true
			continue
		}
		if !denied {
			t.Errorf("%s: commercial-system must get 403 INSUFFICIENT_ROLE (not on the CD-19 allow-list), got %d: %s",
				key, rec.Code, rec.Body.String())
		}
	}

	if internalRoutes == 0 {
		t.Fatal("no /api/v1/internal routes found — the walk is broken")
	}
	for key := range cd19CommercialRoutes {
		if !reached[key] {
			t.Errorf("%s: allow-listed route is not registered", key)
		}
	}
}

// cd19BillingOnlyRoutes are the routes iam-system may NOT call: RP-4 is
// Billing's alone (LLD §5.4.1). Must match the Istio DENY policy on
// */revert-conversion (check-cd19-access-matrix.py asserts that in CI).
var cd19BillingOnlyRoutes = map[string]bool{
	"POST /api/v1/internal/tenants/:id/revert-conversion": true, // RP-4
}

// TestCD19_IAMSystem_RouteMatrix walks every /api/v1/internal route as
// iam-system: exactly the Billing-only routes are 403 INSUFFICIENT_ROLE.
// Operator-only routes (RP-13/RP-14) are also 403 for a bare iam-system
// caller, so their denial is told apart by the operator header set.
func TestCD19_IAMSystem_RouteMatrix(t *testing.T) {
	d := newServiceDeps()
	router := NewRouter(RouterConfig{GinConfig: testGinConfig, Handlers: d.handler()})

	reached := map[string]bool{}
	for _, rt := range router.engine.Routes() {
		if !strings.HasPrefix(rt.Path, "/api/v1/internal/") {
			continue
		}
		key := rt.Method + " " + rt.Path
		path := concretePath(rt.Path)
		headers := withHeader(operatorHeaders(), "Idempotency-Key", "cd19-sys-matrix-"+uuid.NewString())
		rec := doRequest(router.Handler(), rt.Method, path, headers, "{}")

		denied := rec.Code == http.StatusForbidden && decodeError(t, rec).ErrorCode == "INSUFFICIENT_ROLE"
		if cd19BillingOnlyRoutes[key] {
			if !denied {
				t.Errorf("%s: iam-system must get 403 INSUFFICIENT_ROLE (Billing-only route), got %d: %s", key, rec.Code, rec.Body.String())
			}
			reached[key] = true
			continue
		}
		if denied {
			t.Errorf("%s: iam-system must pass the role gate, got 403 INSUFFICIENT_ROLE", key)
		}
	}
	for key := range cd19BillingOnlyRoutes {
		if !reached[key] {
			t.Errorf("%s: Billing-only route is not registered", key)
		}
	}
}

// concretePath fills every :param segment with a UUID (every path parameter
// here is a tenant id, a Keycloak user id or an IdP alias; a UUID is a valid
// value for all three).
func concretePath(pattern string) string {
	parts := strings.Split(pattern, "/")
	for i, p := range parts {
		if strings.HasPrefix(p, ":") || strings.HasPrefix(p, "*") {
			parts[i] = uuid.NewString()
		}
	}
	return strings.Join(parts, "/")
}

// TestRP19_TokenIssuer_RouteMatrix walks every /api/v1/internal route as
// token-issuer-system: only RP-19 gets past the role gate.
func TestRP19_TokenIssuer_RouteMatrix(t *testing.T) {
	const rp19 = "GET /api/v1/internal/realms/:realm/tenant"
	d := newServiceDeps()
	router := NewRouter(RouterConfig{GinConfig: testGinConfig, Handlers: d.handler()})

	reached := false
	for _, rt := range router.engine.Routes() {
		if !strings.HasPrefix(rt.Path, "/api/v1/internal/") {
			continue
		}
		key := rt.Method + " " + rt.Path
		headers := withHeader(tokenIssuerHeaders(), "Idempotency-Key", "rp19-matrix-"+uuid.NewString())
		rec := doRequest(router.Handler(), rt.Method, concretePath(rt.Path), headers, "{}")

		denied := rec.Code == http.StatusForbidden && decodeError(t, rec).ErrorCode == "INSUFFICIENT_ROLE"
		if key == rp19 {
			reached = true
			if denied {
				t.Errorf("%s: token-issuer-system must pass the role gate", key)
			}
			continue
		}
		if !denied {
			t.Errorf("%s: token-issuer-system must get 403 INSUFFICIENT_ROLE, got %d: %s", key, rec.Code, rec.Body.String())
		}
	}
	if !reached {
		t.Errorf("%s: route is not registered", rp19)
	}
}
