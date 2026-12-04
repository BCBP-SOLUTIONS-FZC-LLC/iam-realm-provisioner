package jobs

import (
	"context"
	"errors"

	"github.com/google/uuid"
)

// MfaRoleBackfill gives every user who needs requires-mfa the role, for the
// owners and admins created before RP-1/RP-2 assigned it themselves (A4,
// LLD rev 1.58, RP-D33). Until then the role came only from O&M's
// TenantRoleGranted, so an owner whose event was late, lost or dead-lettered
// has no role and is admitted without MFA.
//
// It is a reconcile against O&M's truth, not a guess about who the owner is
// (this service holds no per-user table): for every live realm (shared and
// dedicated, tenant_id order, BatchLimit rows per page) it lists the
// tenant's Keycloak users, asks O&M's I-8 whether each holds an
// MFA-requiring role or department level, and assigns requires-mfa to those
// who do and lack it. Additive only: it never revokes, so it cannot undo a
// grant the event path made. Idempotent and safe to re-run.
//
// On demand, not scheduled (Helm has no CronJob for it): run it once per
// environment after the A4 deploy, first with MFA_BACKFILL_DRY_RUN=true to
// see what it would assign. A tenant or user that fails is counted, logged
// and retried by the next run; nothing stops the sweep.
//
// Result counts users: Attempted = users checked, Succeeded = role assigned
// now (or, in a dry run, that would be), Skipped = no MFA requirement or
// already holds the role, Failed = could not be decided or assigned.
func MfaRoleBackfill(ctx context.Context, jctx *Context) (Result, error) {
	var res Result
	if jctx.OrgMembership == nil {
		return res, errors.New("mfa-role-backfill: Org & Membership client is not configured (ORG_MEMBERSHIP_BASE_URL)")
	}
	after := uuid.Nil
	for {
		rows, err := jctx.TenantRealms.ListLiveRealms(ctx, after, jctx.BatchLimit)
		if err != nil {
			return res, err
		}
		for _, row := range rows {
			if err := ctx.Err(); err != nil {
				return res, err
			}
			users, err := jctx.Keycloak.ListUsersByTenant(ctx, row.RealmName, row.TenantID)
			if err != nil {
				res.Failed++
				jctx.Logger.WarnContext(ctx, "mfa-role-backfill: list users failed, retried next run", "tenant_id", row.TenantID, "realm", row.RealmName, "error", err.Error())
				continue
			}
			for _, userID := range users {
				if err := ctx.Err(); err != nil {
					return res, err
				}
				res.Attempted++
				outcome, err := backfillUser(ctx, jctx, row.RealmName, row.TenantID, userID)
				switch {
				case err != nil:
					res.Failed++
					jctx.Logger.WarnContext(ctx, "mfa-role-backfill: user failed, retried next run", "tenant_id", row.TenantID, "realm", row.RealmName, "user_id", userID, "error", err.Error())
				case outcome:
					res.Succeeded++
					jctx.Logger.InfoContext(ctx, "mfa-role-backfill: requires-mfa assigned", "tenant_id", row.TenantID, "realm", row.RealmName, "user_id", userID, "dry_run", jctx.DryRun)
				default:
					res.Skipped++
				}
			}
		}
		if len(rows) < jctx.BatchLimit || len(rows) == 0 {
			break
		}
		after = rows[len(rows)-1].TenantID
	}
	jctx.Logger.InfoContext(ctx, "mfa-role-backfill complete", "users_checked", res.Attempted, "assigned", res.Succeeded, "skipped", res.Skipped, "failed", res.Failed, "dry_run", jctx.DryRun)
	return res, nil
}

// backfillUser reports whether userID needed, and (outside a dry run) was
// given, requires-mfa.
func backfillUser(ctx context.Context, jctx *Context, realm string, tenantID, userID uuid.UUID) (assigned bool, err error) {
	needs, err := jctx.OrgMembership.HasResidualMFARequirement(ctx, tenantID, userID)
	if err != nil || !needs {
		return false, err
	}
	has, err := jctx.Keycloak.HasRequiresMFA(ctx, realm, userID)
	if err != nil || has {
		return false, err
	}
	if jctx.DryRun {
		return true, nil
	}
	if err := jctx.Keycloak.AssignRequiresMFA(ctx, realm, userID); err != nil {
		return false, err
	}
	return true, nil
}
