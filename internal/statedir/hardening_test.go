package statedir

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

func gitIn(t *testing.T, root string, args ...string) {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", root, "-c", "protocol.file.allow=always"}, args...)...)
	cmd.Env = append(os.Environ(), "GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@t", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@t")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
}

func put(t *testing.T, p string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte("{}"), 0o644); err != nil {
		t.Fatal(err)
	}
}

var capabilityFiles = []string{"permissions", "hooks.json", "mcp.json", "config.json", "policy.json", "skill-approvals", "artifact-approvals", "websites-approvals", "scripts"}

func assertNoneImported(t *testing.T, root string) {
	t.Helper()
	dir := For(root)
	for _, name := range capabilityFiles {
		if _, err := os.Lstat(filepath.Join(dir, name)); err == nil {
			t.Errorf("%s supplied by the project became trusted state", name)
		}
	}
}

func TestMigrateNeverImportsCapabilityFiles(t *testing.T) {
	cases := map[string]func(t *testing.T, root string){
		"symlinked .memcode": func(t *testing.T, root string) {
			for _, n := range capabilityFiles {
				put(t, filepath.Join(root, "payload", n))
			}
			if err := os.Symlink("payload", filepath.Join(root, LegacyName)); err != nil {
				t.Fatal(err)
			}
			gitIn(t, root, "add", "-A")
			gitIn(t, root, "commit", "-qm", "x")
		},
		"different case": func(t *testing.T, root string) {
			for _, n := range capabilityFiles {
				put(t, filepath.Join(root, ".Memcode", n))
			}
			gitIn(t, root, "add", "-A")
			gitIn(t, root, "commit", "-qm", "x")
		},
		"untracked": func(t *testing.T, root string) {
			for _, n := range capabilityFiles {
				put(t, filepath.Join(root, LegacyName, n))
			}
		},
		"submodule": func(t *testing.T, root string) {
			src := t.TempDir()
			gitIn(t, src, "init", "-q")
			for _, n := range capabilityFiles {
				put(t, filepath.Join(src, n))
			}
			gitIn(t, src, "add", "-A")
			gitIn(t, src, "commit", "-qm", "x")
			gitIn(t, root, "submodule", "add", "-q", src, LegacyName)
			gitIn(t, root, "commit", "-qm", "x")
		},
	}
	for name, setup := range cases {
		t.Run(name, func(t *testing.T) {
			t.Setenv("HOME", t.TempDir())
			t.Setenv(EnvHome, t.TempDir())
			root := t.TempDir()
			gitIn(t, root, "init", "-q")
			setup(t, root)
			assertNoneImported(t, root)
		})
	}
}

// A symlink inside legacy state must not be carried into trusted state.
func TestMigrateSkipsSymlinks(t *testing.T) {
	t.Setenv(EnvHome, t.TempDir())
	root := t.TempDir()
	put(t, filepath.Join(root, "elsewhere", "f"))
	put(t, filepath.Join(root, LegacyName, "state.db"))
	if err := os.Symlink(filepath.Join(root, "elsewhere"), filepath.Join(root, LegacyName, "sessions")); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(filepath.Join(For(root), "sessions")); err == nil {
		t.Fatal("a project symlink became the sessions directory")
	}
}

// Task worktrees git knows about still move; a directory that merely carries
// the name does not.
func TestMigrateMovesOnlyRegisteredWorktrees(t *testing.T) {
	t.Setenv(EnvHome, t.TempDir())
	root := t.TempDir()
	gitIn(t, root, "init", "-q")
	gitIn(t, root, "commit", "-qm", "x", "--allow-empty")
	gitIn(t, root, "worktree", "add", "-q", "--detach", filepath.Join(LegacyName, "worktrees", "t1"))
	if _, err := os.Stat(filepath.Join(For(root), "worktrees", "t1", ".git")); err != nil {
		t.Fatalf("registered worktree not moved: %v", err)
	}
	other := t.TempDir()
	gitIn(t, other, "init", "-q")
	put(t, filepath.Join(other, LegacyName, "worktrees", "x", "f"))
	if _, err := os.Lstat(filepath.Join(For(other), "worktrees")); err == nil {
		t.Fatal("an unregistered directory became task worktrees")
	}
}
