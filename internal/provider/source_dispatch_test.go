package provider

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"github.com/memcode-ai/memcode/internal/wire"
)

// fakeVendor is a minimal chat-completions host recording what reached it.
type fakeVendor struct {
	mu      sync.Mutex
	models  []string
	headers []http.Header
	status  int         // non-zero: answer every call with this HTTP status
	errBody string      // error body for status (default {"error":{"message":"quota"}})
	errHdr  http.Header // extra response headers for status
}

func (f *fakeVendor) serve() *httptest.Server {
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		f.mu.Lock()
		m, _ := body["model"].(string)
		f.models = append(f.models, m)
		f.headers = append(f.headers, r.Header.Clone())
		status, errBody, errHdr := f.status, f.errBody, f.errHdr
		f.mu.Unlock()
		if status != 0 {
			for k, v := range errHdr {
				w.Header()[k] = v
			}
			w.WriteHeader(status)
			if errBody == "" {
				errBody = `{"error":{"message":"quota"}}`
			}
			_, _ = w.Write([]byte(errBody))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"x","choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}],"usage":{"prompt_tokens":1,"completion_tokens":1}}`))
	}))
}

func sourceFor(t *testing.T, vendor, name, model, baseURL string, headers map[string]string) credSource {
	t.Helper()
	ep := Endpoint{Name: name, BaseURL: baseURL, Key: "k", Model: model, Headers: headers}
	return credSource{vendor: vendor, kind: sourceSub, ep: ep, c: dialEndpoint(ep)}
}

func lazyWith(base *conn, sources []credSource) *Lazy {
	l := &Lazy{}
	if base != nil {
		l.c.Store(base)
	}
	l.sources.Store(&sources)
	return l
}

func req(pin string) wire.Request {
	return wire.Request{Pin: pin, Messages: []wire.Message{{Role: "user", Blocks: []wire.Block{wire.TextBlock("hi")}}}}
}

// Bound dispatch translates the selected label, preserves the source's
// identity headers and provenance, and never sends mismatches to the gateway.
func TestSourceDispatchMatrix(t *testing.T) {
	anth := &fakeVendor{}
	anthSrv := anth.serve()
	defer anthSrv.Close()
	base := &fakeVendor{}
	baseSrv := base.serve()
	defer baseSrv.Close()

	sources := []credSource{sourceFor(t, "anthropic", "claude-sub", "claude-sonnet-5", anthSrv.URL, map[string]string{"X-Source-Probe": "A"})}
	baseEp := Endpoint{Name: "gw", BaseURL: baseSrv.URL, Key: "g"}
	l := lazyWith(dialEndpoint(baseEp), sources)

	// The explicitly selected Anthropic source receives the translated model.
	b, err := l.NewExecutionBinding("opus", "claude-sub")
	if err != nil {
		t.Fatal(err)
	}
	r := req("opus")
	r.Binding = &b
	resp, err := l.Complete(context.Background(), r)
	if err != nil {
		t.Fatalf("bound turn: %v", err)
	}
	if resp.Backend != "claude-sub" {
		t.Fatalf("Backend = %q, want claude-sub", resp.Backend)
	}
	for _, model := range []string{"kimi-k3", "custom-x"} {
		r.Pin = model
		if _, err := l.Complete(context.Background(), r); err == nil {
			t.Fatalf("unexpected model %q accepted", model)
		}
	}

	anth.mu.Lock()
	// claude-opus-5 is a retired alias, so the source serves its replacement.
	if len(anth.models) != 1 || anth.models[0] != "claude-opus-5-5" {
		t.Errorf("anthropic source saw models %v, want [claude-opus-5-5]", anth.models)
	}
	for _, h := range anth.headers {
		if h.Get("X-Source-Probe") != "A" {
			t.Error("source identity header missing on its request")
		}
	}
	anth.mu.Unlock()
	base.mu.Lock()
	if len(base.models) != 0 {
		t.Errorf("base unexpectedly received requests: %v", base.models)
	}
	base.mu.Unlock()
}

// An attached source does not make an unbound request valid.
func TestSourceDispatchNoBase(t *testing.T) {
	anth := &fakeVendor{}
	srv := anth.serve()
	defer srv.Close()
	l := lazyWith(nil, []credSource{sourceFor(t, "anthropic", "claude-sub", "claude-sonnet-5", srv.URL, nil)})

	for _, model := range []string{"kimi-k3", ""} {
		if _, err := l.Complete(context.Background(), req(model)); !errors.Is(err, ErrMissingBinding) {
			t.Fatalf("unselected model %q: %v, want ErrMissingBinding", model, err)
		}
	}
	anth.mu.Lock()
	defer anth.mu.Unlock()
	if len(anth.models) != 0 {
		t.Fatalf("unselected requests reached the source: %v", anth.models)
	}
}

// A bound source's 429 classifies as ErrQuotaExhausted; 404 stays an ordinary error.
func TestQuotaExhaustedClassification(t *testing.T) {
	anth := &fakeVendor{status: 429}
	srv := anth.serve()
	defer srv.Close()
	base := &fakeVendor{}
	baseSrv := base.serve()
	defer baseSrv.Close()

	l := lazyWith(dialEndpoint(Endpoint{Name: "gw", BaseURL: baseSrv.URL, Key: "g"}),
		[]credSource{sourceFor(t, "anthropic", "claude-sub", "claude-sonnet-5", srv.URL, nil)})

	b, err := l.NewExecutionBinding("sonnet", "claude-sub")
	if err != nil {
		t.Fatal(err)
	}
	r := req("sonnet")
	r.Binding = &b
	_, err = l.Complete(context.Background(), r)
	var exh *ErrQuotaExhausted
	if !errors.As(err, &exh) {
		t.Fatalf("err = %v, want ErrQuotaExhausted", err)
	}
	base.mu.Lock()
	if len(base.models) != 0 {
		t.Errorf("bound exhaustion reached the base: %v", base.models)
	}
	base.mu.Unlock()
	if exh.Source.Name != "claude-sub" {
		t.Errorf("Source.Name = %q", exh.Source.Name)
	}

	anth.mu.Lock()
	anth.status = 404
	anth.mu.Unlock()
	_, err = l.Complete(context.Background(), r)
	var exhAgain *ErrQuotaExhausted
	if errors.As(err, &exhAgain) {
		t.Fatalf("model-404 classified as exhaustion: %v", err)
	}
	if err == nil {
		t.Fatal("model-404 must still be an error")
	}
}

// Transitions: /login swaps base only; sources persist. /logout keeps them.
func TestCredentialSwapsPreserveSources(t *testing.T) {
	anth := &fakeVendor{}
	srv := anth.serve()
	defer srv.Close()
	l := lazyWith(nil, []credSource{sourceFor(t, "anthropic", "claude-sub", "claude-sonnet-5", srv.URL, nil)})

	l.SetCredentials("http://127.0.0.1:0", "memcode_x")
	if got := len(l.Sources()); got != 1 {
		t.Fatalf("sources after SetCredentials = %d, want 1", got)
	}
	l.ClearCredentials()
	if got := len(l.Sources()); got != 1 {
		t.Fatalf("sources after ClearCredentials = %d, want 1", got)
	}
	if !l.Connected() {
		t.Fatal("sources-only session must report Connected")
	}
}

// Codex and Copilot are both available for explicit selection.
func TestOpenAIFamilySourcesRemainDistinct(t *testing.T) {
	restore := resolveSourceFn
	defer func() { resolveSourceFn = restore }()
	resolveSourceFn = func(source string) (Endpoint, bool) {
		switch source {
		case "codex":
			return Endpoint{Name: "codex", BaseURL: "http://codex.invalid", Key: "k", Model: "gpt-5.6-terra"}, true
		case "copilot":
			return Endpoint{Name: "copilot", BaseURL: "http://copilot.invalid", Key: "k", Model: "gpt-4o"}, true
		}
		return Endpoint{}, false
	}
	restoreDial := dialSource
	defer func() { dialSource = restoreDial }()
	dialSource = func(ep Endpoint) *conn { return &conn{ep: &ep} }

	t.Setenv(EnvCredentials, "codex,copilot")
	t.Setenv(EnvCredentialSource, "")
	if got := buildSources(); len(got) != 2 || got[0].ep.Name != "codex" || got[1].ep.Name != "copilot" {
		t.Fatalf("codex,copilot → %+v, want both sources", sourceNames(got))
	}
	t.Setenv(EnvCredentials, "copilot,codex")
	if got := buildSources(); len(got) != 2 || got[0].ep.Name != "copilot" || got[1].ep.Name != "codex" {
		t.Fatalf("copilot,codex → %+v, want both sources", sourceNames(got))
	}
}

func sourceNames(ls []credSource) []string {
	var out []string
	for _, l := range ls {
		out = append(out, l.ep.Name)
	}
	return out
}
