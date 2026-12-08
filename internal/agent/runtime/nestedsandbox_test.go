package runtime

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/memcode-ai/memcode/internal/agent/permissions"
	"github.com/memcode-ai/memcode/internal/agent/tools"
	"github.com/memcode-ai/memcode/internal/sandbox"
	"github.com/memcode-ai/memcode/internal/store"
	"github.com/memcode-ai/memcode/internal/wire"
)

// nestedSession is a normal session (shield on) in a process the probe
// reports as already inside another OS sandbox — what memcode sees when it
// runs under a parent memcode's bash or another agent's Seatbelt.
func nestedSession(t *testing.T) *Session {
	t.Helper()
	t.Setenv(sandbox.EnvVar, "")    // default policy: the shield wraps every command
	t.Setenv(sandbox.MarkerEnv, "") // the outside run below must not inherit a marker
	t.Cleanup(sandbox.SetProbeForTesting(sandbox.Availability{Backend: "seatbelt", Nested: true, Reason: "outer sandbox (test)"}))
	return newTodoSession(t)
}

// Nested: a command that needs memcode's sandbox is refused BEFORE it runs —
// no exit-71 round trip, and never silently run unconfined.
func TestBashNestedSandboxRefusesUpFront(t *testing.T) {
	s := nestedSession(t)
	s.approve = func(context.Context, ApprovalRequest) ApprovalDecision { return ApprovalDecision{Allow: true} }
	marker := filepath.Join(t.TempDir(), "ran")
	r := s.dispatch(context.Background(), tu("x", tools.Bash, fmt.Sprintf(`{"command":"touch %s"}`, marker)))
	if !r.isError || !strings.Contains(r.text(), "another OS sandbox") || !strings.Contains(r.text(), "outside_sandbox") {
		t.Fatalf("want an up-front nested refusal naming outside_sandbox, got isErr=%v %q", r.isError, r.text())
	}
	if _, err := os.Stat(marker); err == nil {
		t.Fatal("the refused command ran anyway")
	}
}

// The authorized way out: an APPROVED outside_sandbox run executes directly —
// not wrapped in another sandbox (no marker, no sandbox_apply) — and its
// approval was asked at Dangerous.
func TestBashOutsideSandboxApprovedRunsDirectly(t *testing.T) {
	s := nestedSession(t)
	var asked []ApprovalRequest
	s.approve = func(_ context.Context, req ApprovalRequest) ApprovalDecision {
		asked = append(asked, req)
		return ApprovalDecision{Allow: true}
	}
	out := filepath.Join(t.TempDir(), "out")
	cmd := fmt.Sprintf(`echo marker=$%s > %s`, sandbox.MarkerEnv, out)
	r := s.dispatch(context.Background(), tu("x", tools.Bash, fmt.Sprintf(`{"command":%q,"outside_sandbox":true}`, cmd)))
	if r.isError {
		t.Fatalf("approved outside run failed: %s", r.text())
	}
	got, err := os.ReadFile(out)
	if err != nil || strings.TrimSpace(string(got)) != "marker=" {
		t.Fatalf("outside run output = %q, %v; want it unwrapped (no %s)", got, err, sandbox.MarkerEnv)
	}
	if len(asked) != 1 || asked[0].Risk != permissions.Dangerous.String() {
		t.Fatalf("approval requests = %+v, want one at Dangerous", asked)
	}
}

// Denied outside_sandbox never runs: leaving the sandbox is never silent.
func TestBashOutsideSandboxDeniedDoesNotRun(t *testing.T) {
	s := nestedSession(t)
	s.approve = func(context.Context, ApprovalRequest) ApprovalDecision { return Denied("no") }
	marker := filepath.Join(t.TempDir(), "ran")
	r := s.dispatch(context.Background(), tu("x", tools.Bash, fmt.Sprintf(`{"command":"touch %s","outside_sandbox":true}`, marker)))
	if !r.isError {
		t.Fatalf("denied outside run must error, got %q", r.text())
	}
	if _, err := os.Stat(marker); err == nil {
		t.Fatal("denied outside run executed")
	}
}

// payloadProvider records what the classifier was sent.
type payloadProvider struct {
	json string
	mu   sync.Mutex
	sent []string
}

func (p *payloadProvider) Complete(_ context.Context, r wire.Request) (wire.Response, error) {
	p.mu.Lock()
	p.sent = append(p.sent, fmt.Sprintf("%+v", r))
	p.mu.Unlock()
	return wire.Response{StopReason: "end_turn", Blocks: []wire.Block{{Type: "text", Text: p.json}}}, nil
}

// The authorization judge is told the command runs OUTSIDE the sandbox, so it
// rules on what actually needs authorizing. Without it, a routine `go test`
// escalated to Dangerous was blocked as "not clearly authorized" even after
// the user authorized running the suite outside the sandbox.
func TestAuthorizeCommandSeesOutsideSandbox(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	p := &payloadProvider{json: `{"decision":"allow","grant_quote":"I authorize outside-sandbox test runs"}`}
	s := newSess(st, p, t.TempDir(), "sonnet", permissions.ModeAuto, io.Discard)
	if d, _ := s.authorizeCommand(withOutsideSandbox(ctx, true), "go test ./...", "I authorize outside-sandbox test runs", ""); d != "allow" {
		t.Fatalf("decision = %q", d)
	}
	if _, _ = s.authorizeCommand(ctx, "go test ./...", "run the tests", ""); len(p.sent) != 2 {
		t.Fatalf("judge calls = %d", len(p.sent))
	}
	if !strings.Contains(p.sent[0], "OUTSIDE memcode's OS sandbox") {
		t.Fatal("outside_sandbox run: the judge was not told the command leaves the sandbox")
	}
	if strings.Contains(p.sent[1], "OUTSIDE memcode's OS sandbox") {
		t.Fatal("an ordinary run must not carry the outside-sandbox note")
	}
}
