package runtime

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/memcode-ai/memcode/internal/agent/input"
	"github.com/memcode-ai/memcode/internal/agent/permissions"
	"github.com/memcode-ai/memcode/internal/agent/tools"
	"github.com/memcode-ai/memcode/internal/llm"
	"github.com/memcode-ai/memcode/internal/provider"
	"github.com/memcode-ai/memcode/internal/providers/provcore"
	"github.com/memcode-ai/memcode/internal/wire"
)

// simClock is a simulated suspension clock: After advances Now by d and fires
// at once (or blocks forever when hold is set, for cancellation tests).
type simClock struct {
	mu    sync.Mutex
	now   time.Time
	waits []time.Duration
	hold  bool
}

func (c *simClock) Now() time.Time { c.mu.Lock(); defer c.mu.Unlock(); return c.now }

func (c *simClock) After(d time.Duration) <-chan time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.waits = append(c.waits, d)
	ch := make(chan time.Time, 1)
	if c.hold {
		return ch // never fires
	}
	c.now = c.now.Add(d)
	ch <- c.now
	return ch
}

func (c *simClock) waited() []time.Duration {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]time.Duration(nil), c.waits...)
}

// total is the simulated time spent waiting (the timer is chunked so a
// wall-clock re-check survives system sleep).
func (c *simClock) total() time.Duration {
	var t time.Duration
	for _, w := range c.waited() {
		t += w
	}
	return t
}

func resumes(out string) int { return strings.Count(out, "usage limit reset — resuming") }

func useSimClock(t *testing.T, hold bool) *simClock {
	t.Helper()
	c := &simClock{now: time.Now(), hold: hold}
	prev := suspendClock
	suspendClock = c
	t.Cleanup(func() { suspendClock = prev })
	return c
}

func usageLimit(reset time.Time, window string) *provider.ErrQuotaExhausted {
	return &provider.ErrQuotaExhausted{
		Source: provider.SourceInfo{Vendor: "anthropic", Name: "claude-sub", Kind: "sub"},
		Status: 429, Class: provcore.ClassUsageLimit, Window: window, ResetAt: reset,
	}
}

func textResp(s string) wire.Response {
	return wire.Response{Model: "sonnet", Blocks: []wire.Block{wire.TextBlock(s)}}
}

func editResp(id, path, old, new string) wire.Response {
	in, _ := json.Marshal(tools.EditFileInput{Path: path, OldString: old, NewString: new})
	return wire.Response{Model: "sonnet", Blocks: []wire.Block{{Type: "tool_use", ID: id, Name: tools.EditFile, Input: in}}}
}

type step = func(wire.Request, wire.StreamHandler) (wire.Response, error)

func ok(r wire.Response) step {
	return func(wire.Request, wire.StreamHandler) (wire.Response, error) { return r, nil }
}

func fail(err error) step {
	return func(wire.Request, wire.StreamHandler) (wire.Response, error) { return wire.Response{}, err }
}

func suspendSess(t *testing.T, prov *scriptedStreamProvider, out io.Writer) (*Session, string) {
	t.Helper()
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "f.txt"), []byte("A\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	s := newSess(openTestStore(t), prov, root, "sonnet", permissions.ModeAllowAll, out)
	return s, root
}

func countToolResults(msgs []wire.Message) int {
	n := 0
	for _, m := range msgs {
		for _, b := range m.Blocks {
			if b.Type == "tool_result" {
				n++
			}
		}
	}
	return n
}

// A usage limit mid-task: one notice line, a deterministic wait to the
// provider's reset (simulated clock, zero model calls while waiting), then the
// SAME call resumes — the completed edit is not repeated, the outstanding work
// finishes, and the turn completes.
func TestUsageLimitSuspendsAndResumesWithoutRepeatingTools(t *testing.T) {
	clk := useSimClock(t, false)
	reset := clk.Now().Add(3*time.Hour + 40*time.Minute)
	prov := &scriptedStreamProvider{}
	var out bytes.Buffer
	s, root := suspendSess(t, prov, &out)
	path := filepath.Join(root, "f.txt")
	prov.steps = []step{
		ok(editResp("e1", path, "A\n", "A\nB\n")),
		fail(usageLimit(reset, "5-hour")),
		ok(textResp("done")),
	}
	msgs := []wire.Message{{Role: "user", Blocks: []wire.Block{wire.TextBlock("add B")}}}
	_, completed, err := s.runLoop(context.Background(), promptSpec{mode: "chat"}, &msgs)
	if err != nil || !completed {
		t.Fatalf("completed=%v err=%v\n%s", completed, err, out.String())
	}
	if prov.calls != 3 {
		t.Fatalf("provider calls = %d, want 3 (no calls while suspended)", prov.calls)
	}
	for i, req := range prov.reqs[1:] {
		if n := countToolResults(req.Messages); n != 1 {
			t.Errorf("request %d has %d tool results, want one completed edit", i+2, n)
		}
	}
	if tot := clk.total(); tot < 3*time.Hour+40*time.Minute || tot > 3*time.Hour+41*time.Minute || resumes(out.String()) != 1 {
		t.Fatalf("waited %v over %d resumes, want one wait until the provider-reported reset", tot, resumes(out.String()))
	}
	data, _ := os.ReadFile(path)
	if string(data) != "A\nB\n" {
		t.Fatalf("file = %q — the completed edit was repeated or lost", data)
	}
	if n := countToolResults(msgs); n != 1 {
		t.Fatalf("tool_results = %d, want 1", n)
	}
	if !strings.Contains(out.String(), "■ You've hit your 5-hour limit · resets ") || !strings.Contains(out.String(), "resuming") {
		t.Fatalf("missing notice/resume lines:\n%s", out.String())
	}
	if _, sus := s.Suspended(); sus {
		t.Fatal("suspension state must clear after resuming")
	}
	if s.LastTurnFailed() {
		t.Fatal("a resumed, completed turn is not failed")
	}
}

// The resumed call carries the identical request: same messages, same
// execution binding — no model, source or credential substitution.
// When steering arrives during a usage-limit suspension, the first retry after
// the window resets carries the pending correction on the same execution binding.
func TestUsageLimitRetryIncludesPendingSteering(t *testing.T) {
	clk := useSimClock(t, false)
	prov := &scriptedStreamProvider{}
	s, _ := suspendSess(t, prov, io.Discard)
	const correction = "Do not write the output"
	var pending []string
	s.SetSteerDrain(func() []string {
		out := pending
		pending = nil
		return out
	})
	prov.steps = []step{func(r wire.Request, h wire.StreamHandler) (wire.Response, error) {
		pending = append(pending, correction)
		return fail(usageLimit(clk.Now().Add(time.Hour), "weekly"))(r, h)
	}, ok(textResp("done"))}
	req := wire.Request{Messages: []wire.Message{{Role: "user", Blocks: []wire.Block{wire.TextBlock("Proceed")}}}}
	if _, err := s.complete(context.Background(), llm.MainLoop, req, 0, true); err != nil {
		t.Fatal(err)
	}
	if len(prov.reqs) != 2 {
		t.Fatalf("requests = %d, want initial request and first retry", len(prov.reqs))
	}
	found := false
	for _, msg := range prov.reqs[1].Messages {
		for _, block := range msg.Blocks {
			if strings.Contains(block.Text, correction) {
				found = true
			}
		}
	}
	if !found {
		t.Fatal("first quota retry omitted the pending steering correction")
	}
	if len(pending) != 0 {
		t.Fatal("pending steering was not drained into the retry")
	}
}

func TestUsageLimitResumePreservesExecutionBinding(t *testing.T) {
	clk := useSimClock(t, false)
	prov := &scriptedStreamProvider{}
	s, _ := suspendSess(t, prov, io.Discard)
	prov.steps = []step{fail(usageLimit(clk.Now().Add(time.Hour), "weekly")), ok(textResp("ok"))}
	b := &wire.ExecutionBinding{ContextID: "c1", Model: "claude-sonnet-5", Provider: "anthropic", Source: "claude-sub", Credential: "claude-sub", WireModel: "claude-sonnet-5", Destination: "api.anthropic.com"}
	req := wire.Request{Messages: []wire.Message{{Role: "user", Blocks: []wire.Block{wire.TextBlock("hi")}}}, Binding: b}
	if _, err := s.complete(context.Background(), llm.MainLoop, req, 0, true); err != nil {
		t.Fatal(err)
	}
	if len(prov.reqs) != 2 {
		t.Fatalf("calls = %d", len(prov.reqs))
	}
	a, c := prov.reqs[0], prov.reqs[1]
	if a.Pin != c.Pin || len(a.Messages) != len(c.Messages) {
		t.Fatalf("resumed request differs: pin %q→%q msgs %d→%d", a.Pin, c.Pin, len(a.Messages), len(c.Messages))
	}
	if a.Binding == nil || c.Binding == nil || *a.Binding != *c.Binding || *c.Binding != *b {
		t.Fatalf("binding changed across suspension: %+v → %+v", a.Binding, c.Binding)
	}
}

// Esc while suspended: the timer is cancelled, the turn ends as interrupted,
// nothing else is called, and the suspended state clears.
func TestUsageLimitCancelWhileSuspended(t *testing.T) {
	clk := useSimClock(t, true)
	prov := &scriptedStreamProvider{}
	var out bytes.Buffer
	s, _ := suspendSess(t, prov, &out)
	s.sessionID = "sess_cancel"
	prov.steps = []step{fail(usageLimit(clk.Now().Add(time.Hour), "5-hour")), ok(textResp("never"))}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	msgs := []wire.Message{{Role: "user", Blocks: []wire.Block{wire.TextBlock("go")}}}
	go func() {
		defer close(done)
		s.runLoop(ctx, promptSpec{mode: "chat"}, &msgs)
	}()
	deadline := time.Now().Add(5 * time.Second)
	for {
		if _, sus := s.Suspended(); sus {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("never suspended")
		}
		time.Sleep(time.Millisecond)
	}
	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("cancel did not end the suspension")
	}
	if prov.calls != 1 {
		t.Fatalf("calls = %d, want 1", prov.calls)
	}
	if _, sus := s.Suspended(); sus {
		t.Fatal("suspension state not cleared on cancel")
	}
	if !strings.Contains(out.String(), "interrupted") {
		t.Fatalf("missing interrupted line:\n%s", out.String())
	}
	if _, ok := loadSuspendedMarker(s.root, s.sessionID); ok {
		t.Fatal("a user cancel must drop the auto-resume marker")
	}
}

// Several suspensions in one long task, each honoring the provider's updated
// reset, and the work still completes in order.
func TestMultipleUsageLimitSuspensionsInOneTask(t *testing.T) {
	clk := useSimClock(t, false)
	prov := &scriptedStreamProvider{}
	var out bytes.Buffer
	s, root := suspendSess(t, prov, &out)
	path := filepath.Join(root, "f.txt")
	t0 := clk.Now()
	prov.steps = []step{
		ok(editResp("e1", path, "A\n", "A\nB\n")),
		fail(usageLimit(t0.Add(time.Hour), "5-hour")),
		ok(editResp("e2", path, "B\n", "B\nC\n")),
		fail(usageLimit(t0.Add(30*time.Hour), "weekly")),
		fail(usageLimit(t0.Add(31*time.Hour), "weekly")), // still limited after resuming: updated reset honored
		ok(textResp("all done")),
	}
	msgs := []wire.Message{{Role: "user", Blocks: []wire.Block{wire.TextBlock("add B then C")}}}
	_, completed, err := s.runLoop(context.Background(), promptSpec{mode: "chat"}, &msgs)
	if err != nil || !completed {
		t.Fatalf("completed=%v err=%v", completed, err)
	}
	if n := resumes(out.String()); n != 3 {
		t.Fatalf("resumed %d times, want 3 suspensions", n)
	}
	if got := clk.Now().Sub(t0); got < 31*time.Hour {
		t.Fatalf("resumed before the updated weekly reset: waited %v", got)
	}
	data, _ := os.ReadFile(path)
	if string(data) != "A\nB\nC\n" {
		t.Fatalf("file = %q", data)
	}
}

// No reliable reset time: say so and stop — never invent a reset, never
// retry forever. A reset that keeps not arriving is treated the same way.
func TestUsageLimitWithoutResetStops(t *testing.T) {
	clk := useSimClock(t, false)
	prov := &scriptedStreamProvider{}
	var out bytes.Buffer
	s, _ := suspendSess(t, prov, &out)
	credits := &provider.ErrQuotaExhausted{Source: provider.SourceInfo{Name: "codex", Kind: "sub"}, Class: provcore.ClassCreditsExhausted, Status: 429}
	prov.steps = []step{fail(credits), ok(textResp("never"))}
	msgs := []wire.Message{{Role: "user", Blocks: []wire.Block{wire.TextBlock("go")}}}
	_, completed, err := s.runLoop(context.Background(), promptSpec{mode: "chat"}, &msgs)
	if completed || err != nil || prov.calls != 1 || len(clk.waited()) != 0 {
		t.Fatalf("completed=%v err=%v calls=%d waits=%v", completed, err, prov.calls, clk.waited())
	}
	if !strings.Contains(out.String(), "no reset time reported — execution stopped") || !s.LastTurnFailed() {
		t.Fatalf("missing stop notice / failed state:\n%s", out.String())
	}

	// A provider that keeps reporting the same (stale) reset stops after a bound.
	stale := usageLimit(clk.Now().Add(time.Minute), "5-hour")
	prov2 := &scriptedStreamProvider{steps: []step{fail(stale), fail(stale), fail(stale), fail(stale), fail(stale)}}
	var out2 bytes.Buffer
	s2, _ := suspendSess(t, prov2, &out2)
	msgs = []wire.Message{{Role: "user", Blocks: []wire.Block{wire.TextBlock("go")}}}
	if _, completed, _ := s2.runLoop(context.Background(), promptSpec{mode: "chat"}, &msgs); completed {
		t.Fatal("stale reset must not complete")
	}
	if prov2.calls != maxStaleSuspensions+1 || !strings.Contains(out2.String(), "kept refusing past its reported reset") {
		t.Fatalf("calls=%d out:\n%s", prov2.calls, out2.String())
	}
}

// Concurrent agents on one credential: once the gate holds the credential,
// a second agent's call is refused locally (FromGate) and that agent waits
// the same reset without the provider being asked.
func TestUsageLimitGateRefusalIsWaitedOut(t *testing.T) {
	clk := useSimClock(t, false)
	gated := usageLimit(clk.Now().Add(2*time.Hour), "5-hour")
	gated.FromGate = true
	prov := &scriptedStreamProvider{steps: []step{fail(gated), ok(textResp("ok"))}}
	var out bytes.Buffer
	s, _ := suspendSess(t, prov, &out)
	if _, err := s.complete(context.Background(), llm.Agent, wire.Request{Messages: []wire.Message{{Role: "user", Blocks: []wire.Block{wire.TextBlock("x")}}}}, 0, true); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "shared with another agent") || resumes(out.String()) != 1 || clk.total() < 2*time.Hour {
		t.Fatalf("waited %v out:\n%s", clk.total(), out.String())
	}
}

// Suspension during plan EXECUTION (the apply phase): the plan keeps its
// contract and todo progress and finishes after the reset.
func TestUsageLimitDuringPlanApply(t *testing.T) {
	clk := useSimClock(t, false)
	prov := &scriptedStreamProvider{}
	s, root := suspendSess(t, prov, io.Discard)
	path := filepath.Join(root, "f.txt")
	armApplyForTest(s, "1. add B")
	prov.steps = []step{
		ok(editResp("e1", path, "A\n", "A\nB\n")),
		fail(usageLimit(clk.Now().Add(time.Hour), "5-hour")),
		ok(textResp("plan complete")),
	}
	msgs := []wire.Message{{Role: "user", Blocks: []wire.Block{wire.TextBlock(applyExecuteInstruction)}}}
	_, completed, err := s.runLoop(context.Background(), promptSpec{mode: "exec"}, &msgs)
	if err != nil || !completed || !s.planCtl.IsApplying() {
		t.Fatalf("completed=%v err=%v applying=%v", completed, err, s.planCtl.IsApplying())
	}
	if data, _ := os.ReadFile(path); string(data) != "A\nB\n" {
		t.Fatalf("file = %q", data)
	}
}

// Suspension during headless task execution (daemon jobs and scheduled tasks
// run Session.Run): the job waits for the reset and completes.
func TestUsageLimitDuringHeadlessTask(t *testing.T) {
	clk := useSimClock(t, false)
	prov := &scriptedStreamProvider{}
	s, _ := suspendSess(t, prov, io.Discard)
	prov.steps = []step{fail(usageLimit(clk.Now().Add(time.Hour), "5-hour")), ok(textResp("task finished"))}
	res, err := s.Run(context.Background(), "do the task")
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if s.lastText != "task finished" {
		t.Fatalf("task did not complete after resume: %+v last=%q", res, s.lastText)
	}
	if tot := clk.total(); tot < time.Hour {
		t.Fatalf("task resumed early: waited %v", tot)
	}
}

// A session closed while suspended keeps its history and a marker; reopening
// it inherits the suspension and the resume turn waits out the remainder.
func TestSuspensionPersistsAcrossRestart(t *testing.T) {
	clk := useSimClock(t, true)
	prov := &scriptedStreamProvider{}
	s, root := suspendSess(t, prov, io.Discard)
	s.sessionID = "sess_suspended"
	reset := clk.Now().Add(time.Hour)
	prov.steps = []step{fail(usageLimit(reset, "5-hour"))}
	ctx, cancel := context.WithCancel(context.Background())
	s.bgCtx = ctx // the session lives on this context; cancelling it is a shutdown
	msgs := []wire.Message{{Role: "user", Blocks: []wire.Block{wire.TextBlock("long job")}}}
	done := make(chan struct{})
	go func() { defer close(done); s.complete(ctx, llm.MainLoop, wire.Request{Messages: msgs}, 0, true) }()
	for i := 0; ; i++ {
		if _, ok := loadSuspendedMarker(root, "sess_suspended"); ok {
			break
		}
		if i > 5000 {
			t.Fatal("no suspension marker written")
		}
		time.Sleep(time.Millisecond)
	}
	if got, err := loadTranscript(root, "sess_suspended"); err != nil || len(got) != 1 {
		t.Fatalf("history not persisted while suspended: %v %v", got, err)
	}
	// Shut memcode down while suspended: the marker must survive.
	cancel()
	<-done
	if _, ok := loadSuspendedMarker(root, "sess_suspended"); !ok {
		t.Fatal("shutdown while suspended dropped the resume marker")
	}

	// Reopen.
	clk.mu.Lock()
	clk.hold = false
	clk.mu.Unlock()
	prov2 := &scriptedStreamProvider{steps: []step{ok(textResp("resumed and finished"))}}
	s2 := newSess(openTestStore(t), prov2, root, "sonnet", permissions.ModeAllowAll, io.Discard)
	s2.SetResume("sess_suspended")
	chat := s2.StartChat(context.Background())
	if _, pending := s2.PendingLimitResume(); !pending {
		t.Fatal("reopened session did not inherit the suspension")
	}
	s2.runTurn(context.Background(), chat, input.Bundle{Text: ResumeAfterLimitInstruction})
	s2.EndChat(context.Background())
	if prov2.calls != 1 {
		t.Fatalf("resume turn calls = %d", prov2.calls)
	}
	if _, ok := loadSuspendedMarker(root, "sess_suspended"); ok {
		t.Fatal("marker must clear once the work resumed")
	}
	// The resume note merged into the trailing user message (roles alternate).
	if n := len(chat.messages); n < 2 || chat.messages[0].Role != "user" || chat.messages[1].Role != "assistant" {
		t.Fatalf("history roles after resume: %+v", chat.messages)
	}
}

// ── execution limits ──────────────────────────────────────────────────────

// Far more than the old 200 (and 1000 allow-all) iteration caps of legitimate,
// distinct tool calls run to completion.
func TestExecutionExceedsFormerIterationCaps(t *testing.T) {
	const n = 1050
	prov := &scriptedStreamProvider{}
	s, root := suspendSess(t, prov, io.Discard)
	for i := 0; i < n; i++ {
		p := filepath.Join(root, fmt.Sprintf("f%d.txt", i))
		_ = os.WriteFile(p, []byte("x"), 0o644)
		in, _ := json.Marshal(map[string]string{"path": p})
		prov.steps = append(prov.steps, ok(wire.Response{Model: "sonnet", Blocks: []wire.Block{{Type: "tool_use", ID: fmt.Sprintf("r%d", i), Name: tools.ReadFile, Input: in}}}))
	}
	prov.steps = append(prov.steps, ok(textResp("read them all")))
	msgs := []wire.Message{{Role: "user", Blocks: []wire.Block{wire.TextBlock("read every file")}}}
	iters, completed, err := s.runLoop(context.Background(), promptSpec{mode: "chat"}, &msgs)
	if err != nil || !completed || iters != n+1 {
		t.Fatalf("iters=%d completed=%v err=%v", iters, completed, err)
	}
}

// A genuine loop — the same call returning the same result — is nudged once,
// then stopped; completed work is kept and the turn is marked failed.
func TestRepetitiveLoopIsDetectedAndStopped(t *testing.T) {
	prov := &scriptedStreamProvider{}
	var out bytes.Buffer
	s, root := suspendSess(t, prov, &out)
	in, _ := json.Marshal(map[string]string{"path": filepath.Join(root, "f.txt")})
	same := wire.Response{Model: "sonnet", Blocks: []wire.Block{{Type: "tool_use", ID: "same", Name: tools.ReadFile, Input: in}}}
	for i := 0; i < 100; i++ {
		prov.steps = append(prov.steps, ok(same))
	}
	msgs := []wire.Message{{Role: "user", Blocks: []wire.Block{wire.TextBlock("loop")}}}
	_, completed, err := s.runLoop(context.Background(), promptSpec{mode: "chat"}, &msgs)
	if completed || err != nil {
		t.Fatalf("completed=%v err=%v", completed, err)
	}
	if prov.calls > 2*identicalRepeatLimit+1 {
		t.Fatalf("loop ran %d calls before stopping", prov.calls)
	}
	o := out.String()
	if !strings.Contains(o, "possible loop") || !strings.Contains(o, "this is a loop, not progress") || !s.LastTurnFailed() {
		t.Fatalf("missing nudge/stop:\n%s", o)
	}
}

// The guard tolerates productive repetition: a command polled until its
// output changes, and a fix-test cycle whose results differ, never trip it.
func TestLoopGuardAllowsProductiveRepetition(t *testing.T) {
	var g loopGuard
	use := []wire.Block{{Type: "tool_use", Name: "bash", Input: json.RawMessage(`{"command":"go test ./..."}`)}}
	for i := 0; i < 500; i++ {
		res := []wire.Block{{Type: "tool_result", Content: fmt.Sprintf("FAIL: %d remaining", 500-i), IsError: true}}
		if v, why := g.observe(use, res); v != loopOK {
			t.Fatalf("iteration %d tripped: %s", i, why)
		}
	}
}

// A repeating failure (same call, same error) is caught well before the old caps.
func TestLoopGuardRepeatedFailure(t *testing.T) {
	var g loopGuard
	use := []wire.Block{{Type: "tool_use", Name: "edit_file", Input: json.RawMessage(`{"path":"x","old_string":"nope"}`)}}
	res := []wire.Block{{Type: "tool_result", Content: "old_string not found", IsError: true}}
	var verdicts []loopVerdict
	for i := 0; i < 2*failedRepeatLimit; i++ {
		v, _ := g.observe(use, res)
		verdicts = append(verdicts, v)
	}
	if verdicts[failedRepeatLimit-1] != loopNudge || verdicts[2*failedRepeatLimit-1] != loopStop {
		t.Fatalf("verdicts = %v", verdicts)
	}
}

func TestAppendUserTurnMergesTrailingUser(t *testing.T) {
	msgs := []wire.Message{{Role: "user", Blocks: []wire.Block{{Type: "tool_result", ToolUseID: "a"}}}}
	msgs = appendUserTurn(msgs, []wire.Block{wire.TextBlock("continue")})
	if len(msgs) != 1 || len(msgs[0].Blocks) != 2 {
		t.Fatalf("got %+v", msgs)
	}
	msgs = append(msgs, wire.Message{Role: "assistant", Blocks: []wire.Block{wire.TextBlock("ok")}})
	msgs = appendUserTurn(msgs, []wire.Block{wire.TextBlock("next")})
	if len(msgs) != 3 {
		t.Fatalf("got %d messages", len(msgs))
	}
}

// Research has no round budget: it gathers for as long as the reflection says
// it needs (here far past the old 200-round cut) and then synthesizes.
func TestResearchRunsPastFormerRoundBudget(t *testing.T) {
	const n = 260
	prov := &scriptedStreamProvider{}
	var out bytes.Buffer
	s, root := suspendSess(t, prov, &out)
	for i := 0; i < n; i++ {
		p := filepath.Join(root, fmt.Sprintf("r%d.txt", i))
		_ = os.WriteFile(p, []byte(fmt.Sprintf("fact %d", i)), 0o644)
		in, _ := json.Marshal(map[string]string{"path": p})
		prov.steps = append(prov.steps, ok(wire.Response{Model: "sonnet", Blocks: []wire.Block{{Type: "tool_use", ID: fmt.Sprintf("r%d", i), Name: tools.ReadFile, Input: in}}}))
	}
	prov.steps = append(prov.steps,
		ok(textResp("enough gathered")),
		ok(wire.Response{Model: "sonnet", Blocks: []wire.Block{{Type: "tool_use", ID: "refl", Name: "record_reflection",
			Input: json.RawMessage(`{"sufficient":true,"decision":"synthesize"}`)}}}),
		ok(textResp(strings.Repeat("Research synthesis covering every fact gathered. ", 15))),
	)
	s.EnterResearch(context.Background(), "survey")
	msgs := []wire.Message{{Role: "user", Blocks: []wire.Block{wire.TextBlock("survey")}}}
	iters, completed, err := s.runLoop(context.Background(), s.planSpec("Subsystems: a").withMode("research"), &msgs)
	if err != nil || !completed || iters <= n {
		t.Fatalf("iters=%d completed=%v err=%v", iters, completed, err)
	}
	if !strings.Contains(out.String(), "Research synthesis") {
		t.Fatalf("no synthesis:\n%s", out.String())
	}
}

// Monitoring is judged by elapsed time: a slow check (a poll, a build, a
// test run) that returns the same output 200 times inside 25 minutes is
// waiting, not looping. Only after a long unchanged span is it nudged, then
// stopped.
func TestLoopGuardPollingIsTimeBased(t *testing.T) {
	var g loopGuard
	use := []wire.Block{{Type: "tool_use", ID: "p", Name: "bash", Input: json.RawMessage(`{"command":"sleep 7; gh run view 42 --json status"}`)}}
	res := []wire.Block{{Type: "tool_result", ToolUseID: "p", Content: `{"status":"in_progress"}`}}
	now := time.Now()
	for i := 0; i < 200; i++ {
		now = now.Add(7 * time.Second)
		if v, why := g.observeCtx(use, res, batchContext{dur: 7 * time.Second, now: now}); v != loopOK {
			t.Fatalf("poll %d (%.0f min) flagged: %s", i, now.Sub(now.Add(-time.Duration(i)*7*time.Second)).Minutes(), why)
		}
	}
	now = now.Add(pollNudgeAfter)
	if v, _ := g.observeCtx(use, res, batchContext{dur: 7 * time.Second, now: now}); v != loopNudge {
		t.Fatalf("unchanged for >30m: verdict %v, want nudge", v)
	}
	now = now.Add(pollStopAfter)
	if v, _ := g.observeCtx(use, res, batchContext{dur: 7 * time.Second, now: now}); v != loopStop {
		t.Fatalf("unchanged for >2h after the nudge: verdict %v, want stop", v)
	}
}

// Fast identical calls (no waiting) are still a spin and are caught quickly.
func TestLoopGuardFastSpinIsCaught(t *testing.T) {
	var g loopGuard
	use := []wire.Block{{Type: "tool_use", ID: "r", Name: "read_file", Input: json.RawMessage(`{"path":"a"}`)}}
	res := []wire.Block{{Type: "tool_result", ToolUseID: "r", Content: "same"}}
	var got []loopVerdict
	now := time.Now()
	for i := 0; i < 2*identicalRepeatLimit; i++ {
		now = now.Add(50 * time.Millisecond)
		v, _ := g.observeCtx(use, res, batchContext{dur: 20 * time.Millisecond, now: now})
		got = append(got, v)
	}
	if got[identicalRepeatLimit-1] != loopNudge || got[2*identicalRepeatLimit-1] != loopStop {
		t.Fatalf("verdicts = %v", got)
	}
}

// Verification after a state change is not a repeat: test → edit → test with
// the same failing output (a fix that didn't take yet) never trips the guard.
func TestLoopGuardStateChangeResetsEvidence(t *testing.T) {
	var g loopGuard
	test := []wire.Block{{Type: "tool_use", ID: "t", Name: "bash", Input: json.RawMessage(`{"command":"go test ./..."}`)}}
	fail := []wire.Block{{Type: "tool_result", ToolUseID: "t", Content: "FAIL TestX", IsError: true}}
	for i := 0; i < 50; i++ {
		edit := []wire.Block{{Type: "tool_use", ID: "e", Name: tools.EditFile, Input: json.RawMessage(fmt.Sprintf(`{"path":"x.go","old_string":"a%d","new_string":"a%d"}`, i, i+1))}}
		editOK := []wire.Block{{Type: "tool_result", ToolUseID: "e", Content: "ok"}}
		if v, why := g.observeCtx(edit, editOK, batchContext{mutated: changedState(edit, editOK)}); v != loopOK {
			t.Fatalf("edit %d flagged: %s", i, why)
		}
		if v, why := g.observeCtx(test, fail, batchContext{}); v != loopOK {
			t.Fatalf("re-test %d after an edit flagged: %s", i, why)
		}
	}
}

// Two consecutive 5-hour windows inside one task: each is waited out at its
// own reset and the work continues in order.
func TestSequentialFiveHourWindows(t *testing.T) {
	clk := useSimClock(t, false)
	prov := &scriptedStreamProvider{}
	var out bytes.Buffer
	s, root := suspendSess(t, prov, &out)
	path := filepath.Join(root, "f.txt")
	t0 := clk.Now()
	prov.steps = []step{
		fail(usageLimit(t0.Add(time.Hour), "5-hour")),
		ok(editResp("e1", path, "A\n", "A\nB\n")),
		fail(usageLimit(t0.Add(6*time.Hour), "5-hour")),
		ok(textResp("done")),
	}
	msgs := []wire.Message{{Role: "user", Blocks: []wire.Block{wire.TextBlock("go")}}}
	if _, completed, err := s.runLoop(context.Background(), promptSpec{mode: "chat"}, &msgs); err != nil || !completed {
		t.Fatalf("completed=%v err=%v", completed, err)
	}
	if resumes(out.String()) != 2 || clk.Now().Sub(t0) < 6*time.Hour {
		t.Fatalf("resumes=%d waited=%v", resumes(out.String()), clk.Now().Sub(t0))
	}
	if data, _ := os.ReadFile(path); string(data) != "A\nB\n" {
		t.Fatalf("file = %q", data)
	}
}

// A reset already in the past gets one short grace wait, not a long sleep or
// an immediate hammering retry.
func TestUsageLimitPastResetWaitsOnlyGrace(t *testing.T) {
	clk := useSimClock(t, false)
	prov := &scriptedStreamProvider{}
	s, _ := suspendSess(t, prov, io.Discard)
	prov.steps = []step{fail(usageLimit(clk.Now().Add(-10*time.Minute), "5-hour")), ok(textResp("ok"))}
	if _, err := s.complete(context.Background(), llm.MainLoop, wire.Request{Messages: []wire.Message{{Role: "user", Blocks: []wire.Block{wire.TextBlock("x")}}}}, 0, true); err != nil {
		t.Fatal(err)
	}
	if tot := clk.total(); tot != resetGrace {
		t.Fatalf("past reset waited %v, want %v", tot, resetGrace)
	}
}

// System sleep: the machine sleeps through the reset (the simulated clock
// jumps 3h on the first timer). Execution resumes on the first wall-clock
// check after wake instead of waiting out the remaining monotonic timer.
func TestUsageLimitSurvivesSystemSleep(t *testing.T) {
	clk := &sleepyClock{simClock: simClock{now: time.Now()}, jump: 3 * time.Hour}
	prev := suspendClock
	suspendClock = clk
	t.Cleanup(func() { suspendClock = prev })
	prov := &scriptedStreamProvider{}
	s, _ := suspendSess(t, prov, io.Discard)
	prov.steps = []step{fail(usageLimit(clk.Now().Add(time.Hour), "5-hour")), ok(textResp("ok"))}
	if _, err := s.complete(context.Background(), llm.MainLoop, wire.Request{Messages: []wire.Message{{Role: "user", Blocks: []wire.Block{wire.TextBlock("x")}}}}, 0, true); err != nil {
		t.Fatal(err)
	}
	if n := len(clk.waited()); n != 1 || prov.calls != 2 {
		t.Fatalf("timer checks=%d calls=%d — wake must resume at once", n, prov.calls)
	}
}

// sleepyClock: the first wait takes `jump` of wall time (the lid was closed).
type sleepyClock struct {
	simClock
	jump  time.Duration
	slept bool
}

func (c *sleepyClock) After(d time.Duration) <-chan time.Time {
	ch := c.simClock.After(d)
	c.mu.Lock()
	if !c.slept {
		c.slept = true
		c.now = c.now.Add(c.jump)
	}
	c.mu.Unlock()
	return ch
}

// cancelClock cancels the turn at the very moment the reset timer fires.
type cancelClock struct {
	simClock
	cancel context.CancelFunc
}

func (c *cancelClock) After(d time.Duration) <-chan time.Time {
	c.cancel()
	return c.simClock.After(d)
}

// Esc at the instant the reset arrives: nothing is called after it.
func TestCancelAtTheMomentOfResumption(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	clk := &cancelClock{simClock: simClock{now: time.Now()}, cancel: cancel}
	prev := suspendClock
	suspendClock = clk
	t.Cleanup(func() { suspendClock = prev })
	prov := &scriptedStreamProvider{}
	s, _ := suspendSess(t, prov, io.Discard)
	prov.steps = []step{fail(usageLimit(clk.Now().Add(time.Second), "5-hour")), ok(textResp("never"))}
	_, err := s.complete(ctx, llm.MainLoop, wire.Request{Messages: []wire.Message{{Role: "user", Blocks: []wire.Block{wire.TextBlock("x")}}}}, 0, true)
	if !errors.Is(err, context.Canceled) || prov.calls != 1 {
		t.Fatalf("err=%v calls=%d — a cancel at resume time must not issue the call", err, prov.calls)
	}
}

// Esc during the resumed call: the turn ends as interrupted and the tool the
// resumed call would have produced never runs.
func TestCancelDuringResumedCall(t *testing.T) {
	clk := useSimClock(t, false)
	ctx, cancel := context.WithCancel(context.Background())
	prov := &scriptedStreamProvider{}
	var out bytes.Buffer
	s, root := suspendSess(t, prov, &out)
	path := filepath.Join(root, "f.txt")
	prov.steps = []step{
		fail(usageLimit(clk.Now().Add(time.Hour), "5-hour")),
		func(wire.Request, wire.StreamHandler) (wire.Response, error) {
			cancel()
			return wire.Response{}, context.Canceled
		},
		ok(editResp("e1", path, "A\n", "A\nZ\n")),
	}
	msgs := []wire.Message{{Role: "user", Blocks: []wire.Block{wire.TextBlock("go")}}}
	if _, completed, _ := s.runLoop(ctx, promptSpec{mode: "chat"}, &msgs); completed {
		t.Fatal("cancelled turn completed")
	}
	if data, _ := os.ReadFile(path); string(data) != "A\n" || prov.calls != 2 {
		t.Fatalf("file=%q calls=%d", data, prov.calls)
	}
	if !strings.Contains(out.String(), "interrupted") {
		t.Fatalf("no interrupted line:\n%s", out.String())
	}
}

// A suspension marker whose history ends on an assistant reply has nothing
// outstanding: reopening makes no automatic inference call and clears it.
func TestNoOutstandingWorkMeansNoAutomaticCall(t *testing.T) {
	root := t.TempDir()
	s := newSess(openTestStore(t), &scriptedStreamProvider{}, root, "sonnet", permissions.ModeAllowAll, io.Discard)
	s.sessionID = "sess_done"
	s.persistTranscript(&ChatState{messages: []wire.Message{
		{Role: "user", Blocks: []wire.Block{wire.TextBlock("q")}},
		{Role: "assistant", Blocks: []wire.Block{wire.TextBlock("answered")}},
	}})
	b, _ := json.Marshal(suspendedMarker{SessionID: "sess_done", ResetAt: time.Now().Add(time.Hour), Notice: "x"})
	_ = os.WriteFile(suspendedPath(root, "sess_done"), b, 0o644)

	prov := &scriptedStreamProvider{}
	s2 := newSess(openTestStore(t), prov, root, "sonnet", permissions.ModeAllowAll, io.Discard)
	s2.SetResume("sess_done")
	s2.StartChat(context.Background())
	defer s2.EndChat(context.Background())
	if _, pending := s2.PendingLimitResume(); pending || prov.calls != 0 {
		t.Fatalf("pending=%v calls=%d — nothing outstanding must mean no automatic call", pending, prov.calls)
	}
	if _, ok := loadSuspendedMarker(root, "sess_done"); ok {
		t.Fatal("stale marker not cleared")
	}
}
