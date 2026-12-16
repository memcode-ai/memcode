package vxui

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	vaxis "github.com/memcode-ai/vaxis"

	"github.com/memcode-ai/memcode/internal/wire"
)

// bindingRecorder answers like the plan fake and records the binding every
// request carried, by purpose. Two sources serve every model; like the real
// provider, a selection without a source binds the preferred one (the
// subscription), and the selector shows each model once with no source.
type bindingRecorder struct {
	mu   sync.Mutex
	seen map[string][]wire.ExecutionBinding
}

func (p *bindingRecorder) Complete(_ context.Context, r wire.Request) (wire.Response, error) {
	p.mu.Lock()
	if p.seen == nil {
		p.seen = map[string][]wire.ExecutionBinding{}
	}
	var b wire.ExecutionBinding
	if r.Binding != nil {
		b = *r.Binding
	}
	p.seen[r.Purpose] = append(p.seen[r.Purpose], b)
	p.mu.Unlock()
	text := "PLANTEXT step one"
	if r.Purpose == "advisor" {
		text = "ADVICE from " + r.Pin
	}
	return wire.Response{StopReason: "end_turn", Blocks: []wire.Block{{Type: "text", Text: text}}}, nil
}

func (p *bindingRecorder) NewExecutionBinding(model, source string) (wire.ExecutionBinding, error) {
	return fakeBinding(model, source), nil
}

func (p *bindingRecorder) DefaultExecutionBinding(model string) (wire.ExecutionBinding, error) {
	return fakeBinding(model, p.ServingSources(model)[0]), nil
}

// Preferred first, as the real provider orders them: the subscription, then the gateway.
func (p *bindingRecorder) ServingSources(string) []string { return []string{"claude-sub", "gateway"} }

func (p *bindingRecorder) bindings(purpose string) []wire.ExecutionBinding {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]wire.ExecutionBinding(nil), p.seen[purpose]...)
}

// /advisor with no model opens the shared selector; Escape cancels without
// asking anyone or changing anything.
func TestAdvisorSelectorEscapeCancels(t *testing.T) {
	prov := &bindingRecorder{}
	st, be, runner := newPlanRunner(t, prov)
	before, _ := st.w.sess.ExecutionBinding()
	st.advisorSlash("is this sound?")
	pumpUntil(t, be, runner, func() bool { return st.modelPicking })
	if st.modelPickPurpose != pickAdvisor || st.advisorQuestion != "is this sound?" {
		t.Fatalf("purpose=%q question=%q", st.modelPickPurpose, st.advisorQuestion)
	}
	runner.HandleEvent(vaxis.Key{Keycode: vaxis.KeyEsc}, time.Now())
	pumpUntil(t, be, runner, func() bool { return !st.modelPicking })
	if st.modelPickPurpose != "" {
		t.Fatalf("purpose survived Escape: %q", st.modelPickPurpose)
	}
	if got := prov.bindings("advisor"); len(got) != 0 {
		t.Fatalf("Escape still asked the advisor: %+v", got)
	}
	if after, _ := st.w.sess.ExecutionBinding(); after != before {
		t.Fatalf("Escape changed the session binding: %+v -> %+v", before, after)
	}
}

// Enter on a selector row runs the advisor on that model, bound to the
// preferred source resolved internally (the subscription), on its own
// advisor-scoped binding; the session's binding is untouched.
func TestAdvisorSelectorBindsTheSelectedRow(t *testing.T) {
	prov := &bindingRecorder{}
	st, be, runner := newPlanRunner(t, prov)
	before, hadBinding := st.w.sess.ExecutionBinding()
	st.advisorSlash("")
	pumpUntil(t, be, runner, func() bool { return st.modelPicking && len(st.modelEntries) > 1 })
	pick, opusRows := -1, 0
	for i, e := range st.modelEntries {
		if e.label == "opus" {
			opusRows++
			pick = i
		}
	}
	if opusRows != 1 {
		t.Fatalf("opus rows = %d: want each model exactly once", opusRows)
	}
	st.SetState(func() { st.modelNav.sel = pick })
	runner.HandleEvent(vaxis.Key{Keycode: vaxis.KeyEnter}, time.Now())
	pumpUntil(t, be, runner, func() bool { return strings.Contains(be.recorded(), "ADVICE from opus") })
	got := prov.bindings("advisor")
	if len(got) != 1 || got[0].Model != "opus" || got[0].Source != "claude-sub" || got[0].Scope != "advisor" {
		t.Fatalf("advisor bindings = %+v, want opus on claude-sub, advisor scope", got)
	}
	if after, has := st.w.sess.ExecutionBinding(); has != hadBinding || after != before {
		t.Fatalf("the advisor changed the session binding: %+v -> %+v", before, after)
	}
}

// /advisor <model> <source> <question> binds directly; the question is the rest.
func TestAdvisorDirectModelAndSource(t *testing.T) {
	prov := &bindingRecorder{}
	st, be, runner := newPlanRunner(t, prov)
	st.advisorSlash("sonnet claude-sub what next?")
	pumpUntil(t, be, runner, func() bool { return strings.Contains(be.recorded(), "ADVICE from sonnet") })
	got := prov.bindings("advisor")
	if len(got) != 1 || got[0].Source != "claude-sub" || got[0].Model != "sonnet" {
		t.Fatalf("advisor bindings = %+v", got)
	}
}

// "Review with another model" uses the same selector and an operation-scoped
// review binding for exactly the selected row.
func TestReviewSelectorBindsTheSelectedRow(t *testing.T) {
	prov := &bindingRecorder{}
	st, be, runner := newPlanRunner(t, prov)
	before, hadBinding := st.w.sess.ExecutionBinding()
	st.openModelSelector(pickReview)
	pumpUntil(t, be, runner, func() bool { return st.modelPicking && len(st.modelEntries) > 1 })
	pick := -1
	for i, e := range st.modelEntries {
		if e.label == "sonnet" {
			pick = i
		}
	}
	if pick < 0 {
		t.Fatal("no sonnet row")
	}
	st.SetState(func() { st.modelNav.sel = pick })
	runner.HandleEvent(vaxis.Key{Keycode: vaxis.KeyEnter}, time.Now())
	pumpUntil(t, be, runner, func() bool { return len(prov.bindings("review")) > 0 && !st.busy() })
	for _, b := range prov.bindings("review") {
		if b.Model != "sonnet" || b.Source != "claude-sub" || b.Scope != "review" {
			t.Fatalf("review binding = %+v, want sonnet on claude-sub, review scope", b)
		}
	}
	if after, has := st.w.sess.ExecutionBinding(); has != hadBinding || after != before {
		t.Fatalf("the review changed the session binding: %+v -> %+v", before, after)
	}
}
