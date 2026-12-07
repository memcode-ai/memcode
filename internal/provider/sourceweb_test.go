package provider

import (
	"context"
	"errors"
	"testing"

	"github.com/memcode-ai/memcode/internal/wire"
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

// recordingWeb records the model a web side call asked for.
type recordingWeb struct{ models []string }

func (w *recordingWeb) WebSearch(_ context.Context, model, _ string) (string, wire.Response, error) {
	w.models = append(w.models, model)
	return "ok", wire.Response{}, nil
}

func (w *recordingWeb) WebFetch(_ context.Context, model, _ string) (string, wire.Response, error) {
	w.models = append(w.models, model)
	return "doc", wire.Response{}, nil
}

// A source's own web tools run on the BOUND wire model — never an adapter
// default (they used to run on Sonnet, Gemini Flash or the endpoint default).
func TestSourceWebRunsOnTheBoundModel(t *testing.T) {
	web := &recordingWeb{}
	cs := sourceFor(t, "anthropic", "claude-sub", "unused", "https://api.anthropic.com", nil)
	cs.c = &conn{turn: &nativeShim{web: web}, ep: &cs.ep}
	l := lazyWith(nil, []credSource{cs})
	b, err := l.NewExecutionBinding("opus", "claude-sub")
	if err != nil {
		t.Fatal(err)
	}
	ctx := WithBinding(context.Background(), b)
	if _, err := l.WebSearch(ctx, "q"); err != nil {
		t.Fatal(err)
	}
	if _, err := l.WebFetch(ctx, "https://example.com"); err != nil {
		t.Fatal(err)
	}
	if len(web.models) != 2 || web.models[0] != b.WireModel || web.models[1] != b.WireModel {
		t.Fatalf("web side models = %v, want the bound %q", web.models, b.WireModel)
	}
}
