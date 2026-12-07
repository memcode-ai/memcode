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
	status  int // non-zero: answer every call with this HTTP status
}

func (f *fakeVendor) serve() *httptest.Server {
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		f.mu.Lock()
		m, _ := body["model"].(string)
		f.models = append(f.models, m)
		f.headers = append(f.headers, r.Header.Clone())
		status := f.status
		f.mu.Unlock()
		if status != 0 {
			w.WriteHeader(status)
			_, _ = w.Write([]byte(`{"error":{"message":"quota"}}`))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"x","choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}],"usage":{"prompt_tokens":1,"completion_tokens":1}}`))
	}))
}

func laneFor(t *testing.T, vendor, name, model, baseURL string, headers map[string]string) lane {
	t.Helper()
	ep := Endpoint{Name: name, BaseURL: baseURL, Key: "k", Model: model, Headers: headers}
	return lane{vendor: vendor, kind: laneSub, ep: ep, c: dialEndpoint(ep)}
}

func lazyWith(base *conn, lanes []lane) *Lazy {
	l := &Lazy{}
	if base != nil {
		l.c.Store(base)
	}
	l.lanes.Store(&lanes)
	return l
}

func req(pin string) wire.Request {
	return wire.Request{Pin: pin, Messages: []wire.Message{{Role: "user", Blocks: []wire.Block{wire.TextBlock("hi")}}}}
}

// Explicit lane dispatch translates the selected label, preserves identity
// headers and provenance, and never sends mismatches to the gateway.
func TestLaneDispatchMatrix(t *testing.T) {
	anth := &fakeVendor{}
	anthSrv := anth.serve()
	defer anthSrv.Close()
	base := &fakeVendor{}
	baseSrv := base.serve()
	defer baseSrv.Close()

	lanes := []lane{laneFor(t, "anthropic", "claude-sub", "claude-sonnet-5", anthSrv.URL, map[string]string{"X-Lane-Probe": "A"})}
	baseEp := Endpoint{Name: "gw", BaseURL: baseSrv.URL, Key: "g"}
	l := lazyWith(dialEndpoint(baseEp), lanes)

	// The explicitly selected Anthropic lane receives the translated model.
	b, err := l.NewExecutionBinding("opus", "claude-sub")
	if err != nil {
		t.Fatal(err)
	}
	r := req("opus")
	r.Binding = &b
	resp, err := l.Complete(context.Background(), r)
	if err != nil {
		t.Fatalf("lane turn: %v", err)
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
	// claude-opus-5 is a retired alias, so the lane serves its replacement.
	if len(anth.models) != 1 || anth.models[0] != "claude-opus-5-5" {
		t.Errorf("anthropic lane saw models %v, want [claude-opus-5-5]", anth.models)
	}
	for _, h := range anth.headers {
		if h.Get("X-Lane-Probe") != "A" {
			t.Error("lane identity header missing on lane request")
		}
	}
	anth.mu.Unlock()
	base.mu.Lock()
	if len(base.models) != 0 {
		t.Errorf("base unexpectedly received requests: %v", base.models)
	}
	base.mu.Unlock()
}

// An attached lane does not make an unselected request valid.
func TestLaneDispatchNoBase(t *testing.T) {
	anth := &fakeVendor{}
	srv := anth.serve()
	defer srv.Close()
	l := lazyWith(nil, []lane{laneFor(t, "anthropic", "claude-sub", "claude-sonnet-5", srv.URL, nil)})

	for _, model := range []string{"kimi-k3", ""} {
		if _, err := l.Complete(context.Background(), req(model)); !errors.Is(err, ErrMissingBinding) {
			t.Fatalf("unselected model %q: %v, want ErrMissingBinding", model, err)
		}
	}
	anth.mu.Lock()
	defer anth.mu.Unlock()
	if len(anth.models) != 0 {
		t.Fatalf("unselected requests reached the lane: %v", anth.models)
	}
}

// C5: lane 429 classifies as ErrLaneExhausted; 404 stays an ordinary error.
func TestLaneExhaustedClassification(t *testing.T) {
	anth := &fakeVendor{status: 429}
	srv := anth.serve()
	defer srv.Close()
	base := &fakeVendor{}
	baseSrv := base.serve()
	defer baseSrv.Close()

	l := lazyWith(dialEndpoint(Endpoint{Name: "gw", BaseURL: baseSrv.URL, Key: "g"}),
		[]lane{laneFor(t, "anthropic", "claude-sub", "claude-sonnet-5", srv.URL, nil)})

	b, err := l.NewExecutionBinding("sonnet", "claude-sub")
	if err != nil {
		t.Fatal(err)
	}
	r := req("sonnet")
	r.Binding = &b
	_, err = l.Complete(context.Background(), r)
	var exh *ErrLaneExhausted
	if !errors.As(err, &exh) {
		t.Fatalf("err = %v, want ErrLaneExhausted", err)
	}
	base.mu.Lock()
	if len(base.models) != 0 {
		t.Errorf("bound exhaustion reached the base: %v", base.models)
	}
	base.mu.Unlock()
	if exh.Lane.Name != "claude-sub" {
		t.Errorf("Lane.Name = %q", exh.Lane.Name)
	}

	anth.mu.Lock()
	anth.status = 404
	anth.mu.Unlock()
	_, err = l.Complete(context.Background(), r)
	var exhAgain *ErrLaneExhausted
	if errors.As(err, &exhAgain) {
		t.Fatalf("model-404 classified as exhaustion: %v", err)
	}
	if err == nil {
		t.Fatal("model-404 must still be an error")
	}
}

// Transitions: /login swaps base only; lanes persist. /logout keeps lanes.
func TestCredentialSwapsPreserveLanes(t *testing.T) {
	anth := &fakeVendor{}
	srv := anth.serve()
	defer srv.Close()
	l := lazyWith(nil, []lane{laneFor(t, "anthropic", "claude-sub", "claude-sonnet-5", srv.URL, nil)})

	l.SetCredentials("http://127.0.0.1:0", "memcode_x")
	if got := len(l.Lanes()); got != 1 {
		t.Fatalf("lanes after SetCredentials = %d, want 1", got)
	}
	l.ClearCredentials()
	if got := len(l.Lanes()); got != 1 {
		t.Fatalf("lanes after ClearCredentials = %d, want 1", got)
	}
	if !l.Connected() {
		t.Fatal("lanes-only session must report Connected")
	}
}

// Codex and Copilot are both available for explicit selection.
func TestOpenAIFamilyLanesRemainDistinct(t *testing.T) {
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
	restoreDial := dialLane
	defer func() { dialLane = restoreDial }()
	dialLane = func(ep Endpoint) *conn { return &conn{ep: &ep} }

	t.Setenv(EnvCredentials, "codex,copilot")
	t.Setenv(EnvCredentialSource, "")
	if lanes := buildLanes(); len(lanes) != 2 || lanes[0].ep.Name != "codex" || lanes[1].ep.Name != "copilot" {
		t.Fatalf("codex,copilot → %+v, want both lanes", lanesNames(lanes))
	}
	t.Setenv(EnvCredentials, "copilot,codex")
	if lanes := buildLanes(); len(lanes) != 2 || lanes[0].ep.Name != "copilot" || lanes[1].ep.Name != "codex" {
		t.Fatalf("copilot,codex → %+v, want both lanes", lanesNames(lanes))
	}
}

func lanesNames(ls []lane) []string {
	var out []string
	for _, l := range ls {
		out = append(out, l.ep.Name)
	}
	return out
}

// PlannedBackend predicts route's choice without dispatching: the pin's family
// lane when one is attached, "" when the turn rides the base (gateway).
func TestPlannedBackendMatchesRoute(t *testing.T) {
	lanes := []lane{laneFor(t, "anthropic", "claude-sub", "claude-sonnet-5", "http://127.0.0.1:0", nil)}
	l := lazyWith(dialEndpoint(Endpoint{Name: "gw", BaseURL: "http://127.0.0.1:0", Key: "g"}), lanes)
	if got := l.PlannedBackend("opus"); got != "claude-sub" {
		t.Errorf("PlannedBackend(opus) = %q, want claude-sub", got)
	}
	if got := l.PlannedBackend("gpt-6-sol"); got != "" {
		t.Errorf("PlannedBackend(gpt-6-sol) = %q, want \"\" (gateway)", got)
	}
	signedOut := lazyWith(nil, lanes)
	if got := signedOut.PlannedBackend("gpt-6-sol"); got != "" {
		t.Errorf("PlannedBackend(gpt-6-sol) with no lane or base = %q, want \"\"", got)
	}
}
