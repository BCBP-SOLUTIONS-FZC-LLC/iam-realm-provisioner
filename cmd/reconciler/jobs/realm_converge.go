package jobs

import (
	"context"

	"github.com/google/uuid"
)

// RealmConverge brings every live dedicated realm up to what this service
// owns today (HLD v1.59 gap G-5, "converge existing realms (shared and
// dedicated)"): the conditional-MFA browser flow, login flags (password
// reset on), themes, SMTP relay, tender-web's
// redirect URIs and the public clients' mappers and scopes. The shared
// trial realm is converged by every server pod at startup instead
// (EnsureSharedRealm). Without this job a dedicated realm keeps whatever
// was true when it was created: no SMTP if it predates the SES relay, the
// old host if WEB_APP_BASE_URL changed.
//
// Every realm is visited, in tenant_id order, BatchLimit rows per page. A
// realm that fails is counted, logged and retried on the next run; it never
// stops the sweep. Keycloak's own rate limiter paces the calls.
func RealmConverge(ctx context.Context, jctx *Context) (Result, error) {
	var res Result
	after := uuid.Nil
	for {
		rows, err := jctx.TenantRealms.ListLiveDedicatedRealms(ctx, after, jctx.BatchLimit)
		if err != nil {
			return res, err
		}
		for _, row := range rows {
			if err := ctx.Err(); err != nil {
				return res, err
			}
			res.Attempted++
			if err := jctx.Keycloak.ConvergeRealm(ctx, row.RealmName); err != nil {
				res.Failed++
				jctx.Logger.WarnContext(ctx, "realm-converge: converge failed, retried next run", "tenant_id", row.TenantID, "realm", row.RealmName, "error", err.Error())
				continue
			}
			res.Succeeded++
		}
		if len(rows) < jctx.BatchLimit || len(rows) == 0 {
			break
		}
		after = rows[len(rows)-1].TenantID
	}
	jctx.Logger.InfoContext(ctx, "realm-converge complete", "attempted", res.Attempted, "succeeded", res.Succeeded, "failed", res.Failed)
	return res, nil
}
