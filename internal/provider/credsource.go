package provider

// credsource.go — turning credentials the developer ALREADY has into a working
// backend, so the first turn needs no memcode account. The lowest-friction
// front door: someone with an exported provider key (the same key their shell
// already uses for `openai`, `curl api.anthropic.com`, another agent) gets a
// live agent with zero setup.
//
// Consent line: an EXPORTED ENV KEY is an explicit action by the user in their
// own shell, so activating it is consent-satisfied and silent. Credentials that
// live in ANOTHER tool's files or the OS keychain (a Claude Code / Codex login,
// a gh token) are NOT — the user signed into that tool, not memcode — so those
// sources never auto-activate here; they are offered only through the first-run
// wizard's explicit opt-in.
//
// Exported keys attach as their own credential sources beside a login or an
// endpoint (NewFromEnvLazy). None outranks another and none substitutes for
// another: a binding names exactly one source.

import (
	"context"
	"os"
	"strings"
	"time"

	"github.com/memcode-ai/memcode/internal/bedrock"
	"github.com/memcode-ai/memcode/internal/subscription/claudesub"
	"github.com/memcode-ai/memcode/internal/subscription/codex"
	"github.com/memcode-ai/memcode/internal/subscription/copilot"
	"github.com/memcode-ai/memcode/internal/subscription/grok"
)

// EnvCredentialSource names the explicitly-selected credential source. Empty =
// own exported keys only (the ambient path). Set to a subscription source
// ("copilot", …) — by the first-run wizard or by hand — to activate a login
// that lives in another tool's files/keychain, which never auto-activates.
const EnvCredentialSource = "MEMCODE_CREDENTIAL_SOURCE"

// ownKeyVendors lists the direct-provider hosts an exported ecosystem-standard
// key attaches as a credential source. Order carries no meaning: a binding
// names exactly one source, and none outranks another. Each BaseURL is a
// native host (native.go), so the key rides that vendor's own auth convention
// (Anthropic x-api-key, OpenAI Bearer) via the full-fidelity adapter — the same
// implementation the hosted gateway runs.
var ownKeyVendors = []struct {
	env     string
	baseURL string
	name    string
}{
	{"ANTHROPIC_API_KEY", "https://api.anthropic.com", "anthropic"},
	{"OPENAI_API_KEY", "https://api.openai.com/v1", "openai"},
}

// OwnKeyVendor reports the vendor name when a base URL is a direct-provider
// host memcode dials with an exported key ("anthropic", "openai"), ok=false for
// a generic/local endpoint. Lets diagnostics name an own-key backend for what
// it is instead of calling it a nameless "custom endpoint".
func OwnKeyVendor(baseURL string) (string, bool) {
	for _, v := range ownKeyVendors {
		if strings.EqualFold(strings.TrimRight(baseURL, "/"), v.baseURL) {
			return v.name, true
		}
	}
	return "", false
}

// ServingLabel maps an endpoint's internal name to the word a user chose in
// the auth wizard — the "via X" in the TUI's served-by line. Empty for
// endpoints that aren't a subscription source (their Name already reads fine).
func ServingLabel(name string) string {
	switch name {
	case "claude-sub":
		return "claude"
	case "codex":
		return "codex"
	case "copilot":
		return "github"
	case "grok-sub":
		return "grok"
	}
	if bedrock.IsSource(name) {
		label := "bedrock (" + bedrock.ConnectionName(name)
		if note := bedrockIdentityNote(name); note != "" {
			label += " · " + note // a standing caution, never a prompt
		}
		return label + ")"
	}
	return name
}

// SubscriptionEndpointName reports whether an endpoint name is one of the
// wizard-selected subscription sources (vs a custom endpoint or own key).
func SubscriptionEndpointName(name string) bool {
	switch name {
	case "claude-sub", "codex", "copilot", "grok-sub":
		return true
	}
	return false
}

// sourceModel is a source's explicitly configured session model
// (MEMCODE_ENDPOINT_MODEL), "" when none. There is no per-source default: the
// model a source serves is always the one the user selected.
func sourceModel() string {
	return strings.TrimSpace(os.Getenv(EnvEndpointModel))
}

// resolveCopilot exchanges the machine's GitHub token for a Copilot backend and
// shapes it as an endpoint on the compat transport (Copilot speaks
// chat/completions). ok=false when Copilot can't be resolved.
func resolveCopilot() (Endpoint, bool) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	b, err := copilot.Resolve(ctx)
	if err != nil {
		return Endpoint{}, false
	}
	return Endpoint{
		Name:    "copilot",
		BaseURL: b.BaseURL,
		Key:     b.Token,
		Headers: b.Headers,
		// Off-catalog Copilot roster id (the binding passes it through
		// verbatim; the catalog's openai ids are api.openai.com ids, not
		// Copilot's). Stale-looking but still on every Copilot plan; revisit
		// when the roster is queried live. /model to change per session.
		Model: sourceModel(),
	}, true
}

// resolveCodex reuses the Codex CLI login and shapes it as an endpoint on the
// ChatGPT/Codex backend (the native Responses adapter, base-overridden).
func resolveCodex() (Endpoint, bool) {
	b, err := codex.Resolve()
	if err != nil {
		return Endpoint{}, false
	}
	return Endpoint{
		Name:    "codex",
		BaseURL: b.BaseURL,
		Key:     b.Token,
		Headers: b.Headers,
		Account: strings.TrimSpace(b.Headers["ChatGPT-Account-Id"]),
		Model:   sourceModel(),
	}, true
}

// resolveGrok serves the memcode-owned SuperGrok / X Premium+ login (memcode
// runs that OAuth flow itself — see the grok package) as a bearer on api.x.ai,
// riding the shared Grok Responses adapter unchanged.
func resolveGrok() (Endpoint, bool) {
	tok, err := grok.Resolve()
	if err != nil {
		return Endpoint{}, false
	}
	return Endpoint{
		Name:    "grok-sub",
		BaseURL: grok.BaseURL,
		Key:     tok,
		Model:   sourceModel(),
	}, true
}

// resolveClaudeSub reuses the Claude Code login and shapes it as an endpoint on
// api.anthropic.com. The token is a subscription OAuth token, so the native
// Anthropic adapter switches itself into Claude Code compatibility mode purely
// from the token shape (never from the host).
func resolveClaudeSub() (Endpoint, bool) {
	tok, err := claudesub.Resolve()
	if err != nil {
		return Endpoint{}, false
	}
	ts := claudesub.NewTokenSource(tok)
	return Endpoint{
		Name:    "claude-sub",
		BaseURL: "https://api.anthropic.com",
		Key:     tok,
		// Live source: the startup token expires within hours, and a Claude Code
		// re-auth replaces it. The adapter re-resolves per request and heals a 401
		// without restarting memcode or re-running `memcode auth claude`.
		Tokens: ts,
		// The token source is pinned to this account: a re-auth as anyone
		// else fails rather than moving bound work onto their subscription.
		Account: ts.Account(),
		Model:   sourceModel(),
	}, true
}

// ResolveCredentialSource reports whether a named subscription source resolves
// to a live login right now. Used by the autonomous task runner as a PREFLIGHT:
// a runtime that cannot authenticate fails the run before any work is done; it
// is never swapped for another runtime or credential.
//
// It resolves rather than merely checking presence, because a stale token file
// is present and useless, and finding that out after spawning a child is finding
// it out too late.
func ResolveCredentialSource(name string) (Endpoint, bool) {
	switch strings.ToLower(strings.TrimSpace(name)) {
	case "":
		return Endpoint{}, true // hosted: nothing to resolve
	case "copilot":
		return resolveCopilot()
	case "codex":
		return resolveCodex()
	case "grok", "grok-sub":
		return resolveGrok()
	case "claude", "claude-sub":
		return resolveClaudeSub()
	}
	return Endpoint{}, false
}

// ProviderLabel names the EXECUTION provider behind a credential source, for
// the model selector's Provider column: who runs the request and bills it,
// which is not always the model's manufacturer (Claude through Bedrock is
// executed by Bedrock). Several Bedrock connections are told apart by name.
func ProviderLabel(source string) string {
	switch source {
	case "claude-sub":
		return "Anthropic"
	case "codex":
		return "OpenAI"
	case "copilot":
		return "GitHub Copilot"
	case "grok-sub":
		return "xAI"
	case SourceGateway:
		return "Memcode"
	case SourceEndpoint:
		return "Endpoint"
	}
	if bedrock.IsSource(source) {
		bedrockManagers.Lock()
		n := len(bedrockManagers.m)
		bedrockManagers.Unlock()
		if n > 1 {
			return "Bedrock · " + bedrock.ConnectionName(source)
		}
		return "Bedrock"
	}
	if v, ok := strings.CutPrefix(source, "ownkey:"); ok {
		return vendorLabel(v) + " key"
	}
	return source
}

func vendorLabel(v string) string {
	switch strings.ToLower(v) {
	case "anthropic":
		return "Anthropic"
	case "openai":
		return "OpenAI"
	case "gemini", "google":
		return "Google"
	case "grok", "xai":
		return "xAI"
	case "vertex", "vertexai", "vertex-ai":
		return "Vertex AI"
	}
	if v == "" {
		return v
	}
	return strings.ToUpper(v[:1]) + v[1:]
}
