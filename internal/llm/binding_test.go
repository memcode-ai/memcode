package llm

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/memcode-ai/memcode/internal/wire"
)

func TestBoundRunnerUsesSelectedModelForEveryPurpose(t *testing.T) {
	p := &scriptedProv{}
	r := pinnedRunner(p, prodInfo(nil), "opus")
	b := wire.ExecutionBinding{ContextID: "ctx", Model: "opus", Provider: "anthropic", Source: "test", Account: "account", WireModel: "wire", Destination: "https://example.invalid"}
	if err := r.SetExecutionBinding(b); err != nil {
		t.Fatal(err)
	}
	for _, purpose := range []Purpose{MainLoop, Synth, Reflect, Compact, Explore, Agent, Learn, Predict, Classify, Shrinkwrap} {
		if _, err := r.Complete(context.Background(), purpose, userReq("hi")); err != nil {
			t.Fatalf("%s: %v", purpose, err)
		}
	}
	for _, model := range p.requested {
		if model != "opus" {
			t.Fatalf("bound request used %q, want opus", model)
		}
	}
}

func TestExecutionBindingForkIsCopiedAndOnlyExplicitSelectionReplacesIt(t *testing.T) {
	r := NewRunner(&scriptedProv{})
	b := wire.ExecutionBinding{ContextID: "ctx", Model: "sol", Provider: "openai", Source: "codex", Account: "account", WireModel: "wire", Destination: "https://example.invalid"}
	if err := r.SetExecutionBinding(b); err != nil {
		t.Fatal(err)
	}
	b.Account = "changed"
	fork := r.Fork()
	got, ok := fork.ExecutionBinding()
	if !ok || got.Account != "account" {
		t.Fatalf("fork did not inherit copied binding: %+v", got)
	}
	got.Account = "changed again"
	if original, _ := r.ExecutionBinding(); original.Account != "account" {
		t.Fatal("binding was mutable through returned value")
	}
	// An operation the user bound separately (plan review) rides its own
	// binding, never the parent's — and the parent keeps its own.
	opFork, err := r.ForkWithBinding(wire.ExecutionBinding{ContextID: "op", Scope: "review", Model: "other", Provider: "p", Source: "gateway", WireModel: "other", Destination: "https://example.invalid"})
	if err != nil {
		t.Fatal(err)
	}
	if got, ok := opFork.ExecutionBinding(); !ok || got.Model != "other" || got.Scope != "review" || opFork.pin != "other" {
		t.Fatalf("operation fork binding = %+v", got)
	}
	if _, err := r.ForkWithBinding(wire.ExecutionBinding{Model: "incomplete"}); err == nil {
		t.Fatal("an incomplete operation binding was accepted")
	}
	// Re-selecting the bound model keeps the binding; selecting another model
	// is explicit and replaces it — on the fork only.
	fork.SetPin("sol")
	if inherited, ok := fork.ExecutionBinding(); !ok || inherited.ContextID != "ctx" {
		t.Fatal("re-selecting the bound model dropped the binding")
	}
	fork.SetPin("other")
	if _, ok := fork.ExecutionBinding(); ok || fork.pin != "other" {
		t.Fatal("an explicit model selection must replace the fork's binding")
	}
	if original, ok := r.ExecutionBinding(); !ok || original.Model != "sol" {
		t.Fatal("fork selection altered the parent binding")
	}
	if _, ok := r.ExecutionBinding(); !ok {
		t.Fatal("fork change altered parent binding")
	}
}

// binderProv is a scriptedProv that can bind, recording each derivation and
// the binding every request carried.
type binderProv struct {
	scriptedProv
	derived  int
	bindings []string
}

func (p *binderProv) NewExecutionBinding(model, source string) (wire.ExecutionBinding, error) {
	return wire.ExecutionBinding{}, fmt.Errorf("not used")
}

func (p *binderProv) ServingSources(string) []string { return []string{"claude-sub"} }

func (p *binderProv) DefaultExecutionBinding(model string) (wire.ExecutionBinding, error) {
	p.derived++
	return wire.ExecutionBinding{ContextID: fmt.Sprintf("ctx-%d", p.derived), Model: model, Provider: "anthropic",
		Source: "claude-sub", WireModel: model, Destination: "https://example.invalid"}, nil
}

func (p *binderProv) Complete(ctx context.Context, r wire.Request) (wire.Response, error) {
	if r.Binding == nil {
		return wire.Response{}, errors.New("unbound request reached the provider")
	}
	p.bindings = append(p.bindings, r.Binding.ContextID)
	return p.scriptedProv.Complete(ctx, r)
}

// A pinned runner binds ONCE and every request — every purpose, and every
// fork — carries that same binding. Re-selecting a model rebinds.
func TestRunnerDerivesBindingOnceAndForksShareIt(t *testing.T) {
	p := &binderProv{}
	r := pinnedRunner(&p.scriptedProv, prodInfo(nil), "opus")
	r.prov = p
	for _, purpose := range []Purpose{MainLoop, Classify, Compact} {
		if _, err := r.Complete(context.Background(), purpose, userReq("hi")); err != nil {
			t.Fatalf("%s: %v", purpose, err)
		}
	}
	if _, err := r.Fork().Complete(context.Background(), Agent, userReq("hi")); err != nil {
		t.Fatal(err)
	}
	if p.derived != 1 {
		t.Fatalf("derived %d bindings, want 1", p.derived)
	}
	for _, id := range p.bindings {
		if id != "ctx-1" {
			t.Fatalf("bindings = %v, want ctx-1 throughout", p.bindings)
		}
	}
	r.SetPin("sonnet")
	if _, err := r.Complete(context.Background(), MainLoop, userReq("hi")); err != nil {
		t.Fatal(err)
	}
	if b, ok := r.ExecutionBinding(); !ok || b.Model != "sonnet" || p.derived != 2 {
		t.Fatalf("after /model: binding %+v, derived %d", b, p.derived)
	}
}

// A persisted binding that cannot be honored refuses every call until the user
// selects again; it never continues on a re-derived source.
func TestRefuseUntilSelected(t *testing.T) {
	p := &binderProv{}
	r := pinnedRunner(&p.scriptedProv, prodInfo(nil), "opus")
	r.prov = p
	r.RefuseUntilSelected(errors.New("saved source gone"))
	if _, err := r.Complete(context.Background(), MainLoop, userReq("hi")); err == nil {
		t.Fatal("call accepted while refusing")
	}
	if len(p.requested) != 0 || p.derived != 0 {
		t.Fatalf("refused call reached the provider: %v (derived %d)", p.requested, p.derived)
	}
	r.SetPin("opus")
	if _, err := r.Complete(context.Background(), MainLoop, userReq("hi")); err != nil {
		t.Fatalf("after reselect: %v", err)
	}
}
