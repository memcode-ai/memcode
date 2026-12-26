// Package engine is the agent loop shared by every memcode product. It calls
// the model, runs the tools the model asks for and repeats until the model
// stops. It reads no environment, files or globals: everything a product
// decides or owns reaches it through Host.
package engine

import (
	"context"
	"errors"
	"time"

	"github.com/memcode-ai/memcode/engine/wire"
)

// maxOverflowRetries bounds compact-and-retry when a prompt overflows the
// model's window.
const maxOverflowRetries = 2

// Host is one conversation's side of the loop.
type Host interface {
	// Call sends the conversation to the model. It may compact *messages first.
	Call(ctx context.Context, messages *[]wire.Message) (wire.Response, error)
	// Compact shrinks a conversation that overflowed the model's window,
	// describing what it did. ok is false when nothing could be removed.
	Compact(ctx context.Context, messages *[]wire.Message) (what string, ok bool)
	// Failed handles a model call that will not be retried. A nil error means
	// the host has already told the user.
	Failed(ctx context.Context, err error) error
	// Steer takes anything the user added while the model was working. note is
	// "" when there is nothing; delivered runs once the note is in *messages.
	Steer() (note string, delivered func(messages []wire.Message))
	// Finish handles a reply with no tool calls, after steering. Returning
	// again=true continues the loop; the host has then added to *messages.
	Finish(ctx context.Context, messages *[]wire.Message, resp wire.Response) (again, completed bool, err error)
	// Execute runs one batch of tool calls and returns their results in request
	// order. An error means nothing was run.
	Execute(ctx context.Context, messages []wire.Message, uses []wire.Block) (results []wire.Block, mutated bool, err error)
	// Executed runs after the results are in the conversation.
	Executed(ctx context.Context, messages []wire.Message, resp wire.Response) error
	// Stalled reports loop-guard evidence. stop is true the second time, when
	// the turn ends; the error is what Run returns then.
	Stalled(why string, stop bool) error
	// Continue runs before the next model call. done ends the turn.
	Continue(ctx context.Context, messages *[]wire.Message) (done, completed bool, err error)
	// Notify reports something the engine did on its own.
	Notify(Event)
}

// Event is something the engine did that the user should be able to see.
type Event struct {
	Kind  EventKind
	Name  string // the tool named by a leaked call
	Round int    // which recovery attempt this is
	Text  string // what compaction removed
}

// EventKind names an Event.
type EventKind int

const (
	// EventOverflowRecovered: the prompt overflowed, was compacted, and is being retried.
	EventOverflowRecovered EventKind = iota
	// EventToolLeak: a tool call arrived as text and the model was asked to re-issue it.
	EventToolLeak
)

// Turn is the state of one run of the loop.
type Turn struct {
	// Guard may be shared by nested runs of one user turn; nil gets a new one.
	Guard *LoopGuard
	// Iteration counts model calls. Set it before Run to continue a count.
	Iteration int

	leakRounds int
}

// Run drives the model and tools until the model stops or the turn is ended.
// There is no iteration or tool-call budget: the loop guard stops stalls on
// evidence. completed reports whether the work finished rather than was cut off.
func (t *Turn) Run(ctx context.Context, h Host, messages *[]wire.Message) (completed bool, err error) {
	overflowRetries := 0
	if t.Guard == nil {
		t.Guard = &LoopGuard{}
	}
	if t.Iteration == 0 {
		t.Iteration = 1
	}
	for ; ; t.Iteration++ {
		resp, err := h.Call(ctx, messages)
		if err != nil {
			// The failed call appended nothing, so *messages still ends on a
			// complete turn and is safe to compact and resend.
			if ctx.Err() == nil && errors.Is(err, wire.ErrContextOverflow) && overflowRetries < maxOverflowRetries {
				overflowRetries++
				if what, ok := h.Compact(ctx, messages); ok {
					h.Notify(Event{Kind: EventOverflowRecovered, Text: what, Round: overflowRetries})
					continue
				}
			}
			return false, h.Failed(ctx, err)
		}
		uses := resp.ToolUses()
		if len(uses) == 0 {
			if t.leakRounds < maxToolLeakRounds {
				if name := detectLeakedToolCall(resp.Text()); name != "" {
					t.leakRounds++
					h.Notify(Event{Kind: EventToolLeak, Name: name, Round: t.leakRounds})
					*messages = append(*messages,
						wire.Message{Role: "assistant", Blocks: resp.Blocks},
						wire.Message{Role: "user", Blocks: []wire.Block{wire.TextBlock(toolLeakNudge)}})
					continue
				}
			}
			// Steering that arrived during the call is delivered before an
			// out-of-date reply is treated as final.
			if note, delivered := h.Steer(); note != "" {
				*messages = append(*messages,
					wire.Message{Role: "assistant", Blocks: NonEmptyAssistant(resp.Blocks)},
					wire.Message{Role: "user", Blocks: []wire.Block{{Type: "text", Text: note}}})
				delivered(*messages)
				continue
			}
			again, completed, err := h.Finish(ctx, messages, resp)
			if again {
				continue
			}
			return completed, err
		}

		*messages = append(*messages, wire.Message{Role: "assistant", Blocks: resp.Blocks})
		start := time.Now()
		results, mutated, err := h.Execute(ctx, *messages, uses)
		if err != nil {
			*messages = (*messages)[:len(*messages)-1]
			return false, err
		}
		batch := Batch{Duration: time.Since(start), Mutated: mutated, Now: time.Now()}
		*messages = append(*messages, wire.Message{Role: "user", Blocks: results})
		if err := h.Executed(ctx, *messages, resp); err != nil {
			return false, err
		}

		switch verdict, why := t.Guard.ObserveBatch(uses, results, batch); verdict {
		case LoopNudge:
			*messages = AppendUserTurn(*messages, []wire.Block{{Type: "text", Text: loopNudgeText(why)}})
			_ = h.Stalled(why, false)
		case LoopStop:
			return false, h.Stalled(why, true)
		}

		if done, completed, err := h.Continue(ctx, messages); done {
			return completed, err
		}
	}
}
