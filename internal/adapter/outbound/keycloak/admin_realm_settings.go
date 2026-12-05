package keycloak

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"strconv"
	"strings"
)

// ── Environment-specific realm settings (HLD §4.2, §11.3; gap G-5) ────────

// RealmConfig is the environment-specific half of every realm this service
// owns (the shared trial realm and each dedicated tenant-<slug> realm): the
// outgoing-mail relay and the login/email themes. The realm template
// carries what is the same everywhere; this carries what differs per
// environment or holds a credential. A zero field is left unmanaged: the
// realm keeps whatever Keycloak or an operator set, so an environment
// without SMTP yet (SES is set up at deploy time) is not blanked.
type RealmConfig struct {
	LoginTheme string // KEYCLOAK_LOGIN_THEME
	EmailTheme string // KEYCLOAK_EMAIL_THEME
	SMTP       *SMTPConfig
}

// SMTPConfig is Keycloak's realm smtpServer: the relay (AWS SES SMTP in
// every AWS environment) that sends verify-email, invitation,
// password-reset and conversion emails.
type SMTPConfig struct {
	Host            string // SMTP_HOST
	Port            int    // SMTP_PORT, default 587
	From            string // SMTP_FROM
	FromDisplayName string // SMTP_FROM_DISPLAY_NAME
	ReplyTo         string // SMTP_REPLY_TO
	User            string // SMTP_USER
	Password        string // SMTP_PASSWORD (a Kubernetes Secret key, never a plain value)
	StartTLS        bool   // SMTP_STARTTLS, default true
	SSL             bool   // SMTP_SSL, default false
}

// RealmConfigFromEnv reads RealmConfig. SMTP is nil when SMTP_HOST is
// unset. A partial or malformed SMTP setting is an error, so a typo fails
// startup instead of silently sending no email.
func RealmConfigFromEnv() (RealmConfig, error) {
	return realmConfigFromLookup(os.Getenv)
}

func realmConfigFromLookup(env func(string) string) (RealmConfig, error) {
	cfg := RealmConfig{
		LoginTheme: strings.TrimSpace(env("KEYCLOAK_LOGIN_THEME")),
		EmailTheme: strings.TrimSpace(env("KEYCLOAK_EMAIL_THEME")),
	}
	host := strings.TrimSpace(env("SMTP_HOST"))
	if host == "" {
		for _, k := range []string{"SMTP_FROM", "SMTP_USER", "SMTP_PASSWORD"} {
			if env(k) != "" {
				return RealmConfig{}, fmt.Errorf("realm config: %s is set but SMTP_HOST is not", k)
			}
		}
		return cfg, nil
	}
	s := &SMTPConfig{
		Host:            host,
		Port:            587,
		From:            strings.TrimSpace(env("SMTP_FROM")),
		FromDisplayName: strings.TrimSpace(env("SMTP_FROM_DISPLAY_NAME")),
		ReplyTo:         strings.TrimSpace(env("SMTP_REPLY_TO")),
		User:            strings.TrimSpace(env("SMTP_USER")),
		Password:        env("SMTP_PASSWORD"),
		StartTLS:        true,
	}
	if raw := strings.TrimSpace(env("SMTP_PORT")); raw != "" {
		p, err := strconv.Atoi(raw)
		if err != nil || p < 1 || p > 65535 {
			return RealmConfig{}, fmt.Errorf("realm config: SMTP_PORT=%q is not a port number", raw)
		}
		s.Port = p
	}
	for k, dst := range map[string]*bool{"SMTP_STARTTLS": &s.StartTLS, "SMTP_SSL": &s.SSL} {
		if raw := strings.TrimSpace(env(k)); raw != "" {
			b, err := strconv.ParseBool(raw)
			if err != nil {
				return RealmConfig{}, fmt.Errorf("realm config: %s=%q is not a boolean", k, raw)
			}
			*dst = b
		}
	}
	switch {
	case s.From == "":
		return RealmConfig{}, fmt.Errorf("realm config: SMTP_HOST is set but SMTP_FROM is not")
	case !strings.Contains(s.From, "@"):
		return RealmConfig{}, fmt.Errorf("realm config: SMTP_FROM=%q is not an email address", s.From)
	case (s.User == "") != (s.Password == ""):
		return RealmConfig{}, fmt.Errorf("realm config: SMTP_USER and SMTP_PASSWORD must be set together")
	case s.StartTLS && s.SSL:
		return RealmConfig{}, fmt.Errorf("realm config: SMTP_STARTTLS and SMTP_SSL are mutually exclusive")
	}
	cfg.SMTP = s
	return cfg, nil
}

// smtpServer renders s as Keycloak's realm smtpServer map (all values are
// strings in Keycloak's representation).
func (s *SMTPConfig) smtpServer() map[string]string {
	m := map[string]string{
		"host":     s.Host,
		"port":     strconv.Itoa(s.Port),
		"from":     s.From,
		"starttls": strconv.FormatBool(s.StartTLS),
		"ssl":      strconv.FormatBool(s.SSL),
		"auth":     strconv.FormatBool(s.User != ""),
	}
	for k, v := range map[string]string{"fromDisplayName": s.FromDisplayName, "replyTo": s.ReplyTo, "user": s.User, "password": s.Password} {
		if v != "" {
			m[k] = v
		}
	}
	return m
}

// ── Realm settings written with one partial realm PUT ───────────────────

// realmTemplateFlags are the template's realm-level login settings
// (password reset on, self-registration off, ...). gocloak's create call
// carries them for a new realm, but an existing realm (the shared trial
// realm, every dedicated realm) only gets them through this converge, so a
// realm created any other way still ends up with password reset on.
type realmTemplateFlags struct {
	ResetPasswordAllowed   *bool `json:"resetPasswordAllowed,omitempty"`
	RegistrationAllowed    *bool `json:"registrationAllowed,omitempty"`
	LoginWithEmailAllowed  *bool `json:"loginWithEmailAllowed,omitempty"`
	DuplicateEmailsAllowed *bool `json:"duplicateEmailsAllowed,omitempty"`
	EditUsernameAllowed    *bool `json:"editUsernameAllowed,omitempty"`
	BruteForceProtected    *bool `json:"bruteForceProtected,omitempty"`
	// Brute-force thresholds (HLD §11.4, gap G-5): temporary lockout after
	// FailureFactor failures, WaitIncrementSeconds doubling... up to
	// MaxFailureWaitSeconds; never a permanent lockout. Without these a
	// realm keeps Keycloak's defaults (30 failures).
	PermanentLockout            *bool `json:"permanentLockout,omitempty"`
	FailureFactor               *int  `json:"failureFactor,omitempty"`
	WaitIncrementSeconds        *int  `json:"waitIncrementSeconds,omitempty"`
	MaxFailureWaitSeconds       *int  `json:"maxFailureWaitSeconds,omitempty"`
	MaxDeltaTimeSeconds         *int  `json:"maxDeltaTimeSeconds,omitempty"`
	QuickLoginCheckMilliSeconds *int  `json:"quickLoginCheckMilliSeconds,omitempty"`
}

// realmSettings is the body of the partial realm PUT: the template's token
// settings and login flags, plus the environment's themes and SMTP relay
// and the MFA browser flow binding. Keycloak updates only the fields
// present.
type realmSettings struct {
	realmTokenSettings
	realmTemplateFlags
	LoginTheme  string            `json:"loginTheme,omitempty"`
	EmailTheme  string            `json:"emailTheme,omitempty"`
	SMTPServer  map[string]string `json:"smtpServer,omitempty"`
	BrowserFlow string            `json:"browserFlow,omitempty"`
}

func (s realmSettings) empty() bool {
	return s.realmTokenSettings == (realmTokenSettings{}) && s.realmTemplateFlags == (realmTemplateFlags{}) &&
		s.LoginTheme == "" && s.EmailTheme == "" && s.SMTPServer == nil && s.BrowserFlow == ""
}

// applyRealmSettings writes realmSettings onto realmName. browserFlow is
// the flow to bind ("" leaves the binding alone). A test template that
// sets nothing, with no environment config, is a no-op.
func (a *Admin) applyRealmSettings(ctx context.Context, tok, realmName, browserFlow string) error {
	raw, err := readRealmTemplate()
	if err != nil {
		return fmt.Errorf("read realm template: %w", err)
	}
	var s realmSettings
	if err := json.Unmarshal(raw, &s.realmTokenSettings); err != nil {
		return fmt.Errorf("decode realm template: %w", err)
	}
	if err := json.Unmarshal(raw, &s.realmTemplateFlags); err != nil {
		return fmt.Errorf("decode realm template: %w", err)
	}
	s.LoginTheme, s.EmailTheme, s.BrowserFlow = a.cfg.Realm.LoginTheme, a.cfg.Realm.EmailTheme, browserFlow
	if a.cfg.Realm.SMTP != nil {
		s.SMTPServer = a.cfg.Realm.SMTP.smtpServer()
	}
	if s.empty() {
		return nil
	}
	resp, err := a.client.GetRequestWithBearerAuth(ctx, tok).SetBody(s).Put(a.cfg.BaseURL + "/admin/realms/" + realmName)
	if err != nil {
		return err
	}
	if resp.IsError() {
		return fmt.Errorf("update realm: unexpected status %d: %s", resp.StatusCode(), resp.String())
	}
	return nil
}
