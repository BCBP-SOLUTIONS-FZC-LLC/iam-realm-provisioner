package keycloak

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestPlatformWebClientConfigFromEnv(t *testing.T) {
	t.Run("unset base URL disables the client, never defaulted", func(t *testing.T) {
		t.Setenv("PLATFORM_WEB_BASE_URL", "")
		cfg, err := PlatformWebClientConfigFromEnv()
		require.NoError(t, err)
		assert.False(t, cfg.configured())
	})
	t.Run("default client id platform-web", func(t *testing.T) {
		t.Setenv("PLATFORM_WEB_BASE_URL", "https://ops.example.test/")
		t.Setenv("PLATFORM_WEB_CLIENT_ID", "")
		cfg, err := PlatformWebClientConfigFromEnv()
		require.NoError(t, err)
		assert.Equal(t, "platform-web", cfg.ClientID)
		assert.Equal(t, []string{"https://ops.example.test"}, cfg.BaseURLs)
	})
	t.Run("client id override and extra origins", func(t *testing.T) {
		t.Setenv("PLATFORM_WEB_BASE_URL", "https://ops.example.test")
		t.Setenv("PLATFORM_WEB_CLIENT_ID", "ops-console")
		t.Setenv("PLATFORM_WEB_EXTRA_BASE_URLS", "http://localhost:5174")
		cfg, err := PlatformWebClientConfigFromEnv()
		require.NoError(t, err)
		assert.Equal(t, "ops-console", cfg.ClientID)
		assert.Equal(t, []string{"https://ops.example.test", "http://localhost:5174"}, cfg.BaseURLs)
	})
	for _, bad := range []string{"http://ops.example.test", "https://*.example.test", "https://ops.example.test/app", "ops.example.test"} {
		t.Run("rejects "+bad, func(t *testing.T) {
			t.Setenv("PLATFORM_WEB_BASE_URL", bad)
			_, err := PlatformWebClientConfigFromEnv()
			assert.Error(t, err)
		})
	}
}

func TestOperatorClient_ExactURIsAndPKCE(t *testing.T) {
	cfg, err := NewWebClientConfig("platform-web", "https://ops.example.test", "https://ops-b.example.test")
	require.NoError(t, err)
	c := cfg.operatorClient()
	assert.Equal(t, []string{"https://ops.example.test/auth/callback", "https://ops-b.example.test/auth/callback"}, c.RedirectURIs)
	assert.Equal(t, []string{"https://ops.example.test", "https://ops-b.example.test"}, c.WebOrigins)
	assert.Equal(t, "https://ops.example.test/##https://ops-b.example.test/", c.Attributes["post.logout.redirect.uris"])
	assert.Equal(t, "S256", c.Attributes["pkce.code.challenge.method"])
	assert.True(t, *c.PublicClient)
	assert.False(t, *c.ImplicitFlowEnabled)
	assert.False(t, *c.DirectAccessGrantsEnabled)
	for _, u := range c.RedirectURIs {
		assert.NotContains(t, u, "*")
	}
}
