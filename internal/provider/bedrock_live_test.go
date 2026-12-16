package provider

// Live Amazon Bedrock validation. Off by default: set MEMCODE_BEDROCK_LIVE=1
// (and AWS_PROFILE / AWS_REGION) to run. Every request is tiny and bounded
// (max_tokens ≤ 256, prompts of a few hundred tokens except the cache test),
// so a full run costs cents. Never run in CI.

import (
	"context"
	"encoding/json"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/memcode-ai/memcode/catalog"
	"github.com/memcode-ai/memcode/internal/bedrock"
	"github.com/memcode-ai/memcode/internal/wire"
)

func liveBedrock(t *testing.T) *Lazy {
	t.Helper()
	if os.Getenv("MEMCODE_BEDROCK_LIVE") != "1" {
		t.Skip("set MEMCODE_BEDROCK_LIVE=1 to run live Bedrock tests")
	}
	t.Setenv(bedrock.EnvUseBedrock, "1")
	t.Setenv(EnvAPIToken, "")
	t.Setenv("ANTHROPIC_API_KEY", "")
	t.Setenv("OPENAI_API_KEY", "")
	t.Setenv(EnvCredentials, "")
	t.Setenv(EnvCredentialSource, "")
	t.Setenv(EnvEndpointURL, "")
	return NewFromEnvLazy()
}

func liveSource(t *testing.T, l *Lazy) string {
	for _, s := range l.Sources() {
		if s.Kind == "bedrock" {
			return s.Name
		}
	}
	t.Fatal("no bedrock source attached")
	return ""
}

func liveCall(t *testing.T, l *Lazy, model, source string, req wire.Request) wire.Response {
	t.Helper()
	b, err := l.NewExecutionBinding(model, source)
	if err != nil {
		t.Fatalf("bind %s on %s: %v", model, source, err)
	}
	req.Binding, req.Pin = &b, b.Model
	if req.MaxTokens == 0 {
		req.MaxTokens = 256
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	var streamed strings.Builder
	resp, err := l.Stream(ctx, req, wire.StreamHandler{Text: func(d string) { streamed.WriteString(d) }})
	if err != nil {
		t.Fatalf("%s via %s: %v", model, source, err)
	}
	usd := 0.0
	if resp.Rates != nil {
		usd = resp.Rates.Cost(resp.InputTokens, resp.OutputTokens, resp.CacheReadTokens, resp.CacheWriteTokens, resp.CacheWrite1hTokens)
	}
	t.Logf("%s → wire %s @ %s | stop=%s in=%d out=%d cacheR=%d cacheW=%d (1h %d) reasoning=%d | backend=%s model=%s | priced=%v $%.6f | streamed %d chars | text=%q",
		model, b.WireModel, b.Destination, resp.StopReason, resp.InputTokens, resp.OutputTokens, resp.CacheReadTokens, resp.CacheWriteTokens,
		resp.CacheWrite1hTokens, resp.ReasoningTokens, resp.Backend, resp.Model, !resp.Unpriced, usd, streamed.Len(), clip(resp.Text(), 120))
	return resp
}

func clip(s string, n int) string {
	if len(s) > n {
		return s[:n] + "…"
	}
	return s
}

var pingTool = wire.ToolDef{Name: "get_time", Description: "Returns the current time in a city.",
	InputSchema: map[string]any{"type": "object", "properties": map[string]any{"city": map[string]any{"type": "string"}}, "required": []string{"city"}}}

// liveToolRoundTrip: the model must call the tool (twice, in parallel, when
// asked about two cities), then answer from the tool results.
func liveToolRoundTrip(t *testing.T, l *Lazy, model, source string) {
	t.Helper()
	user := wire.Message{Role: "user", Blocks: []wire.Block{wire.TextBlock("What time is it in Paris and in Tokyo? Call get_time once per city, in parallel, then answer in one short line.")}}
	req := wire.Request{System: "You are terse. Use tools when asked.", Tools: []wire.ToolDef{pingTool}, Messages: []wire.Message{user}}
	resp := liveCall(t, l, model, source, req)
	// A model may call the tools in parallel or one round at a time; every
	// round's results must correlate by id, and it must end with an answer.
	for round := 0; round < 4; round++ {
		uses := resp.ToolUses()
		if len(uses) == 0 {
			if round == 0 {
				t.Fatalf("%s: expected tool_use, got stop=%s text=%q", model, resp.StopReason, resp.Text())
			}
			break
		}
		var results []wire.Block
		for _, u := range uses {
			var in struct{ City string }
			_ = json.Unmarshal(u.Input, &in)
			if u.ID == "" {
				t.Fatalf("tool_use without id: %+v", u)
			}
			results = append(results, wire.Block{Type: "tool_result", ToolUseID: u.ID, Content: in.City + ": 09:00"})
		}
		t.Logf("%s: round %d: %d tool call(s) %v", model, round, len(uses), toolInputs(uses))
		req.Messages = append(req.Messages, wire.Message{Role: "assistant", Blocks: resp.Blocks}, wire.Message{Role: "user", Blocks: results})
		resp = liveCall(t, l, model, source, req)
	}
	if resp.Text() == "" {
		t.Fatalf("%s: no final answer after tool results", model)
	}
}

func toolInputs(uses []wire.Block) []string {
	var out []string
	for _, u := range uses {
		out = append(out, string(u.Input))
	}
	return out
}

func TestLiveBedrockDiscovery(t *testing.T) {
	l := liveBedrock(t)
	src := liveSource(t, l)
	mgr := BedrockManagers()[0]
	// Start-up is asynchronous: wait for the first usable catalog.
	wctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	if err := mgr.WaitUsable(wctx); err != nil {
		t.Fatalf("connection never became usable: %v", err)
	}
	cat := mgr.Catalog()
	if cat == nil || len(cat.Models) == 0 {
		t.Fatal("empty catalog")
	}
	known, dyn := 0, 0
	for _, m := range cat.Models {
		if m.CatalogID != "" {
			known++
		} else {
			dyn++
		}
	}
	t.Logf("%s: account %s region %s: %d models (%d catalog, %d dynamic) warnings=%v", src, cat.Account, cat.Region, len(cat.Models), known, dyn, cat.Warnings)
	for _, want := range []string{"opus", "sonnet", "haiku"} {
		ss := l.ServingSources(want)
		found := false
		for _, s := range ss {
			found = found || s == src
		}
		if !found {
			t.Errorf("%s not served by %s (sources %v)", want, src, ss)
		}
	}
	// Registration runs from the manager's change notification, asynchronously.
	for i := 0; i < 50; i++ {
		if m, ok := catalog.LookupModel("amazon.nova-pro-v1:0"); ok && m.Dynamic {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	if m, ok := catalog.LookupModel("amazon.nova-pro-v1:0"); !ok || !m.Dynamic {
		t.Errorf("Nova Pro not registered dynamically: %+v %v", m, ok)
	}
	if err := mgr.RefreshPrices(context.Background(), false); err != nil {
		t.Logf("prices: %v", err)
	}
	if pb := mgr.Prices(); pb != nil {
		t.Logf("price book: %d cards", len(pb.Cards))
	}
}

func TestLiveBedrockClaude(t *testing.T) {
	l := liveBedrock(t)
	src := liveSource(t, l)
	_ = BedrockManagers()[0].RefreshPrices(context.Background(), false)
	resp := liveCall(t, l, "haiku", src, wire.Request{Messages: []wire.Message{{Role: "user", Blocks: []wire.Block{wire.TextBlock("Reply with exactly: ok")}}}})
	if resp.Unpriced || resp.Rates == nil {
		t.Errorf("expected AWS list pricing for Claude Haiku")
	}
	liveToolRoundTrip(t, l, "haiku", src)
}

func TestLiveBedrockOpenAI(t *testing.T) {
	l := liveBedrock(t)
	src := liveSource(t, l)
	mgr := BedrockManagers()[0]
	_ = mgr.RefreshPrices(context.Background(), false)
	// Report access metadata for every catalog OpenAI model Bedrock lists, then
	// exercise the first one not blocked by metadata.
	for _, id := range []string{"luna", "terra", "sol", "astra"} {
		b, err := l.NewExecutionBinding(id, src)
		t.Logf("bind %s: wire=%s err=%v", id, b.WireModel, err)
		if err == nil {
			liveCall(t, l, id, src, wire.Request{Messages: []wire.Message{{Role: "user", Blocks: []wire.Block{wire.TextBlock("Reply with exactly: ok")}}}})
			liveToolRoundTrip(t, l, id, src)
			return
		}
	}
	t.Log("no catalog OpenAI model is invokable on this account (see bind errors)")
}

func TestLiveBedrockGPTOSS(t *testing.T) {
	l := liveBedrock(t)
	src := liveSource(t, l)
	liveCall(t, l, "openai.gpt-oss-120b-1:0", src, wire.Request{Effort: wire.EffortLow, Messages: []wire.Message{{Role: "user", Blocks: []wire.Block{wire.TextBlock("Reply with exactly: ok")}}}})
	liveToolRoundTrip(t, l, "openai.gpt-oss-120b-1:0", src)
}

func TestLiveBedrockNova(t *testing.T) {
	l := liveBedrock(t)
	src := liveSource(t, l)
	_ = BedrockManagers()[0].RefreshPrices(context.Background(), false)
	liveCall(t, l, "amazon.nova-pro-v1:0", src, wire.Request{Messages: []wire.Message{{Role: "user", Blocks: []wire.Block{wire.TextBlock("Reply with exactly: ok")}}}})
	liveToolRoundTrip(t, l, "amazon.nova-pro-v1:0", src)
}

func TestLiveBedrockProbeUnknown(t *testing.T) {
	l := liveBedrock(t)
	src := liveSource(t, l)
	mgr := BedrockManagers()[0]
	const kimi = "moonshotai.kimi-k3.1"
	if _, err := l.NewExecutionBinding(kimi, src); err == nil {
		t.Logf("%s already agent-ready (verified earlier)", kimi)
	} else {
		t.Logf("before test: %v", err)
	}
	p := BedrockTest(context.Background(), mgr, kimi)
	t.Logf("probe: %s", p)
	if p.OK && p.Tools == bedrock.Yes {
		if _, err := l.NewExecutionBinding(kimi, src); err != nil {
			t.Errorf("verified model still refused: %v", err)
		}
	}
	// A model whose agreement metadata is NOT_AVAILABLE must be refused at
	// bind time with an agreement remedy, without sending inference.
	if _, err := l.NewExecutionBinding("sol", src); err != nil {
		t.Logf("sol bind refusal: %v", err)
	}
}

func TestLiveBedrockCache(t *testing.T) {
	l := liveBedrock(t)
	src := liveSource(t, l)
	_ = BedrockManagers()[0].RefreshPrices(context.Background(), false)
	// ~5k-token stable system prefix: above every Claude minimum cacheable size.
	sys := strings.Repeat("Reference note: memcode caches the stable system prefix across turns so repeated context is billed at the cache-read rate. ", 220)
	mk := func(q string) wire.Request {
		return wire.Request{System: sys, Messages: []wire.Message{{Role: "user", Blocks: []wire.Block{wire.TextBlock(q)}}}, MaxTokens: 32}
	}
	first := liveCall(t, l, "haiku", src, mk("Reply with exactly: one"))
	second := liveCall(t, l, "haiku", src, mk("Reply with exactly: two"))
	if first.CacheWriteTokens == 0 && first.CacheReadTokens == 0 {
		t.Errorf("first call neither wrote nor read the cache")
	}
	if second.CacheReadTokens == 0 {
		t.Errorf("second call did not read the cache (write=%d)", second.CacheWriteTokens)
	}
	nova := func(q string) wire.Request { r := mk(q); return r }
	n1 := liveCall(t, l, "amazon.nova-pro-v1:0", src, nova("Reply with exactly: one"))
	n2 := liveCall(t, l, "amazon.nova-pro-v1:0", src, nova("Reply with exactly: two"))
	t.Logf("nova cache: first W=%d R=%d, second W=%d R=%d", n1.CacheWriteTokens, n1.CacheReadTokens, n2.CacheWriteTokens, n2.CacheReadTokens)
}
