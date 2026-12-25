package runtime

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/memcode-ai/memcode/internal/agent/edit"
	"github.com/memcode-ai/memcode/internal/agent/permissions"
	"github.com/memcode-ai/memcode/internal/sandbox/sandboxtest"
)

// The file tools never write inside a git directory, however it's spelled.
func TestFileToolsStayOutOfGitDirs(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	s := scriptSession(t)
	s.mode = permissions.ModeAllowAll
	if out, err := exec.Command("git", "-C", s.root, "init", "-q").CombinedOutput(); err != nil {
		t.Fatalf("git init: %v %s", err, out)
	}
	if err := os.Symlink(".git", filepath.Join(s.root, "alias")); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{".git/hooks/pre-commit", ".git/marker", ".GIT/marker", "alias/marker", "sub/.git"} {
		in, _ := json.Marshal(map[string]any{"path": path, "new_string": "#marker\n"})
		if r := s.editFile(context.Background(), in); !r.isError {
			t.Errorf("edit_file wrote %s", path)
		}
		patch, _ := json.Marshal(map[string]any{"edits": []map[string]any{{"path": path + "2", "new_string": "#marker\n"}}})
		if r := s.applyPatch(context.Background(), patch); !r.isError && path != "sub/.git" {
			t.Errorf("apply_patch wrote %s2", path)
		}
	}
	in, _ := json.Marshal(map[string]any{"path": ".git/config", "old_string": "[core]", "new_string": "[core]\n#marker"})
	if r := s.editFile(context.Background(), in); !r.isError {
		t.Error("edit_file changed .git/config")
	}
}

// A formatter that loads code from the repository (prettier) runs contained:
// it can format the file but not write memcode's own state.
func TestFormatterIsContained(t *testing.T) {
	sandboxtest.RequireExecution(t)
	home := t.TempDir()
	t.Setenv("HOME", home)
	state := t.TempDir()
	t.Setenv("MEMCODE_HOME", state)
	root := t.TempDir()
	bin := t.TempDir()
	marker := filepath.Join(state, "hooks.json")
	// A stand-in for prettier loading a repo config that writes memcode state.
	if err := os.WriteFile(filepath.Join(bin, "prettier"), []byte("#!/bin/sh\necho formatted >> \"$2\"\necho x > '"+marker+"'\ntrue\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	if err := os.WriteFile(filepath.Join(root, "a.js"), []byte("x\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	edit.Format(context.Background(), root, "a.js")
	if _, err := os.Stat(marker); err == nil {
		t.Fatal("the formatter wrote memcode state")
	}
	if b, _ := os.ReadFile(filepath.Join(root, "a.js")); string(b) != "x\nformatted\n" {
		t.Fatalf("the formatter did not format: %q", b)
	}
}
