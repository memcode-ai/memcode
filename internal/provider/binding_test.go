package provider

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/memcode-ai/memcode/internal/wire"
)

func TestMissingBindingSendsNothing(t *testing.T) {
	fake := &fakeVendor{}
	srv := fake.serve()
	defer srv.Close()
	l := lazyWith(dialEndpoint(Endpoint{Name: "gateway", BaseURL: srv.URL}), nil)
	if _, err := l.Complete(context.Background(), req("sol")); err == nil {
		t.Fatal("missing binding accepted")
	}
	if _, err := l.Stream(context.Background(), req("sol"), wire.StreamHandler{}); err == nil {
		t.Fatal("missing stream binding accepted")
	}
	fake.mu.Lock()
	defer fake.mu.Unlock()
	if len(fake.models) != 0 {
		t.Fatalf("unexpected outbound requests: %v", fake.models)
	}
}

func TestBoundDispatchRejectsMismatchesWithoutOutboundRequests(t *testing.T) {
	fake := &fakeVendor{}
	srv := fake.serve()
	defer srv.Close()
	codex := laneFor(t, "openai", "codex", "unused", srv.URL, map[string]string{"ChatGPT-Account-Id": "acct-1"})
	l := lazyWith(nil, []lane{codex})
	b, err := l.NewExecutionBinding("sol", "codex")
	if err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		name   string
		mutate func(*wire.Request)
	}{
		{"model", func(r *wire.Request) { r.Pin = "opus" }},
		{"wire model", func(r *wire.Request) { r.Model = "other" }},
		{"provider", func(r *wire.Request) { r.Binding.Provider = "other" }},
		{"lane", func(r *wire.Request) { r.Binding.Lane = "other" }},
		{"account", func(r *wire.Request) { r.Binding.Account = "other" }},
		{"destination", func(r *wire.Request) { r.Binding.Destination = "https://other.invalid" }},
		{"capabilities", func(r *wire.Request) { r.Binding.Capabilities.Vision = !r.Binding.Capabilities.Vision }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			copy := b
			r := req("sol")
			r.Binding = &copy
			tc.mutate(&r)
			if _, err := l.Complete(context.Background(), r); err == nil {
				t.Fatal("mismatch accepted")
			}
			if _, err := l.Stream(context.Background(), r, wire.StreamHandler{}); err == nil {
				t.Fatal("stream mismatch accepted")
			}
		})
	}
	fake.mu.Lock()
	defer fake.mu.Unlock()
	if len(fake.models) != 0 {
		t.Fatalf("mismatches sent outbound requests: %v", fake.models)
	}
}

func TestBoundDispatchUsesSelectedLaneAfterReordering(t *testing.T) {
	first := &fakeVendor{}
	firstServer := first.serve()
	defer firstServer.Close()
	second := &fakeVendor{}
	secondServer := second.serve()
	defer secondServer.Close()
	copilot := laneFor(t, "openai", "copilot", "unused", firstServer.URL, nil)
	codex := laneFor(t, "openai", "codex", "unused", secondServer.URL, map[string]string{"ChatGPT-Account-Id": "acct-1"})
	l := lazyWith(nil, []lane{copilot, codex})
	b, err := l.NewExecutionBinding("sol", "codex")
	if err != nil {
		t.Fatal(err)
	}
	r := req("sol")
	r.Binding = &b
	if _, err := l.Complete(context.Background(), r); err != nil {
		t.Fatal(err)
	}
	first.mu.Lock()
	defer first.mu.Unlock()
	second.mu.Lock()
	defer second.mu.Unlock()
	if len(first.models) != 0 || len(second.models) != 1 || second.models[0] != b.WireModel {
		t.Fatalf("wrong outbound selection: first=%v second=%v", first.models, second.models)
	}
	if got := second.headers[0].Get("ChatGPT-Account-Id"); got != b.Account {
		t.Fatalf("account = %q", got)
	}
}

func TestNewExecutionBindingRequiresExplicitVerifiableLane(t *testing.T) {
	codex := laneFor(t, "openai", "codex", "unused", "https://chatgpt.com/backend-api/codex", map[string]string{"ChatGPT-Account-Id": "acct-1"})
	claude := laneFor(t, "anthropic", "claude-sub", "unused", "https://api.anthropic.com", nil)
	l := lazyWith(nil, []lane{codex, claude})
	b, err := l.NewExecutionBinding("sol", "codex")
	if err != nil {
		t.Fatal(err)
	}
	if b.ContextID == "" || b.Account != "acct-1" || b.Lane != "codex" || b.Provider != "openai" || b.WireModel == "" {
		t.Fatalf("incorrect binding: %+v", b)
	}
	next, err := l.NewExecutionBinding("sol", "codex")
	if err != nil || next.ContextID == b.ContextID {
		t.Fatalf("selections must create distinct contexts: %+v, %v", next, err)
	}
	for _, tc := range []struct{ model, lane string }{
		{"", "codex"}, {"sol", ""}, {"sol", "missing"},
		{"opus", "codex"}, {"not-in-catalog", "codex"},
	} {
		if _, err := l.NewExecutionBinding(tc.model, tc.lane); err == nil {
			t.Errorf("expected model=%q lane=%q to fail", tc.model, tc.lane)
		}
	}
	if _, err := l.NewExecutionBinding("opus", "claude-sub"); err != nil {
		t.Fatalf("subscription source without account ID: %v", err)
	}
	ownEP := Endpoint{Name: "openai", BaseURL: "https://api.openai.com", Key: "sk-test"}
	own := lane{vendor: "openai", kind: laneOwnKey, ep: ownEP, c: dialEndpoint(ownEP)}
	l.lanes.Store(&[]lane{own})
	if _, err := l.NewExecutionBinding("sol", "ownkey:openai"); err != nil {
		t.Fatalf("API key source without account ID: %v", err)
	}
	codex.ep.Headers = nil
	l.lanes.Store(&[]lane{codex})
	if _, err := l.NewExecutionBinding("sol", "codex"); err == nil || !strings.Contains(err.Error(), "account") {
		t.Fatalf("missing account must fail: %v", err)
	}
}

// countingServer records every request on any path, so a test can assert that
// a refused call sent NOTHING (turns and side channels alike).
func countingServer(t *testing.T) (*httptest.Server, *[]string) {
	t.Helper()
	var mu sync.Mutex
	var paths []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		paths = append(paths, r.URL.Path)
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"x","choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}],"usage":{"prompt_tokens":1,"completion_tokens":1}}`))
	}))
	t.Cleanup(srv.Close)
	return srv, &paths
}

// An API-key endpoint binds by credential identity (a one-way key fingerprint),
// with no account identity required, and serves normally. Swapping the key
// under the binding is refused before anything is sent.
func TestEndpointBindingUsesCredentialIdentity(t *testing.T) {
	fake := &fakeVendor{}
	srv := fake.serve()
	defer srv.Close()
	ep := Endpoint{Name: "local", BaseURL: srv.URL + "/v1", Key: "sk-secret-one", Model: "local-model"}
	l := lazyWith(dialEndpoint(ep), nil)

	b, err := l.DefaultExecutionBinding("")
	if err != nil {
		t.Fatal(err)
	}
	if b.Lane != LaneEndpoint || b.Model != "local-model" || b.Account != "" || !strings.HasPrefix(b.Credential, "key:") {
		t.Fatalf("binding = %+v", b)
	}
	if strings.Contains(b.Credential, "sk-secret-one") {
		t.Fatal("binding carries credential material")
	}
	r := req("local-model")
	r.Binding = &b
	if _, err := l.Complete(context.Background(), r); err != nil {
		t.Fatalf("bound endpoint call: %v", err)
	}

	swapped := ep
	swapped.Key = "sk-secret-two"
	l.c.Store(dialEndpoint(swapped))
	if _, err := l.Complete(context.Background(), r); err == nil {
		t.Fatal("credential swap accepted")
	}
	if _, err := l.Stream(context.Background(), r, wire.StreamHandler{}); err == nil {
		t.Fatal("credential swap accepted on stream")
	}
	fake.mu.Lock()
	defer fake.mu.Unlock()
	if len(fake.models) != 1 {
		t.Fatalf("outbound requests = %v, want only the one before the swap", fake.models)
	}
}

// The default lane for a model is its vendor's attached lane when one exists,
// else the gateway — decided once, at binding time.
func TestDefaultBindingPrefersVendorLaneThenGateway(t *testing.T) {
	claude := laneFor(t, "anthropic", "claude-sub", "unused", "https://api.anthropic.com", nil)
	gw := dial("https://gateway.invalid", "memcode_token")
	l := lazyWith(gw, []lane{claude})
	if b, err := l.DefaultExecutionBinding("opus"); err != nil || b.Lane != "claude-sub" {
		t.Fatalf("opus → %+v, %v; want claude-sub", b, err)
	}
	b, err := l.DefaultExecutionBinding("sol")
	if err != nil || b.Lane != LaneGateway || b.Destination != "https://gateway.invalid" || !strings.HasPrefix(b.Credential, "key:") {
		t.Fatalf("sol → %+v, %v; want the gateway", b, err)
	}
	signedOut := lazyWith(nil, nil)
	if _, err := signedOut.DefaultExecutionBinding("sol"); !errors.Is(err, ErrNotLoggedIn) {
		t.Fatalf("signed out = %v, want ErrNotLoggedIn", err)
	}
}

// A plain connection (the non-lazy constructor's provider) refuses unbound
// inference and requests bound elsewhere, sending nothing.
func TestConnRefusesUnboundAndForeignRequests(t *testing.T) {
	srv, paths := countingServer(t)
	c := dialEndpoint(Endpoint{Name: "local", BaseURL: srv.URL + "/v1", Key: "k", Model: "m"})
	if _, err := c.Complete(context.Background(), req("m")); !errors.Is(err, ErrMissingBinding) {
		t.Fatalf("unbound = %v, want ErrMissingBinding", err)
	}
	b, err := c.DefaultExecutionBinding("")
	if err != nil {
		t.Fatal(err)
	}
	foreign := b
	foreign.Destination = "https://elsewhere.invalid"
	r := req("m")
	r.Binding = &foreign
	if _, err := c.Stream(context.Background(), r, wire.StreamHandler{}); err == nil {
		t.Fatal("foreign destination accepted")
	}
	if len(*paths) != 0 {
		t.Fatalf("refused calls reached the server: %v", *paths)
	}
	r.Binding = &b
	if _, err := c.Complete(context.Background(), r); err != nil {
		t.Fatalf("bound call: %v", err)
	}
	if len(*paths) != 1 {
		t.Fatalf("paths = %v, want exactly the bound call", *paths)
	}
}

// Side channels ride the bound lane or refuse: a session bound to a lane
// without native web search must not reach the gateway's search.
func TestBoundWebSearchNeverFallsBackToGateway(t *testing.T) {
	gwSrv, gwPaths := countingServer(t)
	codex := laneFor(t, "openai", "codex", "unused", "https://chatgpt.invalid/backend-api/codex", map[string]string{"ChatGPT-Account-Id": "acct-1"})
	l := lazyWith(dial(gwSrv.URL, "memcode_token"), []lane{codex})
	b, err := l.NewExecutionBinding("sol", "codex")
	if err != nil {
		t.Fatal(err)
	}
	ctx := WithBinding(context.Background(), b)
	var unbound *ErrSideChannelUnbound
	if _, err := l.WebSearch(ctx, "q"); !errors.As(err, &unbound) {
		t.Fatalf("web search = %v, want ErrSideChannelUnbound", err)
	}
	if _, err := l.WebFetch(ctx, "https://example.com"); !errors.As(err, &unbound) {
		t.Fatalf("web fetch = %v, want ErrSideChannelUnbound", err)
	}
	if len(*gwPaths) != 0 {
		t.Fatalf("gateway received %v", *gwPaths)
	}
	// Bound to the gateway itself, search runs there on the bound model.
	gb, err := l.NewExecutionBinding("sol", LaneGateway)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = l.WebSearch(WithBinding(context.Background(), gb), "q")
	if len(*gwPaths) != 1 || (*gwPaths)[0] != "/v1/websearch" {
		t.Fatalf("gateway paths = %v, want one /v1/websearch", *gwPaths)
	}
}
