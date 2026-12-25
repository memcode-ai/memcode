package runtime

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/memcode-ai/memcode/internal/agent/permissions"
	"github.com/memcode-ai/memcode/internal/scripts"
)

// A saved script passes the same gate as the commands in it: saving it never
// pre-approves what it does.
func TestScriptRunUsesShellGate(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	for _, mode := range []permissions.Mode{permissions.ModeAsk, permissions.ModeAuto, permissions.ModeAllowAll} {
		t.Run(string(mode), func(t *testing.T) {
			s := scriptSession(t)
			s.mode = mode
			var asked []ApprovalRequest
			s.approve = func(_ context.Context, r ApprovalRequest) ApprovalDecision {
				asked = append(asked, r)
				return ApprovalDecision{}
			}
			// Catastrophic (asks in every mode). The repo has no remote.
			if _, err := scripts.Save(s.root, "publish", "d", "touch marker\ngit push --force"); err != nil {
				t.Fatal(err)
			}
			r := s.script(t, `{"run":"publish"}`)
			if _, err := os.Stat(filepath.Join(s.root, "marker")); err == nil {
				t.Fatalf("script ran without approval of its commands (asked: %+v)", asked)
			}
			if !r.isError {
				t.Fatalf("expected a refusal, got %q", r.text())
			}
		})
	}
}
