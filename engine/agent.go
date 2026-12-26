package engine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/memcode-ai/memcode/engine/wire"
)

// Agent is a ready-made Host for products that need no loop behavior of their
// own: a model, a set of tools and an approval rule. An Agent holds no
// conversation state, so one value can serve many conversations at once.
type Agent struct {
	Model Model
	Tools []Tool
	// Request is the template for every model call: system or mode, effort,
	// model choice. Messages and Tools are filled in.
	Request wire.Request
	// Policy decides each call. nil allows tools marked ReadOnly and holds the
	// rest.
	Policy func(ctx context.Context, tool Tool, input json.RawMessage) Decision
	// Hold records a call that needs the user's approval and returns what the
	// model is told about it. The product runs the stored call, unchanged, once
	// approved. With no Hold, such calls are refused.
	Hold func(ctx context.Context, call wire.Block) (string, error)
	// MaxSteps ends a run after that many model calls; 0 means no limit.
	MaxSteps int
	// Parallel caps concurrent read-only calls; 0 means 4.
	Parallel int
	// Events receives progress. It may be called from several goroutines.
	Events func(AgentEvent)
}

// Model completes one request.
type Model interface {
	Complete(ctx context.Context, req wire.Request) (wire.Response, error)
}

// StreamingModel is a Model that reports a reply as it arrives. An Agent streams
// when its model can and someone is listening.
type StreamingModel interface {
	Model
	Stream(ctx context.Context, req wire.Request, h wire.StreamHandler) (wire.Response, error)
}

// Tool is one capability offered to the model.
type Tool struct {
	Def wire.ToolDef
	// ReadOnly marks a tool that changes nothing. Leave it false when unsure.
	ReadOnly bool
	Run      func(ctx context.Context, input json.RawMessage) (string, error)
}

// Decision is what an approval rule says about one call.
type Decision int

const (
	// Refuse does not run the call. It is the zero value.
	Refuse Decision = iota
	// Allow runs the call.
	Allow
	// Ask holds the call for the user.
	Ask
)

// AgentEvent is progress a product can show.
type AgentEvent struct {
	// Kind is "text", "tool", "result", "held", "refused" or "notice".
	Kind string
	Text string
	Tool string
	ID   string // the tool call
	// Input is the call's arguments, on a "tool" or "held" event.
	Input json.RawMessage
}

// Result is how a run ended.
type Result struct {
	Messages  []wire.Message
	Text      string // the final reply, if the model made one
	Completed bool
	Steps     int
}

// Run takes a conversation that ends on a user turn and drives it until the
// model answers. messages is not modified.
func (a *Agent) Run(ctx context.Context, messages []wire.Message) (Result, error) {
	msgs := append([]wire.Message(nil), messages...)
	turn := &Turn{}
	h := &agentHost{a: a, turn: turn}
	completed, err := turn.Run(ctx, h, &msgs)
	return Result{Messages: msgs, Text: h.text, Completed: completed, Steps: turn.Iteration}, err
}

func (a *Agent) tool(name string) (Tool, bool) {
	for _, t := range a.Tools {
		if t.Def.Name == name {
			return t, true
		}
	}
	return Tool{}, false
}

func (a *Agent) decide(ctx context.Context, t Tool, input json.RawMessage) Decision {
	if a.Policy != nil {
		return a.Policy(ctx, t, input)
	}
	if t.ReadOnly {
		return Allow
	}
	return Ask
}

func (a *Agent) event(e AgentEvent) {
	if a.Events != nil {
		a.Events(e)
	}
}

// agentHost is one run of an Agent.
type agentHost struct {
	a    *Agent
	turn *Turn
	text string
}

var _ Host = (*agentHost)(nil)

func (h *agentHost) Call(ctx context.Context, messages *[]wire.Message) (wire.Response, error) {
	req := h.a.Request
	req.Messages = *messages
	req.Tools = make([]wire.ToolDef, len(h.a.Tools))
	for i, t := range h.a.Tools {
		req.Tools[i] = t.Def
	}
	if s, ok := h.a.Model.(StreamingModel); ok && h.a.Events != nil {
		return s.Stream(ctx, req, wire.StreamHandler{
			Text: func(delta string) { h.a.event(AgentEvent{Kind: "text", Text: delta}) },
		})
	}
	resp, err := h.a.Model.Complete(ctx, req)
	if err == nil && resp.Text() != "" {
		h.a.event(AgentEvent{Kind: "text", Text: resp.Text()})
	}
	return resp, err
}

// Compact is left to the product: dropping history needs its judgment.
func (h *agentHost) Compact(context.Context, *[]wire.Message) (string, bool) { return "", false }

func (h *agentHost) Failed(_ context.Context, err error) error { return err }

func (h *agentHost) Steer() (string, func([]wire.Message)) { return "", nil }

func (h *agentHost) Finish(_ context.Context, messages *[]wire.Message, resp wire.Response) (bool, bool, error) {
	h.text = resp.Text()
	*messages = append(*messages, wire.Message{Role: "assistant", Blocks: NonEmptyAssistant(resp.Blocks)})
	return false, true, nil
}

func (h *agentHost) Execute(ctx context.Context, _ []wire.Message, uses []wire.Block) ([]wire.Block, bool, error) {
	a := h.a
	limit := a.Parallel
	if limit == 0 {
		limit = 4
	}
	results := Dispatcher{
		// Only calls that run without asking may overlap.
		Parallel: func(name string) bool { t, ok := a.tool(name); return ok && t.ReadOnly },
		Limit:    limit,
		Run:      a.run,
	}.Dispatch(ctx, uses)
	mutated := false
	for i, u := range uses {
		if t, ok := a.tool(u.Name); ok && !t.ReadOnly && !results[i].IsError {
			mutated = true
		}
	}
	return results, mutated, nil
}

// run applies the approval rule to one call and runs it if allowed.
func (a *Agent) run(ctx context.Context, u wire.Block) wire.Block {
	t, ok := a.tool(u.Name)
	if !ok {
		return errorResult(u, "there is no tool named "+u.Name)
	}
	switch a.decide(ctx, t, u.Input) {
	case Allow:
	case Ask:
		if a.Hold == nil {
			a.event(AgentEvent{Kind: "refused", Tool: u.Name, ID: u.ID})
			return errorResult(u, "not run: this needs the user's approval, and no one can be asked here")
		}
		receipt, err := a.Hold(ctx, u)
		if err != nil {
			return errorResult(u, "not run: could not ask for approval: "+err.Error())
		}
		a.event(AgentEvent{Kind: "held", Tool: u.Name, ID: u.ID, Input: u.Input})
		return wire.Block{Type: "tool_result", ToolUseID: u.ID, Content: receipt}
	default:
		a.event(AgentEvent{Kind: "refused", Tool: u.Name, ID: u.ID})
		return errorResult(u, "not run: this is not permitted")
	}
	a.event(AgentEvent{Kind: "tool", Tool: u.Name, ID: u.ID, Input: u.Input})
	out, err := t.call(ctx, u.Input)
	if err != nil {
		a.event(AgentEvent{Kind: "result", Tool: u.Name, ID: u.ID, Text: err.Error()})
		return errorResult(u, err.Error())
	}
	a.event(AgentEvent{Kind: "result", Tool: u.Name, ID: u.ID, Text: out})
	return wire.Block{Type: "tool_result", ToolUseID: u.ID, Content: out}
}

// call turns a panicking tool into a failed call, so one conversation's tool
// cannot take down a process serving others.
func (t Tool) call(ctx context.Context, input json.RawMessage) (out string, err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("the tool failed: %v", r)
		}
	}()
	if t.Run == nil {
		return "", errors.New("the tool has nothing to run")
	}
	return t.Run(ctx, input)
}

func (h *agentHost) Executed(context.Context, []wire.Message, wire.Response) error { return nil }

func (h *agentHost) Stalled(why string, stop bool) error {
	if stop {
		return fmt.Errorf("stopped: %s — a loop, not progress", why)
	}
	return nil
}

func (h *agentHost) Continue(context.Context, *[]wire.Message) (bool, bool, error) {
	return h.a.MaxSteps > 0 && h.turn.Iteration >= h.a.MaxSteps, false, nil
}

func (h *agentHost) Notify(e Event) {
	switch e.Kind {
	case EventToolLeak:
		h.a.event(AgentEvent{Kind: "notice", Tool: e.Name, Text: "a tool call arrived as text; asking the model to re-issue it"})
	case EventOverflowRecovered:
		h.a.event(AgentEvent{Kind: "notice", Text: e.Text})
	}
}
