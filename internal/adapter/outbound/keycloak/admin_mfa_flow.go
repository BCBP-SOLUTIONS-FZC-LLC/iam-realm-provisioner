package keycloak

import (
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"strings"
)

// ── Conditional-MFA browser flow (HLD §6.5, §8.2.6; gap G-5) ─────────────
//
// Keycloak's built-in browser flow asks for an OTP only from users who
// already have one ("Browser - Conditional OTP", condition "user
// configured"), so the requires-mfa role had no effect at sign-in. Every
// realm this service owns gets a copy of that flow, bound as its browser
// flow, in which:
//
//   forms
//     Username Password Form                          REQUIRED
//     Browser - Conditional OTP                       CONDITIONAL
//       Condition - user configured                   REQUIRED
//       Condition - user role (requires-mfa, negated) REQUIRED   <- added
//       OTP Form                                      REQUIRED
//     requires-mfa                                    CONDITIONAL <- added
//       Condition - user role (requires-mfa)          REQUIRED
//       OTP Form                                      REQUIRED
//
// A requires-mfa holder always goes through the second subflow: with an
// OTP configured they are asked for it; without one, OTP Form (REQUIRED,
// not configured for the user) sets CONFIGURE_TOTP, so they enroll before
// the sign-in completes. Everyone else keeps the built-in behavior (asked
// only if they enrolled voluntarily). The negated condition keeps the two
// subflows exclusive, so nobody is asked twice. TOTP only for now; passkey
// enrollment is a later change.

const (
	mfaBrowserFlowAlias          = "tender-browser"
	mfaRequiredSubflowAlias      = "tender-browser requires-mfa"
	mfaRequiredConditionAlias    = "tender-requires-mfa"
	mfaNotRequiredConditionAlias = "tender-not-requires-mfa"

	providerConditionUserRole = "conditional-user-role"
	providerOTPForm           = "auth-otp-form"
)

// flowExecution is one row of GET .../flows/{alias}/executions. raw keeps
// the full representation so a requirement update round-trips every field.
type flowExecution struct {
	raw map[string]any
}

func (e flowExecution) str(k string) string {
	if s, ok := e.raw[k].(string); ok {
		return s
	}
	return ""
}
func (e flowExecution) id() string          { return e.str("id") }
func (e flowExecution) displayName() string { return e.str("displayName") }
func (e flowExecution) providerID() string  { return e.str("providerId") }
func (e flowExecution) requirement() string { return e.str("requirement") }
func (e flowExecution) configID() string    { return e.str("authenticationConfig") }
func (e flowExecution) isFlow() bool {
	b, ok := e.raw["authenticationFlow"].(bool)
	return ok && b
}
func (e flowExecution) level() int {
	if f, ok := e.raw["level"].(float64); ok {
		return int(f)
	}
	return 0
}

// children returns the direct children of execs[parent] (executions come
// depth-first, each carrying its nesting level).
func children(execs []flowExecution, parent int) []flowExecution {
	var out []flowExecution
	lvl := execs[parent].level()
	for _, e := range execs[parent+1:] {
		if e.level() <= lvl {
			break
		}
		if e.level() == lvl+1 {
			out = append(out, e)
		}
	}
	return out
}

func findFlow(execs []flowExecution, match func(flowExecution) bool) int {
	for i, e := range execs {
		if e.isFlow() && match(e) {
			return i
		}
	}
	return -1
}

func (a *Admin) authURL(realm string, parts ...string) string {
	for i, p := range parts {
		parts[i] = url.PathEscape(p)
	}
	return a.cfg.BaseURL + "/admin/realms/" + url.PathEscape(realm) + "/authentication/" + strings.Join(parts, "/")
}

// authCall sends one admin request under /authentication. A 409 counts as
// success when okConflict (a concurrent replica created the same thing).
func (a *Admin) authCall(ctx context.Context, tok, method, u string, body, out any, okConflict bool) error {
	req := a.client.GetRequestWithBearerAuth(ctx, tok)
	if body != nil {
		req = req.SetBody(body)
	}
	resp, err := req.Execute(method, u)
	if err != nil {
		return err
	}
	if resp.StatusCode() == 409 && okConflict {
		return nil
	}
	if resp.IsError() {
		return fmt.Errorf("%s %s: unexpected status %d: %s", method, u, resp.StatusCode(), resp.String())
	}
	if out != nil {
		if err := json.Unmarshal(resp.Body(), out); err != nil {
			return fmt.Errorf("%s %s: decode: %w", method, u, err)
		}
	}
	return nil
}

// flowExecutions lists the tender-browser flow's executions.
func (a *Admin) flowExecutions(ctx context.Context, tok, realm string) ([]flowExecution, error) {
	var rows []map[string]any
	if err := a.authCall(ctx, tok, "GET", a.authURL(realm, "flows", mfaBrowserFlowAlias, "executions"), nil, &rows, false); err != nil {
		return nil, err
	}
	out := make([]flowExecution, len(rows))
	for i, r := range rows {
		out[i] = flowExecution{raw: r}
	}
	return out, nil
}

// ensureMFAFlow creates or converges the tender-browser flow in realm. It
// returns the alias to bind as the realm's browser flow. Every step is
// idempotent; a flow shape it cannot recognize is an error, so drift is
// surfaced instead of leaving MFA unenforced.
func (a *Admin) ensureMFAFlow(ctx context.Context, tok, realm string) (string, error) {
	var flows []map[string]any
	if err := a.authCall(ctx, tok, "GET", a.authURL(realm, "flows"), nil, &flows, false); err != nil {
		return "", fmt.Errorf("mfa_flow: list flows: %w", err)
	}
	exists := false
	for _, f := range flows {
		if f["alias"] == mfaBrowserFlowAlias {
			exists = true
			break
		}
	}
	if !exists {
		if err := a.authCall(ctx, tok, "POST", a.authURL(realm, "flows", "browser", "copy"),
			map[string]string{"newName": mfaBrowserFlowAlias}, nil, true); err != nil {
			return "", fmt.Errorf("mfa_flow: copy browser flow: %w", err)
		}
	}

	execs, err := a.flowExecutions(ctx, tok, realm)
	if err != nil {
		return "", fmt.Errorf("mfa_flow: executions: %w", err)
	}
	forms := findFlow(execs, func(e flowExecution) bool { return e.level() == 0 && strings.HasSuffix(e.displayName(), "forms") })
	if forms < 0 {
		return "", fmt.Errorf("mfa_flow: realm %q: no forms subflow in %q", realm, mfaBrowserFlowAlias)
	}
	formsAlias := execs[forms].displayName()
	condOTP := findFlow(execs, func(e flowExecution) bool {
		return e.level() == 1 && strings.Contains(e.displayName(), "Conditional OTP")
	})
	if condOTP < 0 {
		return "", fmt.Errorf("mfa_flow: realm %q: no Conditional OTP subflow in %q", realm, mfaBrowserFlowAlias)
	}

	// 1. The built-in OTP subflow skips requires-mfa holders (they take
	// the subflow below), so nobody is asked twice.
	if err := a.ensureRoleCondition(ctx, tok, realm, execs[condOTP].displayName(), mfaNotRequiredConditionAlias, true); err != nil {
		return "", err
	}

	// 2. The requires-mfa subflow.
	if err := a.ensureSubflow(ctx, tok, realm, formsAlias, mfaRequiredSubflowAlias, "CONDITIONAL",
		"MFA for users holding the requires-mfa realm role (enrolls TOTP when absent)"); err != nil {
		return "", err
	}
	if err := a.ensureRoleCondition(ctx, tok, realm, mfaRequiredSubflowAlias, mfaRequiredConditionAlias, false); err != nil {
		return "", err
	}

	// 3. The second factor: OTP Form, REQUIRED, so a holder with no OTP is
	// made to enroll before the sign-in completes. (Recovery codes are not
	// offered: in Keycloak 26.0 a REQUIRED subflow of ALTERNATIVEs rejects a
	// user with none configured instead of enrolling them — verified — and
	// there is no condition that tells "has OTP" from "has none".)
	return mfaBrowserFlowAlias, a.ensureChild(ctx, tok, realm, mfaRequiredSubflowAlias, providerOTPForm, "REQUIRED")
}

// ensureSubflow adds subflow alias under parent when absent and sets its
// requirement.
func (a *Admin) ensureSubflow(ctx context.Context, tok, realm, parent, alias, req, description string) error {
	execs, err := a.flowExecutions(ctx, tok, realm)
	if err != nil {
		return fmt.Errorf("mfa_flow: executions: %w", err)
	}
	if findFlow(execs, func(e flowExecution) bool { return e.displayName() == alias }) < 0 {
		// A subflow alias is unique in a realm: a replica that lost the race
		// gets 409, which is fine.
		if err := a.authCall(ctx, tok, "POST", a.authURL(realm, "flows", parent, "executions", "flow"), map[string]string{
			"alias": alias, "type": "basic-flow", "provider": "registration-page-form", "description": description,
		}, nil, true); err != nil {
			return fmt.Errorf("mfa_flow: add subflow %q: %w", alias, err)
		}
	}
	return a.ensureRequirement(ctx, tok, realm, func(e flowExecution) bool { return e.isFlow() && e.displayName() == alias }, req)
}

// deleteExecution removes e. A 404 counts as done: another replica
// converging at the same moment may have deleted the same duplicate.
func (a *Admin) deleteExecution(ctx context.Context, tok, realm string, e flowExecution) error {
	resp, err := a.client.GetRequestWithBearerAuth(ctx, tok).Delete(a.authURL(realm, "executions", e.id()))
	if err == nil && resp.IsError() && resp.StatusCode() != 404 {
		err = fmt.Errorf("unexpected status %d: %s", resp.StatusCode(), resp.String())
	}
	if err != nil {
		return fmt.Errorf("mfa_flow: delete %s %s: %w", e.displayName(), e.id(), err)
	}
	return nil
}

// subflowChildren returns the direct children of the subflow named alias.
func (a *Admin) subflowChildren(ctx context.Context, tok, realm, alias string) ([]flowExecution, error) {
	execs, err := a.flowExecutions(ctx, tok, realm)
	if err != nil {
		return nil, fmt.Errorf("mfa_flow: executions: %w", err)
	}
	i := findFlow(execs, func(e flowExecution) bool { return e.displayName() == alias })
	if i < 0 {
		return nil, fmt.Errorf("mfa_flow: realm %q: subflow %q not found", realm, alias)
	}
	return children(execs, i), nil
}

// ensureChildExec makes provider appear exactly once directly under
// subflow alias, with requirement req, and returns it.
//
// Exactly once: Keycloak accepts duplicate executions, and every server
// replica converges the shared realm at startup, so two replicas can both
// add one. A duplicate role condition with no config never matches, which
// would silently switch MFA off for the subflow. So after adding, extras
// are deleted, keeping the configured one (else the first) — the same
// choice on every replica, whatever order they run in.
func (a *Admin) ensureChildExec(ctx context.Context, tok, realm, alias, provider, req string) (flowExecution, error) {
	find := func() ([]flowExecution, error) {
		kids, err := a.subflowChildren(ctx, tok, realm, alias)
		if err != nil {
			return nil, err
		}
		var out []flowExecution
		for _, k := range kids {
			if !k.isFlow() && k.providerID() == provider {
				out = append(out, k)
			}
		}
		return out, nil
	}
	matches, err := find()
	if err != nil {
		return flowExecution{}, err
	}
	if len(matches) == 0 {
		if err := a.authCall(ctx, tok, "POST", a.authURL(realm, "flows", alias, "executions", "execution"),
			map[string]string{"provider": provider}, nil, false); err != nil {
			return flowExecution{}, fmt.Errorf("mfa_flow: add %s to %q: %w", provider, alias, err)
		}
		if matches, err = find(); err != nil {
			return flowExecution{}, err
		} else if len(matches) == 0 {
			return flowExecution{}, fmt.Errorf("mfa_flow: realm %q: %s missing from %q after adding it", realm, provider, alias)
		}
	}
	keep := 0
	for i, m := range matches {
		if m.configID() != "" {
			keep = i
			break
		}
	}
	for i, m := range matches {
		if i != keep {
			if err := a.deleteExecution(ctx, tok, realm, m); err != nil {
				return flowExecution{}, err
			}
		}
	}
	e := matches[keep]
	if e.requirement() != req {
		e.raw["requirement"] = req
		if err := a.authCall(ctx, tok, "PUT", a.authURL(realm, "flows", mfaBrowserFlowAlias, "executions"), e.raw, nil, false); err != nil {
			return e, fmt.Errorf("mfa_flow: set %s in %q %s: %w", provider, alias, req, err)
		}
	}
	return e, nil
}

func (a *Admin) ensureChild(ctx context.Context, tok, realm, alias, provider, req string) error {
	_, err := a.ensureChildExec(ctx, tok, realm, alias, provider, req)
	return err
}

// ensureRoleCondition puts a REQUIRED "Condition - user role" on
// requires-mfa (negated when negate) into subflow alias, its config under
// cfgAlias converged to exactly that.
func (a *Admin) ensureRoleCondition(ctx context.Context, tok, realm, alias, cfgAlias string, negate bool) error {
	e, err := a.ensureChildExec(ctx, tok, realm, alias, providerConditionUserRole, "REQUIRED")
	if err != nil {
		return err
	}
	cfg := map[string]any{
		"alias":  cfgAlias,
		"config": map[string]string{"condUserRole": RequiresMFARoleName, "negate": fmt.Sprint(negate)},
	}
	if id := e.configID(); id != "" {
		cfg["id"] = id
		if err := a.authCall(ctx, tok, "PUT", a.authURL(realm, "config", id), cfg, nil, false); err != nil {
			return fmt.Errorf("mfa_flow: update %s config: %w", cfgAlias, err)
		}
		return nil
	}
	if err := a.authCall(ctx, tok, "POST", a.authURL(realm, "executions", e.id(), "config"), cfg, nil, false); err != nil {
		return fmt.Errorf("mfa_flow: create %s config: %w", cfgAlias, err)
	}
	return nil
}

// ensureRequirement sets the first execution matching match to req.
func (a *Admin) ensureRequirement(ctx context.Context, tok, realm string, match func(flowExecution) bool, req string) error {
	execs, err := a.flowExecutions(ctx, tok, realm)
	if err != nil {
		return fmt.Errorf("mfa_flow: executions: %w", err)
	}
	for _, e := range execs {
		if !match(e) {
			continue
		}
		if e.requirement() == req {
			return nil
		}
		e.raw["requirement"] = req
		if err := a.authCall(ctx, tok, "PUT", a.authURL(realm, "flows", mfaBrowserFlowAlias, "executions"), e.raw, nil, false); err != nil {
			return fmt.Errorf("mfa_flow: set %s %s: %w", e.displayName(), req, err)
		}
		return nil
	}
	return fmt.Errorf("mfa_flow: realm %q: execution to set %s not found", realm, req)
}
