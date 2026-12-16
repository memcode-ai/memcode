package bedrock

import (
	"context"
	"errors"
	"testing"
	"time"

	btypes "github.com/aws/aws-sdk-go-v2/service/bedrock/types"
	sqtypes "github.com/aws/aws-sdk-go-v2/service/servicequotas/types"
)

var (
	rcGlobal = RouteChoice{Route: Route{EndpointRuntime, APIMessages}, Target: opusGlobal}
	rcGeo    = RouteChoice{Route: Route{EndpointRuntime, APIMessages}, Target: opusUS}
	rcRegion = RouteChoice{Route: Route{EndpointRuntime, APIMessages}, Target: opusRegion}
	rcMantle = RouteChoice{Route: Route{EndpointMantle, APIChat}, Target: tgt("zai.glm-5-3", KindMantle, EndpointMantle, "region")}
)

func bookWith(quotas ...sqtypes.ServiceQuota) *AccessBook {
	b := &AccessBook{Models: map[string]Access{}}
	if err := b.RefreshQuotas(context.Background(), &fakeQuotas{quotas: quotas}); err != nil {
		panic(err)
	}
	return b
}

func TestQuotaNameParsing(t *testing.T) {
	b := bookWith(
		quota("Global cross-region model inference tokens per minute for Anthropic Claude Opus 5.5", "L-G1", 0),
		quota("Cross-region model inference tokens per minute for Anthropic Claude Opus 5.5", "L-C1", 200000),
		quota("Cross-region model inference requests per minute for Anthropic Claude Opus 5.5", "L-C2", 50),
		quota("On-demand model inference tokens per minute for Anthropic Claude Opus 5.5", "L-O1", 400000),
		quota("Cross-region model inference tokens per minute for Moonshot AI Kimi K3.1", "L-K1", 0),
		quota("[bedrock-mantle endpoint] Input tokens per minute for GLM 5.3", "L-M1", 0),
		quota("On-demand model inference tokens per minute for Amazon Nova Pro", "L-N1", 1000),
		quota("Global cross-region model inference tokens per minute for Anthropic Claude Opus 5", "L-G2", 9999), // similar name, other model
		quota("Model units per provisioned model for Anthropic Claude Opus 5.5", "L-P1", 0),                      // not per minute
		quota("Global cross-region model inference tokens per day for Anthropic Claude Opus 5.5", "L-D1", 0),     // not per minute
	)
	if len(b.Quotas) != 8 || b.QuotasAt.IsZero() {
		t.Fatalf("RefreshQuotas kept %d quotas (want only per-minute ones)", len(b.Quotas))
	}

	opus := opusModel()
	q := b.QuotasFor(opus)
	want := map[string]float64{"global": 0, "geo": 50, "region": 400000}
	if len(q) != len(want) {
		t.Fatalf("opus quotas = %v, want %v", q, want)
	}
	for k, v := range want {
		if got, ok := q[k]; !ok || got != v {
			t.Errorf("opus %s = %v (%v), want %v", k, got, ok, v)
		}
	}

	kimi := Model{ID: "moonshot.kimi-k3-1", BaseID: "moonshot.kimi-k3-1", Provider: "Moonshot AI", Name: "Kimi K3.1"}
	if q := b.QuotasFor(kimi); len(q) != 1 || q["geo"] != 0 {
		t.Fatalf("kimi quotas = %v", q)
	}
	glm := Model{ID: "zai.glm-5-3", Provider: "Z.AI", Name: "GLM 5.3"} // matched by the short name
	if q := b.QuotasFor(glm); len(q) != 1 || q["mantle"] != 0 {
		t.Fatalf("glm quotas = %v", q)
	}
	if q := b.QuotasFor(Model{Provider: "Amazon", Name: "Nova Pro"}); q["region"] != 1000 || len(q) != 1 {
		t.Fatalf("nova quotas = %v", q)
	}
	old := Model{Provider: "Anthropic", Name: "Claude Opus 5"}
	if q := b.QuotasFor(old); len(q) != 1 || q["global"] != 9999 {
		t.Fatalf("Claude Opus 5 must only match its own quota: %v", q)
	}
	if q := b.QuotasFor(Model{Provider: "Anthropic", Name: "Claude Opus"}); len(q) != 0 {
		t.Fatalf("prefix name matched: %v", q)
	}

	// A failed refresh keeps the previous list.
	prev := len(b.Quotas)
	if err := b.RefreshQuotas(context.Background(), &fakeQuotas{err: errors.New("throttled")}); err == nil || len(b.Quotas) != prev {
		t.Fatalf("failed refresh replaced quotas (%d → %d)", prev, len(b.Quotas))
	}
}

func TestDeriveState(t *testing.T) {
	cases := []struct {
		name string
		a    Access
		sc   string
		want AccessState
	}{
		{"nothing checked", Access{}, "global", StateDiscovered},
		{"agreement not available", Access{Agreement: "NOT_AVAILABLE", Authorization: "AUTHORIZED"}, "global", StateAgreementRequired},
		{"agreement pending", Access{Agreement: "PENDING"}, "global", StateAgreementRequired},
		{"not authorized", Access{Agreement: "AVAILABLE", Authorization: "NOT_AUTHORIZED"}, "global", StateRestricted},
		{"entitlement", Access{Agreement: "AVAILABLE", Authorization: "AUTHORIZED", Entitlement: "NOT_AVAILABLE"}, "global", StateRestricted},
		{"region", Access{Agreement: "AVAILABLE", Authorization: "AUTHORIZED", RegionAvail: "NOT_AVAILABLE"}, "global", StateRestricted},
		{"clean metadata is NOT verified", Access{Agreement: "AVAILABLE", Authorization: "AUTHORIZED", Entitlement: "AVAILABLE", RegionAvail: "AVAILABLE"}, "global", StateUnverified},
		{"zero quota on route scope", Access{Agreement: "AVAILABLE", Authorization: "AUTHORIZED", Quotas: map[string]float64{"global": 0, "geo": 100}}, "global", StateZeroQuota},
		{"zero quota on another scope", Access{Agreement: "AVAILABLE", Authorization: "AUTHORIZED", Quotas: map[string]float64{"global": 0, "geo": 100}}, "geo", StateUnverified},
		{"verified", Access{Agreement: "AVAILABLE", Verified: Verified{At: time.Now(), Target: "T"}}, "global", StateVerified},
		{"verified on another target is not verified here", Access{Agreement: "AVAILABLE", Authorization: "AUTHORIZED", Verified: Verified{At: time.Now(), Target: "OTHER"}}, "global", StateUnverified},
		{"blocking failure after success stands", Access{Agreement: "AVAILABLE", State: StateRestricted, ErrorState: StateRestricted, ErrorTarget: "T", Verified: Verified{At: time.Now().Add(-time.Hour), Target: "T"}, LastErrorAt: time.Now()}, "global", StateRestricted},
		{"blocking failure on another target does not block this one", Access{Agreement: "AVAILABLE", Authorization: "AUTHORIZED", State: StateZeroQuota, ErrorState: StateZeroQuota, ErrorTarget: "OTHER", LastErrorAt: time.Now()}, "global", StateUnverified},
		{"zero quota with no scope (application profile) is unknown, not zero", Access{Agreement: "AVAILABLE", Authorization: "AUTHORIZED", Quotas: map[string]float64{"": 0}}, "", StateUnverified},
	}
	for _, c := range cases {
		if got := deriveState(c.a, c.sc, "T"); got != c.want {
			t.Errorf("%s: deriveState = %s, want %s", c.name, got, c.want)
		}
	}
	if !StateZeroQuota.Blocking() || StateUnverified.Blocking() || StateVerified.Blocking() {
		t.Error("Blocking")
	}
}

func TestAccessCheck(t *testing.T) {
	opus := opusModel(opusGlobal, opusUS)
	allClean := availability(btypes.AgreementStatusAvailable, btypes.AuthorizationStatusAuthorized)

	t.Run("agreement", func(t *testing.T) {
		b := bookWith()
		out := availability(btypes.AgreementStatusNotAvailable, btypes.AuthorizationStatusAuthorized)
		msg := "Agreement not accepted"
		out.AgreementAvailability.ErrorMessage = &msg
		a := b.Check(context.Background(), &fakeMeta{out: out}, opus, rcGlobal)
		if a.State != StateAgreementRequired || a.Detail != msg || b.Models[opus.ID].State != StateAgreementRequired {
			t.Fatalf("got %+v", a)
		}
	})
	t.Run("not authorized", func(t *testing.T) {
		a := bookWith().Check(context.Background(), &fakeMeta{out: availability(btypes.AgreementStatusAvailable, btypes.AuthorizationStatusNotAuthorized)}, opus, rcGlobal)
		if a.State != StateRestricted {
			t.Fatalf("got %s", a.State)
		}
	})
	t.Run("clean metadata is unverified", func(t *testing.T) {
		a := bookWith().Check(context.Background(), &fakeMeta{out: allClean}, opus, rcGlobal)
		if a.State != StateUnverified {
			t.Fatalf("clean metadata = %s, want available-unverified (never verified without inference)", a.State)
		}
	})
	t.Run("real-world: clean metadata, zero applied quota", func(t *testing.T) {
		b := bookWith(quota("Global cross-region model inference tokens per minute for Anthropic Claude Opus 5.5", "L-1", 0),
			quota("Cross-region model inference tokens per minute for Anthropic Claude Opus 5.5", "L-2", 100000))
		a := b.Check(context.Background(), &fakeMeta{out: allClean}, opus, rcGlobal)
		if a.State != StateZeroQuota {
			t.Fatalf("global route with 0 global quota = %s, want zero-quota", a.State)
		}
		if a := b.Check(context.Background(), &fakeMeta{out: allClean}, opus, rcGeo); a.State != StateUnverified {
			t.Fatalf("geo route with non-zero geo quota = %s", a.State)
		}
	})
	t.Run("metadata error is detail only", func(t *testing.T) {
		a := bookWith().Check(context.Background(), &fakeMeta{err: errors.New("denied")}, opus, rcGlobal)
		if a.State != StateDiscovered || a.Detail == "" {
			t.Fatalf("got %+v", a)
		}
	})
	t.Run("mantle route skips runtime metadata", func(t *testing.T) {
		meta := &fakeMeta{out: allClean}
		glm := Model{ID: "zai.glm-5-3", BaseID: "zai.glm-5-3", Name: "GLM 5.3", Provider: "Z.AI"}
		b := bookWith(quota("[bedrock-mantle endpoint] Input tokens per minute for GLM 5.3", "L-3", 0))
		if a := b.Check(context.Background(), meta, glm, rcMantle); a.State != StateZeroQuota || meta.calls != 0 {
			t.Fatalf("mantle: %s, meta calls %d", a.State, meta.calls)
		}
	})
	t.Run("success then check stays verified", func(t *testing.T) {
		b := bookWith()
		b.RecordSuccess(opus.ID, rcGlobal, Verified{Tools: Yes})
		if st := b.Models[opus.ID]; st.State != StateVerified || st.Verified.Target != opusGlobal.InvocationID || st.Verified.Route != "bedrock-runtime/messages" {
			t.Fatalf("after success: %+v", st)
		}
		if a := b.Check(context.Background(), &fakeMeta{out: allClean}, opus, rcGlobal); a.State != StateVerified {
			t.Fatalf("verified + clean metadata = %s", a.State)
		}
		// A later success without tool info keeps the established tools.
		b.RecordSuccess(opus.ID, rcGlobal, Verified{})
		if b.Models[opus.ID].Verified.Tools != Yes {
			t.Fatal("RecordSuccess dropped previously verified tools")
		}
		if a := b.Check(context.Background(), &fakeMeta{out: availability(btypes.AgreementStatusNotAvailable, "")}, opus, rcGlobal); a.State != StateAgreementRequired {
			t.Fatalf("verified but agreement now missing = %s", a.State)
		}
	})
	t.Run("failure records class state and request id", func(t *testing.T) {
		b := bookWith()
		b.RecordFailure(opus.ID, rcGlobal, &Error{Class: ErrAccessDenied, Code: "AccessDeniedException", Message: "denied", RequestID: "rid-1"})
		a := b.Models[opus.ID]
		if a.State != StateRestricted || a.RequestID != "rid-1" || a.LastErrorAt.IsZero() {
			t.Fatalf("after failure: %+v", a)
		}
		// Clean metadata does not clear a blocking inference failure...
		if a := b.Check(context.Background(), &fakeMeta{out: allClean}, opus, rcGlobal); a.State != StateRestricted {
			t.Fatalf("clean metadata cleared a blocking failure: %s", a.State)
		}
		// ...a real success does.
		time.Sleep(time.Millisecond)
		b.RecordSuccess(opus.ID, rcGlobal, Verified{})
		if a := b.Check(context.Background(), &fakeMeta{out: allClean}, opus, rcGlobal); a.State != StateVerified {
			t.Fatalf("success after failure = %s", a.State)
		}
		// Non-access classes leave the state alone.
		b.RecordFailure(opus.ID, rcGlobal, &Error{Class: ErrRateLimit})
		if b.Models[opus.ID].State != StateVerified {
			t.Fatal("rate limit changed the access state")
		}
	})
	// The real-world case: a zero quota on the global profile must not block
	// the geo profile or the in-Region target of the same model.
	t.Run("zero quota is per exact target", func(t *testing.T) {
		b := bookWith()
		b.Quotas = []Quota{
			{Name: "Global cross-region model inference tokens per minute for Anthropic Claude Opus 5.5", Value: 0},
			{Name: "Cross-region model inference tokens per minute for Anthropic Claude Opus 5.5", Value: 200000},
		}
		if a := b.Check(context.Background(), &fakeMeta{out: allClean}, opus, rcGlobal); a.State != StateZeroQuota {
			t.Fatalf("global = %s, want zero-quota", a.State)
		}
		if a := b.Check(context.Background(), &fakeMeta{out: allClean}, opus, rcGeo); a.State != StateUnverified {
			t.Fatalf("geo = %s, want available-unverified", a.State)
		}
		// An inference zero-quota failure on global likewise stays on global.
		b.RecordFailure(opus.ID, rcGlobal, &Error{Class: ErrZeroQuota})
		if a := b.For(opus, rcGeo); a.State.Blocking() {
			t.Fatalf("global inference failure blocked geo: %s", a.State)
		}
		if a := b.For(opus, rcGlobal); a.State != StateZeroQuota {
			t.Fatalf("global after failure = %s", a.State)
		}
		// A success on geo verifies geo only.
		b.RecordSuccess(opus.ID, rcGeo, Verified{})
		if b.For(opus, rcGeo).State != StateVerified || b.For(opus, rcGlobal).State == StateVerified {
			t.Fatalf("verification leaked across targets: geo=%s global=%s", b.For(opus, rcGeo).State, b.For(opus, rcGlobal).State)
		}
	})
}

func TestScopeOf(t *testing.T) {
	for rc, want := range map[RouteChoice]string{rcGlobal: "global", rcGeo: "geo", rcRegion: "region", rcMantle: "mantle"} {
		if got := scopeOf(rc); got != want {
			t.Errorf("scopeOf(%s) = %s, want %s", rc.Target.InvocationID, got, want)
		}
	}
}

// The default selector offers a model only when this account can use it:
// verified, or available per the free metadata check. Everything else —
// agreement required, restricted, zero quota, never checked — is hidden
// (and stays listed, with its state, by /bedrock models).
func TestSelectableOnlyEligibleModels(t *testing.T) {
	opus := opusModel(opusGlobal, opusUS)
	ctx := context.Background()
	clean := availability(btypes.AgreementStatusAvailable, btypes.AuthorizationStatusAuthorized)
	agree := availability(btypes.AgreementStatusNotAvailable, btypes.AuthorizationStatusAuthorized)
	restricted := availability(btypes.AgreementStatusAvailable, btypes.AuthorizationStatusNotAuthorized)
	zero := bookWith(quota("Global cross-region model inference tokens per minute for Anthropic Claude Opus 5.5", "L-1", 0))
	cases := []struct {
		name string
		book *AccessBook
		meta MetadataAPI
		want bool
	}{
		{"unchecked", bookWith(), nil, false},
		{"available (unverified)", bookWith(), &fakeMeta{out: clean}, true},
		{"agreement required", bookWith(), &fakeMeta{out: agree}, false},
		{"access restricted", bookWith(), &fakeMeta{out: restricted}, false},
		{"zero quota", zero, &fakeMeta{out: clean}, false},
	}
	for _, c := range cases {
		if c.meta != nil {
			c.book.Check(ctx, c.meta, opus, rcGlobal)
		}
		m := &Manager{conn: Connection{}, cat: &Catalog{Models: []Model{opus}}, access: c.book}
		if got := m.Selectable(opus.ID); got != c.want {
			t.Errorf("%s: Selectable = %v, want %v (state %s)", c.name, got, c.want, m.Access(opus.ID).State)
		}
	}
	// A real inference success makes it verified and therefore selectable.
	b := bookWith()
	b.Check(ctx, &fakeMeta{out: clean}, opus, rcGlobal)
	b.RecordSuccess(opus.ID, rcGlobal, Verified{Tools: Yes})
	if m := (&Manager{cat: &Catalog{Models: []Model{opus}}, access: b}); !m.Selectable(opus.ID) {
		t.Error("verified model must be selectable")
	}
}
