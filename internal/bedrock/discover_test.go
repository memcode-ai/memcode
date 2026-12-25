package bedrock

import (
	"context"
	"errors"
	"sort"
	"strings"
	"sync"
	"testing"

	btypes "github.com/aws/aws-sdk-go-v2/service/bedrock/types"

	"github.com/memcode-ai/memcode/catalog"
)

const (
	sysT = btypes.InferenceProfileTypeSystemDefined
	appT = btypes.InferenceProfileTypeApplication
	act  = btypes.InferenceProfileStatusActive
)

// realisticControl mirrors the shapes a live us-east-1 account returns.
func realisticControl() *fakeControl {
	return &fakeControl{
		models: []btypes.FoundationModelSummary{
			fm("anthropic.claude-opus-5-6", "Anthropic", "Claude Opus 5.6", textImgIn, textOut, true, viaProf),
			fm("anthropic.claude-opus-5", "Anthropic", "Claude Opus 5", textImgIn, textOut, true, viaProf),
			fm("amazon.nova-pro-v1:0", "Amazon", "Nova Pro", textImgIn, textOut, true, onDemand, viaProf),
			fm("amazon.nova-pro-v1:0:24k", "Amazon", "Nova Pro", textImgIn, textOut, true, provOnly),
			fm("openai.gpt-oss-120b-1:0", "OpenAI", "gpt-oss-120b", textIn, textOut, true, onDemand),
			fm("amazon.titan-embed-text-v2:0", "Amazon", "Titan Text Embeddings V2", textIn, []btypes.ModelModality{btypes.ModelModalityEmbedding}, false, onDemand),
			fm("stability.sd3-x", "Stability AI", "SD3", textIn, []btypes.ModelModality{btypes.ModelModalityImage}, true, onDemand),
			fm("cohere.command-text-v14", "Cohere", "Command", textIn, textOut, false, onDemand),
			fm("acme.profile-only-v1:0", "Acme", "Profile Only", textIn, textOut, true, viaProf), // no profile lists it
		},
		system: []btypes.InferenceProfileSummary{
			profile("global.anthropic.claude-opus-5-6", "Global Claude Opus 5.6", sysT, act,
				fmArn("us-east-1", "anthropic.claude-opus-5-6"), fmArn("eu-west-1", "anthropic.claude-opus-5-6"), fmArn("ap-northeast-1", "anthropic.claude-opus-5-6")),
			profile("us.anthropic.claude-opus-5-6", "US Claude Opus 5.6", sysT, act,
				fmArn("us-east-1", "anthropic.claude-opus-5-6"), fmArn("us-west-2", "anthropic.claude-opus-5-6")),
			profile("us.anthropic.claude-opus-5", "US Claude Opus 5", sysT, act, fmArn("us-east-1", "anthropic.claude-opus-5")),
			profile("us.amazon.nova-pro-v1:0", "US Nova Pro", sysT, act, fmArn("us-east-1", "amazon.nova-pro-v1:0"), fmArn("us-west-2", "amazon.nova-pro-v1:0")),
			// A profile spanning two DIFFERENT foundation models is not one model.
			profile("us.mixed-router", "Mixed", sysT, act, fmArn("us-east-1", "anthropic.claude-opus-5-6"), fmArn("us-east-1", "amazon.nova-pro-v1:0")),
			profile("eu.anthropic.claude-opus-5-6", "EU Opus (inactive)", sysT, btypes.InferenceProfileStatus("INACTIVE"), fmArn("eu-west-1", "anthropic.claude-opus-5-6")),
		},
		app: []btypes.InferenceProfileSummary{
			profile("abc123", "team-opus", appT, act, fmArn("us-east-1", "anthropic.claude-opus-5-6")),
		},
		pageSize: 2,
	}
}

func mantleOf(ids ...string) MantleLister {
	return func(context.Context) ([]string, error) { return ids, nil }
}

func ids(ts []Target) []string {
	var out []string
	for _, t := range ts {
		out = append(out, t.InvocationID)
	}
	return out
}

func TestDiscoverRealisticAccount(t *testing.T) {
	s := testSession(acctA, region1)
	cat, err := Discover(context.Background(), s, realisticControl(),
		mantleOf("openai.gpt-oss-120b", "openai.gpt-oss-120b-safeguard", "zai.glm-5-3"))
	if err != nil {
		t.Fatal(err)
	}
	if len(cat.Warnings) != 0 {
		t.Fatalf("unexpected warnings %v", cat.Warnings)
	}
	if cat.Account != acctA || cat.Region != region1 || cat.Principal != s.CredentialID() {
		t.Fatalf("partition fields = %s %s %s", cat.Account, cat.Region, cat.Principal)
	}
	byBase := map[string]Model{}
	for _, m := range cat.Models {
		if _, dup := byBase[m.BaseID]; dup {
			t.Fatalf("duplicate model %s", m.BaseID)
		}
		byBase[m.BaseID] = m
	}

	// Filters.
	for _, gone := range []string{"amazon.nova-pro-v1:0:24k", "amazon.titan-embed-text-v2:0", "stability.sd3-x", "cohere.command-text-v14", "acme.profile-only-v1:0"} {
		if _, ok := byBase[gone]; ok {
			t.Errorf("%s should be filtered out of discovery", gone)
		}
	}

	// Catalog mapping is exact.
	opus, ok := byBase["anthropic.claude-opus-5-6"]
	if !ok || opus.ID != "claude-opus-5-6" || opus.CatalogID != "claude-opus-5-6" {
		t.Fatalf("opus 5.6 = %+v", opus)
	}
	old, ok := byBase["anthropic.claude-opus-5"]
	if !ok {
		t.Fatal("anthropic.claude-opus-5 missing")
	}
	// models.json lists "claude-opus-5" as an ALIAS of claude-opus-5-6; a
	// different Bedrock version must still never map onto it.
	if old.CatalogID != "" || old.ID != "anthropic.claude-opus-5" {
		t.Fatalf("anthropic.claude-opus-5 mapped onto %q/%q", old.ID, old.CatalogID)
	}

	// Profiles fold onto their foundation model, ranked global, geo, region, app.
	got := ids(opus.Targets)
	want := []string{"global.anthropic.claude-opus-5-6", "us.anthropic.claude-opus-5-6",
		"arn:aws:bedrock:us-east-1:111111111111:application-inference-profile/abc123"}
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("opus targets = %v, want %v (mixed and inactive profiles excluded, no in-region target without ON_DEMAND)", got, want)
	}
	if app := opus.Targets[2]; app.Kind != KindApplication || app.Scope != "application" || app.ARN != app.InvocationID {
		t.Fatalf("application profile must be invoked by ARN: %+v", app)
	}
	if opus.OnDemand {
		t.Fatal("opus has no on-demand in-region invocation")
	}
	nova := byBase["amazon.nova-pro-v1:0"]
	if strings.Join(ids(nova.Targets), ",") != "us.amazon.nova-pro-v1:0,amazon.nova-pro-v1:0" {
		t.Fatalf("nova targets = %v", ids(nova.Targets))
	}
	for _, m := range cat.Models {
		for _, tg := range m.Targets {
			if tg.InvocationID == "us.mixed-router" {
				t.Fatalf("multi-model profile merged into %s", m.BaseID)
			}
		}
	}

	// Mantle revision merge.
	oss := byBase["openai.gpt-oss-120b-1:0"]
	if !oss.OnEndpoint(EndpointMantle) || !oss.OnEndpoint(EndpointRuntime) {
		t.Fatalf("openai.gpt-oss-120b should merge into the -1:0 runtime model: %v", ids(oss.Targets))
	}
	if _, ok := byBase["openai.gpt-oss-120b"]; ok {
		t.Fatal("merged mantle id must not also be a separate model")
	}
	sg, ok := byBase["openai.gpt-oss-120b-safeguard"]
	if !ok || sg.OnEndpoint(EndpointRuntime) || sg.Provider != "openai" {
		t.Fatalf("safeguard is a different model (mantle-only): %+v", sg)
	}
	if glm, ok := byBase["zai.glm-5-3"]; !ok || glm.Targets[0].Kind != KindMantle || glm.CatalogID != "" {
		t.Fatalf("mantle-only GLM: %+v", glm)
	}

	// Catalog.Find by canonical, base and catalog id.
	for _, q := range []string{"claude-opus-5-6", "anthropic.claude-opus-5-6"} {
		if m, ok := cat.Find(q); !ok || m.BaseID != "anthropic.claude-opus-5-6" {
			t.Errorf("Find(%q) = %v %v", q, m.BaseID, ok)
		}
	}
	if _, ok := (*Catalog)(nil).Find("x"); ok {
		t.Error("nil catalog Find")
	}
}

func TestRevisionOf(t *testing.T) {
	set := func(ids ...string) map[string]*Model {
		m := map[string]*Model{}
		for _, id := range ids {
			m[id] = &Model{BaseID: id}
		}
		return m
	}
	cases := []struct {
		mantle string
		bases  []string
		want   string
	}{
		{"openai.gpt-oss-120b", []string{"openai.gpt-oss-120b-1:0", "openai.gpt-oss-20b-1:0"}, "openai.gpt-oss-120b-1:0"},
		{"acme.m", []string{"acme.m-v1:0"}, "acme.m-v1:0"},
		{"acme.m", []string{"acme.m-1:0", "acme.m-v2:0"}, ""}, // ambiguous: never merged
		{"openai.gpt-oss-120b-safeguard", []string{"openai.gpt-oss-120b-1:0"}, ""},
		{"openai.gpt-oss-120b", []string{"openai.gpt-oss-120b-safeguard-1:0"}, ""},
		{"acme.m", []string{"acme.m-large-1:0"}, ""},
		{"acme.m", []string{"acme.m-1:x"}, ""},
		{"qwen.q3", []string{"qwen.q3-2507"}, ""}, // a dated snapshot is a different model
		{"acme.m", []string{"acme.m-2"}, ""},
		{"acme.m", []string{"acme.m-v2"}, "acme.m-v2"},
	}
	for _, c := range cases {
		if got := revisionOf(c.mantle, set(c.bases...)); got != c.want {
			t.Errorf("revisionOf(%q, %v) = %q, want %q", c.mantle, c.bases, got, c.want)
		}
	}
}

func TestDiscoverAmbiguousMantleNotMerged(t *testing.T) {
	ctl := &fakeControl{models: []btypes.FoundationModelSummary{
		fm("acme.m-1:0", "Acme", "M one", textIn, textOut, true, onDemand),
		fm("acme.m-v2:0", "Acme", "M two", textIn, textOut, true, onDemand),
	}}
	cat, err := Discover(context.Background(), testSession(acctA, region1), ctl, mantleOf("acme.m"))
	if err != nil {
		t.Fatal(err)
	}
	if len(cat.Models) != 3 {
		t.Fatalf("ambiguous mantle id should stay separate: %d models", len(cat.Models))
	}
	for _, m := range cat.Models {
		if m.BaseID != "acme.m" && m.OnEndpoint(EndpointMantle) {
			t.Fatalf("mantle target merged into %s", m.BaseID)
		}
	}
}

func TestDiscoverPartialFailures(t *testing.T) {
	ctl := realisticControl()
	ctl.profileErr = errors.New("AccessDeniedException: not authorized to perform bedrock:ListInferenceProfiles")
	cat, err := Discover(context.Background(), testSession(acctA, region1), ctl,
		func(context.Context) ([]string, error) { return nil, errors.New("HTTP 503") })
	if err != nil {
		t.Fatalf("profile/mantle failures must not fail discovery: %v", err)
	}
	if len(cat.Warnings) != 3 {
		t.Fatalf("want 2 profile warnings + 1 mantle warning, got %v", cat.Warnings)
	}
	joined := strings.Join(cat.Warnings, "\n")
	if !strings.Contains(joined, "inference profiles") || !strings.Contains(joined, "bedrock-mantle") {
		t.Fatalf("warnings = %v", cat.Warnings)
	}
	// On-demand models survive; profile-only ones have nothing to invoke.
	if _, ok := cat.Find("amazon.nova-pro-v1:0"); !ok {
		t.Fatal("on-demand nova should still be discovered")
	}
	if _, ok := cat.Find("claude-opus-5-6"); ok {
		t.Fatal("profile-only opus has no target without profiles")
	}

	// ListFoundationModels failing IS a failure.
	ctl.fmErr = errors.New("boom")
	if _, err := Discover(context.Background(), testSession(acctA, region1), ctl, nil); err == nil {
		t.Fatal("foundation model listing failure must fail discovery")
	}
}

func TestDynamicModelsFromDiscovery(t *testing.T) {
	isolate(t)
	cat, err := Discover(context.Background(), testSession(acctA, region1), realisticControl(), mantleOf("zai.glm-5-3", "openai.gpt-oss-120b"))
	if err != nil {
		t.Fatal(err)
	}
	m := &Manager{cat: cat}
	dyn := map[string]catalog.CatalogModel{}
	for _, d := range m.DynamicModels() {
		dyn[d.ID] = d
	}
	if _, ok := dyn["claude-opus-5-6"]; ok {
		t.Fatal("catalog-known model must not be registered dynamically")
	}
	glm, ok := dyn["zai.glm-5-3"]
	if !ok || glm.Vendor != DynamicVendor || !strings.Contains(glm.Desc, "/bedrock test") {
		t.Fatalf("unregistered GLM = %+v", glm)
	}
	if oss := dyn["openai.gpt-oss-120b-1:0"]; oss.Desc != "via Amazon Bedrock" || oss.Window != 128000 {
		t.Fatalf("gpt-oss dynamic entry = %+v", oss)
	}
}

// A mantle-only model never absorbs another mantle-only model, whatever the
// listing order.
func TestDiscoverMantleOnlyNotMergedWithEachOther(t *testing.T) {
	for _, order := range [][]string{{"acme.m-v2", "acme.m"}, {"acme.m", "acme.m-v2"}} {
		cat, err := Discover(context.Background(), testSession(acctA, region1), &fakeControl{}, mantleOf(order...))
		if err != nil {
			t.Fatal(err)
		}
		if len(cat.Models) != 2 {
			t.Fatalf("order %v: %d models, want 2", order, len(cat.Models))
		}
		for _, m := range cat.Models {
			if len(m.Targets) != 1 {
				t.Fatalf("order %v: %s has targets %v", order, m.BaseID, ids(m.Targets))
			}
		}
	}
}

// A Bedrock ID that a shipped catalog alias spells identically (the legacy
// "gpt-oss-120b" alias targets Haiku) resolves to the discovered model, never
// through the alias.
func TestCatalogLookupExactBeforeAlias(t *testing.T) {
	cat := &Catalog{Models: []Model{
		{ID: "openai.gpt-oss-120b-1:0", BaseID: "openai.gpt-oss-120b-1:0", Name: "gpt-oss-120b"},
		{ID: "acme.x-1:0", BaseID: "acme.x-1:0", Name: "X"},
		{ID: "other.x-v1:0", BaseID: "other.x-v1:0", Name: "X other"},
		{ID: "claude-haiku-5-5", BaseID: "anthropic.claude-haiku-5-5", CatalogID: "claude-haiku-5-5", Name: "Claude Haiku 5.5"},
	}}
	if m, ok := cat.Lookup("gpt-oss-120b"); !ok || m.BaseID != "openai.gpt-oss-120b-1:0" {
		t.Fatalf("gpt-oss-120b → %+v, %v", m, ok)
	}
	if _, ok := cat.Lookup("x"); ok {
		t.Fatal("ambiguous bare id must not resolve")
	}
	if m, ok := cat.Lookup("haiku"); !ok || m.ID != "claude-haiku-5-5" {
		t.Fatalf("label lookup → %+v, %v", m, ok)
	}
	if m, ok := cat.Lookup("claude-haiku-4-5"); ok {
		t.Fatalf("retired alias served as its replacement: %+v", m)
	}
}

// AWS documents moonshot.kimi-k2-thinking (bedrock-runtime) and
// moonshotai.kimi-k2-thinking (bedrock-mantle) as ONE model on one model
// card; the registry alias merges them. Same-named models without such a
// record stay separate and are told apart by their exact ids.
func TestDiscoverDocumentedAliasMerges(t *testing.T) {
	ctl := &fakeControl{models: []btypes.FoundationModelSummary{
		fm("moonshot.kimi-k2-thinking", "Moonshot AI", "Kimi K2 Thinking", textIn, textOut, true, onDemand),
		fm("moonshotai.kimi-k2.5", "Moonshot AI", "Kimi K2.5", textImgIn, textOut, true, onDemand),
		fm("acme.chat-v1:0", "Acme", "Chat", textIn, textOut, true, onDemand),
		fm("acmeai.chat-v1:0", "Acme", "Chat", textIn, textOut, true, onDemand),
	}}
	cat, err := Discover(context.Background(), testSession(acctA, region1), ctl,
		mantleOf("moonshotai.kimi-k2-thinking", "moonshotai.kimi-k2.5"))
	if err != nil {
		t.Fatal(err)
	}
	if len(cat.Models) != 4 {
		t.Fatalf("models = %d, want 4", len(cat.Models))
	}
	k, ok := cat.Find("moonshot.kimi-k2-thinking")
	if !ok || !k.OnEndpoint(EndpointMantle) || !k.OnEndpoint(EndpointRuntime) || k.Name != "Kimi K2 Thinking" {
		t.Fatalf("kimi k2 thinking = %+v", k)
	}
	if _, ok := cat.Find("moonshotai.kimi-k2-thinking"); ok {
		t.Fatal("the mantle alias must not also be a separate model")
	}
	if m, _ := cat.Find("moonshotai.kimi-k2.5"); !m.OnEndpoint(EndpointMantle) || !m.OnEndpoint(EndpointRuntime) {
		t.Fatalf("same-id k2.5 = %v", ids(m.Targets))
	}
	a, _ := cat.Find("acme.chat-v1:0")
	b, _ := cat.Find("acmeai.chat-v1:0")
	if a.Name != "Chat (acme.chat-v1:0)" || b.Name != "Chat (acmeai.chat-v1:0)" {
		t.Fatalf("same-named distinct models must be distinguishable: %q / %q", a.Name, b.Name)
	}
	if _, ok := cat.Lookup("Chat"); ok {
		t.Fatal("an ambiguous display name must not resolve")
	}
}

func TestDiscoverProgressAndPageSize(t *testing.T) {
	ctl := realisticControl()
	var mu sync.Mutex
	var steps []string
	cat, err := DiscoverWithProgress(context.Background(), testSession(acctA, region1), ctl, mantleOf("zai.glm-5-3"),
		func(step string, done, total int) {
			mu.Lock()
			defer mu.Unlock()
			if total != 3 || done != len(steps)+1 {
				t.Errorf("progress %s %d/%d after %v", step, done, total, steps)
			}
			steps = append(steps, step)
		})
	if err != nil || len(cat.Models) == 0 {
		t.Fatal(err)
	}
	sort.Strings(steps)
	if strings.Join(steps, ",") != "bedrock-mantle models,foundation models,inference profiles" {
		t.Fatalf("steps = %v", steps)
	}
	for _, n := range ctl.maxResults {
		if n != 1000 {
			t.Fatalf("ListInferenceProfiles MaxResults = %v, want 1000", ctl.maxResults)
		}
	}

	// Deterministic: the concurrent listings merge into the same catalog.
	again, _ := Discover(context.Background(), testSession(acctA, region1), realisticControl(), mantleOf("zai.glm-5-3"))
	if len(again.Models) != len(cat.Models) {
		t.Fatal("model count differs between runs")
	}
	for i := range cat.Models {
		if cat.Models[i].BaseID != again.Models[i].BaseID || strings.Join(ids(cat.Models[i].Targets), ",") != strings.Join(ids(again.Models[i].Targets), ",") {
			t.Fatalf("run differs at %d: %v vs %v", i, cat.Models[i].BaseID, again.Models[i].BaseID)
		}
	}
}

func TestDiscoverCancelled(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	blocked := func(ctx context.Context) ([]string, error) { <-ctx.Done(); return nil, ctx.Err() }
	if _, err := Discover(ctx, testSession(acctA, region1), realisticControl(), blocked); err == nil {
		t.Fatal("a cancelled discovery must fail")
	}
	// A foundation-model failure aborts the mantle listing instead of waiting on it.
	ctl := realisticControl()
	ctl.fmErr = errors.New("boom")
	if _, err := Discover(context.Background(), testSession(acctA, region1), ctl, blocked); err == nil || !strings.Contains(err.Error(), "boom") {
		t.Fatalf("err = %v", err)
	}
}
