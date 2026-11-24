package keycloak

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/Nerzal/gocloak/v13"
	"github.com/google/uuid"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/iam-realm-provisioner/internal/core/domain"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/iam-realm-provisioner/internal/core/port"
)

const tenantIDAttribute = "tenant_id"

// requiredHashAlgorithm is the algorithm enforced by the realm template's
// passwordPolicy. Credentials imported via HashedPasswordSeed must match it
// so the realm's security guarantee is not bypassed by a caller-supplied algo.
const requiredHashAlgorithm = "pbkdf2-sha512"

// buildCredential converts bff-signup's HashedPasswordSeed JSON blob into
// Keycloak's import format. SecretData/CredentialData tell Keycloak to store
// the credential without re-hashing (contrast with Value, which Keycloak
// hashes using the realm's configured algorithm, causing a double-hash).
func buildCredential(hashedPasswordSeed string) (*gocloak.CredentialRepresentation, error) {
	var seed struct {
		Algorithm  string `json:"algorithm"`
		Iterations int    `json:"iterations"`
		Salt       string `json:"salt"`
		Hash       string `json:"hash"`
	}
	if err := json.Unmarshal([]byte(hashedPasswordSeed), &seed); err != nil {
		return nil, fmt.Errorf("hashed_password_seed is not valid JSON: %w", err)
	}
	if seed.Algorithm != requiredHashAlgorithm {
		return nil, fmt.Errorf("hashed_password_seed: unsupported algorithm %q (must be %s)", seed.Algorithm, requiredHashAlgorithm)
	}
	if seed.Iterations <= 0 {
		return nil, fmt.Errorf("hashed_password_seed: iterations must be > 0, got %d", seed.Iterations)
	}
	if seed.Hash == "" || seed.Salt == "" {
		return nil, fmt.Errorf("hashed_password_seed: hash and salt must not be empty")
	}
	secretData, err := json.Marshal(map[string]any{
		"value": seed.Hash,
		"salt":  seed.Salt,
	})
	if err != nil {
		return nil, fmt.Errorf("hashed_password_seed: marshal secretData: %w", err)
	}
	credentialData, err := json.Marshal(map[string]any{
		"hashIterations": seed.Iterations,
		"algorithm":      seed.Algorithm,
	})
	if err != nil {
		return nil, fmt.Errorf("hashed_password_seed: marshal credentialData: %w", err)
	}
	return &gocloak.CredentialRepresentation{
		Type:           gocloak.StringP("password"),
		SecretData:     gocloak.StringP(string(secretData)),
		CredentialData: gocloak.StringP(string(credentialData)),
		Temporary:      gocloak.BoolP(false),
	}, nil
}

func buildUser(req port.CreateUserRequest) (gocloak.User, error) {
	first, last := splitName(req.FullName)
	u := gocloak.User{
		Username:      &req.Email,
		Email:         &req.Email,
		FirstName:     &first,
		LastName:      &last,
		Enabled:       gocloak.BoolP(true),
		EmailVerified: gocloak.BoolP(req.EmailVerified),
		Attributes:    &map[string][]string{tenantIDAttribute: {req.TenantID.String()}},
	}
	if len(req.RequiredActions) > 0 {
		u.RequiredActions = &req.RequiredActions
	}
	if req.HashedPasswordSeed != "" {
		cred, err := buildCredential(req.HashedPasswordSeed)
		if err != nil {
			return gocloak.User{}, err
		}
		u.Credentials = &[]gocloak.CredentialRepresentation{*cred}
	}
	return u, nil
}

func splitName(full string) (first, last string) {
	for i := len(full) - 1; i >= 0; i-- {
		if full[i] == ' ' {
			return full[:i], full[i+1:]
		}
	}
	return full, ""
}

// CreateTrialUser creates a user in the shared trial realm, Config.SharedRealm
// (RP-1, RP-INV-2).
func (a *Admin) CreateTrialUser(ctx context.Context, req port.CreateUserRequest) (userID uuid.UUID, err error) {
	if len(req.RequiredActions) == 0 {
		req.RequiredActions = []string{"VERIFY_EMAIL"}
	}
	// Build before entering the instrumented section: a bad HashedPasswordSeed
	// is a caller error, not a Keycloak failure, and must not increment Keycloak
	// dependency metrics or mark a Keycloak span as errored.
	user, buildErr := buildUser(req)
	if buildErr != nil {
		return uuid.Nil, domain.NewError(domain.ErrInvalidRequest, buildErr.Error())
	}

	ctx, done := a.begin(ctx, "create_trial_user")
	defer func() { done(err) }()

	tok, err := a.token(ctx)
	if err != nil {
		return uuid.Nil, wrapErr("create_trial_user: token", err)
	}
	id, err := a.client.CreateUser(ctx, tok, a.cfg.SharedRealm, user)
	if err != nil {
		return uuid.Nil, wrapCreateUserErr("create_trial_user", req.Email, err)
	}
	a.sendVerifyEmail(ctx, tok, id, req.Link)
	return uuid.Parse(id)
}

// sendVerifyEmail is best-effort, as before the link existed: a failure is
// logged, never returned. A send with a link that Keycloak refuses (the
// trial realm has no such client, or the redirect URI is not registered on
// it) is retried once without the link, so a misconfigured link can only
// cost the "back to application" button, never the email itself.
func (a *Admin) sendVerifyEmail(ctx context.Context, tok, id string, link *port.ActionLink) {
	if link != nil {
		err := a.client.SendVerifyEmail(ctx, tok, id, a.cfg.SharedRealm, gocloak.SendVerificationMailParams{
			ClientID: gocloak.StringP(link.ClientID), RedirectURI: gocloak.StringP(link.RedirectURI),
		})
		if err == nil {
			return
		}
		a.log.Warn("send verify email with link failed, retrying without it", map[string]any{"error": err.Error(), "user_id": id})
	}
	if err := a.client.SendVerifyEmail(ctx, tok, id, a.cfg.SharedRealm); err != nil {
		a.log.Warn("send verify email failed", map[string]any{"error": err.Error(), "user_id": id})
	}
}

// CreateInvitedUser creates a user in realmName with requiredActions
// applied verbatim (RP-5, F5).
func (a *Admin) CreateInvitedUser(ctx context.Context, realmName string, req port.CreateUserRequest) (userID uuid.UUID, err error) {
	// Build before entering the instrumented section (same reasoning as CreateTrialUser).
	user, buildErr := buildUser(req)
	if buildErr != nil {
		return uuid.Nil, domain.NewError(domain.ErrInvalidRequest, buildErr.Error())
	}

	ctx, done := a.begin(ctx, "create_invited_user")
	defer func() { done(err) }()

	tok, err := a.token(ctx)
	if err != nil {
		return uuid.Nil, wrapErr("create_invited_user: token", err)
	}
	id, err := a.client.CreateUser(ctx, tok, realmName, user)
	if err != nil {
		return uuid.Nil, wrapCreateUserErr("create_invited_user", req.Email, err)
	}
	return uuid.Parse(id)
}

// SendActionsEmail sends the execute-actions email (RP-5 invitation). Unlike
// the trial verify email it returns its error: an invitee has no password,
// so without this email they have no way in at all.
func (a *Admin) SendActionsEmail(ctx context.Context, realmName string, userID uuid.UUID, actions []string, lifespan time.Duration, link *port.ActionLink) (err error) {
	ctx, done := a.begin(ctx, "send_actions_email")
	defer func() { done(err) }()

	tok, err := a.token(ctx)
	if err != nil {
		return wrapErr("send_actions_email: token", err)
	}
	params := gocloak.ExecuteActionsEmail{
		UserID:   gocloak.StringP(userID.String()),
		Actions:  &actions,
		Lifespan: gocloak.IntP(int(lifespan.Seconds())),
	}
	if link != nil {
		params.ClientID = gocloak.StringP(link.ClientID)
		params.RedirectURI = gocloak.StringP(link.RedirectURI)
	}
	return wrapErr("send_actions_email", a.client.ExecuteActionsEmail(ctx, tok, realmName, params))
}

// wrapCreateUserErr classifies a CreateUser failure: a 409 (Keycloak's
// username/email uniqueness constraint) surfaces as the distinguishable
// domain.ErrUserEmailConflict — instead of the generic wrapErr's
// ErrKeycloakUnavailable, which a caller could never tell apart from an
// actual Keycloak outage — so provisioning_service.go can resolve it via
// FindUserByEmail (§9.2: a lost-response retry of the caller's own request
// vs. a genuine conflict). Every other error keeps wrapErr's semantics.
func wrapCreateUserErr(op, email string, err error) error {
	if isConflict(err) {
		return domain.NewError(domain.ErrUserEmailConflict, "email already exists in realm").WithDetails(map[string]any{"email": email})
	}
	return wrapErr(op, err)
}

// FindUserByEmail looks up a user by exact email match in realmName (§9.2)
// — used by callers of CreateTrialUser/CreateInvitedUser to disambiguate a
// lost-response retry of their own request from a genuine email conflict.
func (a *Admin) FindUserByEmail(ctx context.Context, realmName, email string) (existing *port.ExistingUser, err error) {
	ctx, done := a.begin(ctx, "find_user_by_email")
	defer func() { done(err) }()

	tok, err := a.token(ctx)
	if err != nil {
		return nil, wrapErr("find_user_by_email: token", err)
	}
	exact := true
	users, err := a.client.GetUsers(ctx, tok, realmName, gocloak.GetUsersParams{Email: &email, Exact: &exact})
	if err != nil {
		return nil, wrapErr("find_user_by_email", err)
	}
	if len(users) == 0 || users[0].ID == nil {
		return nil, domain.NewError(domain.ErrKeycloakUserNotFound, "no user with this email in realm").WithDetails(map[string]any{"realm": realmName})
	}
	id, err := uuid.Parse(*users[0].ID)
	if err != nil {
		return nil, wrapErr("find_user_by_email: parse id", err)
	}
	existing = &port.ExistingUser{ID: id}
	if users[0].Attributes != nil {
		if vals, ok := (*users[0].Attributes)[tenantIDAttribute]; ok && len(vals) > 0 {
			if tid, parseErr := uuid.Parse(vals[0]); parseErr == nil {
				existing.TenantID = tid
			}
		}
	}
	return existing, nil
}

// MigrateUser moves a user from sourceRealm to targetRealm, preserving
// sub, email, name, attributes and required actions (§8.3, RP-3 and
// RP-4's way back).
//
// Credentials do not move (HLD v1.59 gap G-2): the Admin API never returns
// a credential's secret (password hash, TOTP seed), and WebAuthn keys are
// bound to the source realm's relying party. The migrated user therefore
// gets UPDATE_PASSWORD, plus CONFIGURE_TOTP when they had an authenticator
// app and webauthn-register when they had a passkey, and sets them up
// again in the target realm (the caller emails the welcome link).
// webauthnReenrollRequired reports the passkey case.
//
// Keycloak's user id is a global primary key across realms (an import of
// an id that still exists in another realm 409s, confirmed empirically),
// so the source user must be deleted before the import. If the import then
// fails, the source user is restored (same id, no credentials), so a failed
// conversion never loses a user: a retry finds them in the source realm
// again. A lost import response is detected by reading the target back.
func (a *Admin) MigrateUser(ctx context.Context, sourceRealm, targetRealm string, keycloakUserID uuid.UUID) (webauthnReenrollRequired bool, err error) {
	ctx, done := a.begin(ctx, "migrate_user")
	defer func() { done(err) }()

	tok, err := a.token(ctx)
	if err != nil {
		return false, errors.Join(wrapErr("migrate_user: token", err), port.ErrTargetUntouched)
	}
	src, err := a.client.GetUserByID(ctx, tok, sourceRealm, keycloakUserID.String())
	if err != nil {
		return false, errors.Join(wrapErr("migrate_user: get_user", err), port.ErrTargetUntouched)
	}
	creds, err := a.client.GetCredentials(ctx, tok, sourceRealm, keycloakUserID.String())
	if err != nil {
		return false, errors.Join(wrapErr("migrate_user: get_credentials", err), port.ErrTargetUntouched)
	}
	// GetUserByID carries no role mappings, and an import without them
	// would drop requires-mfa — which the MFA browser flow now depends on.
	// requires-mfa is the only realm role this service manages; it exists
	// in every realm it owns (initRealm), so it is the only one carried.
	holdsMFA, err := a.hasRealmRole(ctx, tok, sourceRealm, keycloakUserID)
	if err != nil {
		return false, errors.Join(wrapErr("migrate_user: get_roles", err), port.ErrTargetUntouched)
	}

	var actions []string
	if src.RequiredActions != nil {
		actions = append(actions, *src.RequiredActions...)
	}
	addAction := func(a string) {
		if !slices.Contains(actions, a) {
			actions = append(actions, a)
		}
	}
	addAction("UPDATE_PASSWORD")
	webauthnReenroll := false
	for _, c := range creds {
		if c.Type == nil {
			continue
		}
		switch *c.Type {
		case "otp":
			addAction("CONFIGURE_TOTP")
		case "webauthn", "webauthn-passwordless":
			webauthnReenroll = true
			addAction("webauthn-register")
		}
	}
	var roles *[]string
	if holdsMFA {
		roles = &[]string{RequiresMFARoleName}
	}
	target := *src
	target.ID = gocloak.StringP(keycloakUserID.String()) // sub
	target.Credentials = nil
	target.RequiredActions = &actions
	target.RealmRoles = roles

	// A restored user has lost their credentials too (the delete took
	// them), so they need the same set-up actions as a migrated one.
	restore := target

	// From the delete on, a cancelled caller (a request deadline) must not
	// stop half-way and leave the user in neither realm: the delete, the
	// import and its recovery run on a context detached from the caller,
	// bounded on its own.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), cleanupTimeout)
	defer cancel()

	// Sign the user out of sourceRealm first (G-3: only this user, never
	// the whole realm). Best-effort: the delete below ends their sessions
	// anyway. Done here, right before the delete, so a migration that fails
	// earlier does not sign anyone out.
	if err := a.client.LogoutAllSessions(ctx, tok, sourceRealm, keycloakUserID.String()); err != nil && !isNotFound(err) {
		a.log.Warn("migrate user: revoke source sessions failed (non-fatal, the delete ends them)", map[string]any{"user_id": keycloakUserID.String(), "realm": sourceRealm, "error": err.Error()})
	}
	// isNotFound-tolerant like the sibling deletes in this file: the retry
	// transport can replay a DELETE whose first attempt succeeded but whose
	// response was lost, and that replay 404s.
	if err := a.client.DeleteUser(ctx, tok, sourceRealm, keycloakUserID.String()); err != nil && !isNotFound(err) {
		// No import was attempted, so the target holds nothing of this user.
		return false, errors.Join(wrapErr("migrate_user: delete_source", err), port.ErrTargetUntouched)
	}
	if importErr := a.partialImportUser(ctx, tok, targetRealm, target); importErr != nil {
		// The recovery gets a fresh budget of its own: a slow, retried import
		// can use up the first one, and the user is now in neither realm
		// until the read-back or the restore lands.
		ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), cleanupTimeout)
		defer cancel()
		if _, getErr := a.client.GetUserByID(ctx, tok, targetRealm, keycloakUserID.String()); getErr == nil {
			// The import landed; only its response was lost.
			return webauthnReenroll, nil
		}
		if restoreErr := a.partialImportUser(ctx, tok, sourceRealm, restore); restoreErr != nil {
			a.log.Error("migrate user: import failed and the source user could not be restored", map[string]any{
				"user_id": keycloakUserID.String(), "source_realm": sourceRealm, "target_realm": targetRealm,
				"import_error": importErr.Error(), "restore_error": restoreErr.Error(),
			})
			return false, wrapErr("migrate_user: partial_import (source restore also failed)", importErr)
		}
		return false, errors.Join(wrapErr("migrate_user: partial_import (source user restored)", importErr), port.ErrSourceUserRestored, port.ErrTargetUntouched)
	}
	return webauthnReenroll, nil
}

// partialImportUser calls POST /admin/realms/{realm}/partialImport with a
// single user, ifResourceExists=FAIL so a genuine id collision surfaces as
// an error rather than silently overwriting an unrelated user.
func (a *Admin) partialImportUser(ctx context.Context, tok, realm string, user gocloak.User) error {
	body := map[string]any{
		"ifResourceExists": "FAIL",
		"users":            []gocloak.User{user},
	}
	resp, err := a.client.GetRequestWithBearerAuth(ctx, tok).
		SetBody(body).
		Post(a.cfg.BaseURL + "/admin/realms/" + realm + "/partialImport")
	if err != nil {
		return err
	}
	if resp.IsError() {
		return fmt.Errorf("partialImport: unexpected status %d: %s", resp.StatusCode(), resp.String())
	}
	var result struct {
		Overwritten int `json:"overwritten"`
		Added       int `json:"added"`
		Skipped     int `json:"skipped"`
		Results     []struct {
			Action       string `json:"action"`
			ResourceType string `json:"resourceType"`
			ResourceName string `json:"resourceName"`
		} `json:"results"`
	}
	if err := json.Unmarshal(resp.Body(), &result); err != nil {
		return fmt.Errorf("partialImport: decode response: %w", err)
	}
	if result.Added != 1 {
		return fmt.Errorf("partialImport: expected 1 user added, got added=%d skipped=%d overwritten=%d (body: %s)",
			result.Added, result.Skipped, result.Overwritten, resp.String())
	}
	return nil
}

// usersByTenantAttribute lists every user in realmName carrying tenant_id
// == tenantID (used for shared-trial suspend/expiry/hard-delete — never
// touches the shared realm itself, RP-INV-2/§8.12).
//
// Paged: Keycloak's users endpoint returns at most `max` users (100 when
// unset), so a single call silently missed every user past the first
// page — a conversion moved only 100 of a larger tenant's users.
func (a *Admin) usersByTenantAttribute(ctx context.Context, tok, realmName string, tenantID uuid.UUID) ([]*gocloak.User, error) {
	q := fmt.Sprintf("tenant_id:%s", tenantID.String())
	var all []*gocloak.User
	for first := 0; ; first += usersPageSize {
		page, err := a.client.GetUsers(ctx, tok, realmName, gocloak.GetUsersParams{
			Q: &q, First: gocloak.IntP(first), Max: gocloak.IntP(usersPageSize),
		})
		if err != nil {
			return nil, err
		}
		all = append(all, page...)
		if len(page) < usersPageSize {
			return all, nil
		}
	}
}

// usersPageSize is the page size for usersByTenantAttribute.
const usersPageSize = 100

// ListUsersByTenant returns the Keycloak user IDs carrying tenant_id
// (§8.3 — enumerates trial users to migrate at conversion).
func (a *Admin) ListUsersByTenant(ctx context.Context, realmName string, tenantID uuid.UUID) (userIDs []uuid.UUID, err error) {
	ctx, done := a.begin(ctx, "list_users_by_tenant")
	defer func() { done(err) }()

	tok, err := a.token(ctx)
	if err != nil {
		return nil, wrapErr("list_users_by_tenant: token", err)
	}
	users, err := a.usersByTenantAttribute(ctx, tok, realmName, tenantID)
	if err != nil {
		// A 404 on this endpoint specifically means the realm itself is
		// absent — a realm that exists but matches zero users returns 200
		// with an empty list, never a 404 — so this is a reliable signal,
		// not ambiguous with "no matching users". Surfaced as a
		// distinguishable domain code (rather than the generic
		// ErrKeycloakUnavailable every other wrapErr call produces here)
		// so a caller like RevertConversion can tell "the realm is
		// genuinely gone — I must be resuming a retry whose earlier
		// attempt already deleted it" apart from a real outage.
		if isNotFound(err) {
			return nil, domain.NewError(domain.ErrTenantRealmNotFound, "keycloak realm not found").WithDetails(map[string]any{"realm": realmName})
		}
		return nil, wrapErr("list_users_by_tenant", err)
	}
	ids := make([]uuid.UUID, 0, len(users))
	for _, u := range users {
		if u.ID == nil {
			continue
		}
		id, err := uuid.Parse(*u.ID)
		if err != nil {
			continue
		}
		ids = append(ids, id)
	}
	return ids, nil
}

// DisableUsersInRealm disables every user tagged with tenantID's
// tenant_id attribute in realmName (used for a trial tenant's suspend,
// since the shared realm itself is never disabled).
func (a *Admin) DisableUsersInRealm(ctx context.Context, realmName string, tenantID uuid.UUID) (err error) {
	ctx, done := a.begin(ctx, "disable_users")
	defer func() { done(err) }()

	tok, err := a.token(ctx)
	if err != nil {
		return wrapErr("disable_users: token", err)
	}
	users, err := a.usersByTenantAttribute(ctx, tok, realmName, tenantID)
	if err != nil {
		return wrapErr("disable_users: list", err)
	}
	for _, u := range users {
		u.Enabled = gocloak.BoolP(false)
		if err := a.client.UpdateUser(ctx, tok, realmName, *u); err != nil {
			return wrapErr("disable_users: update", err)
		}
	}
	return nil
}

// EnableUsersInRealm re-enables every user tagged with tenantID's
// tenant_id attribute in realmName.
func (a *Admin) EnableUsersInRealm(ctx context.Context, realmName string, tenantID uuid.UUID) (err error) {
	ctx, done := a.begin(ctx, "enable_users")
	defer func() { done(err) }()

	tok, err := a.token(ctx)
	if err != nil {
		return wrapErr("enable_users: token", err)
	}
	users, err := a.usersByTenantAttribute(ctx, tok, realmName, tenantID)
	if err != nil {
		return wrapErr("enable_users: list", err)
	}
	for _, u := range users {
		u.Enabled = gocloak.BoolP(true)
		if err := a.client.UpdateUser(ctx, tok, realmName, *u); err != nil {
			return wrapErr("enable_users: update", err)
		}
	}
	return nil
}

// HardDeleteUsersInRealm hard-deletes every user carrying tenant_id
// (RP-C2 PII scrub, §15.2).
func (a *Admin) HardDeleteUsersInRealm(ctx context.Context, realmName string, tenantID uuid.UUID) (err error) {
	ctx, done := a.begin(ctx, "hard_delete_users")
	defer func() { done(err) }()

	tok, err := a.token(ctx)
	if err != nil {
		return wrapErr("hard_delete_users: token", err)
	}
	users, err := a.usersByTenantAttribute(ctx, tok, realmName, tenantID)
	if err != nil {
		return wrapErr("hard_delete_users: list", err)
	}
	for _, u := range users {
		if u.ID == nil {
			continue
		}
		if err := a.client.DeleteUser(ctx, tok, realmName, *u.ID); err != nil && !isNotFound(err) {
			return wrapErr("hard_delete_users: delete", err)
		}
	}
	return nil
}

// DeleteUser is idempotent — deleting an absent user succeeds (RP-15).
func (a *Admin) DeleteUser(ctx context.Context, realmName string, keycloakUserID uuid.UUID) (err error) {
	ctx, done := a.begin(ctx, "delete_user")
	defer func() { done(err) }()

	tok, err := a.token(ctx)
	if err != nil {
		return wrapErr("delete_user: token", err)
	}
	if err := a.client.DeleteUser(ctx, tok, realmName, keycloakUserID.String()); err != nil && !isNotFound(err) {
		return wrapErr("delete_user", err)
	}
	return nil
}

// RevokeUserSessions logs out and invalidates every session/token for
// keycloakUserID (RP-16). Idempotent — no active sessions is a no-op.
func (a *Admin) RevokeUserSessions(ctx context.Context, realmName string, keycloakUserID uuid.UUID) (err error) {
	ctx, done := a.begin(ctx, "revoke_sessions")
	defer func() { done(err) }()

	tok, err := a.token(ctx)
	if err != nil {
		return wrapErr("revoke_sessions: token", err)
	}
	if err := a.client.LogoutAllSessions(ctx, tok, realmName, keycloakUserID.String()); err != nil && !isNotFound(err) {
		return wrapErr("revoke_sessions", err)
	}
	return nil
}
