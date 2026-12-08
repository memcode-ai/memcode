package compat

import (
	"encoding/json"
	"testing"

	"github.com/memcode-ai/memcode/internal/providers/provcore"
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

// With session-scoped context the system messages are stable, session,
// volatile, in that order (an older gateway joins 2+ into volatile).
func TestEncodeSessionSystemOrder(t *testing.T) {
	tr := New(Config{BaseURL: "http://x", Token: "t"})
	body, err := tr.encodeBody(wire.Request{Pin: "m", System: "S", SystemSession: "SESS", SystemVolatile: "V",
		Messages: []wire.Message{{Role: "user", Blocks: []wire.Block{wire.TextBlock("hi")}}}}, false)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, m := range body.Messages {
		if m.Role == "system" {
			b, _ := json.Marshal(m.Content)
			got = append(got, string(b))
		}
	}
	if len(got) != 3 || got[0] != `"S"` || got[1] != `"SESS"` || got[2] != `"V"` {
		t.Fatalf("system messages = %v", got)
	}
}

// A terminal gateway verdict sent mid-stream is a terminal 4xx, not a bare
// error the recovery loop retries (a 403 "no access to model" was retried
// twice in the live benchmark).
func TestStreamErrUpstreamInvalidIsTerminal(t *testing.T) {
	err := streamErr(ErrorBody{Message: "openai 403: no access to model", Code: "upstream_request_invalid"})
	if code, _, ok := provcore.APIErrorInfo(err); !ok || code != 400 {
		t.Fatalf("APIErrorInfo = %d %v, want a typed 400", code, ok)
	}
}
