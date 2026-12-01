package llm

// policy_test.go — the selection + recovery behaviors BEYOND ladder parity:
// capability pre-checks (vision/document/overflow absorbs, now client-side and
// visible), the $0 fundability rule, the catalog fallback walk with the
// emitted-output guard, the delegate-doctrine append, and the
// backend-uniformity contract (hosted policy vs endpoint pass-through).

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/memcode-ai/memcode/catalog"
	"github.com/memcode-ai/memcode/internal/provider"
	"github.com/memcode-ai/memcode/internal/wire"
	"google.golang.org/genai"
)

// scriptedProv is a ModelProvider+Streamer+Endpointer fake: records requested
// models, fails per script, optionally reports an endpoint.
type scriptedProv struct {
	requested []string
	failures  map[string]error // label → error to return
	failOnce  map[string]error // label → error returned on the FIRST call only
	onEP      *provider.Endpoint
	streamed  string // text to emit via handler before failing (emitted-guard tests)
}

func (p *scriptedProv) Complete(_ context.Context, r wire.Request) (wire.Response, error) {
	p.requested = append(p.requested, r.Pin)
	if err := p.failures[r.Pin]; err != nil {
		return wire.Response{}, err
	}
	if err := p.failOnce[r.Pin]; err != nil {
		delete(p.failOnce, r.Pin)
		return wire.Response{}, err
	}
	return wire.Response{StopReason: "end_turn", Model: r.Pin,
		Blocks: []wire.Block{wire.TextBlock("ok")}, InputTokens: 1, OutputTokens: 1}, nil
}

func (p *scriptedProv) Stream(ctx context.Context, r wire.Request, h wire.StreamHandler) (wire.Response, error) {
	if p.streamed != "" && h.Text != nil {
		h.Text(p.streamed)
	}
	return p.Complete(ctx, r)
}

func (p *scriptedProv) Endpoint() (provider.Endpoint, bool) {
	if p.onEP != nil {
		return *p.onEP, true
	}
	return provider.Endpoint{}, false
}

// hostedRunner builds a Runner over a hosted scripted provider with a fixed
// control-plane snapshot (no network).
// hostedRunner builds a Runner over a hosted scripted provider with a fixed
// control-plane snapshot (no network) and a PIN. Production's pin resolver
// always yields one — session override, workspace, user, or the default_model
// seed — so an unpinned Runner is not a state the product can reach, and
// selection deliberately refuses rather than inventing a model.
func hostedRunner(p *scriptedProv, info provider.ModelsInfo) *Runner {
	return pinnedRunner(p, info, "sonnet")
}

func pinnedRunner(p *scriptedProv, info provider.ModelsInfo, pin string) *Runner {
	r := NewRunner(p)
	r.sel.fetch = func(context.Context) (provider.ModelsInfo, error) { return info, nil }
	r.SetPin(pin)
	return r
}

func userReq(text string) wire.Request {
	return wire.Request{Messages: []wire.Message{{Role: "user", Blocks: []wire.Block{wire.TextBlock(text)}}}}
}

func TestPinServesEveryRealPurposeAndUtilityRidesTheVendorsSmallModel(t *testing.T) {
	p := &scriptedProv{}
	r := pinnedRunner(p, prodInfo(nil), "opus")

	// Real work (including context compaction checkpoints) rides the pin so
	// multi-hour autonomous sessions never lose task knowledge on a small model.
	for _, purpose := range []Purpose{MainLoop, Synth, Reflect, Compact, Explore, Agent, Learn, Predict} {
		if _, err := r.Complete(context.Background(), purpose, userReq("hi")); err != nil {
			t.Fatalf("%s: %v", purpose, err)
		}
	}
	// Lightweight plumbing (classifiers + instruction shrinkwrap) runs on the
	// pinned vendor's small model (opus is Anthropic, so haiku).
	for _, purpose := range []Purpose{Classify, Shrinkwrap} {
		if _, err := r.Complete(context.Background(), purpose, userReq("hi")); err != nil {
			t.Fatalf("%s: %v", purpose, err)
		}
	}

	for i := 0; i < 8; i++ {
		if p.requested[i] != "opus" {
			t.Errorf("real-work call %d requested %q, want the pin (opus); all: %v", i, p.requested[i], p.requested)
		}
	}
	for i := 8; i < 10; i++ {
		if p.requested[i] != "haiku" {
			t.Errorf("utility call %d requested %q, want the vendor's small model (haiku); all: %v", i, p.requested[i], p.requested)
		}
	}
}

// Helper calls stay with the vendor of the model the user set. On that vendor's
// attached subscription they ride the subscription (subOnly); otherwise they run
// hosted on the vendor's small model; a pin with no known vendor falls back to
// the catalog utility_model. A Gemini pin must never send helpers to Anthropic
// or Fireworks, even when a Claude subscription is attached.
func TestHelperCallsStayWithThePinnedVendor(t *testing.T) {
	sub := prodInfo(nil)
	sub.SubVendors = map[string]bool{"anthropic": true}
	for _, tc := range []struct {
		name    string
		pin     string
		info    provider.ModelsInfo
		want    string
		subOnly bool
	}{
		{"claude sub, claude pin", "opus", sub, "haiku", true},
		{"claude sub, gemini pin", "gemini-pro", sub, "gemini-flash", false},
		{"no sub, claude pin", "opus", prodInfo(nil), "haiku", false},
		{"gemini pin", "gemini-pro", prodInfo(nil), "gemini-flash", false},
		{"openai pin", "sol", prodInfo(nil), "luna", false},
		{"fireworks pin", "glm-5p3", prodInfo(nil), "glm-5p3-flash", false},
		{"grok pin", "grok-4.7", prodInfo(nil), "grok-4.7", false},
		{"unknown vendor", "not-a-catalog-model", prodInfo(nil), catalog.UtilityModel(), false},
	} {
		res := resolveHosted(wire.Intent{Purpose: "classify", Pin: tc.pin}, userReq("hi"), tc.info)
		if res.err != nil || res.label != tc.want || res.subOnly != tc.subOnly {
			t.Errorf("%s: got %q subOnly=%v (%v), want %q subOnly=%v", tc.name, res.label, res.subOnly, res.err, tc.want, tc.subOnly)
		}
	}
}

// An unpinned Runner refuses rather than falling back to default_model.
// default_model seeds the PIN, once, in the resolver — it is not a runtime
// default, or it would quietly become the new Automatic.
func TestUnpinnedSelectionRefusesAndNeverDefaults(t *testing.T) {
	p := &scriptedProv{}
	r := NewRunner(p)
	r.sel.fetch = func(context.Context) (provider.ModelsInfo, error) { return prodInfo(nil), nil }

	_, err := r.Complete(context.Background(), MainLoop, userReq("hi"))
	if err == nil || !strings.Contains(err.Error(), "no model selected") {
		t.Fatalf("want the no-model refusal, got %v", err)
	}
	if len(p.requested) != 0 {
		t.Fatalf("nothing may be requested without a pin, got %v", p.requested)
	}
}

// Capability gaps FAIL the turn. They used to absorb onto a capable model,
// which was Automatic routing wearing a different hat: a pasted screenshot
// silently moved the turn onto a model the user never chose.
func TestCapabilityGapsRefuseInsteadOfSwitchingModels(t *testing.T) {
	image := func() wire.Request {
		req := userReq("see")
		req.Messages[0].Blocks = append(req.Messages[0].Blocks, wire.ImageBlock("image/png", []byte{1}))
		return req
	}
	doc := func() wire.Request {
		req := userReq("read")
		req.Messages[0].Blocks = append(req.Messages[0].Blocks, wire.DocumentBlock("application/pdf", []byte{1}))
		return req
	}

	cases := []struct {
		name string
		pin  string
		req  wire.Request
		want string
	}{
		{"image on a vision-less pin", "glm-5p2", image(), "images"},
		{"pdf on a pin without native PDF", "glm-5p2", doc(), "PDFs"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p := &scriptedProv{}
			r := pinnedRunner(p, prodInfo(nil), tc.pin)
			_, err := r.Complete(context.Background(), MainLoop, tc.req)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("want a refusal mentioning %q, got %v", tc.want, err)
			}
			if !strings.Contains(err.Error(), "/model") {
				t.Errorf("the refusal must name the fix (/model): %v", err)
			}
			if len(p.requested) != 0 {
				t.Fatalf("a refused turn must reach no provider, got %v", p.requested)
			}
		})
	}

	// A capable pin serves the same turns untouched.
	p := &scriptedProv{}
	r := pinnedRunner(p, prodInfo(nil), "opus")
	if _, err := r.Complete(context.Background(), MainLoop, image()); err != nil {
		t.Fatalf("a vision-capable pin must serve an image turn: %v", err)
	}
	if p.requested[0] != "opus" {
		t.Fatalf("requested %q, want the pin untouched", p.requested[0])
	}
}

// A turn past the pin's window refuses too — never a silent hop to a bigger
// model. The refusal carries the overflow sentinel, so the agent loop compacts
// and retries on its own instead of telling the user to run /compact.
func TestContextOverflowRefuses(t *testing.T) {
	info := prodInfo(nil)
	for i := range info.Models {
		if info.Models[i].Label == "sonnet" {
			info.Models[i].Window = 100
		}
	}
	p := &scriptedProv{}
	r := pinnedRunner(p, info, "sonnet")
	_, err := r.Complete(context.Background(), MainLoop, userReq(strings.Repeat("word ", 2000)))
	if err == nil || !strings.Contains(err.Error(), "window") {
		t.Fatalf("want an overflow refusal, got %v", err)
	}
	if !errors.Is(err, wire.ErrContextOverflow) {
		t.Errorf("the refusal must be compactable (wire.ErrContextOverflow), got: %v", err)
	}
	if len(p.requested) != 0 {
		t.Fatalf("a refused turn must reach no provider, got %v", p.requested)
	}
}

// TestZeroCreditsSteersAutomaticOffUnkeyedLanes is DELETED. It asserted that an
// AUTOMATIC selection on an unfunded vendor was remapped to a keyed one. There
// is no automatic selection left to remap, and a pin was already exempt from
// that coercion by design — an explicit choice gets the gateway's clean 402
// naming the vendor, never a silent switch. That is now the only behavior.

// A pinned model is retried on an infrastructure failure, never swapped: a
// one-off 500 is rescued by the SAME model, and a model that keeps failing
// surfaces its error after the retries instead of moving to its old fallback.
func TestPinnedModelRetriesTheSameModelNeverSwitches(t *testing.T) {
	p := &scriptedProv{failOnce: map[string]error{"glm-5p2": errors.New("lane http 500: boom")}}
	r := pinnedRunner(p, prodInfo(nil), "glm-5p2")
	resp, err := r.Complete(context.Background(), MainLoop, userReq("hi"))
	if err != nil {
		t.Fatalf("a retry of the same model must rescue a one-off failure: %v", err)
	}
	if len(p.requested) != 2 || p.requested[0] != "glm-5p2" || p.requested[1] != "glm-5p2" {
		t.Fatalf("calls = %v, want [glm-5p2 glm-5p2]", p.requested)
	}
	if resp.FallbackReason != "" || resp.RequestedModel != "glm-5p2" {
		t.Fatalf("reason=%q requested=%q, want no fallback on the pinned model", resp.FallbackReason, resp.RequestedModel)
	}

	p2 := &scriptedProv{failures: map[string]error{"glm-5p2": errors.New("lane http 503: unavailable")}}
	r2 := pinnedRunner(p2, prodInfo(nil), "glm-5p2")
	if _, err := r2.Complete(context.Background(), MainLoop, userReq("hi")); err == nil {
		t.Fatal("a model that keeps failing must surface its error")
	}
	want := 1 + len(sameModelRetryDelays)
	if len(p2.requested) != want {
		t.Fatalf("calls = %v, want %d attempts", p2.requested, want)
	}
	for _, m := range p2.requested {
		if m != "glm-5p2" {
			t.Fatalf("calls = %v: the pinned model must never be swapped", p2.requested)
		}
	}
}

// subLaner is a scriptedProv with a Claude subscription lane attached.
type subLaner struct{ *scriptedProv }

func (subLaner) Lanes() []provider.LaneInfo {
	return []provider.LaneInfo{{Vendor: "anthropic", Name: "claude-sub", Kind: "sub"}}
}
func (subLaner) GatewayPresent() bool { return true }

// Plumbing kept on the subscription stays there when it fails: haiku's
// declared fallback (luna, another vendor via the gateway) is the leak the
// subscription routing exists to stop.
func TestSubscriptionUtilityNeverWalksOffTheSubscription(t *testing.T) {
	p := &scriptedProv{failures: map[string]error{"haiku": errors.New("anthropic http 500: boom")}}
	r := NewRunner(subLaner{p})
	r.sel.fetch = func(context.Context) (provider.ModelsInfo, error) { return prodInfo(nil), nil }
	r.SetPin("opus")

	if _, err := r.Complete(context.Background(), Classify, userReq("hi")); err == nil {
		t.Fatal("the subscription failure must surface")
	}
	for _, m := range p.requested {
		if m != "haiku" {
			t.Fatalf("calls = %v, want haiku only: the subscription plumbing never leaves it", p.requested)
		}
	}
}

func TestFallbackNeverTouchesTerminalErrors(t *testing.T) {
	for _, sentinel := range []error{wire.ErrInsufficientCredit, wire.ErrByokKeyFailed,
		wire.ErrContextOverflow, wire.ErrStreamIncomplete, wire.ErrUnauthorized} {
		p := &scriptedProv{failures: map[string]error{"glm-5p2": sentinel}}
		r := pinnedRunner(p, prodInfo(nil), "glm-5p2")
		_, err := r.Complete(context.Background(), MainLoop, userReq("hi"))
		if !errors.Is(err, sentinel) {
			t.Errorf("%v: err = %v, want the sentinel through untouched", sentinel, err)
		}
		if len(p.requested) != 1 {
			t.Errorf("%v: %d calls — terminal errors must not walk the chain", sentinel, len(p.requested))
		}
	}
}

func TestEmittedOutputStopsFallback(t *testing.T) {
	p := &scriptedProv{
		failures: map[string]error{"glm-5p2": errors.New("lane http 500: died mid-stream")},
		streamed: "partial answer…",
	}
	r := pinnedRunner(p, prodInfo(nil), "glm-5p2")
	var got strings.Builder
	_, err := r.Stream(context.Background(), MainLoop, userReq("hi"), wire.StreamHandler{
		Text: func(d string) { got.WriteString(d) },
	})
	if err == nil {
		t.Fatal("want the error to surface — output already reached the user")
	}
	if len(p.requested) != 1 {
		t.Fatalf("%d calls — once output is emitted, no silent replay on another model", len(p.requested))
	}
}

// TestDelegateDoctrineAppendsOnCheapLane is DELETED along with
// delegateDoctrine itself: the prompt told a cheap AUTOMATIC coding lane to
// delegate non-code work to a stronger sub-agent. With one pinned model there
// is no cheap lane to compensate for and no stronger tier to delegate to.

func TestEndpointModeBypassesPolicy(t *testing.T) {
	p := &scriptedProv{onEP: &provider.Endpoint{Name: "ollama", BaseURL: "http://localhost:11434/v1", Model: "qwen3:4b"}}
	r := NewRunner(p)
	r.sel.fetch = func(context.Context) (provider.ModelsInfo, error) {
		t.Fatal("endpoint mode must never fetch the hosted control plane")
		return provider.ModelsInfo{}, nil
	}
	r.SetPin("qwen3:4b")
	if _, err := r.Complete(context.Background(), MainLoop, userReq("hi")); err != nil {
		t.Fatal(err)
	}
	if p.requested[0] != "qwen3:4b" {
		t.Fatalf("endpoint call requested %q, want the session model untouched", p.requested[0])
	}
}

func TestControlPlaneOutageDegradesToCatalog(t *testing.T) {
	p := &scriptedProv{}
	r := NewRunner(p)
	r.sel.fetch = func(context.Context) (provider.ModelsInfo, error) {
		return provider.ModelsInfo{}, errors.New("gateway down")
	}
	r.SetPin("opus")
	if _, err := r.Complete(context.Background(), MainLoop, userReq("hi")); err != nil {
		t.Fatal(err)
	}
	// A gateway outage cannot change the model: the pin is local state and the
	// degraded catalog snapshot still carries its capabilities.
	if p.requested[0] != "opus" {
		t.Fatalf("degraded selection requested %q, want the pin (opus)", p.requested[0])
	}
}

// An uncataloged served label (catalog skew) must tag backend "unknown" — the
// old empty backend fell into the ledger's stale "anthropic" default AND
// skipped the footer's served-state recording.
func TestUncatalogedServeTagsUnknown(t *testing.T) {
	p := &scriptedProv{}
	info := prodInfo(nil)
	info.Models = append(info.Models, provider.ModelFact{Label: "mystery-9b", Vendor: "", Window: 100000, Pinnable: true})
	r := hostedRunner(p, info)
	r.SetPin("mystery-9b")
	resp, err := r.Complete(context.Background(), MainLoop, userReq("hi"))
	if err != nil {
		t.Fatal(err)
	}
	if resp.Backend != "unknown" {
		t.Fatalf("Backend = %q, want unknown", resp.Backend)
	}
	if st := r.Ledger().ByBackend(); st["anthropic"].Calls != 0 || st["unknown"].Calls != 1 {
		t.Fatalf("ledger attribution wrong: %+v", st)
	}
}

// Fork inherits the vendor flavor — sub-agents must honor /model <vendor>.
// A fork inherits the PIN. It used to inherit a session VENDOR, which only
// mattered because the ladder resolved a tier within that vendor; the vendor is
// implied by the model now.
func TestForkInheritsPin(t *testing.T) {
	p := &scriptedProv{}
	r := pinnedRunner(p, prodInfo(nil), "opus")
	f := r.Fork()
	if _, err := f.Complete(context.Background(), MainLoop, userReq("hi")); err != nil {
		t.Fatal(err)
	}
	if p.requested[0] != "opus" {
		t.Fatalf("forked turn requested %q, want the inherited pin (opus)", p.requested[0])
	}
}

// A 4xx that describes OUR request is never retried: the retry would send the
// same malformed conversation and fail the same way, which is how one Gemini
// thought-signature 400 once became 298 failed calls. Timing and
// infrastructure errors (408, 429, 5xx) retry the SAME model.
func TestRequestShapeErrorsAreTerminalButTimingErrorsRetry(t *testing.T) {
	apiErr := func(code int) error {
		return fmt.Errorf("gemini stream: %w", &genai.APIError{Code: code, Message: "boom"})
	}
	for _, tc := range []struct {
		name     string
		code     int
		wantCall int // total provider calls: 1 = terminal, more = retried
	}{
		{"400 malformed request", 400, 1},
		{"401 unauthorized", 401, 1},
		{"403 forbidden", 403, 1},
		{"404 unknown model", 404, 1},
		{"408 timeout", 408, 1 + len(sameModelRetryDelays)},
		{"429 rate limited", 429, 1 + len(sameModelRetryDelays)},
		{"500 provider down", 500, 1 + len(sameModelRetryDelays)},
		{"503 unavailable", 503, 1 + len(sameModelRetryDelays)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := &scriptedProv{failures: map[string]error{"glm-5p2": apiErr(tc.code)}}
			r := pinnedRunner(p, prodInfo(nil), "glm-5p2")
			_, _ = r.Complete(context.Background(), MainLoop, userReq("hi"))
			if len(p.requested) != tc.wantCall {
				verb := "retried the same model"
				if tc.wantCall == 1 {
					verb = "stopped at the first attempt"
				}
				t.Fatalf("%d → %d calls (%v), want %d — it should have %s",
					tc.code, len(p.requested), p.requested, tc.wantCall, verb)
			}
		})
	}
}

// TestIsTerminalExcludesRecoverableCauses: IsTerminal decides whether a failure
// KILLS THE TURN, which is a stricter question than "should the fallback walk
// stop here?" — the question terminalForFallback answers.
//
// Several causes stop the walk precisely because something else recovers them.
// Aliasing the two would make a delegated worker's context overflow kill the
// parent turn instead of compacting and retrying: the recovery would be
// replaced by a hard failure, and the bug would look like the very hang this
// classification exists to prevent.
func TestIsTerminalExcludesRecoverableCauses(t *testing.T) {
	shape := fmt.Errorf("gemini stream: %w", &genai.APIError{Code: 400, Message: "malformed"})

	for _, tc := range []struct {
		name string
		err  error
		want bool
		why  string
	}{
		{"malformed request", shape, true, "fails identically on every model"},
		{"unauthorized", wire.ErrUnauthorized, true, "needs the user to sign in"},
		{"insufficient credit", wire.ErrInsufficientCredit, true, "needs the user to top up"},
		{"context overflow", wire.ErrContextOverflow, false, "compact-and-retry recovers it"},
		{"incomplete stream", wire.ErrStreamIncomplete, false, "the same call is retried"},
		{"rate limited", fmt.Errorf("x: %w", &genai.APIError{Code: 429}), false, "timing, not shape"},
		{"provider down", fmt.Errorf("x: %w", &genai.APIError{Code: 503}), false, "infrastructure"},
		{"transport failure", errors.New("connection reset"), false, "infrastructure"},
		{"nil", nil, false, "no failure at all"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := IsTerminal(tc.err); got != tc.want {
				t.Errorf("IsTerminal = %v, want %v — %s", got, tc.want, tc.why)
			}
		})
	}

	// The lane-exhausted card is the user's decision, not a turn kill.
	if IsTerminal(&provider.ErrLaneExhausted{}) {
		t.Error("an exhausted lane raises the fallback-choice card; it must not kill the turn")
	}
}

// An assistant message with nothing in it (a failed or empty turn left in the
// history) is dropped before the request goes out, without touching the
// caller's own slice; real assistant turns are kept.
func TestDropEmptyAssistant(t *testing.T) {
	history := []wire.Message{
		{Role: "user", Blocks: []wire.Block{wire.TextBlock("build it")}},
		{Role: "assistant", Blocks: nil},
		{Role: "assistant", Blocks: []wire.Block{wire.TextBlock("  ")}},
		{Role: "user", Blocks: []wire.Block{wire.TextBlock("continue")}},
		{Role: "assistant", Blocks: []wire.Block{{Type: "tool_use", ID: "t1", Name: "bash"}}},
	}
	req := wire.Request{Messages: history}
	dropEmptyAssistant(&req)
	if len(req.Messages) != 3 || req.Messages[1].Role != "user" || req.Messages[2].Blocks[0].Type != "tool_use" {
		t.Fatalf("messages = %+v", req.Messages)
	}
	if len(history) != 5 || history[1].Role != "assistant" {
		t.Fatal("the caller's history must not be rewritten")
	}
}

// Tests run the same-model retries without waiting.
func init() { sameModelRetryDelays = []time.Duration{0, 0} }
