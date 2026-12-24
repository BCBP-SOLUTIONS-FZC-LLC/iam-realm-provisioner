package service

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

// AuthZ Enrichment matches the published issuer against a token's "iss"
// exactly, so the URL's shape is part of the contract.
func TestIssuerFor(t *testing.T) {
	t.Parallel()
	svc := NewProvisioningService(nil, nil, nil, nil, nil, nil, "", nil)

	assert.Empty(t, svc.issuerFor("tenant-acme"), "no base URL must not yield a relative issuer")
	for _, base := range []string{"https://auth.bcbpsolutions.com", "https://auth.bcbpsolutions.com/"} {
		assert.Equal(t, "https://auth.bcbpsolutions.com/realms/tenant-acme",
			svc.WithIssuerBaseURL(base).issuerFor("tenant-acme"))
	}
}
