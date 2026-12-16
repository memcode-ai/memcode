package bedrock

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"
)

func TestActiveFromEnvironment(t *testing.T) {
	isolate(t)
	if conns, err := Active(); err != nil || len(conns) != 0 {
		t.Fatalf("no config: %v %v", conns, err)
	}

	t.Setenv(EnvUseBedrock, "1")
	t.Setenv("AWS_PROFILE", "dev")
	t.Setenv("AWS_REGION", "eu-west-1")
	conns, err := Active()
	if err != nil || len(conns) != 1 {
		t.Fatalf("env connection: %v %v", conns, err)
	}
	c := conns[0]
	if c.Name != "dev" || c.Profile != "dev" || c.Region != "eu-west-1" || !c.FromEnv || c.SourceName() != "bedrock:dev" || c.EffectiveRouting() != RoutingGlobal {
		t.Fatalf("env connection = %+v", c)
	}
	if _, err := os.Stat(connectionsPath()); !os.IsNotExist(err) {
		t.Fatal("env connection must be process-only (connections.json written)")
	}

	// AWS_DEFAULT_REGION fallback, and "default" when no profile is named.
	t.Setenv("AWS_PROFILE", "")
	t.Setenv("AWS_REGION", "")
	t.Setenv("AWS_DEFAULT_REGION", "ap-southeast-2")
	conns, _ = Active()
	if len(conns) != 1 || conns[0].Name != "default" || conns[0].Profile != "" || conns[0].Region != "ap-southeast-2" || conns[0].ProfileLabel() != "(default chain)" {
		t.Fatalf("default-chain env connection = %+v", conns)
	}
}

func TestActiveEnvReplacesPersistedForProcess(t *testing.T) {
	isolate(t)
	pins := map[string]string{"claude-opus-5-5": "us.anthropic.claude-opus-5-5"}
	if err := Upsert(Connection{Name: "dev", Profile: "dev", Region: "us-east-1", Routing: RoutingGeo, Targets: pins}); err != nil {
		t.Fatal(err)
	}
	if err := Upsert(Connection{Name: "prod", Profile: "prod", Region: "us-west-2"}); err != nil {
		t.Fatal(err)
	}
	before, _ := os.ReadFile(connectionsPath())

	t.Setenv(EnvUseBedrock, "1")
	t.Setenv("AWS_PROFILE", "dev")
	t.Setenv("AWS_REGION", "eu-central-1")
	conns, err := Active()
	if err != nil || len(conns) != 2 {
		t.Fatalf("Active = %v %v", conns, err)
	}
	var dev Connection
	for _, c := range conns {
		if c.Name == "dev" {
			dev = c
		}
	}
	if !dev.FromEnv || dev.Region != "eu-central-1" || dev.Routing != RoutingGeo || dev.Targets["claude-opus-5-5"] == "" {
		t.Fatalf("env dev should replace persisted dev (keeping routing/pins): %+v", dev)
	}
	after, _ := os.ReadFile(connectionsPath())
	if !bytes.Equal(before, after) {
		t.Fatal("Active rewrote connections.json")
	}
	persisted, _ := LoadPersisted()
	for _, c := range persisted {
		if c.Name == "dev" && c.Region != "us-east-1" {
			t.Fatalf("persisted dev changed: %+v", c)
		}
	}

	// Env with no region inherits the persisted region.
	t.Setenv("AWS_REGION", "")
	conns, _ = Active()
	for _, c := range conns {
		if c.Name == "dev" && c.Region != "us-east-1" {
			t.Fatalf("region fill-in: %+v", c)
		}
	}

	// Routing override applies to every connection; invalid values are rejected.
	t.Setenv(EnvRouting, "in-region")
	conns, err = Active()
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range conns {
		if c.Routing != RoutingInRegion {
			t.Fatalf("routing override not applied to %s: %s", c.Name, c.Routing)
		}
	}
	t.Setenv(EnvRouting, "sideways")
	if _, err := Active(); err == nil {
		t.Fatal("invalid MEMCODE_BEDROCK_ROUTING accepted")
	}
	t.Setenv(EnvRouting, "")

	// MEMCODE_USE_BEDROCK=0 detaches everything, persisted included.
	for _, off := range []string{"0", "false", "off"} {
		t.Setenv(EnvUseBedrock, off)
		if conns, err := Active(); err != nil || len(conns) != 0 {
			t.Fatalf("%s=%s: %v %v", EnvUseBedrock, off, conns, err)
		}
	}
	// Unset: persisted only, no env connection.
	t.Setenv(EnvUseBedrock, "")
	conns, _ = Active()
	for _, c := range conns {
		if c.FromEnv {
			t.Fatal("env connection without MEMCODE_USE_BEDROCK=1")
		}
	}
	if len(conns) != 2 {
		t.Fatalf("persisted = %v", conns)
	}
}

func TestUpsertRemoveRoundTrip(t *testing.T) {
	isolate(t)
	if err := Upsert(Connection{Name: "b", Profile: "p", Region: "us-east-1"}); err != nil {
		t.Fatal(err)
	}
	if err := Upsert(Connection{Name: "a", Region: "us-west-2", Routing: RoutingApplication,
		Targets: map[string]string{"x": "arn:aws:bedrock:us-west-2:1:application-inference-profile/z"}}); err != nil {
		t.Fatal(err)
	}
	if err := Upsert(Connection{Name: "b", Profile: "p2", Region: "eu-west-1"}); err != nil {
		t.Fatal(err)
	}
	got, err := LoadPersisted()
	if err != nil || len(got) != 2 || got[0].Name != "a" || got[1].Profile != "p2" || got[0].Targets["x"] == "" || got[0].Routing != RoutingApplication {
		t.Fatalf("after upserts: %+v %v", got, err)
	}
	if info, err := os.Stat(connectionsPath()); err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("connections.json perms: %v %v", info, err)
	}
	if ok, err := Remove("b"); !ok || err != nil {
		t.Fatalf("Remove b: %v %v", ok, err)
	}
	if ok, err := Remove("b"); ok || err != nil {
		t.Fatalf("Remove missing: %v %v", ok, err)
	}
	got, _ = LoadPersisted()
	if len(got) != 1 || got[0].Name != "a" {
		t.Fatalf("after remove: %+v", got)
	}
	for _, bad := range []string{"", "has space", "a/b", "ü"} {
		if err := Upsert(Connection{Name: bad}); err == nil {
			t.Errorf("invalid name %q accepted", bad)
		}
	}
	if err := Upsert(Connection{Name: "dev@us-east-1.x_y-z"}); err != nil {
		t.Errorf("valid name rejected: %v", err)
	}
}

func TestDefaultName(t *testing.T) {
	taken := []Connection{{Name: "dev", Profile: "dev", Region: "us-east-1"}}
	if got := DefaultName("dev", "us-east-1", taken); got != "dev" {
		t.Errorf("same profile+region reuses the name: %s", got)
	}
	if got := DefaultName("dev", "eu-west-1", taken); got != "dev@eu-west-1" {
		t.Errorf("collision = %s, want dev@eu-west-1", got)
	}
	taken2 := []Connection{{Name: "dev", Profile: "dev", Region: "us-east-1"}, {Name: "dev@eu-west-1", Profile: "other", Region: "eu-west-1"}}
	if got := DefaultName("dev", "eu-west-1", taken2); got == "dev" || got == "dev@eu-west-1" {
		t.Fatalf("DefaultName returned a taken name %q", got)
	}
	if got := DefaultName("", "us-east-1", nil); got != "default" {
		t.Errorf("empty profile = %s", got)
	}
	if got := DefaultName("", "eu-west-1", []Connection{{Name: "default", Region: "us-east-1"}}); got != "default@eu-west-1" {
		t.Errorf("default collision = %s", got)
	}
}

func TestCorruptConnectionsIsError(t *testing.T) {
	isolate(t)
	if err := os.MkdirAll(Dir(), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(Dir(), "connections.json"), []byte("{not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadPersisted(); err == nil {
		t.Fatal("corrupt connections.json must be an error")
	}
	if _, err := Active(); err == nil {
		t.Fatal("Active must surface the corrupt file")
	}
	if err := Upsert(Connection{Name: "x"}); err == nil {
		t.Fatal("Upsert over a corrupt file must not silently replace it")
	}
	// MEMCODE_USE_BEDROCK=0 needs no file at all.
	t.Setenv(EnvUseBedrock, "0")
	if _, err := Active(); err != nil {
		t.Fatalf("detached: %v", err)
	}
}

func TestSourceNames(t *testing.T) {
	if !IsSource("bedrock:dev") || IsSource("claude-sub") || ConnectionName("bedrock:dev@us-east-1") != "dev@us-east-1" {
		t.Fatal("source name helpers")
	}
}

func TestSetLimitPersists(t *testing.T) {
	isolate(t)
	if err := SetLimit("nope", "acme.chat-v1:0", Limit{Window: 65536}); err == nil {
		t.Fatal("unknown connection accepted")
	}
	if err := Upsert(Connection{Name: "dev", Profile: "dev", Region: "us-east-1"}); err != nil {
		t.Fatal(err)
	}
	for _, bad := range []Limit{{Window: -1}, {Window: 1000, MaxOutput: 2000}} {
		if err := SetLimit("dev", "acme.chat-v1:0", bad); err == nil {
			t.Fatalf("invalid limit %+v accepted", bad)
		}
	}
	if err := SetLimit("dev", "", Limit{Window: 1}); err == nil {
		t.Fatal("empty model id accepted")
	}
	if err := SetLimit("dev", "acme.chat-v1:0", Limit{Window: 65536, MaxOutput: 8192}); err != nil {
		t.Fatal(err)
	}
	conns, _ := LoadPersisted()
	if got := conns[0].Limits["acme.chat-v1:0"]; got != (Limit{Window: 65536, MaxOutput: 8192}) {
		t.Fatalf("persisted limit = %+v", got)
	}
	l := LimitsFor(Model{ID: "acme.chat-v1:0", BaseID: "acme.chat-v1:0"}, Capability{}, conns[0])
	if l.Window != 65536 || l.MaxOutput != 8192 || l.Source != LimitOverride || l.Assumed() {
		t.Fatalf("LimitsFor with override = %+v", l)
	}

	// The environment-described connection of the same name keeps the overrides.
	t.Setenv(EnvUseBedrock, "1")
	t.Setenv("AWS_PROFILE", "dev")
	t.Setenv("AWS_REGION", "us-east-1")
	act, err := Active()
	if err != nil || len(act) != 1 || act[0].Limits["acme.chat-v1:0"].Window != 65536 {
		t.Fatalf("Active lost limits: %+v %v", act, err)
	}

	// A zero Limit clears the override.
	if err := SetLimit("dev", "acme.chat-v1:0", Limit{}); err != nil {
		t.Fatal(err)
	}
	conns, _ = LoadPersisted()
	if conns[0].Limits != nil {
		t.Fatalf("cleared limits = %+v", conns[0].Limits)
	}
}
