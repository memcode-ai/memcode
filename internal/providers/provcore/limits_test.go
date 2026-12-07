package provcore

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"testing"
	"time"

	"github.com/memcode-ai/memcode/internal/wire"
)

var limitNow = time.Date(2026, 12, 7, 10, 0, 0, 0, time.UTC)

func pinNow(t *testing.T) {
	t.Helper()
	prev := Now
	Now = func() time.Time { return limitNow }
	t.Cleanup(func() { Now = prev })
}

func hdr(kv ...string) http.Header {
	h := http.Header{}
	for i := 0; i+1 < len(kv); i += 2 {
		h.Set(kv[i], kv[i+1])
	}
	return h
}

// OpenAI/Codex subscription exhaustion: the body's usage_limit_reached with
// resets_at (epoch seconds) is authoritative; the window comes from
// limit_window_minutes.
func TestClassifyCodexUsageLimitResetsAt(t *testing.T) {
	pinNow(t)
	reset := limitNow.Add(3*time.Hour + 40*time.Minute)
	err := &HTTPError{Status: 429, Body: fmt.Sprintf(
		`{"error":{"type":"usage_limit_reached","message":"The usage limit has been reached","plan_type":"plus","resets_at":%d,"limit_window_minutes":300,"resets_in_seconds":13200}}`, reset.Unix())}
	l := Classify(err)
	if l.Class != ClassUsageLimit || !l.ResetAt.Equal(reset) || l.Window != "5-hour" || l.Code != "usage_limit_reached" {
		t.Fatalf("got %+v", l)
	}
	if l.Class.Transient() {
		t.Fatal("a usage window is not a transient retry")
	}
}

// resets_in_seconds alone (no resets_at), then headers alone.
func TestClassifyCodexResetFallbacks(t *testing.T) {
	pinNow(t)
	l := Classify(&HTTPError{Status: 429, Body: `{"error":{"type":"usage_limit_reached","resets_in_seconds":600,"limit_window_minutes":10080}}`})
	if !l.ResetAt.Equal(limitNow.Add(10*time.Minute)) || l.Window != "weekly" {
		t.Fatalf("resets_in_seconds: %+v", l)
	}
	weekly := limitNow.Add(48 * time.Hour)
	l = Classify(&HTTPError{Status: 429, Body: `{"error":{"type":"usage_limit_reached"}}`, Header: hdr(
		"x-codex-primary-used-percent", "40", "x-codex-primary-reset-at", fmt.Sprint(limitNow.Add(time.Hour).Unix()), "x-codex-primary-window-minutes", "300",
		"x-codex-secondary-used-percent", "100", "x-codex-secondary-reset-at", fmt.Sprint(weekly.Unix()), "x-codex-secondary-window-minutes", "10080",
		"x-codex-credits-has-credits", "false")})
	if !l.ResetAt.Equal(weekly) || l.Window != "weekly" || l.Credits != "out of usage credits" {
		t.Fatalf("headers: the exhausted (100%%) window must win: %+v", l)
	}
	l = Classify(&HTTPError{Status: 429, Body: `{"error":{"type":"usage_limit_reached"}}`, Header: hdr(
		"x-codex-primary-used-percent", "100", "x-codex-primary-reset-after-seconds", "120", "x-codex-primary-window-minutes", "300")})
	if !l.ResetAt.Equal(limitNow.Add(2 * time.Minute)) {
		t.Fatalf("reset-after-seconds: %+v", l)
	}
}

// Anthropic subscription windows from the unified rate-limit headers.
func TestClassifyAnthropicUnifiedWindows(t *testing.T) {
	pinNow(t)
	reset := limitNow.Add(2 * time.Hour)
	cases := []struct {
		claim, window string
		scoped        bool
	}{
		{"five_hour", "5-hour", false},
		{"seven_day", "weekly", false},
		{"seven_day_opus", "weekly Opus", true},
	}
	for _, c := range cases {
		err := &HTTPError{Status: 429, Body: `{"type":"error","error":{"type":"rate_limit_error","message":"Rate limited"}}`, Header: hdr(
			"anthropic-ratelimit-unified-status", "rejected",
			"anthropic-ratelimit-unified-representative-claim", c.claim,
			"anthropic-ratelimit-unified-reset", fmt.Sprint(reset.Unix()),
			"retry-after", "7200")}
		l := Classify(err)
		if l.Class != ClassUsageLimit || l.Window != c.window || !l.ResetAt.Equal(reset) || l.ModelScope != c.scoped {
			t.Errorf("%s: got %+v", c.claim, l)
		}
	}
	// Overage disabled for lack of credits is reported alongside the window.
	l := Classify(&HTTPError{Status: 429, Header: hdr(
		"anthropic-ratelimit-unified-status", "rejected", "anthropic-ratelimit-unified-representative-claim", "five_hour",
		"anthropic-ratelimit-unified-5h-reset", fmt.Sprint(reset.Unix()),
		"anthropic-ratelimit-unified-overage-status", "rejected", "anthropic-ratelimit-unified-overage-disabled-reason", "out_of_credits")})
	if !l.ResetAt.Equal(reset) || l.Credits != "out of usage credits" {
		t.Errorf("per-window reset / overage credits: %+v", l)
	}
}

// A plain 429 with Retry-After is a temporary rate limit — not a usage window.
func TestClassifyTemporaryRateLimit(t *testing.T) {
	pinNow(t)
	l := Classify(&HTTPError{Status: 429, Body: `{"type":"error","error":{"type":"rate_limit_error","message":"Number of request tokens has exceeded your per-minute rate limit"}}`,
		Header: hdr("retry-after", "20")})
	if l.Class != ClassRateLimit || l.RetryAfter != 20*time.Second || !l.ResetAt.Equal(limitNow.Add(20*time.Second)) || !l.Class.Transient() {
		t.Fatalf("got %+v", l)
	}
}

// Credits and quota walls without a reset time: never invent one.
func TestClassifyCreditsAndQuotaWithoutReset(t *testing.T) {
	pinNow(t)
	l := Classify(&HTTPError{Status: 400, Body: `{"type":"error","error":{"type":"invalid_request_error","message":"Your credit balance is too low to access the Anthropic API."}}`})
	if l.Class != ClassCreditsExhausted || !l.ResetAt.IsZero() {
		t.Fatalf("anthropic credits: %+v", l)
	}
	l = Classify(&HTTPError{Status: 429, Body: `{"error":{"code":"insufficient_quota","type":"insufficient_quota","message":"You exceeded your current quota"}}`})
	if l.Class != ClassQuota || !l.ResetAt.IsZero() {
		t.Fatalf("openai quota: %+v", l)
	}
	l = Classify(&HTTPError{Status: 429, Header: hdr("x-codex-credits-has-credits", "false")})
	if l.Class != ClassCreditsExhausted || !l.ResetAt.IsZero() {
		t.Fatalf("codex credits: %+v", l)
	}
}

// Other classes, and the message fallback when no metadata exists.
func TestClassifyOtherClassesAndMessageFallback(t *testing.T) {
	pinNow(t)
	cases := []struct {
		err  error
		want ErrorClass
	}{
		{&HTTPError{Status: 401}, ClassAuth},
		{&HTTPError{Status: 529}, ClassOverloaded},
		{&HTTPError{Status: 503}, ClassOverloaded},
		{&HTTPError{Status: 404, Body: `{"error":{"message":"model not found"}}`}, ClassPermanent},
		{&StreamStallError{Backend: "anthropic", Idle: time.Minute}, ClassTimeout},
		{fmt.Errorf("dial: %w", context.DeadlineExceeded), ClassTimeout},
		{errors.New("anthropic stream: You've hit your limit · resets 3pm"), ClassUsageLimit},
		{errors.New("openai response.failed: usage_limit_reached"), ClassUsageLimit},
		{errors.New("upstream said: Overloaded"), ClassOverloaded},
		{errors.New("something else"), ClassUnknown},
	}
	for _, c := range cases {
		if got := Classify(c.err).Class; got != c.want {
			t.Errorf("%v: class %v, want %v", c.err, got, c.want)
		}
	}
}

// The transport never sleeps on a usage window, a credit wall, a silent
// stream, or a Retry-After longer than the inline bound.
func TestInlineRetryPolicy(t *testing.T) {
	pinNow(t)
	typed := func(e *HTTPError) *HTTPError { e.Typed = true; return e }
	if _, ok := inlineRetry(typed(&HTTPError{Status: 429, Body: `{"error":{"type":"usage_limit_reached","resets_in_seconds":60}}`}), 429); ok {
		t.Error("usage limit retried inline")
	}
	if _, ok := inlineRetry(typed(&HTTPError{Status: 429, Header: hdr("retry-after", "3600")}), 429); ok {
		t.Error("hour-long Retry-After slept on inside the transport")
	}
	if d, ok := inlineRetry(typed(&HTTPError{Status: 429, Header: hdr("retry-after", "5")}), 429); !ok || d != 5*time.Second {
		t.Errorf("short rate limit: d=%v ok=%v", d, ok)
	}
	if _, ok := inlineRetry(&StreamStallError{Backend: "x"}, 503); ok {
		t.Error("stall retried in the transport (the runtime owns it)")
	}
}

// StreamWithRetry hands a usage limit straight back: one attempt, no sleep.
func TestStreamWithRetryDoesNotRetryUsageLimit(t *testing.T) {
	pinNow(t)
	calls := 0
	_, err := StreamWithRetry(context.Background(), func() (wire.Response, bool, error) {
		calls++
		return wire.Response{}, false, &HTTPError{Status: 429, Typed: true, Body: `{"error":{"type":"usage_limit_reached","resets_in_seconds":900}}`}
	})
	if err == nil || calls != 1 {
		t.Fatalf("calls=%d err=%v, want exactly one attempt", calls, err)
	}
}

// A connection that never sends its first event is abandoned at the
// first-event bound; once events flow, the (longer) idle bound applies.
func TestWatchStreamFirstEventTimeout(t *testing.T) {
	ctx, w, stop := WatchStream(context.Background(), 30*time.Millisecond, time.Hour)
	defer stop()
	select {
	case <-ctx.Done():
	case <-time.After(2 * time.Second):
		t.Fatal("silent connection was never abandoned")
	}
	if !w.Stalled() || w.Idle() != 30*time.Millisecond {
		t.Fatalf("stalled=%v idle=%v", w.Stalled(), w.Idle())
	}
	ctx2, w2, stop2 := WatchStream(context.Background(), 30*time.Millisecond, time.Hour)
	defer stop2()
	w2.Touch()
	select {
	case <-ctx2.Done():
		t.Fatal("an active stream was cut at the first-event bound")
	case <-time.After(100 * time.Millisecond):
	}
}

// Both the 5-hour and the weekly window exhausted at once: the binding reset
// is the LATER one — resuming at the 5-hour reset would only hit the weekly.
func TestClassifySimultaneousWindows(t *testing.T) {
	pinNow(t)
	fiveH, weekly := limitNow.Add(2*time.Hour), limitNow.Add(70*time.Hour)
	l := Classify(&HTTPError{Status: 429, Body: `{"error":{"type":"usage_limit_reached"}}`, Header: hdr(
		"x-codex-primary-used-percent", "100", "x-codex-primary-reset-at", fmt.Sprint(fiveH.Unix()), "x-codex-primary-window-minutes", "300",
		"x-codex-secondary-used-percent", "100", "x-codex-secondary-reset-at", fmt.Sprint(weekly.Unix()), "x-codex-secondary-window-minutes", "10080")})
	if !l.ResetAt.Equal(weekly) || l.Window != "weekly" {
		t.Fatalf("codex both windows: %+v", l)
	}
	// Anthropic's representative claim already names the binding window.
	l = Classify(&HTTPError{Status: 429, Header: hdr(
		"anthropic-ratelimit-unified-status", "rejected", "anthropic-ratelimit-unified-representative-claim", "seven_day",
		"anthropic-ratelimit-unified-reset", fmt.Sprint(weekly.Unix()),
		"anthropic-ratelimit-unified-5h-status", "rejected", "anthropic-ratelimit-unified-5h-reset", fmt.Sprint(fiveH.Unix()))})
	if !l.ResetAt.Equal(weekly) || l.Window != "weekly" {
		t.Fatalf("anthropic both windows: %+v", l)
	}
}

// Malformed reset metadata yields NO reset time (never a guessed one), so the
// runtime reports and stops rather than waiting on garbage.
func TestClassifyMalformedReset(t *testing.T) {
	pinNow(t)
	l := Classify(&HTTPError{Status: 429, Body: `{"error":{"type":"usage_limit_reached","resets_at":"soon","resets_in_seconds":-5}}`})
	if l.Class != ClassUsageLimit || !l.ResetAt.IsZero() {
		t.Fatalf("codex malformed: %+v", l)
	}
	l = Classify(&HTTPError{Status: 429, Header: hdr("anthropic-ratelimit-unified-status", "rejected",
		"anthropic-ratelimit-unified-representative-claim", "five_hour", "anthropic-ratelimit-unified-reset", "not-a-time")})
	if l.Class != ClassUsageLimit || !l.ResetAt.IsZero() {
		t.Fatalf("anthropic malformed: %+v", l)
	}
}

// Usage billed on an attempt that was retried away is carried into the final
// response, once — never dropped with the discarded attempt.
func TestStreamWithRetryCarriesRetriedUsage(t *testing.T) {
	prev := retrySleep
	retrySleep = func(context.Context, time.Duration) error { return nil }
	t.Cleanup(func() { retrySleep = prev })
	calls := 0
	resp, err := StreamWithRetry(context.Background(), func() (wire.Response, bool, error) {
		calls++
		if calls == 1 {
			return wire.Response{InputTokens: 40, OutputTokens: 2}, false, &HTTPError{Status: 503, Typed: true}
		}
		return wire.Response{InputTokens: 100, OutputTokens: 10, CacheReadTokens: 5, ReasoningTokens: 3}, false, nil
	})
	if err != nil || calls != 2 {
		t.Fatalf("calls=%d err=%v", calls, err)
	}
	if resp.InputTokens != 140 || resp.OutputTokens != 12 || resp.CacheReadTokens != 5 || resp.ReasoningTokens != 3 {
		t.Fatalf("resp usage = %+v, want both attempts summed once", resp)
	}
}
