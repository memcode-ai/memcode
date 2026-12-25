package catalog

import "testing"

func TestRegisterDynamicNeverShadowsShipped(t *testing.T) {
	const owner = "bedrock:test-shadow"
	t.Cleanup(func() { UnregisterDynamic(owner) })

	RegisterDynamic(owner, []CatalogModel{
		{ID: "claude-opus-5-6", Vendor: "bedrock", Name: "fake opus"},                       // shipped id
		{ID: "opus", Vendor: "bedrock", Name: "fake label"},                                 // shipped label
		{ID: "claude-opus-5", Vendor: "bedrock", Name: "fake alias"},                        // shipped alias
		{ID: "gpt-oss-120b", Vendor: "bedrock", Name: "fake gpt-oss"},                       // alias of claude-haiku-5-5
		{ID: "openai.gpt-oss-120b-1:0", Label: "gpt-oss-120b", Vendor: "bedrock"},           // label collides with that alias
		{ID: "zai.glm-5-3", Label: "sonnet", Vendor: "bedrock"},                             // label collides with a shipped label
		{ID: "", Vendor: "bedrock"},                                                         // no id
		{ID: "moonshot.kimi-k3-1", Vendor: "bedrock", Name: "Kimi K3.1", Group: "Moonshot"}, // fine
	})

	for _, name := range []string{"claude-opus-5-6", "opus", "claude-opus-5", "gpt-oss-120b", "sonnet"} {
		m, ok := LookupModel(name)
		if !ok || m.Dynamic {
			t.Errorf("%s resolved to dynamic entry %+v (shipped must win)", name, m)
		}
	}
	if m, _ := LookupModel("gpt-oss-120b"); m.ID != "claude-haiku-5-5" {
		t.Errorf("gpt-oss-120b alias now resolves to %s", m.ID)
	}
	if IsDynamic("openai.gpt-oss-120b-1:0") || IsDynamic("zai.glm-5-3") {
		t.Error("entries with colliding labels must be skipped entirely")
	}

	k, ok := LookupModel("moonshot.kimi-k3-1")
	if !ok || !k.Dynamic || !k.Pinnable || k.Label != "moonshot.kimi-k3-1" || k.Vendor != "bedrock" {
		t.Fatalf("dynamic kimi = %+v %v", k, ok)
	}
	if !IsDynamic("moonshot.kimi-k3-1") || ModelVendor("moonshot.kimi-k3-1") != "bedrock" {
		t.Fatal("IsDynamic / ModelVendor")
	}
	if IsDynamic("opus") {
		t.Fatal("shipped label reported dynamic")
	}
	if n := countID(CatalogModels(), "moonshot.kimi-k3-1"); n != 1 {
		t.Fatalf("CatalogModels lists kimi %d times", n)
	}
	if n := countID(CatalogModels(), "claude-opus-5-6"); n != 1 {
		t.Fatalf("CatalogModels lists claude-opus-5-6 %d times", n)
	}

	UnregisterDynamic(owner)
	if _, ok := LookupModel("moonshot.kimi-k3-1"); ok {
		t.Fatal("UnregisterDynamic left the model")
	}
	if countID(CatalogModels(), "moonshot.kimi-k3-1") != 0 {
		t.Fatal("CatalogModels still lists it")
	}
	if len(CatalogModels()) != len(modelCatalog.file.Models) {
		t.Fatal("CatalogModels should be exactly the shipped list with nothing registered")
	}
}

func TestRegisterDynamicOwners(t *testing.T) {
	a, b := "bedrock:test-a", "bedrock:test-b"
	t.Cleanup(func() { UnregisterDynamic(a); UnregisterDynamic(b) })

	RegisterDynamic(a, []CatalogModel{{ID: "acme.chat-v1:0", Vendor: "bedrock", Name: "Acme"}, {ID: "acme.old-v1:0", Vendor: "bedrock"}})
	// Another source registering the same id for the same vendor is fine (same model).
	RegisterDynamic(b, []CatalogModel{{ID: "acme.chat-v1:0", Vendor: "bedrock", Name: "Acme"}})
	if n := countID(CatalogModels(), "acme.chat-v1:0"); n != 1 {
		t.Fatalf("shared dynamic id listed %d times", n)
	}
	// A different vendor claiming an id another owner registered is skipped.
	RegisterDynamic(b, []CatalogModel{{ID: "acme.chat-v1:0", Vendor: "elsewhere"}})
	if m, _ := LookupModel("acme.chat-v1:0"); m.Vendor != "bedrock" {
		t.Fatalf("cross-vendor shadowing: %+v", m)
	}
	// Re-registering replaces the owner's set.
	RegisterDynamic(a, []CatalogModel{{ID: "acme.chat-v1:0", Vendor: "bedrock"}})
	if _, ok := LookupModel("acme.old-v1:0"); ok {
		t.Fatal("re-registration kept a dropped model")
	}
	UnregisterDynamic(a)
	UnregisterDynamic(b)
	if _, ok := LookupModel("acme.chat-v1:0"); ok {
		t.Fatal("still registered after both owners left")
	}
}

func TestLookupBedrockExact(t *testing.T) {
	for in, want := range map[string]string{
		"anthropic.claude-opus-5-6":   "claude-opus-5-6",
		"anthropic.claude-sonnet-5-6": "claude-sonnet-5-6",
		"anthropic.claude-haiku-5-5":  "claude-haiku-5-5",
		"openai.gpt-6.2-sol":          "gpt-6.2-sol",
	} {
		if m, ok := LookupBedrock(in); !ok || m.ID != want {
			t.Errorf("LookupBedrock(%q) = %q %v, want %q", in, m.ID, ok, want)
		}
	}
	for _, in := range []string{
		"anthropic.claude-opus-5",        // an alias of claude-opus-5-6, but a different model
		"anthropic.claude-opus-5-6-v1:0", // a revision suffix is not the catalog id
		"us.anthropic.claude-opus-5-6",   // a profile id, not a foundation model id
		"claude-opus-5-6",                // no vendor prefix
		"anthropic.opus",                 // a label
		"openai.gpt-oss-120b-1:0",        // gpt-oss-120b is a haiku ALIAS, never a Bedrock mapping
		"openai.gpt-oss-120b",
		"anthropic.gemini-4-carbon", // wrong vendor prefix
		"fireworks.accounts/fireworks/models/glm-5p3",
	} {
		if m, ok := LookupBedrock(in); ok {
			t.Errorf("LookupBedrock(%q) mapped to %s; only the exact model may map", in, m.ID)
		}
	}
}

func countID(ms []CatalogModel, id string) int {
	n := 0
	for _, m := range ms {
		if m.ID == id {
			n++
		}
	}
	return n
}

// A dynamic model registered without limits gets the explicit conservative
// assumption, never a shipped family rule's window ("kimi-k2" → 262000) or
// the global default.
func TestRegisterDynamicAssumesConservativeLimits(t *testing.T) {
	const owner = "bedrock:test-limits"
	t.Cleanup(func() { UnregisterDynamic(owner) })
	RegisterDynamic(owner, []CatalogModel{
		{ID: "moonshot.kimi-k2-thinking-x", Vendor: "bedrock"},
		{ID: "acme.big-v1:0", Vendor: "bedrock", Window: 300000, MaxOutput: 500000},
	})
	if w := ContextWindow("moonshot.kimi-k2-thinking-x"); w != DynamicAssumedWindow {
		t.Fatalf("dynamic window = %d, want the assumed %d (no family-rule leak)", w, DynamicAssumedWindow)
	}
	if o := MaxOutputTokens("moonshot.kimi-k2-thinking-x"); o != DynamicAssumedMaxOutput {
		t.Fatalf("dynamic max output = %d", o)
	}
	if m, _ := LookupModel("acme.big-v1:0"); m.Window != 300000 || m.MaxOutput != 300000 {
		t.Fatalf("given limits = %d/%d (max output clamps to the window)", m.Window, m.MaxOutput)
	}
}
