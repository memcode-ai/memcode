package provider

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/memcode-ai/memcode/internal/providers/provcore"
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
	codex := sourceFor(t, "openai", "codex", "unused", srv.URL, map[string]string{"ChatGPT-Account-Id": "acct-1"})
	l := lazyWith(nil, []credSource{codex})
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
		{"source", func(r *wire.Request) { r.Binding.Source = "other" }},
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

func TestBoundDispatchUsesSelectedSourceAfterReordering(t *testing.T) {
	first := &fakeVendor{}
	firstServer := first.serve()
	defer firstServer.Close()
	second := &fakeVendor{}
	secondServer := second.serve()
	defer secondServer.Close()
	copilot := sourceFor(t, "openai", "copilot", "unused", firstServer.URL, nil)
	codex := sourceFor(t, "openai", "codex", "unused", secondServer.URL, map[string]string{"ChatGPT-Account-Id": "acct-1"})
	l := lazyWith(nil, []credSource{copilot, codex})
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

func TestNewExecutionBindingRequiresAnAttachedSource(t *testing.T) {
	codex := sourceFor(t, "openai", "codex", "unused", "https://chatgpt.com/backend-api/codex", map[string]string{"ChatGPT-Account-Id": "acct-1"})
	claude := sourceFor(t, "anthropic", "claude-sub", "unused", "https://api.anthropic.com", nil)
	l := lazyWith(nil, []credSource{codex, claude})
	b, err := l.NewExecutionBinding("sol", "codex")
	if err != nil {
		t.Fatal(err)
	}
	if b.ContextID == "" || b.Account != "acct-1" || b.Source != "codex" || b.Provider != "openai" || b.WireModel == "" {
		t.Fatalf("incorrect binding: %+v", b)
	}
	next, err := l.NewExecutionBinding("sol", "codex")
	if err != nil || next.ContextID == b.ContextID {
		t.Fatalf("selections must create distinct contexts: %+v, %v", next, err)
	}
	for _, tc := range []struct{ model, source string }{
		{"", "codex"}, {"sol", ""}, {"sol", "missing"},
		{"opus", "codex"}, {"not-in-catalog", "codex"},
	} {
		if _, err := l.NewExecutionBinding(tc.model, tc.source); err == nil {
			t.Errorf("expected model=%q source=%q to fail", tc.model, tc.source)
		}
	}
	if _, err := l.NewExecutionBinding("opus", "claude-sub"); err != nil {
		t.Fatalf("subscription source without account ID: %v", err)
	}
	ownEP := Endpoint{Name: "openai", BaseURL: "https://api.openai.com", Key: "sk-test"}
	own := credSource{vendor: "openai", kind: sourceOwnKey, ep: ownEP, c: dialEndpoint(ownEP)}
	l.sources.Store(&[]credSource{own})
	if _, err := l.NewExecutionBinding("sol", "ownkey:openai"); err != nil {
		t.Fatalf("API key source without account ID: %v", err)
	}
	codex.ep.Headers = nil
	l.sources.Store(&[]credSource{codex})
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
	if b.Source != SourceEndpoint || b.Model != "local-model" || b.Account != "" || !strings.HasPrefix(b.Credential, "key:") {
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

// A model selected without a source binds to its preferred serving source: an
// attached subscription over own keys over the gateway, so /model opus with
// claude-sub attached just uses the subscription. Other sources stay
// reachable by name.
func TestDefaultBindingRequiresASingleServingSource(t *testing.T) {
	claude := sourceFor(t, "anthropic", "claude-sub", "unused", "https://api.anthropic.com", nil)
	gw := dial("https://gateway.invalid", "memcode_token")

	subOnly := lazyWith(nil, []credSource{claude})
	if b, err := subOnly.DefaultExecutionBinding("opus"); err != nil || b.Source != "claude-sub" {
		t.Fatalf("opus with only claude-sub → %+v, %v", b, err)
	}
	l := lazyWith(gw, []credSource{claude})
	b, err := l.DefaultExecutionBinding("sol")
	if err != nil || b.Source != SourceGateway || b.Destination != "https://gateway.invalid" || !strings.HasPrefix(b.Credential, "key:") {
		t.Fatalf("sol (gateway only) → %+v, %v; want the gateway", b, err)
	}
	if b, err := l.DefaultExecutionBinding("opus"); err != nil || b.Source != "claude-sub" {
		t.Fatalf("opus on gateway+claude-sub = %+v, %v; want the subscription", b, err)
	}
	if got := l.ServingSources("opus"); len(got) != 2 || got[0] != "claude-sub" || got[1] != SourceGateway {
		t.Fatalf("ServingSources(opus) = %v, want claude-sub first, then gateway", got)
	}
	if b, err := l.NewExecutionBinding("opus", SourceGateway); err != nil || b.Source != SourceGateway {
		t.Fatalf("explicit gateway = %+v, %v", b, err)
	}
	if b, err := l.NewExecutionBinding("opus", "claude-sub"); err != nil || b.Source != "claude-sub" {
		t.Fatalf("explicit claude-sub = %+v, %v", b, err)
	}
	copilot := sourceFor(t, "openai", "copilot", "unused", "https://api.githubcopilot.invalid", nil)
	codex := sourceFor(t, "openai", "codex", "unused", "https://chatgpt.invalid/backend-api/codex", map[string]string{"ChatGPT-Account-Id": "acct"})
	both := lazyWith(gw, []credSource{copilot, codex})
	if b, err := both.DefaultExecutionBinding("sol"); err != nil || b.Source != "codex" {
		t.Fatalf("codex+copilot+gateway default = %+v, %v; want codex", b, err)
	}
	if b, err := both.NewExecutionBinding("sol", "copilot"); err != nil || b.Source != "copilot" {
		t.Fatalf("explicit copilot = %+v, %v", b, err)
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

// Side channels ride the bound source or refuse: a session bound to a source
// without its own web search must not reach the gateway's search.
func TestBoundWebSearchNeverFallsBackToGateway(t *testing.T) {
	gwSrv, gwPaths := countingServer(t)
	codex := sourceFor(t, "openai", "codex", "unused", "https://chatgpt.invalid/backend-api/codex", map[string]string{"ChatGPT-Account-Id": "acct-1"})
	l := lazyWith(dial(gwSrv.URL, "memcode_token"), []credSource{codex})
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
	gb, err := l.NewExecutionBinding("sol", SourceGateway)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = l.WebSearch(WithBinding(context.Background(), gb), "q")
	if len(*gwPaths) != 1 || (*gwPaths)[0] != "/v1/websearch" {
		t.Fatalf("gateway paths = %v, want one /v1/websearch", *gwPaths)
	}
}

// A subscription's tokens rotate by design, so its credential identity is the
// source and account: a refreshed token keeps the binding, a different account
// (or a key swapped under an API-key source) refuses with nothing sent.
func TestSubscriptionIdentitySurvivesRotationNotAccountChange(t *testing.T) {
	fake := &fakeVendor{}
	srv := fake.serve()
	defer srv.Close()
	sub := sourceFor(t, "anthropic", "claude-sub", "unused", srv.URL, nil)
	sub.ep.Account = "acct-1"
	sub.c = dialEndpoint(sub.ep)
	l := lazyWith(nil, []credSource{sub})
	b, err := l.NewExecutionBinding("opus", "claude-sub")
	if err != nil {
		t.Fatal(err)
	}
	if b.Account != "acct-1" || b.Credential != "source:claude-sub" {
		t.Fatalf("binding identity = %q / %q", b.Account, b.Credential)
	}
	r := req("opus")
	r.Binding = &b

	rotated := sub
	rotated.ep.Key = "k-refreshed"
	rotated.c = dialEndpoint(rotated.ep)
	l.sources.Store(&[]credSource{rotated})
	if _, err := l.Complete(context.Background(), r); err != nil {
		t.Fatalf("token rotation broke the binding: %v", err)
	}

	other := rotated
	other.ep.Account = "acct-2"
	other.c = dialEndpoint(other.ep)
	l.sources.Store(&[]credSource{other})
	if _, err := l.Complete(context.Background(), r); err == nil {
		t.Fatal("a different account served the binding")
	}
	fake.mu.Lock()
	defer fake.mu.Unlock()
	if len(fake.models) != 1 {
		t.Fatalf("outbound requests = %v, want only the rotated-token call", fake.models)
	}
}

// End to end: a bound request whose server redirects it elsewhere is refused
// at the transport, on the redirect hop, and the other host receives nothing.
func TestBoundDispatchRefusesRedirectedInference(t *testing.T) {
	var elsewhere int32
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { atomic.AddInt32(&elsewhere, 1) }))
	defer other.Close()
	bound := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, other.URL+r.URL.Path, http.StatusTemporaryRedirect)
	}))
	defer bound.Close()
	l := lazyWith(dialEndpoint(Endpoint{Name: "local", BaseURL: bound.URL + "/v1", Key: "k", Model: "m"}), nil)
	b, err := l.DefaultExecutionBinding("")
	if err != nil {
		t.Fatal(err)
	}
	r := req("m")
	r.Binding = &b
	if _, err := l.Complete(context.Background(), r); !errors.Is(err, provcore.ErrOutboundMismatch) {
		t.Fatalf("redirected inference = %v, want ErrOutboundMismatch", err)
	}
	if n := atomic.LoadInt32(&elsewhere); n != 0 {
		t.Fatalf("redirect target received %d requests", n)
	}
}

// setPins replaces the control-plane pin cache for a test.
func setPins(t *testing.T, pins []PinnableModel) {
	t.Helper()
	pinCache.Lock()
	old, oldOK := pinCache.pins, pinCache.ok
	pinCache.pins, pinCache.ok = pins, true
	pinCache.Unlock()
	t.Cleanup(func() {
		pinCache.Lock()
		pinCache.pins, pinCache.ok = old, oldOK
		pinCache.Unlock()
	})
}

// A gateway binding names who pays — the user's key (byok_only) or credits —
// and sends it with every request (memcode_binding + memcode_billing). Adding
// or removing the key after binding refuses instead of switching payer.
func TestGatewayBindingNamesItsPayer(t *testing.T) {
	var bodies []string
	var mu sync.Mutex
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		mu.Lock()
		bodies = append(bodies, string(raw))
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"x","choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}],"usage":{"prompt_tokens":1,"completion_tokens":1}}`))
	}))
	defer srv.Close()
	setPins(t, []PinnableModel{{Label: "sonnet", Byok: true}})
	l := lazyWith(dial(srv.URL, "memcode_token"), nil)
	b, err := l.NewExecutionBinding("sonnet", SourceGateway)
	if err != nil {
		t.Fatal(err)
	}
	if b.Billing != "byok_only" {
		t.Fatalf("billing = %q, want byok_only", b.Billing)
	}
	r := req("sonnet")
	r.Binding = &b
	if _, err := l.Complete(context.Background(), r); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	sent := strings.Join(bodies, "\n")
	mu.Unlock()
	if !strings.Contains(sent, `"memcode_billing":"byok_only"`) || !strings.Contains(sent, `"memcode_binding":{"context_id":"`+b.ContextID+`","model":"sonnet","source":"gateway","billing":"byok_only","credential":"`+b.Credential+`"}`) {
		t.Fatalf("request did not carry its payer/binding:\n%s", sent)
	}
	setPins(t, []PinnableModel{{Label: "sonnet", Byok: false}}) // the key was removed
	if _, err := l.Complete(context.Background(), r); err == nil {
		t.Fatal("removing the key silently switched the binding to credits")
	}
	mu.Lock()
	defer mu.Unlock()
	if len(bodies) != 1 {
		t.Fatalf("requests = %d, want only the one before the key change", len(bodies))
	}
}
