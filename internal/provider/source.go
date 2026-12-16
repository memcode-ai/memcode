package provider

import (
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/memcode-ai/memcode/internal/bedrock"
	"github.com/memcode-ai/memcode/internal/providers/provcore"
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
	sourceSub     sourceKind = iota // wizard-consented subscription (memcode auth …)
	sourceOwnKey                    // exported API key (ANTHROPIC_API_KEY, …)
	sourceBedrock                   // an Amazon Bedrock connection (bedrock:<name>)
)

func (k sourceKind) String() string {
	switch k {
	case sourceOwnKey:
		return "ownkey"
	case sourceBedrock:
		return "bedrock"
	}
	return "sub"
}

type credSource struct {
	vendor string // catalog vendor family this source serves
	kind   sourceKind
	ep     Endpoint
	c      *conn
	br     *bedrock.Manager // set for a Bedrock connection (serves many vendors)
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
	if cs.br != nil {
		return cs.br.SourceName()
	}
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
			ep := Endpoint{Name: v.name, BaseURL: v.baseURL, Key: key, Model: sourceModel()}
			sources = append(sources, credSource{vendor: v.name, kind: sourceOwnKey, ep: ep, c: dialSource(ep)})
		}
	}
	return append(sources, buildBedrockSourcesFn()...)
}

// resolveSourceFn is a test seam over resolveSource (real resolvers read
// other tools' credential stores).
var resolveSourceFn = resolveSource

// buildBedrockSourcesFn is a test seam over buildBedrockSources (real ones
// authenticate against AWS).
var buildBedrockSourcesFn = buildBedrockSources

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
		} else if l.Kind == "bedrock" {
			have = append(have, l.Name)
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

// ErrQuotaExhausted: a bound subscription or key hit a usage limit, rate
// limit, credit or quota wall (after the adapter's own transient retries).
// The session is bound to that source, so nothing reissues it on other
// credentials or models. When ResetAt is known the runtime suspends and
// resumes the same call at that time (Suspendable); otherwise the turn stops.
type ErrQuotaExhausted struct {
	Source  SourceInfo
	Status  int
	ResetAt time.Time // provider-reported reset; zero when unknown
	Class   provcore.ErrorClass
	Window  string // "5-hour", "weekly", … ("" when the provider didn't say)
	Credits string // "out of usage credits" when reported
	Key     string // usage-gate key of the bound credential
	// FromGate: refused locally because another agent already learned this
	// credential is exhausted — no request reached the provider.
	FromGate bool
	Err      error
}

func (e *ErrQuotaExhausted) Error() string {
	return e.Notice(time.Local)
}

// Suspendable reports whether execution can wait for the limit to lift: a
// usage window or rate limit with a provider-reported reset time. Credits
// and quota walls without a reset need a user action, never a guessed wait.
func (e *ErrQuotaExhausted) Suspendable() bool {
	if e == nil || e.ResetAt.IsZero() {
		return false
	}
	switch e.Class {
	case provcore.ClassUsageLimit, provcore.ClassRateLimit, provcore.ClassCreditsExhausted:
		return true
	}
	return false
}

// Notice is the one-line usage-limit message, Claude Code style:
// "You've hit your 5-hour limit · resets 3:40pm (Asia/Saigon) · out of usage credits".
func (e *ErrQuotaExhausted) Notice(loc *time.Location) string {
	var lead string
	switch e.Class {
	case provcore.ClassRateLimit:
		lead = "Rate limited by " + ServingLabel(e.Source.Name)
	case provcore.ClassCreditsExhausted:
		lead = "Your " + ServingLabel(e.Source.Name) + " " + credentialNoun(e.Source.Kind) + " is out of usage credits"
	case provcore.ClassQuota:
		lead = "Your " + ServingLabel(e.Source.Name) + " " + credentialNoun(e.Source.Kind) + " has insufficient quota"
	default:
		if e.Window != "" {
			lead = "You've hit your " + e.Window + " limit"
		} else {
			lead = "You've hit your " + ServingLabel(e.Source.Name) + " usage limit"
		}
	}
	parts := []string{lead}
	if !e.ResetAt.IsZero() {
		parts = append(parts, "resets "+FormatReset(e.ResetAt, loc, timeNow()))
	} else {
		parts = append(parts, "no reset time reported")
	}
	if e.Credits != "" && e.Class != provcore.ClassCreditsExhausted {
		parts = append(parts, e.Credits)
	}
	return strings.Join(parts, " · ")
}

// FormatReset renders a reset instant the way Claude Code does: "3:40pm
// (Asia/Saigon)", with the date when it is not today.
func FormatReset(at time.Time, loc *time.Location, now time.Time) string {
	if loc == nil {
		loc = time.Local
	}
	t := at.In(loc)
	clock := strings.ToLower(t.Format("3:04PM"))
	if strings.HasSuffix(clock, ":00am") || strings.HasSuffix(clock, ":00pm") {
		clock = strings.Replace(clock, ":00", "", 1)
	}
	n := now.In(loc)
	if t.Year() != n.Year() || t.YearDay() != n.YearDay() {
		clock = t.Format("Jan 2") + ", " + clock
	}
	zone := loc.String()
	if zone == "Local" || zone == "" {
		zone, _ = t.Zone()
	}
	return clock + " (" + zone + ")"
}

func (e *ErrQuotaExhausted) Unwrap() error { return e.Err }

func credentialNoun(kind string) string {
	if kind == "ownkey" {
		return "API key"
	}
	if kind == "bedrock" {
		return "AWS account"
	}
	return "subscription"
}

// BackendSource maps a per-turn Backend stamp to its credential source:
// ("anthropic","sub",true) for "claude-sub", ("openai","ownkey",true) for
// "ownkey:openai", ok=false for gateway/exclusive stamps.
func BackendSource(backend string) (vendor, kind string, ok bool) {
	if bedrock.IsSource(backend) {
		return bedrock.DynamicVendor, "bedrock", true
	}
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
	if kind == "bedrock" {
		return "AWS Bedrock (" + bedrock.ConnectionName(backend) + ")"
	}
	return ServingLabel(backend)
}
