package provider

import (
	"strings"
	"testing"
)

// Subscription sources are user-facing labels for credential sources.
func TestServingLabels(t *testing.T) {
	cases := map[string]string{
		"claude-sub": "claude",
		"codex":      "codex",
		"copilot":    "github",
		"grok-sub":   "grok",
		"ollama":     "ollama", // custom endpoints keep their own name
	}
	for in, want := range cases {
		if got := ServingLabel(in); got != want {
			t.Errorf("ServingLabel(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestSubscriptionEndpointName(t *testing.T) {
	for _, name := range []string{"claude-sub", "codex", "copilot", "grok-sub"} {
		if !SubscriptionEndpointName(name) {
			t.Errorf("SubscriptionEndpointName(%q) = false, want true", name)
		}
	}
	for _, name := range []string{"", "anthropic", "ollama", "memcode"} {
		if SubscriptionEndpointName(name) {
			t.Errorf("SubscriptionEndpointName(%q) = true, want false", name)
		}
	}
}

// A selected subscription that does not resolve is NOT replaced by an exported
// API key for the same vendor: binding the subscription refuses, and the own
// key is only ever its own, separately selectable source.
func TestSelectedSubscriptionNeverFallsBackToOwnKey(t *testing.T) {
	clearBackendEnv(t)
	t.Setenv("HOME", t.TempDir()) // no ~/.claude login
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv(EnvCredentials, "claude")
	t.Setenv("ANTHROPIC_API_KEY", "sk-ant-own")
	l := NewFromEnvLazy()
	if _, err := l.NewExecutionBinding("sonnet", "claude-sub"); err == nil {
		t.Fatal("an unresolved Claude subscription bound anyway")
	}
	b, err := l.NewExecutionBinding("sonnet", "ownkey:anthropic")
	if err != nil || b.Source != "ownkey:anthropic" {
		t.Fatalf("the own key must remain its own explicit source: %+v %v", b, err)
	}
	if _, ok := l.Endpoint(); ok {
		t.Fatal("no source may become an exclusive endpoint")
	}
}

func TestLazySelectedSubscriptionIsSourceNotEndpoint(t *testing.T) {
	restoreResolve := resolveSourceFn
	restoreDial := dialSource
	defer func() {
		resolveSourceFn = restoreResolve
		dialSource = restoreDial
	}()
	resolveSourceFn = func(source string) (Endpoint, bool) {
		if source != "claude" {
			return Endpoint{}, false
		}
		return Endpoint{Name: "claude-sub", BaseURL: "https://api.anthropic.com", Key: "oauth", Model: "claude-sonnet-5"}, true
	}
	dialSource = func(ep Endpoint) *conn { return &conn{ep: &ep} }

	t.Setenv(EnvCredentials, "claude")
	t.Setenv(EnvAPIToken, "memcode_x")
	withGateway := NewFromEnvLazy()
	if ep, ok := withGateway.Endpoint(); ok {
		t.Fatalf("Endpoint() = %+v, true; subscription must be a credential source beside the gateway", ep)
	}
	if sources := withGateway.Sources(); len(sources) != 1 || sources[0].Name != "claude-sub" {
		t.Fatalf("Sources() = %+v, want claude-sub source", sources)
	}
	if !withGateway.GatewayPresent() {
		t.Fatal("gateway token should remain the base while subscription is attached as a credential source")
	}

	t.Setenv(EnvAPIToken, "")
	sourcesOnly := NewFromEnvLazy()
	if ep, ok := sourcesOnly.Endpoint(); ok {
		t.Fatalf("sources-only Endpoint() = %+v, true; /model would open the endpoint picker again", ep)
	}
	if sources := sourcesOnly.Sources(); len(sources) != 1 || sources[0].Name != "claude-sub" {
		t.Fatalf("sources-only Sources() = %+v, want claude-sub source", sources)
	}
	if !sourcesOnly.Connected() {
		t.Fatal("sources-only session must be connected")
	}
	if sourcesOnly.GatewayPresent() {
		t.Fatal("sources-only session must not report a gateway base")
	}
}

func TestLazyMemcodeAccountKeepsAllSubscriptionSources(t *testing.T) {
	restoreResolve := resolveSourceFn
	restoreDial := dialSource
	defer func() {
		resolveSourceFn = restoreResolve
		dialSource = restoreDial
	}()
	resolveSourceFn = func(source string) (Endpoint, bool) {
		switch source {
		case "claude":
			return Endpoint{Name: "claude-sub", BaseURL: "https://api.anthropic.com", Key: "claude-oauth", Model: "claude-sonnet-5"}, true
		case "codex":
			return Endpoint{Name: "codex", BaseURL: "https://chatgpt.com/backend-api/codex", Key: "codex-oauth", Model: "gpt-5.6-terra"}, true
		default:
			return Endpoint{}, false
		}
	}
	dialSource = func(ep Endpoint) *conn { return &conn{ep: &ep} }

	t.Setenv(EnvCredentials, "claude,codex")
	t.Setenv(EnvAPIToken, "memcode_x")
	l := NewFromEnvLazy()
	if ep, ok := l.Endpoint(); ok {
		t.Fatalf("Endpoint() = %+v, true; subscriptions must not replace the memcode account backend", ep)
	}
	if !l.GatewayPresent() {
		t.Fatal("memcode account must remain the base backend")
	}
	sources := l.Sources()
	if len(sources) != 2 {
		t.Fatalf("Sources() = %+v, want claude and codex sources", sources)
	}
	want := map[string]string{"claude-sub": "anthropic", "codex": "openai"}
	for _, ln := range sources {
		if want[ln.Name] != ln.Vendor {
			t.Fatalf("unexpected source %+v in %+v", ln, sources)
		}
		delete(want, ln.Name)
	}
	if len(want) != 0 {
		t.Fatalf("missing sources: %+v from %+v", want, sources)
	}
}

// A retired model name never binds as its replacement: that would serve a
// different model than the one named. The refusal names the replacement.
func TestRetiredModelNameIsRefusedNotSubstituted(t *testing.T) {
	clearBackendEnv(t)
	t.Setenv("ANTHROPIC_API_KEY", "sk-ant-own")
	l := NewFromEnvLazy()
	_, err := l.NewExecutionBinding("gpt-oss-120b", "ownkey:anthropic")
	if err == nil || !strings.Contains(err.Error(), "retired") || !strings.Contains(err.Error(), "haiku") {
		t.Fatalf("retired alias must refuse and name its replacement, got %v", err)
	}
	if b, err := l.NewExecutionBinding("haiku", "ownkey:anthropic"); err != nil || b.Model != "haiku" {
		t.Fatalf("the live label binds: %+v %v", b, err)
	}
}
