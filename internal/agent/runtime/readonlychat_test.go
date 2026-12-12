package runtime

import (
	"context"
	"strings"
	"testing"

	"github.com/memcode-ai/memcode/internal/sandbox/sandboxtest"

	"github.com/memcode-ai/memcode/internal/agent/permissions"
	"github.com/memcode-ai/memcode/internal/agent/tools"
	"github.com/memcode-ai/memcode/internal/wire"
)

// TestChatReadOnlyDeniesMutation locks the hard "nothing may mutate" guarantee of the
// Shift+Tab / `/mode` "Read Only" stop: every mutating tool is denied at EXECUTION time
// (not just hidden from advertisement), while investigative tools stay fully available.
func TestChatReadOnlyDeniesMutation(t *testing.T) {
	s := newTodoSession(t)
	s.chatReadOnly = true

	// EditFile / ApplyPatch / Todo / MCPCodeExec: denied by the dispatch-level mutating-tool
	// block (isMutatingTool), the same gate readOnly/plan mode go through.
	for _, name := range []string{tools.EditFile, tools.ApplyPatch, tools.Todo, tools.MCPCodeExec} {
		r := s.dispatch(context.Background(), tu("x", name, `{}`))
		if !r.isError || !strings.Contains(r.text(), "Read Only") {
			t.Errorf("%s: expected a Read Only denial, got isErr=%v text=%q", name, r.isError, r.text())
		}
	}

	// Bash: a mutating command is denied by bash()'s own research-context check; a Safe
	// (read-only) command still runs — Read Only blocks MUTATION, not reading.
	r := s.dispatch(context.Background(), tu("x", tools.Bash, `{"command":"rm -rf /tmp/whatever"}`))
	if !r.isError || !strings.Contains(r.text(), "Read Only") {
		t.Errorf("bash(rm): expected a Read Only denial, got isErr=%v text=%q", r.isError, r.text())
	}

	// Artifact publish/update/delete: denied by artifactTool's own guard; list stays available
	// (checked separately — list needs no account/network here, so just confirm it's not
	// rejected by the SAME Read Only guard as publish/update/delete).
	for _, action := range []string{"publish", "update", "delete"} {
		r := s.artifactTool(context.Background(), []byte(`{"action":"`+action+`","path":"x.html","title":"x","id":"1"}`))
		if !r.isError || !strings.Contains(r.text(), "read-only") {
			t.Errorf("artifact %s: expected a read-only denial, got isErr=%v text=%q", action, r.isError, r.text())
		}
	}

	// Dispatch / Agent: hidden from advertisement under Read Only (same parity as readOnly/plan
	// mode — neither has a defensive execution-time check either; hiding is the enforcement).
	for _, name := range []string{tools.Dispatch, tools.Agent} {
		if s.allowTool(name) {
			t.Errorf("%s must not be offered under chatReadOnly", name)
		}
	}

	// Investigative tools stay fully available: Read Only keeps full investigative capability.
	for _, name := range []string{tools.WebSearch, tools.Fetch, tools.AskUser} {
		if !s.allowTool(name) {
			t.Errorf("%s must remain available under chatReadOnly", name)
		}
	}
	if !s.allowTool(tools.EnterPlan) {
		t.Error("enter_plan must remain available under chatReadOnly (/plan is the way out)")
	}
}

// TestExitReadOnlyForExecution locks the ONE centralized choke point that lifts Read Only:
// it atomically clears chatReadOnly and sets the mode in the same call, and is a no-op
// (returns false, changes nothing) when the session wasn't read-only to begin with.
func TestExitReadOnlyForExecution(t *testing.T) {
	s := newTodoSession(t)
	s.chatReadOnly = true

	if ok := s.ExitReadOnlyForExecution(permissions.ModeAuto); !ok {
		t.Fatal("expected ExitReadOnlyForExecution to report a transition (chatReadOnly was true)")
	}
	if s.chatReadOnly {
		t.Error("chatReadOnly should be false after ExitReadOnlyForExecution")
	}
	if s.Mode() != permissions.ModeAuto {
		t.Errorf("Mode() = %v, want ModeAuto", s.Mode())
	}

	// Second call: already not read-only — a no-op, and it must NOT clobber the mode just set.
	if ok := s.ExitReadOnlyForExecution(permissions.ModeAsk); ok {
		t.Error("a second call (already not read-only) must be a no-op (return false)")
	}
	if s.Mode() != permissions.ModeAuto {
		t.Errorf("a no-op call must not change the mode: Mode() = %v, want ModeAuto", s.Mode())
	}
}

func TestExecutePlanToolNeverLiftsReadOnlyOrEscalatesMode(t *testing.T) {
	ctx := context.Background()
	s := newTodoSession(t)
	s.SetMode(permissions.ModeAsk)
	s.SetReadOnlyChat(true)
	s.EnterPlan(ctx, WithTask("plan something"))

	// Before any plan is proposed: execute_plan fails AND must NOT lift Read Only or escalate Mode.
	r := s.executePlanTool(ctx, []byte(`{}`))
	if !r.isError {
		t.Fatalf("execute_plan without a presented plan must fail, got %q", r.text())
	}
	if !s.ReadOnlyChat() || s.Mode() != permissions.ModeAsk {
		t.Fatalf("failed execute_plan mutated ReadOnlyChat=%v Mode=%v", s.ReadOnlyChat(), s.Mode())
	}

	// After a plan is proposed: execute_plan approves the contract while keeping Read Only + ModeAsk intact.
	s.planCtl.Present(longPlan("PROPOSED PLAN"))
	r = s.executePlanTool(ctx, []byte(`{}`))
	if r.isError {
		t.Fatalf("execute_plan with a presented plan failed: %q", r.text())
	}
	if !s.IsApplying() {
		t.Fatal("execute_plan must arm the approved contract")
	}
	if !s.ReadOnlyChat() || s.Mode() != permissions.ModeAsk {
		t.Fatalf("execute_plan mutated ReadOnlyChat=%v Mode=%v", s.ReadOnlyChat(), s.Mode())
	}

	// Model switch and duplicate enter_plan must preserve both Applying phase and permissions.
	s.SetPin("sonnet", 200000)
	if !s.IsApplying() || !s.ReadOnlyChat() || s.Mode() != permissions.ModeAsk {
		t.Fatalf("SetPin mutated phase/permissions: applying=%v ro=%v mode=%v", s.IsApplying(), s.ReadOnlyChat(), s.Mode())
	}
	dup := s.enterPlanTool(ctx, []byte(`{"yolo":true}`))
	if !dup.isError || !s.IsApplying() {
		t.Fatalf("duplicate enter_plan during apply must fail without announcing: %+v", dup)
	}
}

func TestRecoveryNeverRestoresSessionOnlyOrCredentialGrants(t *testing.T) {
	ctx := context.Background()
	s := newTodoSession(t)
	s.setSessionID("sess_grants")
	s.writes.add("/tmp/extra-write")
	s.credGrants.add("ssh")
	s.outsideRules = []permissions.Approval{{Pattern: "git status"}}
	s.editsAllowed = true
	armApplyForTest(s, "1. Safe step")
	if err := s.persistTranscript(&ChatState{messages: []wire.Message{{Role: "user", Blocks: []wire.Block{wire.TextBlock("run")}}}}); err != nil {
		t.Fatal(err)
	}

	// Resuming on the same or a new Session clears all session-only, credential, and outside-sandbox grants.
	s.SetResume("sess_grants")
	_ = s.StartChat(ctx)
	defer s.EndChat(ctx)
	if got := s.writes.list(); len(got) != 0 {
		t.Errorf("session write grants leaked across StartChat: %v", got)
	}
	if got := s.credGrants.list(); len(got) != 0 {
		t.Errorf("credential grants leaked across StartChat: %v", got)
	}
	if len(s.outsideRules) != 0 || s.editsAllowed {
		t.Errorf("outsideRules=%v editsAllowed=%v leaked across StartChat", s.outsideRules, s.editsAllowed)
	}
}

// A Safe (read-only) command still RUNS under chatReadOnly: Read Only blocks
// mutation, not reading. Running it needs the OS sandbox (read-only shells are
// always contained), so it is a sandbox-dependent test.
func TestChatReadOnlyStillRunsSafeBash(t *testing.T) {
	sandboxtest.RequireExecution(t)
	s := newTodoSession(t)
	s.chatReadOnly = true
	r := s.dispatch(context.Background(), tu("x", tools.Bash, `{"command":"echo hi"}`))
	if r.isError {
		t.Errorf("bash(echo): a Safe read-only command should still run under chatReadOnly, got error %q", r.text())
	}
}
