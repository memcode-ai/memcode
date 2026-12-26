package wire

import (
	"fmt"
	"strings"
)

// ExecutionBinding identifies the model and credential authority selected for an
// execution. It contains no credential material. Values must be copied rather
// than modified after selection.
type ExecutionBinding struct {
	ContextID string `json:"context_id"`
	// Scope names what the binding authorizes: "" for the primary session,
	// or an operation ("advisor", "review") whose binding the user selected
	// separately for that one operation.
	Scope    string `json:"scope,omitempty"`
	Model    string `json:"model"`
	Provider string `json:"provider"`
	// Source names the credential source that serves the model: "gateway",
	// "endpoint", or an attached subscription/key ("claude-sub", "codex",
	// "ownkey:openai", …).
	Source  string `json:"source"`
	Account string `json:"account,omitempty"`
	// Credential identifies which configured credential serves the source (a
	// source name for refreshing tokens, else a one-way key fingerprint). It is
	// never credential material.
	Credential string `json:"credential,omitempty"`
	// Billing names which credential pays on the gateway source: "byok_only"
	// (the user's own key for this vendor) or "credits" (memcode credits).
	// Sent with every gateway request; the gateway enforces it and never
	// chooses. Empty for every other source.
	Billing      string       `json:"billing,omitempty"`
	WireModel    string       `json:"wire_model"`
	Destination  string       `json:"destination"`
	Capabilities Capabilities `json:"capabilities"`
}

// Capabilities is the snapshot used for the lifetime of an execution binding.
type Capabilities struct {
	ContextWindow int  `json:"context_window,omitempty"`
	Vision        bool `json:"vision,omitempty"`
	PDF           bool `json:"pdf,omitempty"`
	Reasoning     bool `json:"reasoning,omitempty"`
}

// Validate rejects incomplete bindings; transports must additionally compare
// the selected fields with their actual destination, account and outbound model.
func (b ExecutionBinding) Validate() error {
	for _, f := range []struct{ name, value string }{
		{"context ID", b.ContextID}, {"model", b.Model}, {"provider", b.Provider},
		{"source", b.Source}, {"wire model", b.WireModel}, {"destination", b.Destination},
	} {
		if strings.TrimSpace(f.value) == "" {
			return fmt.Errorf("execution binding missing %s; select a model and credential source", f.name)
		}
	}
	return nil
}
