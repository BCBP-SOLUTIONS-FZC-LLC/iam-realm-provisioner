package jobs

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/iam-realm-provisioner/internal/core/domain"
)

func dedicatedRows(n int) []*domain.TenantRealm {
	rows := make([]*domain.TenantRealm, n)
	for i := range rows {
		rows[i] = &domain.TenantRealm{TenantID: uuid.New(), RealmName: fmt.Sprintf("tenant-%d", i), Strategy: domain.RealmStrategyDedicated}
	}
	return rows
}

// Every live dedicated realm is converged, page by page (keyset on
// tenant_id); one failing realm is counted and never stops the sweep.
func TestRealmConverge_PagesThroughEveryRealm(t *testing.T) {
	jctx, kc, realms, _, _, _ := newTestContext()
	jctx.BatchLimit = 2
	rows := dedicatedRows(5)
	var afters []uuid.UUID
	realms.ListLiveDedicatedRealmsFn = func(ctx context.Context, after uuid.UUID, limit int) ([]*domain.TenantRealm, error) {
		assert.Equal(t, 2, limit)
		afters = append(afters, after)
		start := 0
		for i, r := range rows {
			if r.TenantID == after {
				start = i + 1
			}
		}
		return rows[start:min(start+limit, len(rows))], nil
	}
	var converged []string
	kc.ConvergeRealmFn = func(ctx context.Context, realm string) error {
		converged = append(converged, realm)
		if realm == "tenant-1" {
			return errors.New("keycloak down")
		}
		return nil
	}

	res, err := RealmConverge(context.Background(), jctx)
	require.NoError(t, err)
	assert.Equal(t, []string{"tenant-0", "tenant-1", "tenant-2", "tenant-3", "tenant-4"}, converged)
	assert.Equal(t, []uuid.UUID{uuid.Nil, rows[1].TenantID, rows[3].TenantID}, afters)
	assert.Equal(t, Result{Attempted: 5, Succeeded: 4, Failed: 1}, res)
}

// An exact multiple of the page size ends on an empty page.
func TestRealmConverge_ExactPages(t *testing.T) {
	jctx, kc, realms, _, _, _ := newTestContext()
	jctx.BatchLimit = 2
	rows := dedicatedRows(2)
	calls := 0
	realms.ListLiveDedicatedRealmsFn = func(ctx context.Context, after uuid.UUID, limit int) ([]*domain.TenantRealm, error) {
		calls++
		if after == uuid.Nil {
			return rows, nil
		}
		return nil, nil
	}
	kc.ConvergeRealmFn = func(ctx context.Context, realm string) error { return nil }
	res, err := RealmConverge(context.Background(), jctx)
	require.NoError(t, err)
	assert.Equal(t, 2, calls)
	assert.Equal(t, 2, res.Succeeded)
}

func TestRealmConverge_ListError(t *testing.T) {
	jctx, _, realms, _, _, _ := newTestContext()
	realms.ListLiveDedicatedRealmsFn = func(ctx context.Context, after uuid.UUID, limit int) ([]*domain.TenantRealm, error) {
		return nil, errors.New("db down")
	}
	_, err := RealmConverge(context.Background(), jctx)
	require.Error(t, err)
}

// A cancelled run (RECONCILER_TIMEOUT) stops between realms.
func TestRealmConverge_StopsOnCancel(t *testing.T) {
	jctx, kc, realms, _, _, _ := newTestContext()
	ctx, cancel := context.WithCancel(context.Background())
	realms.ListLiveDedicatedRealmsFn = func(ctx context.Context, after uuid.UUID, limit int) ([]*domain.TenantRealm, error) {
		return dedicatedRows(3), nil
	}
	kc.ConvergeRealmFn = func(ctx context.Context, realm string) error { cancel(); return nil }
	res, err := RealmConverge(ctx, jctx)
	require.ErrorIs(t, err, context.Canceled)
	assert.Equal(t, 1, res.Attempted)
}
