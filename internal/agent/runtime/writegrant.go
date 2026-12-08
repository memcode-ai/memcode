package runtime

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"

	"github.com/memcode-ai/memcode/internal/agent/permissions"
	"github.com/memcode-ai/memcode/internal/sandbox"
	"github.com/memcode-ai/memcode/internal/statedir"
)

// writegrant.go — capability grants instead of escape hatches. When a command
// needs to write one more directory than the sandbox gives it, the agent asks
// for THAT (bash allow_write), and the command stays sandboxed. Grants live
// for one command, the session, or (as a "write:/abs/path" line in the
// permissions file) for good. outside_sandbox stays for genuine needs.

// writeGrantPrefix marks a persistent write grant in the permissions file.
const writeGrantPrefix = "write:"

// writeGrants is the session's granted extra write roots.
type writeGrants struct {
	mu    sync.Mutex
	paths []string
}

func (g *writeGrants) add(p string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	for _, x := range g.paths {
		if x == p {
			return
		}
	}
	g.paths = append(g.paths, p)
}

func (g *writeGrants) list() []string {
	g.mu.Lock()
	defer g.mu.Unlock()
	return append([]string(nil), g.paths...)
}

func (g *writeGrants) clear() {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.paths = nil
}

// persistentWriteGrants are the "write:" rules in the permissions file.
func (s *Session) persistentWriteGrants() []string {
	var out []string
	for _, a := range s.approvals {
		if p, ok := strings.CutPrefix(a.Pattern, writeGrantPrefix); ok && filepath.IsAbs(p) && !protectedName(p) {
			out = append(out, p)
		}
	}
	return out
}

// shellPolicy is the OS containment an agent shell command runs under: the
// mode's policy plus every session and persistent write grant.
func (s *Session) shellPolicy() sandbox.Policy { return s.shellPolicyWith(nil) }

// shellPolicyWith adds this command's one-off grants.
func (s *Session) shellPolicyWith(extra []string) sandbox.Policy {
	return s.shellPolicyFor(&shellRun{writes: extra})
}

// shellPolicyFor is the policy for one command: one-off write grants and the
// credentials lifted for it, plus every session grant.
func (s *Session) shellPolicyFor(rs *shellRun) sandbox.Policy {
	p := sandbox.PolicyFor(s.readOnly || s.chatReadOnly, s.root)
	if p.Mode == sandbox.Workspace {
		p.AllowWrite = append(append(append([]string(nil), s.persistentWriteGrants()...), s.writes.list()...), rs.writes...)
	}
	if p.Shield != nil && !s.readOnly && !s.chatReadOnly {
		p.Credentials = append(append([]string(nil), s.credGrants.list()...), rs.creds...)
	}
	return p
}

// resolveWritePath makes a requested path absolute and canonical (~ expands
// to home; relative paths resolve against the command's cwd).
func (s *Session) resolveWritePath(p, cwd string) string {
	p = strings.TrimSpace(p)
	if p == "~" || strings.HasPrefix(p, "~/") {
		if home, err := os.UserHomeDir(); err == nil {
			p = filepath.Join(home, strings.TrimPrefix(p, "~"))
		}
	}
	if !filepath.IsAbs(p) {
		base := s.root
		if cwd != "" {
			if filepath.IsAbs(cwd) {
				base = cwd
			} else {
				base = filepath.Join(s.root, cwd)
			}
		}
		p = filepath.Join(base, p)
	}
	return sandbox.Canon(filepath.Clean(p))
}

// writeGrantRefusal says why a path can never be granted, or "".
func writeGrantRefusal(p string) string {
	if p == "/" {
		return "the whole filesystem"
	}
	if home, err := os.UserHomeDir(); err == nil {
		h := sandbox.Canon(home)
		if p == h || strings.HasPrefix(h, p+"/") {
			return "your whole home directory"
		}
	}
	if st := sandbox.Canon(statedir.Home()); p == st || strings.HasPrefix(p, st+"/") {
		return "memcode's own state (it holds approvals and credentials)"
	}
	if sandbox.CredentialPath(sandbox.PolicyFor(false, "/"), p) {
		return "a stored credential"
	}
	return ""
}

// gateWrites decides a command's allow_write request. It returns the paths
// granted for this one command (session/persistent grants are recorded and
// apply through shellPolicy) or a denial for the model.
func (s *Session) gateWrites(ctx context.Context, paths []string, command, cwd string) (once []string, denial string) {
	if len(paths) == 0 {
		return nil, ""
	}
	if s.readOnly || s.chatReadOnly || s.planCtl.Planning() {
		return nil, "denied: this session is read-only; allow_write can't be granted here"
	}
	pol := s.shellPolicy()
	if pol.Mode != sandbox.Workspace {
		return nil, "" // no write containment to widen (sandbox disabled)
	}
	for _, raw := range paths {
		p := s.resolveWritePath(raw, cwd)
		if why := writeGrantRefusal(p); why != "" {
			return nil, fmt.Sprintf("denied: allow_write can't grant %s (%s); request a narrower directory", p, why)
		}
		protected := sandbox.Protected(pol, p)
		if sandbox.Writable(pol, p) && !protected {
			continue // already writable (or granted earlier)
		}
		switch s.effectiveMode() {
		case permissions.ModeAllowAll:
			once = append(once, p)
			continue
		case permissions.ModeAuto:
			// An active standing authorization can cover it; the judge decides,
			// and the prompt below is the fallback. No grants → no judge call.
			if len(s.auth.active()) > 0 && s.interactiveGate() {
				if d, _ := s.authorizeCommand(withWriteRequest(ctx, p), command, s.auth.request(s.lastUserText), cwd); d == "allow" {
					s.allowNote("write access: " + p)
					once = append(once, p)
					continue
				}
			}
		}
		if !s.interactiveGate() {
			return nil, fmt.Sprintf("denied: writing %s needs the user's approval, which isn't available here", p)
		}
		req := ApprovalRequest{
			Title:  fmt.Sprintf("Allow writes to %s (stays sandboxed)", p),
			Label:  "Write access",
			Detail: command,
			Reason: "writes outside the workspace: " + p,
			Risk:   permissions.Medium.String(),
			RememberScopes: []ApprovalScope{
				{Key: "session", Label: "Yes, for this session"},
				{Key: "always", Label: fmt.Sprintf("Yes, and don't ask again for writes to %s (this repo, saved)", p)},
			},
		}
		if protected {
			// A repo's config and hooks are code that later git commands run,
			// outside any sandbox: grantable for this command or session,
			// never saved.
			req.Reason = "changes protected git configuration or hooks (later git commands can run what it sets): " + p
			req.RememberScopes = req.RememberScopes[:1] // Execute (this command) or this session
		}
		d := s.askApproval(ctx, req)
		if !d.Allow {
			return nil, "denied: " + orEmpty(d.Reason, "the user declined write access to "+p)
		}
		switch d.RememberScope {
		case "session":
			s.writes.add(p)
			s.printf("  ✓ writes to %s allowed for this session (still sandboxed)\n", p)
		case "always":
			if protected {
				once = append(once, p) // never persisted, whatever the client sent
				continue
			}
			s.rememberWriteGrant(ctx, p)
		default:
			once = append(once, p)
		}
	}
	return once, ""
}

// rememberWriteGrant saves a persistent write grant and confirms it took.
func (s *Session) rememberWriteGrant(ctx context.Context, p string) {
	if err := permissions.Append(s.root, writeGrantPrefix+p, false); err != nil {
		s.writes.add(p) // still honoured this session
		s.printf("  ⚠ couldn't save the write grant (%v) — allowed for this session only\n", err)
		return
	}
	s.approvals = s.loadApprovals(ctx)
	if pol := s.shellPolicy(); !sandbox.Writable(pol, p) || sandbox.Protected(pol, p) {
		s.writes.add(p)
		s.printf("  ⚠ saved write:%s but it didn't reload — allowed for this session only\n", p)
		return
	}
	s.printf("  ✓ won't ask again for writes to %s (this repo, saved; still sandboxed)\n", p)
}

// interactiveGate reports whether a prompt can reach the user now.
func (s *Session) interactiveGate() bool {
	return !s.readOnly && !s.planCtl.Planning() && !s.planCtl.IsApplying()
}

// writeRequestKey tells the judge the decision is about write access.
type writeRequestKey struct{}

func withWriteRequest(ctx context.Context, path string) context.Context {
	return context.WithValue(ctx, writeRequestKey{}, path)
}

func writeRequestFrom(ctx context.Context) string {
	v, _ := ctx.Value(writeRequestKey{}).(string)
	return v
}

// sandboxDenial matches the ways a blocked write reports itself.
var sandboxDenial = regexp.MustCompile(`(?i)operation not permitted|read-only file system|permission denied|EPERM`)

// gitConfigDenial is git failing to write a protected config file.
var gitConfigDenial = regexp.MustCompile(`could not (?:write|lock) config file ([^:\n]+):`)

// protectedName: a persistent write grant never targets a repo's hooks or
// config or a shell startup file (those are granted per command or session).
func protectedName(p string) bool {
	if strings.Contains(p, "/.git/hooks") || strings.HasSuffix(p, "/.git/config") || strings.HasSuffix(p, "/config") && strings.Contains(p, "/.git/") {
		return true
	}
	switch filepath.Base(p) {
	case ".bashrc", ".bash_profile", ".bash_login", ".profile", ".zshrc", ".zshenv", ".zprofile", ".zlogin":
		return true
	}
	return false
}

// pathToken finds absolute or ~ paths in tool output.
var pathToken = regexp.MustCompile(`(?:~|/)[^\s'"():,;]*`)

// sandboxDenialHint explains a failed contained command whose output names a
// path outside the writable roots. It is advice for the model: the command is
// never retried automatically, inside or outside the sandbox.
func sandboxDenialHint(output string, pol sandbox.Policy, dir string) string {
	if !sandboxDenial.MatchString(output) {
		return ""
	}
	if m := gitConfigDenial.FindStringSubmatch(output); m != nil {
		cfg := m[1]
		if !filepath.IsAbs(cfg) {
			cfg = filepath.Join(dir, cfg)
		}
		cfg = sandbox.Canon(cfg)
		return fmt.Sprintf("the sandbox protects %s (git config can make later git commands run code); if this change is needed (git push -u, git remote add, git config), rerun with allow_write: [%q] — the user is asked, it applies to this command or session only, and it stays sandboxed", cfg, cfg)
	}
	for _, line := range strings.Split(output, "\n") {
		if !sandboxDenial.MatchString(line) {
			continue
		}
		for _, tok := range pathToken.FindAllString(line, -1) {
			tok = strings.TrimRight(tok, ".")
			if tok == "/" || len(tok) < 3 {
				continue
			}
			if strings.HasPrefix(tok, "~") {
				if home, err := os.UserHomeDir(); err == nil {
					tok = filepath.Join(home, strings.TrimPrefix(tok, "~"))
				}
			}
			c := sandbox.Canon(tok)
			if sandbox.Writable(pol, c) {
				continue
			}
			dir := c
			if st, err := os.Stat(c); err != nil || !st.IsDir() {
				dir = filepath.Dir(c)
			}
			return fmt.Sprintf("the sandbox blocked a write to %s; rerun with allow_write: [%q] to request it (it stays sandboxed — don't use outside_sandbox for this)", c, dir)
		}
	}
	return ""
}
