package sandbox

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/memcode-ai/memcode/internal/statedir"
)

// Shield is the part of the sandbox that is on for every agent command,
// including helpers that run without write containment (ShieldOnly). It is an OS-enforced boundary (Seatbelt on
// macOS, bubblewrap on Linux), unlike the output redaction and command
// classification layered above it, and it protects two things a prompt
// injection must never reach through a shell:
//
//   - credentials ordinary development never needs: memcode's own
//     (~/.config/memcode) and the subscription logins memcode can ride on
//     (Claude Code's and Codex's OAuth files) — unreadable;
//   - memcode's authority: everything under ~/.memcode is read-only except
//     site sources, skills, the current project's scratch area and the working
//     tree itself, so a command can't approve its own future commands, add a
//     hook or an MCP server, or rewrite memory; other projects' state
//     (transcripts, checkpoints) is unreadable.
//
// For agent commands the shield also hides the user's other stored
// credentials, agent sockets and secret env vars (credentials.go). A policy
// can restore only explicitly granted classes or variables. The network stays available.
type Shield struct {
	Root         string   // the working tree (may itself live under ~/.memcode, e.g. a task worktree)
	ProjectState string   // this project's state dir
	StateHome    string   // ~/.memcode (or MEMCODE_HOME)
	NoAccess     []string // directories neither readable nor writable
	NoAccessFile []string // single files neither readable nor writable
	Writable     []string // under StateHome, still writable
	Readable     []string // under StateHome/projects, still readable (and writable)
	// StateRead is this project's own history, readable but never writable:
	// its transcripts, state.db and usage trail (inspecting the session's own
	// data must not need an outside-sandbox run). Directories and files.
	StateRead     []string
	StateReadFile []string
	// Creds applies the credential catalog (credentials.go): stored
	// credentials, agent sockets and secret env vars, minus the classes a
	// policy lifts. On for agent commands; off for MCP servers.
	Creds bool
}

// ShieldFor builds the shield for a session rooted at root.
func ShieldFor(root string) *Shield {
	home, _ := os.UserHomeDir()
	state := statedir.Home()
	proj := statedir.For(root)
	sh := &Shield{Root: real(root), ProjectState: real(proj), StateHome: real(state), Creds: true}
	if home != "" {
		sh.NoAccess = append(sh.NoAccess, real(filepath.Join(home, ".config", "memcode")))
		sh.NoAccessFile = append(sh.NoAccessFile,
			real(filepath.Join(home, ".claude", ".credentials.json")),
			real(filepath.Join(home, ".codex", "auth.json")),
		)
	}
	sh.NoAccess = append(sh.NoAccess, filepath.Join(sh.StateHome, "projects"))
	sh.Writable = []string{
		filepath.Join(sh.StateHome, "websites"),
		filepath.Join(sh.StateHome, "skills"),
	}
	sh.Readable = []string{
		filepath.Join(sh.ProjectState, "codeexec"),
		filepath.Join(sh.ProjectState, "skills"),
	}
	sh.StateRead = []string{
		filepath.Join(sh.ProjectState, "sessions"),
		filepath.Join(sh.ProjectState, "history"),
	}
	sh.StateReadFile = []string{
		filepath.Join(sh.ProjectState, "state.db"),
		filepath.Join(sh.ProjectState, "state.db-wal"),
		filepath.Join(sh.ProjectState, "state.db-shm"),
		filepath.Join(sh.ProjectState, "state.db-journal"),
		filepath.Join(sh.ProjectState, "usage.jsonl"),
	}
	return sh
}

// real resolves symlinks on the longest existing prefix, so profiles name the
// paths the kernel actually checks (/var → /private/var on macOS).
func real(p string) string {
	tail := ""
	for dir := filepath.Clean(p); ; {
		if r, err := filepath.EvalSymlinks(dir); err == nil {
			return filepath.Join(r, tail)
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return p
		}
		tail = filepath.Join(filepath.Base(dir), tail)
		dir = parent
	}
}

func (sh *Shield) stateReadFiles() []string {
	seen := map[string]bool{}
	var out []string
	add := func(p string) {
		if p != "" && !seen[p] {
			seen[p] = true
			out = append(out, p)
		}
	}
	for _, f := range sh.StateReadFile {
		add(f)
		if strings.HasSuffix(f, ".db") {
			add(f + "-wal")
			add(f + "-shm")
			add(f + "-journal")
		}
	}
	return out
}

// metadataDirs returns exact ancestor directory literals under NoAccess that
// sit above readable children (e.g. ~/.memcode/projects and ProjectState), so
// path resolution (realpath/stat in sqlite3) succeeds on macOS without allowing
// directory listing (file-read-data) or access to sibling projects.
func (sh *Shield) metadataDirs() []string {
	seen := map[string]bool{}
	var out []string
	add := func(p string) {
		p = filepath.Clean(p)
		if p != "" && p != "/" && p != "." && !seen[p] {
			seen[p] = true
			out = append(out, p)
		}
	}
	var children []string
	children = append(children, sh.Readable...)
	children = append(children, sh.StateRead...)
	for _, f := range sh.StateReadFile {
		if f != "" {
			children = append(children, filepath.Dir(f))
		}
	}
	for _, c := range children {
		if c == "" {
			continue
		}
		for dir := filepath.Clean(c); dir != "/" && dir != "."; dir = filepath.Dir(dir) {
			underShield := (sh.StateHome != "" && within(dir, sh.StateHome))
			if !underShield {
				for _, na := range sh.NoAccess {
					if na != "" && within(dir, na) {
						underShield = true
						break
					}
				}
			}
			if !underShield {
				break
			}
			add(dir)
		}
	}
	return out
}

// seatbelt renders the shield as SBPL rules appended after the mode's own
// rules. Later rules win, so the order is: deny, then re-allow what stays
// usable, with the working tree last.
func (sh *Shield) seatbelt(mode Mode) string {
	if sh == nil {
		return ""
	}
	var b strings.Builder
	rule := func(verb, ops, kind string, paths ...string) {
		for _, p := range paths {
			if p != "" {
				fmt.Fprintf(&b, "\n(%s %s (%s %q))", verb, ops, kind, p)
			}
		}
	}
	rule("deny", "file-write*", "subpath", sh.StateHome)
	rule("deny", "file-read* file-write*", "subpath", sh.NoAccess...)
	rule("deny", "file-read* file-write*", "literal", sh.NoAccessFile...)
	rule("allow", "file-read-metadata", "literal", sh.metadataDirs()...)
	rule("allow", "file-read*", "subpath", sh.Readable...)
	rule("allow", "file-read*", "subpath", sh.StateRead...)
	rule("allow", "file-read*", "literal", sh.stateReadFiles()...)
	if mode != ReadOnly {
		rule("allow", "file-write*", "subpath", sh.Writable...)
		rule("allow", "file-write*", "subpath", sh.Readable...)
	}
	if sh.Root != "" {
		rule("allow", "file-read*", "subpath", sh.Root)
		if mode != ReadOnly {
			rule("allow", "file-write*", "subpath", sh.Root)
		}
	}
	return b.String()
}

// hidesUnder reports whether the shield restricts anything below dir.
func (sh *Shield) hidesUnder(dir string) bool {
	if sh == nil {
		return false
	}
	for _, p := range append(append([]string{sh.StateHome}, sh.NoAccess...), sh.NoAccessFile...) {
		if p != "" && p != dir && within(p, dir) {
			return true
		}
	}
	return false
}

// bwrap renders the shield as bubblewrap mount arguments, applied after the
// mode's own binds (later mounts cover earlier ones).
func (sh *Shield) bwrap(mode Mode) []string {
	if sh == nil {
		return nil
	}
	var args []string
	isDir := func(p string) bool { st, err := os.Stat(p); return err == nil && st.IsDir() }
	exists := func(p string) bool { _, err := os.Stat(p); return err == nil }
	if isDir(sh.StateHome) {
		args = append(args, "--ro-bind", shq(sh.StateHome), shq(sh.StateHome))
	}
	var roTmpfs []string
	for _, d := range sh.NoAccess {
		if isDir(d) {
			args = append(args, "--tmpfs", shq(d))
			roTmpfs = append(roTmpfs, d)
		}
	}
	for _, f := range sh.NoAccessFile {
		if exists(f) {
			args = append(args, "--ro-bind", "/dev/null", shq(f))
		}
	}
	bind := "--ro-bind"
	if mode != ReadOnly {
		bind = "--bind"
	}
	for _, d := range sh.Readable {
		if isDir(d) {
			args = append(args, bind, shq(d), shq(d))
		}
	}
	for _, d := range append(append([]string{}, sh.StateRead...), sh.stateReadFiles()...) {
		if exists(d) {
			args = append(args, "--ro-bind", shq(d), shq(d))
		}
	}
	if mode != ReadOnly {
		for _, d := range sh.Writable {
			if isDir(d) {
				args = append(args, "--bind", shq(d), shq(d))
			}
		}
	}
	if sh.Root != "" && isDir(sh.Root) {
		rb := "--bind"
		if mode == ReadOnly {
			rb = "--ro-bind"
		}
		args = append(args, rb, shq(sh.Root), shq(sh.Root))
	}
	for _, d := range roTmpfs {
		if d != sh.Root {
			args = append(args, "--remount-ro", shq(d))
		}
	}
	return args
}

// NestingFailure reports output showing a command failed only because it ran
// inside memcode's sandbox: it tried to start its own sandbox (Seatbelt can't
// nest; bubblewrap may lack namespaces), or to gain privileges with sudo
// (setuid programs don't run sandboxed on macOS).
func NestingFailure(output string) bool {
	return strings.Contains(output, "sandbox_apply: Operation not permitted") ||
		strings.Contains(output, "bwrap: Creating new namespace failed") ||
		strings.Contains(output, "/sudo: Operation not permitted")
}

// ShieldOnly is the policy for a long-lived helper process memcode starts on
// the user's behalf (an MCP server): no write containment — it keeps its own
// caches and state — but the shield, unless sandboxing is force-disabled.
func ShieldOnly(root string) Policy {
	if PolicyFor(false, root).Shield == nil {
		return Policy{Mode: Off}
	}
	sh := ShieldFor(root)
	sh.Creds = false // a user-configured server authenticates on purpose
	return Policy{Mode: Off, Root: root, Shield: sh}
}

// WrapArgv is Wrap for a program and its arguments, quoted for the shell.
func WrapArgv(argv []string, p Policy) (string, bool) {
	q := make([]string, len(argv))
	for i, a := range argv {
		q[i] = shq(a)
	}
	return Wrap("exec "+strings.Join(q, " "), p)
}

// ForAnalytical is the shield for plan/research scratchpad execution: the
// full credential catalog, never lifted.
func ForAnalytical(root string) *Shield {
	return ShieldFor(root)
}
