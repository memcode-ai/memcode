package provider

import "testing"

// An exported provider key, with no memcode login and no explicit endpoint, is
// a CONNECTED exported key on the native vendor adapter — the account-free
// first turn. It must never outrank a real login or a configured endpoint.
func TestOwnKeyBackendSelection(t *testing.T) {
	t.Run("exported anthropic key attaches a native anthropic source", func(t *testing.T) {
		clearBackendEnv(t)
		t.Setenv("ANTHROPIC_API_KEY", "sk-ant-own")
		l := NewFromEnvLazy()
		if !l.Connected() {
			t.Fatal("an exported provider key must be a connected state")
		}
		if ep, ok := l.Endpoint(); ok {
			t.Fatalf("exported key must not put the TUI in endpoint mode: %+v", ep)
		}
		sources := l.sourceSet()
		if len(sources) != 1 || sources[0].vendor != "anthropic" || sources[0].kind != sourceOwnKey {
			t.Fatalf("exported keys = %+v, want one anthropic exported key", l.Sources())
		}
		if sources[0].ep.BaseURL != "https://api.anthropic.com" || sources[0].ep.Key != "sk-ant-own" {
			t.Fatalf("exported key endpoint resolved wrong: %+v", sources[0].ep)
		}
		if _, isNative := sources[0].c.turn.(*nativeShim); !isNative {
			t.Errorf("exported key on a vendor host must use the native adapter, got %T", sources[0].c.turn)
		}
		if sources[0].c.side != nil {
			t.Error("own-key mode has NO memcode side channel")
		}
	})

	t.Run("a memcode token becomes the base beside an exported key source", func(t *testing.T) {
		clearBackendEnv(t)
		t.Setenv("ANTHROPIC_API_KEY", "sk-ant-own")
		t.Setenv(EnvAPIToken, "memcode_tok")
		l := NewFromEnvLazy()
		if _, ok := l.Endpoint(); ok {
			t.Error("a memcode login must win over an ambient key")
		}
		if l.c.Load().side == nil {
			t.Error("the winning hosted backend must keep its side channel")
		}
		if sources := l.Sources(); len(sources) != 1 || sources[0].Kind != "ownkey" || sources[0].Vendor != "anthropic" {
			t.Fatalf("hosted session should keep the exported key as a credential source, got %+v", sources)
		}
	})

	t.Run("an explicit endpoint outranks an exported key", func(t *testing.T) {
		clearBackendEnv(t)
		t.Setenv("ANTHROPIC_API_KEY", "sk-ant-own")
		t.Setenv(EnvEndpointURL, "http://localhost:11434/v1")
		ep, ok := NewFromEnvLazy().Endpoint()
		if !ok || ep.BaseURL != "http://localhost:11434/v1" {
			t.Fatalf("an explicit MEMCODE_ENDPOINT_URL must win: %+v (ok=%v)", ep, ok)
		}
	})

	t.Run("no key, no backend", func(t *testing.T) {
		clearBackendEnv(t)
		if NewFromEnvLazy().Connected() {
			t.Error("an empty environment must not connect anything")
		}
	})

	// A source carries NO default model: the served model is always the
	// user's selection. MEMCODE_ENDPOINT_MODEL is an explicit configuration.
	t.Run("own key has no default model", func(t *testing.T) {
		clearBackendEnv(t)
		t.Setenv("ANTHROPIC_API_KEY", "sk-ant-own")
		if src := NewFromEnvLazy().sourceSet(); len(src) != 1 || src[0].ep.Model != "" {
			t.Fatalf("own-key source must not default a model: %+v", src)
		}
		t.Setenv(EnvEndpointModel, "claude-opus-5")
		if src := NewFromEnvLazy().sourceSet(); len(src) != 1 || src[0].ep.Model != "claude-opus-5" {
			t.Errorf("MEMCODE_ENDPOINT_MODEL must be honored: %+v", src)
		}
	})
}
