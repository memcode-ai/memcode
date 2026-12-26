package engine

import (
	"context"
	"sync"

	"github.com/memcode-ai/memcode/engine/wire"
)

// Dispatcher runs one batch of tool calls. Calls with no side effects run
// concurrently; everything else runs one at a time, in order. Results come back
// in request order, one per call, whether or not the call ran.
type Dispatcher struct {
	// Parallel reports that a tool has no side effects. nil means none do.
	Parallel func(name string) bool
	// Limit caps concurrent calls; less than 1 means 1.
	Limit int
	// Run executes one call.
	Run func(ctx context.Context, use wire.Block) wire.Block

	// The rest are optional.

	// Skip is asked before each call. A reason means do not run it.
	Skip func() (reason string, skip bool)
	// Before runs ahead of a side-effecting call, so it can be recorded first.
	// An error means the call is not run.
	Before func(use wire.Block) error
	// After runs once a call has its result. serial marks a side-effecting one.
	After func(use, result wire.Block, serial bool)
	// Track brackets each call that runs.
	Track func(ctx context.Context, name string) (context.Context, func())
}

// Dispatch runs uses and returns their tool results.
func (d Dispatcher) Dispatch(ctx context.Context, uses []wire.Block) []wire.Block {
	results := make([]wire.Block, len(uses))
	slots := make(chan struct{}, max(d.Limit, 1))
	var wg sync.WaitGroup
	for i, u := range uses {
		// Checked between calls: when the user stops the turn while answering
		// for one call, the rest of the batch must not run. Every tool_use still
		// gets a result.
		reason, skip := "", false
		if d.Skip != nil {
			reason, skip = d.Skip()
		}
		if !skip && ctx.Err() != nil {
			reason, skip = "skipped — the turn was cancelled", true
		}
		if skip {
			results[i] = errorResult(u, reason)
			continue
		}
		if d.Parallel == nil || !d.Parallel(u.Name) {
			if d.Before != nil {
				if err := d.Before(u); err != nil {
					results[i] = errorResult(u, "aborted: pre-dispatch checkpoint failed before executing side-effecting tool")
					continue
				}
			}
			callCtx, end := d.track(ctx, u.Name)
			results[i] = d.Run(callCtx, u)
			end()
			if d.After != nil {
				d.After(u, results[i], true)
			}
			continue
		}
		callCtx, end := d.track(ctx, u.Name)
		wg.Go(func() {
			defer end()
			select {
			case slots <- struct{}{}:
				defer func() { <-slots }()
			case <-callCtx.Done():
				results[i] = errorResult(u, "cancelled before execution: "+callCtx.Err().Error())
				return
			}
			results[i] = d.Run(callCtx, u)
			if d.After != nil {
				d.After(u, results[i], false)
			}
		})
	}
	wg.Wait()
	return results
}

func (d Dispatcher) track(ctx context.Context, name string) (context.Context, func()) {
	if d.Track == nil {
		return ctx, func() {}
	}
	return d.Track(ctx, name)
}

func errorResult(u wire.Block, msg string) wire.Block {
	return wire.Block{Type: "tool_result", ToolUseID: u.ID, Content: msg, ContentBlocks: []wire.Block{wire.TextBlock(msg)}, IsError: true}
}
