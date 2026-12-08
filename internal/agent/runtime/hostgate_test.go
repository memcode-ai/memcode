package runtime

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/memcode-ai/memcode/internal/agent/permissions"
	"github.com/memcode-ai/memcode/internal/agent/tools"
	"github.com/memcode-ai/memcode/internal/sandbox"
	"github.com/memcode-ai/memcode/internal/sandbox/sandboxtest"
)

// Deny is a ceiling: no remembered rule, grant or containment reverses it.
func TestDenyBeatsRulesGrantsAndSandbox(t *testing.T) {
	s, j, prompts := containedSession(t, permissions.ModeAllowAll)
	s.denyCommands = []string{"git push"}
	s.approvals = []permissions.Approval{{Pattern: "git *", Trusted: true}}
	s.auth.recordPlan("1. git push origin main", time.Now())
	ctx := withContained(context.Background(), true)
	ok, _, reason := s.gateCommand(ctx, permissions.Medium, false, "git push origin main", "")
	if ok || !strings.Contains(reason, "capabilities do not include") {
		t.Fatalf("deny must win: ok=%v reason=%q", ok, reason)
	}
	if j.take()["authorize"] != 0 || *prompts != 0 {
		t.Fatal("a denied command must not reach the judge or the user")
	}
}

// Without containment (sandbox disabled / no backend) nothing is "contained":
// a Dangerous local command goes to the judge in Auto.
func TestNoBackendNoContainedAllow(t *testing.T) {
	t.Setenv(sandbox.EnvVar, "0")
	s, j, _ := containedSession(t, permissions.ModeAuto)
	s.gateShell(context.Background(), "mv a.txt /opt/b.txt", "", false)
	if j.take()["authorize"] != 1 {
		t.Fatal("with the sandbox off, a Dangerous command must not be auto-allowed as contained")
	}
	if s.allowPending == "sandboxed" {
		t.Fatal("nothing is 'sandboxed' with the sandbox off")
	}
}

// A sandboxed command blocked from writing gets the allow_write hint and is
// run exactly once — never retried, inside or outside the sandbox.
func TestSandboxDenialHintedNeverRetried(t *testing.T) {
	sandboxtest.Require(t)
	s, _, _ := containedSession(t, permissions.ModeAuto)
	// The REAL home (the test harness points $HOME under the temp dir, which
	// is writable by policy): a probe there is outside the writable set.
	u, err := user.Current()
	if err != nil {
		t.Skip(err)
	}
	probe, err := os.MkdirTemp(u.HomeDir, ".memcode-deny-*")
	if err != nil {
		t.Skip(err)
	}
	defer os.RemoveAll(probe)
	counter := filepath.Join(t.TempDir(), "runs")
	target := filepath.Join(probe, "x")
	cmd := fmt.Sprintf("echo run >> %s; touch %s", counter, target)
	r := s.dispatch(context.Background(), tu("x", tools.Bash, fmt.Sprintf(`{"command":%q}`, cmd)))
	if !strings.Contains(r.text(), "allow_write") || !strings.Contains(r.text(), "sandbox blocked a write") {
		t.Fatalf("expected the allow_write hint:\n%s", r.text())
	}
	b, _ := os.ReadFile(counter)
	if n := strings.Count(string(b), "run"); n != 1 {
		t.Fatalf("the command ran %d times; it must never be retried", n)
	}
	if _, err := os.Stat(target); err == nil {
		t.Fatal("the blocked write happened")
	}
}

// Read Only: a contained Medium command runs with the network cut.
func TestReadOnlyContainedHasNoNetwork(t *testing.T) {
	sandboxtest.Require(t)
	if _, err := exec.LookPath("python3"); err != nil {
		t.Skip("python3")
	}
	s, _, _ := containedSession(t, permissions.ModeAuto)
	s.chatReadOnly = true
	cmd := `python3 -c "import urllib.request; urllib.request.urlopen('https://example.com', timeout=5); print('FET' + 'CHED')"`
	r := s.dispatch(context.Background(), tu("x", tools.Bash, fmt.Sprintf(`{"command":%q}`, cmd)))
	if strings.Contains(r.text(), "FETCHED") {
		t.Fatalf("Read Only's contained run reached the network:\n%s", r.text())
	}
	if strings.Contains(r.text(), "denied") {
		t.Fatalf("a contained Medium command should run (and fail to connect), not be refused:\n%s", r.text())
	}
}
