package runtime

import (
	"context"
	"fmt"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"

	"github.com/memcode-ai/memcode/internal/agent/permissions"
	"github.com/memcode-ai/memcode/internal/sandbox"
)

// credgrant.go — when an agent command gets stored credentials back from the
// shield (sandbox/credentials.go). Three ways, each narrow:
//
//   - a credential-clean command (only the tool itself: `gh run view`,
//     `git fetch`, `aws s3 ls | jq …`) gets that tool's own credentials;
//   - a command the user or the judge explicitly authorized (prompt, judge
//     allow, remembered rule, allow-all) gets its tools' credentials — never
//     a contained auto-allow, which no one looked at;
//   - allow_credentials asks for a class by id, for this command or the
//     session, never saved.
//
// Anything else runs without them; a failure then says how to ask.

// shellRun is what one shell command runs with.
type shellRun struct {
	writes  []string // one-off allow_write grants
	creds   []string // credential classes lifted for this command
	missing []string // classes its tools use that it doesn't get
}

// explicitLayers are gate layers where a person or the judge looked at the
// command.
var explicitLayers = map[string]bool{"prompt": true, "judge": true, "rule": true}

// liftCredentials fills rs.creds / rs.missing for an approved command.
func (s *Session) liftCredentials(command, cwd, layer string, rs *shellRun) {
	ids, clean := permissions.CredentialPlan(command)
	if len(ids) == 0 {
		return
	}
	if clean && contains(ids, "ssh") && strings.Contains(command, "git") && !s.gitHooksTrusted(cwd) {
		clean = false // git would run hooks the agent can edit, with the keys
	}
	explicit := explicitLayers[layer] || (layer == "mode" && s.effectiveMode() == permissions.ModeAllowAll)
	var lift []string
	for _, id := range ids {
		if sandbox.Liftable(id) {
			lift = append(lift, id)
		}
	}
	if clean || explicit {
		rs.creds = append(rs.creds, lift...)
		return
	}
	for _, id := range lift {
		if !contains(rs.creds, id) && !contains(s.credGrants.list(), id) {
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

var (
	hooksMu    sync.Mutex
	hooksCache = map[string]bool{}
)

// gitHooksTrusted reports whether git in dir runs only hooks the agent can't
// edit: core.hooksPath unset (hooks live in the protected .git/hooks) or
// pointing outside every writable root (husky's in-repo .husky/_ is not).
func (s *Session) gitHooksTrusted(cwd string) bool {
	dir := s.root
	if cwd != "" {
		if filepath.IsAbs(cwd) {
			dir = cwd
		} else {
			dir = filepath.Join(s.root, cwd)
		}
	}
	hooksMu.Lock()
	v, ok := hooksCache[dir]
	hooksMu.Unlock()
	if ok {
		return v
	}
	trusted := true
	if out, err := exec.Command("git", "-C", dir, "config", "--get", "core.hooksPath").Output(); err == nil {
		hp := strings.TrimSpace(string(out))
		if hp != "" {
			if !filepath.IsAbs(hp) {
				hp = filepath.Join(dir, hp)
			}
			pol := s.shellPolicy()
			trusted = !sandbox.Writable(pol, hp) || sandbox.Protected(pol, hp)
		}
	}
	hooksMu.Lock()
	hooksCache[dir] = trusted
	hooksMu.Unlock()
	return trusted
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
		case permissions.ModeAllowAll:
			once = append(once, id)
			continue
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
	return fmt.Sprintf("this command ran without %s (the sandbox hides stored credentials from commands that run other code); if it needs them, run the authenticated step on its own, or rerun with allow_credentials: [%s] — the user is asked",
		strings.Join(descs, ", "), strings.Join(q, ", "))
}
