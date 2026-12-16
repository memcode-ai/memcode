package provcore

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"
)

// limits.go — the ONE provider error classifier. Every adapter, the provider
// dispatch layer and the agent runtime ask Classify what a failure means
// instead of keying policy on a bare status code: an HTTP 429 can be a
// seconds-long rate limit, a five-hour subscription window, or an account
// with no credits left, and each needs a different response.
//
// Structured metadata wins: response headers (Anthropic's unified rate-limit
// headers, Codex's x-codex-* windows, Retry-After) and the JSON error body
// (Codex usage_limit_reached with resets_at / resets_in_seconds, OpenAI
// insufficient_quota, Anthropic error.type). Message text is the fallback
// for transports that only surface prose (compat endpoints, SSE error events).

// ErrorClass is what a provider failure means for the caller.
type ErrorClass int

const (
	ClassUnknown          ErrorClass = iota
	ClassRateLimit                   // temporary throttle; retry after a short interval
	ClassUsageLimit                  // a subscription usage window is spent until a reset time
	ClassCreditsExhausted            // prepaid/usage credits are gone (often no reset time)
	ClassQuota                       // API billing quota insufficient (insufficient_quota)
	ClassAuth                        // credentials rejected
	ClassOverloaded                  // provider overloaded / 5xx
	ClassTimeout                     // network failure, stalled or silent stream
	ClassPermanent                   // a request the provider will never accept as sent
)

func (c ErrorClass) String() string {
	return [...]string{"unknown", "rate_limit", "usage_limit", "credits_exhausted", "quota", "auth", "overloaded", "timeout", "permanent"}[c]
}

// Transient reports classes worth an automatic same-call retry inside a
// transport (short backoff). Usage windows, credits and quota are not: the
// provider will refuse again until a reset or a user action.
func (c ErrorClass) Transient() bool {
	return c == ClassRateLimit || c == ClassOverloaded || c == ClassTimeout
}

// Limit is the classified failure: the class plus everything the provider
// told us about when it ends.
type Limit struct {
	Class      ErrorClass
	Status     int
	Code       string        // structured code/type ("usage_limit_reached", "rate_limit_error", …)
	Window     string        // human window name: "5-hour", "weekly", "weekly Opus", …
	ResetAt    time.Time     // provider-reported reset; zero when none was reported
	RetryAfter time.Duration // Retry-After interval; zero when absent
	Credits    string        // "out of usage credits" style note, "" when not reported
	Message    string        // provider message, for display fallback
	ModelScope bool          // the limit is scoped to one model family, not the whole credential
}

// ErrorBodyExtractor returns the raw JSON error body an SDK error carries.
type ErrorBodyExtractor func(error) (string, bool)

var (
	bodyMu         sync.RWMutex
	bodyExtractors []ErrorBodyExtractor
)

// RegisterErrorBody adds a vendor body extractor (called from adapter init).
func RegisterErrorBody(fn ErrorBodyExtractor) {
	bodyMu.Lock()
	defer bodyMu.Unlock()
	bodyExtractors = append(bodyExtractors, fn)
}

func errorBody(err error) string {
	var he *HTTPError
	if errors.As(err, &he) {
		return he.Body
	}
	bodyMu.RLock()
	defer bodyMu.RUnlock()
	for _, fn := range bodyExtractors {
		if b, ok := fn(err); ok {
			return b
		}
	}
	return ""
}

// HTTPError is a structured provider failure for transports without an SDK
// error type (SSE error events, compat endpoints): status, headers and the
// raw body survive so Classify reads metadata instead of prose.
type HTTPError struct {
	Backend string
	Status  int
	Header  http.Header
	Body    string
	Msg     string
	Err     error
	// Typed: the status is the vendor API's own (an SSE error event mapped to
	// its HTTP equivalent), so APIErrorInfo reports it and status-keyed retry
	// policy applies. Untyped transports (compat) keep their own retry and
	// fallback contracts; Classify reads both.
	Typed bool
}

func (e *HTTPError) Error() string {
	if e.Msg != "" {
		return e.Msg
	}
	return fmt.Sprintf("%s http %d: %s", e.Backend, e.Status, e.Body)
}

func (e *HTTPError) Unwrap() error { return e.Err }

// Now is the classifier's clock (tests pin it).
var Now = time.Now

// Classify inspects a provider error. A nil error classifies as ClassUnknown.
func Classify(err error) Limit {
	if err == nil {
		return Limit{}
	}
	now := Now()
	var stall *StreamStallError
	if errors.As(err, &stall) {
		return Limit{Class: ClassTimeout, Message: stall.Error()}
	}
	var he *HTTPError
	status, hdr, isAPI := APIErrorInfo(err)
	if errors.As(err, &he) {
		status, hdr, isAPI = he.Status, he.Header, true
	}
	body := errorBody(err)
	l := Limit{Status: status}
	if hdr != nil {
		l.RetryAfter = RetryAfter(hdr)
	}
	b := parseErrorBody(body)
	l.Code = b.code
	l.Message = b.message

	// 1. Structured: the body's code/type and the vendor headers.
	switch {
	case b.code == "usage_limit_reached":
		l.Class = ClassUsageLimit
		l.applyCodexWindow(b, hdr, now)
	case b.code == "usage_not_included":
		l.Class = ClassPermanent
	case b.code == "insufficient_quota":
		l.Class = ClassQuota
	case b.code == "credit_balance_exhausted" || b.code == "billing_error":
		l.Class = ClassCreditsExhausted
	case hdr != nil && strings.EqualFold(hdr.Get("anthropic-ratelimit-unified-status"), "rejected"):
		l.Class = ClassUsageLimit
		l.applyAnthropicUnified(hdr)
	case b.code == "rate_limit_exceeded" || b.code == "rate_limit_error":
		l.Class = ClassRateLimit
	case b.code == "overloaded_error" || b.code == "server_is_overloaded" || b.code == "server_error" || b.code == "api_error":
		l.Class = ClassOverloaded
	case b.code == "authentication_error" || b.code == "permission_error" || b.code == "invalid_api_key":
		l.Class = ClassAuth
	}
	if l.Class == ClassUnknown && isAPI && status != 0 {
		switch {
		case status == http.StatusTooManyRequests:
			l.Class = ClassRateLimit
			if hdr != nil && codexCreditsGone(hdr) {
				l.Class = ClassCreditsExhausted
			}
		case status == http.StatusPaymentRequired:
			l.Class = ClassCreditsExhausted
		case status == http.StatusUnauthorized || status == http.StatusForbidden:
			l.Class = ClassAuth
		case status == http.StatusRequestTimeout:
			l.Class = ClassTimeout
		case status == 529 || status >= 500:
			l.Class = ClassOverloaded
		case status >= 400:
			l.Class = ClassPermanent
		}
	}
	// 2. Fallback: prose (SSE error events, compat transports, wrapped errors).
	// A generic 4xx whose message names a billing wall (Anthropic reports a
	// spent credit balance as a 400 invalid_request_error) is that wall.
	if l.Class == ClassUnknown || l.Class == ClassPermanent {
		c := classifyMessage(err.Error() + " " + l.Message + " " + body)
		if l.Class == ClassUnknown && c != ClassUnknown ||
			c == ClassCreditsExhausted || c == ClassQuota || c == ClassUsageLimit {
			l.Class = c
		}
	}
	if l.Class == ClassUnknown {
		if errors.Is(err, context.DeadlineExceeded) {
			l.Class = ClassTimeout
		} else {
			var ne net.Error
			if errors.As(err, &ne) && ne.Timeout() {
				l.Class = ClassTimeout
			}
		}
	}
	// Codex reports credits alongside any limit; Anthropic reports overage.
	if hdr != nil && l.Credits == "" && codexCreditsGone(hdr) {
		l.Credits = "out of usage credits"
	}
	// A rate limit's end is its Retry-After when no reset was given.
	if l.ResetAt.IsZero() && l.RetryAfter > 0 && (l.Class == ClassRateLimit || l.Class == ClassUsageLimit) {
		l.ResetAt = now.Add(l.RetryAfter)
	}
	if l.Class == ClassUsageLimit && l.ResetAt.IsZero() && hdr != nil {
		l.applyCodexWindow(b, hdr, now) // headers alone (body unreadable)
	}
	if l.Message == "" {
		l.Message = err.Error()
	}
	return l
}

// classifyMessage is the prose fallback when no structured metadata exists.
func classifyMessage(msg string) ErrorClass {
	m := strings.ToLower(msg)
	switch {
	case strings.Contains(m, "usage_limit_reached") || strings.Contains(m, "usage limit has been reached") ||
		strings.Contains(m, "you've hit your") || strings.Contains(m, "you have hit your") ||
		strings.Contains(m, "reached your usage limit") || strings.Contains(m, "usage limit reached"):
		return ClassUsageLimit
	case strings.Contains(m, "insufficient_quota") || strings.Contains(m, "exceeded your current quota"):
		return ClassQuota
	case strings.Contains(m, "credit balance is too low") || strings.Contains(m, "credit_balance_exhausted") ||
		strings.Contains(m, "out of credits") || strings.Contains(m, "out of usage credits"):
		return ClassCreditsExhausted
	case strings.Contains(m, "rate_limit") || strings.Contains(m, "rate limit") || strings.Contains(m, "too many requests"):
		return ClassRateLimit
	case strings.Contains(m, "overloaded") || strings.Contains(m, "server_error") || strings.Contains(m, "service unavailable"):
		return ClassOverloaded
	case strings.Contains(m, "stream stalled") || strings.Contains(m, "timeout") || strings.Contains(m, "timed out") ||
		strings.Contains(m, "connection reset") || strings.Contains(m, "unexpected eof"):
		return ClassTimeout
	case strings.Contains(m, "authentication_error") || strings.Contains(m, "invalid api key") || strings.Contains(m, "invalid x-api-key"):
		return ClassAuth
	}
	return ClassUnknown
}

type errBody struct {
	code, message         string
	resetsAt              int64
	resetsInSeconds       int64
	limitWindowMinutes    int64
	hasResetsAt, hasReset bool
}

// parseErrorBody reads the common error envelopes: {"error":{...}} (OpenAI,
// Codex, Anthropic) or the inner object alone (openai-go's RawJSON).
func parseErrorBody(body string) errBody {
	var out errBody
	body = strings.TrimSpace(body)
	if body == "" || body[0] != '{' {
		return out
	}
	var root map[string]json.RawMessage
	if json.Unmarshal([]byte(body), &root) != nil {
		return out
	}
	obj := root
	if inner, ok := root["error"]; ok {
		var m map[string]json.RawMessage
		if json.Unmarshal(inner, &m) == nil {
			obj = m
		}
	}
	str := func(k string) string {
		var s string
		if v, ok := obj[k]; ok && json.Unmarshal(v, &s) == nil {
			return s
		}
		return ""
	}
	num := func(k string) (int64, bool) {
		v, ok := obj[k]
		if !ok {
			return 0, false
		}
		var f float64
		if json.Unmarshal(v, &f) == nil {
			return int64(f), true
		}
		var s string
		if json.Unmarshal(v, &s) == nil {
			if n, err := strconv.ParseInt(s, 10, 64); err == nil {
				return n, true
			}
		}
		return 0, false
	}
	// Codex puts the discriminator in type; OpenAI uses code for the
	// specific reason and type for the family. Prefer the specific one.
	code, typ := str("code"), str("type")
	switch {
	case typ == "usage_limit_reached" || typ == "usage_not_included":
		out.code = typ
	case code != "":
		out.code = code
	case typ != "" && typ != "error":
		out.code = typ
	}
	out.message = str("message")
	out.resetsAt, out.hasResetsAt = num("resets_at")
	out.resetsInSeconds, out.hasReset = num("resets_in_seconds")
	out.limitWindowMinutes, _ = num("limit_window_minutes")
	return out
}

// applyCodexWindow fills reset/window from a Codex usage_limit_reached body,
// falling back to the x-codex-{primary,secondary}-* headers.
func (l *Limit) applyCodexWindow(b errBody, hdr http.Header, now time.Time) {
	if b.hasResetsAt && b.resetsAt > 0 {
		l.ResetAt = time.Unix(b.resetsAt, 0)
	} else if b.hasReset && b.resetsInSeconds > 0 {
		l.ResetAt = now.Add(time.Duration(b.resetsInSeconds) * time.Second)
	}
	mins := b.limitWindowMinutes
	if hdr != nil {
		// The exhausted window is the one at (or past) 100% used; when several
		// are, the latest reset is the binding one.
		var bestAt time.Time
		var bestMins int64
		for _, w := range []string{"primary", "secondary"} {
			pct, _ := strconv.ParseFloat(hdr.Get("x-codex-"+w+"-used-percent"), 64)
			at := headerUnix(hdr.Get("x-codex-" + w + "-reset-at"))
			if at.IsZero() {
				if secs, err := strconv.ParseInt(hdr.Get("x-codex-"+w+"-reset-after-seconds"), 10, 64); err == nil && secs > 0 {
					at = now.Add(time.Duration(secs) * time.Second)
				}
			}
			wm, _ := strconv.ParseInt(hdr.Get("x-codex-"+w+"-window-minutes"), 10, 64)
			if pct >= 100 && !at.IsZero() && at.After(bestAt) {
				bestAt, bestMins = at, wm
			}
		}
		if l.ResetAt.IsZero() && !bestAt.IsZero() {
			l.ResetAt = bestAt
		}
		if mins == 0 {
			mins = bestMins
		}
	}
	if l.Window == "" {
		l.Window = windowName(mins)
	}
}

// applyAnthropicUnified reads the Claude subscription headers: the
// representative claim names the binding window, -reset is its end.
func (l *Limit) applyAnthropicUnified(hdr http.Header) {
	claim := strings.ToLower(hdr.Get("anthropic-ratelimit-unified-representative-claim"))
	l.Code = "rate_limit_error"
	switch {
	case claim == "five_hour":
		l.Window = "5-hour"
	case claim == "seven_day":
		l.Window = "weekly"
	case strings.HasPrefix(claim, "seven_day_"):
		l.Window = "weekly " + modelScopeName(strings.TrimPrefix(claim, "seven_day_"))
		l.ModelScope = true
	case claim != "":
		l.Window = strings.ReplaceAll(claim, "_", " ")
	}
	at := headerUnix(hdr.Get("anthropic-ratelimit-unified-reset"))
	if at.IsZero() {
		// The claim's own window header ("5h"/"7d") when the top-level reset is absent.
		key := map[string]string{"five_hour": "5h", "seven_day": "7d"}[claim]
		if key != "" {
			at = headerUnix(hdr.Get("anthropic-ratelimit-unified-" + key + "-reset"))
		}
	}
	l.ResetAt = at
	if strings.EqualFold(hdr.Get("anthropic-ratelimit-unified-overage-status"), "rejected") &&
		strings.Contains(strings.ToLower(hdr.Get("anthropic-ratelimit-unified-overage-disabled-reason")), "credit") {
		l.Credits = "out of usage credits"
	}
}

func modelScopeName(s string) string {
	switch s {
	case "opus":
		return "Opus"
	case "sonnet":
		return "Sonnet"
	case "oi", "overage_included":
		return "model"
	}
	return strings.ReplaceAll(s, "_", " ")
}

func windowName(mins int64) string {
	switch {
	case mins <= 0:
		return ""
	case mins == 10080:
		return "weekly"
	case mins%1440 == 0:
		return fmt.Sprintf("%d-day", mins/1440)
	case mins%60 == 0:
		return fmt.Sprintf("%d-hour", mins/60)
	}
	return fmt.Sprintf("%d-minute", mins)
}

func codexCreditsGone(hdr http.Header) bool {
	has := strings.ToLower(hdr.Get("x-codex-credits-has-credits"))
	return has == "false" && !strings.EqualFold(hdr.Get("x-codex-credits-unlimited"), "true")
}

// headerUnix parses an epoch-seconds header (or RFC 3339), zero when absent.
func headerUnix(v string) time.Time {
	v = strings.TrimSpace(v)
	if v == "" {
		return time.Time{}
	}
	if n, err := strconv.ParseFloat(v, 64); err == nil && n > 0 {
		return time.Unix(int64(n), 0)
	}
	if t, err := time.Parse(time.RFC3339, v); err == nil {
		return t
	}
	return time.Time{}
}

// ErrorBody returns the raw provider error body a registered extractor (or an
// HTTPError) carries, "" when none — for source-specific diagnostics that
// must preserve the provider's original error text.
func ErrorBody(err error) string { return errorBody(err) }
