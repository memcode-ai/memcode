package runtime

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/memcode-ai/memcode/internal/agent/permissions"
	"github.com/memcode-ai/memcode/internal/agent/tools"
	"github.com/memcode-ai/memcode/internal/statedir"
	"github.com/memcode-ai/memcode/internal/store"
	"github.com/memcode-ai/memcode/internal/wire"
)

func tu(id, name, input string) wire.Block {
	return wire.Block{Type: "tool_use", ID: id, Name: name, Input: []byte(input)}
}

func TestExecuteBatchParallelReadsOrdered(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	for name, body := range map[string]string{"a.txt": "alpha NEEDLE here", "b.txt": "beta", "c.txt": "gamma"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	st, err := store.Open(ctx, filepath.Join(dir, ".state.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	s := newSess(st, &captureProvider{}, dir, "sonnet", permissions.ModeAsk, io.Discard)
	s.sessionID = "sess_batch"

	// All parallel-safe → executed concurrently; results must stay in order.
	uses := []wire.Block{
		tu("0", tools.ListDir, `{"path":"."}`),
		tu("1", tools.ReadFile, `{"path":"a.txt"}`),
		tu("2", tools.ReadFile, `{"path":"b.txt"}`),
		tu("3", tools.ReadFile, `{"path":"c.txt"}`),
		tu("4", tools.Ripgrep, `{"query":"NEEDLE"}`),
	}
	results := s.executeBatch(ctx, uses)

	if len(results) != len(uses) {
		t.Fatalf("got %d results, want %d", len(results), len(uses))
	}
	for i, r := range results {
		if r.ToolUseID != uses[i].ID {
			t.Fatalf("result %d out of order: id=%q want %q", i, r.ToolUseID, uses[i].ID)
		}
	}
	if !strings.Contains(results[1].Content, "alpha") {
		t.Errorf("read a.txt missing content: %q", results[1].Content)
	}
	if !strings.Contains(results[4].Content, "a.txt") {
		t.Errorf("ripgrep should have found NEEDLE in a.txt: %q", results[4].Content)
	}
	// Guarded counters are correct despite concurrency.
	if s.metrics.filesRead != 3 {
		t.Errorf("filesRead = %d, want 3", s.metrics.filesRead)
	}
	if s.metrics.toolCalls != 5 {
		t.Errorf("toolCalls = %d, want 5", s.metrics.toolCalls)
	}
}

// TestInterruptHaltsRemainingEdits is the regression for "I denied an edit but it
// kept editing": when the user denies one action with Interrupt (stop/redirect),
// the remaining mutating tool calls in the SAME assistant turn must be skipped,
// not applied — every tool_use still gets a paired tool_result.
func TestInterruptHaltsRemainingEdits(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	for _, name := range []string{"one.txt", "two.txt"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("original"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	st, err := store.Open(ctx, filepath.Join(dir, ".state.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	s := newSess(st, &captureProvider{}, dir, "sonnet", permissions.ModeAsk, io.Discard)
	s.sessionID = "sess_interrupt"
	// User denies the FIRST edit and chooses to stop/redirect (Interrupt).
	s.approve = func(context.Context, ApprovalRequest) ApprovalDecision {
		return ApprovalDecision{Interrupt: true, Reason: "do it differently"}
	}

	uses := []wire.Block{
		tu("0", tools.EditFile, `{"path":"one.txt","old_string":"original","new_string":"CHANGED-1"}`),
		tu("1", tools.EditFile, `{"path":"two.txt","old_string":"original","new_string":"CHANGED-2"}`),
	}
	results := s.executeBatch(ctx, uses)

	if len(results) != 2 {
		t.Fatalf("got %d results, want 2 (every tool_use needs a tool_result)", len(results))
	}
	if !results[1].IsError || !strings.Contains(results[1].Content, "skipped") {
		t.Errorf("second edit should be a skipped tool_result after the interrupt, got %+v", results[1])
	}
	// The denied edit must not have been applied, and the skipped one must be untouched.
	if b, _ := os.ReadFile(filepath.Join(dir, "one.txt")); string(b) != "original" {
		t.Errorf("denied edit was applied anyway: one.txt = %q", b)
	}
	if b, _ := os.ReadFile(filepath.Join(dir, "two.txt")); string(b) != "original" {
		t.Errorf("edit after the interrupt leaked through: two.txt = %q", b)
	}
}

func TestParallelSafeClassification(t *testing.T) {
	for _, n := range []string{tools.ReadFile, tools.ListDir, tools.Ripgrep, tools.GitDiff, tools.Memcode} {
		if !isParallelSafe(n) {
			t.Errorf("%s should be parallel-safe", n)
		}
	}
	for _, n := range []string{tools.EditFile, tools.Bash, tools.Todo} {
		if isParallelSafe(n) {
			t.Errorf("%s must NOT be parallel-safe (mutating)", n)
		}
	}
}

func TestExploreToolReturnsFinding(t *testing.T) {
	s := newTodoSession(t)
	r := s.exploreTool(context.Background(), []byte(`{"question":"how does foo work","scope":"internal/foo"}`))
	out, isErr := r.text(), r.isError
	if isErr {
		t.Fatalf("explore errored: %s", out)
	}
	if !strings.Contains(out, "foo.go") { // the sub-agent's finding
		t.Fatalf("expected the sub-agent finding, got %q", out)
	}
}

type failingExploreProvider struct{}

func (failingExploreProvider) Complete(context.Context, wire.Request) (wire.Response, error) {
	return wire.Response{}, errors.New("scout lane unavailable")
}

func TestExploreToolPrintsFailureReason(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	st, err := store.Open(ctx, filepath.Join(dir, ".state.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	var out strings.Builder
	s := newSess(st, failingExploreProvider{}, dir, "sonnet", permissions.ModeAsk, &out)

	r := s.exploreTool(ctx, []byte(`{"question":"what is here","scope":"cli"}`))
	res, isErr := r.text(), r.isError
	if !isErr || !strings.Contains(res, "scout lane unavailable") {
		t.Fatalf("expected returned explore error, got %q err=%v", res, isErr)
	}
	rendered := out.String()
	if !strings.Contains(rendered, "Explore(cli)") ||
		!strings.Contains(rendered, "failed") ||
		!strings.Contains(rendered, "failed: scout lane unavailable") {
		t.Fatalf("expected visible failure reason, got %q", rendered)
	}
}

func TestExploreRejectedInReadOnly(t *testing.T) {
	s := newTodoSession(t)
	s.readOnly = true
	r := s.dispatch(context.Background(), tu("x", tools.Explore, `{"question":"x"}`))
	out, isErr := r.text(), r.isError
	if !isErr || !strings.Contains(out, "nesting") {
		t.Fatalf("a read-only explorer must reject explore (no nesting): %q err=%v", out, isErr)
	}
}

func TestExploreAdvertisedExceptInExplorer(t *testing.T) {
	s := newTodoSession(t)
	// Explorers must NOT be offered explore (no nesting).
	s.readOnly = true
	if hasTool(s.toolDefs(), tools.Explore) {
		t.Error("explorers must NOT be offered the explore tool (no nesting)")
	}
	// Plan mode fans out via explore.
	s.readOnly = false
	enterPlanForTest(s, "")
	if !hasTool(s.toolDefs(), tools.Explore) {
		t.Error("plan mode should be offered the explore tool (that's how it fans out)")
	}
	// Normal chat now ALSO offers explore — so a review can fan out parallel verifiers.
	s.planCtl.Cancel()
	if !hasTool(s.toolDefs(), tools.Explore) {
		t.Error("normal chat should offer explore (verification fan-out)")
	}
}

func TestAskUserToolReturnsAnswer(t *testing.T) {
	s := newTodoSession(t)
	s.ask = func(_ context.Context, req AskRequest) AskResponse {
		if len(req.Options) != 2 {
			t.Errorf("options not passed through: %+v", req.Options)
		}
		return AskResponse{Answer: "use Clerk"}
	}
	r := s.askUserTool(context.Background(), []byte(`{"question":"which auth provider?","options":["Clerk","Auth0"]}`))
	out, isErr := r.text(), r.isError
	if isErr {
		t.Fatalf("ask_user errored: %s", out)
	}
	if !strings.Contains(out, "Clerk") {
		t.Fatalf("the answer should reach the model: %q", out)
	}
}

func TestAskUserRejectedInExplorer(t *testing.T) {
	s := newTodoSession(t)
	s.readOnly = true
	r := s.dispatch(context.Background(), tu("x", tools.AskUser, `{"question":"x"}`))
	out, isErr := r.text(), r.isError
	if !isErr {
		t.Fatalf("a read-only explorer must not ask the user, got %q", out)
	}
	// ask_user is serial (pauses for input), never parallel-safe.
	if isParallelSafe(tools.AskUser) {
		t.Error("ask_user must not be parallel-safe")
	}
}

// TestDispatchToolValidation tests the input validation paths of dispatchTool WITHOUT
// actually spawning a process (empty task and bad mode return before jobs.Spawn).
func TestDispatchToolValidation(t *testing.T) {
	s := newTodoSession(t)

	// Empty task → error before Spawn is called.
	r := s.dispatchTool(context.Background(), []byte(`{"task":""}`))
	out, isErr := r.text(), r.isError
	if !isErr || !strings.Contains(out, "task") {
		t.Fatalf("empty task should error: %q err=%v", out, isErr)
	}

	// Bad mode → error before Spawn is called.
	r = s.dispatchTool(context.Background(), []byte(`{"task":"do something","mode":"ask"}`))
	out, isErr = r.text(), r.isError
	if !isErr || !strings.Contains(out, "auto") {
		t.Fatalf("bad mode should error: %q err=%v", out, isErr)
	}

	// Malformed JSON → error.
	r = s.dispatchTool(context.Background(), []byte(`{not json`))
	out, isErr = r.text(), r.isError
	if !isErr {
		t.Fatalf("malformed JSON should error: %q err=%v", out, isErr)
	}
}

// TestDispatchAdvertisedGating locks the allowTool gates: dispatch is offered in normal
// chat, but NEVER from a read-only explorer or plan mode (it dispatches a MUTATING agent,
// which would bypass the plan→approve gate).
func TestDispatchAdvertisedGating(t *testing.T) {
	s := newTodoSession(t)

	// Normal chat → dispatch is offered.
	if !hasTool(s.toolDefs(), tools.Dispatch) {
		t.Error("normal chat should offer the dispatch tool")
	}

	// Read-only explorer → dispatch is NOT offered (no nesting of mutating agents).
	s.readOnly = true
	if hasTool(s.toolDefs(), tools.Dispatch) {
		t.Error("read-only explorers must NOT be offered dispatch (it spawns a mutating agent)")
	}

	// Plan mode → dispatch is NOT offered (plan mode is research-only; dispatching a
	// mutating agent would bypass the plan→approve→apply gate).
	s.readOnly = false
	enterPlanForTest(s, "")
	if hasTool(s.toolDefs(), tools.Dispatch) {
		t.Error("plan mode must NOT be offered dispatch (bypasses the plan→approve gate)")
	}
}

// TestDispatchDeniedInAskMode: in --ask mode, dispatching an autonomous mutating agent
// must prompt for approval. A denying user stops the dispatch BEFORE any process is
// spawned — the regression for "dispatch bypasses --ask."
func TestDispatchDeniedInAskMode(t *testing.T) {
	s := newTodoSession(t)
	// newTodoSession defaults to ModeAsk.
	called := false
	s.approve = func(_ context.Context, req ApprovalRequest) ApprovalDecision {
		called = true
		if req.Label != "Dispatch sub-agent" {
			t.Errorf("approval label = %q, want 'Dispatch sub-agent'", req.Label)
		}
		return ApprovalDecision{Allow: false, Reason: "not now"}
	}

	r := s.dispatchTool(context.Background(), []byte(`{"task":"refactor the loader"}`))
	out, isErr := r.text(), r.isError
	if !isErr {
		t.Fatalf("denied dispatch should return an error to the model, got %q", out)
	}
	if !called {
		t.Fatal("the approval gate was never consulted — dispatch bypassed --ask")
	}
	if !strings.Contains(out, "denied") || !strings.Contains(out, "not now") {
		t.Fatalf("error should mention denial + reason, got %q", out)
	}
	// No job dir should have been created (Spawn never ran).
	matches, _ := filepath.Glob(filepath.Join(statedir.For(s.root), "jobs", "*"))
	if len(matches) > 0 {
		t.Fatalf("denied dispatch should not have spawned a job, found %v", matches)
	}
}

// TestDispatchAllowedInAskMode: an approving user in --ask mode lets the dispatch
// proceed past the gate. The spawned child (test binary) exits immediately, so this
// mainly locks that the gate passes through and the tool result announces the job.
func TestDispatchAllowedInAskMode(t *testing.T) {
	s := newTodoSession(t)
	s.approve = func(_ context.Context, req ApprovalRequest) ApprovalDecision {
		return ApprovalDecision{Allow: true}
	}

	r := s.dispatchTool(context.Background(), []byte(`{"task":"tiny task"}`))
	out, isErr := r.text(), r.isError
	if isErr {
		t.Fatalf("approved dispatch should proceed, got error: %q", out)
	}
	if !strings.Contains(out, "dispatched sub-agent") || !strings.Contains(out, "FIRE-AND-FORGET") {
		t.Fatalf("tool result should announce the dispatch + contract, got %q", out)
	}
}

// TestDispatchNoApprovalGateInAutoMode: in auto/allow-all mode, dispatch proceeds
// WITHOUT prompting — the approval gate is a --ask-mode guard only.
func TestDispatchNoApprovalGateInAutoMode(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	st, err := store.Open(ctx, filepath.Join(dir, "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	s := newSess(st, &captureProvider{}, dir, "sonnet", permissions.ModeAuto, io.Discard)
	s.sessionID = "sess_auto"
	prompted := false
	s.approve = func(context.Context, ApprovalRequest) ApprovalDecision {
		prompted = true
		return ApprovalDecision{Allow: true}
	}

	r := s.dispatchTool(ctx, []byte(`{"task":"go go go"}`))
	out, isErr := r.text(), r.isError
	if isErr {
		t.Fatalf("auto-mode dispatch should proceed without error, got: %q", out)
	}
	if prompted {
		t.Fatal("auto mode should NOT prompt for dispatch approval")
	}
}

type blockingExploreProvider struct {
	started atomic.Int32
	unblock chan struct{}
}

func (p *blockingExploreProvider) Complete(ctx context.Context, r wire.Request) (wire.Response, error) {
	if r.Mode == "scout" {
		p.started.Add(1)
		select {
		case <-ctx.Done():
			return wire.Response{}, ctx.Err()
		case <-p.unblock:
			return wire.Response{Blocks: []wire.Block{{Type: "text", Text: "done"}}}, nil
		}
	}
	return wire.Response{Blocks: []wire.Block{{Type: "text", Text: "ok"}}}, nil
}

func TestExecuteBatchSemaphoreWaitHonorsCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	dir := t.TempDir()
	st, err := store.Open(ctx, filepath.Join(dir, "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	prov := &blockingExploreProvider{unblock: make(chan struct{})}
	defer close(prov.unblock)
	s := newSess(st, prov, dir, "sonnet", permissions.ModeAuto, io.Discard)
	s.sessionID = "sess_sem_cancel"

	total := maxParallelTools + 4
	uses := make([]wire.Block, total)
	for i := range uses {
		uses[i] = tu(fmt.Sprintf("exp_%d", i), tools.Explore, fmt.Sprintf(`{"question":"q %d","scope":"pkg%d"}`, i, i))
	}

	done := make(chan []wire.Block, 1)
	go func() {
		done <- s.executeBatch(ctx, uses)
	}()

	deadline := time.Now().Add(2 * time.Second)
	for int(prov.started.Load()) < maxParallelTools && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if got := int(prov.started.Load()); got != maxParallelTools {
		t.Fatalf("expected %d active scouts saturating semaphore, got %d", maxParallelTools, got)
	}

	// Cancel while the remaining 4 calls are blocked waiting for semaphore slots.
	cancel()

	select {
	case results := <-done:
		if len(results) != total {
			t.Fatalf("got %d results, want %d", len(results), total)
		}
		for i, r := range results {
			if r.Type != "tool_result" || r.ToolUseID != uses[i].ID {
				t.Fatalf("result[%d] pairing broken: %+v", i, r)
			}
			if !r.IsError {
				t.Fatalf("result[%d] expected cancelled error, got %+v", i, r)
			}
		}
	case <-time.After(2 * time.Second):
		t.Fatal("executeBatch hung on semaphore wait after context cancellation")
	}
}

type redirectExploreProvider struct {
	mu              sync.Mutex
	mainReqs        []wire.Request
	billingEntered  chan struct{}
	billingCanceled chan struct{}
	onBillingRead   func()
}

func (p *redirectExploreProvider) Complete(ctx context.Context, r wire.Request) (wire.Response, error) {
	switch r.Mode {
	case "scout":
		firstMsg := ""
		if len(r.Messages) > 0 && len(r.Messages[0].Blocks) > 0 {
			firstMsg = r.Messages[0].Blocks[0].Text
		}
		switch {
		case strings.Contains(firstMsg, "auth"):
			return wire.Response{Blocks: []wire.Block{{Type: "text", Text: "AUTH_FINDING: jwt middleware"}}}, nil
		case strings.Contains(firstMsg, "billing"):
			if len(r.Messages) == 1 {
				return wire.Response{Blocks: []wire.Block{
					tu("sub_r1", tools.ReadFile, `{"path":"billing.go"}`),
				}}, nil
			}
			if p.onBillingRead != nil {
				p.onBillingRead()
			}
			select {
			case <-p.billingEntered:
			default:
				close(p.billingEntered)
			}
			<-ctx.Done()
			select {
			case <-p.billingCanceled:
			default:
				close(p.billingCanceled)
			}
			return wire.Response{}, ctx.Err()
		case strings.Contains(firstMsg, "payments"):
			return wire.Response{Blocks: []wire.Block{{Type: "text", Text: "PAYMENTS_FINDING: stripe webhook"}}}, nil
		}
	case "chat", "exec":
		p.mu.Lock()
		callIdx := len(p.mainReqs)
		cp := r
		cp.Messages = append([]wire.Message(nil), r.Messages...)
		p.mainReqs = append(p.mainReqs, cp)
		p.mu.Unlock()

		switch callIdx {
		case 0:
			return wire.Response{Blocks: []wire.Block{
				tu("u_auth", tools.Explore, `{"question":"how does auth work","scope":"auth"}`),
				tu("u_bill", tools.Explore, `{"question":"how does billing work","scope":"billing"}`),
			}}, nil
		case 1:
			// Must see preserved AUTH_FINDING, retained handle for billing, AND the user's steer.
			handleID := extractRetainedHandle(cp.Messages)
			cancelIn, _ := json.Marshal(tools.ExploreInput{Cancel: handleID})
			return wire.Response{Blocks: []wire.Block{
				{Type: "tool_use", ID: "u_cancel", Name: tools.Explore, Input: cancelIn},
				tu("u_pay", tools.Explore, `{"question":"how does payments work","scope":"payments"}`),
			}}, nil
		default:
			return wire.Response{Blocks: []wire.Block{
				{Type: "text", Text: "Got it — switched from billing to payments and kept auth findings."},
			}}, nil
		}
	}
	return wire.Response{Blocks: []wire.Block{{Type: "text", Text: `{"tier":"standard"}`}}}, nil
}

var retainedHandleRe = regexp.MustCompile(`exp_\d+`)

func extractRetainedHandle(msgs []wire.Message) string {
	for i := len(msgs) - 1; i >= 0; i-- {
		for _, b := range msgs[i].Blocks {
			if m := retainedHandleRe.FindString(b.Content); m != "" {
				return m
			}
			if m := retainedHandleRe.FindString(b.Text); m != "" {
				return m
			}
		}
	}
	return ""
}

func assertValidToolPairing(t *testing.T, msgs []wire.Message) {
	t.Helper()
	for i := 0; i < len(msgs); i++ {
		if msgs[i].Role != "assistant" {
			continue
		}
		var wantIDs []string
		for _, b := range msgs[i].Blocks {
			if b.Type == "tool_use" {
				wantIDs = append(wantIDs, b.ID)
			}
		}
		if len(wantIDs) == 0 {
			continue
		}
		if i+1 >= len(msgs) || msgs[i+1].Role != "user" {
			t.Fatalf("assistant tool_use at msg[%d] missing paired user tool_result message", i)
		}
		gotIDs := map[string]bool{}
		for _, b := range msgs[i+1].Blocks {
			if b.Type == "tool_result" {
				gotIDs[b.ToolUseID] = true
			}
		}
		for _, id := range wantIDs {
			if !gotIDs[id] {
				t.Fatalf("tool_use %q at msg[%d] missing paired tool_result in msg[%d]", id, i, i+1)
			}
		}
	}
}

func TestExploreSteeringYieldsPreservesCompletedAndCancelsInvalidatedWork(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "billing.go"), []byte("package billing\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	st, err := store.Open(ctx, filepath.Join(dir, "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	sched := NewScheduler(ctx, nil, nil)
	var steerOnce sync.Once
	prov := &redirectExploreProvider{
		billingEntered:  make(chan struct{}),
		billingCanceled: make(chan struct{}),
		onBillingRead: func() {
			steerOnce.Do(func() {
				dec := sched.Accept("stop checking billing; check payments instead", GateInput{})
				if dec.Kind != DecisionSteered {
					t.Errorf("expected DecisionSteered, got %+v", dec)
				}
			})
		},
	}

	s := newSess(st, prov, dir, "sonnet", permissions.ModeAuto, io.Discard)
	s.SetSteerStage(sched.StageSteers, sched.MarkSteersDispatched, sched.UnstageSteers)
	s.SetPendingSteersSnapshot(sched.PendingSteers)
	cs := s.StartChat(ctx)
	defer s.EndChat(ctx)

	if dec := sched.Accept("investigate auth and billing", GateInput{}); dec.Kind != DecisionStarted {
		t.Fatalf("expected DecisionStarted, got %+v", dec)
	}
	tx, txCtx, ok := sched.TakeActive()
	if !ok {
		t.Fatal("expected active transaction")
	}
	s.Submit(txCtx, cs, tx.Text)
	sched.Finish(TransactionResult{State: TxCompleted})

	select {
	case <-prov.billingCanceled:
	case <-time.After(2 * time.Second):
		t.Fatal("invalidated billing Explore was not cancelled promptly when primary agent called explore{cancel}")
	}

	prov.mu.Lock()
	reqs := append([]wire.Request(nil), prov.mainReqs...)
	prov.mu.Unlock()
	if len(reqs) < 3 {
		t.Fatalf("expected 3 primary requests (initial -> steered redirect -> synthesis), got %d", len(reqs))
	}
	for idx, req := range reqs {
		assertValidToolPairing(t, req.Messages)
		for _, m := range req.Messages {
			for _, b := range m.Blocks {
				if strings.Contains(b.Text, "BILLING_STALE") || strings.Contains(b.Content, "BILLING_STALE") {
					t.Fatalf("req[%d] leaked cancelled explore output", idx)
				}
			}
		}
	}

	// Second request (right after yield) must carry preserved AUTH_FINDING, partial breadcrumb billing.go, and the steer.
	var sawAuth, sawRetained, sawSteer bool
	for _, m := range reqs[1].Messages {
		for _, b := range m.Blocks {
			txt := b.Text + "\n" + b.Content
			if strings.Contains(txt, "AUTH_FINDING") {
				sawAuth = true
			}
			if strings.Contains(txt, "Explore retained as handle") && strings.Contains(txt, "billing.go") {
				sawRetained = true
			}
			if strings.Contains(txt, "stop checking billing; check payments instead") {
				sawSteer = true
			}
		}
	}
	if !sawAuth || !sawRetained || !sawSteer {
		t.Fatalf("steered request missing expected state: sawAuth=%v sawRetained=%v sawSteer=%v", sawAuth, sawRetained, sawSteer)
	}
	if bg := s.TakeBackground(); len(bg) != 0 {
		t.Fatalf("expected zero leftover background events from cancelled scout, got %v", bg)
	}
}

type additiveExploreProvider struct {
	mu          sync.Mutex
	mainReqs    []wire.Request
	scoutSpawns atomic.Int32
	allowFinish chan struct{}
	onScoutRead func()
}

func (p *additiveExploreProvider) Complete(ctx context.Context, r wire.Request) (wire.Response, error) {
	switch r.Mode {
	case "scout":
		if len(r.Messages) == 1 {
			p.scoutSpawns.Add(1)
			return wire.Response{Blocks: []wire.Block{
				tu("sub_auth_1", tools.ReadFile, `{"path":"auth.go"}`),
			}}, nil
		}
		if p.onScoutRead != nil {
			p.onScoutRead()
		}
		select {
		case <-ctx.Done():
			return wire.Response{}, ctx.Err()
		case <-p.allowFinish:
			return wire.Response{Blocks: []wire.Block{{Type: "text", Text: "AUTH_DEEP_REPORT: cookie TTL is 24h"}}}, nil
		}
	case "chat", "exec":
		p.mu.Lock()
		callIdx := len(p.mainReqs)
		cp := r
		cp.Messages = append([]wire.Message(nil), r.Messages...)
		p.mainReqs = append(p.mainReqs, cp)
		p.mu.Unlock()

		switch callIdx {
		case 0:
			return wire.Response{Blocks: []wire.Block{
				tu("u_exp", tools.Explore, `{"question":"inspect auth session config","scope":"auth"}`),
			}}, nil
		case 1:
			// Additive guidance -> do NOT cancel; wait for the retained handle!
			close(p.allowFinish)
			handleID := extractRetainedHandle(cp.Messages)
			waitIn, _ := json.Marshal(tools.ExploreInput{Wait: handleID})
			return wire.Response{Blocks: []wire.Block{
				{Type: "tool_use", ID: "u_wait", Name: tools.Explore, Input: waitIn},
			}}, nil
		default:
			return wire.Response{Blocks: []wire.Block{
				{Type: "text", Text: "Got it — auth uses 24h cookie TTL."},
			}}, nil
		}
	}
	return wire.Response{Blocks: []wire.Block{{Type: "text", Text: `{"tier":"standard"}`}}}, nil
}

func TestExploreAdditiveSteeringRetainsRunningScoutWithoutRerunning(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "auth.go"), []byte("package auth\nconst CookieTTL = 24\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	st, err := store.Open(ctx, filepath.Join(dir, "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	sched := NewScheduler(ctx, nil, nil)
	var steerOnce sync.Once
	prov := &additiveExploreProvider{
		allowFinish: make(chan struct{}),
		onScoutRead: func() {
			steerOnce.Do(func() {
				sched.Accept("also include the cookie TTL in the answer", GateInput{})
			})
		},
	}

	s := newSess(st, prov, dir, "sonnet", permissions.ModeAuto, io.Discard)
	s.SetSteerStage(sched.StageSteers, sched.MarkSteersDispatched, sched.UnstageSteers)
	s.SetPendingSteersSnapshot(sched.PendingSteers)
	cs := s.StartChat(ctx)
	defer s.EndChat(ctx)

	sched.Accept("explain auth session handling", GateInput{})
	tx, txCtx, ok := sched.TakeActive()
	if !ok {
		t.Fatal("expected active transaction")
	}
	s.Submit(txCtx, cs, tx.Text)
	sched.Finish(TransactionResult{State: TxCompleted})

	if spawns := prov.scoutSpawns.Load(); spawns != 1 {
		t.Fatalf("additive steering should retain the single running scout without re-running; scoutSpawns=%d", spawns)
	}
	prov.mu.Lock()
	reqs := append([]wire.Request(nil), prov.mainReqs...)
	prov.mu.Unlock()
	if len(reqs) != 3 {
		t.Fatalf("expected 3 primary requests, got %d", len(reqs))
	}
	for _, req := range reqs {
		assertValidToolPairing(t, req.Messages)
	}
	foundDeep := false
	for _, m := range reqs[2].Messages {
		for _, b := range m.Blocks {
			if strings.Contains(b.Content, "AUTH_DEEP_REPORT: cookie TTL is 24h") {
				foundDeep = true
			}
		}
	}
	if !foundDeep {
		t.Fatal("expected explore{wait} to deliver AUTH_DEEP_REPORT without re-spawning")
	}
	if bg := s.TakeBackground(); len(bg) != 0 {
		t.Fatalf("awaited explore handle should not double-post via background queue, got %v", bg)
	}
}

func TestExplicitRevocationStopsExploreImmediatelyAndSideEffectsAreNotPreempted(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	targetFile := filepath.Join(dir, "target.txt")
	if err := os.WriteFile(targetFile, []byte("before"), 0o644); err != nil {
		t.Fatal(err)
	}
	st, err := store.Open(ctx, filepath.Join(dir, "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	scoutCanceled := make(chan struct{})
	scoutStarted := make(chan struct{})
	prov := &funcExploreProvider{fn: func(ctx context.Context, r wire.Request) (wire.Response, error) {
		if r.Mode == "scout" {
			close(scoutStarted)
			<-ctx.Done()
			close(scoutCanceled)
			return wire.Response{}, ctx.Err()
		}
		return wire.Response{Blocks: []wire.Block{{Type: "text", Text: "ok"}}}, nil
	}}

	s := newSess(st, prov, dir, "sonnet", permissions.ModeAsk, io.Discard)
	s.sessionID = "sess_revoke"

	// 1. Side-effecting edit_file runs to completion even when a steer is pending!
	s.SetPendingSteersSnapshot(func() []string { return []string{"new guidance while editing"} })
	s.approve = func(context.Context, ApprovalRequest) ApprovalDecision {
		return ApprovalDecision{Allow: true}
	}
	editRes := s.executeBatch(ctx, []wire.Block{
		tu("e1", tools.EditFile, `{"path":"target.txt","old_string":"before","new_string":"after"}`),
	})
	if len(editRes) != 1 || editRes[0].IsError {
		t.Fatalf("side-effecting edit_file should not be preempted by pending steering: %+v", editRes)
	}
	if got, _ := os.ReadFile(targetFile); string(got) != "after" {
		t.Fatalf("target.txt = %q, want 'after'", got)
	}

	// 2. Authorization revocation (Interrupt on approval) cancels active Explore immediately
	// without waiting for model interpretation.
	s.SetPendingSteersSnapshot(nil)
	h := s.startExploreHandle("long investigation", "pkg")
	<-scoutStarted
	s.approve = func(context.Context, ApprovalRequest) ApprovalDecision {
		return ApprovalDecision{Interrupt: true, Reason: "stop right now"}
	}
	_ = s.askApproval(ctx, ApprovalRequest{Label: "Edit file", Title: "edit"})

	select {
	case <-scoutCanceled:
	case <-time.After(1 * time.Second):
		t.Fatal("authorization revocation / approval interrupt did not immediately cancel active Explore")
	}
	<-h.done

	// 3. Stale completion across plan epoch is dropped and never posted to background.
	stale := &exploreHandle{
		id:        "exp_999",
		sessionID: s.sessionID,
		epoch:     s.exploreEpoch.Load(),
		scope:     "old",
		question:  "old plan question",
		cancel:    func() {},
		done:      make(chan struct{}),
		detached:  true,
	}
	s.EnterPlan(ctx, WithTask("brand new objective"))
	s.finishExploreHandle(stale, AgentResult{Text: "STALE_OLD_PLAN_RESULT", ToolCalls: 2}, nil)
	if bg := s.TakeBackground(); len(bg) != 0 {
		t.Fatalf("stale explore result from earlier plan epoch must be dropped, got %v", bg)
	}
}

type funcExploreProvider struct {
	fn func(context.Context, wire.Request) (wire.Response, error)
}

func (f *funcExploreProvider) Complete(ctx context.Context, r wire.Request) (wire.Response, error) {
	return f.fn(ctx, r)
}
