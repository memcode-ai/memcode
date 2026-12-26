package engine

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"testing"

	"github.com/memcode-ai/memcode/engine/wire"
)

// modelFunc answers from the conversation itself, so one value serves many
// conversations without shared state.
type modelFunc func(wire.Request) wire.Response

func (f modelFunc) Complete(_ context.Context, r wire.Request) (wire.Response, error) {
	return f(r), nil
}

// callThenAnswer calls the named tools once, then repeats what they returned.
func callThenAnswer(names ...string) modelFunc {
	return func(r wire.Request) wire.Response {
		last := r.Messages[len(r.Messages)-1]
		if last.Blocks[0].Type == "tool_result" {
			var out []string
			for _, b := range last.Blocks {
				out = append(out, b.Content)
			}
			return textReply(strings.Join(out, "|"))
		}
		var resp wire.Response
		for i, n := range names {
			resp.Blocks = append(resp.Blocks, wire.Block{Type: "tool_use", ID: fmt.Sprint(i), Name: n, Input: json.RawMessage(`{"q":"` + last.Blocks[0].Text + `"}`)})
		}
		return resp
	}
}

func echo(name string, readOnly bool, ran *[]string, mu *sync.Mutex) Tool {
	return Tool{Def: wire.ToolDef{Name: name}, ReadOnly: readOnly, Run: func(_ context.Context, in json.RawMessage) (string, error) {
		mu.Lock()
		defer mu.Unlock()
		*ran = append(*ran, name)
		return name + " " + string(in), nil
	}}
}

func ask(q string) []wire.Message {
	return []wire.Message{{Role: "user", Blocks: []wire.Block{wire.TextBlock(q)}}}
}

func TestAgentHoldsChangesAndRunsReads(t *testing.T) {
	var ran []string
	var mu sync.Mutex
	var held []wire.Block
	a := &Agent{
		Model: callThenAnswer("search", "send"),
		Tools: []Tool{echo("search", true, &ran, &mu), echo("send", false, &ran, &mu)},
		Hold: func(_ context.Context, c wire.Block) (string, error) {
			held = append(held, c)
			return "waiting for approval", nil
		},
	}
	res, err := a.Run(context.Background(), ask("x"))
	if err != nil || !res.Completed || fmt.Sprint(ran) != "[search]" {
		t.Fatalf("res=%+v err=%v ran=%v", res, err, ran)
	}
	// The exact call is what gets stored.
	if len(held) != 1 || held[0].Name != "send" || string(held[0].Input) != `{"q":"x"}` {
		t.Fatalf("held=%+v", held)
	}
	if !strings.Contains(res.Text, "waiting for approval") {
		t.Fatalf("text=%q", res.Text)
	}
}

func TestAgentRefusesWithoutAnApprover(t *testing.T) {
	var ran []string
	var mu sync.Mutex
	a := &Agent{Model: callThenAnswer("send", "missing"), Tools: []Tool{echo("send", false, &ran, &mu)}}
	res, err := a.Run(context.Background(), ask("x"))
	if err != nil || len(ran) != 0 || !strings.Contains(res.Text, "needs the user's approval") || !strings.Contains(res.Text, "no tool named missing") {
		t.Fatalf("res=%q err=%v ran=%v", res.Text, err, ran)
	}
}

func TestAgentSurvivesAPanickingTool(t *testing.T) {
	a := &Agent{Model: callThenAnswer("boom"), Tools: []Tool{{Def: wire.ToolDef{Name: "boom"}, ReadOnly: true,
		Run: func(context.Context, json.RawMessage) (string, error) { panic("bad") }}}}
	res, err := a.Run(context.Background(), ask("x"))
	if err != nil || !strings.Contains(res.Text, "the tool failed: bad") {
		t.Fatalf("res=%q err=%v", res.Text, err)
	}
}

// One Agent serves many conversations; each sees only its own data.
func TestAgentConcurrentConversations(t *testing.T) {
	var ran []string
	var mu sync.Mutex
	a := &Agent{Model: callThenAnswer("search"), Tools: []Tool{echo("search", true, &ran, &mu)}}
	var wg sync.WaitGroup
	for i := range 100 {
		wg.Go(func() {
			q := fmt.Sprintf("tenant-%d", i)
			res, err := a.Run(context.Background(), ask(q))
			if want := `search {"q":"` + q + `"}`; err != nil || res.Text != want {
				t.Errorf("%s: text=%q err=%v", q, res.Text, err)
			}
		})
	}
	wg.Wait()
}
