package provider

import (
	"context"
	"errors"
	"testing"
)

// Web search/fetch follow the execution binding onto its source: a Claude
// subscription serves them with its native web tools and Codex as a streamed
// turn on its own credential. With no binding there is nothing to serve them.
func TestSourceWebFollowsTheBinding(t *testing.T) {
	claude := sourceFor(t, "anthropic", "claude-sub", "claude-opus-5-5", "https://api.anthropic.com", nil)
	codex := sourceFor(t, "openai", "codex", "terra", "https://chatgpt.com/backend-api/codex", map[string]string{"ChatGPT-Account-Id": "acct"})
	l := lazyWith(nil, []credSource{claude, codex})

	b, err := l.NewExecutionBinding("opus", "claude-sub")
	if err != nil {
		t.Fatal(err)
	}
	if w, _, _, err := l.boundSide(b, "web search"); err != nil || w == nil {
		t.Fatalf("claude-sub binding: web=%v err=%v, want the source's own web channel", w, err)
	}
	cb, err := l.NewExecutionBinding("terra", "codex")
	if err != nil {
		t.Fatal(err)
	}
	w, _, _, err := l.boundSide(cb, "web search")
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := w.(turnWeb); !ok {
		t.Errorf("codex binding web channel = %T, want a streamed turn on the Codex source", w)
	}
	if _, err := l.WebSearch(context.Background(), "q"); !errors.Is(err, ErrMissingBinding) {
		t.Errorf("unbound web search = %v, want ErrMissingBinding", err)
	}
}
