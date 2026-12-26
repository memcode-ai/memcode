package engine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"testing"

	"github.com/memcode-ai/memcode/engine/wire"
)

// fakeHost replays scripted replies and records what the loop asked of it.
type fakeHost struct {
	replies []wire.Response
	errs    []error // consumed before replies
	result  string
	steer   string

	executed int
	compacts int
	stalls   []bool
}

func (h *fakeHost) Call(context.Context, *[]wire.Message) (wire.Response, error) {
	if len(h.errs) > 0 {
		err := h.errs[0]
		h.errs = h.errs[1:]
		return wire.Response{}, err
	}
	r := h.replies[0]
	if len(h.replies) > 1 {
		h.replies = h.replies[1:]
	}
	return r, nil
}
func (h *fakeHost) Compact(context.Context, *[]wire.Message) (string, bool) {
	h.compacts++
	return "compacted", true
}
func (h *fakeHost) Failed(_ context.Context, err error) error { return err }
func (h *fakeHost) Steer() (string, func([]wire.Message)) {
	note := h.steer
	h.steer = ""
	return note, func([]wire.Message) {}
}
func (h *fakeHost) Finish(_ context.Context, m *[]wire.Message, r wire.Response) (bool, bool, error) {
	*m = append(*m, wire.Message{Role: "assistant", Blocks: NonEmptyAssistant(r.Blocks)})
	return false, true, nil
}
func (h *fakeHost) Execute(_ context.Context, _ []wire.Message, uses []wire.Block) ([]wire.Block, bool, error) {
	h.executed++
	out := make([]wire.Block, len(uses))
	for i, u := range uses {
		out[i] = wire.Block{Type: "tool_result", ToolUseID: u.ID, Content: h.result}
	}
	return out, false, nil
}
func (h *fakeHost) Executed(context.Context, []wire.Message, wire.Response) error { return nil }
func (h *fakeHost) Stalled(why string, stop bool) error {
	h.stalls = append(h.stalls, stop)
	if stop {
		return errors.New(why)
	}
	return nil
}
func (h *fakeHost) Continue(context.Context, *[]wire.Message) (bool, bool, error) {
	return false, false, nil
}
func (h *fakeHost) Notify(Event) {}

func toolReply(id string) wire.Response {
	return wire.Response{Blocks: []wire.Block{{Type: "tool_use", ID: id, Name: "lookup", Input: json.RawMessage(`{}`)}}}
}

func textReply(s string) wire.Response { return wire.Response{Blocks: []wire.Block{wire.TextBlock(s)}} }

func roles(m []wire.Message) (out string) {
	for _, x := range m {
		out += x.Role[:1]
	}
	return out
}

func TestRunToolsThenAnswer(t *testing.T) {
	h := &fakeHost{replies: []wire.Response{toolReply("a"), textReply("done")}, result: "42"}
	msgs := []wire.Message{{Role: "user", Blocks: []wire.Block{wire.TextBlock("q")}}}
	turn := &Turn{}
	completed, err := turn.Run(context.Background(), h, &msgs)
	if err != nil || !completed || h.executed != 1 || turn.Iteration != 2 || roles(msgs) != "uaua" {
		t.Fatalf("completed=%v err=%v executed=%d iteration=%d roles=%s", completed, err, h.executed, turn.Iteration, roles(msgs))
	}
}

func TestRunCompactsOnOverflowButNotForever(t *testing.T) {
	over := wire.ErrContextOverflow
	h := &fakeHost{errs: []error{over, over, over}, replies: []wire.Response{textReply("x")}}
	var msgs []wire.Message
	_, err := (&Turn{}).Run(context.Background(), h, &msgs)
	if !errors.Is(err, over) || h.compacts != maxOverflowRetries {
		t.Fatalf("err=%v compacts=%d", err, h.compacts)
	}
}

func TestRunDeliversSteeringBeforeFinishing(t *testing.T) {
	h := &fakeHost{replies: []wire.Response{textReply("old"), textReply("new")}, steer: "also this"}
	msgs := []wire.Message{{Role: "user", Blocks: []wire.Block{wire.TextBlock("q")}}}
	if _, err := (&Turn{}).Run(context.Background(), h, &msgs); err != nil || roles(msgs) != "uaua" || msgs[2].Blocks[0].Text != "also this" {
		t.Fatalf("err=%v roles=%s msgs=%+v", err, roles(msgs), msgs)
	}
}

func TestRunStopsALoop(t *testing.T) {
	h := &fakeHost{replies: []wire.Response{toolReply("a")}, result: "same"}
	var msgs []wire.Message
	completed, err := (&Turn{}).Run(context.Background(), h, &msgs)
	if completed || err == nil || len(h.stalls) != 2 || h.stalls[0] || !h.stalls[1] {
		t.Fatalf("completed=%v err=%v stalls=%v", completed, err, h.stalls)
	}
}

// Turns share nothing: many conversations run at once in one process.
func TestRunConcurrentConversations(t *testing.T) {
	var wg sync.WaitGroup
	for i := range 50 {
		wg.Go(func() {
			want := fmt.Sprintf("result-%d", i)
			h := &fakeHost{replies: []wire.Response{toolReply("a"), textReply("done")}, result: want}
			var msgs []wire.Message
			if _, err := (&Turn{}).Run(context.Background(), h, &msgs); err != nil || msgs[1].Blocks[0].Content != want {
				t.Errorf("conversation %d: err=%v msgs=%+v", i, err, msgs)
			}
		})
	}
	wg.Wait()
}
