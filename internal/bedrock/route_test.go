package bedrock

import (
	"strings"
	"testing"

	"github.com/memcode-ai/memcode/catalog"
)

func tgt(id string, kind TargetKind, ep Endpoint, scope string) Target {
	return Target{InvocationID: id, Kind: kind, Endpoint: ep, Scope: scope}
}

var (
	opusGlobal = tgt("global.anthropic.claude-opus-5-6", KindSystem, EndpointRuntime, "global")
	opusUS     = tgt("us.anthropic.claude-opus-5-6", KindSystem, EndpointRuntime, "us")
	opusRegion = tgt("anthropic.claude-opus-5-6", KindFoundation, EndpointRuntime, "region")
	opusApp    = tgt("arn:aws:bedrock:us-east-1:111111111111:application-inference-profile/abc", KindApplication, EndpointRuntime, "application")
)

func opusModel(targets ...Target) Model {
	return Model{ID: "claude-opus-5-6", BaseID: "anthropic.claude-opus-5-6", CatalogID: "claude-opus-5-6", Name: "Claude Opus 5.6", Provider: "Anthropic", Targets: targets}
}

func TestTargetRoutingClass(t *testing.T) {
	cases := map[Target]Routing{
		opusGlobal: RoutingGlobal, opusUS: RoutingGeo, opusRegion: RoutingInRegion, opusApp: RoutingApplication,
		tgt("openai.gpt-oss-120b", KindMantle, EndpointMantle, "region"): RoutingInRegion,
	}
	for tg, want := range cases {
		if got := tg.Routing(); got != want {
			t.Errorf("%s: Routing() = %s, want %s", tg.InvocationID, got, want)
		}
	}
}

func TestChooseGlobalPreference(t *testing.T) {
	conn := Connection{Name: "x", Region: region1} // routing "" = global
	m := opusModel(opusRegion, opusUS, opusApp, opusGlobal)
	rc, err := Choose(m, conn)
	if err != nil {
		t.Fatal(err)
	}
	if rc.Target.InvocationID != opusGlobal.InvocationID {
		t.Fatalf("global preference chose %s, want the global profile", rc.Target.InvocationID)
	}
	if rc.Route != (Route{EndpointRuntime, APIMessages}) {
		t.Fatalf("Claude route = %s, want bedrock-runtime/messages", rc.Route)
	}
	if got := rc.Base(region1); got != "https://bedrock-runtime.us-east-1.amazonaws.com" {
		t.Fatalf("Base = %s", got)
	}

	// No global profile: falls back to geo, then to in-region. Never to an
	// application profile (that is a restriction, not a fallback).
	rc, err = Choose(opusModel(opusRegion, opusApp, opusUS), conn)
	if err != nil || rc.Target.InvocationID != opusUS.InvocationID {
		t.Fatalf("fallback without global = %v %v, want geo", rc.Target.InvocationID, err)
	}
	rc, err = Choose(opusModel(opusApp, opusRegion), conn)
	if err != nil || rc.Target.InvocationID != opusRegion.InvocationID {
		t.Fatalf("fallback without global/geo = %v %v, want in-region", rc.Target.InvocationID, err)
	}
	if _, err := Choose(opusModel(opusApp), conn); err == nil {
		t.Fatal("global preference must not widen to an application profile")
	}
}

func TestChooseRestrictionsNeverWiden(t *testing.T) {
	all := opusModel(opusGlobal, opusUS, opusRegion, opusApp)

	geo := Connection{Name: "x", Region: region1, Routing: RoutingGeo}
	rc, err := Choose(all, geo)
	if err != nil || rc.Target.InvocationID != opusUS.InvocationID {
		t.Fatalf("geo with geo available = %v %v", rc.Target.InvocationID, err)
	}
	rc, err = Choose(opusModel(opusGlobal, opusRegion), geo)
	if err != nil || rc.Target.Routing() == RoutingGlobal {
		t.Fatalf("geo restriction selected %v (%v); a global profile is never allowed", rc.Target.InvocationID, err)
	}
	if _, err := Choose(opusModel(opusGlobal), geo); err == nil {
		t.Fatal("geo restriction with only a global profile must error, not widen")
	} else if !strings.Contains(err.Error(), "never widened") {
		t.Fatalf("error should explain the restriction: %v", err)
	}

	inRegion := Connection{Name: "x", Region: region1, Routing: RoutingInRegion}
	rc, err = Choose(all, inRegion)
	if err != nil || rc.Target.InvocationID != opusRegion.InvocationID {
		t.Fatalf("in-region = %v %v", rc.Target.InvocationID, err)
	}
	if _, err := Choose(opusModel(opusGlobal, opusUS, opusApp), inRegion); err == nil {
		t.Fatal("in-region must never select any inference profile")
	}

	app := Connection{Name: "x", Region: region1, Routing: RoutingApplication}
	rc, err = Choose(all, app)
	if err != nil || rc.Target.Kind != KindApplication {
		t.Fatalf("application = %v %v", rc.Target.InvocationID, err)
	}
	if _, err := Choose(opusModel(opusGlobal, opusUS, opusRegion), app); err == nil {
		t.Fatal("application routing must only select application profiles")
	}
}

func TestChoosePin(t *testing.T) {
	m := opusModel(opusGlobal, opusUS, opusRegion, opusApp)
	conn := Connection{Name: "x", Region: region1, Routing: RoutingInRegion,
		Targets: map[string]string{"claude-opus-5-6": opusApp.InvocationID}}
	rc, err := Choose(m, conn)
	if err != nil || rc.Target.InvocationID != opusApp.InvocationID {
		t.Fatalf("pin = %v %v, want the pinned application profile", rc.Target.InvocationID, err)
	}
	conn.Targets["claude-opus-5-6"] = "eu.anthropic.claude-opus-5-6"
	if _, err := Choose(m, conn); err == nil || !strings.Contains(err.Error(), "not found in discovery") {
		t.Fatalf("unknown pin must error, got %v", err)
	}
}

func TestChooseRouteFidelityFromRegistry(t *testing.T) {
	oss := func(targets ...Target) Model {
		return Model{ID: "openai.gpt-oss-120b-1:0", BaseID: "openai.gpt-oss-120b-1:0", Name: "gpt-oss-120b", Provider: "OpenAI", Targets: targets}
	}
	runtime := tgt("openai.gpt-oss-120b-1:0", KindFoundation, EndpointRuntime, "region")
	mantle := tgt("openai.gpt-oss-120b", KindMantle, EndpointMantle, "region")
	conn := Connection{Name: "x", Region: region1}

	// gpt-oss: runtime ConverseStream carries tools and is live-verified, so
	// it outranks mantle Responses (documented, unverified) even though both
	// targets exist — coverage and reliability, not endpoint preference.
	rc, err := Choose(oss(runtime, mantle), conn)
	if err != nil {
		t.Fatal(err)
	}
	if rc.Route != (Route{EndpointRuntime, APIConverse}) || rc.Target.InvocationID != runtime.InvocationID {
		t.Fatalf("gpt-oss default: %s %s, want bedrock-runtime/converse", rc.Route, rc.Target.InvocationID)
	}
	if got := rc.Base(region1); got != "https://bedrock-runtime.us-east-1.amazonaws.com" {
		t.Fatalf("runtime base = %s", got)
	}
	if got := RoutesFor(oss(runtime, mantle)); len(got) != 3 || got[0] != (Route{EndpointRuntime, APIConverse}) ||
		got[1] != (Route{EndpointMantle, APIResponses}) || got[2] != (Route{EndpointRuntime, APIChat}) {
		t.Fatalf("RoutesFor(gpt-oss) = %v", got)
	}

	// Mantle-only discovery still serves mantle Responses.
	rc, err = Choose(oss(mantle), conn)
	if err != nil || rc.Route != (Route{EndpointMantle, APIResponses}) {
		t.Fatalf("gpt-oss mantle-only: %v %v", rc.Route, err)
	}
	if got := rc.Base(region1); got != "https://bedrock-mantle.us-east-1.api.aws/v1" {
		t.Fatalf("mantle base = %s", got)
	}

	// A pin wins over the ranking.
	pinned := conn
	pinned.Targets = map[string]string{"openai.gpt-oss-120b-1:0": mantle.InvocationID}
	rc, err = Choose(oss(runtime, mantle), pinned)
	if err != nil || rc.Route != (Route{EndpointMantle, APIResponses}) || rc.Target.InvocationID != mantle.InvocationID {
		t.Fatalf("pinned mantle target: %v %v %v", rc.Route, rc.Target.InvocationID, err)
	}

	// RoutesFor filters the ranked order to endpoints the model is on.
	if got := RoutesFor(oss(runtime)); len(got) != 2 || got[0].API != APIConverse || got[1].API != APIChat {
		t.Fatalf("RoutesFor(runtime-only gpt-oss) = %v", got)
	}

	// An unregistered model gets the generic routes only.
	unk := Model{ID: "acme.chat-v1:0", BaseID: "acme.chat-v1:0", Name: "Acme", Targets: []Target{tgt("acme.chat-v1:0", KindFoundation, EndpointRuntime, "region")}}
	rc, err = Choose(unk, conn)
	if err != nil || rc.Route != (Route{EndpointRuntime, APIConverse}) {
		t.Fatalf("unregistered: %v %v", rc.Route, err)
	}
	if c, ok := Lookup("acme.chat-v1:0"); ok || c.Tools != Unknown {
		t.Fatal("unregistered model must have unknown tools")
	}

	// A model on no supported endpoint has no route.
	if _, err := Choose(Model{BaseID: "anthropic.claude-opus-5-6", Name: "x"}, conn); err == nil {
		t.Fatal("no targets must error")
	}
}

func TestRegistryAndEffective(t *testing.T) {
	c, ok := Lookup("anthropic.claude-opus-5-6")
	if !ok || !AgentReady(c) || c.Cache1h != Yes {
		t.Fatalf("Claude Opus 5.6 registry = %+v %v", c, ok)
	}
	if c, _ := Lookup("meta.llama3-8b-instruct-v1:0"); c.Tools != No || AgentReady(c) {
		t.Fatal("Llama 3.0 must be marked no-tools")
	}
	// Verification fills an Unknown, never invents CachePoints over a documented value.
	m := Model{BaseID: "acme.chat-v1:0"}
	if AgentReady(Effective(m, Verified{})) {
		t.Fatal("unknown tools must not be agent-ready")
	}
	if !AgentReady(Effective(m, Verified{Tools: Yes})) {
		t.Fatal("verified tools must be agent-ready")
	}
	nova := Model{BaseID: "amazon.nova-pro-v1:0"}
	if got := Effective(nova, Verified{CachePoints: No}); got.CachePoints != Yes {
		t.Fatalf("verification overrode a documented cache capability: %s", got.CachePoints)
	}
}

func TestParseRouting(t *testing.T) {
	for in, want := range map[string]Routing{"": RoutingGlobal, "GLOBAL": RoutingGlobal, "us": RoutingGeo, "cross-region": RoutingGeo,
		"in-region": RoutingInRegion, "none": RoutingInRegion, "app": RoutingApplication} {
		if got, ok := ParseRouting(in); !ok || got != want {
			t.Errorf("ParseRouting(%q) = %s %v, want %s", in, got, ok, want)
		}
	}
	if _, ok := ParseRouting("everywhere"); ok {
		t.Error("invalid routing accepted")
	}
	if geoOf("us-gov.anthropic.x") != "us-gov" || geoOf("anthropic.claude") != "" || geoOf("global.x") != "global" {
		t.Error("geoOf")
	}
}

// Choose is a pure function of (model, connection, registry): the same
// inputs always give the same target, so a binding re-resolves identically.
func TestChooseDeterministic(t *testing.T) {
	runtime := tgt("openai.gpt-oss-120b-1:0", KindFoundation, EndpointRuntime, "region")
	mantle := tgt("openai.gpt-oss-120b", KindMantle, EndpointMantle, "region")
	for _, order := range [][]Target{{runtime, mantle}, {mantle, runtime}} {
		m := Model{ID: "openai.gpt-oss-120b-1:0", BaseID: "openai.gpt-oss-120b-1:0", Name: "gpt-oss-120b", Targets: order}
		first, err := Choose(m, Connection{Name: "x", Region: region1})
		if err != nil {
			t.Fatal(err)
		}
		for i := 0; i < 20; i++ {
			rc, _ := Choose(m, Connection{Name: "x", Region: region1})
			if rc != first {
				t.Fatalf("Choose not deterministic: %v vs %v", rc, first)
			}
		}
		if first.Target.InvocationID != runtime.InvocationID {
			t.Fatalf("target order %v changed the choice: %v", ids(order), first.Target.InvocationID)
		}
	}
}

func TestRankSpecs(t *testing.T) {
	ver := Reliability{Status: "verified", Date: "2026-12-16", Note: "x"}
	a := RouteSpec{Route: Route{EndpointMantle, APIResponses}, Covers: RouteCoverage{Tools: Yes}}
	b := RouteSpec{Route: Route{EndpointRuntime, APIConverse}, Covers: RouteCoverage{Tools: Yes}, Reliability: ver}
	c := RouteSpec{Route: Route{EndpointRuntime, APIChat}, Reliability: ver}                                     // verified but tools not established
	d := RouteSpec{Route: Route{EndpointRuntime, APIMessages}, Covers: RouteCoverage{Tools: Yes, Streaming: No}} // no streaming
	e := RouteSpec{Route: Route{EndpointMantle, APIChat}, Covers: RouteCoverage{Tools: Yes}}
	got := rankSpecs([]RouteSpec{c, a, d, b, e})
	want := []Route{b.Route, a.Route, e.Route, c.Route, d.Route}
	for i := range want {
		if got[i].Route != want[i] {
			t.Fatalf("rank = %v, want %v", got, want)
		}
	}
}

// GPT-5/6: bedrock-runtime Responses is the only route with full coverage
// (still unverified), so it stays first; within the top-ranked routes the
// global routing preference picks the global profile.
func TestChooseCoverageBeforeRoutingPreference(t *testing.T) {
	gpt := func(targets ...Target) Model {
		return Model{ID: "openai.gpt-6.3-astra", BaseID: "openai.gpt-6.3-astra", Name: "GPT-6.3 Astra", Targets: targets}
	}
	rt := tgt("openai.gpt-6.3-astra", KindFoundation, EndpointRuntime, "region")
	gl := tgt("global.openai.gpt-6.3-astra", KindSystem, EndpointRuntime, "global")
	ml := tgt("openai.gpt-6.3-astra", KindMantle, EndpointMantle, "region")
	conn := Connection{Name: "x", Region: region1}
	rc, err := Choose(gpt(rt, ml, gl), conn)
	if err != nil || rc.Route != (Route{EndpointRuntime, APIResponses}) || rc.Target.InvocationID != gl.InvocationID {
		t.Fatalf("gpt-6 = %v %v %v, want runtime/responses via the global profile", rc.Route, rc.Target.InvocationID, err)
	}
	if got := RoutesFor(gpt(rt, ml)); got[0] != (Route{EndpointRuntime, APIResponses}) || got[1] != (Route{EndpointMantle, APIResponses}) || got[2] != (Route{EndpointRuntime, APIConverse}) {
		t.Fatalf("RoutesFor(gpt-6) = %v (covered routes first, fidelity among them)", got)
	}
}

func TestRegistryRoutesDeclareReliability(t *testing.T) {
	for _, c := range registry.Families {
		if len(c.Routes) < 2 {
			continue
		}
		for _, r := range c.Routes {
			if r.Reliability.Status == "" {
				t.Errorf("%v %s: multi-route family must state reliability", c.Match, r.Route)
			}
		}
	}
	if s := SpecFor(Model{BaseID: "openai.gpt-oss-120b-1:0", Targets: []Target{tgt("x", KindFoundation, EndpointRuntime, "region")}}, Route{EndpointRuntime, APIConverse}); !s.Reliability.Verified() || s.Reliability.Date != "2026-12-16" {
		t.Fatalf("gpt-oss converse reliability = %+v", s.Reliability)
	}
}

func TestValidateRegistry(t *testing.T) {
	bad := []registryFile{
		{Families: []Capability{{Match: []string{"a.*"}, Window: 1000}}},                                                                                                    // window without source
		{Families: []Capability{{Match: []string{"a.*"}, Window: 1000, MaxOutput: 2000, LimitsSource: "x"}}},                                                                // output > window
		{Families: []Capability{{Match: []string{"a.*"}, Routes: []RouteSpec{{Route: Route{EndpointRuntime, APIConverse}, Reliability: Reliability{Status: "verified"}}}}}}, // verified without date/note
		{Families: []Capability{{Match: []string{"a.*"}, Routes: []RouteSpec{{Route: Route{EndpointRuntime, APIConverse}, Reliability: Reliability{Status: "works"}}}}}},
		{Families: []Capability{{Match: []string{"a.*"}, Tools: "maybe"}}},
		{Aliases: []AliasGroup{{IDs: []string{"a.x", "b.x"}}}},                                                          // no source
		{Aliases: []AliasGroup{{IDs: []string{"a.x"}, Source: "doc"}}},                                                  // one id
		{Aliases: []AliasGroup{{IDs: []string{"a.x", "b.x"}, Source: "d"}, {IDs: []string{"b.x", "c.x"}, Source: "d"}}}, // overlapping
	}
	for i, f := range bad {
		if err := validateRegistry(f); err == nil {
			t.Errorf("case %d: invalid registry accepted", i)
		}
	}
	if err := validateRegistry(registry); err != nil {
		t.Fatalf("shipped registry invalid: %v", err)
	}
}

func TestCanonicalAlias(t *testing.T) {
	if got := CanonicalAlias("moonshotai.kimi-k2-thinking"); got != "moonshot.kimi-k2-thinking" {
		t.Fatalf("CanonicalAlias(moonshotai.kimi-k2-thinking) = %q", got)
	}
	for _, id := range []string{"moonshot.kimi-k2-thinking", "moonshotai.kimi-k2.5", "moonshotai.kimi-k3", "acme.x"} {
		if got := CanonicalAlias(id); got != "" {
			t.Errorf("CanonicalAlias(%s) = %q, want none", id, got)
		}
	}
}

// Unknown capabilities stay Unknown (never collapsed to No or Yes), through
// the registry, Effective and EffectiveOn.
func TestUnknownStaysUnknown(t *testing.T) {
	kimi := Model{BaseID: "moonshotai.kimi-k3", Targets: []Target{tgt("global.moonshotai.kimi-k3", KindSystem, EndpointRuntime, "global")}}
	for _, c := range []Capability{Effective(kimi, Verified{}), EffectiveOn(kimi, Verified{}, Route{EndpointRuntime, APIConverse})} {
		if c.Tools != Unknown || c.Reasoning != Unknown || c.CachePoints != Unknown || AgentReady(c) {
			t.Fatalf("kimi k3 capabilities invented: %+v", c)
		}
	}
	oss := Model{BaseID: "openai.gpt-oss-120b-1:0", Targets: []Target{tgt("openai.gpt-oss-120b-1:0", KindFoundation, EndpointRuntime, "region")}}
	on := EffectiveOn(oss, Verified{}, Route{EndpointRuntime, APIChat}) // chat declares no coverage
	if on.Tools != Yes || on.ParallelTools != Unknown {
		t.Fatalf("route without coverage must leave family values: %+v", on)
	}
	if got := EffectiveOn(oss, Verified{Tools: No}, Route{EndpointRuntime, APIConverse}); got.Tools != No {
		t.Fatalf("a verified failure must win: %s", got.Tools)
	}
	// The safeguard models are separate models with their own cards: the
	// gpt-oss family no longer claims them.
	if _, ok := Lookup("openai.gpt-oss-safeguard-120b"); ok {
		t.Fatal("gpt-oss-safeguard must not inherit the gpt-oss registry entry")
	}
}

func TestLimitsFor(t *testing.T) {
	conn := Connection{Name: "x", Region: region1}
	unk := Model{ID: "acme.chat-v1:0", BaseID: "acme.chat-v1:0"}
	c, _ := Lookup(unk.BaseID)
	l := LimitsFor(unk, c, conn)
	if l.Window != AssumedWindow || l.MaxOutput != AssumedMaxOutput || l.Source != LimitAssumed || !l.Assumed() {
		t.Fatalf("unknown model limits = %+v", l)
	}
	if n := LimitsNote(l, unk.ID); !strings.Contains(n, "window assumed 32K") || !strings.Contains(n, "/bedrock limit acme.chat-v1:0") {
		t.Fatalf("note = %q", n)
	}

	// A name that a shipped family substring rule would match ("kimi-k2",
	// "gpt-6") never borrows that rule's window: only documented Bedrock
	// limits or the assumption apply.
	k3 := Model{ID: "moonshotai.kimi-k3", BaseID: "moonshotai.kimi-k3"}
	c, _ = Lookup(k3.BaseID)
	l = LimitsFor(k3, c, conn)
	if l.Window != 1000000 || l.Source != LimitRegistry || l.MaxOutput != AssumedMaxOutput || l.MaxOutputSource != LimitAssumed || l.Note == "" {
		t.Fatalf("kimi k3 limits = %+v", l)
	}

	oss := Model{ID: "openai.gpt-oss-120b-1:0", BaseID: "openai.gpt-oss-120b-1:0"}
	c, _ = Lookup(oss.BaseID)
	if l = LimitsFor(oss, c, conn); l.Window != 128000 || l.MaxOutput != 16000 || l.Source != LimitRegistry || l.Assumed() || LimitsNote(l, oss.ID) != "" {
		t.Fatalf("gpt-oss limits = %+v", l)
	}

	opus := Model{ID: "claude-opus-5-6", BaseID: "anthropic.claude-opus-5-6", CatalogID: "claude-opus-5-6"}
	c, _ = Lookup(opus.BaseID)
	if l = LimitsFor(opus, c, conn); l.Source != LimitCatalog || l.Window != catalog.ContextWindow("claude-opus-5-6") || l.MaxOutput != catalog.MaxOutputTokens("claude-opus-5-6") {
		t.Fatalf("catalog-mapped opus limits = %+v", l)
	}
	// Registry (Bedrock-specific) limits win over the catalog entry.
	if l = LimitsFor(opus, Capability{Window: 200000, LimitsSource: "card"}, conn); l.Window != 200000 || l.Source != LimitRegistry || l.MaxOutputSource != LimitCatalog {
		t.Fatalf("registry over catalog = %+v", l)
	}

	// Overrides win, per field; keyed by canonical id (base id also accepted).
	conn.Limits = map[string]Limit{"claude-opus-5-6": {Window: 300000}, "acme.chat-v1:0": {Window: 65536, MaxOutput: 100000}}
	if l = LimitsFor(opus, c, conn); l.Window != 300000 || l.Source != LimitOverride || l.MaxOutputSource != LimitCatalog {
		t.Fatalf("override = %+v", l)
	}
	if l = LimitsFor(unk, Capability{}, conn); l.Window != 65536 || l.MaxOutput != 65536 || l.Source != LimitOverride {
		t.Fatalf("override clamp = %+v", l)
	}
	conn.Limits = map[string]Limit{"openai.gpt-oss-120b-1:0": {MaxOutput: 8000}}
	if l = LimitsFor(oss, Capability{Window: 128000, MaxOutput: 16000, LimitsSource: "x"}, conn); l.MaxOutput != 8000 || l.MaxOutputSource != LimitOverride || l.Source != LimitRegistry {
		t.Fatalf("partial override = %+v", l)
	}
}
