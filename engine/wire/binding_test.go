package wire

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestExecutionBindingValidate(t *testing.T) {
	valid := ExecutionBinding{ContextID: "ctx", Model: "label", Provider: "vendor", Source: "source", Account: "account", WireModel: "wire-id", Destination: "https://example.invalid"}
	if err := valid.Validate(); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name  string
		clear func(*ExecutionBinding)
	}{
		{"context", func(b *ExecutionBinding) { b.ContextID = "" }},
		{"model", func(b *ExecutionBinding) { b.Model = "" }},
		{"provider", func(b *ExecutionBinding) { b.Provider = "" }},
		{"source", func(b *ExecutionBinding) { b.Source = "" }},
		{"wire model", func(b *ExecutionBinding) { b.WireModel = "" }},
		{"destination", func(b *ExecutionBinding) { b.Destination = "" }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b := valid
			tc.clear(&b)
			if err := b.Validate(); err == nil {
				t.Fatal("expected incomplete binding to fail")
			}
		})
	}
	withoutAccount := valid
	withoutAccount.Account = ""
	if err := withoutAccount.Validate(); err != nil {
		t.Fatalf("credential sources need not expose an account ID: %v", err)
	}
	data, err := json.Marshal(valid)
	if err != nil {
		t.Fatal(err)
	}
	for _, forbidden := range []string{"token", "secret", "authorization", "api_key"} {
		if strings.Contains(strings.ToLower(string(data)), forbidden) {
			t.Fatalf("binding unexpectedly contains %q: %s", forbidden, data)
		}
	}
}
