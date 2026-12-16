package provider

import (
	"os"
	"strings"
	"testing"

	"github.com/memcode-ai/memcode/internal/wire"
)

func setEnv(t *testing.T, kv []string) {
	t.Helper()
	for _, e := range kv {
		k, v, _ := strings.Cut(e, "=")
		t.Setenv(k, v)
	}
}

func bedrockBinding() wire.ExecutionBinding {
	return wire.ExecutionBinding{ContextID: "c", Model: "claude-haiku-5-5", Provider: "anthropic", Source: "bedrock:dev",
		Account: "111111111111", Credential: "aws:111111111111:assumed-role/Dev", WireModel: "global.anthropic.claude-haiku-5-5",
		Destination: "https://bedrock-runtime.us-east-1.amazonaws.com"}
}

// A child must prove it bound the parent's exact payer: account, credential
// reference, region/endpoint and invocation id.
func TestChildBindingMustMatchParent(t *testing.T) {
	parent := bedrockBinding()
	setEnv(t, BindingEnvFor(parent))
	if err := VerifyChildBinding(parent); err != nil {
		t.Fatalf("identical binding refused: %v", err)
	}
	for name, mut := range map[string]func(*wire.ExecutionBinding){
		"account":     func(b *wire.ExecutionBinding) { b.Account = "222222222222" },
		"credential":  func(b *wire.ExecutionBinding) { b.Credential = "aws:111111111111:assumed-role/Admin" },
		"region":      func(b *wire.ExecutionBinding) { b.Destination = "https://bedrock-runtime.us-west-2.amazonaws.com" },
		"invocation":  func(b *wire.ExecutionBinding) { b.WireModel = "us.anthropic.claude-haiku-5-5" },
		"credential2": func(b *wire.ExecutionBinding) { b.Credential = "bedrock-key:0123456789abcdef" },
	} {
		child := parent
		mut(&child)
		if err := VerifyChildBinding(child); err == nil {
			t.Errorf("%s: child on a different payer was accepted", name)
		}
	}
}

// A Bedrock child that was only told model+source (no pins) refuses; it never
// resolves its own account.
func TestBedrockChildWithoutPinsFailsClosed(t *testing.T) {
	setEnv(t, BindingEnv("claude-haiku-5-5", "bedrock:dev"))
	t.Setenv(EnvBindAccount, "")
	// Unset the pins entirely (t.Setenv registered cleanup; emulate absence).
	for _, k := range []string{EnvBindAccount, EnvBindCredential, EnvBindWireModel, EnvBindDestination} {
		unsetEnv(t, k)
	}
	if err := VerifyChildBinding(bedrockBinding()); err == nil {
		t.Fatal("Bedrock child without the parent's pins was accepted")
	}
	// Non-Bedrock sources keep working with model+source only.
	b := bedrockBinding()
	b.Source = "claude-sub"
	if err := VerifyChildBinding(b); err != nil {
		t.Fatalf("non-Bedrock child refused: %v", err)
	}
}

// A bearer-key connection has no account: the empty account is still pinned.
func TestBearerChildPinsEmptyAccount(t *testing.T) {
	parent := bedrockBinding()
	parent.Account, parent.Credential = "", "bedrock-key:0123456789abcdef"
	setEnv(t, BindingEnvFor(parent))
	if err := VerifyChildBinding(parent); err != nil {
		t.Fatal(err)
	}
	other := parent
	other.Account = "111111111111"
	if err := VerifyChildBinding(other); err == nil {
		t.Fatal("child resolved an account the parent did not have")
	}
}

func unsetEnv(t *testing.T, k string) {
	t.Helper()
	t.Setenv(k, "x") // registers restore of the original value
	_ = os.Unsetenv(k)
}
