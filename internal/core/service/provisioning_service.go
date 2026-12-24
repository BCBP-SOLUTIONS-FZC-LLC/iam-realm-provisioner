// Package service implements the business logic behind the RP-1..RP-17
// endpoints and the reconciler jobs — domain + port only, no adapter/Gin/
// pgx/gocloak/AWS import (§3.2/§3.4).
package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/iam-realm-provisioner/internal/adapter/outbound/metrics"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/iam-realm-provisioner/internal/core/domain"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/iam-realm-provisioner/internal/core/port"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/iam-realm-provisioner/pkg/requestctx"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/platform-gincommon/v2/pkg/gincommon"
)

// callerActor returns the caller's UUID string for use in event and audit
// records. iam-system (uuid.Nil) maps to SystemActorID; any other non-nil
// UUID (e.g. commercial-system → CommercialActorID) is returned as-is.
func callerActor(ctx context.Context) string {
	if rc, ok := requestctx.FromContext(ctx); ok && rc.UserID != uuid.Nil {
		return rc.UserID.String()
	}
	return domain.SystemActorID
}

// nowPtr returns a pointer to the current UTC time — a small helper since
// domain.TenantRealm's timestamp fields are *time.Time.
func nowPtr() *time.Time {
	t := time.Now().UTC()
	return &t
}

// outcome maps an operation's error to the frozen `result` label value used
// by every result-labeled instrument in §11.2.
func outcome(err error) string {
	if err != nil {
		return "failure"
	}
	return "success"
}

// ProvisioningService implements RP-1/RP-2/RP-3/RP-4 (§8.1-8.4).
type ProvisioningService struct {
	realms       port.TenantRealmRepository
	idempotency  port.IdempotencyStore
	keycloak     port.KeycloakAdmin
	tokenService port.TokenServiceClient
	tx           port.TxRunner
	auditEntries port.PendingAuditEntryRepository
	log          port.SlogStyleLogger
	sharedRealm  string
	shardIDs     []string

	// convertTimeout bounds one detached RP-3 conversion (Convert) or RP-4
	// revert (RevertConversion).
	convertTimeout time.Duration
	// inflight tracks detached work (conversions, post-commit emails) so
	// shutdown can wait for it (Drain) before the pools close. Started only
	// through track, which refuses once Drain has begun: a WaitGroup must
	// not be Added to at zero while Wait runs.
	inflight sync.WaitGroup
	trackMu  sync.Mutex
	draining bool
	// drained is closed when Drain begins (made lazily by drainSignal), so
	// a welcome-email wait stops at shutdown and sends at once.
	drained chan struct{}

	// workspaces is O&M's PUB-1, which RP-3/RP-4 wait on before the welcome
	// emails (WithWorkspaceResolver, RP-D27). nil sends them at once.
	workspaces port.WorkspaceResolver
	switchWait time.Duration
	switchPoll time.Duration

	// webBaseURL and webClientID build the link at the end of the verify and
	// invitation emails (WithWebEntry). Empty webBaseURL = no link.
	webBaseURL  string
	webClientID string

	// issuerBaseURL is Keycloak's public base URL, the prefix of every
	// realm's token issuer (WithIssuerBaseURL).
	issuerBaseURL string

	// realmOwners checks, cross-tenant, that RP-3's tenant-<slug> is not
	// another tenant's realm (WithRealmOwners). nil skips the check.
	realmOwners port.DedicatedRealmOwners

	// shardLoads gives the cross-tenant per-shard realm counts RP-2/RP-3
	// place a new dedicated realm by (WithShardLoads). nil fails placement.
	shardLoads port.ShardLoads

	// orgMembership is the I-23 client used to register the automation
	// principal sub after every mintPlatformAutomation (Option A, §6.2.3.10).
	// nil = skip registration (safe default; set via WithOrgMembership).
	orgMembership port.OrgMembershipClient
}

// InvitationLifespan is how long an RP-5 invitation link stays valid: the
// 7-day expiry O&M stores on the pending invitation (HLD §8.2.2 step 4).
const InvitationLifespan = 7 * 24 * time.Hour

// DefaultConvertTimeout bounds a detached RP-3 conversion or RP-4 revert. The LLD budget is
// p95 ≤ 8s + ~0.3s per migrated user (§11.1), so 10 minutes covers ~2,000
// trial users. It must stay below the idempotency ledger's in_progress
// lease (postgres.DefaultInProgressLease, 15m), or a still-running
// conversion could be reclaimed and run twice.
const DefaultConvertTimeout = 10 * time.Minute

// NewProvisioningService wires ProvisioningService's dependencies.
// auditEntries receives RP-1/RP-2's TermsAccepted entry, in the same
// transaction as tenant_realms (§10.6).
func NewProvisioningService(
	realms port.TenantRealmRepository,
	idempotency port.IdempotencyStore,
	keycloak port.KeycloakAdmin,
	tokenService port.TokenServiceClient,
	tx port.TxRunner,
	auditEntries port.PendingAuditEntryRepository,
	sharedRealm string,
	shardIDs []string,
) *ProvisioningService {
	if sharedRealm == "" {
		sharedRealm = "trial"
	}
	if len(shardIDs) == 0 {
		shardIDs = []string{"kc-shard-1"}
	}
	return &ProvisioningService{
		realms: realms, idempotency: idempotency, keycloak: keycloak, tokenService: tokenService,
		tx: tx, auditEntries: auditEntries, sharedRealm: sharedRealm, shardIDs: shardIDs, convertTimeout: DefaultConvertTimeout,
	}
}

// WithConvertTimeout overrides the detached RP-3 conversion / RP-4 revert
// budget (CONVERT_TIMEOUT) and returns s. Non-positive values are ignored.
func (s *ProvisioningService) WithConvertTimeout(d time.Duration) *ProvisioningService {
	if d > 0 {
		s.convertTimeout = d
	}
	return s
}

// WithRealmOwners sets the cross-tenant realm-name lookup RP-3 consults
// before creating or resuming into tenant-<slug> (RP-D20) and returns s.
func (s *ProvisioningService) WithRealmOwners(o port.DedicatedRealmOwners) *ProvisioningService {
	s.realmOwners = o
	return s
}

// WithShardLoads sets the cross-tenant per-shard realm counts that shard
// placement reads (§9.5) and returns s. It must be backed by the BYPASSRLS
// sysPool.
func (s *ProvisioningService) WithShardLoads(l port.ShardLoads) *ProvisioningService {
	s.shardLoads = l
	return s
}

// WithOrgMembership sets the Org & Membership client used to register the
// automation principal sub after every mintPlatformAutomation (I-23, Option A,
// §6.2.3.10). Registration is best-effort/fail-open — a nil client skips it.
func (s *ProvisioningService) WithOrgMembership(c port.OrgMembershipClient) *ProvisioningService {
	s.orgMembership = c
	return s
}

// Drain waits for detached conversions and reverts to finish, or for ctx to be done.
// Called at shutdown before the pools close; a conversion cut off by the
// shutdown budget leaves its key in_progress until the ledger lease expires,
// after which a retry resumes it (every step is a Keycloak-effect-first
// reconcile).
func (s *ProvisioningService) Drain(ctx context.Context) error {
	s.trackMu.Lock()
	if !s.draining {
		s.draining = true
		if s.drained != nil {
			close(s.drained)
		}
	}
	s.trackMu.Unlock()
	done := make(chan struct{})
	go func() { s.inflight.Wait(); close(done) }()
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// WithWebEntry sets the web app's base URL (e.g. https://app.bcbpsolutions.com)
// and its OIDC client (tender-web), so the verify and invitation emails end
// on the tenant's workspace URL <baseURL>/t/<slug>/ (HLD §8.2.7: the emailed
// link carries the workspace). Returns s for chaining.
func (s *ProvisioningService) WithWebEntry(baseURL, clientID string) *ProvisioningService {
	s.webBaseURL, s.webClientID = strings.TrimRight(baseURL, "/"), clientID
	return s
}

// WithIssuerBaseURL sets Keycloak's public base URL (KEYCLOAK_PUBLIC_URL,
// not the in-cluster admin URL) and returns s. Every shard sits behind this
// one hostname (HLD §14.5).
func (s *ProvisioningService) WithIssuerBaseURL(baseURL string) *ProvisioningService {
	s.issuerBaseURL = strings.TrimRight(baseURL, "/")
	return s
}

// issuerFor is the "iss" claim of tokens issued by realm, or "" when no base
// URL is configured, which the event schema rejects.
func (s *ProvisioningService) issuerFor(realm string) string {
	if s.issuerBaseURL == "" {
		return ""
	}
	return s.issuerBaseURL + "/realms/" + url.PathEscape(realm)
}

// workspaceLink is the email link for slug, or nil when the web entry is not
// configured or the slug is unknown (Keycloak then shows its own page).
func (s *ProvisioningService) workspaceLink(slug string) *port.ActionLink {
	if s.webBaseURL == "" || s.webClientID == "" || slug == "" {
		return nil
	}
	return &port.ActionLink{ClientID: s.webClientID, RedirectURI: s.webBaseURL + "/t/" + url.PathEscape(slug) + "/"}
}

// DefaultRealmSwitchWait bounds how long RP-3/RP-4's welcome emails wait for
// PUB-1 to name the new realm, and DefaultRealmSwitchPoll is how often it is
// asked. O&M usually switches within seconds of the commit; past the wait
// the emails go anyway (the link stays valid for days).
const (
	DefaultRealmSwitchWait = 5 * time.Minute
	DefaultRealmSwitchPoll = 2 * time.Second
)

// WithWorkspaceResolver makes RP-3 and RP-4 send their welcome emails only
// once Org & Membership's PUB-1 resolves the workspace slug to the realm the
// users were moved to (RP-D27): the emailed link ends on /t/<slug>/, which
// the web shell resolves through PUB-1, so a link clicked before O&M has
// projected the move (TenantRealmReady for RP-3, TrialReactivated for RP-4)
// would otherwise open the realm the user just left. wait and poll <= 0 take the defaults. Returns s for
// chaining.
func (s *ProvisioningService) WithWorkspaceResolver(r port.WorkspaceResolver, wait, poll time.Duration) *ProvisioningService {
	if wait <= 0 {
		wait = DefaultRealmSwitchWait
	}
	if poll <= 0 {
		poll = DefaultRealmSwitchPoll
	}
	s.workspaces, s.switchWait, s.switchPoll = r, wait, poll
	return s
}

// drainSignal returns a channel closed once Drain has begun.
func (s *ProvisioningService) drainSignal() <-chan struct{} {
	s.trackMu.Lock()
	defer s.trackMu.Unlock()
	if s.drained == nil {
		s.drained = make(chan struct{})
		if s.draining {
			close(s.drained)
		}
	}
	return s.drained
}

// awaitWorkspaceRealm returns once PUB-1 resolves slug to realm, once
// switchWait is spent, or once shutdown begins, whichever is first. The
// caller sends the emails in every case: the wait only keeps a link clicked
// at once from reaching the old realm, and an email sent late beats none.
func (s *ProvisioningService) awaitWorkspaceRealm(ctx context.Context, op, realm string, tenantID uuid.UUID, slug string) {
	if s.workspaces == nil || slug == "" {
		return
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), s.switchWait)
	defer cancel()
	drained := s.drainSignal()
	tick := time.NewTicker(s.switchPoll)
	defer tick.Stop()
	for {
		got, err := s.workspaces.ResolveWorkspaceRealm(ctx, slug)
		if err == nil && got == realm {
			return
		}
		select {
		case <-tick.C:
		case <-drained:
			s.log.InfoContext(ctx, op+": shutting down, sending the welcome emails without waiting for PUB-1", "tenant_id", tenantID, "realm", realm)
			return
		case <-ctx.Done():
			fields := []any{"tenant_id", tenantID, "realm", realm, "pub1_realm", got, "wait", s.switchWait.String()}
			if err != nil {
				fields = append(fields, "error", err.Error())
			}
			s.log.WarnContext(ctx, op+": PUB-1 still does not name the new realm, sending the welcome emails anyway", fields...)
			return
		}
	}
}

// MigratedUserLifespan is how long the welcome link emailed to a user moved
// between realms stays valid (same as an invitation: they cannot sign in
// without it, or "Forgot password").
const MigratedUserLifespan = InvitationLifespan

// migratedUserEmailTimeout bounds the post-commit welcome-email loop.
const migratedUserEmailTimeout = 2 * time.Minute

// emailMigratedUsers sends every user of tenantID in realm the "finish
// setting up your workspace" email after RP-3 or RP-4 moved them there
// (HLD §8.10.2 Conversion UX, gap G-2): their password could not move, so
// the link sets a new one (UPDATE_PASSWORD), then Keycloak runs the user's
// other required actions (CONFIGURE_TOTP / webauthn-register). It lists
// the realm rather than the users this attempt moved, so users moved by an
// earlier attempt that failed before committing are emailed too.
// Best-effort and after the commit: a failure is logged (the user can still
// use "Forgot password"), never fails the operation.
func (s *ProvisioningService) emailMigratedUsers(ctx context.Context, op, realm string, tenantID uuid.UUID, slug string) {
	// Detached from the caller's deadline (RP-3/RP-4's detached budget is
	// canceled as soon as they return): the commit has landed, so the emails
	// are owed regardless.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), migratedUserEmailTimeout)
	defer cancel()
	users, err := s.keycloak.ListUsersByTenant(ctx, realm, tenantID)
	if err != nil {
		s.log.WarnContext(ctx, op+": list migrated users for the welcome email failed (non-fatal)", "tenant_id", tenantID, "realm", realm, "error", err.Error())
		return
	}
	failed := 0
	for _, uid := range users {
		if err := s.keycloak.SendActionsEmail(ctx, realm, uid, []string{"UPDATE_PASSWORD"}, MigratedUserLifespan, s.workspaceLink(slug)); err != nil {
			failed++
			s.log.WarnContext(ctx, op+": welcome email failed (non-fatal, the user can use Forgot password)", "tenant_id", tenantID, "realm", realm, "keycloak_user_id", uid, "error", err.Error())
		}
	}
	s.log.InfoContext(ctx, op+": welcome emails sent", "tenant_id", tenantID, "realm", realm, "users", len(users), "failed", failed)
}

// emailMigratedUsersAsync runs emailMigratedUsers in the background, after
// the operation's result is recorded, so neither the response nor the
// idempotency ledger waits on SMTP (an RP-3/RP-4 run of a large tenant
// would otherwise hold its key in_progress, and its caller's retries at
// 409, long after committing).
// Tracked by inflight, so Drain waits for it at shutdown.
//
// awaitRealm first waits for PUB-1 to name realm (awaitWorkspaceRealm).
//
// Once shutdown has begun the emails are sent in the caller instead, with
// no wait (the pod is going away; a goroutine would be cut off unseen).
func (s *ProvisioningService) emailMigratedUsersAsync(ctx context.Context, op, realm string, tenantID uuid.UUID, slug string, awaitRealm bool) {
	if !s.track() {
		s.emailMigratedUsers(ctx, op, realm, tenantID, slug)
		return
	}
	go func() {
		defer s.inflight.Done()
		if awaitRealm {
			s.awaitWorkspaceRealm(ctx, op, realm, tenantID, slug)
		}
		s.emailMigratedUsers(ctx, op, realm, tenantID, slug)
	}()
}

// track adds one to inflight unless Drain has begun, and reports whether
// it did. The caller then owns one inflight.Done.
func (s *ProvisioningService) track() bool {
	s.trackMu.Lock()
	defer s.trackMu.Unlock()
	if s.draining {
		return false
	}
	s.inflight.Add(1)
	return true
}

// emailRestoredUser tells a user whom a failed MigrateUser restored to
// realm (without their password — the delete took it) to set a new one.
// Best-effort; any other MigrateUser error left the user untouched.
func (s *ProvisioningService) emailRestoredUser(ctx context.Context, op, realm string, uid uuid.UUID, slug string, migrateErr error) {
	if !errors.Is(migrateErr, port.ErrSourceUserRestored) {
		return
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), migratedUserEmailTimeout)
	defer cancel()
	if err := s.keycloak.SendActionsEmail(ctx, realm, uid, []string{"UPDATE_PASSWORD"}, MigratedUserLifespan, s.workspaceLink(slug)); err != nil {
		s.log.WarnContext(ctx, op+": email to restored user failed (non-fatal, the user can use Forgot password)", "realm", realm, "keycloak_user_id", uid, "error", err.Error())
	}
}

// WithLogger attaches a logger and returns s for chaining.
func (s *ProvisioningService) WithLogger(log port.Logger) *ProvisioningService {
	s.log = port.NewSlogStyleLogger(log)
	return s
}

// failIdempotency marks idempotencyKey's provisioning_operations row
// failed. This is a best-effort side effect on an already-failing path —
// the original error is what the caller returns regardless of whether this
// succeeds, so a failure here is only logged.
func (s *ProvisioningService) failIdempotency(ctx context.Context, idempotencyKey string) {
	if err := s.idempotency.Fail(ctx, idempotencyKey); err != nil {
		s.log.WarnContext(ctx, "idempotency: mark failed did not persist", "idempotency_key", idempotencyKey, "error", err.Error())
	}
}

// bestEffortDeleteRealm deletes realmName as compensating teardown on a
// provisioning failure (§9.3). Best-effort: the caller already has the
// primary error to return, so a teardown failure here is only logged (an
// orphaned realm is caught by the RP-C reconcilers / manual cleanup).
func (s *ProvisioningService) bestEffortDeleteRealm(ctx context.Context, realmName string) {
	ctx, cancel := compensationContext(ctx)
	defer cancel()
	if err := s.keycloak.DeleteRealmIfExists(ctx, realmName); err != nil {
		metrics.CompensationTotal.WithLabelValues("delete_realm", "failure").Inc()
		s.log.WarnContext(ctx, "compensating teardown: delete realm failed", "realm", realmName, "error", err.Error())
		return
	}
	metrics.CompensationTotal.WithLabelValues("delete_realm", "success").Inc()
}

// platformAutomationRotationNamespace is a fixed namespace UUID used to
// derive a deterministic TS-1 rotation_id from an Idempotency-Key
// (mintRotationID) — never sent to Keycloak or Token Service itself, just
// a stable seed so a retry of the SAME failed/in-progress attempt (§9.2)
// reuses the SAME rotation_id and lands on TS-1's own idempotent replay
// path (§9.2 of the Token Service LLD) instead of minting a fresh,
// unnecessary credential rotation on every retry.
var platformAutomationRotationNamespace = uuid.MustParse("9b1deb4d-3b7d-4bad-9bdd-2b0d7b3dcb6d")

// mintRotationID derives a deterministic TS-1 rotation_id from
// idempotencyKey so retries of the same provisioning attempt are
// idempotent end-to-end, not just at this service's own ledger.
func mintRotationID(idempotencyKey string) uuid.UUID {
	return uuid.NewSHA1(platformAutomationRotationNamespace, []byte(idempotencyKey))
}

// dedicatedPlatformAutomationClientID / sharedPlatformAutomationClientID
// name the platform-automation Keycloak client (§2.5). They live in domain
// so the reconciler's trial teardown derives the same names.
const dedicatedPlatformAutomationClientID = domain.DedicatedPlatformAutomationClientID

func sharedPlatformAutomationClientID(tenantID uuid.UUID) string {
	return domain.SharedPlatformAutomationClientID(tenantID)
}

// bestEffortDeleteServiceAccountClient deletes clientID in realmName as
// compensating cleanup (§9.3-style, scoped to just the client rather than
// the whole realm) — either an orphan left behind by a partial mint failure
// (mintPlatformAutomation) or the stale trial-realm client RP-3 conversion
// leaves behind once the principal has moved to a fresh client in the
// dedicated realm. Best-effort: the caller already has the primary result
// to return, so a teardown failure here is only logged.
func (s *ProvisioningService) bestEffortDeleteServiceAccountClient(ctx context.Context, realmName, clientID string) {
	ctx, cancel := compensationContext(ctx)
	defer cancel()
	if err := s.keycloak.DeleteServiceAccountClientIfExists(ctx, realmName, clientID); err != nil {
		metrics.CompensationTotal.WithLabelValues("delete_service_account_client", "failure").Inc()
		s.log.WarnContext(ctx, "compensating teardown: delete service-account client failed", "realm", realmName, "client_id", clientID, "error", err.Error())
		return
	}
	metrics.CompensationTotal.WithLabelValues("delete_service_account_client", "success").Inc()
}

// mintPlatformAutomation mints the tenant's platform-automation
// service-account client in realmName — authenticated via Keycloak's
// client-jwt/jwks.url mechanism against Token Service's JWKS endpoint
// (EXT-6, corrected from plain client-secret auth, which has no
// rotation-overlap mechanism) — registers it with Token Service (TS-4),
// and issues its first credential (TS-1) so the JWKS endpoint isn't empty.
// No Keycloak-side "apply" step is needed at mint time: Keycloak fetches
// the JWKS lazily on first real use, verified empirically to work with no
// pre-warming. idempotencyKey seeds a deterministic rotation_id so a retry
// of the same attempt does not mint an unnecessary fresh rotation. If
// either Token Service call fails after CreateServiceAccountClient minted a
// BRAND NEW Keycloak client this call (created == true), that client is
// best-effort deleted before returning so a caller with no realm-level
// compensating teardown (ProvisionTrial's shared realm) is not left with an
// orphaned, never-registered client; a retry of the same idempotencyKey
// then mints a fresh one rather than resuming against a client TS-4/TS-1
// never actually learned about. A RESUMED client (created == false) is
// never deleted on this signal alone — it predates this call, so it may
// already be correctly registered and actively serving traffic from an
// earlier, since-interrupted attempt; deleting it on an unrelated later
// failure would risk breaking a working credential rather than just
// cleaning up an orphan.
//
// Known gap (not fixable within this repo alone): if RegisterPrincipal
// (TS-4) succeeds — carrying Token Service's principal record over to this
// client — but IssueOrRotateCredential (TS-1) then fails and this client is
// deleted as a fresh-create orphan, Token Service is left believing the
// principal's keycloak_client_id is this now-deleted client. Token Service
// has no revert-the-carry-over API for this service to call back into; the
// window self-heals on the next successful retry of the same
// idempotencyKey (RegisterPrincipal's carry-over re-points the principal to
// whatever client that retry mints), matching this service's general
// idempotent-replay recovery model, but persists indefinitely if no retry
// ever happens.
// mintPlatformAutomation mints/re-mints the tenant's platform-automation SA,
// registers it with Token Service, and issues its first credential. It now
// also returns the Keycloak service-account user UUID (sub) so callers can
// register it with Org & Membership via I-23 (Option A, §6.2.3.10).
func (s *ProvisioningService) mintPlatformAutomation(ctx context.Context, idempotencyKey string, tenantID uuid.UUID, realmName, clientID string) (principalID, keycloakSub uuid.UUID, err error) {
	defer func() { metrics.ServiceAccountRegisterTotal.WithLabelValues(outcome(err)).Inc() }()
	sub, created, err := s.keycloak.CreateServiceAccountClient(ctx, realmName, clientID, s.tokenService.JWKSURLFor(tenantID))
	if err != nil {
		return uuid.Nil, uuid.Nil, err
	}
	reg, err := s.tokenService.RegisterPrincipal(ctx, tenantID, port.RegisterPrincipalRequest{
		PrincipalSub: sub, KeycloakClientID: clientID,
	})
	if err != nil {
		// TS-4 failed — Token Service has no record of this client yet.
		// Safe to delete the Keycloak client as a compensating cleanup.
		if created {
			s.bestEffortDeleteServiceAccountClient(ctx, realmName, clientID)
		}
		return uuid.Nil, uuid.Nil, err
	}
	if _, err := s.tokenService.IssueOrRotateCredential(ctx, tenantID, reg.PrincipalID, port.IssueCredentialRequest{
		RotationID: mintRotationID(idempotencyKey),
	}); err != nil {
		// TS-4 already succeeded — Token Service's principal record now
		// references this Keycloak client. Do NOT delete the client here:
		// deleting it would leave Token Service with an orphaned principal
		// pointing to a gone client (worse than a never-activated-but-
		// registered client). A retry of the same idempotencyKey self-heals:
		//   1. CreateServiceAccountClient → created=false (client still exists)
		//   2. RegisterPrincipal (TS-4) → idempotent 200, same principal_id
		//   3. IssueOrRotateCredential (TS-1) → same rotation_id → replay 200
		// RP-C reconcilers handle any truly orphaned clients on their own
		// schedule if no retry ever happens — a far less harmful state than
		// a committed Token Service principal with no live Keycloak client.
		return uuid.Nil, uuid.Nil, err
	}
	return reg.PrincipalID, sub, nil
}

// setAutomationPrincipal calls I-23 to register keycloakSub with Org &
// Membership (Option A, §6.2.3.10). Fail-open: a failure logs a warning but
// must NOT block provisioning. For ProvisionTrial/ProvisionDirect the O&M
// tenant row may not yet exist (created by async TenantIdentityProvisioned
// consumer) — the 404 is expected and silently ignored; the registration
// is retried implicitly at RP-3 Convert time when the row is guaranteed live.
func (s *ProvisioningService) setAutomationPrincipal(ctx context.Context, tenantID, keycloakSub uuid.UUID) {
	if s.orgMembership == nil {
		return
	}
	if err := s.orgMembership.SetAutomationPrincipalID(ctx, tenantID, keycloakSub); err != nil {
		s.log.WarnContext(ctx, "set automation principal: I-23 failed (non-fatal)",
			"tenant_id", tenantID, "keycloak_sub", keycloakSub, "error", err.Error())
	}
}

// resolveUserCreateConflict handles a domain.ErrUserEmailConflict from
// CreateTrialUser/CreateInvitedUser (RP-1/RP-2/RP-5, §9.2): looks up the
// existing user by email and compares its tenant_id attribute against
// wantTenantID. A match means createErr's 409 is this caller's OWN earlier
// attempt whose success response was lost (retryTransport never retries a
// 409 itself, but the caller — e.g. an HTTP client retrying the same
// Idempotency-Key after a network blip — can) — safe to resume with the
// existing user's id as if CreateUser had returned it directly. A mismatch
// (a different tenant's user genuinely holds this email) or an
// attribute-less legacy user (TenantID stays uuid.Nil, which never equals
// a real tenant id) is a real conflict: createErr is returned unchanged so
// the caller still gets ErrUserEmailConflict, not a masked/wrong error.
func (s *ProvisioningService) resolveUserCreateConflict(ctx context.Context, realmName, email string, wantTenantID uuid.UUID, createErr error) (uuid.UUID, error) {
	if wantTenantID == uuid.Nil {
		// Guards the comment's own claim above: without this, a caller
		// reaching here with an unset TenantID (uuid.Nil) would match ANY
		// attribute-less legacy user found by FindUserByEmail — both sides
		// zero-value — and hand back that unrelated user's id as if it
		// were newly created for this (non-existent) tenant.
		return uuid.Nil, createErr
	}
	existing, err := s.keycloak.FindUserByEmail(ctx, realmName, email)
	if err != nil {
		// Couldn't confirm which case this is — surface the ORIGINAL
		// conflict rather than the lookup failure, so the caller still
		// gets a clean 409 instead of a confusing unrelated error.
		return uuid.Nil, createErr
	}
	if existing.TenantID == wantTenantID {
		return existing.ID, nil
	}
	return uuid.Nil, createErr
}

// isUserEmailConflict reports whether err is domain.ErrUserEmailConflict —
// the distinguishable signal CreateTrialUser/CreateInvitedUser produce on a
// 409 (§9.2), as opposed to every other Keycloak failure.
func isUserEmailConflict(err error) bool {
	var de *domain.Error
	return errors.As(err, &de) && de.Code == domain.ErrUserEmailConflict
}

// isInvalidRequest reports whether err is domain.ErrInvalidRequest — a
// caller-supplied validation error (e.g. malformed HashedPasswordSeed) that
// does not reflect a Keycloak failure and should not trigger compensating
// teardown that undoes successfully-created Keycloak resources.
func isInvalidRequest(err error) bool {
	var de *domain.Error
	return errors.As(err, &de) && de.Code == domain.ErrInvalidRequest
}

// marshalIdempotencyResult marshals v for storage in the idempotency
// ledger. A marshal failure is logged, not propagated — the caller stores
// whatever bytes result (matching the pre-existing best-effort semantics)
// since the operation itself already succeeded.
func marshalIdempotencyResult(ctx context.Context, log port.SlogStyleLogger, op string, v any) []byte {
	body, err := json.Marshal(v)
	if err != nil {
		log.WarnContext(ctx, op+": marshal idempotency result failed", "error", err.Error())
	}
	return body
}

// rejectRemovedTenant is RP-1/RP-2's guard against reusing a tenant_id whose
// identity this service already removed. It covers two cases:
//   - an offboarded row that is still visible (status exported/deleted,
//     RP-INV-5);
//   - a tombstoned row that FindByTenantID hides (deleted_at set by
//     trial-hard-delete or orphaned-signup-reap, §8.7).
//
// Both are terminal. The tombstone case matters because the scrub also
// deleted the tenant's provisioning_operations, so an RP-1 retry with the
// original Idempotency-Key is not a replay. Without this guard it would
// re-create the Keycloak user. Fails closed: a failed tombstone lookup is
// returned rather than letting provisioning proceed.
func (s *ProvisioningService) rejectRemovedTenant(ctx context.Context, tenantID uuid.UUID) error {
	existing, err := s.realms.FindByTenantID(ctx, tenantID)
	if err == nil {
		if existing.IsOffboarded() {
			return domain.NewError(domain.ErrTenantOffboarded, "tenant has been offboarded and cannot be re-provisioned")
		}
		return nil
	}
	tombstoned, terr := s.realms.IsTombstoned(ctx, tenantID)
	if terr != nil {
		return terr
	}
	if tombstoned {
		return domain.NewError(domain.ErrTenantOffboarded, "tenant has been removed and cannot be re-provisioned")
	}
	return nil
}

// enqueueTermsAccepted queues the tenant owner's terms acceptance for Audit
// Log (legal.terms.accepted, §10.6) inside the caller's RunInTx, so it
// commits or rolls back with tenant_realms. The deterministic key makes a
// replayed or resumed signup a no-op. IP address and user agent go only
// here, point to point — never on TenantIdentityProvisioned.
func (s *ProvisioningService) enqueueTermsAccepted(ctx context.Context, tenantID, ownerID uuid.UUID, terms *domain.TermsAcceptance, signupType, plan string) error {
	if s.auditEntries == nil {
		return errors.New("provisioning: no pending_audit_entries repository wired for TermsAccepted")
	}
	entry := domain.TermsAcceptedAuditEntry(tenantID, ownerID, *terms, signupType, plan, gincommon.SpanTraceID(ctx))
	return s.auditEntries.EnqueueOnce(ctx, domain.TermsAcceptedIdempotencyKey(tenantID, ownerID, terms.Version), entry)
}

// ProvisionTrialRequest is the RP-1 request body (§5.2).
type ProvisionTrialRequest struct {
	TenantID           uuid.UUID
	TenantName         string
	TenantSlug         string
	AdminEmail         string
	AdminName          string
	HashedPasswordSeed string
	Plan               string
	// Terms is the owner's terms-of-service acceptance (required).
	Terms *domain.TermsAcceptance
}

// ProvisionTrialResult is the RP-1 response body (§5.2).
type ProvisionTrialResult struct {
	TenantID              uuid.UUID `json:"tenant_id"`
	Realm                 string    `json:"realm"`
	Strategy              string    `json:"strategy"`
	KeycloakUserID        uuid.UUID `json:"keycloak_user_id"`
	EmailVerificationSent bool      `json:"email_verification_sent"`
}

// ProvisionTrial implements RP-1 (§8.1): create the trial user in the
// shared realm, stamp tenant_id, trigger verification email, and emit
// TenantIdentityProvisioned. Keycloak-effect-first, then local commit (§9.1).
// Idempotent via idempotencyKey (§9.2).
func (s *ProvisioningService) ProvisionTrial(ctx context.Context, idempotencyKey string, req ProvisionTrialRequest) (out *ProvisionTrialResult, err error) {
	existing, found, err := s.idempotency.Begin(ctx, idempotencyKey, req.TenantID, domain.OpProvisionTrial)
	if err != nil {
		return nil, err
	}
	if found {
		return replayOrConflict[ProvisionTrialResult](existing, "trial")
	}
	// Registered past the replay check so an idempotent retry of an
	// already-succeeded key does not inflate the attempt count.
	defer func() { metrics.ProvisionTotal.WithLabelValues("trial", outcome(err)).Inc() }()

	// After the replay check: a completed key replays its stored result
	// even once accepted_at has aged past the 24h bound.
	if err := req.Terms.Validate(time.Now()); err != nil {
		s.failIdempotency(ctx, idempotencyKey)
		return nil, err
	}

	// Guard: reject re-provisioning an offboarded or removed tenant before
	// touching Keycloak (RP-1, §8.1, ErrTenantOffboarded).
	if err := s.rejectRemovedTenant(ctx, req.TenantID); err != nil {
		s.failIdempotency(ctx, idempotencyKey)
		return nil, err
	}

	kcUserID, err := s.keycloak.CreateTrialUser(ctx, port.CreateUserRequest{
		Email: req.AdminEmail, FullName: req.AdminName, TenantID: req.TenantID,
		HashedPasswordSeed: req.HashedPasswordSeed, EmailVerified: false,
		Link: s.workspaceLink(req.TenantSlug),
	})
	if isUserEmailConflict(err) {
		kcUserID, err = s.resolveUserCreateConflict(ctx, s.sharedRealm, req.AdminEmail, req.TenantID, err)
	}
	if err != nil {
		s.failIdempotency(ctx, idempotencyKey)
		return nil, err
	}

	// The owner must enroll TOTP at the very first sign-in, so requires-mfa
	// is assigned here rather than waiting for O&M's TenantRoleGranted to
	// reach membership-realm-q (A4). Idempotent: a replay re-applies it.
	if err := s.keycloak.AssignRequiresMFA(ctx, s.sharedRealm, kcUserID); err != nil {
		s.failIdempotency(ctx, idempotencyKey)
		return nil, err
	}

	// §2.5/RP-17: mint the tenant's platform-automation principal in the
	// shared trial realm before the local commit — one more Keycloak-effect
	// step in this flow's effect-first sequence (§9.1). Tenant-scoped
	// clientId: the shared realm cannot hold two clients named identically.
	automationClientID := sharedPlatformAutomationClientID(req.TenantID)
	principalID, automationSub, err := s.mintPlatformAutomation(ctx, idempotencyKey, req.TenantID, s.sharedRealm, automationClientID)
	if err != nil {
		s.failIdempotency(ctx, idempotencyKey)
		return nil, err
	}

	result := &ProvisionTrialResult{
		TenantID: req.TenantID, Realm: s.sharedRealm, Strategy: string(domain.RealmStrategyShared),
		KeycloakUserID: kcUserID, EmailVerificationSent: true,
	}

	err = s.tx.RunInTx(ctx, func(ctx context.Context) error {
		if err := s.realms.Upsert(ctx, &domain.TenantRealm{
			TenantID: req.TenantID, RealmName: s.sharedRealm, Strategy: domain.RealmStrategyShared,
			Status: domain.RealmStatusActive, TenantSlug: &req.TenantSlug,
			ServiceAccountPrincipalID: &principalID, ServiceAccountKeycloakClientID: &automationClientID,
		}); err != nil {
			return err
		}
		if err := s.enqueueTermsAccepted(ctx, req.TenantID, kcUserID, req.Terms, domain.SignupTypeTrial, req.Plan); err != nil {
			return err
		}
		pub, ok := port.EventPublisherFromContext(ctx)
		if !ok {
			return nil
		}
		return pub.Enqueue(ctx, tenantIdentityProvisionedEvent(ctx, req.TenantID, kcUserID,
			req.TenantSlug, req.TenantName, req.Plan, domain.SignupTypeTrial, s.sharedRealm, domain.RealmStrategyShared))
	})
	if err != nil {
		s.failIdempotency(ctx, idempotencyKey)
		return nil, err
	}

	// I-23: register automation sub with O&M (fail-open; tenant row may not
	// exist yet — created by async TenantIdentityProvisioned consumer).
	s.setAutomationPrincipal(ctx, req.TenantID, automationSub)

	body := marshalIdempotencyResult(ctx, s.log, "provision_trial", result)
	if err := s.idempotency.Complete(ctx, idempotencyKey, body); err != nil {
		s.log.WarnContext(ctx, "provision_trial: idempotency complete failed", "tenant_id", req.TenantID, "error", err.Error())
	}
	return result, nil
}

// tenantIdentityProvisionedEvent builds the TenantIdentityProvisioned event
// (§7.5, BFF-2 signup backstop): RP-1's only event, and the first of RP-2's
// four in its commit transaction. slug/name/plan are passed through exactly as received —
// O&M's I-1 keeps whichever of this event or the BFF's own call lands
// first, so the two must never differ.
func tenantIdentityProvisionedEvent(ctx context.Context, tenantID, ownerUserID uuid.UUID, slug, name, plan, signupType, realm string, realmType domain.RealmStrategy) *domain.Event {
	return &domain.Event{
		Type: domain.EventTenantIdentityProvisioned, TenantID: tenantID,
		Subject: "tenants/" + tenantID.String(),
		Actor:   callerActor(ctx),
		Data: domain.TenantIdentityProvisionedPayload{
			TenantID: tenantID, OwnerUserID: ownerUserID, Slug: slug, Name: name, Plan: plan,
			SignupType: signupType, Realm: realm, RealmType: string(realmType),
		},
	}
}

// selectShard places a new dedicated realm on the least-loaded shard,
// reading current per-shard counts across every tenant from the local
// mirror (§9.5). Ties
// break deterministically by shard id (lexicographic) so two concurrent
// placements don't thrash.
func (s *ProvisioningService) selectShard(ctx context.Context) (string, error) {
	if s.shardLoads == nil {
		return "", errors.New("provisioning: shard loads not configured")
	}
	counts, err := s.shardLoads.CountsByShard(ctx)
	if err != nil {
		return "", err
	}
	best := s.shardIDs[0]
	bestCount := counts[best]
	for _, id := range s.shardIDs[1:] {
		if c := counts[id]; c < bestCount || (c == bestCount && id < best) {
			best, bestCount = id, c
		}
	}
	return best, nil
}

// dedicatedRealmName derives the dedicated realm name from a tenant slug
// (§4.2: "tenant-<slug>").
func dedicatedRealmName(slug string) string { return "tenant-" + slug }

// ProvisionDirectRequest is the RP-2 request body (§5.2, parity with RP-1).
type ProvisionDirectRequest struct {
	TenantID              uuid.UUID
	TenantName            string
	TenantSlug            string
	AdminEmail            string
	AdminName             string
	HashedPasswordSeed    string
	Plan                  string
	BillingSubscriptionID string
	// Terms is the owner's terms-of-service acceptance (required).
	Terms *domain.TermsAcceptance
}

// ProvisionDirectResult is the RP-2 response body (§5.2).
//
// KeycloakUserID is the tenant owner's Keycloak `sub`, exactly as RP-1
// returns it: the Signup BFF passes it to O&M I-1 as owner_user_id, so
// both signup paths call I-1 the same way (LLD v1.43). It is the user this
// call created, or — on the user-exists conflict resume — the existing
// same-tenant user, and it is stored in the idempotency ledger so a replay
// returns it too.
type ProvisionDirectResult struct {
	TenantID              uuid.UUID `json:"tenant_id"`
	Realm                 string    `json:"realm"`
	Strategy              string    `json:"strategy"`
	KeycloakUserID        uuid.UUID `json:"keycloak_user_id"`
	EmailVerificationSent bool      `json:"email_verification_sent"`
	KeycloakShard         string    `json:"keycloak_shard"`
	OIDCClients           []string  `json:"oidc_clients"`
}

// ProvisionDirect implements RP-2 (§8.2): provision the dedicated realm
// straight away (no shared-realm intermediate), create the admin user, and
// emit TenantIdentityProvisioned + TenantRealmReady + DirectPaidSignup +
// TenantConverted(direct_signup=true).
func (s *ProvisioningService) ProvisionDirect(ctx context.Context, idempotencyKey string, req ProvisionDirectRequest) (out *ProvisionDirectResult, err error) {
	existing, found, err := s.idempotency.Begin(ctx, idempotencyKey, req.TenantID, domain.OpProvisionDirect)
	if err != nil {
		return nil, err
	}
	if found {
		return replayOrConflict[ProvisionDirectResult](existing, "direct")
	}
	defer func() { metrics.ProvisionTotal.WithLabelValues("direct", outcome(err)).Inc() }()

	// After the replay check, as in RP-1.
	if err := req.Terms.Validate(time.Now()); err != nil {
		s.failIdempotency(ctx, idempotencyKey)
		return nil, err
	}

	// Guard: reject re-provisioning an offboarded or removed tenant before
	// touching Keycloak (RP-2, §8.2, ErrTenantOffboarded).
	if err := s.rejectRemovedTenant(ctx, req.TenantID); err != nil {
		s.failIdempotency(ctx, idempotencyKey)
		return nil, err
	}

	realmName := dedicatedRealmName(req.TenantSlug)
	shard, err := s.selectShard(ctx)
	if err != nil {
		s.failIdempotency(ctx, idempotencyKey)
		return nil, err
	}

	if err := s.keycloak.CreateRealmFromTemplate(ctx, realmName, "v1"); err != nil {
		s.failIdempotency(ctx, idempotencyKey)
		return nil, err
	}
	clients, err := s.keycloak.RegisterOIDCClients(ctx, realmName, req.TenantSlug)
	if err != nil {
		s.bestEffortDeleteRealm(ctx, realmName)
		s.failIdempotency(ctx, idempotencyKey)
		return nil, err
	}
	kcUserID, err := s.keycloak.CreateInvitedUser(ctx, realmName, port.CreateUserRequest{
		Email: req.AdminEmail, FullName: req.AdminName, TenantID: req.TenantID,
		HashedPasswordSeed: req.HashedPasswordSeed, EmailVerified: false,
		RequiredActions: []string{"VERIFY_EMAIL"},
	})
	if isUserEmailConflict(err) {
		// A lost-response retry of THIS SAME request lands here with the
		// realm already fully provisioned — resolve in place rather than
		// falling through to the compensating delete below, which would
		// otherwise destroy and recreate a perfectly good realm+OIDC
		// clients just to dodge an email that's actually this tenant's own
		// already-created user (§9.2).
		kcUserID, err = s.resolveUserCreateConflict(ctx, realmName, req.AdminEmail, req.TenantID, err)
	}
	if err != nil {
		// A caller-supplied invalid credential (ErrInvalidRequest from
		// buildCredential) must not trigger realm teardown — the realm itself
		// is valid; only the caller's input was malformed. Only transient
		// Keycloak failures warrant compensating cleanup of a good realm.
		if !isInvalidRequest(err) {
			s.bestEffortDeleteRealm(ctx, realmName)
		}
		s.failIdempotency(ctx, idempotencyKey)
		return nil, err
	}

	// The owner must enroll TOTP at the very first sign-in (A4): assign
	// requires-mfa now instead of waiting for O&M's TenantRoleGranted.
	// Same compensating teardown as the other Keycloak-effect steps.
	if err := s.keycloak.AssignRequiresMFA(ctx, realmName, kcUserID); err != nil {
		s.bestEffortDeleteRealm(ctx, realmName)
		s.failIdempotency(ctx, idempotencyKey)
		return nil, err
	}

	// §2.5/RP-17: mint the tenant's platform-automation principal in the
	// new dedicated realm before the local commit — same compensating
	// teardown as the two Keycloak-effect steps above on failure.
	principalID, automationSub, err := s.mintPlatformAutomation(ctx, idempotencyKey, req.TenantID, realmName, dedicatedPlatformAutomationClientID)
	if err != nil {
		s.bestEffortDeleteRealm(ctx, realmName)
		s.failIdempotency(ctx, idempotencyKey)
		return nil, err
	}

	result := &ProvisionDirectResult{
		TenantID: req.TenantID, Realm: realmName, Strategy: string(domain.RealmStrategyDedicated),
		KeycloakUserID: kcUserID, EmailVerificationSent: true, KeycloakShard: shard, OIDCClients: clients,
	}

	automationClientID := dedicatedPlatformAutomationClientID
	err = s.tx.RunInTx(ctx, func(ctx context.Context) error {
		if err := s.realms.Upsert(ctx, &domain.TenantRealm{
			TenantID: req.TenantID, RealmName: realmName, Strategy: domain.RealmStrategyDedicated,
			KeycloakShard: &shard, Status: domain.RealmStatusActive, ConvertedAt: nowPtr(),
			ServiceAccountPrincipalID: &principalID, ServiceAccountKeycloakClientID: &automationClientID,
			TenantSlug: &req.TenantSlug,
		}); err != nil {
			return err
		}
		if err := s.enqueueTermsAccepted(ctx, req.TenantID, kcUserID, req.Terms, domain.SignupTypeDirectPaid, req.Plan); err != nil {
			return err
		}
		pub, ok := port.EventPublisherFromContext(ctx)
		if !ok {
			return nil
		}
		// First, so O&M's backstop normally sees the tenant before the
		// realm-ready/settle events below (outbox order only — the topic is
		// not FIFO, so O&M still tolerates any arrival order).
		if err := pub.Enqueue(ctx, tenantIdentityProvisionedEvent(ctx, req.TenantID, kcUserID,
			req.TenantSlug, req.TenantName, req.Plan, domain.SignupTypeDirectPaid, realmName, domain.RealmStrategyDedicated)); err != nil {
			return err
		}
		if err := pub.Enqueue(ctx, &domain.Event{
			Type: domain.EventTenantRealmReady, TenantID: req.TenantID,
			Subject: "tenants/" + req.TenantID.String(),
			Data: domain.TenantRealmReadyPayload{
				TenantID: req.TenantID, Realm: realmName, Issuer: s.issuerFor(realmName), KeycloakShard: shard, OIDCClients: clients,
			},
		}); err != nil {
			return err
		}
		if err := pub.Enqueue(ctx, &domain.Event{
			Type: domain.EventDirectPaidSignup, TenantID: req.TenantID,
			Subject: "tenants/" + req.TenantID.String(),
			Data: domain.DirectPaidSignupPayload{
				TenantID: req.TenantID, Realm: realmName, Plan: req.Plan, DirectSignup: true,
			},
		}); err != nil {
			return err
		}
		var billingSubID *string
		if req.BillingSubscriptionID != "" {
			billingSubID = &req.BillingSubscriptionID
		}
		return pub.Enqueue(ctx, &domain.Event{
			Type: domain.EventTenantConverted, TenantID: req.TenantID,
			Subject: "tenants/" + req.TenantID.String(),
			Data: domain.TenantConvertedPayload{
				TenantID: req.TenantID, Realm: realmName, Issuer: s.issuerFor(realmName), Plan: req.Plan,
				BillingSubscriptionID: billingSubID, UsersMigrated: 0, DirectSignup: true,
			},
		})
	})
	if err != nil {
		s.failIdempotency(ctx, idempotencyKey)
		return nil, err
	}

	// I-23: register automation sub with O&M (fail-open; tenant row may not
	// exist yet — created by async TenantIdentityProvisioned consumer).
	s.setAutomationPrincipal(ctx, req.TenantID, automationSub)

	body := marshalIdempotencyResult(ctx, s.log, "provision_direct", result)
	if err := s.idempotency.Complete(ctx, idempotencyKey, body); err != nil {
		s.log.WarnContext(ctx, "provision_direct: idempotency complete failed", "tenant_id", req.TenantID, "error", err.Error())
	}
	return result, nil
}

// ConvertRequest is the RP-3 request body (§5.2). PaymentMethodID is
// accepted but ignored/never stored — Billing/PCI domain (§18.1).
type ConvertRequest struct {
	Plan                  string
	BillingSubscriptionID string
	PaymentMethodID       string // accepted but ignored/never stored, §5.2.1
}

// ConvertResult is the RP-3 response body (§5.2).
type ConvertResult struct {
	TenantID                 uuid.UUID `json:"tenant_id"`
	Realm                    string    `json:"realm"`
	Strategy                 string    `json:"strategy"`
	KeycloakShard            string    `json:"keycloak_shard"`
	OIDCClients              []string  `json:"oidc_clients"`
	UsersMigrated            int       `json:"users_migrated"`
	WebauthnReenrollRequired int       `json:"webauthn_reenroll_required"`
	SharedSessionsTerminated bool      `json:"shared_sessions_terminated"`
}

type convertOutcome struct {
	out *ConvertResult
	err error
}

// Convert implements RP-3 (§8.3): trial->paid conversion with user
// migration. Requires the tenant to currently be `shared` strategy.
//
// Conversion is O(users) Keycloak calls (§11.1: p95 ≤ 8s + ~0.3s/user), so
// for a large trial it can outrun the 30s request deadline. Once the key is
// claimed the work therefore runs on a context detached from the request,
// bounded by convertTimeout. If the request is done first (deadline or
// client disconnect) the caller gets 409 operation_in_progress — the
// existing contract tells it to retry with the same Idempotency-Key — and
// the conversion keeps going; the retry replays its stored result once it
// has finished. Canceling half-way through a user migration would instead
// leave a partially-migrated dedicated realm behind.
func (s *ProvisioningService) Convert(ctx context.Context, idempotencyKey string, tenantID uuid.UUID, req ConvertRequest) (*ConvertResult, error) {
	existing, found, err := s.idempotency.Begin(ctx, idempotencyKey, tenantID, domain.OpConvert)
	if err != nil {
		return nil, err
	}
	if found {
		return replayOrConflict[ConvertResult](existing, "convert")
	}

	if !s.track() {
		s.failIdempotency(ctx, idempotencyKey)
		return nil, domain.NewError(domain.ErrOperationInProgress, "server is shutting down; retry with the same Idempotency-Key").
			WithDetails(map[string]any{"tenant_id": tenantID})
	}
	runCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), s.convertTimeout)
	done := make(chan convertOutcome, 1)
	go func() {
		defer s.inflight.Done()
		defer cancel()
		defer func() {
			if r := recover(); r != nil {
				s.log.ErrorContext(runCtx, "convert: panic in detached conversion", "tenant_id", tenantID, "panic", fmt.Sprint(r))
				s.failIdempotency(runCtx, idempotencyKey)
				done <- convertOutcome{err: fmt.Errorf("convert: panic: %v", r)}
			}
		}()
		out, err := s.convertClaimed(runCtx, idempotencyKey, tenantID, req)
		done <- convertOutcome{out: out, err: err}
	}()

	select {
	case r := <-done:
		return r.out, r.err
	case <-ctx.Done():
		return nil, domain.NewError(domain.ErrOperationInProgress, "conversion is still running; retry with the same Idempotency-Key").
			WithDetails(map[string]any{"tenant_id": tenantID})
	}
}

// convertClaimed is the RP-3 conversion body, run after Convert has claimed
// idempotencyKey.
func (s *ProvisioningService) convertClaimed(ctx context.Context, idempotencyKey string, tenantID uuid.UUID, req ConvertRequest) (out *ConvertResult, err error) {
	defer func() { metrics.ProvisionTotal.WithLabelValues("convert", outcome(err)).Inc() }()

	current, err := s.realms.FindByTenantID(ctx, tenantID)
	if err != nil {
		s.failIdempotency(ctx, idempotencyKey)
		return nil, err
	}
	if current.Strategy != domain.RealmStrategyShared {
		s.failIdempotency(ctx, idempotencyKey)
		return nil, domain.NewError(domain.ErrRealmAlreadyDedicated, "tenant is already dedicated").WithDetails(map[string]any{"tenant_id": tenantID})
	}

	// The dedicated realm is tenant-<slug> (HLD §4.2), the slug recorded at
	// RP-1 (RP-D20) — RP-3's body carries none. The realm-name conflict
	// below is resumed as this tenant's own earlier partial attempt, so
	// first make sure no other live tenant holds the name: resuming into
	// its realm would migrate this tenant's users into another tenant.
	if current.TenantSlug == nil || *current.TenantSlug == "" {
		s.failIdempotency(ctx, idempotencyKey)
		return nil, domain.NewError(domain.ErrRealmNameUnavailable, "no tenant_slug is recorded for this tenant").
			WithDetails(map[string]any{"tenant_id": tenantID})
	}
	slug := *current.TenantSlug
	realmName := dedicatedRealmName(slug)
	if s.realmOwners != nil {
		owner, ok, err := s.realmOwners.DedicatedRealmOwner(ctx, realmName)
		if err != nil {
			s.failIdempotency(ctx, idempotencyKey)
			return nil, err
		}
		if ok && owner != tenantID {
			s.failIdempotency(ctx, idempotencyKey)
			return nil, domain.NewError(domain.ErrRealmNameUnavailable, "the dedicated realm name is held by another tenant").
				WithDetails(map[string]any{"tenant_id": tenantID, "realm": realmName})
		}
	}
	shard, err := s.selectShard(ctx)
	if err != nil {
		s.failIdempotency(ctx, idempotencyKey)
		return nil, err
	}

	// realmMayHaveMigratedUsers gates every compensating teardown below
	// (§9.3): MigrateUser deletes each user from the source realm before
	// creating it in the target, so once this is true, realmName holds
	// users that no longer exist anywhere else — deleting the realm at
	// that point would destroy them permanently, not just roll back this
	// attempt. It is set when CreateRealmFromTemplate's conflict proves an
	// earlier attempt may already have migrated users into this same realm
	// (see below), and after each user this attempt moves. In the loop a
	// MigrateUser failure tears the realm down only while this is false and
	// the failure left the target untouched (port.ErrTargetUntouched): any
	// other failure may have left the user only in realmName.
	realmMayHaveMigratedUsers := false

	if err := s.keycloak.CreateRealmFromTemplate(ctx, realmName, "v1"); err != nil {
		var domainErr *domain.Error
		if !errors.As(err, &domainErr) || domainErr.Code != domain.ErrRealmAlreadyDedicated {
			s.failIdempotency(ctx, idempotencyKey)
			return nil, err
		}
		// realmName is this tenant's recorded slug (immutable in O&M, unique
		// across tenants), no other live tenant holds it (checked above), and
		// current.Strategy read above is still shared, so this conflict
		// cannot be a different tenant's realm — it can only be this
		// tenant's own earlier attempt that got partway through this same
		// Convert call before failing. Given the teardown gating below, the
		// only way an earlier attempt can have left the realm behind on
		// failure is if it had already migrated at least one user into it,
		// so resuming here must treat the realm as unsafe to delete too.
		realmMayHaveMigratedUsers = true
		s.log.WarnContext(ctx, "convert: target realm already exists, resuming a prior partial attempt", "tenant_id", tenantID, "realm", realmName)
		// The earlier attempt may have stopped before the realm was fully
		// set up (user profile, MFA flow, SMTP, tender-web's URIs); finish
		// that before importing anyone, or tenant_id would be dropped on
		// import. Never torn down on failure (it may hold users).
		if err := s.keycloak.ConvergeRealm(ctx, realmName); err != nil {
			s.failIdempotency(ctx, idempotencyKey)
			return nil, domain.NewError(domain.ErrConversionFailed, "converge resumed realm failed").WithDetails(map[string]any{"error": err.Error()})
		}
	}
	clients, err := s.keycloak.RegisterOIDCClients(ctx, realmName, slug)
	if err != nil {
		if !realmMayHaveMigratedUsers {
			s.bestEffortDeleteRealm(ctx, realmName)
		}
		s.failIdempotency(ctx, idempotencyKey)
		return nil, domain.NewError(domain.ErrConversionFailed, "register oidc clients failed").WithDetails(map[string]any{"error": err.Error()})
	}

	// §2.5/RP-17: carry the platform-automation principal across into the
	// new dedicated realm — the trial-realm client cannot itself move
	// realms, so this mints a fresh dedicated-realm client and re-registers
	// it against the SAME Token Service principal (TS-4's carry-over
	// upsert, §25 rev 1.1 of the Token Service LLD, updates principal_sub
	// in place rather than creating a second principal). Placed here,
	// before the user-migration loop begins, so a failure can still safely
	// trigger the realmMayHaveMigratedUsers-gated teardown below.
	principalID, automationSub, err := s.mintPlatformAutomation(ctx, idempotencyKey, tenantID, realmName, dedicatedPlatformAutomationClientID)
	if err != nil {
		if !realmMayHaveMigratedUsers {
			s.bestEffortDeleteRealm(ctx, realmName)
		}
		s.failIdempotency(ctx, idempotencyKey)
		return nil, domain.NewError(domain.ErrConversionFailed, "mint platform-automation principal failed").WithDetails(map[string]any{"error": err.Error()})
	}

	sourceUsers, err := s.keycloak.ListUsersByTenant(ctx, current.RealmName, tenantID)
	if err != nil {
		if !realmMayHaveMigratedUsers {
			s.bestEffortDeleteRealm(ctx, realmName)
		}
		s.failIdempotency(ctx, idempotencyKey)
		return nil, domain.NewError(domain.ErrConversionFailed, "list trial users failed").WithDetails(map[string]any{"error": err.Error()})
	}

	// G-3 (HLD v1.59 §17.2): only this tenant's shared-realm sessions end.
	// The shared realm holds every trial tenant, so there is no realm-wide
	// logout: MigrateUser signs each user out just before deleting them
	// from the shared realm (the delete ends their sessions too), so their
	// next request lands on the dedicated realm.
	webauthnReenroll := 0
	for _, uid := range sourceUsers {
		reenroll, err := s.keycloak.MigrateUser(ctx, current.RealmName, realmName, uid)
		if err != nil {
			s.emailRestoredUser(ctx, "convert", current.RealmName, uid, slug, err)
			if !realmMayHaveMigratedUsers && errors.Is(err, port.ErrTargetUntouched) {
				// No user has reached realmName yet (this one failed before
				// its import, or was restored): tear it down, so a conversion
				// that is never retried leaves no orphan realm.
				s.bestEffortDeleteRealm(ctx, realmName)
			}
			// Otherwise keep the realm: an earlier user is in it, or this
			// failure came after the source delete, so the user may exist
			// only in realmName and a teardown would destroy them. A retry
			// with the same Idempotency-Key hits the ErrRealmAlreadyDedicated
			// branch, resumes against it, and a fresh ListUsersByTenant picks
			// up only whatever remains in the shared realm.
			s.failIdempotency(ctx, idempotencyKey)
			return nil, domain.NewError(domain.ErrConversionFailed, "migrate user failed").WithDetails(map[string]any{"error": err.Error(), "keycloak_user_id": uid})
		}
		realmMayHaveMigratedUsers = true
		if reenroll {
			webauthnReenroll++
		}
	}
	metrics.UsersMigratedTotal.Add(float64(len(sourceUsers)))

	result := &ConvertResult{
		TenantID: tenantID, Realm: realmName, Strategy: string(domain.RealmStrategyDedicated),
		KeycloakShard: shard, OIDCClients: clients, UsersMigrated: len(sourceUsers),
		WebauthnReenrollRequired: webauthnReenroll, SharedSessionsTerminated: true,
	}

	// Captured before the tx closure below overwrites current.RealmName/
	// current.ServiceAccountKeycloakClientID with the new dedicated realm's
	// — needed after a successful commit to retire the shared-realm client
	// the principal has now moved off of (§2.5). Reads the persisted
	// client id rather than re-deriving it via sharedPlatformAutomationClientID:
	// current.ServiceAccountKeycloakClientID is what Convert actually stored
	// as this tenant's shared-realm client at mint time, so this stays
	// correct even if the naming convention ever changes or a row was
	// populated out-of-band; falls back to the derived name only for a
	// legacy/never-minted row where the field is nil.
	oldRealmName := current.RealmName
	oldClientID := sharedPlatformAutomationClientID(tenantID)
	if current.ServiceAccountKeycloakClientID != nil {
		oldClientID = *current.ServiceAccountKeycloakClientID
	}
	// Captured before the tx closure overwrites current.ServiceAccountPrincipalID.
	// nil for a legacy row provisioned before mintPlatformAutomation was added.
	oldPrincipalID := current.ServiceAccountPrincipalID

	automationClientID := dedicatedPlatformAutomationClientID
	err = s.tx.RunInTx(ctx, func(ctx context.Context) error {
		current.Strategy = domain.RealmStrategyDedicated
		current.RealmName = realmName
		current.KeycloakShard = &shard
		current.Status = domain.RealmStatusActive
		current.ConvertedAt = nowPtr()
		current.ServiceAccountPrincipalID = &principalID
		current.ServiceAccountKeycloakClientID = &automationClientID
		if err := s.realms.Update(ctx, current); err != nil {
			return err
		}
		pub, ok := port.EventPublisherFromContext(ctx)
		if !ok {
			return nil
		}
		if err := pub.Enqueue(ctx, &domain.Event{
			Type: domain.EventTenantRealmReady, TenantID: tenantID,
			Subject: "tenants/" + tenantID.String(),
			Data: domain.TenantRealmReadyPayload{
				TenantID: tenantID, Realm: realmName, Issuer: s.issuerFor(realmName), KeycloakShard: shard, OIDCClients: clients,
			},
		}); err != nil {
			return err
		}
		var billingSubID *string
		if req.BillingSubscriptionID != "" {
			billingSubID = &req.BillingSubscriptionID
		}
		return pub.Enqueue(ctx, &domain.Event{
			Type: domain.EventTenantConverted, TenantID: tenantID,
			Subject: "tenants/" + tenantID.String(),
			Actor:   callerActor(ctx),
			Data: domain.TenantConvertedPayload{
				TenantID: tenantID, Realm: realmName, Issuer: s.issuerFor(realmName), Plan: req.Plan,
				BillingSubscriptionID: billingSubID, UsersMigrated: len(sourceUsers), DirectSignup: false,
			},
		})
	})
	if err != nil {
		s.failIdempotency(ctx, idempotencyKey)
		return nil, err
	}

	// TS-2: revoke the old shared-realm credential now that the local commit
	// has landed and the new dedicated-realm credential (TS-1, issued inside
	// mintPlatformAutomation above) is live (RP-GAP-004/TS-RP-GAP-002).
	// Best-effort: a revocation failure leaves the old credential active until
	// RP-C reconcilers or operator cleanup, which is far less harmful than
	// blocking an already-committed conversion. Must run AFTER TS-1 (which
	// issued the new credential) and BEFORE deleting the old Keycloak client
	// below — the strict TS-4 → TS-1 → TS-2 → client-delete ordering that
	// avoids any window where the principal has no valid credential.
	// Skipped for legacy rows that were provisioned before mintPlatformAutomation
	// was added (oldPrincipalID == nil).
	if oldPrincipalID != nil {
		if tsErr := s.tokenService.RevokeCredential(ctx, tenantID, *oldPrincipalID); tsErr != nil {
			s.log.WarnContext(ctx, "convert: revoke old shared-realm credential failed (non-fatal)", "tenant_id", tenantID, "error", tsErr.Error())
		}
	}

	// The conversion has fully committed — the principal now lives on
	// realmName's client, so the old shared-realm client is retired
	// (best-effort; a failure here leaves a harmless cleanup item, not an
	// inconsistency, since the committed row already points at the new
	// client). Synchronous, adding one Keycloak round-trip to this
	// response — deliberately, so a completed HTTP response always reflects
	// this best-effort cleanup having been attempted, not just queued.
	s.bestEffortDeleteServiceAccountClient(ctx, oldRealmName, oldClientID)

	body := marshalIdempotencyResult(ctx, s.log, "convert", result)
	if err := s.idempotency.Complete(ctx, idempotencyKey, body); err != nil {
		s.log.WarnContext(ctx, "convert: idempotency complete failed", "tenant_id", tenantID, "error", err.Error())
	}
	// I-23: tenant row already exists in O&M at this point — this call succeeds.
	s.setAutomationPrincipal(ctx, tenantID, automationSub)
	s.emailMigratedUsersAsync(ctx, "convert", realmName, tenantID, slug, true)
	return result, nil
}

// RefreshServiceAccountKeys implements RP-17's standalone rotate/revoke/
// break-glass path (§2.5, corrected 2026-09-18/EXT-6 from an "apply a
// caller-supplied secret" shape): the caller (operator/O&M tooling, or the
// caller-facing side of a rotate/revoke) has already issued or revoked a
// credential directly against Token Service's own TS-1/TS-2, and calls this
// so the tenant's realm actually notices — Keycloak does not self-refresh a
// jwks.url client's cached keys, verified empirically, so a new key is
// unrecognized and a removed key keeps authenticating until this runs.
// Serves both the rotate-apply and the revoke-enforce case with one action.
// No RunInTx/outbox — this mutates no tracked local field, it is a pure
// Keycloak-effect call (closer to RP-9/RP-15/RP-16's shape than
// RP-1/2/3's). Fail-closed on a Keycloak-unreachable error rather than
// RP-8's local-intent-first reconciler pattern: a stale key cache is
// security-sensitive (a delayed reconciler retry risks leaving a
// compromised key live longer than necessary), and the caller can simply
// retry the call itself. Realm-scoped, not client-scoped: for RP-1's shared
// trial realm this refreshes every trial tenant's automation client
// sharing that realm — harmless (extra re-fetches only), not optimized for
// in v1.
func (s *ProvisioningService) RefreshServiceAccountKeys(ctx context.Context, tenantID uuid.UUID) (err error) {
	defer func() { metrics.ServiceAccountKeyRefreshTotal.WithLabelValues(outcome(err)).Inc() }()
	realm, err := s.realms.FindByTenantID(ctx, tenantID)
	if err != nil {
		return err
	}
	if realm.ServiceAccountKeycloakClientID == nil {
		return domain.NewError(domain.ErrServiceAccountNotProvisioned, "tenant has no platform-automation principal minted yet").
			WithDetails(map[string]any{"tenant_id": tenantID})
	}
	return s.keycloak.ClearServiceAccountKeysCache(ctx, realm.RealmName)
}

// CreateInvitedUserRequest is the RP-5 request body (§5.2, F5 — RP applies
// O&M's required_actions verbatim, never re-deriving them).
type CreateInvitedUserRequest struct {
	Email           string
	FullName        string
	RequiredActions []string
	// TenantSlug (required) builds the invitation link's /t/<slug>/ for
	// both realm strategies — the shared trial realm's name carries no slug.
	TenantSlug string
}

// CreateInvitedUserResult is the RP-5 response body.
type CreateInvitedUserResult struct {
	KeycloakUserID uuid.UUID `json:"keycloak_user_id"`
}

// CreateInvitedUser implements RP-5: creates an invited user in the
// tenant's realm (resolved from tenant_realms). No local persistence — RP
// has no per-user table (§5.2.1).
func (s *ProvisioningService) CreateInvitedUser(ctx context.Context, idempotencyKey string, tenantID uuid.UUID, req CreateInvitedUserRequest) (*CreateInvitedUserResult, error) {
	if req.TenantSlug == "" {
		return nil, domain.NewError(domain.ErrInvalidRequest, "tenant_slug is required: it builds the invitation link")
	}
	existing, found, err := s.idempotency.Begin(ctx, idempotencyKey, tenantID, domain.OpCreateInvitedUser)
	if err != nil {
		return nil, err
	}
	if found {
		return replayOrConflict[CreateInvitedUserResult](existing, "invited_user")
	}

	row, err := s.realms.FindByTenantID(ctx, tenantID)
	if err != nil {
		s.failIdempotency(ctx, idempotencyKey)
		return nil, err
	}
	userID, err := s.keycloak.CreateInvitedUser(ctx, row.RealmName, port.CreateUserRequest{
		Email: req.Email, FullName: req.FullName, TenantID: tenantID,
		RequiredActions: req.RequiredActions, EmailVerified: false,
	})
	if isUserEmailConflict(err) {
		userID, err = s.resolveUserCreateConflict(ctx, row.RealmName, req.Email, tenantID, err)
	}
	if err != nil {
		s.failIdempotency(ctx, idempotencyKey)
		return nil, err
	}
	// The invitation email (HLD §8.2.2 step 4). An invitee has no password,
	// so this link is their only way in: a send failure fails RP-5, and the
	// caller's retry lands in the conflict resolution above and sends again.
	if len(req.RequiredActions) > 0 {
		if err := s.keycloak.SendActionsEmail(ctx, row.RealmName, userID, req.RequiredActions, InvitationLifespan, s.workspaceLink(req.TenantSlug)); err != nil {
			s.failIdempotency(ctx, idempotencyKey)
			return nil, err
		}
	} else {
		s.log.WarnContext(ctx, "create_invited_user: no required actions, no invitation email sent", "tenant_id", tenantID)
	}
	result := &CreateInvitedUserResult{KeycloakUserID: userID}
	body := marshalIdempotencyResult(ctx, s.log, "create_invited_user", result)
	if err := s.idempotency.Complete(ctx, idempotencyKey, body); err != nil {
		s.log.WarnContext(ctx, "create_invited_user: idempotency complete failed", "tenant_id", tenantID, "error", err.Error())
	}
	return result, nil
}

// RevertConversionResult is the RP-4 response body.
type RevertConversionResult struct {
	TenantID uuid.UUID `json:"tenant_id"`
	Realm    string    `json:"realm"`
	Strategy string    `json:"strategy"`
}

type revertOutcome struct {
	out *RevertConversionResult
	err error
}

// RevertConversion implements RP-4 (§8.4): the within-7-days undo of
// Convert — recreates the tenant in the shared trial realm (extended trial
// expiry), migrates users back, and tears down the dedicated realm. Beyond
// the window, returns 409 revert_window_expired (late reversion is an
// operator runbook, §24).
//
// The caller's reason (Billing's operator free text) is deliberately not
// recorded — not in the ledger, the event or a log line — so no operator
// prose, possibly carrying personal data, lands in this service (LLD
// §5.4.1); Billing keeps it in its own audit entry.
//
// Like Convert, the move back is O(users) Keycloak calls, so once the key is
// claimed the body runs detached from the request, bounded by
// convertTimeout: a request that ends first gets 409 operation_in_progress
// and the revert keeps going; a retry with the same key replays the stored
// result once it has finished. Billing's B-O8 answers its operator 503
// ("retry with the same key") on this 409 or on its own client timeout,
// and the operator's repeat replays the result. Canceling half-way would leave
// the tenant's users split across the dedicated and shared realms.
func (s *ProvisioningService) RevertConversion(ctx context.Context, idempotencyKey string, tenantID uuid.UUID, revertWindowDays, newTrialDurationDays int) (*RevertConversionResult, error) {
	existing, found, err := s.idempotency.Begin(ctx, idempotencyKey, tenantID, domain.OpRevertConversion)
	if err != nil {
		return nil, err
	}
	if found {
		return replayOrConflict[RevertConversionResult](existing, "revert_conversion")
	}

	if !s.track() {
		s.failIdempotency(ctx, idempotencyKey)
		return nil, domain.NewError(domain.ErrOperationInProgress, "server is shutting down; retry with the same Idempotency-Key").
			WithDetails(map[string]any{"tenant_id": tenantID})
	}
	runCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), s.convertTimeout)
	done := make(chan revertOutcome, 1)
	go func() {
		defer s.inflight.Done()
		defer cancel()
		defer func() {
			if r := recover(); r != nil {
				s.log.ErrorContext(runCtx, "revert_conversion: panic in detached revert", "tenant_id", tenantID, "panic", fmt.Sprint(r))
				s.failIdempotency(runCtx, idempotencyKey)
				done <- revertOutcome{err: fmt.Errorf("revert_conversion: panic: %v", r)}
			}
		}()
		out, err := s.revertConversionClaimed(runCtx, idempotencyKey, tenantID, revertWindowDays, newTrialDurationDays)
		done <- revertOutcome{out: out, err: err}
	}()

	select {
	case r := <-done:
		return r.out, r.err
	case <-ctx.Done():
		return nil, domain.NewError(domain.ErrOperationInProgress, "revert is still running; retry with the same Idempotency-Key").
			WithDetails(map[string]any{"tenant_id": tenantID})
	}
}

// revertConversionClaimed is the RP-4 body, run after RevertConversion has
// claimed idempotencyKey.
func (s *ProvisioningService) revertConversionClaimed(ctx context.Context, idempotencyKey string, tenantID uuid.UUID, revertWindowDays, newTrialDurationDays int) (*RevertConversionResult, error) {
	current, err := s.realms.FindByTenantID(ctx, tenantID)
	if err != nil {
		s.failIdempotency(ctx, idempotencyKey)
		return nil, err
	}
	if current.Strategy != domain.RealmStrategyDedicated {
		s.failIdempotency(ctx, idempotencyKey)
		return nil, domain.NewError(domain.ErrInvalidRequest, "revert-conversion requires a dedicated-strategy tenant")
	}
	if current.ConvertedAt == nil || time.Since(*current.ConvertedAt) > time.Duration(revertWindowDays)*24*time.Hour {
		convertedAt := ""
		if current.ConvertedAt != nil {
			convertedAt = current.ConvertedAt.UTC().Format(time.RFC3339)
		}
		s.failIdempotency(ctx, idempotencyKey)
		return nil, domain.NewError(domain.ErrRevertWindowExpired, "conversion reversal window has expired").
			WithDetails(map[string]any{"converted_at": convertedAt})
	}

	dedicatedRealm := current.RealmName
	revertSlug := ""
	if current.TenantSlug != nil {
		revertSlug = *current.TenantSlug
	}
	sourceUsers, err := s.keycloak.ListUsersByTenant(ctx, dedicatedRealm, tenantID)
	if err != nil {
		var de *domain.Error
		if errors.As(err, &de) && de.Code == domain.ErrTenantRealmNotFound {
			// The dedicated realm no longer exists in Keycloak, even
			// though the local row (current, read above) still says
			// Strategy=dedicated — this can only mean an earlier attempt
			// with this same Idempotency-Key already migrated every user
			// and deleted the realm (§9.1: Keycloak-effect-first) but
			// failed before the local commit below landed. There is
			// nothing left to migrate or delete; resume straight to
			// fixing up the local row.
			s.log.WarnContext(ctx, "revert_conversion: dedicated realm already gone, resuming a prior partial attempt", "tenant_id", tenantID, "realm", dedicatedRealm)
		} else {
			s.failIdempotency(ctx, idempotencyKey)
			return nil, domain.NewError(domain.ErrConversionFailed, "list dedicated-realm users failed").WithDetails(map[string]any{"error": err.Error()})
		}
	} else {
		for _, uid := range sourceUsers {
			if _, err := s.keycloak.MigrateUser(ctx, dedicatedRealm, s.sharedRealm, uid); err != nil {
				s.emailRestoredUser(ctx, "revert_conversion", dedicatedRealm, uid, revertSlug, err)
				s.failIdempotency(ctx, idempotencyKey)
				return nil, domain.NewError(domain.ErrConversionFailed, "migrate user back to shared realm failed").WithDetails(map[string]any{"error": err.Error(), "keycloak_user_id": uid})
			}
		}
		if err := s.keycloak.DeleteRealmIfExists(ctx, dedicatedRealm); err != nil {
			s.failIdempotency(ctx, idempotencyKey)
			return nil, err
		}
	}

	// §2.5/RP-17: the dedicated realm just torn down (or already gone on a
	// resumed attempt) took its "platform-automation" client with it, so the
	// tenant is left with no working principal at all once back on the
	// shared realm — mint a fresh tenant-scoped client there and carry the
	// SAME Token Service principal over to it (TS-4's carry-over upsert),
	// mirroring Convert's mint-on-the-way-in. Without this, the local row
	// would keep pointing at a client/realm that no longer exists, and
	// RP-17's RefreshServiceAccountKeys would silently no-op against it
	// instead of surfacing the tenant's missing credential.
	sharedClientID := sharedPlatformAutomationClientID(tenantID)
	principalID, automationSub, err := s.mintPlatformAutomation(ctx, idempotencyKey, tenantID, s.sharedRealm, sharedClientID)
	if err != nil {
		s.failIdempotency(ctx, idempotencyKey)
		return nil, domain.NewError(domain.ErrConversionFailed, "mint platform-automation principal failed").WithDetails(map[string]any{"error": err.Error()})
	}

	result := &RevertConversionResult{TenantID: tenantID, Realm: s.sharedRealm, Strategy: string(domain.RealmStrategyShared)}
	body := marshalIdempotencyResult(ctx, s.log, "revert_conversion", result)
	newTrialEndsAt := time.Now().UTC().AddDate(0, 0, newTrialDurationDays)
	// The ledger's `succeeded` row commits in the same transaction as the
	// tenant_realms update and the TrialReactivated outbox row (Complete
	// joins the transaction in ctx), so a landed revert is never left
	// without its stored 200 (LLD rev 1.57, RP-D32). Before, Complete ran
	// after the commit and a failure there was only logged; the key then
	// stayed in_progress, the lease reclaim re-ran the body against a
	// tenant that was already shared, and the caller got 400 instead of
	// the 200 it was owed. A Complete failure now rolls the whole revert's
	// local commit back; the retry resumes it (dedicated realm already gone,
	// below) and commits again.
	err = s.tx.RunInTx(ctx, func(ctx context.Context) error {
		current.Strategy = domain.RealmStrategyShared
		current.RealmName = s.sharedRealm
		current.KeycloakShard = nil
		current.ConvertedAt = nil
		current.TrialEndsAt = &newTrialEndsAt
		current.Status = domain.RealmStatusActive
		current.ServiceAccountPrincipalID = &principalID
		current.ServiceAccountKeycloakClientID = &sharedClientID
		if err := s.realms.Update(ctx, current); err != nil {
			return err
		}
		if pub, ok := port.EventPublisherFromContext(ctx); ok {
			if err := pub.Enqueue(ctx, &domain.Event{
				Type: domain.EventTrialReactivated, TenantID: tenantID,
				Actor: callerActor(ctx),
				Data:  domain.TrialReactivatedPayload{TenantID: tenantID, NewTrialEndsAt: newTrialEndsAt.Format(time.RFC3339), Reason: domain.TrialReactivatedReasonConversionRevert},
			}); err != nil {
				return err
			}
		}
		return s.idempotency.Complete(ctx, idempotencyKey, body)
	})
	if err != nil {
		s.failIdempotency(ctx, idempotencyKey)
		return nil, err
	}
	// Waits for PUB-1 to name the shared realm again: O&M moves it back when
	// it projects TrialReactivated (LLD §16 RP-14, resolved).
	// I-23: tenant row exists in O&M — register the new shared-realm sub.
	s.setAutomationPrincipal(ctx, tenantID, automationSub)
	s.emailMigratedUsersAsync(ctx, "revert_conversion", s.sharedRealm, tenantID, revertSlug, true)
	return result, nil
}

// replayOrConflict inspects an already-began idempotency ledger row: a
// `succeeded` operation replays its stored result; anything else (still
// `in_progress`, or `failed`) surfaces as 409 operation_in_progress so the
// caller retries with the same key (§9.2). kind is used for metrics only.
func replayOrConflict[T any](op *domain.ProvisioningOperation, kind string) (*T, error) {
	if op.Status == domain.OpStatusSucceeded {
		var out T
		if len(op.Result) > 0 {
			if err := json.Unmarshal(op.Result, &out); err != nil {
				return nil, fmt.Errorf("idempotency: decode stored result: %w", err)
			}
		}
		metrics.IdempotencyReplayTotal.WithLabelValues(kind).Inc()
		return &out, nil
	}
	return nil, domain.NewError(domain.ErrOperationInProgress, "a call with this Idempotency-Key is already in progress — retry with the same key")
}
