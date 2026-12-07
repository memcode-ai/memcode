package llm

import (
	"testing"

	"github.com/memcode-ai/memcode/catalog"
	"github.com/memcode-ai/memcode/internal/provider"
	"github.com/memcode-ai/memcode/internal/wire"
)

// prodInfo is a production-shaped control-plane snapshot: every windowed
// catalog model servable, with an optional BYOK-keyed vendor set. It moved here
// when parity_test.go (the Automatic ladder's 6,608 golden rows) was deleted —
// the selection tests still need a realistic servable set.
func prodInfo(byok []string) provider.ModelsInfo {
	keyed := map[string]bool{}
	for _, v := range byok {
		keyed[v] = true
	}
	info := provider.ModelsInfo{
		Backend: "hybrid",
		Vendors: []string{"openai", "anthropic", "gemini", "grok"},
	}
	for _, m := range catalog.CatalogModels() {
		if m.Window <= 0 {
			continue
		}
		info.Models = append(info.Models, provider.ModelFact{
			Label: m.Label, Vendor: m.Vendor, Window: m.Window,
			Vision: m.Vision, PDF: m.PDF, Pinnable: m.Pinnable,
			Byok: keyed[m.Vendor],
		})
	}
	return info
}

// opBinding is an operation-scoped binding for model, as the runtime builds
// for an advisor or a review the user selected.
func opBinding(model, scope string) wire.ExecutionBinding {
	b := wire.ExecutionBinding{ContextID: "op-" + model, Scope: scope, Model: model, Provider: catalog.ModelVendor(model),
		Source: "gateway", WireModel: model, Destination: "https://example.invalid"}
	if m, ok := catalog.LookupModel(model); ok {
		b.Capabilities = wire.Capabilities{ContextWindow: m.Window, Vision: m.Vision, PDF: m.PDF, Reasoning: m.Reasoning}
	}
	return b
}

func forkBound(t *testing.T, r *Runner, model, scope string) *Runner {
	t.Helper()
	f, err := r.ForkWithBinding(opBinding(model, scope))
	if err != nil {
		t.Fatal(err)
	}
	return f
}
