package bedrock

import (
	_ "embed"
	"encoding/json"
	"fmt"
	"path"
	"sort"
	"strings"

	"github.com/memcode-ai/memcode/catalog"
)

// Endpoint is a Bedrock inference endpoint family.
type Endpoint string

const (
	EndpointRuntime Endpoint = "bedrock-runtime"
	EndpointMantle  Endpoint = "bedrock-mantle"
)

// API is an inference API dialect a model can be invoked through.
type API string

const (
	APIMessages  API = "messages"  // Anthropic Messages (InvokeModel on runtime)
	APIResponses API = "responses" // OpenAI Responses
	APIConverse  API = "converse"  // Bedrock ConverseStream
	APIChat      API = "chat"      // OpenAI Chat Completions
)

// Tri is a capability that may be unknown. Unknown is never treated as
// supported.
type Tri string

const (
	Unknown Tri = ""
	Yes     Tri = "yes"
	No      Tri = "no"
)

// Route is one (endpoint, API) a model can be served on. It is a plain
// comparable value: the registry's per-route facts live in RouteSpec.
type Route struct {
	Endpoint Endpoint `json:"endpoint"`
	API      API      `json:"api"`
}

func (r Route) String() string { return string(r.Endpoint) + "/" + string(r.API) }

// RouteCoverage is what one route is established to CARRY for a family —
// a model may support tools while one of its transports drops them. Unknown
// means the registry has no route-specific fact: for capability gating the
// family value applies (EffectiveOn), but for ranking only an explicit Yes
// counts as covered.
type RouteCoverage struct {
	Tools            Tri `json:"tools,omitempty"`
	ParallelTools    Tri `json:"parallel_tools,omitempty"`
	Reasoning        Tri `json:"reasoning,omitempty"`
	Streaming        Tri `json:"streaming,omitempty"`
	CachePoints      Tri `json:"cache_points,omitempty"`
	StructuredOutput Tri `json:"structured_output,omitempty"`
}

// Reliability records whether a route was established to work end to end.
// "verified" needs a date and a note saying what was verified; anything else
// is unverified. It is registry data, never learned from a failure at run
// time: route choice must stay a pure function of (model, connection,
// registry) so a binding re-resolves to the same target.
type Reliability struct {
	Status string `json:"status,omitempty"` // "verified" | "unverified" ("" = unverified)
	Date   string `json:"date,omitempty"`   // YYYY-MM-DD of the verification
	Note   string `json:"note,omitempty"`
}

// Verified reports an established verification.
func (r Reliability) Verified() bool { return r.Status == "verified" }

// RouteSpec is a registry route: the transport plus what it carries and how
// established it is. Order in the registry is FIDELITY order (the last tie
// breaker); RoutesFor ranks by coverage and reliability first.
type RouteSpec struct {
	Route
	Covers      RouteCoverage `json:"covers,omitempty"`
	Reliability Reliability   `json:"reliability,omitempty"`
}

// Capability is what is KNOWN about a model family on Bedrock. Every field
// comes from AWS/vendor documentation or a recorded live verification; a
// field nobody established stays Unknown.
type Capability struct {
	Match []string `json:"match"` // path.Match patterns over the foundation model id
	Note  string   `json:"note,omitempty"`

	Routes []RouteSpec `json:"routes"` // highest fidelity first; RoutesFor ranks them

	Tools         Tri `json:"tools,omitempty"`
	ParallelTools Tri `json:"parallel_tools,omitempty"`
	ToolChoice    Tri `json:"tool_choice,omitempty"`
	Reasoning     Tri `json:"reasoning,omitempty"`
	CachePoints   Tri `json:"cache_points,omitempty"` // Converse cachePoint / Messages cache_control
	Cache1h       Tri `json:"cache_1h,omitempty"`     // 1-hour cache TTL accepted
	// ThinkingTags: the model writes reasoning inline as <thinking>…</thinking>
	// text (Amazon Nova); memcode moves it to the reasoning channel.
	ThinkingTags Tri `json:"thinking_tags,omitempty"`
	// CacheTools: a cachePoint may follow the tool list (No = system/messages only).
	CacheTools Tri `json:"cache_tools,omitempty"`
	Documents  Tri `json:"documents,omitempty"`
	// EncryptedReasoning: the Responses endpoint returns/accepts
	// reasoning.encrypted_content (stateless reasoning round-trip).
	EncryptedReasoning Tri `json:"encrypted_reasoning,omitempty"`

	// Window / MaxOutput are the documented limits ON BEDROCK (AWS model
	// card), 0 = unknown. They win over the shipped catalog for the Bedrock
	// source (Bedrock can serve a smaller window than the vendor API).
	// LimitsSource is required whenever either is set.
	Window       int    `json:"window,omitempty"`
	MaxOutput    int    `json:"max_output,omitempty"`
	LimitsSource string `json:"limits_source,omitempty"`

	// ReasoningField names the Converse additionalModelRequestFields shape
	// that carries effort for this family ("" = none known).
	ReasoningField string `json:"reasoning_field,omitempty"`
}

//go:embed capabilities.json
var capabilitiesJSON []byte

type registryFile struct {
	Families []Capability `json:"families"`
	Aliases  []AliasGroup `json:"aliases"`
}

// AliasGroup lists ids AWS documents as the SAME model version under
// different identifiers (typically one id per endpoint on one model card).
// IDs[0] is the canonical id (the bedrock-runtime foundation model id).
// Source is required: name similarity is never evidence.
type AliasGroup struct {
	IDs    []string `json:"ids"`
	Source string   `json:"source"`
}

var registry = mustLoadRegistry(capabilitiesJSON)

func mustLoadRegistry(b []byte) registryFile {
	var f registryFile
	if err := json.Unmarshal(b, &f); err != nil {
		panic(fmt.Sprintf("bedrock: bad capabilities.json: %v", err))
	}
	if err := validateRegistry(f); err != nil {
		panic("bedrock: bad capabilities.json: " + err.Error())
	}
	return f
}

func validTri(t Tri) bool { return t == Unknown || t == Yes || t == No }

func validateRegistry(f registryFile) error {
	for _, c := range f.Families {
		for _, m := range c.Match {
			if _, err := path.Match(m, ""); err != nil {
				return fmt.Errorf("bad pattern %q: %v", m, err)
			}
		}
		if (c.Window > 0 || c.MaxOutput > 0) && strings.TrimSpace(c.LimitsSource) == "" {
			return fmt.Errorf("%v: window/max_output need a limits_source", c.Match)
		}
		if c.Window < 0 || c.MaxOutput < 0 || (c.Window > 0 && c.MaxOutput > c.Window) {
			return fmt.Errorf("%v: invalid limits %d/%d", c.Match, c.Window, c.MaxOutput)
		}
		for _, r := range c.Routes {
			cv := r.Covers
			for _, t := range []Tri{cv.Tools, cv.ParallelTools, cv.Reasoning, cv.Streaming, cv.CachePoints, cv.StructuredOutput} {
				if !validTri(t) {
					return fmt.Errorf("%v %s: bad coverage value %q", c.Match, r.Route, t)
				}
			}
			switch r.Reliability.Status {
			case "", "unverified":
			case "verified":
				if r.Reliability.Date == "" || r.Reliability.Note == "" {
					return fmt.Errorf("%v %s: a verified route needs a date and a note", c.Match, r.Route)
				}
			default:
				return fmt.Errorf("%v %s: reliability %q is not verified|unverified", c.Match, r.Route, r.Reliability.Status)
			}
		}
		for _, t := range []Tri{c.Tools, c.ParallelTools, c.ToolChoice, c.Reasoning, c.CachePoints, c.Cache1h, c.ThinkingTags, c.CacheTools, c.Documents, c.EncryptedReasoning} {
			if !validTri(t) {
				return fmt.Errorf("%v: bad capability value %q", c.Match, t)
			}
		}
	}
	seen := map[string]bool{}
	for _, a := range f.Aliases {
		if len(a.IDs) < 2 || strings.TrimSpace(a.Source) == "" {
			return fmt.Errorf("alias group %v needs at least two ids and a source", a.IDs)
		}
		for _, id := range a.IDs {
			if seen[id] {
				return fmt.Errorf("id %q is in two alias groups", id)
			}
			seen[id] = true
		}
	}
	return nil
}

// CanonicalAlias returns the canonical id of an id AWS documents as an alias
// of the same model ("" when it is in no alias group, or is itself canonical).
func CanonicalAlias(id string) string {
	for _, a := range registry.Aliases {
		for _, x := range a.IDs[1:] {
			if x == id {
				return a.IDs[0]
			}
		}
	}
	return ""
}

// Lookup returns the registry entry for a foundation model id (first match
// wins); ok=false for a model the registry does not describe — its
// capabilities are then entirely Unknown and it can only be served by the
// generic Converse route, gated on verification.
func Lookup(baseID string) (Capability, bool) {
	for _, c := range registry.Families {
		for _, m := range c.Match {
			if ok, _ := path.Match(m, baseID); ok {
				return c, true
			}
		}
	}
	return Capability{}, false
}

// genericRoutes are the routes an unregistered model may try: ConverseStream
// on bedrock-runtime (the cross-vendor API), then Chat Completions on mantle.
// Nothing about them is established for an unknown model.
var genericRoutes = []RouteSpec{{Route: Route{EndpointRuntime, APIConverse}}, {Route: Route{EndpointMantle, APIChat}}}

// RoutesFor lists the routes a model can use given where it was discovered,
// ranked deterministically: routes that carry the capabilities agent use
// requires (tool use, explicitly established for that route) first, then
// routes with an established live verification, then registry fidelity
// order. Endpoint preference plays no part. Pure: no network, no run-time
// failure history.
func RoutesFor(m Model) []Route {
	var out []Route
	for _, r := range rankedSpecs(m) {
		out = append(out, r.Route)
	}
	return out
}

func rankedSpecs(m Model) []RouteSpec {
	c, ok := Lookup(m.BaseID)
	specs := genericRoutes
	if ok && len(c.Routes) > 0 {
		specs = c.Routes
	}
	var out []RouteSpec
	for _, r := range specs {
		if m.OnEndpoint(r.Endpoint) {
			out = append(out, r)
		}
	}
	return rankSpecs(out)
}

// rankSpecs stably sorts routes by routeRank (fidelity order breaks ties).
func rankSpecs(specs []RouteSpec) []RouteSpec {
	sort.SliceStable(specs, func(i, j int) bool { return routeRank(specs[i]) < routeRank(specs[j]) })
	return specs
}

// routeRank orders routes: required capabilities covered (0/2), then
// verified reliability (0/1); ties keep fidelity order (stable sort).
func routeRank(r RouteSpec) int {
	rank := 0
	if !coversAgent(r.Covers) {
		rank += 2
	}
	if !r.Reliability.Verified() {
		rank++
	}
	return rank
}

// coversAgent: the route is established to carry tool use, and is not known
// to lack streaming.
func coversAgent(c RouteCoverage) bool { return c.Tools == Yes && c.Streaming != No }

// SpecFor returns the registry facts for one of a model's routes (zero
// coverage and unverified for an unregistered model or route).
func SpecFor(m Model, r Route) RouteSpec {
	for _, s := range rankedSpecs(m) {
		if s.Route == r {
			return s
		}
	}
	return RouteSpec{Route: r}
}

// Effective merges the registry entry with any capability a live test
// verified on this account (verification can only fill Unknowns or record a
// documented capability failing; it never invents one).
func Effective(m Model, v Verified) Capability {
	c, _ := Lookup(m.BaseID)
	if v.Tools != Unknown {
		c.Tools = v.Tools
	}
	if v.ParallelTools != Unknown {
		c.ParallelTools = v.ParallelTools
	}
	if v.CachePoints != Unknown && c.CachePoints == Unknown {
		c.CachePoints = v.CachePoints
	}
	return c
}

// EffectiveOn is Effective for one specific route: every coverage fact the
// registry records for that route replaces the family value (a route known
// to drop tools makes Tools No on it). Route-level Unknown leaves the family
// value in place; nothing here turns Unknown into Yes or No.
func EffectiveOn(m Model, v Verified, r Route) Capability {
	c := Effective(m, v)
	cv := SpecFor(m, r).Covers
	set := func(dst *Tri, t Tri) {
		if t != Unknown {
			*dst = t
		}
	}
	set(&c.Tools, cv.Tools)
	set(&c.ParallelTools, cv.ParallelTools)
	set(&c.Reasoning, cv.Reasoning)
	set(&c.CachePoints, cv.CachePoints)
	// Verification on this account is the strongest evidence for tool use.
	if v.Tools != Unknown {
		c.Tools = v.Tools
	}
	if v.ParallelTools != Unknown {
		c.ParallelTools = v.ParallelTools
	}
	return c
}

// AgentReady reports whether a model may drive an agent: tool use must be
// established (documented or verified). Models without it stay listed for
// auxiliary work but cannot be bound as the session model.
func AgentReady(c Capability) bool { return c.Tools == Yes }

// geoOf returns an inference-profile id's routing scope prefix ("global",
// "us", "eu", "apac", …) or "" for a plain foundation model id.
func geoOf(id string) string {
	if i := strings.Index(id, "."); i > 0 {
		p := id[:i]
		switch p {
		case "global", "us", "eu", "apac", "jp", "au", "ca", "in", "us-gov":
			return p
		}
	}
	return ""
}

// LimitSource says where a context limit came from, so the UI can show an
// assumed limit as assumed.
type LimitSource string

const (
	LimitOverride LimitSource = "override" // the connection's per-model override (/bedrock limit)
	LimitAWS      LimitSource = "aws"      // returned by an AWS API for this model (none does today)
	LimitRegistry LimitSource = "registry" // documented Bedrock limit in capabilities.json (AWS model card)
	LimitCatalog  LimitSource = "catalog"  // the shipped catalog entry this Bedrock model IS (CatalogID)
	LimitAssumed  LimitSource = "assumed"  // nothing established: the conservative constant
)

// Conservative limits for a model nothing documents. Deliberately small: an
// assumed window too large overflows the real one mid-session, one too small
// only compacts early. Override per model with Connection.Limits.
const (
	AssumedWindow    = catalog.DynamicAssumedWindow
	AssumedMaxOutput = catalog.DynamicAssumedMaxOutput
)

// Limits are the resolved limits for one model on one connection.
type Limits struct {
	Window          int
	MaxOutput       int
	Source          LimitSource // of Window
	MaxOutputSource LimitSource
	Note            string // registry limits_source when Source/MaxOutputSource is registry
}

// Assumed reports whether either limit is the conservative assumption.
func (l Limits) Assumed() bool { return l.Source == LimitAssumed || l.MaxOutputSource == LimitAssumed }

// LimitsFor resolves a model's context window and max output for the Bedrock
// source, field by field: the connection's override, then an AWS-reported
// value (none exists: neither GetFoundationModel nor mantle /v1/models
// returns one), then the registry's documented Bedrock limit, then — only for
// a model the shipped catalog knows EXACTLY (CatalogID) — the catalog entry,
// else the explicit conservative assumption. Never a family substring rule
// or a global default from an unrelated model. Pure (no network).
func LimitsFor(m Model, c Capability, conn Connection) Limits {
	var o Limit
	if l, ok := conn.Limits[m.ID]; ok {
		o = l
	} else if l, ok := conn.Limits[m.BaseID]; ok {
		o = l
	}
	var cat catalog.CatalogModel
	if m.CatalogID != "" {
		if cm, ok := catalog.LookupModel(m.CatalogID); ok && !cm.Dynamic {
			cat = cm
		}
	}
	pick := func(override, registry, catalogV, assumed int) (int, LimitSource) {
		switch {
		case override > 0:
			return override, LimitOverride
		case registry > 0:
			return registry, LimitRegistry
		case catalogV > 0:
			return catalogV, LimitCatalog
		}
		return assumed, LimitAssumed
	}
	var l Limits
	l.Window, l.Source = pick(o.Window, c.Window, cat.Window, AssumedWindow)
	l.MaxOutput, l.MaxOutputSource = pick(o.MaxOutput, c.MaxOutput, cat.MaxOutput, AssumedMaxOutput)
	if l.MaxOutput > l.Window {
		l.MaxOutput = l.Window
	}
	if l.Source == LimitRegistry || l.MaxOutputSource == LimitRegistry {
		l.Note = c.LimitsSource
	}
	return l
}

// LimitsNote is the user-facing caveat for assumed limits ("" when nothing
// is assumed), e.g. "window assumed 32K, max output assumed 4K — override
// with /bedrock limit <model> window=N output=N".
func LimitsNote(l Limits, modelID string) string {
	var parts []string
	if l.Source == LimitAssumed {
		parts = append(parts, "window assumed "+kTokens(l.Window))
	}
	if l.MaxOutputSource == LimitAssumed {
		parts = append(parts, "max output assumed "+kTokens(l.MaxOutput))
	}
	if len(parts) == 0 {
		return ""
	}
	return strings.Join(parts, ", ") + " — override with /bedrock limit " + modelID + " window=N output=N"
}

func kTokens(n int) string {
	if n >= 1024 && n%1024 == 0 {
		return fmt.Sprintf("%dK", n/1024)
	}
	if n >= 1000 && n%1000 == 0 {
		return fmt.Sprintf("%dK", n/1000)
	}
	return fmt.Sprintf("%d", n)
}
