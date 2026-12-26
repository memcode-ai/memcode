package engine

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"

	"github.com/memcode-ai/memcode/engine/wire"
)

func uses(names ...string) (out []wire.Block) {
	for i, n := range names {
		out = append(out, wire.Block{Type: "tool_use", ID: string(rune('a' + i)), Name: n})
	}
	return out
}

func ran(_ context.Context, u wire.Block) wire.Block {
	return wire.Block{Type: "tool_result", ToolUseID: u.ID, Content: "ran " + u.Name}
}

// Reads overlap (each waits for the other); results keep request order.
func TestDispatchRunsReadsConcurrentlyInRequestOrder(t *testing.T) {
	var both sync.WaitGroup
	both.Add(2)
	d := Dispatcher{Limit: 2, Parallel: func(n string) bool { return n == "read" }, Run: func(ctx context.Context, u wire.Block) wire.Block {
		if u.Name == "read" {
			both.Done()
			both.Wait()
		}
		return ran(ctx, u)
	}}
	got := d.Dispatch(context.Background(), uses("read", "read", "write"))
	if len(got) != 3 || got[0].ToolUseID != "a" || got[1].ToolUseID != "b" || got[2].Content != "ran write" {
		t.Fatalf("results = %+v", got)
	}
}

func TestDispatchStopsTheRestOfABatch(t *testing.T) {
	stopped := false
	d := Dispatcher{Run: ran,
		Skip:  func() (string, bool) { return "stopped", stopped },
		After: func(_, _ wire.Block, _ bool) { stopped = true },
	}
	got := d.Dispatch(context.Background(), uses("write", "write"))
	if got[0].Content != "ran write" || got[1].Content != "stopped" || !got[1].IsError {
		t.Fatalf("results = %+v", got)
	}
}

func TestDispatchDoesNotRunAnUnrecordedCall(t *testing.T) {
	d := Dispatcher{
		Run:    func(context.Context, wire.Block) wire.Block { t.Fatal("ran"); return wire.Block{} },
		Before: func(wire.Block) error { return errors.New("disk full") },
	}
	got := d.Dispatch(context.Background(), uses("write"))
	if !got[0].IsError || !strings.HasPrefix(got[0].Content, "aborted:") {
		t.Fatalf("results = %+v", got)
	}
}
