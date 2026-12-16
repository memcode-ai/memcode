package bedrock

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/bedrock"
	btypes "github.com/aws/aws-sdk-go-v2/service/bedrock/types"

	"github.com/memcode-ai/memcode/catalog"
)

// TargetKind is what an invocation id names.
type TargetKind string

const (
	KindFoundation  TargetKind = "foundation-model"
	KindSystem      TargetKind = "system-profile"
	KindApplication TargetKind = "application-profile"
	KindMantle      TargetKind = "mantle-model"
)

// Target is one exact way to invoke a model: the id sent as modelId (or the
// mantle model name), where it runs and how it may route.
type Target struct {
	InvocationID string     `json:"invocation_id"`
	Kind         TargetKind `json:"kind"`
	Endpoint     Endpoint   `json:"endpoint"`
	Scope        string     `json:"scope"` // "global", "us", "eu", … for profiles; "region" for in-region; "application"
	Name         string     `json:"name,omitempty"`
	ARN          string     `json:"arn,omitempty"`
}

// Routing reports the routing class of a target.
func (t Target) Routing() Routing {
	switch {
	case t.Kind == KindApplication:
		return RoutingApplication
	case t.Scope == "global":
		return RoutingGlobal
	case t.Kind == KindSystem:
		return RoutingGeo
	}
	return RoutingInRegion
}

// Model is one canonical model Bedrock serves, with every exact invocation
// target discovered for it. Equivalence is strict: targets are grouped only
// when AWS itself names the same foundation model (a profile's model ARNs),
// never by fuzzy name matching across versions.
type Model struct {
	ID        string   `json:"id"`                   // canonical memcode id (catalog id, or the foundation model id)
	BaseID    string   `json:"base_id"`              // Bedrock foundation model id
	CatalogID string   `json:"catalog_id,omitempty"` // set when memcode's catalog knows this exact model
	Name      string   `json:"name"`
	Provider  string   `json:"provider"`
	Inputs    []string `json:"inputs,omitempty"`
	Streaming bool     `json:"streaming"`
	Lifecycle string   `json:"lifecycle,omitempty"` // ACTIVE | LEGACY
	OnDemand  bool     `json:"on_demand,omitempty"` // in-region on-demand invocation offered
	Targets   []Target `json:"targets"`
}

// OnEndpoint reports whether any target runs on the endpoint.
func (m Model) OnEndpoint(e Endpoint) bool {
	for _, t := range m.Targets {
		if t.Endpoint == e {
			return true
		}
	}
	return false
}

// Vision reports image input.
func (m Model) Vision() bool {
	for _, in := range m.Inputs {
		if in == "IMAGE" {
			return true
		}
	}
	return false
}

// Catalog is one discovery snapshot for an (account, region, identity).
type Catalog struct {
	Version   int       `json:"version"`
	Account   string    `json:"account"`
	Region    string    `json:"region"`
	Principal string    `json:"principal"` // credential identity the snapshot was taken as
	FetchedAt time.Time `json:"fetched_at"`
	Models    []Model   `json:"models"`
	Warnings  []string  `json:"warnings,omitempty"` // partial failures (an endpoint unreachable, …)
}

const catalogVersion = 1

// Find returns a model by canonical id or foundation model id.
func (c *Catalog) Find(id string) (Model, bool) {
	if c == nil {
		return Model{}, false
	}
	for _, m := range c.Models {
		if m.ID == id || m.BaseID == id || (m.CatalogID != "" && m.CatalogID == id) {
			return m, true
		}
	}
	return Model{}, false
}

// Lookup finds model by an exact discovered identity first (canonical ID,
// Bedrock base ID or catalog ID) and only then through the shipped catalog's
// aliases. Exact-first matters: a shipped alias may name a different model
// than the Bedrock ID spelled the same way (the legacy "gpt-oss-120b" alias
// targets Haiku), and Bedrock never infers equivalence across models.
func (c *Catalog) Lookup(model string) (Model, bool) {
	if c == nil {
		return Model{}, false
	}
	if m, ok := c.Find(model); ok {
		return m, true
	}
	// Bare spelling of a discovered model ("gpt-oss-120b" for
	// "openai.gpt-oss-120b-1:0", or its display name) — only if unambiguous.
	var hit []Model
	for _, m := range c.Models {
		if strings.EqualFold(m.Name, model) || bareID(m.BaseID) == model {
			hit = append(hit, m)
		}
	}
	if len(hit) == 1 {
		return hit[0], true
	}
	if len(hit) > 1 {
		return Model{}, false // ambiguous: never guess
	}
	// Labels ("opus") resolve to their catalog model; retired aliases do not —
	// a retired name is refused, never served as its replacement (ROUTING.md).
	if cm, ok := catalog.LookupModel(model); ok && cm.ID != model && cm.Label == model {
		return c.Find(cm.ID)
	}
	return Model{}, false
}

// bareID strips the provider prefix and a revision suffix:
// "openai.gpt-oss-120b-1:0" → "gpt-oss-120b".
func bareID(base string) string {
	_, rest, ok := strings.Cut(base, ".")
	if !ok {
		return base
	}
	if i := strings.LastIndex(rest, "-"); i > 0 && revisionSuffix(rest[i+1:]) {
		rest = rest[:i]
	}
	return rest
}

// ControlAPI is the subset of the Bedrock control-plane client discovery uses.
type ControlAPI interface {
	ListFoundationModels(ctx context.Context, in *bedrock.ListFoundationModelsInput, optFns ...func(*bedrock.Options)) (*bedrock.ListFoundationModelsOutput, error)
	ListInferenceProfiles(ctx context.Context, in *bedrock.ListInferenceProfilesInput, optFns ...func(*bedrock.Options)) (*bedrock.ListInferenceProfilesOutput, error)
}

// MantleLister lists the models the bedrock-mantle endpoint serves (the
// OpenAI-compatible GET /v1/models). nil error with nil slice = none.
type MantleLister func(ctx context.Context) ([]string, error)

// Progress reports discovery steps as they complete ("foundation models",
// "inference profiles", "bedrock-mantle models"); done counts completed
// steps out of total. Called from discovery goroutines, one call at a time.
type Progress func(step string, done, total int)

// Discover enumerates foundation models, system-defined and application
// inference profiles, and mantle models, and folds them into canonical
// models. Discovery says what EXISTS for this account; it never says a model
// is invokable (see access.go).
func Discover(ctx context.Context, s *Session, ctl ControlAPI, mantle MantleLister) (*Catalog, error) {
	return DiscoverWithProgress(ctx, s, ctl, mantle, nil)
}

// profileListing is one inference-profile type's complete listing.
type profileListing struct {
	typ      btypes.InferenceProfileType
	profiles []btypes.InferenceProfileSummary
	err      error
}

// DiscoverWithProgress is Discover with a progress callback (nil = none).
// The three listings run concurrently; results merge only after all return,
// in a fixed order, so the catalog and its warnings are deterministic. A
// foundation-model listing failure (or ctx cancellation) aborts the rest.
func DiscoverWithProgress(ctx context.Context, s *Session, ctl ControlAPI, mantle MantleLister, progress Progress) (*Catalog, error) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	total := 2
	if mantle != nil {
		total = 3
	}
	var pmu sync.Mutex
	done := 0
	report := func(step string) {
		if progress == nil {
			return
		}
		pmu.Lock()
		defer pmu.Unlock()
		done++
		progress(step, done, total)
	}

	var (
		wg        sync.WaitGroup
		fm        *bedrock.ListFoundationModelsOutput
		fmErr     error
		listings  = []profileListing{{typ: btypes.InferenceProfileTypeSystemDefined}, {typ: btypes.InferenceProfileTypeApplication}}
		mantleIDs []string
		mantleErr error
	)
	wg.Add(1)
	go func() {
		defer wg.Done()
		fm, fmErr = ctl.ListFoundationModels(ctx, &bedrock.ListFoundationModelsInput{})
		if fmErr != nil {
			cancel() // nothing to fold profiles onto: stop the other listings
			return
		}
		report("foundation models")
	}()
	var profWG sync.WaitGroup
	for i := range listings {
		wg.Add(1)
		profWG.Add(1)
		go func(l *profileListing) {
			defer wg.Done()
			defer profWG.Done()
			l.profiles, l.err = listProfiles(ctx, ctl, l.typ)
		}(&listings[i])
	}
	wg.Add(1)
	go func() {
		defer wg.Done()
		profWG.Wait()
		if ctx.Err() == nil {
			report("inference profiles")
		}
	}()
	if mantle != nil {
		wg.Add(1)
		go func() {
			defer wg.Done()
			mantleIDs, mantleErr = mantle(ctx)
			if ctx.Err() == nil {
				report("bedrock-mantle models")
			}
		}()
	}
	wg.Wait()
	if fmErr != nil {
		return nil, fmt.Errorf("listing foundation models: %w", fmErr)
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	cat := &Catalog{Version: catalogVersion, Account: s.Identity.Account, Region: s.Region, Principal: s.CredentialID(), FetchedAt: time.Now().UTC()}

	byBase := map[string]*Model{}
	for _, sm := range fm.ModelSummaries {
		id := aws.ToString(sm.ModelId)
		if !usableText(sm) {
			continue
		}
		m := &Model{BaseID: id, Name: aws.ToString(sm.ModelName), Provider: aws.ToString(sm.ProviderName),
			Streaming: aws.ToBool(sm.ResponseStreamingSupported)}
		for _, in := range sm.InputModalities {
			m.Inputs = append(m.Inputs, string(in))
		}
		if sm.ModelLifecycle != nil {
			m.Lifecycle = string(sm.ModelLifecycle.Status)
		}
		for _, it := range sm.InferenceTypesSupported {
			if it == btypes.InferenceTypeOnDemand {
				m.OnDemand = true
			}
		}
		if m.OnDemand {
			m.Targets = append(m.Targets, Target{InvocationID: id, Kind: KindFoundation, Endpoint: EndpointRuntime, Scope: "region", ARN: aws.ToString(sm.ModelArn)})
		}
		byBase[id] = m
	}

	for _, l := range listings {
		if l.err != nil {
			cat.Warnings = append(cat.Warnings, fmt.Sprintf("listing %s inference profiles: %v", strings.ToLower(string(l.typ)), l.err))
		}
		for _, p := range l.profiles {
			if p.Status != btypes.InferenceProfileStatusActive {
				continue
			}
			base, ok := profileBase(p)
			if !ok {
				continue // a profile over several distinct models is not one model
			}
			m := byBase[base]
			if m == nil {
				continue
			}
			t := Target{InvocationID: aws.ToString(p.InferenceProfileId), Endpoint: EndpointRuntime,
				Name: aws.ToString(p.InferenceProfileName), ARN: aws.ToString(p.InferenceProfileArn)}
			if l.typ == btypes.InferenceProfileTypeApplication {
				t.Kind, t.Scope = KindApplication, "application"
				t.InvocationID = t.ARN // application profiles are invoked by ARN
			} else {
				t.Kind, t.Scope = KindSystem, geoOf(t.InvocationID)
			}
			m.Targets = append(m.Targets, t)
		}
	}

	if mantle != nil {
		// Only models discovered on bedrock-runtime may absorb a mantle ID:
		// otherwise one mantle model could swallow another depending on order.
		runtime := make(map[string]*Model, len(byBase))
		for k, v := range byBase {
			runtime[k] = v
		}
		if mantleErr != nil {
			cat.Warnings = append(cat.Warnings, "listing bedrock-mantle models: "+mantleErr.Error())
		}
		for _, id := range mantleIDs {
			m := byBase[id]
			if m == nil {
				// An id AWS documents as the same model under another id
				// (capabilities.json aliases, with their source).
				if c := CanonicalAlias(id); c != "" {
					m = runtime[c]
				}
			}
			if m == nil {
				m = runtime[revisionOf(id, runtime)]
			}
			if m == nil {
				m = &Model{BaseID: id, Name: id, Provider: providerFromID(id), Streaming: true}
				byBase[id] = m
			}
			m.Targets = append(m.Targets, Target{InvocationID: id, Kind: KindMantle, Endpoint: EndpointMantle, Scope: "region"})
		}
	}

	for _, m := range byBase {
		if len(m.Targets) == 0 {
			continue // provisioned-only: nothing on-demand to invoke
		}
		m.ID = m.BaseID
		if cm, ok := catalog.LookupBedrock(m.BaseID); ok {
			m.ID, m.CatalogID = cm.ID, cm.ID
		}
		sort.SliceStable(m.Targets, func(i, j int) bool { return targetRank(m.Targets[i]) < targetRank(m.Targets[j]) })
		cat.Models = append(cat.Models, *m)
	}
	disambiguateNames(cat.Models)
	sort.Slice(cat.Models, func(i, j int) bool {
		if cat.Models[i].Provider != cat.Models[j].Provider {
			return cat.Models[i].Provider < cat.Models[j].Provider
		}
		if cat.Models[i].Name != cat.Models[j].Name {
			return cat.Models[i].Name < cat.Models[j].Name
		}
		return cat.Models[i].BaseID < cat.Models[j].BaseID
	})
	return cat, nil
}

// listProfiles pages through one inference-profile type (1000 per page:
// the whole list is normally one round trip).
func listProfiles(ctx context.Context, ctl ControlAPI, typ btypes.InferenceProfileType) ([]btypes.InferenceProfileSummary, error) {
	var all []btypes.InferenceProfileSummary
	var next *string
	for {
		out, err := ctl.ListInferenceProfiles(ctx, &bedrock.ListInferenceProfilesInput{NextToken: next, TypeEquals: typ, MaxResults: aws.Int32(1000)})
		if err != nil {
			return all, err
		}
		all = append(all, out.InferenceProfileSummaries...)
		if out.NextToken == nil {
			return all, nil
		}
		next = out.NextToken
	}
}

// disambiguateNames makes display names unique: two distinct models AWS
// lists under the same name (separate ids that no documented alias joins)
// both show their exact Bedrock id, so the picker never offers two
// indistinguishable entries and a name lookup is never ambiguous.
func disambiguateNames(ms []Model) {
	count := map[string]int{}
	for _, m := range ms {
		count[strings.ToLower(m.Name)]++
	}
	for i := range ms {
		if count[strings.ToLower(ms[i].Name)] > 1 && ms[i].Name != ms[i].BaseID {
			ms[i].Name += " (" + ms[i].BaseID + ")"
		}
	}
}

func targetRank(t Target) int {
	switch t.Routing() {
	case RoutingGlobal:
		return 0
	case RoutingGeo:
		return 1
	case RoutingInRegion:
		if t.Endpoint == EndpointRuntime {
			return 2
		}
		return 3
	}
	return 4
}

// usableText keeps chat-capable models: text in, text out, streamed, with
// on-demand or inference-profile invocation (provisioned-only variants and
// non-streaming rerank/embedding models are not agent models).
func usableText(sm btypes.FoundationModelSummary) bool {
	in, out := false, false
	for _, m := range sm.InputModalities {
		in = in || m == btypes.ModelModalityText
	}
	for _, m := range sm.OutputModalities {
		out = out || m == btypes.ModelModalityText
	}
	if !in || !out || !aws.ToBool(sm.ResponseStreamingSupported) {
		return false
	}
	for _, it := range sm.InferenceTypesSupported {
		if it == btypes.InferenceTypeOnDemand || it == "INFERENCE_PROFILE" {
			return true
		}
	}
	return false
}

// profileBase returns the single foundation model an inference profile routes
// to, taken from the model ARNs AWS lists for it.
func profileBase(p btypes.InferenceProfileSummary) (string, bool) {
	base := ""
	for _, pm := range p.Models {
		arn := aws.ToString(pm.ModelArn)
		i := strings.LastIndex(arn, "foundation-model/")
		if i < 0 {
			return "", false
		}
		id := arn[i+len("foundation-model/"):]
		if base != "" && id != base {
			return "", false
		}
		base = id
	}
	return base, base != ""
}

func providerFromID(id string) string {
	if i := strings.Index(id, "."); i > 0 {
		return id[:i]
	}
	return "unknown"
}

// RuntimeBase is the bedrock-runtime base URL for a region.
func RuntimeBase(region string) string {
	if !ValidRegion(region) {
		return "https://bedrock-invalid-region.invalid"
	}
	return "https://bedrock-runtime." + region + ".amazonaws.com"
}

// MantleBase is the bedrock-mantle base URL for a region.
func MantleBase(region string) string {
	if !ValidRegion(region) {
		return "https://bedrock-invalid-region.invalid"
	}
	return "https://bedrock-mantle." + region + ".api.aws"
}

// NewMantleLister lists mantle models with a signed GET {mantle}/v1/models.
func NewMantleLister(s *Session) MantleLister {
	return func(ctx context.Context) ([]string, error) {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, MantleBase(s.Region)+"/v1/models", nil)
		if err != nil {
			return nil, err
		}
		hc := &http.Client{Timeout: 20 * time.Second, Transport: NewSigningTransport(s, string(EndpointMantle), nil),
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
		resp, err := hc.Do(req)
		if err != nil {
			return nil, err
		}
		defer resp.Body.Close()
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
		if resp.StatusCode != http.StatusOK {
			return nil, fmt.Errorf("HTTP %d: %s", resp.StatusCode, Redact(strings.TrimSpace(string(body))))
		}
		var out struct {
			Data []struct {
				ID     string `json:"id"`
				Status string `json:"status"`
			} `json:"data"`
		}
		if err := json.Unmarshal(body, &out); err != nil {
			return nil, err
		}
		var ids []string
		if len(out.Data) > 5000 {
			out.Data = out.Data[:5000]
		}
		for _, d := range out.Data {
			if d.Status == "" || d.Status == "available" {
				ids = append(ids, d.ID)
			}
		}
		return ids, nil
	}
}

// RouteChoice is the resolved way to serve one model on a connection.
type RouteChoice struct {
	Route  Route
	Target Target
}

// Base is the HTTPS base the route's requests go to — the binding
// destination.
func (rc RouteChoice) Base(region string) string {
	switch {
	case rc.Route.Endpoint == EndpointMantle && rc.Route.API == APIMessages:
		return MantleBase(region) + "/anthropic"
	case rc.Route.Endpoint == EndpointMantle:
		return MantleBase(region) + "/v1"
	case rc.Route.API == APIResponses || rc.Route.API == APIChat:
		return RuntimeBase(region) + "/openai/v1"
	}
	return RuntimeBase(region)
}

// Choose resolves the route and exact target for a model under the
// connection's routing: an explicit per-model pin wins; otherwise the best
// ranked route (RoutesFor: capability coverage, established reliability,
// fidelity) that has a target the routing permits. Choose is a pure function
// of (model, connection, registry): re-resolving a binding yields the same
// target, and nothing here reacts to inference failures. Global is a
// preference (falls back to geo, then in-region); geo, in-region and
// application are restrictions that are never widened. ok=false when no
// target satisfies the routing — the caller reports that, it never picks a
// target outside the restriction.
func Choose(m Model, conn Connection) (RouteChoice, error) {
	specs := rankedSpecs(m)
	if len(specs) == 0 {
		return RouteChoice{}, fmt.Errorf("%s has no inference route memcode supports on Bedrock", m.Name)
	}
	if pin := conn.Targets[m.ID]; pin != "" {
		for _, r := range specs {
			for _, t := range m.Targets {
				if t.InvocationID == pin && t.Endpoint == r.Endpoint {
					return RouteChoice{Route: r.Route, Target: t}, nil
				}
			}
		}
		return RouteChoice{}, fmt.Errorf("pinned Bedrock target %q for %s was not found in discovery (run /bedrock refresh, or change the pin)", pin, m.Name)
	}
	// Route rank (capability coverage, then established reliability) comes
	// before the routing preference: global is only a preference, and must
	// never pull a session onto a transport that cannot carry tool use.
	// Within a rank: routing preference, then registry fidelity order.
	allowed := allowedRoutings(conn.EffectiveRouting())
	for lo := 0; lo < len(specs); {
		hi := lo
		for hi < len(specs) && routeRank(specs[hi]) == routeRank(specs[lo]) {
			hi++
		}
		for _, want := range allowed {
			for _, r := range specs[lo:hi] {
				for _, t := range m.Targets {
					if t.Endpoint == r.Endpoint && t.Routing() == want {
						return RouteChoice{Route: r.Route, Target: t}, nil
					}
				}
			}
		}
		lo = hi
	}
	return RouteChoice{}, fmt.Errorf("%s has no %s inference target in %s (routing restriction %q is never widened; change it with /bedrock or %s)",
		m.Name, conn.EffectiveRouting(), conn.Region, conn.EffectiveRouting(), EnvRouting)
}

func allowedRoutings(r Routing) []Routing {
	switch r {
	case RoutingGeo:
		return []Routing{RoutingGeo, RoutingInRegion}
	case RoutingInRegion:
		return []Routing{RoutingInRegion}
	case RoutingApplication:
		return []Routing{RoutingApplication}
	}
	return []Routing{RoutingGlobal, RoutingGeo, RoutingInRegion}
}

// revisionOf maps a mantle model id onto the runtime foundation model it
// names when the runtime id is the SAME id plus a Bedrock revision suffix
// ("openai.gpt-oss-120b" → "openai.gpt-oss-120b-1:0", "x.y" → "x.y-v1:0").
// The suffix is AWS's version qualifier for one model, not a different
// model; exactly one candidate must match, otherwise nothing is merged.
func revisionOf(mantleID string, byBase map[string]*Model) string {
	match := ""
	for base := range byBase {
		rest, ok := strings.CutPrefix(base, mantleID+"-")
		if !ok || !revisionSuffix(rest) {
			continue
		}
		if match != "" {
			return ""
		}
		match = base
	}
	return match
}

// revisionSuffix matches Bedrock's model revision suffixes — "1:0", "v1:0",
// "v2". A bare number ("2507", "2") is not a revision: it usually names a
// different snapshot, and merging it would conflate distinct models.
func revisionSuffix(s string) bool {
	v := strings.HasPrefix(s, "v")
	s = strings.TrimPrefix(s, "v")
	major, minor, hasMinor := strings.Cut(s, ":")
	if !allDigits(major) {
		return false
	}
	if hasMinor {
		return allDigits(minor)
	}
	return v
}

func allDigits(s string) bool {
	if s == "" {
		return false
	}
	for _, r := range s {
		if r < '0' || r > '9' {
			return false
		}
	}
	return true
}
