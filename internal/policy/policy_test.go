package policy

import (
	"path/filepath"
	"testing"
)

// The resolution chain, field by field: override -> session -> workspace ->
// user -> default.
func TestResolutionPrecedence(t *testing.T) {
	r := &Resolver{
		Session:   Set{},
		Workspace: Set{},
		User:      Set{},
	}

	// Nothing set anywhere: there is no reviewer model — never the session's
	// own model by inheritance, never a default. The user picks per plan.
	got := r.Resolve(PlanReview)
	if got.Model("model") != "" || got.Source("model") != ScopeDefault {
		t.Fatalf("unset review model = %q (%s), want none", got.Model("model"), got.Source("model"))
	}

	for _, tc := range []struct {
		name  string
		apply func()
		want  string
		src   Scope
	}{
		{"user", func() { r.User.Put(PlanReview, "model", "sonnet") }, "sonnet", ScopeUser},
		{"workspace beats user", func() { r.Workspace.Put(PlanReview, "model", "haiku") }, "haiku", ScopeWorkspace},
		{"session beats workspace", func() { r.Session.Put(PlanReview, "model", "luna") }, "luna", ScopeSession},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tc.apply()
			got := r.Resolve(PlanReview)
			if got.Model("model") != tc.want || got.Source("model") != tc.src {
				t.Fatalf("= %q (%s), want %q (%s)", got.Model("model"), got.Source("model"), tc.want, tc.src)
			}
		})
	}

	// An override beats every stored layer, for this call only.
	got = r.Resolve(PlanReview, Override(PlanReview, map[string]any{"model": "terra"}))
	if got.Model("model") != "terra" || got.Source("model") != ScopeOverride {
		t.Fatalf("override = %q (%s), want terra", got.Model("model"), got.Source("model"))
	}
	// ...and the very next Resolve, without it, is back to the stored value.
	if got := r.Resolve(PlanReview); got.Model("model") != "luna" {
		t.Fatalf("after an override the next resolve = %q, want luna — an override must not persist", got.Model("model"))
	}
}

// Fields resolve INDEPENDENTLY, so a user-level model and a workspace-level
// mode compose instead of one replacing the other wholesale.
func TestFieldsResolveIndependently(t *testing.T) {
	r := &Resolver{User: Set{}, Workspace: Set{}}
	r.User.Put(PlanReview, "model", "haiku")
	r.Workspace.Put(PlanReview, "mode", ModeAlways)

	got := r.Resolve(PlanReview)
	if got.Model("model") != "haiku" || got.Source("model") != ScopeUser {
		t.Errorf("model = %q (%s), want haiku from user", got.Model("model"), got.Source("model"))
	}
	if got.Enum("mode") != ModeAlways || got.Source("mode") != ScopeWorkspace {
		t.Errorf("mode = %q (%s), want always from workspace", got.Enum("mode"), got.Source("mode"))
	}
}

// Worker-model and fallback-chain policies are retired: workers serve the
// session's own binding and nothing falls back to another model, so those
// settings are refused rather than silently stored.
func TestRetiredModelPoliciesAreRefused(t *testing.T) {
	for _, tc := range []struct {
		target Target
		field  string
		raw    any
	}{
		{Target("agent.delegated"), "model", "sonnet"},
		{AgentExplore, "model", "haiku"},
		{PlanReview, "fallback_models", []string{"sonnet"}},
	} {
		if _, err := Validate(tc.target, tc.field, tc.raw); err == nil {
			t.Errorf("%s.%s should be refused", tc.target, tc.field)
		}
	}
}

// Defaults come from the schema when nothing is set.
func TestSchemaDefaults(t *testing.T) {
	r := &Resolver{}
	for _, tc := range []struct {
		target Target
		field  string
		want   string
	}{
		{PlanReview, "mode", ModeOffer},
		{PlanAdvisor, "mode", ModeOffer},
		{StartupModel, "strategy", "pinned"},
		{UITheme, "strategy", "fixed"},
		{SessionEffort, "default", "auto"},
	} {
		if got := r.Resolve(tc.target).Enum(tc.field); got != tc.want {
			t.Errorf("%s.%s = %q, want the default %q", tc.target, tc.field, got, tc.want)
		}
	}
	if n := r.Resolve(AgentExplore).Int("concurrency"); n != 6 {
		t.Errorf("explore concurrency = %d, want the default 6", n)
	}
}

// Modes are three-valued on purpose: a bool plus a nil model cannot express
// "never", "offer" and "always with X" independently.
func TestModeIsThreeValued(t *testing.T) {
	for _, target := range []Target{PlanReview, PlanAdvisor} {
		s, _ := Lookup(target)
		f, ok := s.Field("mode")
		if !ok {
			t.Fatalf("%s has no mode field", target)
		}
		if len(f.Enum) != 3 {
			t.Fatalf("%s.mode = %v, want off/offer/always", target, f.Enum)
		}
	}
}

// Bad values are refused at SET time, where the user can see the refusal.
func TestValidationRefusesBadValues(t *testing.T) {
	for _, tc := range []struct {
		name   string
		target Target
		field  string
		raw    any
	}{
		{"unknown model", PlanReview, "model", "model-nobody-added"},
		{"unpinnable model", PlanReview, "model", "minimax-m3"},
		{"empty model", PlanReview, "model", ""},
		{"bad enum", PlanReview, "mode", "sometimes"},
		{"bad strategy", StartupModel, "strategy", "vibes"},
		{"int out of range", AgentExplore, "concurrency", 999},
		{"unknown field", PlanReview, "colour", "red"},
		{"unknown target", Target("nope.nope"), "model", "sonnet"},
		{"bad model in list", StartupModel, "candidates", []string{"sonnet", "not-a-model"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := Validate(tc.target, tc.field, tc.raw); err == nil {
				t.Fatalf("%v should be refused", tc.raw)
			}
		})
	}
	// ...and good values normalise.
	if v, err := Validate(PlanReview, "model", "  SONNET "); err != nil || v != "sonnet" {
		t.Fatalf("normalisation = %v, %v; want sonnet", v, err)
	}
}

// Per-scope persistence: unset at one scope leaves the other alone.
func TestPersistenceIsPerScope(t *testing.T) {
	dir := t.TempDir()
	ws := filepath.Join(dir, "ws.json")
	user := filepath.Join(dir, "user.json")

	if err := SetField(ws, PlanReview, "model", "haiku"); err != nil {
		t.Fatal(err)
	}
	if err := SetField(user, PlanReview, "model", "sonnet"); err != nil {
		t.Fatal(err)
	}
	if err := UnsetTarget(ws, PlanReview); err != nil {
		t.Fatal(err)
	}
	if _, ok := Load(ws)[PlanReview]; ok {
		t.Error("workspace target should be gone")
	}
	if got, _ := Load(user).get(PlanReview, "model"); got != "sonnet" {
		t.Errorf("user scope = %v, want sonnet — unsetting one scope must not touch another", got)
	}
}

// A corrupt policy file is "no policy", never a failure to start.
func TestCorruptFileDegradesToEmpty(t *testing.T) {
	p := filepath.Join(t.TempDir(), "policy.json")
	if err := writeRaw(p, "{not json"); err != nil {
		t.Fatal(err)
	}
	if got := Load(p); len(got) != 0 {
		t.Fatalf("corrupt file = %v, want empty", got)
	}
}

// Every registered target must be resolvable and internally consistent — the
// schema IS the extension point, so a malformed one is a build-time-ish bug.
func TestEverySchemaIsWellFormed(t *testing.T) {
	r := &Resolver{}
	for _, target := range Targets() {
		s, _ := Lookup(target)
		if len(s.Fields) == 0 {
			t.Errorf("%s declares no fields", target)
		}
		for _, f := range s.Fields {
			if f.Doc == "" {
				t.Errorf("%s.%s has no doc — it is shown to the user and the model", target, f.Name)
			}
			if (f.Kind == KindEnum || f.Kind == KindStrategy) && f.Def != nil {
				if _, err := Validate(target, f.Name, f.Def); err != nil {
					t.Errorf("%s.%s default %v is invalid: %v", target, f.Name, f.Def, err)
				}
			}
		}
		r.Resolve(target) // must not panic
	}
}
