package runtime

import (
	"context"
	"fmt"
	"strings"

	"github.com/memcode-ai/memcode/internal/agent/permissions"
	"github.com/memcode-ai/memcode/internal/sandbox"
)

// Command approval and credential access are independent. Only grants from
// allow_credentials restore shielded credentials; classification supplies hints.

// shellRun is what one shell command runs with.
type shellRun struct {
	writes  []string // one-off allow_write grants
	creds   []string // credential classes lifted for this command
	missing []string // classes its tools use that it doesn't get
}

// noteMissingCredentials records likely credential needs without granting access.
func (s *Session) noteMissingCredentials(command string, rs *shellRun) {
	ids, _ := permissions.CredentialPlan(command)
	grants := s.credGrants.list()
	for _, id := range ids {
		if sandbox.Liftable(id) && !contains(rs.creds, id) && !contains(grants, id) {
			rs.missing = append(rs.missing, id)
		}
	}
}

func contains(xs []string, x string) bool {
	for _, y := range xs {
		if y == x {
			return true
		}
	}
	return false
}

// gateCredentials decides an allow_credentials request: ids lifted for this
// command, or a denial for the model. Session grants are recorded.
func (s *Session) gateCredentials(ctx context.Context, ids []string, command, cwd string) (once []string, denial string) {
	if s.readOnly || s.chatReadOnly || s.planCtl.Planning() {
		return nil, "denied: this session is read-only; allow_credentials can't be granted here"
	}
	for _, raw := range ids {
		id := strings.TrimSpace(raw)
		desc := ""
		if name, ok := strings.CutPrefix(id, "env:"); ok {
			if sandbox.EnvClass(name) == "" {
				continue // not hidden in the first place
			}
			if cls := sandbox.EnvClass(name); cls != "env" && !sandbox.Liftable(cls) {
				return nil, fmt.Sprintf("denied: %s can't be handed to a command", name)
			}
			desc = "the environment variable " + name
		} else if c, ok := sandbox.CredentialByID(id); !ok {
			var all []string
			for _, c := range sandbox.Catalog {
				if sandbox.Liftable(c.ID) {
					all = append(all, c.ID)
				}
			}
			return nil, fmt.Sprintf("denied: unknown credential %q; known: %s, or env:NAME", id, strings.Join(all, ", "))
		} else if !sandbox.Liftable(id) {
			return nil, fmt.Sprintf("denied: %s can't be handed to a command", c.Desc)
		} else {
			desc = "your " + c.Desc
		}
		if contains(s.credGrants.list(), id) {
			continue
		}
		switch s.effectiveMode() {
		case permissions.ModeAuto:
			if len(s.auth.active()) > 0 && s.interactiveGate() {
				if d, _ := s.authorizeCommand(withCredRequest(ctx, desc), command, s.auth.request(s.lastUserText), cwd); d == "allow" {
					s.allowNote("credentials: " + id)
					once = append(once, id)
					continue
				}
			}
		}
		if !s.interactiveGate() {
			return nil, fmt.Sprintf("denied: using %s needs the user's approval, which isn't available here", desc)
		}
		d := s.askApproval(ctx, ApprovalRequest{
			Title:  fmt.Sprintf("Let this command use %s (stays sandboxed)", desc),
			Label:  "Credentials",
			Detail: command,
			Reason: "reads " + desc + ", which the sandbox otherwise hides; the command and everything it runs can read them",
			Risk:   permissions.Dangerous.String(),
			RememberScopes: []ApprovalScope{
				{Key: "session", Label: "Yes, for every command this session"},
			},
		})
		if !d.Allow {
			return nil, "denied: " + orEmpty(d.Reason, "the user declined access to "+desc)
		}
		if d.RememberScope == "session" {
			s.credGrants.add(id)
			s.printf("  ✓ %s available to sandboxed commands for this session\n", desc)
			continue
		}
		once = append(once, id)
	}
	return once, ""
}

type credRequestKey struct{}

func withCredRequest(ctx context.Context, desc string) context.Context {
	return context.WithValue(ctx, credRequestKey{}, desc)
}

func credRequestFrom(ctx context.Context) string {
	v, _ := ctx.Value(credRequestKey{}).(string)
	return v
}

// credentialHint explains a failed command that ran without credentials its
// tools use. Advice for the model; nothing is retried.
func credentialHint(missing []string) string {
	if len(missing) == 0 {
		return ""
	}
	var descs []string
	for _, id := range missing {
		if c, ok := sandbox.CredentialByID(id); ok {
			descs = append(descs, c.Desc)
		}
	}
	q := make([]string, len(missing))
	for i, id := range missing {
		q[i] = fmt.Sprintf("%q", id)
	}
	return fmt.Sprintf("this command ran without %s (the sandbox hides stored credentials by default); if it needs them, request allow_credentials: [%s] for the authenticated step",
		strings.Join(descs, ", "), strings.Join(q, ", "))
}
