# Request Flows, Concurrency & GDPR

## Cross-Cutting Discipline: Keycloak-Effect-First, Then Local Commit (§9.1)

Every provisioning/lifecycle mutation in this service follows the same shape, visible in every method in `provisioning_service.go` and `lifecycle_service.go`:

1. `idempotency.Begin(ctx, key, tenantID, operation)` — if an existing row is found, either replay its `succeeded` result or return `409 operation_in_progress`.
2. Call Keycloak **first**, entirely **outside** any Postgres transaction.
3. Only on Keycloak success, open `tx.RunInTx(...)` and, in one transaction: update/insert the local row (`tenant_realms`, `keycloak_idp_configs`, etc.) **and** `Enqueue` the produced event(s) via the transactional outbox.
4. On any failure at step 2, call `failIdempotency` (best-effort, logged not propagated) and return the error — no local row is ever written.
5. On success, marshal the result and `idempotency.Complete(ctx, key, body)`.

This ordering means a failed Keycloak call never leaves a phantom local row, and a failed local commit (rare — same-process Postgres write) never claims a Keycloak-side effect that didn't happen, since the local write always follows the Keycloak effect in program order, never the reverse.

## Compensating Teardown (§9.3)

Multi-step Keycloak sequences (`ProvisionDirect`, `Convert`) call `bestEffortDeleteRealm` (→ `KeycloakAdmin.DeleteRealmIfExists`, itself idempotent) if a **later** step in the same sequence fails, tearing down the realm created by an **earlier** step in that same call:

- `ProvisionDirect`: realm created → OIDC client registration fails → delete the realm. Realm created → clients registered → admin user creation fails → delete the realm.
- `Convert`: realm created → OIDC registration fails → delete the realm (`ErrConversionFailed`). Realm created → clients registered → listing trial users fails → delete the realm. Realm created → clients registered → users listed → a `MigrateUser` call fails partway through the loop → delete the (new) dedicated realm — **the shared realm is untouched**, and any users already migrated by earlier loop iterations stay migrated (`MigrateUser`'s own semantics delete the source as part of the copy, so a retry with the same `Idempotency-Key` re-lists whatever remains in the shared realm on the next attempt and continues from there — the operation is naturally resumable, not just retryable-from-scratch).

Teardown failures are logged, not escalated — an orphaned partially-created realm is caught by manual cleanup or a future reconciler pass, never by blocking the caller's error response.

## §2.5: Platform-Automation Mint Sequence (RP-17, shared by RP-1/RP-2/RP-3/RP-4, EXT-6)

`mintPlatformAutomation(idempotencyKey, tenantID, realmName, clientID)` is one more Keycloak-effect step, always run before the caller's own `RunInTx`, under the same compensating-teardown rules as the steps around it in each flow:

```
sub, created := Keycloak.CreateServiceAccountClient(realmName, clientID, TokenService.JWKSURLFor(tenant_id))
                                                                     -- client-jwt + jwks.url auth (EXT-6),
                                                                        not client-secret; created=false when
                                                                        this resumed an already-existing client
                                                                        (found up front, or after our own
                                                                        lost-response 409) -- its auth config is
                                                                        (re-)applied via ensureClientJWTAuth
                                                                        either way, GET-then-PUT the full
                                                                        representation, skipped if already correct
TokenService.RegisterPrincipal(tenant_id, sub, clientID)          -- TS-4 -> principal_id
  fail -> if created: Keycloak.DeleteServiceAccountClientIfExists(realmName, clientID)  -- never for a resumed client
          return err
TokenService.IssueOrRotateCredential(tenant_id, principal_id, {
  rotation_id: deterministic-from(idempotencyKey)                 -- so a retry of the same attempt
})                                                                 -- TS-1 -> private key, discarded immediately
                                                                     (lands on TS-1's own idempotent replay
                                                                      path instead of a fresh rotation)
  fail -> if created: Keycloak.DeleteServiceAccountClientIfExists(realmName, clientID)  -- same created-only gate
          return err
-- no Keycloak-side apply step: Keycloak fetches the JWKS lazily on the client's first real use (EXT-6)
```
`clientID` is the literal `"platform-automation"` for a dedicated realm (RP-2, RP-3 post-conversion) or `"platform-automation-" + tenant_id` for the shared trial realm (RP-1, RP-4 on revert — a shared realm cannot hold two clients named identically). The returned `principal_id`/`clientID` are set on the `tenant_realms` row written in that flow's own `RunInTx` (`service_account_principal_id`/`service_account_keycloak_client_id`). A failure anywhere in this sequence propagates through the caller's existing failure branch — RP-1's (no realm-level teardown, so the `created`-gated client delete above is what prevents an orphan), RP-2's (`bestEffortDeleteRealm`), RP-3's (`bestEffortDeleteRealm` gated by `realmMayHaveMigratedUsers`, placed right after `RegisterOIDCClients` succeeds so it never runs after user migration begins), or RP-4's (no local commit, `502 conversion_failed`).

**Known, accepted gap.** If `RegisterPrincipal` succeeds (Token Service's carry-over now points the principal at this fresh client) but `IssueOrRotateCredential` then fails, the `created`-gated cleanup above deletes that same client — Token Service is left believing the principal's `keycloak_client_id` points at a now-deleted client, with no API for this service to revert the carry-over. Self-heals on the next successful retry of the same Idempotency-Key (the retry's own `RegisterPrincipal` re-points the principal at whatever it mints); persists indefinitely only if no retry ever happens.

**RP-3's success additionally retires the old client; RP-4's re-mints one.** Once `Convert` commits, it best-effort deletes the tenant's now-stale shared-realm client (`DeleteServiceAccountClientIfExists`, reading the row's *persisted* `ServiceAccountKeycloakClientID` rather than re-deriving the name by convention). `RevertConversion` deletes the dedicated realm as part of undoing a conversion, which takes that realm's client down with it — so it calls `mintPlatformAutomation` again to mint a fresh one back in the shared realm before its own commit (see RP-4 below).

**The automation principal's `sub` changes on every re-mint, and `principal_id` doesn't.** Each RP-3/RP-4 mint creates a new Keycloak service-account user in another realm, so it gets a new `sub`. Unlike `MigrateUser`'s human users, Keycloak can't pin a service-account user's `sub`, and the prior user dies with its client or realm. Token Service's TS-4 carry-over overwrites `principal_sub` on the same `principal_id` and re-emits `ServiceAccountRegistered`. Key rotation (TS-1 + RP-17) never touches the client or its user, so it never changes the `sub`. Consumers that record the automation actor long-term, like the Workflow Service's connector callbacks, read it through Token Service's TS-6 and keep `principal_id` (Token Service LLD TS-D17). They don't query this service.

## RP-1: Trial Provisioning

```
POST /tenants/provision-trial {tenant_id, tenant_name, tenant_slug, admin_email, admin_name, hashed_password_seed?, plan,
                               terms_acceptance{version, accepted_at, ip_address, user_agent}}
  -- handler: plan must be starter|pro|enterprise (400 INVALID_REQUEST), same as RP-2
  -- handler: terms_acceptance required; version [A-Za-z0-9._-]{1,32}, accepted_at RFC 3339, ip_address IPv4/IPv6,
     user_agent 1-512 bytes no control chars (400 INVALID_REQUEST) — same on RP-2 (LLD v1.41, RP-D17)
  idempotency.Begin(key, tenant_id, "provision_trial")
    found + succeeded -> replay   (before the accepted_at window check, so a replay still works after 24h)
    found + other     -> 409 operation_in_progress
  terms.Validate(now): accepted_at within [now-24h, now+10m] -> else failIdempotency, 400 INVALID_REQUEST
  Keycloak.CreateTrialUser(email, full_name, tenant_id, seed, email_verified=false)
    -> stamps tenant_id attribute on the user, triggers VERIFY_EMAIL
    -> 409 user_email_conflict (§9.2, lost-response retry of THIS request, or a genuine conflict):
         resolveUserCreateConflict: Keycloak.FindUserByEmail(realm, email)
           existing.tenant_id == tenant_id -> resume with existing.id (idempotent success, no failure)
           else / lookup fails             -> failIdempotency, return the ORIGINAL 409 unchanged
    -> any other failure -> failIdempotency, return err
  Keycloak.AssignRequiresMFA(sharedRealm, kcUserID)   -- owner holds requires-mfa from creation (LLD rev 1.58, RP-D33, A4); assign-if-absent; fail -> failIdempotency, return err (no realm teardown)
  mintPlatformAutomation(key, tenant_id, "trial", "platform-automation-"+tenant_id)   -- §2.5, RP-17
    -> fail -> failIdempotency, return err (nothing else to tear down)
  RunInTx:
    tenant_realms.Upsert{tenant_id, realm_name:"trial", strategy:"shared", status:"active",
      service_account_principal_id, service_account_keycloak_client_id}
    pending_audit_entries.EnqueueOnce("TermsAccepted:<tenant_id>:<keycloak_user_id>:<version>",
      legal.terms.accepted{actor:user/<sub>, target:tenant/<tenant_id>, occurred_at:accepted_at, ip_address, user_agent,
      metadata{terms_version, accepted_at, signup_type:"trial", plan}})   -- ON CONFLICT DO NOTHING; never on the bus
    outbox.Enqueue(TenantIdentityProvisioned{tenant_id, owner_user_id:keycloak_user_id, slug, name, plan,
      signup_type:"trial", realm:"trial", realm_type:"shared"})   -- BFF-2 backstop, RP-1's only event (RP-D16)
  idempotency.Complete(key, marshaled result)
  -> 201 {tenant_id, realm:"trial", strategy:"shared", keycloak_user_id, email_verification_sent:true}
```

## RP-2: Direct-Paid Provisioning

```
POST /tenants/provision-direct {..., billing_subscription_id, terms_acceptance}   -- terms validated exactly as RP-1
  realmName := "tenant-" + tenant_slug
  shard := selectShard()  -- least-loaded of the configured shardIDs, ties broken lexicographically for
                             deterministic behavior under concurrent placements
  Keycloak.CreateRealmFromTemplate(realmName, "v1")           -- fail -> failIdempotency, return err (no teardown needed, nothing created yet)
  Keycloak.RegisterOIDCClients(realmName, tenant_slug)        -- fail -> bestEffortDeleteRealm(realmName), failIdempotency, return err
  kcUserID := Keycloak.CreateInvitedUser(realmName, {..., RequiredActions:["VERIFY_EMAIL"]})   -- sub kept for TenantIdentityProvisioned
    -- 409 user_email_conflict (§9.2) -> resolveUserCreateConflict(realmName, email, tenant_id) BEFORE any teardown:
         existing.tenant_id == tenant_id -> resume in place (realm/OIDC clients from this same attempt kept, no teardown)
         else / lookup fails             -> bestEffortDeleteRealm, failIdempotency, return the ORIGINAL 409 unchanged
    -- any other failure -> bestEffortDeleteRealm, failIdempotency, return err
  Keycloak.AssignRequiresMFA(realmName, kcUserID)   -- rev 1.58, RP-D33; fail -> bestEffortDeleteRealm(realmName), failIdempotency, return err
  mintPlatformAutomation(key, tenant_id, realmName, "platform-automation")   -- §2.5, RP-17
    -- fail -> bestEffortDeleteRealm(realmName), failIdempotency, return err
  RunInTx:
    tenant_realms.Upsert{tenant_id, realm_name:realmName, strategy:"dedicated", keycloak_shard:shard, status:"active", converted_at:now(),
      service_account_principal_id, service_account_keycloak_client_id}
    pending_audit_entries.EnqueueOnce("TermsAccepted:<tenant_id>:<kcUserID>:<version>", legal.terms.accepted{..., signup_type:"direct_paid"})
    outbox.Enqueue(TenantIdentityProvisioned{tenant_id, owner_user_id:kcUserID, slug, name, plan,
      signup_type:"direct_paid", realm, realm_type:"dedicated"})   -- BFF-2 backstop, first (RP-D16)
    outbox.Enqueue(TenantRealmReady{tenant_id, realm, keycloak_shard, oidc_clients})
    outbox.Enqueue(DirectPaidSignup{tenant_id, realm, direct_signup:true})
    outbox.Enqueue(TenantConverted{tenant_id, realm, plan, billing_subscription_id?, users_migrated:0, direct_signup:true})
  -> 201 {tenant_id, realm, strategy:"dedicated", keycloak_shard, oidc_clients, keycloak_user_id, email_verification_sent:true}
```

Note `selectShard` reads `CountsByShard` from the **local mirror** of `tenant_realms` (this service is the single writer to Keycloak, so its own local count is authoritative without a live Keycloak query, §9.5). The count is cross-tenant, so it goes through `port.ShardLoads`, wired to the **sysPool** repository (`WithShardLoads`, LLD v1.47). On the app pool the caller's tenant GUC would hide every other tenant's realm and log RLS violations; unwired, placement fails.

## RP-3: Trial → Dedicated Conversion (with user migration)

**Detached execution (rev 1.21).** Conversion is O(users) Keycloak calls (LLD §11.1: p95 ≤ 8s + ~0.3s/user), so it can outrun the 30s request deadline. After `Begin` claims the key, `Convert` runs the body (`convertClaimed`) on a context detached from the request, bounded by `CONVERT_TIMEOUT` (10m). If the request is done first, the caller gets `409 operation_in_progress` and retries with the same key; the conversion keeps going and the retry replays its stored result. In-flight conversions are tracked (`ProvisioningService.Drain`) and drained at shutdown in parallel with HTTP. Cancelling half-way through the user migration would leave a partially-migrated realm. Compensating teardown everywhere (`bestEffortDeleteRealm`, client and secret deletes) runs on `compensationContext` (detached, 30s), and the ledger's `Fail`/`Complete` run detached too. A crashed execution's key is reclaimed after `IDEMPOTENCY_IN_PROGRESS_LEASE` (15m > `CONVERT_TIMEOUT`).

```
POST /tenants/:id/convert {plan, billing_subscription_id, payment_method_id (accepted, never stored/used — PCI/Billing domain)}
  current := tenant_realms.FindByTenantID(tenant_id)
  current.Strategy != "shared" -> 409 realm_already_dedicated
  current.TenantSlug == nil -> 409 realm_name_unavailable (no Keycloak call)
  slug := *current.TenantSlug   -- recorded at RP-1/RP-2 (RP-D20, LLD rev 1.46); Convert's body carries none
  realmName := "tenant-" + slug   -- CreateRealmFromTemplate sets only rep.Realm to this, never Keycloak's
                                     internal REALM.ID PK (VARCHAR(36), LLD rev 1.6)
  realmOwners.DedicatedRealmOwner(realmName)   -- sysPool, cross-tenant: another live tenant holds the name
                                                  -> 409 realm_name_unavailable; lookup error -> fail
  shard := selectShard()
  realmMayHaveMigratedUsers := false
  Keycloak.CreateRealmFromTemplate(realmName, "v1")
    conflict (ErrRealmAlreadyDedicated) -> realmName is this tenant's slug, no other tenant holds it (checked
                                            above) and current.Strategy is still "shared", so this can only be my OWN earlier partial
                                            attempt's realm -- resume against it, realmMayHaveMigratedUsers = true
    any other failure -> failIdempotency, return err (nothing created yet, no teardown needed)
  Keycloak.RegisterOIDCClients(realmName, slug)
    fail -> if !realmMayHaveMigratedUsers: bestEffortDeleteRealm(realmName); 502 conversion_failed
  mintPlatformAutomation(key, tenant_id, realmName, "platform-automation")   -- §2.5, RP-17 — "carries across":
    fail -> if !realmMayHaveMigratedUsers: bestEffortDeleteRealm(realmName); 502 conversion_failed
                                            re-registers the SAME Token Service principal (TS-4 carry-over
                                            upsert) against the new dedicated-realm client's new sub — placed
                                            here, before migration starts, so a failure can still safely
                                            trigger teardown
  sourceUsers := Keycloak.ListUsersByTenant(current.RealmName, tenant_id)
    fail -> if !realmMayHaveMigratedUsers: bestEffortDeleteRealm(realmName); 502 conversion_failed
  for each uid in sourceUsers:
    reenroll := Keycloak.MigrateUser(current.RealmName, realmName, uid)
      fail -> if !realmMayHaveMigratedUsers: bestEffortDeleteRealm(realmName)   -- see §9.3: once a user has
                                                                                    actually been migrated,
                                                                                    the realm must never be
                                                                                    torn down again
              502 conversion_failed
    reenroll -> webauthnReenroll++   -- realmMayHaveMigratedUsers is set BEFORE each MigrateUser call (the user may sit only in realmName even on error)
  RunInTx:
    current.{Strategy:"dedicated", RealmName:realmName, KeycloakShard:shard, Status:"active", ConvertedAt:now()}
    tenant_realms.Update(current)
    outbox.Enqueue(TenantRealmReady{...})
    outbox.Enqueue(TenantConverted{..., users_migrated:len(sourceUsers), direct_signup:false})
  idempotency.Complete(key, result)
  go { awaitWorkspaceRealm(slug, realmName)           -- poll O&M PUB-1 every 2s until it names realmName; ≤ CONVERT_EMAIL_REALM_SWITCH_WAIT (5m), stops at Drain (RP-D27)
       emailMigratedUsers(realmName, tenant_id, slug) } -- background (Drain waits), best-effort: UPDATE_PASSWORD execute-actions email, InvitationLifespan
  -> 200 {tenant_id, realm, strategy:"dedicated", keycloak_shard, oidc_clients, users_migrated, webauthn_reenroll_required, shared_sessions_terminated}
```

`MigrateUser` (in `internal/adapter/outbound/keycloak/`, not itself part of this service-layer flow but the mechanism the loop above calls per user) recreates the user in the target realm preserving the Keycloak `sub` (via the `partialImport` admin endpoint — the standard create-user endpoint ignores a caller-specified ID), signs the user out of the source realm right before deleting them there (G-3: only this user), carries `requires-mfa`, and copies **no** credential (HLD G-2): the Admin API never returns a secret (password hash, TOTP seed), and WebAuthn credentials are bound to the origin/realm they enrolled against. Instead the user gets `UPDATE_PASSWORD`, plus `CONFIGURE_TOTP` if they had an authenticator app and `webauthn-register` if they had a passkey, prior required actions kept. After the commit and `Complete`, `emailMigratedUsersAsync` sends every user of the tenant in the new realm an execute-actions email (`UPDATE_PASSWORD`, `/t/<slug>/` link) in the background — best-effort; RP-4 does the same on the way back. RP-3 first waits until O&M's PUB-1 resolves the slug to the new realm (it switches when O&M processes `TenantRealmReady`), so a link clicked at once never opens the old trial realm; after `CONVERT_EMAIL_REALM_SWITCH_WAIT` or at shutdown it sends anyway (RP-D27). RP-4 waits the same way for PUB-1 to name the shared realm again (O&M resets it on `TrialReactivated`, LLD §16 RP-14, resolved). The emails are not durable: a crash or a cut-short shutdown after the commit loses some, and durable delivery is deferred to the planned Notification Service (LLD RP-D26, open item RP-13). A user restored after a failed import (`port.ErrSourceUserRestored`) is emailed a set-password link. A resumed RP-3 calls `ConvergeRealm` on the existing realm before importing; `CreateRealmFromTemplate` itself leaves an existing realm untouched. `ListUsersByTenant` pages through every user. Because Keycloak's user ID is a **global** primary key across every realm in the deployment, the source user is deleted from the source realm *before* being recreated with the same ID in the target realm — a same-ID user cannot exist in two realms simultaneously. That delete is `isNotFound`-tolerant (matching every sibling delete in the same file): `retryTransport` can transparently retry a lost-response DELETE that actually succeeded, and without that tolerance the retry's 404 would abort the migration after the source user was already gone and never created in the target. If the import itself fails, `MigrateUser` reads the target back (a lost response counts as done) and otherwise restores the source user with the same id, so a failed conversion never loses a user and the retry finds them in the shared realm again.

**§9.3 correctness fix — compensating teardown must never destroy an already-migrated user.** `bestEffortDeleteRealm` only ever runs while `realmMayHaveMigratedUsers` is still false — i.e. before `MigrateUser` has succeeded even once in this attempt, *and* before a resumed attempt's `CreateRealmFromTemplate` conflict has proven an earlier attempt already got that far. `MigrateUser` deletes each user from the source realm before creating them in the target, so once one user has been migrated, the target realm holds a user that exists nowhere else — deleting the realm at that point would be permanent, unrecoverable data loss, not a rollback. A retry with the same `Idempotency-Key` naturally resumes: the deterministic `realmName` collision is tolerated as proof of the earlier attempt, and a fresh `ListUsersByTenant` picks up only whatever remains in the shared realm.

## RP-4: Revert Conversion

**Billing only, and detached (LLD rev 1.57, RP-D30/RP-D31).** `RequireCommercialSystem` admits only `commercial-system` (`iam-system` → `403`; the chart's `-rp4-billing-only` Istio DENY policy refuses every other principal). Once the key is claimed the body below (`revertConversionClaimed`) runs on `context.WithoutCancel` bounded by `CONVERT_TIMEOUT`, exactly as RP-3: a request that ends first gets `409 operation_in_progress` and the retry replays the stored result; refused while draining; a panic fails the key; `Drain` waits for it. The body's `reason` is discarded unread.

```
POST /tenants/:id/revert-conversion
  current.Strategy != "dedicated" -> 400 invalid_request
  now - current.ConvertedAt > revertWindowDays*24h -> 409 revert_window_expired {converted_at}
  dedicatedRealm := current.RealmName
  sourceUsers := Keycloak.ListUsersByTenant(dedicatedRealm, tenant_id)
    ErrTenantRealmNotFound -> the dedicated realm is already gone even though the local row still says
                               "dedicated" -- can only mean an earlier attempt with this same
                               Idempotency-Key already migrated every user and deleted the realm (§9.1
                               Keycloak-effect-first) but failed before the local commit below landed;
                               resume straight to the local commit, skip migration/delete entirely
    any other failure -> 502 conversion_failed
  else:
    for each uid: Keycloak.MigrateUser(dedicatedRealm, sharedRealm, uid)     -- fail -> 502 conversion_failed
    Keycloak.DeleteRealmIfExists(dedicatedRealm)
  -- §2.5: the dedicated realm just torn down took its platform-automation client with it, so re-mint
  -- one back in the shared realm before committing -- symmetric with Convert's mint-on-the-way-in
  principalID := mintPlatformAutomation(key, tenant_id, sharedRealm, "platform-automation-"+tenant_id)
    fail -> 502 conversion_failed, no local commit
  RunInTx:
    current.{Strategy:"shared", RealmName:sharedRealm, KeycloakShard:nil, ConvertedAt:nil, TrialEndsAt:now()+newTrialDurationDays, Status:"active",
              ServiceAccountPrincipalID:principalID, ServiceAccountKeycloakClientID:"platform-automation-"+tenant_id}
    tenant_realms.Update(current)
    outbox.Enqueue(TrialReactivated{tenant_id, new_trial_ends_at, reason:"conversion_revert"})
  idempotency.Complete(key, result)
  go { awaitWorkspaceRealm(slug, sharedRealm)           -- O&M resets PUB-1 on TrialReactivated (RP-D27; LLD §16 RP-14)
       emailMigratedUsers(sharedRealm, tenant_id, slug) } -- background (Drain waits), best-effort
  -> 200 {tenant_id, realm:"trial", strategy:"shared"}
```

**Correctness fix — a local-commit failure after a successful realm delete must not permanently strand the tenant.** Before this fix, `DeleteRealmIfExists` ran unconditionally and unwrapped; if it succeeded but the subsequent `RunInTx` failed (an ordinary DB hiccup), the local row was left claiming `Strategy=dedicated` against a realm that no longer existed in Keycloak, and every retry's `ListUsersByTenant` hard-failed against the absent realm forever — the tenant could neither revert nor convert without an operator manually fixing the row. `Admin.ListUsersByTenant` now returns a distinguishable `ErrTenantRealmNotFound` on a 404 (reliable here — a realm that exists but matches zero users returns `200` with an empty list, never `404`), which `RevertConversion` treats as the resume signal above.

**Design gap fix (§2.5) — a reverted tenant used to keep pointing at a dead client.** `DeleteRealmIfExists` above deletes the dedicated realm's `platform-automation` client along with everything else in it, but nothing used to update `tenant_realms.service_account_principal_id`/`service_account_keycloak_client_id` afterward — the row kept claiming a client/realm that no longer existed anywhere, and RP-17 (`RefreshServiceAccountKeys`) would silently no-op against it instead of surfacing the missing credential. `RevertConversion` now calls the same `mintPlatformAutomation` helper RP-1/RP-2/RP-3 use, minting a fresh tenant-scoped client back in the shared realm and carrying the Token Service principal over to it, before its own commit.

## RP-6/RP-7: IdP Configuration Under the §11.6 Gate

```
PUT /tenants/:id/idp {idp_alias, protocol, display_name, config{non-secret}, secret, acknowledgements[]}
  !idp_alias matches ^[a-zA-Z0-9_-]{1,64}$ -> 400 invalid_request   -- checked BEFORE idempotency.Begin; see below
  idempotency.Begin(key, tenant_id, "configure_idp")
    found + succeeded -> replay
    found + other     -> 409 operation_in_progress
  realm := tenant_realms.FindByTenantID(tenant_id)
  realm.IsOffboarded() -> failIdempotency, 409 tenant_offboarded
  realm.Strategy != "dedicated" -> failIdempotency, 409 idp_requires_dedicated_realm
  validation := ValidateIdpConfig(protocol, config, acknowledgements)  -- §11.6 checklist, see below
  keycloak_idp_config_validations.Insert(tenant_id, idp_alias, ValidatorVersion, outcome, per-check results, acks)
    (best-effort — a failure to record is logged WARN, not propagated)
  outcome == failing        -> failIdempotency, 400 idp_region_portability_failed {failed_checks, warnings}
  outcome == warnings_only  -> failIdempotency, 422 idp_warnings_unacknowledged {warnings}
  -- else (pass, or warnings_only fully acknowledged):
  isNewConfig := keycloak_idp_configs.FindByAlias(tenant_id, idp_alias) returns ErrIdpConfigNotFound
  if secret != "": OpenBao.WriteIdpSecret(tenant_id, idp_alias, {secret})   -- fail -> failIdempotency, return err
  Keycloak.CreateOrUpdateIdp(realm.RealmName, {alias, protocol, display_name, enabled:true, config, secret})
    fail -> if secret != "" AND isNewConfig: OpenBao.DeleteIdpSecret(tenant_id, idp_alias)   -- compensating cleanup,
                                              see below; failIdempotency, return err
  RunInTx {
    keycloak_idp_configs.Upsert{tenant_id, idp_alias, protocol, display_name, enabled:true, config, status:"active"}
    pending_audit_entries.Enqueue(TenantIdpConfigChanged, action = create if isNewConfig else update,
                                  metadata = full §11.6 validation result, never the secret)
  } fail (either) -> failIdempotency, return err
  idempotency.Complete(key, result)
  -> 200 {idp_alias, status:"active"}

DELETE /tenants/:id/idp/:alias
  !alias matches ^[a-zA-Z0-9_-]{1,64}$ -> 400 invalid_request
  realm := tenant_realms.FindByTenantID(tenant_id)    -- not found -> 404 tenant_realm_not_found
  keycloak_idp_configs.FindByAlias(tenant_id, alias)  -- not found -> 404 idp_config_not_found (checked BEFORE Keycloak.DeleteIdp)
  Keycloak.DeleteIdp(realm.RealmName, alias)
  OpenBao.DeleteIdpSecret(tenant_id, alias)  -- best-effort: a delete failure is logged WARN, never returned
  RunInTx { keycloak_idp_configs.Delete(tenant_id, alias); pending_audit_entries.Enqueue(TenantIdpConfigChanged, action=delete) }
  -> 204
```

**`idp_alias` format validation (security fix).** `openbao.Client.idpPath` builds the OpenBao KV path (`secret/data/iam/realm-provisioner/idp/<tenant_id>/<idp_alias>`) via plain string interpolation, with no sanitization at that layer — `idp_alias` otherwise flowed there unvalidated all the way from RP-6's JSON body and RP-7's URL path param, with no format constraint anywhere in the stack. A caller-supplied alias containing a path-traversal sequence (e.g. `"../<other-tenant-id>/evil"`) could have resolved outside the intended tenant-scoped path. `IdpService.ConfigureIdp`/`RemoveIdp` — the single choke point both routes share — now reject anything outside `^[a-zA-Z0-9_-]{1,64}$` before any OpenBao/Keycloak call; no dot is permitted at all, so `.`/`..` can never appear as a path component.

**RP-6 is now ledgered against `Idempotency-Key` like every other mutating endpoint (§9.2).** The route has always enforced `RequireIdempotencyKey`, but `ConfigureIdp` never actually called the idempotency store — a retry re-ran the entire flow (re-validating, re-recording an audit row, re-writing OpenBao, re-calling Keycloak) instead of replaying the stored result. It also adds a compensating OpenBao-secret delete when `CreateOrUpdateIdp` fails **after** the secret was already written — but only when `isNewConfig` (confirmed via `FindByAlias`): an update to an already-configured alias never deletes on failure, since the pre-existing Keycloak IdP is still live and completely unaffected by the failed update, even though `WriteIdpSecret` already overwrote OpenBao's copy with the new, never-applied value.

**§11.6 Region-Agnostic IdP Configuration Checklist** (`idp_validator.go`): checks every SAML/OIDC config field against a fixed list of AWS region substrings (`ap-south-1`, `us-east-1`, etc.) and against the one platform-wide region-neutral auth host (`auth.bcbpsolutions.com`). CRITICAL checks (0-6, 10-12, 14-15 — 12 total) — no config value contains an HTML/XML injection sequence (0, scans every string value in the raw config map), SSO URL region (1), SLO URL region (2), customer signing cert present (3), ACS URL points at the neutral host (4), SLO **response** URL region (5, examines a distinct `slo_response_url` config key — SAML's `SingleLogoutService` `ResponseLocation`, defaulting to `slo_url` when a caller never sets it), entity ID region (6), OIDC issuer/redirect/audience region (10-12), OIDC `client_id` present (14), OIDC `issuer` is a non-empty valid HTTPS URL (15) — **block** with `400`. WARN checks (7-9, 13 — 4 total) — SAML `NameIDFormat != "transient"`, attribute-mapper URNs region-free, strong signature algorithm (`RSA-SHA(256|384|512)`), OIDC PKCE `S256` — require a recorded acknowledgement (by check ID) or return `422`. 16 checks total (0-15). RP-13's whole-estate audit re-runs the same `ValidateIdpConfig` function against every stored config's non-secret `Config` (never re-reading secrets from OpenBao) to compute pass/warnings/failing counts.

**`TenantIdpConfigChanged` → Audit Log AL-5 direct-write (LLD §10.6, RP-D15), through `platform-audit`'s outbox.** Not a bus event (HLD §9.4 direct-write entry type; the 9-event inventory is frozen), so it can't ride the event outbox. The entry is committed in the same `RunInTx` as the IdP-config write into `pending_audit_entries` via `auditoutbox.Enqueuer` (key `NewKeyStrict` over entry type, tenant, target, action and the written row's id + `record_version` — `AuditEntry.ChangeID`, never sent — with `OccurredAt` = the row's `updated_at`, so the same write always maps to one key and a replayed request is a distinct write). The library's `auditoutbox.Runner` in `cmd/server` claims due rows on the BYPASSRLS `sysPool` under a lease and POSTs `POST /api/v1/internal/audit-entries` with `Idempotency-Key` = the row's key. Outcomes (platform-audit LLD §6.4): `201`/`200` → row deleted; `429` (honouring `Retry-After`, capped by `AUDIT_RETRY_AFTER_MAX`) / `5xx` / timeout → `retry` on exponential backoff up to `AUDIT_DELIVERY_MAX_ATTEMPTS` (50), then parked `failed`; `422 UNKNOWN_ENTRY_TYPE` → `skew`, kept pending with no budget; `401`/`403` → `not_admitted`, kept pending; any other Audit Log verdict → `rejected`, parked `failed` for an operator to requeue, discard or resolve with `iam-realm-provisioner-server audit-admin` (`cmd/server/auditadmin.go`; waiting rows too, with `-waiting`). The repository fails closed: before calling the library it rejects an entry for a tenant other than the transaction's (the RLS `WITH CHECK` case) and an entry the library's `audit.Validate` rejects, so the business `RunInTx` rolls back with it — the library's default would skip such an entry and commit the write (its PA-INV-1). RP-6 drops a malformed client IP and strips NUL characters from the user agent, so a bad header never fails the IdP change. Why not fire-and-forget: a crash between commit and POST would lose the entry forever — a replayed `succeeded` RP-6 key returns the stored result without re-executing. A rejected/failed RP-6/RP-7 enqueues nothing.

## RP-8 & RP-C4: Realm Config, Local-Intent-First (RP-INV-6)

```
PATCH /tenants/:id/realm-config {setting_key, desired_value}
  !IsAllowedSettingKey(setting_key) -> 400 unsupported_realm_setting {allowed:["local_accounts_enabled","idp:<alias>"]}
  realm := tenant_realms.FindByTenantID(tenant_id)
  Keycloak.ApplyRealmConfig(realm.RealmName, setting_key, desired_value)
    success -> 200 {applied:true}
    failure -> realm_config_reconciliations.Insert{tenant_id, setting_key, desired_value, status:"pending"}
               -> 200 {applied:false, reconciling:true}   -- NOT an error response; the caller's intent is durably recorded
```
RP-C4 (`*/10 * * * *`) sweeps every `status='pending'` row: re-resolves the realm, re-attempts `ApplyRealmConfig`; success → `MarkApplied`; failure → `MarkFailed(lastErr, RECONCILER_MAX_ATTEMPTS)`, which leaves the row pending for the next tick unless the attempt count it just recorded has reached `RECONCILER_MAX_ATTEMPTS` (default 20), in which case the row moves atomically to the terminal `failed` status instead — a poison-pill cap so a permanently-broken setting stops consuming a `ListPending` batch slot on every tick forever and surfaces for operator attention. This is the one place in the service where a client-facing 200 response does **not** mean the Keycloak-side effect has actually landed yet — by design, since blocking the caller on Keycloak availability for a config patch would be worse than converging asynchronously.

## RP-9 & membership-realm-q: MFA

```
POST /tenants/:id/users/:keycloak_user_id/mfa-reset
  realm := tenant_realms.FindByTenantID(tenant_id)
  requiresMFA := Keycloak.HasRequiresMFA(realm.RealmName, keycloak_user_id)
  Keycloak.ResetMFA(realm.RealmName, keycloak_user_id, requiresMFA)  -- deletes every OTP/WebAuthn credential;
                                                                        re-adds CONFIGURE_TOTP iff requiresMFA
  -> 204   (fail-closed: any error surfaces to the caller as-is; no local state, no reconciler)
```

`membership-realm-q` consumer → `MfaService.SyncRequiresMfa(tenant_id, user_id, grant bool)` — a **reconcile**, not an apply-a-delta, so redelivery/out-of-order messages converge automatically:
- **Grant** (`DepartmentMembershipGranted`/`DepartmentMembershipLevelChanged` at reviewer/approver level, `TenantRoleGranted` for `tenant_owner`/`tenant_admin`/`tender_admin`): `AssignRequiresMFA` — assign-if-absent, unconditional. Which roles and levels count is one set, `domain.MFARequiringTenantRole`/`MFARequiringDeptLevel` (RP-D35), shared by this path, the revoke check and `mfa-role-backfill`; a role outside it is acked and changes nothing. The owner already holds the role from RP-1/RP-2 (RP-D33), so the owner's `TenantRoleGranted` is a no-op.
- **Revoke** (`TenantRoleRevoked` **only**): first calls `OrgMembershipClient.HasResidualMFARequirement(tenant_id, user_id)` — O&M's I-8-backed check for whether the user still holds some *other* MFA-requiring role/level, since this service holds no membership state of its own. Only if that returns `false` does it call `RevokeRequiresMFA` (revoke-if-present).

## RP-10: Reactivate

```
POST /tenants/:id/reactivate {source, reason?, new_trial_ends_at?}
  row := tenant_realms.FindByTenantID(tenant_id)
  row.IsOffboarded() -> 409 tenant_offboarded  (terminal, RP-INV-5)
  row.Status == "provisioning" -> 409 tenant_offboarded ("tenant is still provisioning — cannot reactivate what was never active")
  row.Status == "active" -> idempotent no-op, complete idempotency, return current status
  row.Strategy == "shared"    -> Keycloak.EnableUsersInRealm(realm, tenant_id)
  row.Strategy == "dedicated" -> Keycloak.EnableRealm(realm)
  RunInTx:
    if shared and new_trial_ends_at is nil -> new_trial_ends_at := now()+30d  (never send TrialReactivated with an empty end date)
    row.{Status:"active", DisabledAt:nil, TrialEndsAt:new_trial_ends_at? if shared}
    tenant_realms.Update(row)
    row.Strategy=="shared" -> outbox.Enqueue(TrialReactivated{tenant_id, new_trial_ends_at, reason:"trial_reactivation"})
    else                   -> outbox.Enqueue(TenantReactivated{tenant_id, realm, source, reason})
  -> 200 {tenant_id, status:"active"}
```
One endpoint reverses **both** a billing-lapse suspension and an RP-14 operator suspension — `source`/`reason` on the request only drive which event fires, not the mechanics.

## RP-12 & RP-C1: Trial Expiry

`ExpireTrial` (RP-12) rejects a non-shared-strategy tenant (`409 realm_already_dedicated` — already converted, nothing to expire), an offboarded tenant (`409 tenant_offboarded`), and a suspended tenant (`409 tenant_offboarded`, "tenant is suspended" — a billing-lapse/operator suspension takes precedence over trial bookkeeping). Otherwise it's the idempotent per-tenant effect: `DisableUsersInRealm` → `RunInTx{Status:"disabled", DisabledAt:now()}` + `outbox.Enqueue(TrialExpired{tenant_id, trial_ends_at, grace_ends_at})`. RP-C1 (`0 2 * * *`) sweeps `tenant_realms WHERE strategy='shared' AND status='active' AND trial_ends_at < now()` (`ListExpiredTrials`, backed by `idx_tenant_realms_trial_exp`) — **never queries O&M** — and calls the same idempotent effect per row, keyed `"trial-expiry:<tenant_id>:<trial_ends_at>"` so a changed `trial_ends_at` (e.g. from a reactivation) naturally produces a fresh idempotency key rather than colliding with a stale one.

## RP-14: Operator Suspend

`Suspend` — `RequireOperatorRole()` at the route level. Dedicated realm → `Keycloak.DisableRealm`; shared-strategy tenant → `Keycloak.DisableUsersInRealm` **only that tenant's users, never the shared realm itself** (RP-INV-2 — the shared realm hosts every trial tenant). Emits `TenantSuspended{source:"operator"}` — distinguishable downstream from RP-C3's `source:"billing_lapse"` suspension.

## RP-15/RP-16: Idempotent User Operations

Both resolve the realm from `tenant_realms` then delegate straight to `KeycloakAdmin.DeleteUser`/`RevokeUserSessions` — no local state, no idempotency ledger entry (the underlying Keycloak operations are themselves naturally idempotent: deleting an absent user succeeds; revoking sessions for a user with none active succeeds).

## RP-17: Refresh Service-Account Keys (standalone, rotation/revoke/break-glass; EXT-6, was "apply a secret")

```
POST /tenants/:id/service-account/keys/refresh   -- empty body
  realm := tenant_realms.FindByTenantID(tenant_id)   -- 404 tenant_realm_not_found if absent
  realm.ServiceAccountKeycloakClientID == nil -> 422 service_account_not_provisioned
  Keycloak.ClearServiceAccountKeysCache(realm.RealmName)
  -> 204
```
No `RunInTx`/outbox (mutates no tracked local field) and no Idempotency-Key (clearing an already-fresh cache is a no-op). Fail-closed on Keycloak-unreachable — unlike RP-8's local-intent-first pattern, a stale key cache is security-sensitive enough that a delayed reconciler retry risks leaving a compromised key live longer than necessary, and the caller can simply retry the call itself. The caller drives Token Service's TS-1 (rotate)/TS-2 (revoke) directly first (Token Service LLD §8.2/§8.7) — this endpoint never calls TS-1/TS-2 itself, it only makes Keycloak notice: a rotated key is unrecognized, and a revoked key keeps authenticating, until this call lands (verified empirically, EXT-6 — Keycloak does not self-refresh a `jwks.url` client's cached keys).

## RP-C2: Trial Hard Delete

`0 3 * * *`. Runs entirely against the `SysPool` (BYPASSRLS) with raw SQL (`runInTxWithSysPool`), not through the `TenantRealmRepository` port — selects `tenant_realms WHERE strategy='shared' AND status='disabled' AND disabled_at < now() - TRIAL_GRACE_DAYS`, calls `Keycloak.HardDeleteUsersInRealm` per row, then calls `NewGDPRScrubFn` (`gdpr.go`) to atomically delete all rows for the tenant from `keycloak_idp_configs`, `keycloak_idp_config_validations`, `realm_config_reconciliations`, and `provisioning_operations` (never `pending_audit_entries`: undelivered audit records, LLD v1.41) in a single BYPASSRLS sysPool transaction, then `UPDATE tenant_realms SET status='deleted', deleted_at=now()`. No event is emitted — O&M runs its own independent cleanup cron for its `tenants` row; the two services do not coordinate this step.

## RP-C3: Subscription Lapse (Suspend → Offboard)

`0 2 * * *`. Two phases sharing one `jctx.BatchLimit` budget (`remaining := jctx.BatchLimit - suspendPhase.Attempted`) so a busy suspend phase can't starve the offboard phase of its own daily run, or vice versa:

- **Suspend phase** — polls O&M's I-16 `GET /api/v1/internal/subscription-lapses` via `jctx.SubscriptionLapses.ListLapsedSubscriptions` (`port.SubscriptionLapseReader`, `internal/adapter/outbound/orgmembership`). O&M itself applies `CANCELLED_GRACE_DAYS` before a tenant appears in this list — RP does not re-derive the grace window. Only `realm_type=="dedicated"` entries are acted on (`shared` entries are counted `Skipped`, per §8.8 — trial/shared realms go through RP-C1/RP-C2 instead). Per dedicated tenant, `suspendLapsedTenant`: skip as a no-op if the realm is already `suspended`/`deleted` (never touches the idempotency ledger); otherwise `DisableRealm` → `RunInTx{Status:"suspended", DisabledAt:now(), SuspensionSource:"billing_lapse"}` + `outbox.Enqueue(TenantSuspended{source:"billing_lapse"})`, keyed `"lapse-suspend:<tenant_id>"`. If `jctx.SubscriptionLapses` is `nil` (`ORG_MEMBERSHIP_BASE_URL` unset), this phase logs a WARN and skips entirely — the offboard phase below still runs.
- **Offboard phase** — always runs, independent of whether the suspend phase ran. Queries `TenantRealmRepository.ListSuspendedPastRetention(retentionDays=RETENTION_DAYS, limit=remaining)`, which is scoped to `status='suspended' AND suspension_source='billing_lapse' AND disabled_at < now() - RETENTION_DAYS` (partial index `idx_tenant_realms_lapse_offboard`) — **an `operator`-sourced suspension (RP-14) is structurally excluded from this query**, not just skipped in code (§8.8): only `billing_lapse` suspensions age toward offboarding. Per candidate, `offboardTenant`: `ExportRealm` (must succeed) → `ObjectStore.PutRealmExport` (must succeed — **the realm is never deleted without a confirmed durable export**, RP-EVT-4) → `DeleteRealmIfExists` → `GDPRScrubFn` (wired to `NewGDPRScrubFn` from `gdpr.go` — atomically deletes all rows for the tenant from `keycloak_idp_configs`, `keycloak_idp_config_validations`, `realm_config_reconciliations`, and `provisioning_operations` (never `pending_audit_entries`: undelivered audit records, LLD v1.41) in a BYPASSRLS sysPool transaction; **hard-fails and calls `failIdempotency` if `GDPRScrubFn` is nil** — `TenantOffboarded` is never emitted with PII intact) → `RunInTx{Status:"deleted", ExportedAt, ExportS3Key}` + `outbox.Enqueue(TenantOffboarded{export_s3_key, offboarded_at})`, keyed `"offboard:<tenant_id>"`. Terminal — RP-INV-5.

Both phases use their own idempotency keys via the same `provisioning_operations` ledger, independent of the HTTP-endpoint idempotency keys. `suspension_source` is the durable column on `tenant_realms` that makes the offboard phase's query possible — it is also set by RP-14's `Suspend` (`operator`) and cleared by RP-10's `Reactivate`, so a tenant reactivated after either kind of suspension never re-enters this sweep.

## RP-C4: Realm Config Reconcile

See RP-8 above — `*/10 * * * *`, retries every `realm_config_reconciliations` row in `status='pending'`.

## Idempotency Ledger Mechanics (§9.2)

`provisioning_operations`, PK = the caller-supplied `Idempotency-Key` (HTTP endpoints) or a service-constructed key (reconciler jobs, e.g. `"trial-expiry:<tenant_id>:<trial_ends_at>"`). `Begin(ctx, key, tenantID, operation)` inserts an `in_progress` row and returns `(nil, false, nil)` on first sight; a second caller with the same key gets `(existingRow, true, nil)` — `existingRow.Status == "succeeded"` replays `existingRow.Result` (JSON-decoded into the caller's expected type via the generic `replayOrConflict[T]` helper); any other status (`in_progress` — a concurrent call is still running, or `failed` — the prior attempt didn't complete) returns `409 operation_in_progress`, telling the caller to retry with the *same* key rather than starting a fresh operation. `Complete(ctx, key, resultJSON)` and `Fail(ctx, key)` are the two terminal transitions; both are called from within the service methods, `Complete` only after every Keycloak call and the local `RunInTx` have succeeded, `Fail`/`failIdempotency` from every early-return error path.

## Consumer Dedup Mechanics (`processed_events`)

Each of the four SQS consumers is a `platform-events` `Handler`, built and wrapped by `internal/adapter/inbound/sqspipeline` (`Handler`: straight-to-DLQ route → consumer span → `validateConsumed` against `eventschema.ConsumedByConsumer` → `Handle`; platform-events counts `platform_messages_*` by queue around it), so a payload failing its consumed-message schema never reaches the dedup/effect path below — it is counted and sent straight to `-dlq` on its first delivery. A persistently failing message is forwarded to `-dlq` by platform-events on its 5th delivery (`WithDLQForwarding`). Dedup is platform-events' `pkg/inbox` (`port.Inbox` → `postgres.InboxRepository` → one `inbox.Store` per consumer). Unknown types (no consumed schema) are silently ack'd, counted (`unknown_event_acknowledged_total{topic=<source topic>}`), and claimed in `processed_events` via `ProcessOnce` (forward-compat). `tenant-realm-q` claims and writes in one `ProcessOnce` transaction (the claim is its dedup); `membership-realm-q` and `billing-realm-q` first run the `IsProcessed` pre-check (a hit increments `processed_events_duplicates_total`), apply the Keycloak effect outside any transaction, then `ProcessOnce` (billing with its `tenant_realms` write) — `consumer` is one of `membership`/`tenant`/`billing`. A redelivered SQS message (at-least-once delivery) is a guaranteed no-op on the second and subsequent deliveries.

## GDPR & Data Lifecycle

### Scenario → Flow Reference

| Scenario | Flow | Trigger |
|---|---|---|
| Trial expiry & hard delete | RP-C1 / RP-C2 above | `trial_ends_at` passed → disable; `TRIAL_GRACE_DAYS` past that → hard-delete |
| Tenant offboarding (paid) | RP-C3 above | Billing-lapse suspend → `RETENTION_DAYS` past that → export + hard-delete |
| Idempotent user delete (invitee cleanup, O&M-initiated) | RP-15/RP-16 above | O&M `DeleteUser` — Keycloak-effect only, no local PII to scrub here |

This service holds **no per-user table** (RP-5/RP-9/RP-15/RP-16 persist nothing locally) — user-level PII erasure is entirely a Keycloak-side effect (`HardDeleteUsersInRealm`/`DeleteUser`), not a local-row scrub. The only local rows this section is about are `tenant_realms` and the realm-level artifacts (IdP config, exports).

### Trial Expiry & Hard Delete PII Scrub (RP-C1 / RP-C2)

RP-C1 disables the shared-realm trial users at `trial_ends_at` (no PII removed yet — reactivatable). RP-C2, at `TRIAL_GRACE_DAYS` past that, hard-deletes the trial users from Keycloak via the Admin API (removes email/name/profile), atomically deletes all tenant rows from `keycloak_idp_configs`, `keycloak_idp_config_validations`, `realm_config_reconciliations`, and `provisioning_operations` via `NewGDPRScrubFn` (never `pending_audit_entries`: undelivered audit records, LLD v1.41) (BYPASSRLS sysPool transaction), and transitions the local `tenant_realms` row to `deleted` — no residual PII remains in any tenant-scoped table after this step. Only `tenant_id` is retained (audit FK); the immutable Keycloak `sub` is preserved for audit continuity. No event is emitted on hard delete — O&M runs its own independent cleanup cron for its `tenants` row; the two services do not coordinate this specific step (see RP-C2 above).

### Tenant Offboarding PII Handling (RP-C3)

Export-before-delete is the load-bearing invariant (RP-EVT-4): `ExportRealm` → `ObjectStore.PutRealmExport` (KMS-encrypted, for compliance retention) must both succeed **before** `DeleteRealmIfExists` ever runs — the realm, and every credential/session/profile it holds, is never destroyed without a durable, encrypted export existing first. After `DeleteRealmIfExists`, `NewGDPRScrubFn` atomically deletes all tenant rows from `keycloak_idp_configs`, `keycloak_idp_config_validations`, `realm_config_reconciliations`, and `provisioning_operations` (never `pending_audit_entries`: undelivered audit records, LLD v1.41) — the service hard-fails here if `GDPRScrubFn` is nil and never emits `TenantOffboarded` with PII intact. `TenantOffboarded{export_s3_key}` carries the pointer so downstream consumers (O&M's own GDPR wipe) know the export landed. `offboarded` is terminal (RP-INV-5) — no path back in.

### Residency

Single-region (`ap-south-1`) — RDS, S3, and the Keycloak cluster all live there. The §11.6 region-portability gate exists specifically so a customer-supplied IdP configuration can never pin this platform to a different region ahead of a future cross-region migration.

### Data Retention

| Table / artifact | Retention | Mechanism |
|---|---|---|
| `tenant_realms` (live) | Life of the tenant | — |
| `tenant_realms` (soft-deleted) | Retained for the audit FK, pruned per the platform schedule | — |
| `keycloak_idp_config_validations` | Append-only, never pruned | — |
| `processed_events` | 8 days (`PROCESSED_EVENTS_TTL_DAYS`, deliberately > the 7-day SQS message lifetime) | `processed-events-prune` CronJob |
| `outbox_events` (published) | Operational retention window | `outbox-prune` CronJob |
| `provisioning_operations` | 30 days (`PROVISIONING_OPERATIONS_TTL_DAYS`) — far beyond any client retry window | `ledger-prune` CronJob (batched deletes) |
| `rls_violation_log` | 90 days (`RLS_VIOLATION_LOG_TTL_DAYS`) | `ledger-prune` CronJob (batched deletes) |
| `pending_audit_entries` | Deleted on delivery; `failed` rows kept until an operator requeues, discards or resolves them with `audit-admin` (alerted); disposed rows are scrubbed, kept `AUDIT_DISPOSED_RETENTION` (90d), then purged by the Runner | platform-audit `auditoutbox.Runner` — never by the GDPR scrub |
| S3 realm exports | Compliance retention schedule (SSE-KMS) | Bucket lifecycle policy, not application code |

### PII Boundary

The `provisioner` database holds **minimal PII by design**: `keycloak_idp_configs.config` may carry organizational (not personal) URLs/entity IDs; `provisioning_operations.result` transiently mirrors a provisioning response and can include `admin_email` for the life of that idempotency-ledger row. Real PII — names, emails, credentials, TOTP/WebAuthn secrets — lives exclusively in Keycloak, never mirrored here; `tenant_realms` itself carries no personal fields at all. This is the flip side of having no per-user table: there is very little for this service's own GDPR erasure path to do beyond the Keycloak-effect calls RP-C1/RP-C2/RP-C3 already make.


## Catalog role change (inbound `catalog-realm-q`, ADR-0009)

`RoleCatalogChanged`: `created` is a no-op (no holders yet). `updated` / `retired` invalidate the cached role, then run `SyncRequiresMfa` for every current holder (O&M `ListRoleHolders`); `retired` means `requires_mfa=false`, and the residual check keeps the realm role for holders who still qualify otherwise. A platform-default role (`tenant_id` null) pages all live tenants. The queue is optional (`SQS_CATALOG_REALM_QUEUE_URL`).
