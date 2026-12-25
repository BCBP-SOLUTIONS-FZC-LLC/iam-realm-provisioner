//go:build integration

// Package postgres_test covers TenantRealmRepository (§4.2) — CRUD, the
// record_version optimistic lock, the two CHECK constraints and the
// partial-unique-index dedicated-realm-name invariant, and the two
// BYPASSRLS-pool cross-tenant methods (CountsByShard, ListExpiredTrials).
package postgres_test

import (
	"context"
	"errors"
	"testing"
	"time"

	pgadapter "github.com/BCBP-SOLUTIONS-FZC-LLC/iam-realm-provisioner/internal/adapter/outbound/postgres"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/iam-realm-provisioner/internal/core/domain"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/iam-realm-provisioner/test/dbseed"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/platform-pgcommon/v2/pkg/pgcommon"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func strPtr(s string) *string { return &s }

func newSharedTrial(tenantID uuid.UUID) *domain.TenantRealm {
	return &domain.TenantRealm{
		TenantID:  tenantID,
		RealmName: "trial",
		Strategy:  domain.RealmStrategyShared,
		Status:    domain.RealmStatusActive,
	}
}

func newDedicated(tenantID uuid.UUID, realmName, shard string) *domain.TenantRealm {
	return &domain.TenantRealm{
		TenantID:      tenantID,
		RealmName:     realmName,
		Strategy:      domain.RealmStrategyDedicated,
		KeycloakShard: strPtr(shard),
		Status:        domain.RealmStatusActive,
	}
}

func assertTenantRealmNotFound(t *testing.T, err error) {
	t.Helper()
	var derr *domain.Error
	require.ErrorAs(t, err, &derr)
	assert.Equal(t, domain.ErrTenantRealmNotFound, derr.Code)
}

func TestTenantRealmRepository(t *testing.T) {
	t.Parallel()
	appPool, rawPool := setupTestDB(t)
	sysPool := setupSysPool(t, rawPool)
	ctx := context.Background()
	repo := pgadapter.NewTenantRealmRepository(appPool)
	sysRepo := pgadapter.NewTenantRealmRepository(sysPool)

	t.Run("UpsertInsertThenFindByTenantID_HappyPath", func(t *testing.T) {
		t.Parallel()
		tenantID := uuid.New()
		tctx := withTenant(ctx, tenantID)
		require.NoError(t, repo.Upsert(tctx, newSharedTrial(tenantID)))

		got, err := repo.FindByTenantID(tctx, tenantID)
		require.NoError(t, err)
		assert.Equal(t, tenantID, got.TenantID)
		assert.Equal(t, "trial", got.RealmName)
		assert.Equal(t, domain.RealmStrategyShared, got.Strategy)
		assert.Equal(t, domain.RealmStatusActive, got.Status)
		assert.Equal(t, int64(1), got.RecordVersion)
		assert.Nil(t, got.DeletedAt)
	})

	t.Run("TenantSlug_RoundTripsAndSurvivesASlugLessUpsert", func(t *testing.T) {
		// RP-D20: RP-1 records the slug; RP-3's Update carries it through.
		t.Parallel()
		tenantID := uuid.New()
		tctx := withTenant(ctx, tenantID)
		row := newSharedTrial(tenantID)
		row.TenantSlug = strPtr("acme-" + tenantID.String()[:8])
		require.NoError(t, repo.Upsert(tctx, row))

		row.TenantSlug = nil
		require.NoError(t, repo.Upsert(tctx, row), "an upsert without a slug keeps the recorded one")
		got, err := repo.FindByTenantID(tctx, tenantID)
		require.NoError(t, err)
		require.NotNil(t, got.TenantSlug)
		assert.Equal(t, "acme-"+tenantID.String()[:8], *got.TenantSlug)

		got.Strategy = domain.RealmStrategyDedicated
		got.RealmName = "tenant-" + *got.TenantSlug
		got.KeycloakShard = strPtr("kc-shard-1")
		require.NoError(t, repo.Update(tctx, got))
		updated, err := repo.FindByTenantID(tctx, tenantID)
		require.NoError(t, err)
		require.NotNil(t, updated.TenantSlug)
		assert.Equal(t, *got.TenantSlug, *updated.TenantSlug)
	})

	t.Run("TenantSlug_LengthCheck", func(t *testing.T) {
		t.Parallel()
		tenantID := uuid.New()
		row := newSharedTrial(tenantID)
		row.TenantSlug = strPtr("")
		require.Error(t, repo.Upsert(withTenant(ctx, tenantID), row))
	})

	t.Run("DedicatedRealmOwner_SeesOtherTenantsOnSysPool", func(t *testing.T) {
		// RP-3's cross-tenant check: on the sysPool another tenant's live
		// dedicated row is visible; shared and tombstoned rows never count.
		t.Parallel()
		owner, erased := uuid.New(), uuid.New()
		name := "tenant-owner-" + owner.String()[:8]
		require.NoError(t, repo.Upsert(withTenant(ctx, owner), newDedicated(owner, name, "kc-shard-1")))
		erasedName := "tenant-erased-" + erased.String()[:8]
		require.NoError(t, repo.Upsert(withTenant(ctx, erased), newDedicated(erased, erasedName, "kc-shard-1")))
		_, err := rawPool.Exec(ctx, `UPDATE tenant_realms SET status = 'deleted', deleted_at = now() WHERE tenant_id = $1`, erased)
		require.NoError(t, err)

		got, ok, err := sysRepo.DedicatedRealmOwner(withTenant(ctx, uuid.New()), name)
		require.NoError(t, err)
		require.True(t, ok)
		assert.Equal(t, owner, got)

		_, ok, err = sysRepo.DedicatedRealmOwner(ctx, erasedName)
		require.NoError(t, err)
		assert.False(t, ok, "a tombstoned realm does not hold the name")

		_, ok, err = sysRepo.DedicatedRealmOwner(ctx, "trial")
		require.NoError(t, err)
		assert.False(t, ok, "the shared realm is never a dedicated owner")
	})

	t.Run("IsTombstoned_OnlyForSoftDeletedRows", func(t *testing.T) {
		// tenant_consumer drops a TrialStarted for an erased tenant
		// (orphaned-signup-reap, §8.7) — it must tell a tombstone apart from
		// a live row and from no row at all, under the tenant's own GUC.
		t.Parallel()
		live, erased, absent := uuid.New(), uuid.New(), uuid.New()
		require.NoError(t, repo.Upsert(withTenant(ctx, live), newSharedTrial(live)))
		require.NoError(t, repo.Upsert(withTenant(ctx, erased), newSharedTrial(erased)))
		_, err := rawPool.Exec(ctx, `UPDATE tenant_realms SET status = 'deleted', deleted_at = now() WHERE tenant_id = $1`, erased)
		require.NoError(t, err)

		for id, want := range map[uuid.UUID]bool{live: false, erased: true, absent: false} {
			got, err := repo.IsTombstoned(withTenant(ctx, id), id)
			require.NoError(t, err)
			assert.Equal(t, want, got, "tenant %s", id)
		}
		_, err = repo.FindByTenantID(withTenant(ctx, erased), erased)
		var de *domain.Error
		require.ErrorAs(t, err, &de, "FindByTenantID hides the tombstone")
		assert.Equal(t, domain.ErrTenantRealmNotFound, de.Code)
	})

	t.Run("Upsert_ServiceAccountColumnsRoundTrip", func(t *testing.T) {
		// §2.5/RP-17: service_account_principal_id/keycloak_client_id are
		// nil until minted, then round-trip through Upsert/Update like any
		// other column.
		t.Parallel()
		tenantID := uuid.New()
		tctx := withTenant(ctx, tenantID)

		row := newSharedTrial(tenantID)
		require.NoError(t, repo.Upsert(tctx, row))
		got, err := repo.FindByTenantID(tctx, tenantID)
		require.NoError(t, err)
		assert.Nil(t, got.ServiceAccountPrincipalID)
		assert.Nil(t, got.ServiceAccountKeycloakClientID)

		principalID := uuid.New()
		clientID := "platform-automation-" + tenantID.String()
		row.ServiceAccountPrincipalID = &principalID
		row.ServiceAccountKeycloakClientID = &clientID
		require.NoError(t, repo.Upsert(tctx, row))

		got, err = repo.FindByTenantID(tctx, tenantID)
		require.NoError(t, err)
		require.NotNil(t, got.ServiceAccountPrincipalID)
		assert.Equal(t, principalID, *got.ServiceAccountPrincipalID)
		require.NotNil(t, got.ServiceAccountKeycloakClientID)
		assert.Equal(t, clientID, *got.ServiceAccountKeycloakClientID)

		// Update (the RP-3 conversion path) carries the columns through too.
		got.Strategy = domain.RealmStrategyDedicated
		got.RealmName = "tenant-" + tenantID.String()
		got.KeycloakShard = strPtr("kc-shard-1")
		newClientID := "platform-automation"
		got.ServiceAccountKeycloakClientID = &newClientID
		require.NoError(t, repo.Update(tctx, got))

		updated, err := repo.FindByTenantID(tctx, tenantID)
		require.NoError(t, err)
		require.NotNil(t, updated.ServiceAccountKeycloakClientID)
		assert.Equal(t, "platform-automation", *updated.ServiceAccountKeycloakClientID)
		require.NotNil(t, updated.ServiceAccountPrincipalID)
		assert.Equal(t, principalID, *updated.ServiceAccountPrincipalID, "carry-over keeps the same principal_id")
	})

	t.Run("Upsert_OnConflictUpdatesAndAlwaysBumpsRecordVersion", func(t *testing.T) {
		t.Parallel()
		tenantID := uuid.New()
		tctx := withTenant(ctx, tenantID)
		require.NoError(t, repo.Upsert(tctx, newSharedTrial(tenantID)))

		row := newSharedTrial(tenantID)
		row.Status = domain.RealmStatusDisabled
		row.DisabledAt = timePtr(time.Now().UTC())
		require.NoError(t, repo.Upsert(tctx, row))

		got, err := repo.FindByTenantID(tctx, tenantID)
		require.NoError(t, err)
		assert.Equal(t, domain.RealmStatusDisabled, got.Status)
		assert.Equal(t, int64(2), got.RecordVersion, "record_version bumps on every ON CONFLICT UPDATE")

		// A third Upsert with byte-for-byte identical field values still
		// bumps record_version — the SQL's own SET clause writes
		// `record_version = record_version + 1` unconditionally, so
		// touch_row's WHEN (OLD.* IS DISTINCT FROM NEW.*) guard never
		// actually gets a chance to skip the bump for this method: the
		// explicit SET already makes NEW differ from OLD before the
		// trigger evaluates its guard.
		require.NoError(t, repo.Upsert(tctx, row))
		got, err = repo.FindByTenantID(tctx, tenantID)
		require.NoError(t, err)
		assert.Equal(t, int64(3), got.RecordVersion, "Upsert bumps record_version even for a logically no-op replay")
	})

	t.Run("FindByTenantID_NotFound", func(t *testing.T) {
		t.Parallel()
		tenantID := uuid.New()
		tctx := withTenant(ctx, tenantID)
		_, err := repo.FindByTenantID(tctx, tenantID)
		require.Error(t, err)
		var derr *domain.Error
		require.True(t, errors.As(err, &derr))
		assert.Equal(t, domain.ErrTenantRealmNotFound, derr.Code)
	})

	t.Run("FindByTenantID_ExcludesSoftDeletedRows", func(t *testing.T) {
		t.Parallel()
		tenantID := uuid.New()
		seedTenantRealm(t, ctx, rawPool, tenantID)
		_, err := rawPool.Exec(ctx, `UPDATE tenant_realms SET deleted_at = now() WHERE tenant_id = $1`, tenantID)
		require.NoError(t, err)

		tctx := withTenant(ctx, tenantID)
		_, err = repo.FindByTenantID(tctx, tenantID)
		require.Error(t, err)
		var derr *domain.Error
		require.True(t, errors.As(err, &derr))
		assert.Equal(t, domain.ErrTenantRealmNotFound, derr.Code)
	})

	t.Run("FindByTenantID_RLSSanity_CrossTenantInvisible", func(t *testing.T) {
		t.Parallel()
		tenantA, tenantB := uuid.New(), uuid.New()
		require.NoError(t, repo.Upsert(withTenant(ctx, tenantA), newSharedTrial(tenantA)))

		_, err := repo.FindByTenantID(withTenant(ctx, tenantB), tenantA)
		require.Error(t, err)
		var derr *domain.Error
		require.True(t, errors.As(err, &derr))
		assert.Equal(t, domain.ErrTenantRealmNotFound, derr.Code, "tenant B must not be able to read tenant A's row through this method")
	})

	t.Run("Update_HappyPath_OptimisticLock", func(t *testing.T) {
		t.Parallel()
		tenantID := uuid.New()
		tctx := withTenant(ctx, tenantID)
		require.NoError(t, repo.Upsert(tctx, newSharedTrial(tenantID)))
		row, err := repo.FindByTenantID(tctx, tenantID)
		require.NoError(t, err)

		row.Status = domain.RealmStatusDisabled
		row.DisabledAt = timePtr(time.Now().UTC())
		require.NoError(t, repo.Update(tctx, row))

		got, err := repo.FindByTenantID(tctx, tenantID)
		require.NoError(t, err)
		assert.Equal(t, domain.RealmStatusDisabled, got.Status)
		assert.Equal(t, int64(2), got.RecordVersion)
		require.NotNil(t, got.DisabledAt)
	})

	t.Run("FindByDedicatedRealmName_CrossTenantOnSysPoolOnly", func(t *testing.T) {
		t.Parallel()
		tenantID := uuid.New()
		name := "tenant-" + tenantID.String()[:8]
		require.NoError(t, repo.Upsert(withTenant(ctx, tenantID), newDedicated(tenantID, name, "kc-shard-1")))

		got, err := sysRepo.FindByDedicatedRealmName(ctx, name)
		require.NoError(t, err)
		assert.Equal(t, tenantID, got.TenantID)

		// The app pool under another tenant's GUC must not see the row.
		_, err = repo.FindByDedicatedRealmName(withTenant(ctx, uuid.New()), name)
		assertTenantRealmNotFound(t, err)
	})

	t.Run("FindByDedicatedRealmName_SharedAndNotLiveNeverMatch", func(t *testing.T) {
		t.Parallel()
		shared := uuid.New()
		require.NoError(t, repo.Upsert(withTenant(ctx, shared), newSharedTrial(shared)))
		_, err := sysRepo.FindByDedicatedRealmName(ctx, "trial")
		assertTenantRealmNotFound(t, err)

		tenantID := uuid.New()
		name := "tenant-" + tenantID.String()[:8]
		row := newDedicated(tenantID, name, "kc-shard-1")
		row.Status = domain.RealmStatusProvisioning
		require.NoError(t, repo.Upsert(withTenant(ctx, tenantID), row))
		_, err = sysRepo.FindByDedicatedRealmName(ctx, name)
		assertTenantRealmNotFound(t, err)
	})

	t.Run("FindByDedicatedRealmName_StatusAndTombstone", func(t *testing.T) {
		t.Parallel()
		cases := []struct {
			status  domain.RealmStatus
			deleted bool
			found   bool
		}{
			{domain.RealmStatusDisabled, false, true},
			{domain.RealmStatusSuspended, false, true},
			{domain.RealmStatusExported, false, false},
			{domain.RealmStatusDeleted, false, false},
			{domain.RealmStatusActive, true, false},
		}
		for _, tc := range cases {
			tenantID := uuid.New()
			name := "tenant-" + tenantID.String()[:8]
			row := newDedicated(tenantID, name, "kc-shard-1")
			row.Status = tc.status
			require.NoError(t, repo.Upsert(withTenant(ctx, tenantID), row))
			if tc.deleted {
				_, err := rawPool.Exec(ctx, `UPDATE tenant_realms SET deleted_at = now() WHERE tenant_id = $1`, tenantID)
				require.NoError(t, err)
			}

			got, err := sysRepo.FindByDedicatedRealmName(ctx, name)
			if tc.found {
				require.NoError(t, err, "status %s", tc.status)
				assert.Equal(t, tenantID, got.TenantID)
				continue
			}
			assertTenantRealmNotFound(t, err)
		}
	})

	t.Run("Update_StaleRecordVersionConflict", func(t *testing.T) {
		t.Parallel()
		tenantID := uuid.New()
		tctx := withTenant(ctx, tenantID)
		require.NoError(t, repo.Upsert(tctx, newSharedTrial(tenantID)))
		stale, err := repo.FindByTenantID(tctx, tenantID)
		require.NoError(t, err)

		fresh, err := repo.FindByTenantID(tctx, tenantID)
		require.NoError(t, err)
		fresh.Status = domain.RealmStatusDisabled
		require.NoError(t, repo.Update(tctx, fresh))

		stale.Status = domain.RealmStatusSuspended
		err = repo.Update(tctx, stale)
		require.Error(t, err)
		var derr *domain.Error
		require.True(t, errors.As(err, &derr))
		assert.Equal(t, domain.ErrOptimisticLockConflict, derr.Code)

		got, err := repo.FindByTenantID(tctx, tenantID)
		require.NoError(t, err)
		assert.Equal(t, domain.RealmStatusDisabled, got.Status, "the stale writer's conflicting update must not have applied")
	})

	t.Run("Update_UnknownTenant_AlsoOptimisticLockConflict", func(t *testing.T) {
		t.Parallel()
		tenantID := uuid.New()
		tctx := withTenant(ctx, tenantID)
		row := newSharedTrial(tenantID)
		row.RecordVersion = 1
		err := repo.Update(tctx, row)
		require.Error(t, err)
		var derr *domain.Error
		require.True(t, errors.As(err, &derr))
		assert.Equal(t, domain.ErrOptimisticLockConflict, derr.Code, "Update cannot distinguish a missing row from a version conflict — both are 0 rows affected")
	})

	t.Run("CheckConstraint_SharedStrategyMustBeNamedTrial", func(t *testing.T) {
		t.Parallel()
		tenantID := uuid.New()
		tctx := withTenant(ctx, tenantID)
		row := newSharedTrial(tenantID)
		row.RealmName = "not-trial"
		err := repo.Upsert(tctx, row)
		require.Error(t, err)
		var pgErr *pgconn.PgError
		require.True(t, errors.As(err, &pgErr))
		assert.Equal(t, "23514", pgErr.Code, "check_violation")
		assert.Equal(t, "chk_shared_is_trial", pgErr.ConstraintName)
	})

	t.Run("CheckConstraint_DedicatedStrategyRequiresShard", func(t *testing.T) {
		t.Parallel()
		tenantID := uuid.New()
		tctx := withTenant(ctx, tenantID)
		row := &domain.TenantRealm{
			TenantID:  tenantID,
			RealmName: "tenant-noshard",
			Strategy:  domain.RealmStrategyDedicated,
			Status:    domain.RealmStatusActive,
		}
		err := repo.Upsert(tctx, row)
		require.Error(t, err)
		var pgErr *pgconn.PgError
		require.True(t, errors.As(err, &pgErr))
		assert.Equal(t, "23514", pgErr.Code)
		assert.Equal(t, "chk_shard_dedicated", pgErr.ConstraintName)
	})

	t.Run("UniqueIndex_DedicatedRealmNameGloballyUnique", func(t *testing.T) {
		t.Parallel()
		tenantA, tenantB := uuid.New(), uuid.New()
		require.NoError(t, repo.Upsert(withTenant(ctx, tenantA), newDedicated(tenantA, "tenant-shared-name", "shard-1")))

		err := repo.Upsert(withTenant(ctx, tenantB), newDedicated(tenantB, "tenant-shared-name", "shard-1"))
		require.Error(t, err)
		var pgErr *pgconn.PgError
		require.True(t, errors.As(err, &pgErr))
		assert.Equal(t, "23505", pgErr.Code, "unique_violation")
		assert.Equal(t, "uq_tenant_realms_dedicated_name", pgErr.ConstraintName)
	})

	t.Run("UniqueIndex_IsPartial_SoftDeletedRealmNameIsReusable", func(t *testing.T) {
		t.Parallel()
		tenantA, tenantC := uuid.New(), uuid.New()
		require.NoError(t, repo.Upsert(withTenant(ctx, tenantA), newDedicated(tenantA, "tenant-reusable-name", "shard-1")))
		_, err := rawPool.Exec(ctx, `UPDATE tenant_realms SET deleted_at = now() WHERE tenant_id = $1`, tenantA)
		require.NoError(t, err)

		err = repo.Upsert(withTenant(ctx, tenantC), newDedicated(tenantC, "tenant-reusable-name", "shard-1"))
		assert.NoError(t, err, "the partial index excludes deleted_at IS NOT NULL rows, so the name must be reusable")
	})

	t.Run("CountsByShard_CrossTenantAggregation", func(t *testing.T) {
		t.Parallel()
		tA, tB, tC, tD := uuid.New(), uuid.New(), uuid.New(), uuid.New()
		require.NoError(t, sysRepo.Upsert(ctx, newDedicated(tA, "tenant-counts-a", "shard-alpha")))
		require.NoError(t, sysRepo.Upsert(ctx, newDedicated(tB, "tenant-counts-b", "shard-alpha")))
		require.NoError(t, sysRepo.Upsert(ctx, newDedicated(tC, "tenant-counts-c", "shard-beta")))
		require.NoError(t, sysRepo.Upsert(ctx, newSharedTrial(tD))) // shared, must be excluded

		tDeleted := uuid.New()
		require.NoError(t, sysRepo.Upsert(ctx, newDedicated(tDeleted, "tenant-counts-deleted", "shard-beta")))
		_, err := rawPool.Exec(ctx, `UPDATE tenant_realms SET deleted_at = now() WHERE tenant_id = $1`, tDeleted)
		require.NoError(t, err)

		counts, err := sysRepo.CountsByShard(ctx)
		require.NoError(t, err)
		assert.Equal(t, 2, counts["shard-alpha"])
		assert.Equal(t, 1, counts["shard-beta"], "the soft-deleted dedicated row on shard-beta must not be counted")
	})

	// RP-2/RP-3 place a realm from inside a request, whose context carries the
	// caller's tenant GUC. On the app pool that GUC hides every other tenant's
	// row, which is why placement must read from the sysPool repository.
	t.Run("CountsByShard_UnderTenantGUC_OnlySysPoolSeesOtherTenants", func(t *testing.T) {
		t.Parallel()
		caller, other := uuid.New(), uuid.New()
		require.NoError(t, repo.Upsert(withTenant(ctx, other), newDedicated(other, "tenant-guc-other", "shard-guc")))
		require.NoError(t, repo.Upsert(withTenant(ctx, caller), newSharedTrial(caller)))
		reqCtx := withTenant(ctx, caller)

		appCounts, err := repo.CountsByShard(reqCtx)
		require.NoError(t, err)
		assert.Zero(t, appCounts["shard-guc"], "the app pool hides the other tenant's realm")

		sysCounts, err := sysRepo.CountsByShard(reqCtx)
		require.NoError(t, err)
		assert.Equal(t, 1, sysCounts["shard-guc"])
	})

	t.Run("ListExpiredTrials_FiltersOrdersAndLimits", func(t *testing.T) {
		t.Parallel()
		now := time.Now().UTC()

		expired1 := uuid.New()
		expired2 := uuid.New()
		notYetExpired := uuid.New()
		wrongStatus := uuid.New()
		wrongStrategy := uuid.New()

		seedExpiredTrial(t, ctx, rawPool, expired1, now.Add(-2*time.Hour))
		seedExpiredTrial(t, ctx, rawPool, expired2, now.Add(-1*time.Hour))
		seedExpiredTrial(t, ctx, rawPool, notYetExpired, now.Add(1*time.Hour))

		_, err := rawPool.Exec(ctx, `
			INSERT INTO tenant_realms (tenant_id, realm_name, strategy, status, trial_ends_at)
			VALUES ($1, 'trial', 'shared', 'disabled', $2)`, wrongStatus, now.Add(-3*time.Hour))
		require.NoError(t, err)
		_, err = rawPool.Exec(ctx, `
			INSERT INTO tenant_realms (tenant_id, realm_name, strategy, keycloak_shard, status, trial_ends_at)
			VALUES ($1, 'tenant-wrong-strategy', 'dedicated', 'shard-1', 'active', $2)`, wrongStrategy, now.Add(-3*time.Hour))
		require.NoError(t, err)

		all, err := sysRepo.ListExpiredTrials(ctx, 10)
		require.NoError(t, err)
		var gotIDs []uuid.UUID
		for _, r := range all {
			gotIDs = append(gotIDs, r.TenantID)
		}
		assert.Contains(t, gotIDs, expired1)
		assert.Contains(t, gotIDs, expired2)
		assert.NotContains(t, gotIDs, notYetExpired)
		assert.NotContains(t, gotIDs, wrongStatus)
		assert.NotContains(t, gotIDs, wrongStrategy)

		limited, err := sysRepo.ListExpiredTrials(ctx, 1)
		require.NoError(t, err)
		require.Len(t, limited, 1)
		assert.Equal(t, expired1, limited[0].TenantID, "ORDER BY trial_ends_at ASC — the oldest expiry comes first")
	})

	t.Run("ListLiveDedicatedRealms_FiltersAndKeysetPages", func(t *testing.T) {
		t.Parallel()
		insert := func(strategy, status string, deleted bool) uuid.UUID {
			id := uuid.New()
			var deletedAt any
			if deleted {
				deletedAt = time.Now().UTC()
			}
			name, shard := "tenant-live-"+id.String()[:8], any("shard-1")
			if strategy == "shared" {
				name, shard = "trial", nil // chk_shared_is_trial
			}
			_, err := rawPool.Exec(ctx, `
				INSERT INTO tenant_realms (tenant_id, realm_name, strategy, keycloak_shard, status, deleted_at)
				VALUES ($1, $2, $3, $4, $5, $6)`, id, name, strategy, shard, status, deletedAt)
			require.NoError(t, err)
			return id
		}
		live := []uuid.UUID{insert("dedicated", "active", false), insert("dedicated", "disabled", false), insert("dedicated", "suspended", false)}
		notLive := []uuid.UUID{
			insert("dedicated", "provisioning", false), insert("dedicated", "exported", false),
			insert("dedicated", "deleted", true), insert("dedicated", "active", true), insert("shared", "active", false),
		}

		// Other subtests insert rows concurrently, so page through all of
		// them and judge only ours.
		var got []uuid.UUID
		after := uuid.Nil
		for {
			page, err := sysRepo.ListLiveDedicatedRealms(ctx, after, 2)
			require.NoError(t, err)
			for _, r := range page {
				require.Equal(t, domain.RealmStrategyDedicated, r.Strategy)
				if after != uuid.Nil {
					require.Greater(t, r.TenantID.String(), after.String(), "keyset: strictly after the previous page")
				}
				after = r.TenantID
				got = append(got, r.TenantID)
			}
			if len(page) < 2 {
				break
			}
		}
		for _, id := range live {
			assert.Contains(t, got, id)
		}
		for _, id := range notLive {
			assert.NotContains(t, got, id)
		}
	})

	t.Run("ListLiveRealms_SharedAndDedicated_FiltersAndKeysetPages", func(t *testing.T) {
		t.Parallel()
		insert := func(strategy, status string, deleted bool) uuid.UUID {
			id := uuid.New()
			var deletedAt any
			if deleted {
				deletedAt = time.Now().UTC()
			}
			name, shard := "tenant-livea-"+id.String()[:8], any("shard-1")
			if strategy == "shared" {
				name, shard = "trial", nil // chk_shared_is_trial
			}
			_, err := rawPool.Exec(ctx, `
				INSERT INTO tenant_realms (tenant_id, realm_name, strategy, keycloak_shard, status, deleted_at)
				VALUES ($1, $2, $3, $4, $5, $6)`, id, name, strategy, shard, status, deletedAt)
			require.NoError(t, err)
			return id
		}
		live := []uuid.UUID{
			insert("shared", "active", false), insert("shared", "suspended", false),
			insert("dedicated", "active", false), insert("dedicated", "disabled", false),
		}
		notLive := []uuid.UUID{
			insert("shared", "provisioning", false), insert("shared", "active", true),
			insert("dedicated", "exported", false), insert("dedicated", "deleted", true),
		}

		var got []uuid.UUID
		strategies := map[domain.RealmStrategy]bool{domain.RealmStrategyShared: false, domain.RealmStrategyDedicated: false}
		after := uuid.Nil
		for {
			page, err := sysRepo.ListLiveRealms(ctx, after, 2)
			require.NoError(t, err)
			for _, r := range page {
				if after != uuid.Nil {
					require.Greater(t, r.TenantID.String(), after.String(), "keyset: strictly after the previous page")
				}
				after = r.TenantID
				got = append(got, r.TenantID)
				strategies[r.Strategy] = true
			}
			if len(page) < 2 {
				break
			}
		}
		for _, id := range live {
			assert.Contains(t, got, id)
		}
		for _, id := range notLive {
			assert.NotContains(t, got, id)
		}
		assert.True(t, strategies[domain.RealmStrategyShared] && strategies[domain.RealmStrategyDedicated], "both strategies are listed")
	})

	t.Run("ListSuspendedPastRetention_FiltersOrdersAndLimits", func(t *testing.T) {
		t.Parallel()
		now := time.Now().UTC()

		pastRetention1 := uuid.New()
		pastRetention2 := uuid.New()
		withinRetention := uuid.New()
		operatorSourced := uuid.New()
		wrongStatus := uuid.New()

		seedSuspendedRealm(t, ctx, rawPool, pastRetention1, domain.SuspensionSourceBillingLapse, now.Add(-40*24*time.Hour))
		seedSuspendedRealm(t, ctx, rawPool, pastRetention2, domain.SuspensionSourceBillingLapse, now.Add(-35*24*time.Hour))
		seedSuspendedRealm(t, ctx, rawPool, withinRetention, domain.SuspensionSourceBillingLapse, now.Add(-5*24*time.Hour))
		seedSuspendedRealm(t, ctx, rawPool, operatorSourced, domain.SuspensionSourceOperator, now.Add(-40*24*time.Hour))
		seedSuspendedRealm(t, ctx, rawPool, wrongStatus, domain.SuspensionSourceBillingLapse, now.Add(-40*24*time.Hour))
		_, err := rawPool.Exec(ctx, `UPDATE tenant_realms SET status = 'active' WHERE tenant_id = $1`, wrongStatus)
		require.NoError(t, err)

		all, err := sysRepo.ListSuspendedPastRetention(ctx, 30, 10)
		require.NoError(t, err)
		var gotIDs []uuid.UUID
		for _, r := range all {
			gotIDs = append(gotIDs, r.TenantID)
		}
		assert.Contains(t, gotIDs, pastRetention1)
		assert.Contains(t, gotIDs, pastRetention2)
		assert.NotContains(t, gotIDs, withinRetention, "not yet past the retention window")
		assert.NotContains(t, gotIDs, operatorSourced, "operator suspensions must never be swept by RP-C3's billing-lapse offboard phase")
		assert.NotContains(t, gotIDs, wrongStatus, "must be status=suspended")

		limited, err := sysRepo.ListSuspendedPastRetention(ctx, 30, 1)
		require.NoError(t, err)
		require.Len(t, limited, 1)
		assert.Equal(t, pastRetention1, limited[0].TenantID, "ORDER BY disabled_at ASC — the oldest suspension comes first")
	})

	// A tombstoned tenant frees its realm name; the lookup must answer the
	// new owner, never the old one.
	t.Run("FindByDedicatedRealmName_ReusedNameReturnsNewOwner", func(t *testing.T) {
		t.Parallel()
		oldTenant, newTenant := uuid.New(), uuid.New()
		name := "tenant-" + oldTenant.String()[:8]
		require.NoError(t, repo.Upsert(withTenant(ctx, oldTenant), newDedicated(oldTenant, name, "kc-shard-1")))
		_, err := rawPool.Exec(ctx, `UPDATE tenant_realms SET deleted_at = now() WHERE tenant_id = $1`, oldTenant)
		require.NoError(t, err)
		require.NoError(t, repo.Upsert(withTenant(ctx, newTenant), newDedicated(newTenant, name, "kc-shard-1")))

		got, err := sysRepo.FindByDedicatedRealmName(ctx, name)
		require.NoError(t, err)
		assert.Equal(t, newTenant, got.TenantID)
	})

	t.Run("FindByDedicatedRealmName_ConnectivityFailure_WrapsAsDatabaseUnavailable", func(t *testing.T) {
		t.Parallel()
		closingPool, err := pgcommon.NewPool(ctx, pgcommon.Config{DSN: connStringForApp(t, rawPool)})
		require.NoError(t, err)
		closingPool.Close()

		_, err = pgadapter.NewTenantRealmRepository(closingPool).FindByDedicatedRealmName(ctx, "tenant-acme")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "database unavailable")
	})

	t.Run("CountsByShard_ConnectivityFailure_WrapsAsDatabaseUnavailable", func(t *testing.T) {
		t.Parallel()
		closingPool, err := pgcommon.NewPool(ctx, pgcommon.Config{DSN: connStringForApp(t, rawPool)})
		require.NoError(t, err)
		closingPool.Close()

		_, err = pgadapter.NewTenantRealmRepository(closingPool).CountsByShard(ctx)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "database unavailable")
	})

	t.Run("ListExpiredTrials_ConnectivityFailure_WrapsAsDatabaseUnavailable", func(t *testing.T) {
		t.Parallel()
		closingPool, err := pgcommon.NewPool(ctx, pgcommon.Config{DSN: connStringForApp(t, rawPool)})
		require.NoError(t, err)
		closingPool.Close()

		_, err = pgadapter.NewTenantRealmRepository(closingPool).ListExpiredTrials(ctx, 10)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "database unavailable")
	})

	t.Run("ListSuspendedPastRetention_ConnectivityFailure_WrapsAsDatabaseUnavailable", func(t *testing.T) {
		t.Parallel()
		closingPool, err := pgcommon.NewPool(ctx, pgcommon.Config{DSN: connStringForApp(t, rawPool)})
		require.NoError(t, err)
		closingPool.Close()

		_, err = pgadapter.NewTenantRealmRepository(closingPool).ListSuspendedPastRetention(ctx, 30, 10)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "database unavailable")
	})

	t.Run("ConnectivityFailure_WrapsAsDatabaseUnavailable", func(t *testing.T) {
		t.Parallel()
		closingPool, err := pgcommon.NewPool(ctx, pgcommon.Config{
			DSN:         connStringForApp(t, rawPool),
			GUCProvider: pgcommon.GUCSetFromContext,
		})
		require.NoError(t, err)
		closingPool.Close()

		closedRepo := pgadapter.NewTenantRealmRepository(closingPool)
		_, err = closedRepo.FindByTenantID(withTenant(ctx, uuid.New()), uuid.New())
		require.Error(t, err)
		assert.Contains(t, err.Error(), "database unavailable")
	})
}

func timePtr(t time.Time) *time.Time { return &t }

func seedExpiredTrial(t testing.TB, ctx context.Context, rawPool *dbseed.Pool, tenantID uuid.UUID, trialEndsAt time.Time) {
	t.Helper()
	_, err := rawPool.Exec(ctx, `
		INSERT INTO tenant_realms (tenant_id, realm_name, strategy, status, trial_ends_at)
		VALUES ($1, 'trial', 'shared', 'active', $2)`, tenantID, trialEndsAt)
	require.NoError(t, err)
}

// seedSuspendedRealm inserts a dedicated realm already in status=suspended
// with the given suspension_source and disabled_at, for
// ListSuspendedPastRetention's RP-C3 offboard-phase query (§8.8).
func seedSuspendedRealm(t testing.TB, ctx context.Context, rawPool *dbseed.Pool, tenantID uuid.UUID, source domain.SuspensionSource, disabledAt time.Time) {
	t.Helper()
	_, err := rawPool.Exec(ctx, `
		INSERT INTO tenant_realms (tenant_id, realm_name, strategy, keycloak_shard, status, suspension_source, disabled_at)
		VALUES ($1, $2, 'dedicated', 'shard-1', 'suspended', $3, $4)`,
		tenantID, "tenant-"+tenantID.String(), source, disabledAt)
	require.NoError(t, err)
}
