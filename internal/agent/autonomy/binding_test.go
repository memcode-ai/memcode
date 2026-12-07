package autonomy

import (
	"strings"
	"testing"

	"github.com/memcode-ai/memcode/internal/provider"
)

func clearEnv(t *testing.T) {
	t.Helper()
	for _, k := range []string{provider.EnvAPIToken, provider.EnvEndpointURL, provider.EnvEndpointKey, provider.EnvEndpointModel,
		provider.EnvCredentials, provider.EnvCredentialSource, "ANTHROPIC_API_KEY", "OPENAI_API_KEY"} {
		t.Setenv(k, "")
	}
}

// Unattended runs bind exactly the selected model and source; no selection
// means refusal, never the credential's default model.
func TestNewBoundRunnerIsExplicit(t *testing.T) {
	clearEnv(t)
	t.Setenv("ANTHROPIC_API_KEY", "sk-ant-own")
	prov := provider.NewFromEnvLazy()
	if _, err := NewBoundRunner(prov, "", ""); err == nil || !strings.Contains(err.Error(), "no model selected") {
		t.Fatalf("no selection must refuse, got %v", err)
	}
	r, err := NewBoundRunner(prov, "sonnet", "ownkey:anthropic")
	if err != nil {
		t.Fatal(err)
	}
	b, ok := r.ExecutionBinding()
	if !ok || b.Model != "sonnet" || b.Source != "ownkey:anthropic" {
		t.Fatalf("binding = %+v", b)
	}
	if _, err := NewBoundRunner(prov, "sonnet", "codex"); err == nil {
		t.Fatal("an unattached source must refuse, not substitute")
	}
}
