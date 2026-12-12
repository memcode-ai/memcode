package runtime

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/memcode-ai/memcode/internal/agent/permissions"
	"github.com/memcode-ai/memcode/internal/agent/tools"
	"github.com/memcode-ai/memcode/internal/llm"
	"github.com/memcode-ai/memcode/internal/sessionlog"
	"github.com/memcode-ai/memcode/internal/statedir"
	"github.com/memcode-ai/memcode/internal/store"
	"github.com/memcode-ai/memcode/internal/todos"
	"github.com/memcode-ai/memcode/internal/wire"
)

func newIntrospectSession(t *testing.T) *Session {
	t.Helper()
	ctx := context.Background()
	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	if err := st.AddClaim(ctx, store.Claim{
		ID: "c1", Type: "command", Text: "Use pnpm as the package manager, never npm",
		Scope: ".", Status: "current", Confidence: "high", ExtractedAt: time.Now().UTC(),
	}); err != nil {
		t.Fatal(err)
	}
	return newSess(st, &captureProvider{}, t.TempDir(), "sonnet", permissions.ModeAsk, io.Discard)
}

func TestMemcodeToolMemories(t *testing.T) {
	s := newIntrospectSession(t)
	r := s.memcodeTool(context.Background(), []byte(`{"command":"memories"}`))
	out, isErr := r.text(), r.isError
	if isErr {
		t.Fatalf("memories errored: %s", out)
	}
	if !strings.Contains(out, "pnpm") {
		t.Fatalf("memories output missing the claim: %q", out)
	}
}

func TestMemcodeToolRecall(t *testing.T) {
	s := newIntrospectSession(t)
	r := s.memcodeTool(context.Background(), []byte(`{"command":"recall","query":"which package manager"}`))
	out, isErr := r.text(), r.isError
	if isErr {
		t.Fatalf("recall errored: %s", out)
	}
	if !strings.Contains(out, "pnpm") {
		t.Fatalf("recall output missing the claim: %q", out)
	}
}

func TestMemcodeToolUnknownCommand(t *testing.T) {
	s := newIntrospectSession(t)
	if r := s.memcodeTool(context.Background(), []byte(`{"command":"frobnicate"}`)); !r.isError {
		t.Fatal("expected an error for an unknown command")
	}
}

func TestMemcodeToolRecallNeedsQuery(t *testing.T) {
	s := newIntrospectSession(t)
	if r := s.memcodeTool(context.Background(), []byte(`{"command":"recall"}`)); !r.isError {
		t.Fatal("recall with no query should error")
	}
}

func TestHistoricalRetrievalHandlesInspectRecallAndResume(t *testing.T) {
	rootA := initGitTestRepo(t)
	rootB := initGitTestRepo(t)
	ctx := context.Background()
	stA, err := store.Open(ctx, filepath.Join(t.TempDir(), "stateA.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer stA.Close()
	stB, err := store.Open(ctx, filepath.Join(t.TempDir(), "stateB.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer stB.Close()

	binding := wire.ExecutionBinding{ContextID: "hist", Model: "sol", Provider: "openai", Source: "codex", WireModel: "wire", Destination: "https://example.invalid"}
	p := &bindingCaptureProvider{binding: binding, onReq: func(r wire.Request) wire.Response {
		return wire.Response{StopReason: "end_turn", Blocks: []wire.Block{wire.TextBlock("ok")}}
	}}

	// Project B session: must never bleed into Project A's session listing or lookup.
	wB, err := sessionlog.Open(rootB, "sess_other_proj")
	if err != nil {
		t.Fatal(err)
	}
	wB.Append(sessionlog.Record{Kind: sessionlog.KindUserMessage, Text: "other project secret task"})
	wB.Close()

	// Project A candidate 1: completed task.
	wDone, err := sessionlog.Open(rootA, "sess_done_1111")
	if err != nil {
		t.Fatal(err)
	}
	wDone.Append(sessionlog.Record{Kind: sessionlog.KindUserMessage, Text: "Fix typo in docs"})
	wDone.Append(sessionlog.Record{Kind: sessionlog.KindPlanPresented, Slug: "done-plan-slug", Text: "# Done plan\n1. Fix typo\n2. Commit"})
	wDone.Close()
	sDone := New(stA, llm.NewRunner(p), rootA, "sol", permissions.ModeAllowAll, io.Discard)
	sDone.setSessionID("sess_done_1111")
	armApplyForTest(sDone, "1. Fix typo\n2. Commit")
	snapDone := sDone.planCtl.SnapshotApply()
	sDone.planCtl.ApplyDone()
	_ = sDone.persistTranscript(&ChatState{
		messages:      []wire.Message{{Role: "user", Blocks: []wire.Block{wire.TextBlock("Fix typo in docs")}}},
		terminalApply: snapDone,
		applyOutcome:  "complete",
	})

	// Project A candidate 2: unfinished approved plan with checklist, commit, test run, and artifact.
	wOpen, err := sessionlog.Open(rootA, "sess_open_2222")
	if err != nil {
		t.Fatal(err)
	}
	wOpen.Append(sessionlog.Record{Kind: sessionlog.KindUserMessage, Text: "Implement session recovery"})
	wOpen.Append(sessionlog.Record{Kind: sessionlog.KindPlanPresented, Slug: "open-recovery-slug", Text: "# Recovery plan\n1. Checkpoint state\n2. Verify restart"})
	wOpen.Append(sessionlog.Record{Kind: sessionlog.KindToolCall, Tool: "bash", Input: `{"command":"go test ./..."}`})
	wOpen.Append(sessionlog.Record{Kind: sessionlog.KindToolCall, Tool: "bash", Input: `{"command":"git commit -m \"step 1\""}`})
	wOpen.Close()

	artPath := filepath.Join(statedir.For(rootA), "sessions", "sess_open_2222", "explore-runtime-1.md")
	_ = os.WriteFile(artPath, []byte(strings.Repeat("large archived explore output\n", 500)), 0o600)

	sOpen := New(stA, llm.NewRunner(p), rootA, "sol", permissions.ModeAllowAll, io.Discard)
	sOpen.setSessionID("sess_open_2222")
	sOpen.lastUserText = "Implement session recovery"
	sOpen.headSHA = gitHead(ctx, rootA)
	_ = sOpen.RestoreExecutionBinding(binding)
	armApplyForTest(sOpen, "1. Checkpoint state\n2. Verify restart")
	sOpen.todosMu.Lock()
	sOpen.todos = todos.List{
		{Title: "Checkpoint state", Status: todos.StatusDone},
		{Title: "Verify restart", Status: todos.StatusPending},
	}
	sOpen.todosMu.Unlock()
	if err := sOpen.persistTranscript(&ChatState{
		messages: []wire.Message{{Role: "user", Blocks: []wire.Block{wire.TextBlock("Implement session recovery")}}},
	}); err != nil {
		t.Fatal(err)
	}

	// Fresh session in Project A: inspect recent, search, exact handle, and recall_plan without starting execution.
	fresh := New(stA, llm.NewRunner(p), rootA, "sol", permissions.ModeAsk, io.Discard)
	_ = fresh.StartChat(ctx)
	defer fresh.EndChat(ctx)

	recent := fresh.memcodeTool(ctx, []byte(`{"command":"session","target":"recent"}`))
	if recent.isError {
		t.Fatalf("recent errored: %s", recent.text())
	}
	for _, want := range []string{"sess_open_2222", "sess_done_1111", "applying", "approved rev", "1/2 done", "open-recovery-slug"} {
		if !strings.Contains(recent.text(), want) {
			t.Errorf("recent output missing %q:\n%s", want, recent.text())
		}
	}
	if strings.Contains(recent.text(), "sess_other_proj") {
		t.Errorf("Project B session leaked into Project A recent output:\n%s", recent.text())
	}

	search := fresh.memcodeTool(ctx, []byte(`{"command":"session","target":"search","query":"session recovery"}`))
	if search.isError || !strings.Contains(search.text(), "[sess_open_2222]") {
		t.Fatalf("search output missing session handle [sess_open_2222]: %s", search.text())
	}

	inspect := fresh.memcodeTool(ctx, []byte(`{"command":"session","target":"inspect sess_open_2222"}`))
	if inspect.isError {
		t.Fatalf("inspect errored: %s", inspect.text())
	}
	for _, want := range []string{"session sess_open_2222", "Implement session recovery", "applying", "approved (rev", "Checkpoint state", "Verify restart", "explore-runtime-1.md", "git commit"} {
		if !strings.Contains(inspect.text(), want) {
			t.Errorf("inspect output missing %q:\n%s", want, inspect.text())
		}
	}
	if strings.Contains(inspect.text(), "large archived explore output") {
		t.Error("inspect preloaded raw archived artifact contents instead of returning a bounded reference")
	}

	recalled := fresh.recallPlanTool(ctx, []byte(`{"slug":"open-recovery-slug"}`))
	if recalled.isError {
		t.Fatalf("recall_plan errored: %s", recalled.text())
	}
	for _, want := range []string{"sess_open_2222", "approval: approved", "status: applying", "progress: 1/2 done"} {
		if !strings.Contains(recalled.text(), want) {
			t.Errorf("recall_plan missing authoritative state %q:\n%s", want, recalled.text())
		}
	}
	if fresh.IsApplying() {
		t.Fatal("read-only recall/inspect must NEVER start execution")
	}

	// Model-driven natural continuation: model inspects, calls session resume sess_open_2222,
	// and runtime deterministically restores the approved contract and finishes step 2 without re-approval.
	step := 0
	var applyReqs []wire.Request
	contProv := &bindingCaptureProvider{binding: binding, onReq: func(r wire.Request) wire.Response {
		if r.Mode != "chat" && r.Mode != "apply" {
			return wire.Response{StopReason: "end_turn", Blocks: []wire.Block{wire.TextBlock("{}")}}
		}
		step++
		if step == 1 {
			return wire.Response{StopReason: "tool_use", Blocks: []wire.Block{
				{Type: "tool_use", ID: "r1", Name: tools.Memcode, Input: json.RawMessage(`{"command":"session","target":"resume sess_open_2222"}`)},
			}}
		}
		applyReqs = append(applyReqs, r)
		if len(applyReqs) == 1 {
			return wire.Response{StopReason: "tool_use", Blocks: []wire.Block{
				{Type: "tool_use", ID: "t_done", Name: tools.Todo, Input: json.RawMessage(`{"action":"done","index":2}`)},
			}}
		}
		return wire.Response{StopReason: "end_turn", Blocks: []wire.Block{wire.TextBlock("Finished step 2")}}
	}}
	var outBuf bytes.Buffer
	contSess := New(stA, llm.NewRunner(contProv), rootA, "sol", permissions.ModeAsk, &outBuf)
	_ = contSess.RestoreExecutionBinding(binding)
	contChat := contSess.StartChat(ctx)
	contSess.Submit(ctx, contChat, "Continue where we left off on session recovery")
	contSess.EndChat(ctx)

	if len(applyReqs) != 2 {
		t.Fatalf("expected 2 apply requests after session switch, got %d (out=%s)", len(applyReqs), outBuf.String())
	}
	if applyReqs[0].Mode != "apply" {
		t.Errorf("resumed turn mode = %q, want apply", applyReqs[0].Mode)
	}
	if got := contSess.Mode(); got != permissions.ModeAsk {
		t.Errorf("continuation escalated permission mode to %v, want ModeAsk", got)
	}
	if contSess.SessionID() != "sess_open_2222" {
		t.Errorf("SessionID = %q, want sess_open_2222", contSess.SessionID())
	}
}
