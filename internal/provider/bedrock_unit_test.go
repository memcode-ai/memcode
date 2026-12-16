package provider

// Offline tests of Bedrock as a credential source: binding capture, source
// ordering, the bare "bedrock" shorthand, refusal of undiscovered and
// tool-unverified models, and refusal after an AWS account switch.
//
// bedrock.Manager's session opener is unexported, so these tests drive the
// REAL bedrock.Open over a loopback fake: static environment access keys and
// AWS_ENDPOINT_URL pointing every AWS client (STS, Service Quotas, the
// Bedrock control plane, the Price List) at an httptest server. Discovery is
// pre-seeded through the on-disk catalog cache (bedrock.SaveCatalog), which
// the manager loads when it opens. Nothing reaches AWS.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/memcode-ai/memcode/catalog"
	"github.com/memcode-ai/memcode/internal/bedrock"
	"github.com/memcode-ai/memcode/internal/statedir"
	"github.com/memcode-ai/memcode/internal/wire"
)

const (
	brAcctA  = "111111111111"
	brAcctB  = "222222222222"
	brRegion = "us-east-1"
)

func brARN(acct string) string { return "arn:aws:iam::" + acct + ":user/tester" }

// fakeAWS answers STS GetCallerIdentity with the current account and,
// optionally, Service Quotas and model-availability metadata. Every other
// request is recorded and refused.
type fakeAWS struct {
	mu         sync.Mutex
	account    string
	quotas     []map[string]any // nil = ListServiceQuotas refused
	avail      map[string]any   // nil = availability refused
	unexpected []string
	stsCalls   int
}

func (f *fakeAWS) setAccount(a string) { f.mu.Lock(); f.account = a; f.mu.Unlock() }

func (f *fakeAWS) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	f.mu.Lock()
	defer f.mu.Unlock()
	target := r.Header.Get("X-Amz-Target")
	switch {
	case r.Method == http.MethodPost && strings.Contains(string(body), "Action=GetCallerIdentity"):
		f.stsCalls++
		w.Header().Set("Content-Type", "text/xml")
		fmt.Fprintf(w, `<GetCallerIdentityResponse xmlns="https://sts.amazonaws.com/doc/2011-06-15/"><GetCallerIdentityResult><Arn>%s</Arn><UserId>AIDATEST</UserId><Account>%s</Account></GetCallerIdentityResult><ResponseMetadata><RequestId>sts-1</RequestId></ResponseMetadata></GetCallerIdentityResponse>`, brARN(f.account), f.account)
		return
	case target == "ServiceQuotasV20190624.ListServiceQuotas" && f.quotas != nil:
		w.Header().Set("Content-Type", "application/x-amz-json-1.1")
		_ = json.NewEncoder(w).Encode(map[string]any{"Quotas": f.quotas})
		return
	case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/foundation-model-availability/") && f.avail != nil:
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(f.avail)
		return
	}
	f.unexpected = append(f.unexpected, r.Method+" "+r.URL.Path+" "+target)
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("X-Amzn-Errortype", "AccessDeniedException")
	w.WriteHeader(http.StatusForbidden)
	_, _ = w.Write([]byte(`{"message":"offline test: unexpected request"}`))
}

func (f *fakeAWS) unexpectedCalls() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.unexpected...)
}

// brEnv isolates memcode state and points the AWS SDK at the fake.
func brEnv(t *testing.T, f *fakeAWS) {
	t.Helper()
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)
	home := t.TempDir()
	t.Setenv(statedir.EnvHome, home)
	for k, v := range map[string]string{
		"AWS_ACCESS_KEY_ID": "AKIDOFFLINETEST", "AWS_SECRET_ACCESS_KEY": "offline-secret", "AWS_SESSION_TOKEN": "",
		"AWS_PROFILE": "", "AWS_DEFAULT_PROFILE": "", "AWS_REGION": brRegion, "AWS_DEFAULT_REGION": "",
		"AWS_CONFIG_FILE": filepath.Join(home, "no-aws-config"), "AWS_SHARED_CREDENTIALS_FILE": filepath.Join(home, "no-aws-credentials"),
		"AWS_ENDPOINT_URL": srv.URL, "AWS_ENDPOINT_URL_STS": srv.URL, "AWS_IGNORE_CONFIGURED_ENDPOINT_URLS": "",
		"AWS_EC2_METADATA_DISABLED": "true", "AWS_WEB_IDENTITY_TOKEN_FILE": "", "AWS_ROLE_ARN": "",
		"AWS_CONTAINER_CREDENTIALS_FULL_URI": "", "AWS_CONTAINER_CREDENTIALS_RELATIVE_URI": "",
		bedrock.EnvBearerToken: "", bedrock.EnvUseBedrock: "", bedrock.EnvRouting: "",
		"AWS_MAX_ATTEMPTS": "1",
	} {
		t.Setenv(k, v)
	}
	bedrockManagers.Lock()
	bedrockManagers.m = nil
	bedrockManagers.Unlock()
	t.Cleanup(func() {
		bedrockManagers.Lock()
		bedrockManagers.m = nil
		bedrockManagers.Unlock()
	})
}

func brSession(acct string) *bedrock.Session {
	return &bedrock.Session{Region: brRegion, Identity: bedrock.Identity{Account: acct, ARN: brARN(acct)}}
}

func brTarget(id string, kind bedrock.TargetKind, scope string) bedrock.Target {
	return bedrock.Target{InvocationID: id, Kind: kind, Endpoint: bedrock.EndpointRuntime, Scope: scope}
}

// seedCatalog writes the discovery snapshot the manager loads for acct.
func seedCatalog(t *testing.T, acct string) {
	t.Helper()
	s := brSession(acct)
	cat := &bedrock.Catalog{Version: 1, Account: acct, Region: brRegion, Principal: s.CredentialID(), FetchedAt: time.Now().UTC(),
		Models: []bedrock.Model{
			{ID: "claude-opus-5-5", BaseID: "anthropic.claude-opus-5-5", CatalogID: "claude-opus-5-5", Name: "Claude Opus 5.5", Provider: "Anthropic",
				Inputs: []string{"TEXT", "IMAGE"}, Streaming: true, Targets: []bedrock.Target{
					brTarget("global.anthropic.claude-opus-5-5", bedrock.KindSystem, "global"),
					brTarget("us.anthropic.claude-opus-5-5", bedrock.KindSystem, "us"),
				}},
			{ID: "acme.chat-v1:0", BaseID: "acme.chat-v1:0", Name: "Acme Chat", Provider: "Acme", Streaming: true, OnDemand: true,
				Targets: []bedrock.Target{brTarget("acme.chat-v1:0", bedrock.KindFoundation, "region")}},
			{ID: "meta.llama3-8b-instruct-v1:0", BaseID: "meta.llama3-8b-instruct-v1:0", Name: "Llama 3 8B Instruct", Provider: "Meta", Streaming: true, OnDemand: true,
				Targets: []bedrock.Target{brTarget("meta.llama3-8b-instruct-v1:0", bedrock.KindFoundation, "region")}},
		}}
	if err := bedrock.SaveCatalog(s, cat); err != nil {
		t.Fatal(err)
	}
}

// seedVerified records a recent successful inference so the binding
// preflight needs no metadata call.
func seedVerified(t *testing.T, acct, id string) {
	t.Helper()
	s := brSession(acct)
	b := bedrock.LoadAccess(s)
	// Verification is per exact target: record it on the global profile the
	// default routing chooses for the seeded catalog.
	b.RecordSuccess(id, bedrock.RouteChoice{Target: bedrock.Target{InvocationID: "global.anthropic." + id}}, bedrock.Verified{})
	b.QuotasAt = time.Now().UTC()
	if err := bedrock.SaveAccess(s, b); err != nil {
		t.Fatal(err)
	}
}

// openSource builds and opens the manager for a named connection and returns
// its credential source (boot=false: no discovery or price fetch).
func openSource(t *testing.T, name string) (credSource, *bedrock.Manager) {
	t.Helper()
	mgr := BedrockManager(bedrock.Connection{Name: name, Region: brRegion})
	if _, err := mgr.Session(context.Background()); err != nil {
		t.Fatalf("open %s: %v", name, err)
	}
	cs := bedrockSource(mgr)
	t.Cleanup(func() { catalog.UnregisterDynamic(mgr.SourceName()) })
	return cs, mgr
}

func fakeSub(vendor, name string) credSource {
	ep := Endpoint{Name: name, BaseURL: "https://example.invalid", Key: "k"}
	return credSource{vendor: vendor, kind: sourceSub, ep: ep, c: &conn{ep: &ep}}
}

func fakeOwnKey(vendor string) credSource {
	ep := Endpoint{Name: vendor, BaseURL: "https://example.invalid", Key: "k"}
	return credSource{vendor: vendor, kind: sourceOwnKey, ep: ep, c: &conn{ep: &ep}}
}

func TestBedrockSourceBinding(t *testing.T) {
	f := &fakeAWS{account: brAcctA}
	brEnv(t, f)
	seedCatalog(t, brAcctA)
	seedVerified(t, brAcctA, "claude-opus-5-5")
	cs, mgr := openSource(t, "x")
	if mgr.Catalog() == nil || len(mgr.Catalog().Models) != 3 {
		t.Fatalf("seeded catalog not loaded: %+v", mgr.Catalog())
	}

	l := lazyWith(nil, []credSource{fakeOwnKey("anthropic"), cs, fakeSub("anthropic", "claude-sub")})

	// Ordering: subscriptions, then Bedrock, then exported keys.
	if got := l.ServingSources("opus"); strings.Join(got, ",") != "claude-sub,bedrock:x,ownkey:anthropic" {
		t.Fatalf("ServingSources(opus) = %v", got)
	}
	if got := l.ServingSources("acme.chat-v1:0"); strings.Join(got, ",") != "bedrock:x" {
		t.Fatalf("ServingSources(dynamic) = %v", got)
	}
	if got := l.ServingSources("sonnet"); strings.Contains(strings.Join(got, ","), "bedrock") {
		t.Fatalf("Bedrock listed for a model it did not discover: %v", got)
	}

	b, err := l.NewExecutionBinding("opus", "bedrock:x")
	if err != nil {
		t.Fatal(err)
	}
	want := wire.ExecutionBinding{ContextID: b.ContextID, Model: "opus", Provider: "anthropic", Source: "bedrock:x",
		Account: brAcctA, Credential: "aws:" + brAcctA + ":" + brARN(brAcctA),
		WireModel: "global.anthropic.claude-opus-5-5", Destination: "https://bedrock-runtime.us-east-1.amazonaws.com",
		Capabilities: b.Capabilities}
	if b != want {
		t.Fatalf("binding = %+v\nwant      %+v", b, want)
	}
	if m, _ := catalog.LookupModel("opus"); b.Capabilities.ContextWindow != m.Window {
		t.Errorf("catalog model keeps catalog capabilities: %+v", b.Capabilities)
	}

	// Bare "bedrock" resolves to the only connection.
	bare, err := l.NewExecutionBinding("opus", "bedrock")
	if err != nil || bare.Source != "bedrock:x" || bare.WireModel != b.WireModel {
		t.Fatalf("bare bedrock = %+v %v", bare, err)
	}

	// A model the connection did not discover errors; nothing falls back.
	if _, err := l.NewExecutionBinding("sonnet", "bedrock:x"); err == nil || !strings.Contains(err.Error(), "not served by credential source \"bedrock:x\"") {
		t.Fatalf("undiscovered model = %v", err)
	}

	// Unknown tool support: refused for agent binding, with the remedy.
	if _, err := l.NewExecutionBinding("acme.chat-v1:0", "bedrock:x"); err == nil || !strings.Contains(err.Error(), "/bedrock test") {
		t.Fatalf("tool-unverified dynamic model = %v", err)
	}
	if _, err := l.NewExecutionBinding("meta.llama3-8b-instruct-v1:0", "bedrock:x"); err == nil || !strings.Contains(err.Error(), "does not support tool use") {
		t.Fatalf("no-tools model = %v", err)
	}

	// An unnamed selection of a Bedrock-only model binds to Bedrock.
	if got := l.ServingSources("acme.chat-v1:0"); len(got) != 1 {
		t.Fatalf("got %v", got)
	}

	if u := f.unexpectedCalls(); len(u) != 0 {
		t.Fatalf("unexpected AWS calls: %v", u)
	}
}

func TestBedrockBareSourceAmbiguous(t *testing.T) {
	f := &fakeAWS{account: brAcctA}
	brEnv(t, f)
	seedCatalog(t, brAcctA)
	seedVerified(t, brAcctA, "claude-opus-5-5")
	csX, _ := openSource(t, "x")
	csY, _ := openSource(t, "y")
	l := lazyWith(nil, []credSource{csX, csY})
	if _, err := l.NewExecutionBinding("opus", "bedrock"); err == nil {
		t.Fatal("bare bedrock with two connections must not pick one")
	}
	if got := l.ServingSources("opus"); strings.Join(got, ",") != "bedrock:x,bedrock:y" {
		t.Fatalf("ServingSources = %v", got)
	}
	if b, err := l.NewExecutionBinding("opus", "bedrock:y"); err != nil || b.Source != "bedrock:y" {
		t.Fatalf("explicit y = %+v %v", b, err)
	}
	// A DefaultExecutionBinding takes the first ranked source.
	if b, err := l.DefaultExecutionBinding("opus"); err != nil || b.Source != "bedrock:x" {
		t.Fatalf("default = %+v %v", b, err)
	}
}

func TestBedrockAccountSwitchRefusesBinding(t *testing.T) {
	f := &fakeAWS{account: brAcctA}
	brEnv(t, f)
	seedCatalog(t, brAcctA)
	seedCatalog(t, brAcctB) // B discovers the same targets: only the identity differs
	seedVerified(t, brAcctA, "claude-opus-5-5")
	seedVerified(t, brAcctB, "claude-opus-5-5")
	cs, mgr := openSource(t, "x")
	l := lazyWith(nil, []credSource{cs})

	b, err := l.NewExecutionBinding("opus", "bedrock:x")
	if err != nil {
		t.Fatal(err)
	}
	r := wire.Request{Pin: "opus", Binding: &b, Messages: []wire.Message{{Role: "user", Blocks: []wire.Block{wire.TextBlock("hi")}}}}
	rr, c, _, err := l.routeBound(r)
	if err != nil {
		t.Fatalf("routeBound before switch: %v", err)
	}
	if rr.Pin != "global.anthropic.claude-opus-5-5" {
		t.Fatalf("routeBound Pin = %s", rr.Pin)
	}
	if err := c.guard(rr); err != nil {
		t.Fatalf("guard before switch: %v", err)
	}

	// An access key belongs to one principal for life, so an account switch
	// always arrives with different credentials (another profile, new keys).
	f.setAccount(brAcctB)
	t.Setenv("AWS_ACCESS_KEY_ID", "AKIDOFFLINETESTB")
	s, err := mgr.Reopen(context.Background())
	if err != nil || s.Identity.Account != brAcctB {
		t.Fatalf("reopen as B: %v", err)
	}
	if _, _, _, err := l.routeBound(r); err == nil {
		t.Fatal("routeBound accepted a binding after the AWS account changed")
	} else if !strings.Contains(err.Error(), "no longer matches") {
		t.Fatalf("routeBound refusal = %v", err)
	}
	if err := c.guard(rr); err == nil {
		t.Fatal("guard accepted a request after the AWS account changed")
	}
	if err := guardBedrock(mgr, rr); err == nil || !strings.Contains(err.Error(), "refused before sending") {
		t.Fatalf("guardBedrock = %v", err)
	}
	// A fresh binding captures the new account explicitly.
	mgr2 := BedrockManager(bedrock.Connection{Name: "x", Region: brRegion})
	if mgr2 != mgr {
		t.Fatal("same connection should reuse its manager")
	}
	nb, err := l.NewExecutionBinding("opus", "bedrock:x")
	if err != nil || nb.Account != brAcctB || nb.Credential == b.Credential {
		t.Fatalf("rebinding = %+v %v", nb, err)
	}
	if u := f.unexpectedCalls(); len(u) != 0 {
		t.Fatalf("unexpected AWS calls: %v", u)
	}
}

func TestBedrockPreflightZeroQuota(t *testing.T) {
	f := &fakeAWS{account: brAcctA,
		quotas: []map[string]any{
			{"QuotaName": "Global cross-region model inference tokens per minute for Anthropic Claude Opus 5.5", "QuotaCode": "L-G1", "Value": 0},
			{"QuotaName": "Cross-region model inference tokens per minute for Anthropic Claude Opus 5.5", "QuotaCode": "L-C1", "Value": 200000},
		},
		// Metadata is all clean — the real-world case: inference still 403s.
		avail: map[string]any{"agreementAvailability": map[string]any{"status": "AVAILABLE"}, "authorizationStatus": "AUTHORIZED",
			"entitlementAvailability": "AVAILABLE", "regionAvailability": "AVAILABLE", "modelId": "anthropic.claude-opus-5-5"},
	}
	brEnv(t, f)
	seedCatalog(t, brAcctA)
	cs, mgr := openSource(t, "x")
	l := lazyWith(nil, []credSource{cs})

	// Binding never runs the slow quota listing itself (1,000+ quotas); the
	// start-up pass / refresh loads them in the background. Load them here.
	mgr.CheckAllAccess(context.Background(), true)
	_, err := l.NewExecutionBinding("opus", "bedrock:x")
	if err == nil || !strings.Contains(err.Error(), "quota") || !strings.Contains(err.Error(), "is 0") {
		t.Fatalf("zero global quota must refuse the binding, got %v", err)
	}
	if a := mgr.Access("claude-opus-5-5"); a.State != bedrock.StateZeroQuota || a.Agreement != "AVAILABLE" {
		t.Fatalf("access = %+v", a)
	}
	if u := f.unexpectedCalls(); len(u) != 0 {
		t.Fatalf("unexpected AWS calls: %v", u)
	}

	// Geo routing has quota: binds (unverified, not refused) to the geo profile.
	geo := BedrockManager(bedrock.Connection{Name: "x", Region: brRegion, Routing: bedrock.RoutingGeo})
	if geo == mgr {
		t.Fatal("changed routing must replace the manager")
	}
	if _, err := geo.Session(context.Background()); err != nil {
		t.Fatal(err)
	}
	l2 := lazyWith(nil, []credSource{bedrockSource(geo)})
	b, err := l2.NewExecutionBinding("opus", "bedrock:x")
	if err != nil || b.WireModel != "us.anthropic.claude-opus-5-5" {
		t.Fatalf("geo binding = %+v %v", b, err)
	}
	if a := geo.Access("claude-opus-5-5"); a.State != bedrock.StateUnverified {
		t.Fatalf("clean metadata must stay unverified, got %s", a.State)
	}
}

func TestBedrockBackendLabels(t *testing.T) {
	if v, kind, ok := BackendSource("bedrock:dev"); !ok || kind != "bedrock" || v != bedrock.DynamicVendor {
		t.Fatalf("BackendSource = %s %s %v", v, kind, ok)
	}
	if got := BackendServingLabel("bedrock:dev"); got != "AWS Bedrock (dev)" {
		t.Fatalf("label = %q", got)
	}
	e := &ErrNoCredential{Model: "x", Attached: []SourceInfo{{Name: "bedrock:dev", Kind: "bedrock"}}}
	if !strings.Contains(e.Error(), "bedrock:dev") {
		t.Fatal(e.Error())
	}
}

// MEMCODE_USE_BEDROCK=1 is an explicit request: when Bedrock cannot sign in,
// an unbound selection fails closed instead of running on another provider.
// A Bedrock connection that is merely configured stays one ordinary source in
// the subscription-first order.
func TestExplicitBedrockFailsClosedOnAuthFailure(t *testing.T) {
	brEnv(t, &fakeAWS{account: brAcctA})
	t.Setenv("AWS_PROFILE", "no-such-profile")
	old := bedrockRequiredWait
	bedrockRequiredWait = 3 * time.Second
	t.Cleanup(func() { bedrockRequiredWait = old })

	broken := bedrock.Connection{Name: "no-such-profile", Profile: "no-such-profile", Region: brRegion}
	sub := fakeSub("anthropic", "claude-sub")

	// Merely configured (saved), broken, not requested: the subscription serves.
	mgr := BedrockManager(broken)
	mgr.Start(context.Background())
	l := lazyWith(nil, []credSource{bedrockSource(mgr), sub})
	if got, err := l.defaultSource("opus"); err != nil || got != "claude-sub" {
		t.Fatalf("configured-but-unrequested Bedrock changed normal resolution: %q %v", got, err)
	}

	// Explicitly requested via the environment, same failure: refuse.
	t.Setenv(bedrock.EnvUseBedrock, "1")
	env := broken
	env.Name, env.FromEnv = "envconn", true
	emgr := BedrockManager(env)
	emgr.Start(context.Background())
	l = lazyWith(nil, []credSource{bedrockSource(emgr), sub})
	_, err := l.defaultSource("opus")
	var req *ErrBedrockRequired
	if !errors.As(err, &req) {
		t.Fatalf("explicit Bedrock with failed auth must fail closed, got %v", err)
	}
	if _, err := l.DefaultExecutionBinding("opus"); !errors.As(err, &req) {
		t.Fatalf("default binding must refuse too: %v", err)
	}
	// Naming a source explicitly is still the user's choice.
	if _, err := l.NewExecutionBinding("opus", "claude-sub"); errors.As(err, &req) {
		t.Fatalf("an explicit source must not be blocked by the gate: %v", err)
	}
	if !req.NoRetry() {
		t.Fatal("refusal must not be retried")
	}
}
