package domain

import (
	"encoding/json"

	"github.com/google/uuid"
)

// Source is the frozen `source` value stamped on every envelope this
// service publishes (§25).
const Source = "iam-realm-provisioner"

// SystemActorID is the sentinel actor used on cron-origin events (§7.4) —
// TrialExpired, TenantSuspended (lapse sweep), TenantOffboarded.
const SystemActorID = "00000000-0000-0000-0000-0000000000a1"

// CommercialActorID is the reserved sentinel for the commercial-system
// principal (CD-19) — the identity Billing presents when calling RP-3/RP-4
// (conversion saga) and RP-11 (realm info, the B-O7 operator saga view). This value
// is canonical across all IAM services (iam-org-membership, iam-realm-provisioner,
// iam-catalog-admin) — every service MUST use exactly this UUID so audit-log
// entries from any side share a consistent actor ID. Verified against Core's
// CommercialSystemUUID (pkg/requestctx/principals.go).
const CommercialActorID = "00000000-0000-0000-0000-0000000000c1"

// The 9 frozen published event type names (§25, §7.5) — the values of the
// envelope `type` field, and the Glue schema names registered in the shared
// `iam-tenant-events` registry.
const (
	EventTenantIdentityProvisioned = "TenantIdentityProvisioned"
	EventTenantRealmReady          = "TenantRealmReady"
	EventTenantConverted           = "TenantConverted"
	EventDirectPaidSignup          = "DirectPaidSignup"
	EventTrialExpired              = "TrialExpired"
	EventTrialReactivated          = "TrialReactivated"
	EventTenantSuspended           = "TenantSuspended"
	EventTenantOffboarded          = "TenantOffboarded"
	EventTenantReactivated         = "TenantReactivated"
)

// Signup types carried on TenantIdentityProvisioned.
const (
	SignupTypeTrial      = "trial"
	SignupTypeDirectPaid = "direct_paid"
)

// The consumed event type names (§7.1) this service subscribes to across
// its four inbound SQS queues.
const (
	EventDepartmentMembershipGranted      = "DepartmentMembershipGranted"
	EventDepartmentMembershipLevelChanged = "DepartmentMembershipLevelChanged"
	EventTenantRoleGranted                = "TenantRoleGranted"
	EventTenantRoleRevoked                = "TenantRoleRevoked"
	EventTrialStarted                     = "TrialStarted"
	// EventTenantReactivatedBilling is the SAME type name as
	// EventTenantReactivated but arrives on a different topic
	// (billing.events -> billing-realm-q, source=billing) — RP-D13, no
	// self-consumption since produced/consumed ride different topics.

	// EventRoleCatalogChanged is consumed from catalog-realm-q (§5.10,
	// ADR-0009 Option C): signals that a role's requires_mfa flag (or
	// active/retired state) has changed in the Catalog service.
	EventRoleCatalogChanged = "RoleCatalogChanged"
)

// Event is the input to port.EventPublisher.Enqueue — everything
// needed to build a platform-events envelope and validate its payload
// before it is written to the outbox inside the caller's transaction
// (RP-INV-3).
type Event struct {
	Type      string
	TenantID  uuid.UUID
	Subject   string
	Actor     string
	IPAddress string
	UserAgent string
	Data      any
}

// TenantIdentityProvisionedPayload is the frozen payload for
// TenantIdentityProvisioned (§25, §7.5) — emitted by RP-1 and RP-2 once the
// tenant's admin user exists in Keycloak. It carries everything O&M's I-1
// needs, so O&M can create a tenant the Signup BFF never got to (BFF-2
// signup backstop). The tenant fields are exactly the values RP received;
// no admin email/name (no PII on the bus).
type TenantIdentityProvisionedPayload struct {
	TenantID    uuid.UUID `json:"tenant_id"`
	OwnerUserID uuid.UUID `json:"owner_user_id"`
	Slug        string    `json:"slug"`
	Name        string    `json:"name"`
	Plan        string    `json:"plan"`
	SignupType  string    `json:"signup_type"`
	Realm       string    `json:"realm"`
	RealmType   string    `json:"realm_type"`
}

// TenantRealmReadyPayload is the frozen payload for TenantRealmReady (§25,
// §7.5) — emitted by RP-2 or RP-3 (never for trial).
type TenantRealmReadyPayload struct {
	TenantID uuid.UUID `json:"tenant_id"`
	Realm    string    `json:"realm"`
	// Issuer is the realm\'s token issuer (its "iss" claim), which AuthZ
	// Enrichment keys tenant resolution on.
	Issuer        string   `json:"issuer"`
	KeycloakShard string   `json:"keycloak_shard"`
	OIDCClients   []string `json:"oidc_clients"`
}

// TenantConvertedPayload is the frozen payload for TenantConverted (§25,
// §7.5) — emitted by RP-3 (or RP-2 with direct_signup=true).
type TenantConvertedPayload struct {
	TenantID uuid.UUID `json:"tenant_id"`
	Realm    string    `json:"realm"`
	// Issuer is the realm\'s token issuer (its "iss" claim), which AuthZ
	// Enrichment keys tenant resolution on.
	Issuer                string  `json:"issuer"`
	Plan                  string  `json:"plan"`
	BillingSubscriptionID *string `json:"billing_subscription_id,omitempty"`
	UsersMigrated         int     `json:"users_migrated"`
	DirectSignup          bool    `json:"direct_signup"`
}

// DirectPaidSignupPayload is the frozen payload for DirectPaidSignup (§25,
// §7.5) — emitted by RP-2 completion.
type DirectPaidSignupPayload struct {
	TenantID     uuid.UUID `json:"tenant_id"`
	Realm        string    `json:"realm"`
	Plan         string    `json:"plan"`
	DirectSignup bool      `json:"direct_signup"`
}

// TrialExpiredPayload is the frozen payload for TrialExpired (§25, §7.5) —
// emitted by RP-C1/RP-12.
type TrialExpiredPayload struct {
	TenantID    uuid.UUID `json:"tenant_id"`
	TrialEndsAt string    `json:"trial_ends_at"`
	GraceEndsAt string    `json:"grace_ends_at"`
}

// TrialReactivatedPayload is the frozen payload for TrialReactivated (§25,
// §7.5) — emitted by RP-10 (trial branch) and RP-4 (conversion revert).
// Reason (rev 1.55, additive) tells the two apart, so O&M can reset a
// revert to trial without spending the TRIAL-5 reactivation cap.
type TrialReactivatedPayload struct {
	TenantID       uuid.UUID `json:"tenant_id"`
	NewTrialEndsAt string    `json:"new_trial_ends_at"`
	Reason         string    `json:"reason"`
}

// TrialReactivated reasons (TrialReactivatedPayload.Reason).
const (
	TrialReactivatedReasonReactivation     = "trial_reactivation" // RP-10, in-grace trial reactivation
	TrialReactivatedReasonConversionRevert = "conversion_revert"  // RP-4, conversion undone
)

// TenantSuspendedPayload is the frozen payload for TenantSuspended (§25,
// §7.5) — emitted by RP-C3 lapse sweep (source=billing_lapse) or RP-14
// (source=operator).
type TenantSuspendedPayload struct {
	TenantID    uuid.UUID        `json:"tenant_id"`
	Realm       string           `json:"realm"`
	CancelledAt *string          `json:"cancelled_at,omitempty"`
	SuspendedAt string           `json:"suspended_at"`
	Source      SuspensionSource `json:"source"`
	Reason      string           `json:"reason,omitempty"`
}

// TenantOffboardedPayload is the frozen payload for TenantOffboarded (§25,
// §7.5) — emitted by RP-C3 after confirmed S3 export + realm delete.
type TenantOffboardedPayload struct {
	TenantID     uuid.UUID `json:"tenant_id"`
	Realm        string    `json:"realm"`
	ExportS3Key  string    `json:"export_s3_key"`
	OffboardedAt string    `json:"offboarded_at"`
}

// TenantReactivatedPayload is the frozen payload for TenantReactivated
// (§25, §7.5) — produced here (RP-10 paid branch, source=operator) and
// consumed from Billing (source=billing, different topic — RP-D13).
type TenantReactivatedPayload struct {
	TenantID uuid.UUID          `json:"tenant_id"`
	Realm    string             `json:"realm"`
	Source   ReactivationSource `json:"source"`
	Reason   string             `json:"reason,omitempty"`
}

// Consumed payload shapes (§7.1, cross-checked against
// iam-org-membership's api/asyncapi.yaml — the producer's own contract).

// DepartmentMembershipGrantedPayload mirrors O&M's
// DepartmentMembershipGrantedPayload.
type DepartmentMembershipGrantedPayload struct {
	UserID       uuid.UUID `json:"user_id"`
	TenantID     uuid.UUID `json:"tenant_id"`
	DepartmentID uuid.UUID `json:"department_id"`
	Level        string    `json:"level"` // preparator|reviewer|approver
	ActorID      uuid.UUID `json:"actor_id"`
}

// DepartmentMembershipLevelChangedPayload mirrors O&M's
// DepartmentMembershipLevelChangedPayload.
type DepartmentMembershipLevelChangedPayload struct {
	UserID        uuid.UUID `json:"user_id"`
	TenantID      uuid.UUID `json:"tenant_id"`
	DepartmentID  uuid.UUID `json:"department_id"`
	PreviousLevel string    `json:"previous_level"`
	NewLevel      string    `json:"new_level"`
	ActorID       uuid.UUID `json:"actor_id"`
}

// TenantRoleGrantedPayload mirrors O&M's TenantRoleGrantedPayload.
// Under ADR-0009 (Option C), O&M emits RoleID (uuid) in addition to RoleCode.
// RoleCode is kept for backward compatibility; prefer RoleID for catalog
// lookups when non-nil.
type TenantRoleGrantedPayload struct {
	UserID   uuid.UUID `json:"user_id"`
	TenantID uuid.UUID `json:"tenant_id"`
	RoleID   uuid.UUID `json:"role_id"`   // ADR-0009: catalog role UUID
	RoleCode string    `json:"role_code"` // kept for backward compat
	ActorID  uuid.UUID `json:"actor_id"`
}

// TenantRoleRevokedPayload mirrors O&M's TenantRoleRevokedPayload.
// Under ADR-0009 (Option C), O&M emits RoleID (uuid) in addition to RoleCode.
type TenantRoleRevokedPayload struct {
	UserID   uuid.UUID `json:"user_id"`
	TenantID uuid.UUID `json:"tenant_id"`
	RoleID   uuid.UUID `json:"role_id"`   // ADR-0009: catalog role UUID
	RoleCode string    `json:"role_code"` // kept for backward compat
	ActorID  uuid.UUID `json:"actor_id"`
}

// RoleCatalogChangedPayload mirrors Catalog's RoleCatalogChanged payload
// (§5.10, ADR-0009 Option C) — consumed from catalog-realm-q.
// TenantID is nil for platform-default roles.
type RoleCatalogChangedPayload struct {
	RoleID      uuid.UUID  `json:"role_id"`
	TenantID    *uuid.UUID `json:"tenant_id"`
	Name        string     `json:"name"`
	RequiresMFA bool       `json:"requires_mfa"`
	IsActive    bool       `json:"is_active"`
	ChangeType  string     `json:"change_type"` // created|updated|retired
}

// RoleCatalogChangeType values for RoleCatalogChangedPayload.ChangeType.
const (
	RoleCatalogChangeCreated = "created"
	RoleCatalogChangeUpdated = "updated"
	RoleCatalogChangeRetired = "retired"
)

// TrialStartedPayload mirrors O&M's TrialStartedPayload.
type TrialStartedPayload struct {
	TenantID    uuid.UUID `json:"tenant_id"`
	Plan        string    `json:"plan"`
	TrialEndsAt string    `json:"trial_ends_at"`
}

// BillingTenantReactivatedPayload mirrors Billing's TenantReactivated
// payload on the `billing.events` topic (source=billing) — distinct from
// this service's own produced TenantReactivatedPayload (RP-D13).
type BillingTenantReactivatedPayload struct {
	TenantID uuid.UUID `json:"tenant_id"`
	Source   string    `json:"source"` // "billing"
	Reason   string    `json:"reason,omitempty"`
}

var _ = json.RawMessage(nil)
