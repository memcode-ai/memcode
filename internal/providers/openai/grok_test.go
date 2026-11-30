package openai

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/memcode-ai/memcode/catalog"
	"github.com/memcode-ai/memcode/internal/wire"
)

// grokResponsesServer fakes xAI's /v1/responses SSE stream (grok speaks the
// OpenAI Responses dialect — same fake shape as the OpenAI adapter tests).
func grokResponsesServer(t *testing.T, onReq func(r *http.Request)) *httptest.Server {
	t.Helper()
	sse := `event: response.output_text.delta
data: {"type":"response.output_text.delta","item_id":"msg_1","output_index":0,"content_index":0,"delta":"ok"}

event: response.completed
data: {"type":"response.completed","response":{"id":"resp_1","model":"grok-4.7","output":[],"usage":{"input_tokens":5,"output_tokens":3,"total_tokens":8,"input_tokens_details":{"cached_tokens":0}}}}

`
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if onReq != nil {
			onReq(r)
		}
		w.Header().Set("content-type", "text/event-stream")
		w.Write([]byte(sse))
	}))
}

// TestGrokStampsGrokBackend: grok serves over the Responses dialect and stamps its
// OWN backend label ("grok") — distinct from "openai" and the cheap lane — so the
// cost ledger and served-by UI can tell the vendors apart.
func TestGrokStampsGrokBackend(t *testing.T) {
	var gotPath, gotAuth string
	srv := grokResponsesServer(t, func(r *http.Request) {
		gotPath = r.URL.Path
		gotAuth = r.Header.Get("authorization")
	})
	defer srv.Close()
	g := NewGrok("xai-secret-key")
	g.baseURL = srv.URL
	resp, err := g.Complete(context.Background(), wire.Request{
		Model:    catalog.ModelGrok47,
		Messages: []wire.Message{{Role: "user", Blocks: []wire.Block{wire.TextBlock("hi")}}},
	})
	if err != nil {
		t.Fatalf("Complete: %v", err)
	}
	if resp.Backend != "grok" {
		t.Fatalf("Backend = %q, want \"grok\"", resp.Backend)
	}
	if resp.Text() != "ok" {
		t.Fatalf("Text = %q", resp.Text())
	}
	if gotPath != "/responses" {
		t.Fatalf("grok must serve on the responses endpoint, got %q", gotPath)
	}
	if gotAuth != "Bearer xai-secret-key" {
		t.Fatalf("authorization = %q", gotAuth)
	}
}

// TestGrokStringErrorNormalized locks the fix for xAI returning {"error":"..."}
// (a JSON string instead of OpenAI's {"error":{"message":...}} object) on 4xx/5xx:
// without normalization openai-go fails with "cannot unmarshal string into Go
// value of type apierror.Error" and hides the real status + message.
func TestGrokStringErrorNormalized(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("content-type", "application/json")
		w.WriteHeader(http.StatusTooManyRequests)
		w.Write([]byte(`{"code":"Client specified an invalid argument","error":"rate limit exceeded"}`))
	}))
	defer srv.Close()

	g := NewGrok("xai-secret-key")
	g.baseURL = srv.URL
	_, _, err := g.streamOnce(context.Background(), g.buildParams(wire.Request{
		Model:    catalog.ModelGrok47,
		Messages: []wire.Message{{Role: "user", Blocks: []wire.Block{wire.TextBlock("hi")}}},
	}, 1024), wire.Request{Model: catalog.ModelGrok47}, wire.StreamHandler{})
	if err == nil {
		t.Fatal("expected error")
	}
	if strings.Contains(err.Error(), "apierror.Error") {
		t.Fatalf("string error leaked sdk unmarshal failure: %v", err)
	}
	if !strings.Contains(err.Error(), "429") || !strings.Contains(err.Error(), "rate limit exceeded") {
		t.Fatalf("expected status 429 + real message, got: %v", err)
	}
}

// TestGrokReasoningEffort: Grok 4.7 takes low, medium, high and xhigh as-is
// (max was already resolved to xhigh by the catalog), and since xAI can't turn
// reasoning off, EffortOff sends low. OpenAI keeps none for off, and a model
// with a catalog floor (GPT-6.2 Astra) gets the floor instead.
func TestGrokReasoningEffort(t *testing.T) {
	g := NewGrok("k")
	for _, c := range []struct {
		eff  wire.Effort
		want string
	}{
		{wire.EffortXhigh, "xhigh"},
		{wire.EffortHigh, "high"},
		{wire.EffortMedium, "medium"},
		{wire.EffortLow, "low"},
		{wire.EffortOff, "low"},
	} {
		if got := string(g.effortFor(catalog.ModelGrok47, c.eff)); got != c.want {
			t.Errorf("grok effortFor(%v) = %q, want %q", c.eff, got, c.want)
		}
	}
	o := NewOpenAI("k")
	if got := string(o.effortFor("luna", wire.EffortOff)); got != "none" {
		t.Errorf("openai luna effortFor(off) = %q, want none", got)
	}
	if got := string(o.effortFor("astra", wire.EffortOff)); got != "low" {
		t.Errorf("openai astra effortFor(off) = %q, want its catalog floor low", got)
	}
}

// TestGrokNoEncryptedInclude: the encrypted-reasoning includable is OpenAI-only —
// grok requests must not carry it (xAI rejects unknown includables).
func TestGrokNoEncryptedInclude(t *testing.T) {
	g := NewGrok("k")
	p := g.buildParams(wire.Request{Model: catalog.ModelGrok47}, 4096)
	if len(p.Include) != 0 {
		t.Fatalf("grok must not request includables: %v", p.Include)
	}
	if p2 := NewOpenAI("k").buildParams(wire.Request{Model: catalog.ModelTerra}, 4096); len(p2.Include) == 0 {
		t.Fatal("openai must keep the encrypted-reasoning includable")
	}
}

// TestGrokModelReturnsGrok46 locks that Model() returns the grok-4.6 id.
func TestGrokModelReturnsGrok46(t *testing.T) {
	g := NewGrok("key")
	if g.Model() != catalog.ModelGrok47 {
		t.Errorf("Model() = %q, want %q", g.Model(), catalog.ModelGrok47)
	}
}
