package port

import (
	"context"
	"errors"
	"time"

	"github.com/google/uuid"
)

// ErrSourceUserRestored marks a MigrateUser error after which the user was
// put back in the source realm without credentials: the caller should send
// them an UPDATE_PASSWORD email.
var ErrSourceUserRestored = errors.New("migrate user: source user restored without credentials")

// ErrTargetUntouched marks a MigrateUser error after which the target realm
// holds nothing of this user (the call failed before its import, or the
// import failed and the source user was restored). A caller may then still
// tear down a target realm no earlier user reached.
var ErrTargetUntouched = errors.New("migrate user: target realm untouched")

// KeycloakAdmin is the sole seam onto Keycloak's Admin API (RP-INV-1) — no
// other package in this service, and no other service in the platform, may
// hold a Keycloak admin credential or call gocloak directly. Every method
// wraps gocloak, the admin-token cache, retry/backoff, and the client-side
// rate limiter (§9.4).
type KeycloakAdmin interface {
	// Ready verifies the admin credential can mint a token (used by
	// /readyz, §3.1).
	Ready(ctx context.Context) error

	// ── Realm lifecycle (§8.1-8.4, §8.7-8.9, §8.11-8.12) ─────────────────

	// CreateRealmFromTemplate clones the versioned realm template
	// (deploy/keycloak/realm-template.json, RP-3) into a new realm named
	// realmName on shard.
	CreateRealmFromTemplate(ctx context.Context, realmName, templateVersion string) error
	// RegisterOIDCClients registers the standard OIDC client set on realmName
	// from the template, returning the registered client IDs.
	RegisterOIDCClients(ctx context.Context, realmName, tenantSlug string) ([]string, error)
	DisableRealm(ctx context.Context, realmName string) error
	EnableRealm(ctx context.Context, realmName string) error
	// ExportRealm returns a full realm export (users, IdPs, clients,
	// credentials) for offboarding (RP-EVT-4) — export MUST succeed and be
	// durably stored before DeleteRealm is ever called.
	ExportRealm(ctx context.Context, realmName string) ([]byte, error)
	DeleteRealm(ctx context.Context, realmName string) error
	// DeleteRealmIfExists is the idempotent compensating-teardown primitive
	// for a partially-created dedicated realm (§9.3).
	DeleteRealmIfExists(ctx context.Context, realmName string) error
	// EnsureSharedRealm creates the shared trial realm from the template
	// when it is absent, then converges it: token settings, the tender-web
	// client (exact redirect URIs/origins, PKCE S256), the tenant_id
	// protocol mapper (RP-INV-2, the claim AuthZ Enrichment trusts for a
	// trial user, HLD §5.4) and an admin-only tenant_id user-profile
	// attribute. Idempotent; run at server startup (§12.2).
	EnsureSharedRealm(ctx context.Context, realmName string) error
	// ConvergeRealm brings an existing dedicated realm up to what this
	// service owns today: requires-mfa role, user profile, conditional-MFA
	// browser flow, token settings, login flags (password reset on),
	// themes, SMTP relay, tender-web's redirect
	// URIs and the public clients' mappers and scopes (HLD gap G-5).
	// Idempotent; run by the realm-converge reconciler job.
	ConvergeRealm(ctx context.Context, realmName string) error
	// EnsurePlatformRealm creates the operator platform realm when absent,
	// then converges it (CD-52 item 2): platform_operator realm role,
	// realm-wide OTP enforcement (browser flow conditional-OTP subflow set
	// to REQUIRED so all logins require a second factor regardless of role
	// assignment), and short sessions (5-min access tokens, 30-min idle,
	// 8-h max). AuthZ Enrichment reads OPERATOR_REALM_ISSUER and injects
	// x-tenant-roles: platform_operator for tokens that carry that role.
	// Idempotent; run at server startup when PLATFORM_REALM_NAME is set.
	EnsurePlatformRealm(ctx context.Context, realmName string) error

	// ── User lifecycle (§8.1-8.3, §8.6-8.7, §8.13) ───────────────────────

	// CreateTrialUser creates a user in the shared trial realm with the
	// tenant_id attribute stamped (RP-INV-2), email unverified, and
	// triggers the VERIFY_EMAIL required action. Returns the Keycloak
	// user ID (== the future JWT sub).
	CreateTrialUser(ctx context.Context, req CreateUserRequest) (uuid.UUID, error)
	// CreateInvitedUser creates a user in realmName with requiredActions
	// applied verbatim (RP-5, F5 — this service never re-derives them).
	CreateInvitedUser(ctx context.Context, realmName string, req CreateUserRequest) (uuid.UUID, error)
	// SendActionsEmail sends Keycloak's execute-actions email to userID in
	// realmName (RP-5 invitations): one single-use link, valid for
	// lifespan, that runs actions and then offers link as the way back to
	// the app (nil = Keycloak's own "account updated" page).
	SendActionsEmail(ctx context.Context, realmName string, userID uuid.UUID, actions []string, lifespan time.Duration, link *ActionLink) error
	// FindUserByEmail looks up a user by exact email match within
	// realmName — used by callers of CreateTrialUser/CreateInvitedUser to
	// disambiguate a lost-response retry of their OWN request (the
	// original create succeeded but its response never reached the
	// caller) from a genuine email conflict on the retry's 409 (§9.2).
	// Returns a distinguishable ErrKeycloakUserNotFound, never a bare nil
	// result, when no user with that email exists in realmName.
	FindUserByEmail(ctx context.Context, realmName, email string) (*ExistingUser, error)
	// MigrateUser moves a user between realms preserving sub, email,
	// name, attributes and required actions. Credentials cannot move (the
	// Admin API never returns secrets; WebAuthn is bound to the source
	// realm), so the user gets UPDATE_PASSWORD, plus CONFIGURE_TOTP /
	// webauthn-register when they had those factors (HLD gap G-2);
	// webauthnReenrollRequired reports the passkey case. A failed import
	// restores the source user, so a failed conversion loses nobody; that
	// error then matches ErrSourceUserRestored (the user has no password).
	// The user's sessions in sourceRealm are ended before the delete.
	MigrateUser(ctx context.Context, sourceRealm, targetRealm string, keycloakUserID uuid.UUID) (webauthnReenrollRequired bool, err error)
	// ListUsersByTenant returns the Keycloak user IDs of every user in
	// realmName carrying the given tenant_id attribute (§8.3 conversion —
	// enumerates the trial users to migrate).
	ListUsersByTenant(ctx context.Context, realmName string, tenantID uuid.UUID) ([]uuid.UUID, error)
	// DisableUsersInRealm disables every user carrying the given tenant_id
	// attribute within realmName — used for shared-trial suspend/expiry
	// (never disables the realm itself, RP-INV-2/§8.12).
	DisableUsersInRealm(ctx context.Context, realmName string, tenantID uuid.UUID) error
	EnableUsersInRealm(ctx context.Context, realmName string, tenantID uuid.UUID) error
	// HardDeleteUsersInRealm hard-deletes every user carrying tenant_id
	// (RP-C2 PII scrub, §15.2).
	HardDeleteUsersInRealm(ctx context.Context, realmName string, tenantID uuid.UUID) error
	// DeleteUser is idempotent — deleting an absent user succeeds (RP-15).
	DeleteUser(ctx context.Context, realmName string, keycloakUserID uuid.UUID) error
	// RevokeUserSessions logs out and invalidates every active session and
	// token for keycloakUserID (RP-16). Idempotent.
	RevokeUserSessions(ctx context.Context, realmName string, keycloakUserID uuid.UUID) error

	// ── MFA (§8.6) ────────────────────────────────────────────────────────

	// AssignRequiresMFA assigns the requires-mfa realm role to userID,
	// idempotent (assign-if-absent).
	AssignRequiresMFA(ctx context.Context, realmName string, userID uuid.UUID) error
	// RevokeRequiresMFA revokes the requires-mfa realm role, idempotent
	// (revoke-if-present).
	RevokeRequiresMFA(ctx context.Context, realmName string, userID uuid.UUID) error
	// HasRequiresMFA reports whether userID currently holds the role.
	HasRequiresMFA(ctx context.Context, realmName string, userID uuid.UUID) (bool, error)
	// ResetMFA deletes every OTP/WebAuthn credential for userID and, if
	// requiresMFA, re-adds the CONFIGURE_TOTP required action (RP-9).
	// Idempotent — no enrolled credentials is a no-op success.
	ResetMFA(ctx context.Context, realmName string, userID uuid.UUID, requiresMFA bool) error

	// ── IdP / federation (§8.5, RP-INV-4) ────────────────────────────────

	CreateOrUpdateIdp(ctx context.Context, realmName string, idp IdpKeycloakConfig) error
	DeleteIdp(ctx context.Context, realmName, alias string) error

	// ── Realm config (§8.10, RP-INV-6) ───────────────────────────────────

	ApplyRealmConfig(ctx context.Context, realmName, settingKey string, desiredValue any) error

	// ── Service-account clients (§2.5, RP-17) ────────────────────────────

	// CreateServiceAccountClient idempotently mints a confidential,
	// service-account-enabled client (clientID) in realmName, authenticated
	// via Keycloak's client-jwt (private_key_jwt) authenticator against the
	// JWKS at jwksURL (EXT-6 — corrected from plain client-secret auth,
	// which has no rotation-overlap mechanism, verified empirically) —
	// returning the Keycloak service-account user's sub (the RP-supplied
	// `principal_sub` for TS-4). Resume-if-exists, mirroring
	// CreateRealmFromTemplate's idempotent-create pattern — a repeat call
	// against an already-minted client returns its existing sub rather than
	// erroring, and (re-)applies the client-jwt/JWKS auth config either way
	// so a resumed client whose config had drifted is corrected, not just
	// silently left alone. created reports whether this call minted a brand
	// new client (true) or resumed one that already existed (false) — the
	// caller uses this to decide whether a later failure may safely delete
	// the client as an orphan (a resumed client predates this call and may
	// already be in active use elsewhere, so it is never deleted on that
	// signal alone).
	CreateServiceAccountClient(ctx context.Context, realmName, clientID, jwksURL string) (sub uuid.UUID, created bool, err error)
	// ClearServiceAccountKeysCache evicts Keycloak's cached JWKS keys for
	// every client-jwt client in realmName (EXT-6, RP-17) — Keycloak does
	// not self-refresh a jwks.url client's keys, verified empirically: a
	// newly-added key is not recognized, and a removed key keeps
	// authenticating, until this is called. Used after every
	// mint/rotate/revoke of a platform-automation credential; realm-scoped,
	// not client-scoped (a shared trial realm's refresh affects every
	// tenant's automation client sharing that realm — harmless, just extra
	// re-fetches).
	ClearServiceAccountKeysCache(ctx context.Context, realmName string) error
	// DeleteServiceAccountClientIfExists deletes clientID's client in
	// realmName — compensating cleanup for a partial mint failure (§9.3,
	// scoped to just the client rather than the whole realm) and for the
	// stale trial-realm client RP-3 conversion leaves behind once the
	// principal has moved to a fresh client in the dedicated realm.
	// Idempotent, mirroring DeleteRealmIfExists — deleting an absent client
	// succeeds.
	DeleteServiceAccountClientIfExists(ctx context.Context, realmName, clientID string) error

	// ── Group management (RP-18..RP-22, hand-off) ────────────────────────
	// All group operations are flat-only (Decision 3: top-level groups only).
	// RP-INV-1: these are the ONLY methods in the platform that may mutate
	// Keycloak groups — no other service or package may call gocloak directly.

	// CreateGroup creates a top-level group named name in realmName and
	// returns the new group's Keycloak UUID. Returns ErrGroupAlreadyExists
	// when a group with that name already exists in the realm (detected via
	// Keycloak's own 409 — the atomic duplicate-rejection gate, hand-off §V1.4).
	CreateGroup(ctx context.Context, realmName, name, displayName string) (groupID string, err error)

	// GetGroupByName looks up a single top-level group by exact name match in
	// realmName. Returns ErrGroupNotFound when no group matches, or
	// ErrAmbiguousGroup when multiple nested groups share the name (should not
	// happen under flat-only scope but detected defensively for RP-23).
	GetGroupByName(ctx context.Context, realmName, name string) (*GroupRecord, error)

	// DeleteGroup removes the group identified by groupID from realmName.
	// Idempotent: deleting an absent group succeeds (treats Keycloak 404 as
	// success, same contract as DeleteRealmIfExists).
	DeleteGroup(ctx context.Context, realmName, groupID string) error

	// IsUserInGroup reports whether keycloakUserID is currently a member of
	// groupID in realmName. Used by RP-21 to detect ALREADY_MEMBER before
	// calling AddGroupMember.
	IsUserInGroup(ctx context.Context, realmName, groupID string, keycloakUserID uuid.UUID) (bool, error)

	// AddGroupMember adds keycloakUserID to groupID in realmName (RP-21).
	AddGroupMember(ctx context.Context, realmName, groupID string, keycloakUserID uuid.UUID) error

	// RemoveGroupMember removes keycloakUserID from groupID in realmName
	// (RP-22). Idempotent: removing an absent member succeeds.
	RemoveGroupMember(ctx context.Context, realmName, groupID string, keycloakUserID uuid.UUID) error
}

// GroupRecord is the Keycloak-side shape of a group returned by
// GetGroupByName. The ID is Keycloak's own UUID (stable, rename-safe).
type GroupRecord struct {
	ID   string // Keycloak group UUID
	Name string
}

// CreateUserRequest is the Keycloak-facing shape for creating a trial or
// invited user (§8.1, §8.2.2).
type CreateUserRequest struct {
	Email              string
	FullName           string
	TenantID           uuid.UUID
	HashedPasswordSeed string   // optional — trial/direct-paid admin only
	RequiredActions    []string // applied verbatim (F5)
	EmailVerified      bool
	// Link, when set, is the verification email's way back to the app
	// (CreateTrialUser only). nil keeps Keycloak's bare "email verified" page.
	Link *ActionLink
}

// ActionLink is where a Keycloak action email lands once the user has
// finished: Keycloak offers RedirectURI as a "back to application" link.
// RedirectURI must match one of ClientID's registered redirect URIs.
type ActionLink struct {
	ClientID    string
	RedirectURI string
}

// ExistingUser is FindUserByEmail's result — the minimal shape a caller
// needs to decide whether a create-user 409 is its own lost-response retry
// (TenantID matches the retried request) or a genuine conflict (§9.2).
// TenantID is the Go zero-value (uuid.Nil) if the Keycloak user carries no
// tenant_id attribute at all (a legacy/manually-created user) — that never
// matches a real request's TenantID, so it's correctly treated as a
// genuine conflict rather than a false idempotent-success.
type ExistingUser struct {
	ID       uuid.UUID
	TenantID uuid.UUID
}

// IdpKeycloakConfig is the Keycloak-facing shape for creating/updating an
// IdP (§8.5). Secret is passed through transiently — never persisted here.
type IdpKeycloakConfig struct {
	Alias       string
	Protocol    string // saml|oidc
	DisplayName string
	Enabled     bool
	Config      map[string]any // non-secret protocol params
	Secret      string         // brokered-client secret / SP signing key material
}
