package runtime

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/memcode-ai/memcode/internal/agent/permissions"
)

func liftFor(s *Session, cmd string) *shellRun {
	rs := &shellRun{}
	if ok, _, d := s.gateShellRun(withContained(context.Background(), true), cmd, "", false, rs); !ok {
		rs.missing = append(rs.missing, "DENIED:"+d)
	}
	return rs
}

// Both automatic and interactive command approvals leave credentials shielded.
func TestCredentialLifting(t *testing.T) {
	s, _, _ := containedSession(t, permissions.ModeAuto)
	if rs := liftFor(s, "gh run view 1 --log | tail -20"); len(rs.creds) != 0 || !contains(rs.missing, "github") {
		t.Fatalf("a clean gh read must remain shielded: %+v", rs)
	}
	rs := liftFor(s, "npm install && npm test")
	if len(rs.creds) != 0 || !contains(rs.missing, "npm") {
		t.Fatalf("contained auto-allowed npm install must run without the npm token: %+v", rs)
	}
	if h := credentialHint(rs.missing); !strings.Contains(h, `allow_credentials: ["npm"]`) {
		t.Fatalf("hint = %q", h)
	}
	if rs := liftFor(s, "python3 x.py && cat ~/.aws/credentials"); len(rs.creds) != 0 {
		t.Fatalf("no tool, no credentials: %+v", rs)
	}
	// Ask mode: command approval is not approval to use the npm token.
	a, _, _ := containedSession(t, permissions.ModeAsk)
	var req ApprovalRequest
	a.approve = func(_ context.Context, r ApprovalRequest) ApprovalDecision { req = r; return Allowed() }
	if rs := liftFor(a, "npm install"); len(rs.creds) != 0 || !contains(rs.missing, "npm") {
		t.Fatalf("an approved command must remain shielded: %+v", rs)
	}
	if req.Title == "" || strings.Contains(req.Reason, "credentials") {
		t.Fatalf("expected a command-only prompt: %+v", req)
	}
	all, _, _ := containedSession(t, permissions.ModeAllowAll)
	if rs := liftFor(all, "git fetch origin"); len(rs.creds) != 0 || !contains(rs.missing, "ssh") {
		t.Fatalf("allow-all command mode must not lift the shield: %+v", rs)
	}
}

// allow_credentials: asks with the specific class, session or this command,
// never saved; unknown and memcode ids refused; read-only refused.
func TestAllowCredentials(t *testing.T) {
	s, _, _ := containedSession(t, permissions.ModeAsk)
	var req ApprovalRequest
	s.approve = func(_ context.Context, r ApprovalRequest) ApprovalDecision { req = r; return Allowed() }
	once, d := s.gateCredentials(context.Background(), []string{"npm"}, "npm install", "")
	if d != "" || len(once) != 1 || !strings.Contains(req.Title, "npm/yarn registry tokens") || len(req.RememberScopes) != 1 {
		t.Fatalf("once=%v d=%q req=%+v", once, d, req)
	}
	s.approve = func(_ context.Context, r ApprovalRequest) ApprovalDecision {
		return ApprovalDecision{Allow: true, RememberScope: "session"}
	}
	if _, d := s.gateCredentials(context.Background(), []string{"env:OPENAI_API_KEY"}, "python3 eval.py", ""); d != "" {
		t.Fatal(d)
	}
	if p := s.shellPolicy(); !contains(p.Credentials, "env:OPENAI_API_KEY") {
		t.Fatalf("session grant must apply to later commands: %v", p.Credentials)
	}
	for _, bad := range []string{"memcode", "nope"} {
		if _, d := s.gateCredentials(context.Background(), []string{bad}, "x", ""); !strings.HasPrefix(d, "denied") {
			t.Errorf("%s must be refused: %q", bad, d)
		}
	}
	if _, d := s.gateCredentials(context.Background(), []string{"env:MEMCODE_CREDENTIALS"}, "x", ""); !strings.HasPrefix(d, "denied") {
		t.Errorf("memcode's env credentials must be refused: %q", d)
	}
	if b, _ := os.ReadFile(permissions.FilePath(s.root)); strings.Contains(string(b), "npm") || strings.Contains(string(b), "OPENAI") {
		t.Fatalf("credential grants are never saved:\n%s", b)
	}
	s.chatReadOnly = true
	if p := s.shellPolicy(); len(p.Credentials) != 0 {
		t.Fatalf("read-only mode must not use existing grants: %v", p.Credentials)
	}
	if _, d := s.gateCredentials(context.Background(), []string{"aws"}, "x", ""); !strings.Contains(d, "read-only") {
		t.Fatalf("read-only: %q", d)
	}
	s.chatReadOnly = false
	s.approve = func(context.Context, ApprovalRequest) ApprovalDecision {
		return ApprovalDecision{Interrupt: true}
	}
	s.askApproval(context.Background(), ApprovalRequest{Title: "stop task"})
	if p := s.shellPolicy(); len(p.Credentials) != 0 {
		t.Fatalf("interrupt must clear credential grants: %v", p.Credentials)
	}
	if why := writeGrantRefusal(filepath.Join(os.Getenv("HOME"), ".aws")); why == "" {
		t.Fatal("allow_write must not grant a credential dir")
	}
}
