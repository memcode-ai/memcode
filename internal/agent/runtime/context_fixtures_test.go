package runtime

// context_fixtures_test.go — deterministic efficiency fixtures (recorded,
// scripted providers; no network). They MEASURE what the next request carries
// in two situations the audit asks about, and lock the current behavior so a
// change to it is a visible, deliberate diff:
//
//   - unrelated tasks in one session: a finished investigation's tool outputs
//     ride every request of the next, unrelated task until a budget trigger;
//   - suspend then restart: a resumed session re-sends its whole history on
//     its first request.
//
// Run with -v to see the numbers (the efficiency audit cites them).

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/memcode-ai/memcode/internal/agent/compaction"
	"github.com/memcode-ai/memcode/internal/agent/permissions"
	"github.com/memcode-ai/memcode/internal/agent/tools"
	"github.com/memcode-ai/memcode/internal/provider"
	"github.com/memcode-ai/memcode/internal/store"
	"github.com/memcode-ai/memcode/internal/todos"
	"github.com/memcode-ai/memcode/internal/wire"
)

// fixtureProv scripts a session turn by turn. Each user task maps to a list of
// responses; it records the message bytes of every main-loop request.
type fixtureProv struct {
	mu      sync.Mutex
	script  map[string][]wire.Response // first-user-text keyword -> responses
	step    map[string]int
	reqs    []fixtureReq
	current string
}

type fixtureReq struct {
	task        string
	msgs        int
	historyB    int // bytes of message content
	toolResultB int
}

func (p *fixtureProv) Complete(_ context.Context, r wire.Request) (wire.Response, error) {
	if r.Purpose != "main_loop" {
		return wire.Response{StopReason: "end_turn", Blocks: []wire.Block{wire.TextBlock("n/a")}}, nil
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	// The task is the latest real user text.
	for i := len(r.Messages) - 1; i >= 0; i-- {
		m := r.Messages[i]
		if m.Role != "user" {
			continue
		}
		found := false
		for _, b := range m.Blocks {
			if b.Type != "text" {
				continue
			}
			for k := range p.script {
				if strings.Contains(b.Text, k) {
					p.current, found = k, true
				}
			}
		}
		if found {
			break
		}
	}
	hc := historyComponents(r.Messages)
	var tot int
	for _, n := range hc {
		tot += n
	}
	p.reqs = append(p.reqs, fixtureReq{p.current, len(r.Messages), tot, hc["history.tool_results"]})
	steps := p.script[p.current]
	i := p.step[p.current]
	p.step[p.current]++
	if i >= len(steps) {
		return wire.Response{StopReason: "end_turn", Blocks: []wire.Block{wire.TextBlock("done")}, InputTokens: 1, OutputTokens: 1}, nil
	}
	resp := steps[i]
	resp.InputTokens, resp.OutputTokens = 1, 1
	return resp, nil
}

func (p *fixtureProv) Stream(ctx context.Context, r wire.Request, _ wire.StreamHandler) (wire.Response, error) {
	return p.Complete(ctx, r)
}

func readCalls(prefix string, files []string) wire.Response {
	var bs []wire.Block
	for i, f := range files {
		bs = append(bs, wire.Block{Type: "tool_use", ID: fmt.Sprintf("%s%d", prefix, i), Name: tools.ReadFile,
			Input: json.RawMessage(fmt.Sprintf(`{"path":%q}`, f))})
	}
	return wire.Response{StopReason: "tool_use", Blocks: bs}
}

func fixtureSession(t *testing.T, prov *fixtureProv, root string, st store.Store) *Session {
	t.Helper()
	if st == nil {
		var err error
		if st, err = store.Open(context.Background(), filepath.Join(t.TempDir(), "state.db")); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { st.Close() })
	}
	s := newSess(st, prov, root, "sonnet", permissions.ModeAuto, io.Discard)
	s.SetPin("sonnet", 200_000)
	s.SetApprover(func(context.Context, ApprovalRequest) ApprovalDecision { return ApprovalDecision{Allow: true} })
	return s
}

func fixtureRepo(t *testing.T) (string, []string) {
	t.Helper()
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	root := t.TempDir()
	var files []string
	for i := 0; i < 6; i++ {
		f := fmt.Sprintf("parser%d.go", i)
		body := "package parser\n\n" + strings.Repeat(fmt.Sprintf("// line of parser file %d with some code in it\n", i), 300)
		if err := os.WriteFile(filepath.Join(root, f), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
		files = append(files, f)
	}
	return root, files
}

// Unrelated tasks: task A reads six ~14 KB files and finishes; task B is an
// independent question about something else. Task-boundary eviction moves A's
// tool outputs out of context before B's first request (no model call), keeps
// every tool_use/tool_result pair, and archives the full original transcript.
// Before it existed, B's first request carried all ~166 KB of A's output.
func TestFixtureUnrelatedTasksCarryPriorToolOutput(t *testing.T) {
	ctx := context.Background()
	root, files := fixtureRepo(t)
	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	const taskB = "write a short summary of what the README describes for new contributors"
	prov := &fixtureProv{step: map[string]int{}, script: map[string][]wire.Response{
		"investigate the parser": {readCalls("a", files[:3]), readCalls("b", files[3:]),
			{StopReason: "end_turn", Blocks: []wire.Block{wire.TextBlock("The parser is fine.")}}},
		taskB: {{StopReason: "end_turn", Blocks: []wire.Block{wire.TextBlock("It is empty.")}}},
	}}
	s := fixtureSession(t, prov, root, st)
	chat := s.StartChat(ctx)
	s.Submit(ctx, chat, "investigate the parser")
	s.Submit(ctx, chat, taskB)
	id := s.SessionID()
	s.EndChat(ctx)

	var lastA, firstB *fixtureReq
	for i := range prov.reqs {
		r := &prov.reqs[i]
		if r.task == "investigate the parser" {
			lastA = r
		}
		if r.task == taskB && firstB == nil {
			firstB = r
		}
	}
	if lastA == nil || firstB == nil {
		t.Fatalf("requests not captured: %+v", prov.reqs)
	}
	t.Logf("task A final request: %d msgs, %d history bytes (%d tool results)", lastA.msgs, lastA.historyB, lastA.toolResultB)
	t.Logf("task B first request: %d msgs, %d history bytes (%d tool-result bytes after the boundary)", firstB.msgs, firstB.historyB, firstB.toolResultB)
	if firstB.toolResultB > 5_000 {
		t.Fatalf("task B carried %d tool-result bytes of the finished task A", firstB.toolResultB)
	}
	if firstB.msgs != lastA.msgs+2 {
		t.Fatalf("history shape changed: A %d msgs, B %d (only pointers may change)", lastA.msgs, firstB.msgs)
	}
	assertBoundaryRecoverable(t, root, id, 6)
}

// assertBoundaryRecoverable checks a session after a task-boundary eviction:
// pairs intact, the archive holds every original output, the saved transcript
// carries pointers, and the boundary note names the archive.
func assertBoundaryRecoverable(t *testing.T, root, id string, wantArchived int) {
	t.Helper()
	msgs, err := loadTranscript(root, id)
	if err != nil {
		t.Fatal(err)
	}
	if err := compaction.ValidateHistory(msgs); err != nil {
		t.Fatalf("tool_use/tool_result association broken: %v", err)
	}
	var archive string
	for _, m := range msgs {
		for _, b := range m.Blocks {
			if b.Type == "text" && strings.Contains(b.Text, "Full earlier transcript: ") {
				archive = strings.TrimSuffix(strings.SplitN(b.Text, "Full earlier transcript: ", 2)[1], "]")
			}
			if b.Type == "tool_result" && !strings.HasPrefix(b.Content, "[offloaded") {
				t.Fatalf("a pre-boundary tool output is still inline: %.80q", b.Content)
			}
		}
	}
	if archive == "" {
		t.Fatal("no boundary note naming the archive")
	}
	raw, err := os.ReadFile(archive)
	if err != nil {
		t.Fatalf("archive unreadable: %v", err)
	}
	var arc struct {
		Messages []wire.Message `json:"messages"`
	}
	if err := json.Unmarshal(raw, &arc); err != nil {
		t.Fatal(err)
	}
	full := 0
	for _, m := range arc.Messages {
		for _, b := range m.Blocks {
			if b.Type == "tool_result" && strings.Contains(b.Content, "line of parser file") {
				full++
			}
		}
	}
	if full != wantArchived {
		t.Fatalf("archive holds %d original outputs, want %d", full, wantArchived)
	}
}

// Continuations, corrections and refinements never trigger the boundary, and
// neither does an unfinished task: the earlier output stays inline.
func TestFixtureTaskBoundaryKeepsContinuations(t *testing.T) {
	for _, tc := range []struct {
		name, next string
		openTodo   bool
	}{
		{"refinement", "also check the error handling in parser3.go", false},
		{"correction", "no, use a table-driven test for the tokenizer instead", false},
		{"names a file A read", "summarize how parser2.go handles whitespace for the docs", false},
		{"short go-ahead", "go ahead", false},
		{"open checklist", "write a short summary of what the README describes for new contributors", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			root, files := fixtureRepo(t)
			prov := &fixtureProv{step: map[string]int{}, script: map[string][]wire.Response{
				"investigate the parser": {readCalls("a", files),
					{StopReason: "end_turn", Blocks: []wire.Block{wire.TextBlock("The parser is fine.")}}},
				tc.next: {{StopReason: "end_turn", Blocks: []wire.Block{wire.TextBlock("ok")}}},
			}}
			s := fixtureSession(t, prov, root, nil)
			chat := s.StartChat(ctx)
			s.Submit(ctx, chat, "investigate the parser")
			if tc.openTodo {
				s.todosMu.Lock()
				s.todos = todos.List{{Title: "fix the tokenizer", Status: todos.StatusPending}}
				s.todosMu.Unlock()
			}
			s.Submit(ctx, chat, tc.next)
			s.EndChat(ctx)
			last := prov.reqs[len(prov.reqs)-1]
			if last.toolResultB < 60_000 {
				t.Fatalf("%s: earlier output evicted (%d bytes left)", tc.name, last.toolResultB)
			}
		})
	}
}

// After a boundary eviction the saved session restarts with the pointers, not
// the payloads, and the evicted outputs stay recoverable from disk. A new
// independent task in the restarted process gets the boundary too.
func TestFixtureTaskBoundarySurvivesRestart(t *testing.T) {
	ctx := context.Background()
	root, files := fixtureRepo(t)
	const taskB = "write a short summary of what the README describes for new contributors"
	const taskC = "list three ideas for improving the release checklist process overall"
	script := map[string][]wire.Response{
		"investigate the parser": {readCalls("a", files),
			{StopReason: "end_turn", Blocks: []wire.Block{wire.TextBlock("The parser is fine.")}}},
		taskB: {{StopReason: "end_turn", Blocks: []wire.Block{wire.TextBlock("It is empty.")}}},
		taskC: {readCalls("c", files[:2]), {StopReason: "end_turn", Blocks: []wire.Block{wire.TextBlock("Three ideas.")}}},
	}
	s := fixtureSession(t, &fixtureProv{step: map[string]int{}, script: script}, root, nil)
	chat := s.StartChat(ctx)
	id := s.SessionID()
	s.Submit(ctx, chat, "investigate the parser")
	s.Submit(ctx, chat, taskB)
	s.EndChat(ctx)
	assertBoundaryRecoverable(t, root, id, 6)

	prov2 := &fixtureProv{step: map[string]int{}, script: script}
	s2 := fixtureSession(t, prov2, root, nil)
	s2.SetResume(id)
	chat2 := s2.StartChat(ctx)
	if got := prov2; len(got.reqs) != 0 {
		t.Fatal("unexpected request before the first turn")
	}
	s2.Submit(ctx, chat2, taskC)
	s2.EndChat(ctx)
	if first := prov2.reqs[0]; first.toolResultB > 5_000 {
		t.Fatalf("restarted session re-inflated evicted output: %d bytes", first.toolResultB)
	}
}

// A usage-limit suspension (pending or active) or an analytical phase means the
// task is not over: no boundary, whatever the message says.
func TestTaskBoundaryNeverDuringSuspensionOrPlan(t *testing.T) {
	hist := []wire.Message{
		{Role: "user", Blocks: []wire.Block{wire.TextBlock("investigate")}},
		{Role: "assistant", Blocks: []wire.Block{wire.TextBlock("done")}},
	}
	for name, st := range map[string]boundaryState{
		"suspended":    {suspended: true},
		"analytical":   {analytical: true},
		"failed":       {prevFailed: true},
		"running jobs": {runningJobs: 1},
		"open todos":   {openTodos: 2},
	} {
		if previousTaskComplete(st, hist) {
			t.Errorf("%s: treated as complete", name)
		}
	}
	if !previousTaskComplete(boundaryState{}, hist) {
		t.Error("a finished, idle task must count as complete")
	}
	open := append(hist[:1:1], wire.Message{Role: "assistant", Blocks: []wire.Block{{Type: "tool_use", ID: "x", Name: "bash"}}})
	if previousTaskComplete(boundaryState{}, open) {
		t.Error("an open tool call is not a finished task")
	}
}

// Suspend then restart: the resumed session's first request re-sends the whole
// saved history (messages.json), byte for byte. Nothing is re-derived and
// nothing is dropped; with a provider cache the prefix is a cache hit only if
// the restart lands inside the cache TTL with identical system and tools.
func TestFixtureResumeResendsHistory(t *testing.T) {
	ctx := context.Background()
	root, files := fixtureRepo(t)
	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	script := map[string][]wire.Response{
		"investigate the parser": {readCalls("a", files),
			{StopReason: "end_turn", Blocks: []wire.Block{wire.TextBlock("The parser is fine.")}}},
		"continue": {{StopReason: "end_turn", Blocks: []wire.Block{wire.TextBlock("Continuing.")}}},
	}
	prov := &fixtureProv{step: map[string]int{}, script: script}
	s := fixtureSession(t, prov, root, st)
	chat := s.StartChat(ctx)
	id := s.SessionID()
	s.Submit(ctx, chat, "investigate the parser")
	s.EndChat(ctx)
	before := prov.reqs[len(prov.reqs)-1]

	prov2 := &fixtureProv{step: map[string]int{}, script: script}
	s2 := fixtureSession(t, prov2, root, st)
	s2.SetResume(id)
	chat2 := s2.StartChat(ctx)
	s2.Submit(ctx, chat2, "continue")
	s2.EndChat(ctx)
	if len(prov2.reqs) == 0 {
		t.Fatal("no request after resume")
	}
	after := prov2.reqs[0]
	t.Logf("last request before suspend: %d msgs, %d bytes; first after restart: %d msgs, %d bytes (%d tool results)",
		before.msgs, before.historyB, after.msgs, after.historyB, after.toolResultB)
	if after.toolResultB < before.toolResultB {
		t.Fatalf("resume dropped history: %d tool-result bytes before, %d after", before.toolResultB, after.toolResultB)
	}
}

type overheadMeasureProv struct {
	mu              sync.Mutex
	mainReqs        []wire.Request
	classifierCalls int
	step            int
	binding         wire.ExecutionBinding
}

func (p *overheadMeasureProv) ServingSources(string) []string { return []string{p.binding.Source} }

func (p *overheadMeasureProv) DefaultExecutionBinding(model string) (wire.ExecutionBinding, error) {
	return p.NewExecutionBinding(model, p.binding.Source)
}

func (p *overheadMeasureProv) NewExecutionBinding(model, _ string) (wire.ExecutionBinding, error) {
	b := p.binding
	b.Model = model
	if b.ContextID == "" {
		b.ContextID = "ctx-overhead"
	}
	return b, nil
}

func (p *overheadMeasureProv) Complete(_ context.Context, r wire.Request) (wire.Response, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if r.Mode == "plan_intake" || r.Mode == "followup" {
		p.classifierCalls++
		return wire.Response{StopReason: "end_turn", Blocks: []wire.Block{wire.TextBlock(`{"verdict":"related"}`)}}, nil
	}
	if r.Purpose != "main_loop" && r.Mode != "apply" && r.Mode != "chat" {
		return wire.Response{StopReason: "end_turn", Blocks: []wire.Block{wire.TextBlock(`{"tier":"standard"}`)}}, nil
	}
	cp := r
	cp.Messages = append([]wire.Message(nil), r.Messages...)
	p.mainReqs = append(p.mainReqs, cp)
	idx := p.step
	p.step++
	switch idx {
	case 0:
		// First apply session: create checklist + write step1.txt, then pause on blocked step 2.
		return wire.Response{StopReason: "tool_use", Blocks: []wire.Block{
			tu("td1", tools.Todo, `{"action":"create","items":[{"title":"write step1","status":"done"},{"title":"write step2","status":"blocked"}]}`),
			tu("ed1", tools.EditFile, `{"path":"step1.txt","old_string":"","new_string":"step1-ok\n"}`),
		}}, nil
	case 1:
		// Pause on step 2 (blocked/paused) so we restart from a small checkpoint.
		return wire.Response{StopReason: "end_turn", Blocks: []wire.Block{wire.TextBlock("Step 1 done; pausing before step 2.")}}, nil
	case 2:
		// Resumed session: finish step 2 without repeating step 1!
		return wire.Response{StopReason: "tool_use", Blocks: []wire.Block{
			tu("ed2", tools.EditFile, `{"path":"step2.txt","old_string":"","new_string":"step2-ok\n"}`),
			tu("td2", tools.Todo, `{"action":"done","index":2}`),
		}}, nil
	default:
		return wire.Response{StopReason: "end_turn", Blocks: []wire.Block{wire.TextBlock("All steps complete.")}}, nil
	}
}

func (p *overheadMeasureProv) Stream(ctx context.Context, r wire.Request, _ wire.StreamHandler) (wire.Response, error) {
	return p.Complete(ctx, r)
}

func TestFixtureRecoveryAndSteeringOverheadWithArchivedTranscript(t *testing.T) {
	ctx := context.Background()
	root, files := fixtureRepo(t)
	for _, args := range [][]string{
		{"init"},
		{"add", "."},
		{"-c", "user.name=Test", "-c", "user.email=test@example.invalid", "commit", "-m", "baseline"},
	} {
		cmd := exec.Command("git", args...)
		cmd.Dir = root
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v: %s", args, err, out)
		}
	}
	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	// Phase 1: Produce ~80 KB of investigation output and cross a task boundary so
	// a large archive exists on disk behind a compact active checkpoint.
	const taskB = "write a short summary of what the README describes for new contributors"
	initProv := &fixtureProv{step: map[string]int{}, script: map[string][]wire.Response{
		"investigate the parser": {readCalls("a", files),
			{StopReason: "end_turn", Blocks: []wire.Block{wire.TextBlock("The parser investigation is complete.")}}},
		taskB: {{StopReason: "end_turn", Blocks: []wire.Block{wire.TextBlock("Ready.")}}},
	}}
	s1 := fixtureSession(t, initProv, root, st)
	chat1 := s1.StartChat(ctx)
	sessID := s1.SessionID()
	s1.Submit(ctx, chat1, "investigate the parser")
	s1.Submit(ctx, chat1, taskB)
	s1.EndChat(ctx)
	assertBoundaryRecoverable(t, root, sessID, 6)

	// Re-open the same session, enter plan mode, approve revision 1, execute step 1, and pause on step 2.
	binding := wire.ExecutionBinding{
		ContextID:   "ctx-overhead-1",
		Model:       "sonnet",
		Provider:    "anthropic",
		Source:      "claude-sub",
		WireModel:   "claude-sonnet-5",
		Destination: "https://api.anthropic.com",
	}
	mprov1 := &overheadMeasureProv{binding: binding}
	sApply := newSess(st, mprov1, root, "sonnet", permissions.ModeAuto, io.Discard)
	sApply.SetPin("sonnet", 200_000)
	if err := sApply.RestoreExecutionBinding(binding); err != nil {
		t.Fatal(err)
	}
	sApply.SetApprover(func(context.Context, ApprovalRequest) ApprovalDecision { return ApprovalDecision{Allow: true} })
	sApply.SetResume(sessID)
	chatApply := sApply.StartChat(ctx)
	// Spill a ~70 KB sub-agent report into the session artifact directory as well.
	_ = sApply.spillReport("explore-parser", strings.Repeat("LARGE_SPILLED_REPORT_LINE_DO_NOT_INLINE\n", 1800))
	if !sApply.EnterPlan(ctx, WithTask("two-step rollout")) {
		t.Fatal("EnterPlan failed")
	}
	planText := "## Goal\nTwo-step rollout.\n\n## Steps\n1. Write step1.txt\n2. Write step2.txt\n"
	sApply.lastText = planText
	eff, _ := sApply.planCtl.Present(planText)
	sApply.applyPlanEffects(ctx, eff)
	sApply.notePlanTurn(ctx)
	sApply.ExitPlan(ctx, true)
	sApply.Submit(ctx, chatApply, "execute")
	sApply.EndChat(ctx)

	// Measure historical retrieval depth (recent -> inspect <id>, bounded without loading archives).
	observerProv := &overheadMeasureProv{step: 99, binding: binding}
	sLookup := newSess(st, observerProv, root, "sonnet", permissions.ModeAsk, io.Discard)
	sLookup.SetPin("sonnet", 200_000)
	recentOut := sLookup.dispatch(ctx, tu("m1", tools.Memcode, `{"command":"session","target":"recent"}`))
	inspectOut := sLookup.dispatch(ctx, tu("m2", tools.Memcode, fmt.Sprintf(`{"command":"session","target":"inspect %s"}`, sessID)))
	if recentOut.isError || inspectOut.isError || !strings.Contains(inspectOut.text(), "approved (rev 1)") {
		t.Fatalf("retrieval failed: recent=%q inspect=%q", recentOut.text(), inspectOut.text())
	}

	// Measure steering intake latency & 0 relevance-classifier calls.
	sched := NewScheduler(ctx, nil, nil)
	sched.Accept("initial", GateInput{Phase: sApply.planCtl.Phase(), PlanEpoch: 1})
	_, _, _ = sched.TakeActive()
	t0 := time.Now()
	dec := sched.Accept("use concise comments in step2.txt", GateInput{Phase: sApply.planCtl.Phase(), PlanEpoch: 1})
	steerLatency := time.Since(t0)
	if dec.Kind != DecisionSteered {
		t.Fatalf("expected DecisionSteered without relevance gate, got %+v", dec)
	}

	// Phase 2: Resume in a fresh Session and measure first-resume request tokens vs archived bytes.
	mprov2 := &overheadMeasureProv{step: 2, binding: binding}
	s2 := newSess(st, mprov2, root, "sonnet", permissions.ModeAuto, io.Discard)
	s2.SetPin("sonnet", 200_000)
	s2.SetApprover(func(context.Context, ApprovalRequest) ApprovalDecision { return ApprovalDecision{Allow: true} })
	s2.SetResume(sessID)
	chat2 := s2.StartChat(ctx)
	s2.Submit(ctx, chat2, "continue finishing step 2")
	if err := s2.LastError(); err != nil {
		t.Fatalf("s2.Submit failed: %v", err)
	}
	s2.EndChat(ctx)

	mprov2.mu.Lock()
	reqs := append([]wire.Request(nil), mprov2.mainReqs...)
	classifiers := mprov2.classifierCalls
	mprov2.mu.Unlock()
	if len(reqs) == 0 {
		t.Fatal("expected resumed apply request")
	}
	firstResumeReq := reqs[0]
	resumeReqTokens := compaction.EstimateRequestTokens(provider.ComposedForEstimate(firstResumeReq))
	resumeMsgTokens := compaction.EstimateTokens(firstResumeReq.Messages)
	hc := historyComponents(firstResumeReq.Messages)

	// Verify both the ~166 KB archived parser outputs and the ~70 KB spilled report
	// stayed completely out of the resumed request unless explicitly fetched.
	for _, m := range firstResumeReq.Messages {
		for _, b := range m.Blocks {
			txt := b.Content + "\n" + b.Text
			if strings.Contains(txt, "line of parser file") || strings.Contains(txt, "LARGE_SPILLED_REPORT_LINE_DO_NOT_INLINE") {
				t.Fatal("archived transcript or spilled report leaked into resumed request without explicit fetch")
			}
		}
	}
	if classifiers != 0 {
		t.Fatalf("expected 0 relevance-classifier LLM calls, got %d", classifiers)
	}
	t.Logf("MEASURED OVERHEAD: first_resume_request_tokens=%d first_resume_message_tokens=%d resume_tool_result_bytes=%d retrieval_depth=2(recent=%dB,inspect=%dB) relevance_calls=%d steer_intake_latency=%s",
		resumeReqTokens, resumeMsgTokens, hc["history.tool_results"], len(recentOut.text()), len(inspectOut.text()), classifiers, steerLatency)
}
