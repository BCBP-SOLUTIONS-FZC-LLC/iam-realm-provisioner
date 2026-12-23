package catalog

import (
	"os"
	"testing"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/iam-realm-provisioner/internal/adapter/outbound/metrics"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/platform-gincommon/v2/pkg/gincommon"
)

// TestMain initializes gincommon and business metrics before any test runs so
// that the nil-guarded metric increments inside GetRole / Invalidate execute
// rather than being skipped, keeping measured coverage above the 95% gate.
func TestMain(m *testing.M) {
	_ = gincommon.ObservabilityMiddlewares(gincommon.Config{
		Domain:       "iam",
		Environment:  "test",
		ServiceName:  "iam-realm-provisioner",
		BuildVersion: "test",
	})
	metrics.Register()
	os.Exit(m.Run())
}
