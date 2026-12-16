package llm

import (
	"errors"
	"strings"
	"testing"

	"github.com/memcode-ai/memcode/catalog"
	"github.com/memcode-ai/memcode/internal/provider"
	"github.com/memcode-ai/memcode/internal/wire"
)

// A dynamic (source-discovered) model registered without limits resolves to
// the explicit conservative window — it is listed by catalogInfo, and the
// window gate and output budget enforce it — never to a shipped family
// rule's window (the "kimi-k2" rule says 262000) or the global default.
func TestDynamicModelWindowIsAssumedNotInherited(t *testing.T) {
	const owner, id = "bedrock:test-resolve", "moonshot.kimi-k2-thinking-test"
	catalog.RegisterDynamic(owner, []catalog.CatalogModel{{ID: id, Vendor: "bedrock", Name: "Kimi test"}})
	t.Cleanup(func() { catalog.UnregisterDynamic(owner) })

	info := catalogInfo()
	f, ok := info.Fact(id)
	if !ok || f.Window != catalog.DynamicAssumedWindow {
		t.Fatalf("catalogInfo fact = %+v %v, want window %d", f, ok, catalog.DynamicAssumedWindow)
	}
	if f := resolveModelFact(id, provider.ModelsInfo{}); f.Window != catalog.DynamicAssumedWindow {
		t.Fatalf("resolveModelFact window = %d", f.Window)
	}

	big := wire.Request{Messages: []wire.Message{{Role: "user", Blocks: []wire.Block{wire.TextBlock(strings.Repeat("lorem ipsum dolor ", 40000))}}}}
	if err := checkWindowFit(id, big, info); !errors.Is(err, wire.ErrContextOverflow) {
		t.Fatalf("a turn past the assumed window must overflow, got %v", err)
	}
	req := wire.Request{MaxTokens: 64000, Messages: []wire.Message{{Role: "user", Blocks: []wire.Block{wire.TextBlock("hi")}}}}
	fitHostedOutputBudget(&req, id, info)
	if req.MaxTokens != catalog.DynamicAssumedMaxOutput {
		t.Fatalf("output budget = %d, want the assumed %d", req.MaxTokens, catalog.DynamicAssumedMaxOutput)
	}
}
