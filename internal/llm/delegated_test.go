package llm

import (
	"context"
	"errors"
	"testing"

	"github.com/memcode-ai/memcode/internal/wire"
)

// A fork on an operation-scoped binding serves that binding for EVERY call,
// and nothing can vary the model per invocation; the parent keeps serving the
// session's model.
func TestBoundForkServesEveryCallAndLeavesPrimaryAlone(t *testing.T) {
	p := &scriptedProv{}
	parent := pinnedRunner(p, prodInfo(nil), "opus")
	delegated := forkBound(t, parent, "haiku", "advisor")

	// Several delegated calls, of different purposes: all one model.
	for _, purpose := range []Purpose{Agent, Explore, MainLoop} {
		if _, err := delegated.Complete(context.Background(), purpose, userReq("work")); err != nil {
			t.Fatalf("%s: %v", purpose, err)
		}
	}
	for i := 0; i < 3; i++ {
		if p.requested[i] != "haiku" {
			t.Fatalf("delegated call %d ran on %q, want the delegated pin (haiku); all: %v", i, p.requested[i], p.requested)
		}
	}

	// The parent is untouched — the user's own model still serves their turns.
	if _, err := parent.Complete(context.Background(), MainLoop, userReq("mine")); err != nil {
		t.Fatal(err)
	}
	if p.requested[3] != "opus" {
		t.Fatalf("the parent ran on %q, want the primary (opus)", p.requested[3])
	}
	if parent.pin != "opus" {
		t.Fatalf("the parent's pin is now %q — a delegated pin must not leak upward", parent.pin)
	}
}

// A bound fork's capability gaps and provider failures follow exactly the same
// rules as anyone else's: refuse on a capability gap, and retry the same model
// on a provider error. It buys no special routing.
func TestBoundForkKeepsNormalFailureSemantics(t *testing.T) {
	// Capability gap: refuse, touch no provider, name the fix.
	p := &scriptedProv{}
	req := userReq("look")
	req.Messages[0].Blocks = append(req.Messages[0].Blocks, wire.ImageBlock("image/png", []byte{1}))
	worker := forkBound(t, pinnedRunner(p, prodInfo(nil), "opus"), blindPin(t), "review")
	_, err := worker.Complete(context.Background(), Agent, req)
	if err == nil {
		t.Fatal("a vision-less delegated pin must refuse an image turn")
	}
	if len(p.requested) != 0 {
		t.Fatalf("a refused delegated turn must reach no provider, got %v", p.requested)
	}

	// Provider failure: the same model is retried, and nothing else is tried.
	p2 := &scriptedProv{failOnce: map[string]error{"glm-5p2": errors.New("http 500: boom")}}
	worker2 := forkBound(t, pinnedRunner(p2, prodInfo(nil), "opus"), "glm-5p2", "review")
	if _, err := worker2.Complete(context.Background(), Agent, userReq("work")); err != nil {
		t.Fatalf("a retry of the same model must rescue a delegated worker too: %v", err)
	}
	if len(p2.requested) != 2 || p2.requested[0] != "glm-5p2" || p2.requested[1] != "glm-5p2" {
		t.Fatalf("delegated calls = %v, want [glm-5p2 glm-5p2]", p2.requested)
	}
}
