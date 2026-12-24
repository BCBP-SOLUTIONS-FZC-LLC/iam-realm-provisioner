package main

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
)

// clearRequiredEnv unsets every key validateRequiredEnv/mustEnv consult, so
// each test starts from a clean slate regardless of the host's own
// environment or a sibling test's t.Setenv calls (t.Setenv restores on
// cleanup, but a key never set by this test could still leak in from the
// real process environment).
func clearRequiredEnv(t *testing.T) {
	t.Helper()
	for _, k := range []string{
		"KEYCLOAK_BASE_URL", "KEYCLOAK_ADMIN_CLIENT_SECRET", "ORG_MEMBERSHIP_BASE_URL", "TOKEN_SERVICE_BASE_URL",
		"SNS_TOPIC_TENANT_ARN", "GLUE_REGISTRY_TENANT_NAME",
		"AUDIT_LOG_BASE_URL", "BAO_ADDR", "BAO_AUTH_ROLE", "WEB_APP_BASE_URL", "KEYCLOAK_PUBLIC_URL",
		"DATABASE_URL", "PG_HOST", "PG_USER", "PG_PASSWORD",
		"MIGRATION_DATABASE_URL", "PG_BOUNCER_MODE",
		"SYSTEM_DATABASE_URL",
	} {
		t.Setenv(k, "")
	}
}

func setAllRequiredEnv(t *testing.T) {
	t.Helper()
	t.Setenv("KEYCLOAK_BASE_URL", "https://keycloak.iam.svc.cluster.local")
	t.Setenv("KEYCLOAK_ADMIN_CLIENT_SECRET", "a-real-secret")
	t.Setenv("ORG_MEMBERSHIP_BASE_URL", "https://org-membership.iam.svc.cluster.local")
	t.Setenv("TOKEN_SERVICE_BASE_URL", "https://token-service.iam.svc.cluster.local")
	t.Setenv("SNS_TOPIC_TENANT_ARN", "arn:aws:sns:ap-south-1:111111111111:iam-tenant-events")
	t.Setenv("GLUE_REGISTRY_TENANT_NAME", "iam-tenant-events")
	t.Setenv("AUDIT_LOG_BASE_URL", "https://audit-log.iam.svc.cluster.local")
	t.Setenv("BAO_ADDR", "https://openbao.iam.svc.cluster.local:8200")
	t.Setenv("BAO_AUTH_ROLE", "iam-realm-provisioner")
	t.Setenv("WEB_APP_BASE_URL", "https://app.bcbpsolutions.com")
	t.Setenv("KEYCLOAK_PUBLIC_URL", "https://auth.bcbpsolutions.com")
	t.Setenv("DATABASE_URL", "postgres://user:pass@host/db")
	// SYSTEM_DATABASE_URL is required in production (§10.1 BYPASSRLS role for sysPool).
	t.Setenv("SYSTEM_DATABASE_URL", "postgres://migrator:pass@host/db")
}

func TestIsDevEnv(t *testing.T) {
	for _, v := range []string{"dev", "local", "test"} {
		assert.True(t, isDevEnv(v), v)
	}
	for _, v := range []string{"staging", "prod", ""} {
		assert.False(t, isDevEnv(v), v)
	}
}

func TestValidateRequiredEnv_AllSet_NoPanic(t *testing.T) {
	clearRequiredEnv(t)
	setAllRequiredEnv(t)
	assert.NotPanics(t, func() { validateRequiredEnv("prod") })
}

func TestValidateRequiredEnv_MissingOutsideDev_Panics(t *testing.T) {
	clearRequiredEnv(t)
	setAllRequiredEnv(t)
	t.Setenv("KEYCLOAK_BASE_URL", "")
	assert.PanicsWithValue(t,
		"startup aborted — required env vars missing or misconfigured:\n  • KEYCLOAK_BASE_URL: Keycloak Admin API base URL — RP-INV-1's sole seam\n",
		func() { validateRequiredEnv("prod") })
}

func TestValidateRequiredEnv_MissingInDev_NoPanic(t *testing.T) {
	clearRequiredEnv(t)
	t.Setenv("SNS_TOPIC_TENANT_ARN", "arn:aws:sns:ap-south-1:111111111111:iam-tenant-events")
	t.Setenv("GLUE_REGISTRY_TENANT_NAME", "iam-tenant-events")
	t.Setenv("DATABASE_URL", "postgres://user:pass@host/db")
	// KEYCLOAK_BASE_URL / KEYCLOAK_ADMIN_CLIENT_SECRET / ORG_MEMBERSHIP_BASE_URL
	// left unset — all three are devOK.
	assert.NotPanics(t, func() { validateRequiredEnv("dev") })
}

// CRITICAL (§12.1 fail-fast): a dev .env's placeholder value pasted
// verbatim into a non-dev environment must be caught at startup, not left
// to fail confusingly at the first real Keycloak/O&M call — this is the
// gap .claude/operations.md documents as already covered ("or holds a
// dev-default value outside APP_ENV=dev") that this test locks in.
func TestValidateRequiredEnv_DevDefaultValueOutsideDev_Panics(t *testing.T) {
	for key, devVal := range devDefaultValues {
		t.Run(key, func(t *testing.T) {
			clearRequiredEnv(t)
			setAllRequiredEnv(t)
			t.Setenv(key, devVal)
			assert.Panics(t, func() { validateRequiredEnv("prod") },
				"%s holding its dev-default value %q must fail fast outside APP_ENV=dev", key, devVal)
		})
	}
}

// The same placeholder values are expected and fine inside dev/test — this
// is exactly what .env-example ships and every local/CI run relies on.
func TestValidateRequiredEnv_DevDefaultValueInsideDev_NoPanic(t *testing.T) {
	clearRequiredEnv(t)
	t.Setenv("SNS_TOPIC_TENANT_ARN", "arn:aws:sns:ap-south-1:111111111111:iam-tenant-events")
	t.Setenv("GLUE_REGISTRY_TENANT_NAME", "iam-tenant-events")
	t.Setenv("DATABASE_URL", "postgres://user:pass@host/db")
	for key, devVal := range devDefaultValues {
		t.Setenv(key, devVal)
	}
	assert.NotPanics(t, func() { validateRequiredEnv("dev") })
}

func TestValidateRequiredEnv_DatabaseURLMissing_Panics(t *testing.T) {
	clearRequiredEnv(t)
	setAllRequiredEnv(t)
	t.Setenv("DATABASE_URL", "")
	assert.Panics(t, func() { validateRequiredEnv("prod") })
}

func TestValidateRequiredEnv_PGBouncerWithoutMigrationURL_Panics(t *testing.T) {
	clearRequiredEnv(t)
	setAllRequiredEnv(t)
	t.Setenv("DATABASE_URL", "")
	t.Setenv("PG_HOST", "db.internal")
	t.Setenv("PG_USER", "app")
	t.Setenv("PG_PASSWORD", "secret")
	t.Setenv("PG_BOUNCER_MODE", "true")
	assert.Panics(t, func() { validateRequiredEnv("prod") })
}

// SYSTEM_DATABASE_URL must be present in production so sysPool uses a
// BYPASSRLS role. Without it, cross-tenant reconciler queries are
// RLS-filtered to zero rows and RP-C3 offboarding is silently disabled.
func TestValidateRequiredEnv_SystemDatabaseURLMissingInProd_Panics(t *testing.T) {
	clearRequiredEnv(t)
	setAllRequiredEnv(t)
	t.Setenv("SYSTEM_DATABASE_URL", "")
	assert.Panics(t, func() { validateRequiredEnv("production") })
}

func TestValidateRequiredEnv_SystemDatabaseURLMissingInDev_NoPanic(t *testing.T) {
	clearRequiredEnv(t)
	t.Setenv("DATABASE_URL", "postgres://user:pass@host/db")
	// SYSTEM_DATABASE_URL not required in dev — falls back to app DSN safely.
	assert.NotPanics(t, func() { validateRequiredEnv("dev") })
}

func TestMustEnv_SetValue_Returned(t *testing.T) {
	t.Setenv("MUST_ENV_TEST_KEY", "real-value")
	assert.Equal(t, "real-value", mustEnv("MUST_ENV_TEST_KEY", "prod"))
}

func TestMustEnv_UnsetOutsideDev_Panics(t *testing.T) {
	t.Setenv("MUST_ENV_TEST_KEY", "")
	assert.Panics(t, func() { mustEnv("MUST_ENV_TEST_KEY", "prod") })
}

func TestMustEnv_UnsetInDev_ReturnsFallback(t *testing.T) {
	t.Setenv("MUST_ENV_TEST_KEY", "")
	assert.Equal(t, "http://localhost:8081", mustEnv("MUST_ENV_TEST_KEY", "dev"))
}

func TestEnvOr(t *testing.T) {
	t.Setenv("SRV_TEST_ENVOR", "")
	assert.Equal(t, "default", envOr("SRV_TEST_ENVOR", "default"))
	t.Setenv("SRV_TEST_ENVOR", "custom")
	assert.Equal(t, "custom", envOr("SRV_TEST_ENVOR", "default"))
}

func TestEnvInt(t *testing.T) {
	t.Setenv("SRV_TEST_ENVINT", "")
	assert.Equal(t, 5, envInt("SRV_TEST_ENVINT", 5))
	t.Setenv("SRV_TEST_ENVINT", "42")
	assert.Equal(t, 42, envInt("SRV_TEST_ENVINT", 5))
	t.Setenv("SRV_TEST_ENVINT", "not-a-number")
	assert.Equal(t, 5, envInt("SRV_TEST_ENVINT", 5), "unparseable falls back to default")
	t.Setenv("SRV_TEST_ENVINT", "-3")
	assert.Equal(t, 5, envInt("SRV_TEST_ENVINT", 5), "non-positive falls back to default")
}

func TestEnvDuration(t *testing.T) {
	defaultDur := 10 * time.Second
	t.Setenv("SRV_TEST_ENVDUR", "")
	assert.Equal(t, defaultDur, envDuration("SRV_TEST_ENVDUR", defaultDur))
	t.Setenv("SRV_TEST_ENVDUR", "30s")
	assert.Equal(t, 30*time.Second, envDuration("SRV_TEST_ENVDUR", defaultDur))
	t.Setenv("SRV_TEST_ENVDUR", "not-a-duration")
	assert.Equal(t, defaultDur, envDuration("SRV_TEST_ENVDUR", defaultDur), "unparseable falls back to default")
	t.Setenv("SRV_TEST_ENVDUR", "-5s")
	assert.Equal(t, defaultDur, envDuration("SRV_TEST_ENVDUR", defaultDur), "non-positive falls back to default")
}

func TestPingerFunc_Health(t *testing.T) {
	called := false
	pf := pingerFunc(func(ctx context.Context) error {
		called = true
		return nil
	})
	assert.NoError(t, pf.Health(context.Background()))
	assert.True(t, called)

	boom := errors.New("boom")
	pf2 := pingerFunc(func(ctx context.Context) error { return boom })
	assert.Same(t, boom, pf2.Health(context.Background()))
}
