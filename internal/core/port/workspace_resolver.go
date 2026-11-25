package port

import "context"

// WorkspaceResolver reads which Keycloak realm a workspace slug resolves to
// for the browser: Org & Membership's PUB-1
// (GET /api/v1/public/tenants/resolve?identifier=<slug>), the lookup the web
// shell makes before every sign-in to /t/<slug>/. RP-3 and RP-4 wait for it
// to name the realm the users moved to before sending the welcome emails,
// so a link clicked at once never lands on the realm they left (LLD RP-D27).
type WorkspaceResolver interface {
	// ResolveWorkspaceRealm returns the realm PUB-1 resolves slug to, or ""
	// when PUB-1 finds no workspace for it.
	ResolveWorkspaceRealm(ctx context.Context, slug string) (string, error)
}
