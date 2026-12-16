package llm

import (
	"errors"
	"fmt"
	"testing"

	"github.com/memcode-ai/memcode/internal/bedrock"
	"github.com/memcode-ai/memcode/internal/provider"
	"github.com/memcode-ai/memcode/internal/wire"
)

// User-action failures are terminal at once (no 10s+30s retry stall); transient
// ones still retry.
func TestNoRetryForUserActionErrors(t *testing.T) {
	for name, err := range map[string]error{
		"binding refused":     &provider.ErrBindingRefused{Err: errors.New("source detached")},
		"wrapped refusal":     fmt.Errorf("turn: %w", &provider.ErrBindingRefused{Err: errors.New("x")}),
		"credentials expired": &bedrock.CredentialError{Kind: "expired"},
		"agreement":           &bedrock.Error{Class: bedrock.ErrAgreement},
		"iam":                 &bedrock.Error{Class: bedrock.ErrIAM},
		"zero quota":          &bedrock.Error{Class: bedrock.ErrZeroQuota},
	} {
		if !terminalForFallback(err) {
			t.Errorf("%s: would be retried", name)
		}
	}
	for name, err := range map[string]error{
		"throttle": &bedrock.Error{Class: bedrock.ErrRateLimit},
		"capacity": &bedrock.Error{Class: bedrock.ErrCapacity},
		"other":    &bedrock.Error{Class: bedrock.ErrOther},
	} {
		if terminalForFallback(err) {
			t.Errorf("%s: transient failure treated as terminal", name)
		}
	}
}

// Calls over the long-context notice size priced from a card whose
// long-context tier is not applied are counted, so /cost can say the estimate
// may be incomplete.
func TestLongContextPartialCounted(t *testing.T) {
	l := newLedger()
	card := &wire.RateCard{Input: 4, Output: 20, LongContextUnpriced: true}
	l.record("m", MainLoop, wire.Response{Backend: "bedrock:x", InputTokens: 300_000, OutputTokens: 10, Rates: card}, 0)
	l.record("m", MainLoop, wire.Response{Backend: "bedrock:x", InputTokens: 1_000, OutputTokens: 10, Rates: card}, 0)
	if got := l.ByBackend()["bedrock:x"].LongCtxPartial; got != 1 {
		t.Fatalf("LongCtxPartial = %d, want 1 (only the large prompt)", got)
	}
}
