package permissions

import (
	"strings"
	"time"
)

// Approval is a remembered allow-rule (the matching view of a stored
// permission). It is intentionally decoupled from the storage layer.
type Approval struct {
	ID      string
	Pattern string
	Cwd     string // "" = any cwd
	Trusted bool   // may approve catastrophic commands
	// Digest binds an outside-sandbox approval of an agent-writable file to
	// its bytes (sha256 hex of the file the pattern names); "" = unbound.
	Digest    string
	ExpiresAt *time.Time
}

// Match reports whether the approvals cover the command (in cwd) at time
// now: every part that isn't Safe must be covered (MatchCompound). A
// catastrophic command matches only Trusted rules. It returns the rule that
// covered the riskiest part.
func Match(approvals []Approval, command, cwd string, catastrophic bool, now time.Time) (Approval, bool) {
	r := MatchCompound(trustedIf(approvals, catastrophic), command, MatchOptions{RuleCwd: cwd, Now: now})
	return r.Rule, r.OK
}

// trustedIf keeps only trusted rules when the whole command is catastrophic.
func trustedIf(approvals []Approval, catastrophic bool) []Approval {
	if !catastrophic {
		return approvals
	}
	var out []Approval
	for _, a := range approvals {
		if a.Trusted {
			out = append(out, a)
		}
	}
	return out
}

// EffectiveCommand strips leading env-assignments (VAR=val, VAR=$(...)), returning the
// command starting at its REAL binary. Used so the "don't ask again" rule keys on and
// matches the actual command, not the assignment prefix. It uses the shell parser: the
// first simple command's first argument is where the binary starts.
func EffectiveCommand(command string) string {
	command = strings.TrimSpace(command)
	if c, ok := firstCall(command); ok {
		if off := int(c.Args[0].Pos().Offset()); off >= 0 && off <= len(command) {
			return strings.TrimSpace(command[off:])
		}
	}
	return command
}

// CommandHead is the real binary of a command (basename, after env-assignments +
// substitutions are stripped) — the token a remembered approval should key on.
func CommandHead(command string) string {
	c, ok := firstCall(strings.TrimSpace(command))
	if !ok {
		return ""
	}
	head := wordText(c.Args[0])
	if i := strings.LastIndexByte(head, '/'); i >= 0 {
		head = head[i+1:]
	}
	return head
}

// globMatch matches a command against a pattern where '*' is a wildcard.
// Without a '*', it requires an exact match.
func globMatch(pattern, s string) bool {
	pattern = strings.TrimSpace(pattern)
	if !strings.Contains(pattern, "*") {
		return pattern == s
	}
	parts := strings.Split(pattern, "*")
	n := len(parts)

	// Anchor the head (unless the pattern starts with '*').
	if parts[0] != "" {
		if !strings.HasPrefix(s, parts[0]) {
			return false
		}
		s = s[len(parts[0]):]
	}
	// Anchor the tail (unless the pattern ends with '*').
	if parts[n-1] != "" {
		if !strings.HasSuffix(s, parts[n-1]) {
			return false
		}
		s = s[:len(s)-len(parts[n-1])]
	}
	// Remaining interior segments must appear in order.
	for i := 1; i < n-1; i++ {
		p := parts[i]
		if p == "" {
			continue
		}
		idx := strings.Index(s, p)
		if idx < 0 {
			return false
		}
		s = s[idx+len(p):]
	}
	return true
}
