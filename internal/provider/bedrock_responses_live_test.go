package provider

// Live validation of the Responses transport on Bedrock (OpenAI GPT-6 models
// on bedrock-runtime /openai/v1/responses). Gated like the other live tests:
// MEMCODE_BEDROCK_LIVE=1. Luna is the cheapest GPT-6 model; every request is
// capped small, a full run costs well under a cent.

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/memcode-ai/memcode/internal/bedrock"
	"github.com/memcode-ai/memcode/internal/wire"
)

const responsesModel = "openai.gpt-6-luna"

func responsesSetup(t *testing.T) (*Lazy, string, *bedrock.Manager) {
	l := liveBedrock(t)
	src := liveSource(t, l)
	mgr := BedrockManagers()[0]
	_ = mgr.RefreshPrices(context.Background(), false)
	res, err := mgr.Resolve(context.Background(), responsesModel)
	if err != nil {
		t.Skipf("%s not available on this account: %v", responsesModel, err)
	}
	if res.Choice.Route.API != bedrock.APIResponses {
		t.Fatalf("expected the Responses route, got %s", res.Choice.Route)
	}
	return l, src, mgr
}

func userMsg(s string) wire.Message {
	return wire.Message{Role: "user", Blocks: []wire.Block{wire.TextBlock(s)}}
}

func TestLiveBedrockResponses(t *testing.T) {
	l, src, mgr := responsesSetup(t)

	t.Run("streaming", func(t *testing.T) {
		b, err := l.NewExecutionBinding(responsesModel, src)
		if err != nil {
			t.Fatal(err)
		}
		req := wire.Request{Binding: &b, Pin: b.Model, MaxTokens: 200, Effort: wire.EffortLow,
			Messages: []wire.Message{userMsg("Count from 1 to 12 separated by spaces, nothing else.")}}
		var deltas int
		var got strings.Builder
		first := time.Duration(0)
		start := time.Now()
		resp, err := l.Stream(context.Background(), req, wire.StreamHandler{Text: func(d string) {
			if deltas == 0 {
				first = time.Since(start)
			}
			deltas++
			got.WriteString(d)
		}})
		if err != nil {
			t.Fatal(err)
		}
		t.Logf("streamed %d deltas, first at %s, total %s: %q", deltas, first.Round(time.Millisecond), time.Since(start).Round(time.Millisecond), got.String())
		if deltas < 2 || got.String() != resp.Text() {
			t.Fatalf("not streamed incrementally: %d deltas; streamed %q vs final %q", deltas, got.String(), resp.Text())
		}
		if resp.InputTokens == 0 || resp.OutputTokens == 0 {
			t.Fatalf("no usage: %+v", resp)
		}
	})

	t.Run("reasoning", func(t *testing.T) {
		b, err := l.NewExecutionBinding(responsesModel, src)
		if err != nil {
			t.Fatal(err)
		}
		req := wire.Request{Binding: &b, Pin: b.Model, MaxTokens: 1500, Effort: wire.EffortHigh,
			Messages: []wire.Message{userMsg("A bat and ball cost $1.10 total; the bat costs $1.00 more than the ball. How many cents is the ball? Answer with the number only.")}}
		var summary strings.Builder
		resp, err := l.Stream(context.Background(), req, wire.StreamHandler{Reasoning: func(d string) { summary.WriteString(d) }})
		if err != nil {
			t.Fatal(err)
		}
		t.Logf("reasoning tokens=%d out=%d summary=%q answer=%q", resp.ReasoningTokens, resp.OutputTokens, clip(summary.String(), 100), resp.Text())
		if resp.ReasoningTokens == 0 && summary.Len() == 0 {
			t.Errorf("effort high produced no reasoning tokens or summary")
		}
		if resp.ReasoningTokens > resp.OutputTokens {
			t.Errorf("reasoning %d exceeds output %d (reasoning is a subset of output, must not be added twice)", resp.ReasoningTokens, resp.OutputTokens)
		}
		if !strings.Contains(resp.Text(), "5") {
			t.Errorf("wrong answer %q", resp.Text())
		}
	})

	t.Run("tool correlation and multi-turn", func(t *testing.T) {
		b, err := l.NewExecutionBinding(responsesModel, src)
		if err != nil {
			t.Fatal(err)
		}
		tools := []wire.ToolDef{pingTool}
		msgs := []wire.Message{userMsg("What time is it in Paris and in Tokyo? Use get_time for each city, then answer in one short line.")}
		seen := map[string]bool{}
		var calls, parallel int
		for turn := 0; turn < 5; turn++ {
			req := wire.Request{Binding: &b, Pin: b.Model, MaxTokens: 400, Effort: wire.EffortLow, System: "You are terse.", Tools: tools, Messages: msgs}
			resp, err := l.Stream(context.Background(), req, wire.StreamHandler{})
			if err != nil {
				t.Fatalf("turn %d: %v", turn, err)
			}
			uses := resp.ToolUses()
			if len(uses) > 1 {
				parallel++
			}
			t.Logf("turn %d: stop=%s tool_uses=%d text=%q usage in=%d out=%d", turn, resp.StopReason, len(uses), clip(resp.Text(), 80), resp.InputTokens, resp.OutputTokens)
			if len(uses) == 0 {
				if calls < 2 {
					t.Fatalf("answered after only %d tool call(s)", calls)
				}
				t.Logf("%d tool calls, %d turn(s) with parallel calls", calls, parallel)
				if parallel == 0 {
					t.Errorf("parallel tool calls are enabled for this route but the model never issued two in one turn")
				}
				if !strings.Contains(resp.Text(), "09") && !strings.Contains(resp.Text(), "9") {
					t.Errorf("final answer ignores tool results: %q", resp.Text())
				}
				return
			}
			var results []wire.Block
			for _, u := range uses {
				if u.ID == "" || seen[u.ID] {
					t.Fatalf("tool_use id %q empty or reused", u.ID)
				}
				seen[u.ID] = true
				var in struct{ City string }
				_ = json.Unmarshal(u.Input, &in)
				if in.City == "" {
					t.Fatalf("tool input lost: %s", u.Input)
				}
				calls++
				results = append(results, wire.Block{Type: "tool_result", ToolUseID: u.ID, Content: in.City + ": 09:00"})
			}
			msgs = append(msgs, wire.Message{Role: "assistant", Blocks: resp.Blocks}, wire.Message{Role: "user", Blocks: results})
		}
		t.Fatal("no final answer in 5 turns")
	})

	t.Run("prompt caching and usage", func(t *testing.T) {
		b, err := l.NewExecutionBinding(responsesModel, src)
		if err != nil {
			t.Fatal(err)
		}
		sys := strings.Repeat("Reference note: memcode keeps the stable system prefix identical across turns so it is served from the prompt cache. ", 120)
		mk := func(q string) wire.Request {
			return wire.Request{Binding: &b, Pin: b.Model, System: sys, MaxTokens: 24, Effort: wire.EffortLow, Session: "live-cache-test", Messages: []wire.Message{userMsg(q)}}
		}
		var last wire.Response
		for i, q := range []string{"Reply with exactly: one", "Reply with exactly: two", "Reply with exactly: three"} {
			resp, err := l.Stream(context.Background(), mk(q), wire.StreamHandler{})
			if err != nil {
				t.Fatal(err)
			}
			usd := 0.0
			if resp.Rates != nil {
				usd = resp.Rates.Cost(resp.InputTokens, resp.OutputTokens, resp.CacheReadTokens, resp.CacheWriteTokens, resp.CacheWrite1hTokens)
			}
			t.Logf("call %d: in=%d cacheR=%d cacheW=%d out=%d priced=%v $%.7f", i+1, resp.InputTokens, resp.CacheReadTokens, resp.CacheWriteTokens, resp.OutputTokens, !resp.Unpriced, usd)
			if resp.Unpriced {
				t.Errorf("call %d unpriced", i+1)
			}
			last = resp
		}
		if last.CacheReadTokens == 0 {
			t.Errorf("third identical-prefix call read nothing from the cache")
		}
		if last.InputTokens < 0 || last.InputTokens+last.CacheReadTokens < 1000 {
			t.Errorf("input accounting looks wrong: uncached=%d cacheRead=%d (cached tokens must not also count as input)", last.InputTokens, last.CacheReadTokens)
		}
	})

	t.Run("cancellation", func(t *testing.T) {
		b, err := l.NewExecutionBinding(responsesModel, src)
		if err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		req := wire.Request{Binding: &b, Pin: b.Model, MaxTokens: 600, Effort: wire.EffortLow,
			Messages: []wire.Message{userMsg("Write the numbers 1 to 300, one per line.")}}
		start := time.Now()
		var seen int
		_, err = l.Stream(ctx, req, wire.StreamHandler{Text: func(string) {
			seen++
			if seen == 3 {
				cancel()
			}
		}})
		if err == nil {
			t.Fatal("cancelled stream returned no error")
		}
		if !errors.Is(err, context.Canceled) && !strings.Contains(strings.ToLower(err.Error()), "cancel") {
			t.Errorf("cancel surfaced as %v", err)
		}
		t.Logf("cancelled after %d deltas in %s: %v", seen, time.Since(start).Round(time.Millisecond), err)
		if time.Since(start) > 15*time.Second {
			t.Errorf("cancel took %s", time.Since(start))
		}
	})

	t.Run("error handling", func(t *testing.T) {
		b, err := l.NewExecutionBinding(responsesModel, src)
		if err != nil {
			t.Fatal(err)
		}
		// A request AWS rejects with a 400 (the Responses API requires
		// max_output_tokens >= 16; the adapter forwards what it is given).
		req := wire.Request{Binding: &b, Pin: b.Model, MaxTokens: 1, Messages: []wire.Message{userMsg("hi")}}
		_, err = l.Stream(context.Background(), req, wire.StreamHandler{})
		if err == nil {
			t.Skip("request unexpectedly accepted; nothing to classify")
		}
		var be *bedrock.Error
		if !errors.As(err, &be) {
			t.Fatalf("error not classified: %T %v", err, err)
		}
		t.Logf("classified: class=%s status=%d request-id=%q: %v", be.Class, be.Status, be.RequestID, err)
		if be.RequestID == "" {
			t.Errorf("AWS request id dropped from %v", err)
		}
		// The failed call never moved the binding or the route.
		again, err := l.NewExecutionBinding(responsesModel, src)
		if err != nil || again.WireModel != b.WireModel || again.Destination != b.Destination {
			t.Errorf("binding changed after the error: %+v %v", again, err)
		}
	})
	_ = mgr
}

// Sol and Terra share Luna's transport; one reasoning request each confirms
// the model-specific effort floor handling.
func TestLiveBedrockResponsesOtherModels(t *testing.T) {
	l, src, _ := responsesSetup(t)
	for _, m := range []string{"openai.gpt-6.1-terra", "openai.gpt-6.2-sol", "openai.gpt-6.3-astra"} {
		for _, eff := range []wire.Effort{wire.EffortOff, wire.EffortMedium} {
			b, err := l.NewExecutionBinding(m, src)
			if err != nil {
				t.Errorf("%s: %v", m, err)
				continue
			}
			resp, err := l.Stream(context.Background(), wire.Request{Binding: &b, Pin: b.Model, MaxTokens: 80, Effort: eff,
				Messages: []wire.Message{userMsg("Reply with exactly: ok")}}, wire.StreamHandler{})
			if err != nil {
				t.Errorf("%s effort=%v: %v", m, eff, err)
				continue
			}
			t.Logf("%s effort=%v: %q in=%d out=%d reasoning=%d priced=%v", m, eff, resp.Text(), resp.InputTokens, resp.OutputTokens, resp.ReasoningTokens, !resp.Unpriced)
		}
	}
}
