package compat

import (
	"testing"

	"github.com/memcode-ai/memcode/internal/wire"
)

// Cache writes reported in prompt_tokens_details.cache_write_tokens are split
// out of input (they used to fold into it, pricing writes as plain input and
// hiding them from the cache split); reasoning rides as a subset of output.
// Without the field the old folding stands and the sums stay exact.
func TestApplyUsageSplitsCacheWritesAndReasoning(t *testing.T) {
	var r wire.Response
	applyUsage(&r, &Usage{PromptTokens: 1000, CompletionTokens: 90,
		PromptTokensDetails:     &PromptTokensDetails{CachedTokens: 600, CacheWriteTokens: 300},
		CompletionTokensDetails: &CompletionTokensDetails{ReasoningTokens: 40}})
	if r.InputTokens != 100 || r.CacheReadTokens != 600 || r.CacheWriteTokens != 300 || r.OutputTokens != 90 || r.ReasoningTokens != 40 {
		t.Fatalf("usage = %+v", r)
	}
	if r.TotalInput() != 1000 {
		t.Fatalf("total input %d, want prompt_tokens 1000", r.TotalInput())
	}
	var legacy wire.Response
	applyUsage(&legacy, &Usage{PromptTokens: 1000, CompletionTokens: 5, PromptTokensDetails: &PromptTokensDetails{CachedTokens: 600}})
	if legacy.InputTokens != 400 || legacy.CacheWriteTokens != 0 || legacy.TotalInput() != 1000 {
		t.Fatalf("legacy usage = %+v", legacy)
	}
}
