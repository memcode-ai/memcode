package runtime

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/memcode-ai/memcode/internal/agent/input"
	"github.com/memcode-ai/memcode/internal/agent/permissions"
	"github.com/memcode-ai/memcode/internal/agent/tools"
	detachedjobs "github.com/memcode-ai/memcode/internal/jobs"
	"github.com/memcode-ai/memcode/internal/llm"
	"github.com/memcode-ai/memcode/internal/statedir"
	"github.com/memcode-ai/memcode/internal/store"
	"github.com/memcode-ai/memcode/internal/todos"
	"github.com/memcode-ai/memcode/internal/wire"
)

func persistFor(t *testing.T, root, id string, msgs []wire.Message) {
	t.Helper()
	s := &Session{root: root, sessionID: id}
	s.persistTranscript(&ChatState{messages: msgs})
	if _, err := os.Stat(transcriptPath(root, id)); err != nil {
		t.Fatalf("transcript for %s not written: %v", id, err)
	}
}

func TestTranscriptRoundTrip(t *testing.T) {
	root := t.TempDir()
	msgs := []wire.Message{
		{Role: "user", Blocks: []wire.Block{{Type: "text", Text: "hello"}}},
		{Role: "assistant", Blocks: []wire.Block{
			{Type: "thinking", Thinking: "hmm", Signature: "sig123"}, // must round-trip verbatim
			{Type: "tool_use", ID: "tu_1", Name: "read_file", Input: []byte(`{"path":"a.go"}`)},
		}},
		{Role: "user", Blocks: []wire.Block{{Type: "tool_result", ToolUseID: "tu_1", Content: "package a"}}},
	}
	persistFor(t, root, "sess_aaaa1111", msgs)

	got, err := loadTranscript(root, "sess_aaaa1111")
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 3 {
		t.Fatalf("got %d messages, want 3", len(got))
	}
	th := got[1].Blocks[0]
	if th.Type != "thinking" || th.Thinking != "hmm" || th.Signature != "sig123" {
		t.Fatalf("thinking block did not round-trip: %+v", th)
	}
	if string(got[1].Blocks[1].Input) != `{"path":"a.go"}` {
		t.Fatalf("tool_use input did not round-trip: %s", got[1].Blocks[1].Input)
	}

	// Empty history is never persisted and never resumable.
	s := &Session{root: root, sessionID: "sess_empty000"}
	s.persistTranscript(&ChatState{})
	if _, err := loadTranscript(root, "sess_empty000"); err == nil {
		t.Fatal("an empty session must not be resumable")
	}
}

func TestResolveSession(t *testing.T) {
	root := t.TempDir()
	msg := []wire.Message{{Role: "user", Blocks: []wire.Block{{Type: "text", Text: "x"}}}}
	persistFor(t, root, "sess_aaaa1111", msg)
	persistFor(t, root, "sess_bbbb2222", msg)
	// Force mtime ordering: bbbb is newer.
	old := time.Now().Add(-time.Hour)
	if err := os.Chtimes(transcriptPath(root, "sess_aaaa1111"), old, old); err != nil {
		t.Fatal(err)
	}

	for _, ref := range []string{"", "latest"} {
		id, err := ResolveSession(root, ref)
		if err != nil || id != "sess_bbbb2222" {
			t.Fatalf("ResolveSession(%q) = %q, %v — want the newest", ref, id, err)
		}
	}
	if id, err := ResolveSession(root, "aaaa"); err != nil || id != "sess_aaaa1111" {
		t.Fatalf("bare prefix: got %q, %v", id, err)
	}
	if id, err := ResolveSession(root, "sess_bbbb2222"); err != nil || id != "sess_bbbb2222" {
		t.Fatalf("exact id: got %q, %v", id, err)
	}
	if _, err := ResolveSession(root, "zzzz"); err == nil {
		t.Fatal("unknown ref must error")
	}
	if _, err := ResolveSession(root, "sess_"); err == nil {
		t.Fatal("ambiguous prefix must error")
	}
	if ids := ResumableSessions(root); len(ids) != 2 || ids[0] != "sess_bbbb2222" {
		t.Fatalf("ResumableSessions = %v", ids)
	}
	if _, err := ResolveSession(t.TempDir(), "latest"); err == nil {
		t.Fatal("no sessions dir must error")
	}
}

// TestPersistTranscriptSurfacesError verifies that when atomicfile.WriteFile
// fails (the session directory is read-only), the ⚠ warning is emitted to
// s.out — so the user knows the session won't be resumable, instead of the
// failure vanishing silently.
func TestPersistTranscriptSurfacesError(t *testing.T) {
	root := t.TempDir()

	// Create the session dir and make it read-only so atomicfile.WriteFile
	// cannot create the transcript file inside it.
	sessDir := filepath.Join(statedir.For(root), "sessions", "sess_readonly")
	if err := os.MkdirAll(sessDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(sessDir, 0o444); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(sessDir, 0o755) }) // restore so t.TempDir cleanup works

	var buf bytes.Buffer
	s := &Session{root: root, sessionID: "sess_readonly", out: &buf}
	s.persistTranscript(&ChatState{messages: []wire.Message{
		{Role: "user", Blocks: []wire.Block{{Type: "text", Text: "hello"}}},
	}})

	out := buf.String()
	if !strings.Contains(out, "⚠") || !strings.Contains(out, "transcript") {
		t.Fatalf("expected a ⚠ transcript warning in output, got: %s", out)
	}
}

// ForkSession copies the transcript (+ checkpoints) to a fresh id, leaves the
// original byte-identical, and deliberately does NOT duplicate the episodic log
// (recall/orientation would double-count a copied history).
func TestForkSession(t *testing.T) {
	root := t.TempDir()
	msgs := []wire.Message{
		{Role: "user", Blocks: []wire.Block{{Type: "text", Text: "hi"}}},
		{Role: "assistant", Blocks: []wire.Block{{Type: "text", Text: "hello"}}},
	}
	persistFor(t, root, "sess_src11111", msgs)
	// An episodic log + a checkpoint on the source session.
	srcDir := filepath.Join(statedir.For(root), "sessions", "sess_src11111")
	if err := os.WriteFile(filepath.Join(srcDir, "events.jsonl"), []byte("{}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	ckDir := filepath.Join(statedir.For(root), "checkpoints", "sess_src11111", "1")
	if err := os.MkdirAll(filepath.Join(ckDir, "files"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ckDir, "manifest.json"), []byte(`{"seq":1}`), 0o644); err != nil {
		t.Fatal(err)
	}
	origBytes, _ := os.ReadFile(transcriptPath(root, "sess_src11111"))

	newID, err := ForkSession(root, "sess_src11111")
	if err != nil {
		t.Fatal(err)
	}
	if newID == "sess_src11111" || newID == "" {
		t.Fatalf("fork must mint a NEW id, got %q", newID)
	}
	// The fork loads the same messages under its own id.
	got, err := loadTranscript(root, newID)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != len(msgs) || got[0].Blocks[0].Text != "hi" {
		t.Fatalf("forked transcript differs: %+v", got)
	}
	var forked transcript
	b, _ := os.ReadFile(transcriptPath(root, newID))
	if err := json.Unmarshal(b, &forked); err != nil || forked.SessionID != newID {
		t.Fatalf("fork must carry the NEW id in session_id, got %q (err %v)", forked.SessionID, err)
	}
	// Original untouched, byte for byte.
	if after, _ := os.ReadFile(transcriptPath(root, "sess_src11111")); !bytes.Equal(origBytes, after) {
		t.Fatal("fork mutated the original transcript")
	}
	// Checkpoints ride along; the episodic log does NOT.
	if _, err := os.Stat(filepath.Join(statedir.For(root), "checkpoints", newID, "1", "manifest.json")); err != nil {
		t.Errorf("checkpoints should be copied to the fork: %v", err)
	}
	if _, err := os.Stat(filepath.Join(statedir.For(root), "sessions", newID, "events.jsonl")); !os.IsNotExist(err) {
		t.Error("the episodic log must NOT be duplicated into the fork")
	}

	if _, err := ForkSession(root, "sess_missing"); err == nil {
		t.Error("forking a nonexistent session must error")
	}
}

func initGitTestRepo(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	run := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = root
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v: %s", args, err, out)
		}
	}
	run("init", "-b", "main")
	if err := os.WriteFile(filepath.Join(root, "tracked.txt"), []byte("v1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	run("add", "tracked.txt")
	run("-c", "user.name=Test", "-c", "user.email=test@example.invalid", "commit", "-m", "init")
	return root
}

func TestPreDispatchCheckpointFailureBlocksSideEffects(t *testing.T) {
	root := initGitTestRepo(t)
	ctx := context.Background()
	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	s := newSess(st, captureProviderNil{}, root, "sol", permissions.ModeAllowAll, io.Discard)
	s.conversational = true
	s.setSessionID("sess_ckpt_fail")
	armApplyForTest(s, "1. Edit tracked.txt")

	targetFile := filepath.Join(root, "tracked.txt")
	editCall := wire.Block{
		Type:  "tool_use",
		ID:    "edit_1",
		Name:  tools.EditFile,
		Input: json.RawMessage(`{"path":"tracked.txt","old_string":"v1\n","new_string":"mutated\n"}`),
	}
	msgs := []wire.Message{
		{Role: "user", Blocks: []wire.Block{wire.TextBlock("go")}},
		{Role: "assistant", Blocks: []wire.Block{editCall}},
	}
	// Seed a writable initial batch, then lock down the session dir right before executeBatch
	// so the per-tool pre-dispatch checkpoint fails.
	if err := s.beginApplyBatch(msgs, []wire.Block{editCall}); err != nil {
		t.Fatal(err)
	}
	sessDir := filepath.Dir(transcriptPath(root, "sess_ckpt_fail"))
	if err := os.Chmod(sessDir, 0o555); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(sessDir, 0o755) })

	s.turn = &turnState{}
	results := s.executeBatch(ctx, []wire.Block{editCall})
	if len(results) != 1 || !results[0].IsError || !strings.Contains(results[0].Content, "pre-dispatch checkpoint failed") {
		t.Fatalf("expected pre-dispatch checkpoint error result, got %+v", results)
	}
	got, err := os.ReadFile(targetFile)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != "v1\n" {
		t.Fatalf("side-effecting edit executed despite pre-dispatch checkpoint failure: got %q", got)
	}
}

func TestMidBatchCrashReconcilesCompleteUncertainAndNotStarted(t *testing.T) {
	root := initGitTestRepo(t)
	ctx := context.Background()
	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	s := newSess(st, captureProviderNil{}, root, "sol", permissions.ModeAllowAll, io.Discard)
	s.conversational = true
	s.setSessionID("sess_mid_batch")
	s.headSHA = gitHead(ctx, root)
	armApplyForTest(s, "1. Three edits")

	u1 := wire.Block{Type: "tool_use", ID: "op_done", Name: tools.EditFile, Input: json.RawMessage(`{"path":"a.txt"}`)}
	u2 := wire.Block{Type: "tool_use", ID: "op_uncertain", Name: tools.Bash, Input: json.RawMessage(`{"command":"echo hi"}`)}
	u3 := wire.Block{Type: "tool_use", ID: "op_unstarted", Name: tools.EditFile, Input: json.RawMessage(`{"path":"b.txt"}`)}
	msgs := []wire.Message{
		{Role: "user", Blocks: []wire.Block{wire.TextBlock("apply")}},
		{Role: "assistant", Blocks: []wire.Block{u1, u2, u3}},
	}
	if err := s.beginApplyBatch(msgs, []wire.Block{u1, u2, u3}); err != nil {
		t.Fatal(err)
	}
	if err := s.beforeSideEffectingTool(u1); err != nil {
		t.Fatal(err)
	}
	r1 := wire.Block{Type: "tool_result", ToolUseID: "op_done", Content: "wrote a.txt", ContentBlocks: []wire.Block{wire.TextBlock("wrote a.txt")}}
	if err := s.afterToolResult(u1, r1, true); err != nil {
		t.Fatal(err)
	}
	// Dispatch u2, then simulate an abrupt crash before afterToolResult(u2); u3 never started.
	if err := s.beforeSideEffectingTool(u2); err != nil {
		t.Fatal(err)
	}

	s2 := newSess(st, captureProviderNil{}, root, "sol", permissions.ModeAllowAll, io.Discard)
	s2.SetResume("sess_mid_batch")
	chat := s2.StartChat(ctx)
	defer s2.EndChat(ctx)

	if len(chat.messages) != 3 || chat.messages[2].Role != "user" || len(chat.messages[2].Blocks) != 3 {
		t.Fatalf("expected paired tool_result message for 3 tools, got %+v", chat.messages)
	}
	b := chat.messages[2].Blocks
	if b[0].IsError || b[0].Content != "wrote a.txt" {
		t.Errorf("op_done result lost: %+v", b[0])
	}
	if !b[1].IsError || !strings.Contains(b[1].Content, "OUTCOME UNCERTAIN") {
		t.Errorf("op_uncertain must report OUTCOME UNCERTAIN: %+v", b[1])
	}
	if !b[2].IsError || !strings.Contains(b[2].Content, "NOT STARTED") {
		t.Errorf("op_unstarted must report NOT STARTED: %+v", b[2])
	}
	rec := s2.reconcileExecution(ctx, chat.recoveredExecution)
	if len(rec.UncertainOps) != 1 || rec.UncertainOps[0].ID != "op_uncertain" {
		t.Errorf("UncertainOps = %+v, want [op_uncertain]", rec.UncertainOps)
	}
	if len(rec.NotStartedOps) != 1 || rec.NotStartedOps[0].ID != "op_unstarted" {
		t.Errorf("NotStartedOps = %+v, want [op_unstarted]", rec.NotStartedOps)
	}
}

func TestRepositoryDriftAndDetachedJobReconciliation(t *testing.T) {
	root := initGitTestRepo(t)
	ctx := context.Background()
	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	binding := wire.ExecutionBinding{ContextID: "ctx1", Model: "sol", Provider: "openai", Source: "codex", WireModel: "wire", Destination: "https://example.invalid"}
	var capturedReqs []wire.Request
	p := &bindingCaptureProvider{binding: binding, onReq: func(r wire.Request) wire.Response {
		capturedReqs = append(capturedReqs, r)
		return wire.Response{StopReason: "end_turn", Blocks: []wire.Block{wire.TextBlock("reconciled safely")}}
	}}

	first := New(st, llm.NewRunner(p), root, "sol", permissions.ModeAllowAll, io.Discard)
	first.conversational = true
	first.setSessionID("sess_drift")
	first.headSHA = gitHead(ctx, root)
	if err := first.RestoreExecutionBinding(binding); err != nil {
		t.Fatal(err)
	}
	armApplyForTest(first, "1. Update tracked.txt\n2. Verify")
	// Simulate completed edit to tracked.txt + a detached job whose PID no longer exists.
	if err := os.WriteFile(filepath.Join(root, "tracked.txt"), []byte("agent-edit\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	first.recordRelevantPaths("tracked.txt")
	jobMetaDir := filepath.Join(statedir.For(root), "jobs", "job_dead1234")
	if err := os.MkdirAll(jobMetaDir, 0o755); err != nil {
		t.Fatal(err)
	}
	deadJobBytes, _ := json.Marshal(detachedjobs.Job{ID: "job_dead1234", PID: 99999999, Task: "bg work", Status: detachedjobs.StatusRunning, StartedAt: time.Now().UTC()})
	if err := os.WriteFile(filepath.Join(jobMetaDir, "meta.json"), deadJobBytes, 0o644); err != nil {
		t.Fatal(err)
	}
	// Snapshot while detached job was recorded as running before process vanished:
	snap := first.snapshotExecution([]wire.Message{{Role: "user", Blocks: []wire.Block{wire.TextBlock("do plan")}}})
	snap.Phase = "applying"
	snap.DetachedJobs = []detachedJobRef{{ID: "job_dead1234", Status: string(detachedjobs.StatusRunning)}}
	rawTranscript, _ := json.Marshal(transcript{
		SessionID: "sess_drift",
		SavedAt:   time.Now().UTC(),
		Version:   transcriptVersion,
		Messages:  []wire.Message{{Role: "user", Blocks: []wire.Block{wire.TextBlock("do plan")}}},
		Apply:     first.planCtl.SnapshotApply(),
		Execution: snap,
	})
	if err := os.MkdirAll(filepath.Dir(transcriptPath(root, "sess_drift")), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(transcriptPath(root, "sess_drift"), rawTranscript, 0o600); err != nil {
		t.Fatal(err)
	}

	// Now create external drift: switch branch, commit, alter tracked.txt, and add unrelated.txt.
	gitRun := func(args ...string) {
		cmd := exec.Command("git", args...)
		cmd.Dir = root
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v: %s", args, err, out)
		}
	}
	gitRun("checkout", "-b", "feature-drift")
	gitRun("-c", "user.name=Test", "-c", "user.email=test@example.invalid", "commit", "--allow-empty", "-m", "external")
	if err := os.WriteFile(filepath.Join(root, "tracked.txt"), []byte("user-altered\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "unrelated.txt"), []byte("keep-me\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	// Automatic unattended wakeup must pause rather than run on drifted repo / dead job.
	autoSess := New(st, llm.NewRunner(p), root, "sol", permissions.ModeAllowAll, io.Discard)
	autoSess.SetResume("sess_drift")
	autoChat := autoSess.StartChat(ctx)
	autoSess.runTurn(ctx, autoChat, input.Bundle{Text: ResumeAfterLimitInstruction})
	autoSess.EndChat(ctx)
	if len(capturedReqs) != 0 || autoSess.LastError() == nil {
		t.Fatalf("unattended wakeup must pause on drift/missing job, reqs=%d err=%v", len(capturedReqs), autoSess.LastError())
	}

	// User-initiated continuation reports reconciliation to the model and leaves unrelated.txt untouched.
	var outBuf bytes.Buffer
	userSess := New(st, llm.NewRunner(p), root, "sol", permissions.ModeAllowAll, &outBuf)
	userSess.SetResume("sess_drift")
	userChat := userSess.StartChat(ctx)
	userSess.Submit(ctx, userChat, "Continue after checking my edits")
	userSess.EndChat(ctx)

	if len(capturedReqs) == 0 {
		t.Fatal("expected user-initiated continuation to dispatch with reconciliation context")
	}
	lastMsg := capturedReqs[0].Messages[len(capturedReqs[0].Messages)-1]
	joined := ""
	for _, bl := range lastMsg.Blocks {
		joined += bl.Text + "\n"
	}
	for _, want := range []string{"RECOVERY RECONCILIATION", "feature-drift", "tracked.txt", "unrelated.txt", "job_dead1234"} {
		if !strings.Contains(joined, want) {
			t.Errorf("reconciliation note missing %q:\n%s", want, joined)
		}
	}
	unrelatedBytes, err := os.ReadFile(filepath.Join(root, "unrelated.txt"))
	if err != nil || string(unrelatedBytes) != "keep-me\n" {
		t.Fatalf("unrelated worktree file was altered: %q (%v)", unrelatedBytes, err)
	}
}

func TestCompletedCancelledAndBlockedPlanRecoveryStates(t *testing.T) {
	root := initGitTestRepo(t)
	ctx := context.Background()
	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	binding := wire.ExecutionBinding{ContextID: "ctx2", Model: "sol", Provider: "openai", Source: "codex", WireModel: "wire", Destination: "https://example.invalid"}
	p := &bindingCaptureProvider{binding: binding, onReq: func(r wire.Request) wire.Response {
		return wire.Response{StopReason: "end_turn", Blocks: []wire.Block{wire.TextBlock("ack")}}
	}}

	for _, outcome := range []string{"complete", "cancelled"} {
		id := "sess_" + outcome
		s := New(st, llm.NewRunner(p), root, "sol", permissions.ModeAllowAll, io.Discard)
		s.setSessionID(id)
		armApplyForTest(s, "1. Step one")
		snapApply := s.planCtl.SnapshotApply()
		s.planCtl.ApplyDone()
		if err := s.persistTranscript(&ChatState{
			messages:          []wire.Message{{Role: "user", Blocks: []wire.Block{wire.TextBlock("done")}}},
			terminalApply:     snapApply,
			terminalExecution: s.snapshotExecution(nil),
			applyOutcome:      outcome,
		}); err != nil {
			t.Fatal(err)
		}
		s2 := New(st, llm.NewRunner(p), root, "sol", permissions.ModeAllowAll, io.Discard)
		s2.SetResume(id)
		_ = s2.StartChat(ctx)
		if s2.planCtl.IsApplying() {
			t.Errorf("outcome %q must NOT re-enter apply on restart", outcome)
		}
		if banner := s2.ConsumeRecoveryBanner(); !strings.Contains(banner, outcome) {
			t.Errorf("outcome %q banner = %q, want mention of %q", outcome, banner, outcome)
		}
		s2.EndChat(ctx)
	}

	// Blocked plan restores checklist & contract without auto-running, and continues when user replies.
	s := New(st, llm.NewRunner(p), root, "sol", permissions.ModeAllowAll, io.Discard)
	s.setSessionID("sess_blocked_plan")
	s.headSHA = gitHead(ctx, root)
	if err := s.RestoreExecutionBinding(binding); err != nil {
		t.Fatal(err)
	}
	armApplyForTest(s, "1. Done step\n2. Blocked step")
	s.todosMu.Lock()
	s.todos = todos.List{
		{Title: "Done step", Status: todos.StatusDone},
		{Title: "Blocked step", Status: todos.StatusBlocked},
	}
	s.todosMu.Unlock()
	execSnap := s.snapshotExecution([]wire.Message{{Role: "user", Blocks: []wire.Block{wire.TextBlock("start")}}})
	execSnap.Phase = "applying"
	if err := s.persistTranscript(&ChatState{
		messages:          []wire.Message{{Role: "user", Blocks: []wire.Block{wire.TextBlock("start")}}, {Role: "assistant", Blocks: []wire.Block{wire.TextBlock("Need input on step 2")}}},
		terminalExecution: execSnap,
		applyOutcome:      "blocked",
	}); err != nil {
		t.Fatal(err)
	}

	s2 := New(st, llm.NewRunner(p), root, "sol", permissions.ModeAllowAll, io.Discard)
	s2.SetResume("sess_blocked_plan")
	chat := s2.StartChat(ctx)
	defer s2.EndChat(ctx)
	if !s2.planCtl.IsApplying() {
		t.Fatal("blocked plan should retain approved contract for user reply without needing re-approval")
	}
	if _, pending := s2.PendingLimitResume(); pending {
		t.Fatal("blocked plan must not trigger automatic wakeup")
	}
	if got := s2.todosSnapshot(); len(got) != 2 || got[0].Status != todos.StatusDone || got[1].Status != todos.StatusBlocked {
		t.Fatalf("restored todos = %+v", got)
	}
	s2.Submit(ctx, chat, "Use option A for step 2")
	if err := s2.LastError(); err != nil {
		t.Fatalf("reply to blocked plan failed: %v", err)
	}
}

type bindingCaptureProvider struct {
	binding wire.ExecutionBinding
	onReq   func(wire.Request) wire.Response
}

func (p *bindingCaptureProvider) Name() string { return p.binding.Provider }
func (p *bindingCaptureProvider) NewExecutionBinding(model, source string) (wire.ExecutionBinding, error) {
	return p.binding, nil
}
func (p *bindingCaptureProvider) Complete(_ context.Context, r wire.Request) (wire.Response, error) {
	return p.onReq(r), nil
}
func (p *bindingCaptureProvider) Stream(_ context.Context, r wire.Request, _ wire.StreamHandler) (wire.Response, error) {
	return p.onReq(r), nil
}
