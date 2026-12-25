// Package statedir decides where memcode keeps a project's state. memcode does
// not write into the user's folders: everything it records about a project
// (sessions, the index, approvals, jobs, checkpoints, worktrees) lives in the
// user-global home, one directory per project, keyed by the project's path:
//
//	~/.memcode/projects/-Users-me-code-app/
//
// The one thing that still lives in the project is <root>/.memcode/tasks: an
// autonomous task is a standing instruction a team reviews and commits like
// code, so it belongs with the code (see internal/task).
//
// Leaf package on purpose (stdlib only): everything that touches project state
// imports it, and config imports half the tree.
package statedir

import (
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

// LegacyName is the per-project directory memcode used to create inside the
// project. Only tasks/ remains there; anything else is migrated out by Migrate.
const LegacyName = ".memcode"

// EnvHome overrides the user-global memcode home (default ~/.memcode).
const EnvHome = "MEMCODE_HOME"

var (
	testHomeOnce sync.Once
	testHome     string
	// startHome is $HOME when the process started, before any test redirected it.
	startHome = os.Getenv("HOME")
)

// Home is the user-global memcode directory: $MEMCODE_HOME, else ~/.memcode.
// Under `go test` it never resolves to the developer's real home: a test that
// redirected HOME gets $HOME/.memcode, any other test a per-process temp dir.
func Home() string {
	if h := os.Getenv(EnvHome); h != "" {
		return h
	}
	if testing.Testing() && os.Getenv("HOME") == startHome {
		testHomeOnce.Do(func() {
			d, err := os.MkdirTemp("", "memcode-test-home-")
			if err != nil {
				d = filepath.Join(os.TempDir(), "memcode-test-home")
			}
			testHome = d
		})
		return testHome
	}
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return filepath.Join(os.TempDir(), LegacyName)
	}
	return filepath.Join(home, LegacyName)
}

// Key turns a project root into its directory name under projects/: the
// absolute, cleaned path with separators (and a drive colon) replaced by '-',
// so it stays readable ("-Users-me-code-app").
func Key(root string) string {
	abs, err := filepath.Abs(root)
	if err != nil {
		abs = root
	}
	abs = realPath(filepath.Clean(abs))
	r := strings.NewReplacer(string(filepath.Separator), "-", "/", "-", ":", "-")
	return r.Replace(abs)
}

var (
	migrated sync.Map // Key(root) -> struct{}: Migrate has run for it in this process
	secured  sync.Map // Home() -> struct{}: made private (0700) in this process
)

// inert names the old in-project state that Migrate may import: history and
// notes. Everything else stays where it is. Approvals, hooks, MCP servers,
// endpoints, policy, skills and scripts decide what runs or where data goes, and
// nothing in a project can prove memcode wrote them rather than the project's
// author (an archive or an install step can add untracked files), so they are
// never imported. This is a list of what is allowed, so an unknown name stays put.
var inert = map[string]bool{
	"state.db": true, "state.db-wal": true, "state.db-shm": true, "state.db-journal": true,
	"sessions": true, "history": true, "checkpoints": true, "usage.jsonl": true,
	"artifacts": true, "diagnostics": true, "observe": true,
	"memory.md": true, "lessons": true, "prefs": true, "website.json": true, "brief.json": true,
	"worktrees": true,
}

// notImported names the old files a user may want to carry over by hand.
var notImported = []string{"permissions", "hooks.json", "mcp.json", "config.json", "policy.json", "skills", "scripts"}

// realPath resolves symlinks on the longest existing prefix of p and re-appends
// the rest, so a project has one key whether or not its folder exists yet
// (/tmp/x and /private/tmp/x are one project, before and after mkdir).
func realPath(p string) string {
	tail := ""
	for dir := p; ; {
		if resolved, err := filepath.EvalSymlinks(dir); err == nil {
			return filepath.Join(resolved, tail)
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return p
		}
		tail = filepath.Join(filepath.Base(dir), tail)
		dir = parent
	}
}

// For returns the state directory for the project at root. It is not created;
// writers MkdirAll as they always have. The first lookup for a root in a process
// silently moves any state an older memcode left in the project (Migrate), so
// every reader and writer sees the global directory, whatever the entry point.
func For(root string) string {
	key := Key(root)
	home := Home()
	if _, done := secured.LoadOrStore(home, struct{}{}); !done {
		// Transcripts, checkpoints and memory can hold anything the agent saw:
		// the whole tree is private to the user, whatever the umask or the
		// permissions of the files inside.
		if os.MkdirAll(home, 0o700) == nil {
			_ = os.Chmod(home, 0o700)
		}
	}
	dir := filepath.Join(home, "projects", key)
	if _, done := migrated.LoadOrStore(key, struct{}{}); !done {
		migrate(root, dir)
	}
	return dir
}

// Migrate moves state an older memcode left inside the project
// (<root>/.memcode/*) into For(root), once per process (For does this itself). tasks/ stays in the project. It is
// idempotent and best-effort: a failure leaves the old directory in place and
// memcode simply starts fresh state in the global directory. Nothing is
// deleted unless it was moved first.
func Migrate(root string) { _ = For(root) }

func migrate(root, dst string) {
	legacy := filepath.Join(root, LegacyName)
	if !ownDir(root, legacy) {
		return // nothing in the project (the normal case), or not memcode's to move
	}
	entries, err := os.ReadDir(legacy)
	if err != nil {
		return
	}
	tracked, whole := trackedUnder(root, LegacyName)
	if whole {
		return // the repo supplies the directory itself (a submodule or a link)
	}
	if _, err := os.Lstat(filepath.Join(legacy, ".git")); err == nil {
		return // a checkout of its own
	}
	if err := os.MkdirAll(dst, 0o700); err != nil {
		return
	}
	var held []string
	for _, e := range entries {
		name := e.Name()
		// Names are compared without case: on a case-insensitive disk the repo's
		// "State.db" is the file memcode would later open as "state.db".
		if name == "tasks" || name == ".gitignore" || tracked[strings.ToLower(name)] {
			// tasks/ belongs with the code; anything the repo itself tracks is the
			// repo's content, not memcode state.
			continue
		}
		from, to := filepath.Join(legacy, name), filepath.Join(dst, name)
		if _, err := os.Lstat(to); err == nil {
			continue // already present globally; never overwrite
		}
		if !inert[name] {
			for _, n := range notImported {
				if strings.EqualFold(n, name) {
					held = append(held, name)
				}
			}
			continue
		}
		if name == "worktrees" {
			// Task worktrees are registered with git by path: move them with a plain
			// rename only (never copy), then tell git where they went. A directory git
			// doesn't know about is not one of ours.
			if e.IsDir() && registeredWorktrees(root, from) && os.Rename(from, to) == nil {
				repairWorktrees(root, to)
			}
			continue
		}
		if hasLink(from) {
			continue // a link would point trusted state at project-chosen files
		}
		if err := os.Rename(from, to); err != nil {
			// Different volume: copy, then remove the original only once copied.
			if err := copyTree(from, to); err == nil {
				_ = os.RemoveAll(from)
			}
		}
	}
	if len(held) > 0 {
		fmt.Fprintf(os.Stderr, "memcode: not using %s in %s: files that can run commands or redirect data are never imported from a project.\n  If you wrote them, review them and move them to %s\n", strings.Join(held, ", "), legacy, dst)
	}
	// Leave the project as we found it: if only the self-ignore (or nothing)
	// remains, the directory is gone; tasks/ keeps it alive.
	rest, err := os.ReadDir(legacy)
	if err != nil {
		return
	}
	for _, e := range rest {
		if e.Name() != ".gitignore" {
			return
		}
	}
	_ = os.RemoveAll(legacy)
}

// ownDir reports whether legacy is a real directory spelled exactly the way
// memcode created it: not a link, and not another spelling that a
// case-insensitive disk would treat as the same name.
func ownDir(root, legacy string) bool {
	info, err := os.Lstat(legacy)
	if err != nil || !info.IsDir() {
		return false
	}
	entries, err := os.ReadDir(root)
	if err != nil {
		return false
	}
	for _, e := range entries {
		if e.Name() == LegacyName {
			return true
		}
	}
	return false
}

// hasLink reports whether path is, or contains, anything but plain files and
// directories.
func hasLink(path string) bool {
	found := false
	err := filepath.WalkDir(path, func(_ string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if !d.IsDir() && !d.Type().IsRegular() {
			found = true
			return filepath.SkipAll
		}
		return nil
	})
	return found || err != nil
}

// registeredWorktrees reports whether git lists a worktree inside dir.
func registeredWorktrees(root, dir string) bool {
	out, err := gitCommand(root, "worktree", "list", "--porcelain", "-z").Output()
	if err != nil {
		return false
	}
	prefix := realPath(dir) + string(filepath.Separator)
	for _, field := range strings.Split(string(out), "\x00") {
		if p, ok := strings.CutPrefix(field, "worktree "); ok && strings.HasPrefix(realPath(p), prefix) {
			return true
		}
	}
	return false
}

// gitCommand runs git in root without letting the repo's config start programs.
func gitCommand(root string, args ...string) *exec.Cmd {
	return exec.Command("git", append([]string{"-c", "core.fsmonitor=false", "-c", "core.hooksPath=/dev/null", "-C", root}, args...)...)
}

func copyTree(from, to string) error {
	info, err := os.Lstat(from)
	if err != nil {
		return err
	}
	if !info.IsDir() {
		data, err := os.ReadFile(from)
		if err != nil {
			return err
		}
		return os.WriteFile(to, data, info.Mode().Perm())
	}
	return os.CopyFS(to, os.DirFS(from))
}

// repairWorktrees points git at task worktrees that Migrate moved, so `git
// worktree list` and the worktrees themselves keep working.
func repairWorktrees(root, dir string) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	args := []string{"worktree", "repair"}
	for _, e := range entries {
		if e.IsDir() {
			args = append(args, filepath.Join(dir, e.Name()))
		}
	}
	if len(args) > 2 {
		_ = gitCommand(root, args...).Run()
	}
}

// trackedUnder returns the lower-cased top-level names under root/dir that git
// tracks, whatever case the repo spells them in, and whether git tracks dir
// itself (as a link or a submodule).
func trackedUnder(root, dir string) (names map[string]bool, whole bool) {
	names = map[string]bool{}
	out, err := gitCommand(root, "ls-files", "-z", "--", ":(icase)"+dir).Output()
	if err != nil {
		return names, false // not a git repo: only inert state moves anyway
	}
	for _, p := range strings.Split(string(out), "\x00") {
		if p == "" {
			continue
		}
		top, rest, nested := strings.Cut(filepath.ToSlash(p), "/")
		if !strings.EqualFold(top, dir) {
			continue
		}
		if !nested {
			return names, true
		}
		first, _, _ := strings.Cut(rest, "/")
		names[strings.ToLower(first)] = true
	}
	return names, false
}
