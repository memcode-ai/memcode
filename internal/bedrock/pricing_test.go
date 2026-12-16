package bedrock

import (
	"encoding/json"
	"math"
	"testing"
	"time"

	"github.com/memcode-ai/memcode/internal/wire"
)

// priceJSON renders one Price List item in the shape GetProducts returns
// (product.attributes + terms.OnDemand.<sku.offer>.priceDimensions).
func priceJSON(model, inferenceType, usagetype, feature, unit, usd string) string {
	attrs := map[string]string{"model": model, "inferenceType": inferenceType, "usagetype": usagetype,
		"regionCode": "us-east-1", "servicecode": "AmazonBedrockFoundationModels", "provider": "Anthropic"}
	if feature != "" {
		attrs["feature"] = feature
	}
	item := map[string]any{
		"product":     map[string]any{"productFamily": "Bedrock", "attributes": attrs, "sku": "SKU123"},
		"serviceCode": "AmazonBedrockFoundationModels",
		"terms": map[string]any{"OnDemand": map[string]any{"SKU123.JRTCKXETXF": map[string]any{
			"offerTermCode": "JRTCKXETXF", "sku": "SKU123", "effectiveDate": "2026-11-01T00:00:00Z",
			"priceDimensions": map[string]any{"SKU123.JRTCKXETXF.6YS6EN2CT7": map[string]any{
				"unit": unit, "description": "test", "rateCode": "SKU123.JRTCKXETXF.6YS6EN2CT7",
				"pricePerUnit": map[string]string{"USD": usd}, "beginRange": "0", "endRange": "Inf",
			}},
		}}},
	}
	b, _ := json.Marshal(item)
	return string(b)
}

const od = "On-demand Inference"

func approx(a, b float64) bool { return math.Abs(a-b) < 1e-9 }

func TestPriceBook(t *testing.T) {
	b := &PriceBook{Region: region1, FetchedAt: time.Now(), Cards: map[string]wire.RateCard{}}
	items := []string{
		// Standard (in-region / geo) Claude Opus 5.5, $/1K units.
		priceJSON("Claude Opus 5.5", "Input tokens", "USE1-MP:USE1_InputTokenCount-Units", od, "1K tokens", "0.005"),
		priceJSON("Claude Opus 5.5", "Output tokens", "USE1-MP:USE1_OutputTokenCount-Units", od, "1K tokens", "0.025"),
		priceJSON("Claude Opus 5.5", "Prompt cache read input tokens", "USE1-MP:USE1_CacheReadInputTokenCount-Units", od, "1K tokens", "0.0005"),
		priceJSON("Claude Opus 5.5", "Prompt cache write input tokens", "USE1-MP:USE1_CacheWriteInputTokenCount-Units", od, "1K tokens", "0.00625"),
		priceJSON("Claude Opus 5.5", "Prompt cache write input tokens", "USE1-MP:USE1_CacheWriteInputTokenCount_1h-Units", od, "1K tokens", "0.01"),
		// Global cross-region card (cheaper), $/1M units.
		priceJSON("Claude Opus 5.5", "Input tokens", "USE1-MP:USE1_InputTokenCount_Global-Units", od, "1M tokens", "4.5"),
		priceJSON("Claude Opus 5.5", "Output tokens", "USE1-MP:USE1_OutputTokenCount_Global-Units", od, "1M tokens", "22.5"),
		// Excluded tiers must never price an interactive call.
		priceJSON("Claude Opus 5.5", "Input tokens", "USE1-MP:USE1_InputTokenCount_Batch-Units", od, "1M tokens", "0.01"),
		priceJSON("Claude Opus 5.5", "Input tokens", "USE1-MP:USE1_InputTokenCount_Flex-Units", od, "1M tokens", "0.02"),
		priceJSON("Claude Opus 5.5", "Input tokens", "USE1-MP:USE1_InputTokenCount_Priority-Units", od, "1M tokens", "0.03"),
		priceJSON("Claude Opus 5.5", "Input tokens", "USE1-MP:USE1_InputTokenCount_latency-optimized-Units", od, "1M tokens", "0.04"),
		priceJSON("Claude Opus 5.5", "Input tokens", "USE1-custom-model-InputTokens", od, "1M tokens", "0.05"),
		priceJSON("Claude Opus 5.5", "Input tokens", "USE1-provisioned-ModelUnits", od, "1M tokens", "0.06"),
		priceJSON("Claude Opus 5.5", "Input tokens", "USE1-MP:USE1_InputTokenCount-Units", "Batch Inference", "1M tokens", "0.07"),
		// Nova Pro: standard, plus a latency-optimized MODEL NAME that must
		// stay its own card.
		priceJSON("Nova Pro", "Input tokens", "USE1-NovaPro-input-tokens", od, "1K tokens", "0.0008"),
		priceJSON("Nova Pro", "Output tokens", "USE1-NovaPro-output-tokens", od, "1K tokens", "0.0032"),
		priceJSON("Nova Pro Latency Optimized", "Input tokens", "USE1-NovaProLO-input-tokens", od, "1K tokens", "0.001"),
		priceJSON("Nova Pro Latency Optimized", "Output tokens", "USE1-NovaProLO-output-tokens", od, "1K tokens", "0.004"),
		// Mantle card, separate from runtime.
		priceJSON("GLM 5.3", "Input tokens", "USE1-mantle-GLM53-input-tokens", od, "1M tokens", "0.6"),
		priceJSON("GLM 5.3", "Output tokens", "USE1-mantle-GLM53-output-tokens", od, "1M tokens", "2.2"),
		// Input only → unpriced.
		priceJSON("Half Priced", "Input tokens", "USE1-half-input", od, "1M tokens", "1"),
		// Garbage / unknown shapes are ignored.
		`{"not":"json"`,
		priceJSON("", "Input tokens", "USE1-x", od, "1M tokens", "1"),
		priceJSON("Odd Unit", "Input tokens", "USE1-odd-input", od, "Images", "1"),
		priceJSON("Odd Unit", "Output tokens", "USE1-odd-output", od, "1M tokens", "not-a-number"),
	}
	for _, it := range items {
		b.add(it)
	}

	opus := opusModel(opusGlobal, opusUS)
	std, ok := b.RatesFor(opus, rcGeo)
	if !ok {
		t.Fatal("standard Opus card missing")
	}
	if !approx(std.Input, 5) || !approx(std.Output, 25) || !approx(std.CacheRead, 0.5) || !approx(std.CacheWrite, 6.25) || !approx(std.CacheWrite1h, 10) {
		t.Fatalf("standard card = %+v (want $/M 5/25/0.5/6.25, 1h 10)", std)
	}
	if reg, _ := b.RatesFor(opus, rcRegion); reg != std {
		t.Fatal("in-region and geo share the standard card")
	}
	glob, ok := b.RatesFor(opus, rcGlobal)
	if !ok || !approx(glob.Input, 4.5) || !approx(glob.Output, 22.5) {
		t.Fatalf("global card = %+v %v", glob, ok)
	}

	novaRC := RouteChoice{Target: tgt("amazon.nova-pro-v1:0", KindFoundation, EndpointRuntime, "region")}
	nova, ok := b.RatesFor(Model{Name: "Nova Pro"}, novaRC)
	if !ok || !approx(nova.Input, 0.8) || !approx(nova.Output, 3.2) {
		t.Fatalf("Nova Pro = %+v %v (the Latency Optimized card must not price it)", nova, ok)
	}
	if lo, ok := b.RatesFor(Model{Name: "Nova Pro Latency Optimized"}, novaRC); !ok || !approx(lo.Input, 1) {
		t.Fatalf("latency-optimized model card = %+v", lo)
	}

	glm := Model{Name: "GLM 5.3"}
	if c, ok := b.RatesFor(glm, rcMantle); !ok || !approx(c.Input, 0.6) || !approx(c.Output, 2.2) {
		t.Fatalf("mantle GLM card = %+v %v", c, ok)
	}
	if _, ok := b.RatesFor(glm, RouteChoice{Target: tgt("zai.glm-5-3", KindFoundation, EndpointRuntime, "region")}); ok {
		t.Fatal("mantle card priced a runtime route")
	}

	for _, name := range []string{"Half Priced", "Odd Unit", "Unknown Model", "nova pro latency"} {
		if _, ok := b.RatesFor(Model{Name: name}, rcRegion); ok {
			t.Errorf("%s must be unpriced", name)
		}
	}
	if _, ok := (*PriceBook)(nil).RatesFor(opus, rcGlobal); ok {
		t.Fatal("nil book priced")
	}
	if (*PriceBook)(nil).Stale() != true || b.Stale() {
		t.Fatal("Stale")
	}
}

func TestPriceBookPersistence(t *testing.T) {
	isolate(t)
	b := &PriceBook{Region: region1, FetchedAt: time.Now().UTC(), Cards: map[string]wire.RateCard{"x": {Input: 1, Output: 2}}}
	if err := writeJSON(pricePath(region1), b); err != nil {
		t.Fatal(err)
	}
	if got := LoadPrices(region1); got == nil || got.Cards["x"].Output != 2 {
		t.Fatalf("LoadPrices = %+v", got)
	}
	if LoadPrices("eu-west-1") != nil {
		t.Fatal("price book of another region returned")
	}
}

func TestRateCardCost(t *testing.T) {
	c := wire.RateCard{Input: 5, Output: 25, CacheRead: 0.5, CacheWrite: 6.25, CacheWrite1h: 10}
	// 1M in, 100k out, 2M cache read, 400k cache write of which 100k at 1h.
	got := c.Cost(1_000_000, 100_000, 2_000_000, 400_000, 100_000)
	want := 5 + 2.5 + 1 + 0.3*6.25 + 0.1*10
	if !approx(got, want) {
		t.Fatalf("Cost = %v, want %v", got, want)
	}
	// No 1h rate: 1h writes bill at the 5m rate.
	c.CacheWrite1h = 0
	if got := c.Cost(0, 0, 0, 400_000, 100_000); !approx(got, 0.4*6.25) {
		t.Fatalf("Cost without 1h rate = %v", got)
	}
	// 1h tokens are a subset of cache writes; never more than the total.
	c.CacheWrite1h = 10
	if got := c.Cost(0, 0, 0, 100_000, 500_000); !approx(got, 1) {
		t.Fatalf("1h > total clamps: %v", got)
	}
}

// A model the Price List spells with its provider prefix is priced; a
// variant of the same name is not.
func TestRatesForProviderPrefixedName(t *testing.T) {
	b := &PriceBook{Cards: map[string]wire.RateCard{
		PriceKey{Model: "OpenAI GPT-6 Luna", Global: true}.String():                {Input: 0.1, Output: 0.5},
		PriceKey{Model: "OpenAI Daybreak Blue: GPT-6 Luna", Global: true}.String(): {Input: 9, Output: 9},
	}}
	m := Model{Name: "GPT-6 Luna", Provider: "OpenAI"}
	rc := RouteChoice{Target: Target{InvocationID: "global.openai.gpt-6-luna", Kind: KindSystem, Endpoint: EndpointRuntime, Scope: "global"}}
	got, ok := b.RatesFor(m, rc)
	if !ok || got.Input != 0.1 || got.Output != 0.5 {
		t.Fatalf("RatesFor = %+v %v", got, ok)
	}
	if _, ok := b.RatesFor(Model{Name: "GPT-6 Terra", Provider: "OpenAI"}, rc); ok {
		t.Fatal("priced a model the list does not carry")
	}
}
