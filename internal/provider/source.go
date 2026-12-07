package provider

import (
	"fmt"
	"os"
	"strings"
	"time"
)

// Credential sources: the attached subscriptions (Claude, Codex, Copilot,
// Grok) and exported API keys a model can be served on, besides the base
// connection (the memcode gateway or a configured endpoint). A source never
// chooses a model: the pin names the model, and the execution binding names
// the one source that serves it (binding.go). Each source is one conn dialed
// through dialEndpoint — its identity headers and transport are baked per
// source, never shared.

type sourceKind uint8

const (
	sourceSub    sourceKind = iota // wizard-consented subscription (memcode auth …)
	sourceOwnKey                   // exported API key (ANTHROPIC_API_KEY, …)
)

func (k sourceKind) String() string {
	if k == sourceOwnKey {
		return "ownkey"
	}
	return "sub"
}

type credSource struct {
	vendor string // catalog vendor family this source serves
	kind   sourceKind
	ep     Endpoint
	c      *conn
}

// SourceInfo is the UI/ledger surface of an attached credential source.
type SourceInfo struct {
	Vendor string // "anthropic" | "openai" | "grok"
	Name   string // binding name: "claude-sub", "codex", "ownkey:anthropic", …
	Kind   string // "sub" | "ownkey"
	Model  string // the source's default model id
}

func (cs credSource) info() SourceInfo {
	return SourceInfo{Vendor: cs.vendor, Name: cs.name(), Kind: cs.kind.String(), Model: cs.ep.Model}
}

// name is the binding/provenance name: subscriptions keep their endpoint names
// (claude-sub/codex/copilot/grok-sub — ServingLabel and the $0 cost display
// key on them); exported keys are "ownkey:<vendor>".
func (cs credSource) name() string {
	if cs.kind == sourceOwnKey {
		return "ownkey:" + cs.vendor
	}
	return cs.ep.Name
}

// buildSources constructs every attached subscription and exported-key source.
// All are listed, including several of one vendor family: which one serves is
// the binding's decision, never an ordering rule.
func buildSources() []credSource {
	var sources []credSource
	for _, src := range AttachedSources() {
		vendor := SourceVendor(src)
		if vendor == "" {
			continue
		}
		ep, ok := resolveSourceFn(src)
		if !ok {
			continue // boot warns via SelectedSourcesUnresolved
		}
		sources = append(sources, credSource{vendor: vendor, kind: sourceSub, ep: ep, c: dialSource(ep)})
	}
	for _, v := range ownKeyVendors {
		if key := strings.TrimSpace(os.Getenv(v.env)); key != "" {
			ep := Endpoint{Name: v.name, BaseURL: v.baseURL, Key: key, Model: sourceModel(v.defModel)}
			sources = append(sources, credSource{vendor: v.name, kind: sourceOwnKey, ep: ep, c: dialSource(ep)})
		}
	}
	return sources
}

// resolveSourceFn is a test seam over resolveSource (real resolvers read
// other tools' credential stores).
var resolveSourceFn = resolveSource

// dialSource is a test seam over dialEndpoint (native adapters pin real hosts).
var dialSource = func(ep Endpoint) *conn { return dialEndpoint(ep) }

// ErrNoCredential: the selected model belongs to a vendor no configured
// credential serves — no gateway login and no attached source for that family.
// Terminal; the message carries the remedies.
type ErrNoCredential struct {
	Model    string
	Vendor   string
	Attached []SourceInfo
}

func (e *ErrNoCredential) Error() string {
	var have []string
	for _, l := range e.Attached {
		if l.Kind == "ownkey" {
			have = append(have, "your "+l.Vendor+" key")
		} else {
			have = append(have, ServingLabel(l.Name)+" subscription")
		}
	}
	attached := "none"
	if len(have) > 0 {
		attached = strings.Join(have, ", ")
	}
	vendor := e.Vendor
	if vendor == "" {
		vendor = "an unknown provider"
	}
	return fmt.Sprintf("%s is served by %s — no matching credential attached (attached: %s). Run `memcode login`, attach one with `memcode auth`, or /model to pick a model an attached credential serves",
		e.Model, vendor, attached)
}

// ErrQuotaExhausted: a bound subscription or key hit its quota/rate window
// (HTTP 429/402 after the adapter's own retries). Terminal for the turn: the
// session is bound to that source, so nothing reissues it on other credentials.
type ErrQuotaExhausted struct {
	Source  SourceInfo
	Status  int
	ResetAt time.Time // zero when unknown
	Err     error
}

func (e *ErrQuotaExhausted) Error() string {
	msg := fmt.Sprintf("your %s %s hit its usage limit", ServingLabel(e.Source.Name), credentialNoun(e.Source.Kind))
	if !e.ResetAt.IsZero() {
		msg += " (resets ~" + e.ResetAt.Format("15:04") + ")"
	}
	return msg
}

func (e *ErrQuotaExhausted) Unwrap() error { return e.Err }

func credentialNoun(kind string) string {
	if kind == "ownkey" {
		return "API key"
	}
	return "subscription"
}

// BackendSource maps a per-turn Backend stamp to its credential source:
// ("anthropic","sub",true) for "claude-sub", ("openai","ownkey",true) for
// "ownkey:openai", ok=false for gateway/exclusive stamps.
func BackendSource(backend string) (vendor, kind string, ok bool) {
	if strings.HasPrefix(backend, "ownkey:") {
		return strings.TrimPrefix(backend, "ownkey:"), "ownkey", true
	}
	if SubscriptionEndpointName(backend) {
		// Endpoint names ARE alias-map keys ("claude-sub"→"claude", "copilot"→
		// "copilot", …). Routing through ServingLabel first turned "copilot"
		// into its display word "github" — not an alias — so the vendor came
		// back "" with ok still true.
		return SourceVendor(canonicalSourceAliases[backend]), "sub", true
	}
	return "", "", false
}

// BackendServingLabel renders the per-turn "via X" for a source-stamped
// backend, "" for gateway/exclusive stamps (callers fall back to "memcode"
// or the exclusive endpoint's name).
func BackendServingLabel(backend string) string {
	v, kind, ok := BackendSource(backend)
	if !ok {
		return ""
	}
	if kind == "ownkey" {
		return "your " + v + " key"
	}
	return ServingLabel(backend)
}
