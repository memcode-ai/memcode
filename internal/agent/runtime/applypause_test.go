package runtime

import (
	"context"
	"io"
	"path/filepath"
	"testing"

	"github.com/memcode-ai/memcode/internal/agent/permissions"
	"github.com/memcode-ai/memcode/internal/store"
	"github.com/memcode-ai/memcode/internal/todos"
	"github.com/memcode-ai/memcode/internal/wire"
)

func TestClassifyRemaining(t *testing.T) {
	l := todos.List{
		{Status: todos.StatusDone}, {Status: todos.StatusSkipped},
		{Status: todos.StatusBlocked}, {Status: todos.StatusActive}, {Status: todos.StatusPending},
	}
	if r := classifyRemaining(l, 0); r.actionable != 2 || r.blocked != 1 || r.waiting != 0 {
		t.Fatalf("no jobs: %+v", r)
	}
	if r := classifyRemaining(l, 1); r.actionable != 1 || r.blocked != 1 || r.waiting != 1 {
		t.Fatalf("job running: %+v", r)
	}
}

// An apply turn whose remaining steps are only blocked (awaiting the user) ends
// after the model's report: no forced continuation, one model call. This is the
// session that re-prompted a finished plan because a blocked item and a step
// waiting on a background test counted as "pending".
func TestApplyPausesOnBlockedSteps(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	calls := 0
	prov := provFunc(func(r wire.Request) wire.Response {
		calls++
		return wire.Response{StopReason: "end_turn", Blocks: []wire.Block{wire.TextBlock("Done; step 3 needs your approval.")}}
	})
	s := newSess(st, prov, t.TempDir(), "opus", permissions.ModeAllowAll, io.Discard)
	armApplyForTest(s, "1. a\n2. b\n3. c")
	s.todosMu.Lock()
	s.todos = todos.List{{Title: "a", Status: todos.StatusDone}, {Title: "b", Status: todos.StatusDone}, {Title: "c", Status: todos.StatusBlocked}}
	s.todosMu.Unlock()
	msgs := []wire.Message{{Role: "user", Blocks: []wire.Block{wire.TextBlock(applyExecuteInstruction)}}}
	if _, _, err := s.runLoop(ctx, promptSpec{mode: "exec"}, &msgs); err != nil {
		t.Fatal(err)
	}
	if calls != 1 {
		t.Fatalf("model called %d times; a plan waiting only on the user must go idle after one", calls)
	}

	// A genuinely pending step still drives the loop on.
	calls = 0
	s2 := newSess(st, prov, t.TempDir(), "opus", permissions.ModeAllowAll, io.Discard)
	armApplyForTest(s2, "1. a\n2. b")
	s2.todosMu.Lock()
	s2.todos = todos.List{{Title: "a", Status: todos.StatusDone}, {Title: "b", Status: todos.StatusPending}}
	s2.todosMu.Unlock()
	msgs = []wire.Message{{Role: "user", Blocks: []wire.Block{wire.TextBlock(applyExecuteInstruction)}}}
	_, _, _ = s2.runLoop(ctx, promptSpec{mode: "exec"}, &msgs)
	if calls < 2 {
		t.Fatalf("a pending step must be continued; model called %d times", calls)
	}
}
