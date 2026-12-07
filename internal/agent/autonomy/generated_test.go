package autonomy

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestGeneratedWorkspaceCommitAndRollback(t *testing.T) {
	home := t.TempDir()
	root, err := InitializeGeneratedWorkspace(home)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "artifact.txt"), []byte("v1"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := CommitGenerated(root, "v1"); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("git", "rev-parse", "HEAD")
	cmd.Dir = root
	out, err := cmd.Output()
	if err != nil {
		t.Fatal(err)
	}
	rev := strings.TrimSpace(string(out))
	if err := os.WriteFile(filepath.Join(root, "artifact.txt"), []byte("regression"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := RollbackGenerated(root, rev); err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(filepath.Join(root, "artifact.txt"))
	if string(b) != "v1" {
		t.Fatalf("content=%q", b)
	}
}
