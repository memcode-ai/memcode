package runtime

import (
	"encoding/json"
	"os"
	"path/filepath"
	"sync"

	"github.com/memcode-ai/memcode/internal/llm"
	"github.com/memcode-ai/memcode/internal/statedir"
)

// usagelog.go — the per-request usage trail: sessions/<id>/usage.jsonl, one
// line per metered model attempt (llm.UsageRecord: counts, timings, ids —
// never prompt or result text). The TOP-LEVEL session installs the sink on its
// shared ledger, so its sub-agents' requests land in the same file, each
// tagged with its own session/agent/parent-agent ids. That makes "the session
// spent X" checkable: X is the sum of the lines.

// usageLogMaxBytes bounds one session's usage.jsonl. A record is ~400 bytes,
// so this is tens of thousands of requests; past it, records are dropped (the
// in-memory ledger still counts them) and one final marker line says so.
const usageLogMaxBytes = 16 << 20

const usageLogFile = "usage.jsonl"

type usageLog struct {
	mu        sync.Mutex
	path      string
	written   int64
	truncated bool
}

// UsageLogPath is where a session's per-request usage trail lives.
func UsageLogPath(root, sessionID string) string {
	return filepath.Join(statedir.For(root), "sessions", sessionID, usageLogFile)
}

func newUsageLog(root, sessionID string) *usageLog {
	l := &usageLog{path: UsageLogPath(root, sessionID)}
	if fi, err := os.Stat(l.path); err == nil {
		l.written = fi.Size() // a resumed session appends under the same cap
	}
	return l
}

// write appends one record. Best-effort: accounting telemetry must never
// affect the turn, so I/O errors are swallowed.
func (l *usageLog) write(rec llm.UsageRecord) {
	line, err := json.Marshal(rec)
	if err != nil {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.truncated {
		return
	}
	if l.written+int64(len(line))+1 > usageLogMaxBytes {
		l.truncated = true
		line = []byte(`{"truncated":true}`)
	}
	if err := os.MkdirAll(filepath.Dir(l.path), 0o700); err != nil {
		return
	}
	f, err := os.OpenFile(l.path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return
	}
	defer f.Close()
	n, _ := f.Write(append(line, '\n'))
	l.written += int64(n)
}

// installUsageLog points the shared ledger's per-request sink at this
// session's usage.jsonl. Only a top-level session does this: a sub-agent's
// runner is a fork whose requests already reach its parent's sink.
func (s *Session) installUsageLog() {
	if s.runner == nil || s.runner.IsFork() || s.sessionID == "" || s.root == "" {
		return
	}
	l := newUsageLog(s.root, s.sessionID)
	s.runner.Ledger().SetUsageSink(l.write)
}
