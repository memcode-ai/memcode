package llm

import (
	"crypto/rand"
	"encoding/hex"
	"time"

	"github.com/memcode-ai/memcode/internal/wire"
)

// usage.go — the per-request usage record. The Ledger aggregates; this is the
// line-per-request trail under it, so a past run's spend can be verified after
// the fact (the aggregates alone can't be re-derived or audited). Every metered
// attempt — retries included, failed attempts included — produces exactly one
// record. Records carry counts and timings only: never prompt or result text.

// UsageSource says where a record's token figures came from.
const (
	UsageProvider = "provider" // the vendor reported the counts
	UsageNone     = "none"     // the attempt failed before any usage was reported
)

// UsageRecord is one model request attempt.
type UsageRecord struct {
	Time          time.Time `json:"ts"`
	Session       string    `json:"session_id,omitempty"`
	Agent         string    `json:"agent_id,omitempty"`
	ParentAgent   string    `json:"parent_agent_id,omitempty"`
	Purpose       string    `json:"purpose"`
	Mode          string    `json:"mode,omitempty"` // the side call's doctrine mode (authorize, classify, turn_intent, …)
	Model         string    `json:"model,omitempty"`
	Source        string    `json:"source,omitempty"` // credential source of the binding (claude-sub, codex, gateway, …)
	Backend       string    `json:"backend,omitempty"`
	Input         int       `json:"input"` // uncached input
	CacheRead     int       `json:"cache_read"`
	CacheWrite    int       `json:"cache_write"`
	Output        int       `json:"output"`    // includes reasoning
	Reasoning     int       `json:"reasoning"` // subset of output
	Searches      int       `json:"searches,omitempty"`
	ContextWindow int       `json:"context_window,omitempty"`
	LatencyMS     int64     `json:"latency_ms"`
	TTFTMS        int64     `json:"ttft_ms,omitempty"` // streamed calls: first delta of any kind
	Attempt       int       `json:"attempt"`           // 1-based, per call
	Status        string    `json:"status"`            // ok | error | retried
	Error         string    `json:"error,omitempty"`   // short error class, never a payload
	UsageSource   string    `json:"usage_source"`      // provider | none
	USD           float64   `json:"usd,omitempty"`
}

// TotalInput is everything the model read on this request.
func (u UsageRecord) TotalInput() int { return u.Input + u.CacheRead + u.CacheWrite }

// SetUsageSink installs fn to receive every per-request record. The sink is on
// the SHARED ledger, so a session's sub-agents report through the same sink;
// each record carries its own session/agent ids. fn must be cheap and must
// never block on the model path (it is called outside the ledger lock).
func (l *Ledger) SetUsageSink(fn func(UsageRecord)) {
	l.mu.Lock()
	l.sink = fn
	l.mu.Unlock()
}

func (l *Ledger) usageSink() func(UsageRecord) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.sink
}

// attemptMeta is the per-attempt context the Runner knows and the response doesn't.
type attemptMeta struct {
	purpose  Purpose
	mode     string // wire.Request.Mode
	reqModel string
	attempt  int
	start    time.Time
	ttft     time.Duration
	retried  bool // a later attempt follows this one
}

// newAgentID mints a short random id for a Runner (one per agent).
func newAgentID() string {
	var b [4]byte
	_, _ = rand.Read(b[:])
	return "ag_" + hex.EncodeToString(b[:])
}

// errClass reduces an error to a short, payload-free label for the record.
func errClass(err error) string {
	if err == nil {
		return ""
	}
	s := err.Error()
	if len(s) > 120 {
		s = s[:120]
	}
	return s
}

// buildRecord assembles the record for one attempt.
func (r *Runner) buildRecord(m attemptMeta, resp wire.Response, err error, usd float64) UsageRecord {
	rec := UsageRecord{
		Time:        m.start.UTC(),
		Session:     r.session,
		Agent:       r.agentID,
		ParentAgent: r.parentAgentID,
		Purpose:     string(m.purpose),
		Mode:        m.mode,
		Model:       resp.Model,
		Backend:     resp.Backend,
		Input:       resp.InputTokens,
		CacheRead:   resp.CacheReadTokens,
		CacheWrite:  resp.CacheWriteTokens,
		Output:      resp.OutputTokens,
		Reasoning:   resp.ReasoningTokens,
		Searches:    resp.SearchCount,
		LatencyMS:   time.Since(m.start).Milliseconds(),
		TTFTMS:      m.ttft.Milliseconds(),
		Attempt:     m.attempt,
		Status:      "ok",
		UsageSource: UsageProvider,
		USD:         usd,
	}
	if rec.Model == "" {
		rec.Model = m.reqModel
	}
	if rec.Purpose == "" {
		rec.Purpose = string(Other)
	}
	if b, ok := r.ExecutionBinding(); ok {
		rec.Source = b.Source
		rec.ContextWindow = b.Capabilities.ContextWindow
		if rec.Model == "" {
			rec.Model = b.Model
		}
	}
	if resp.ContextWindow > 0 {
		rec.ContextWindow = resp.ContextWindow
	}
	if err != nil {
		rec.Status, rec.Error = "error", errClass(err)
		if m.retried {
			rec.Status = "retried"
		}
	}
	if !hasUsage(resp) {
		rec.UsageSource = UsageNone
	}
	return rec
}

// LedgerSnapshot is a point-in-time copy of a ledger's aggregates.
type LedgerSnapshot struct {
	Total     Stat
	ByBackend map[string]BackendStat
}

// Snapshot copies the ledger's current aggregates.
func (l *Ledger) Snapshot() LedgerSnapshot {
	return LedgerSnapshot{Total: l.Total(), ByBackend: l.ByBackend()}
}

// Since returns what was recorded after base was taken (s − base), so a
// session that reuses a Runner reports only its own window of usage.
func (s LedgerSnapshot) Since(base LedgerSnapshot) LedgerSnapshot {
	out := LedgerSnapshot{Total: s.Total.sub(base.Total), ByBackend: map[string]BackendStat{}}
	for k, v := range s.ByBackend {
		b := base.ByBackend[k]
		d := BackendStat{
			Calls: v.Calls - b.Calls, In: v.In - b.In, Out: v.Out - b.Out,
			CacheRead: v.CacheRead - b.CacheRead, CacheWrite: v.CacheWrite - b.CacheWrite,
			USD: v.USD - b.USD, LatencyMS: v.LatencyMS - b.LatencyMS,
		}
		if d.Calls != 0 || d.In != 0 || d.Out != 0 || d.CacheRead != 0 || d.CacheWrite != 0 {
			out.ByBackend[k] = d
		}
	}
	return out
}

func (s Stat) sub(b Stat) Stat {
	return Stat{
		Calls: s.Calls - b.Calls, In: s.In - b.In, Out: s.Out - b.Out,
		CacheRead: s.CacheRead - b.CacheRead, CacheWrite: s.CacheWrite - b.CacheWrite,
		Reasoning: s.Reasoning - b.Reasoning, USD: s.USD - b.USD,
	}
}

// MeterSide records a side call the provider served outside Complete/Stream
// (web search / fetch on an attached source), from the usage the vendor
// reported for it. A gateway-served side call reports no usage — the gateway
// meters it — and records only a usage line with usage_source "none".
func (r *Runner) MeterSide(p Purpose, resp wire.Response, err error, start time.Time) {
	r.meter(attemptMeta{purpose: p, attempt: 1, start: start}, resp, err)
}
