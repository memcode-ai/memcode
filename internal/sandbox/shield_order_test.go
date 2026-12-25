package sandbox_test

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/memcode-ai/memcode/internal/sandbox"
	"github.com/memcode-ai/memcode/internal/sandbox/sandboxtest"
)

// The protections that keep git directories in place must not undo the ones that
// hide memcode's state, wherever the two sit relative to each other.
func TestPinnedDirsDoNotUncoverShieldedState(t *testing.T) {
	sandboxtest.RequireExecution(t)
	base := t.TempDir()
	root := filepath.Join(base, "repo")
	state := filepath.Join(base, "state")
	other := filepath.Join(state, "projects", "other")
	for _, d := range []string{filepath.Join(root, ".git", "hooks"), other} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	secret := filepath.Join(other, "secret")
	if err := os.WriteFile(secret, []byte("s"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", filepath.Join(base, "home"))
	t.Setenv("MEMCODE_HOME", state)
	run := func(command string) error {
		line, ok := sandbox.Wrap(command, sandbox.PolicyFor(false, root))
		if !ok {
			t.Fatal("not wrapped")
		}
		return exec.Command("/bin/sh", "-c", line).Run()
	}
	if err := run("echo x > '" + filepath.Join(state, "hooks.json") + "'"); err == nil {
		t.Error("wrote memcode state")
	}
	if err := run("cat '" + secret + "'"); err == nil {
		t.Error("read another project's state")
	}
	if err := run("mv .git moved"); err == nil {
		t.Error("moved the git dir")
	}
}
