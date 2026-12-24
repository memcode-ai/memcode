package provider

import (
	"math"
	"slices"

	"github.com/memcode-ai/memcode/catalog"
)

// StartingModel picks the model a user who never chose one should start on:
// want when they can use it, else the usable model nearest to it in price.
// pins is what the picker offers (the account's enabled models when signed in),
// sources lists the connected sources for a label, and exhausted is the
// gateway reporting an empty wallet. ok is false when nothing is usable.
func StartingModel(pins []PinnableModel, exhausted bool, sources func(label string) []string, want string) (PinnableModel, bool) {
	usable := func(p PinnableModel) bool {
		srcs := SelectableSources(sources(p.Label), p.Label)
		if exhausted && !p.Byok {
			srcs = slices.DeleteFunc(srcs, func(s string) bool { return s == SourceGateway })
		}
		return len(srcs) > 0
	}
	price := func(label string) float64 {
		if p, ok := catalog.LookupModelPricing(label); ok {
			return p.Input
		}
		return math.MaxFloat64
	}
	var best PinnableModel
	bestGap, found := 0.0, false
	for _, p := range pins {
		if !usable(p) {
			continue
		}
		if p.Label == want {
			return p, true
		}
		if gap := math.Abs(price(p.Label) - price(want)); !found || gap < bestGap {
			best, bestGap, found = p, gap, true
		}
	}
	return best, found
}
