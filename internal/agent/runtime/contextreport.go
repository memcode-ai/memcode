package runtime

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"sort"
	"strings"

	"github.com/memcode-ai/memcode/internal/agent/compaction"
	"github.com/memcode-ai/memcode/internal/events"
	"github.com/memcode-ai/memcode/internal/llm"
	"github.com/memcode-ai/memcode/internal/store"
	"github.com/memcode-ai/memcode/internal/wire"
)

// contextreport.go — the /context readout: how full the window is (the latest
// request's provider-reported total, exact), what the next request is made of
// (per-component estimates — bytes/4, labelled as such), the cached/uncached
// input split, how many requests ran and for whom, and the session's
// compaction/eviction history. --detail adds the per-request trail from
// usage.jsonl. Read-only: nothing here changes the conversation.

// ContextComponent is one estimated slice of the next request.
type ContextComponent struct {
	Name   string
	Bytes  int
	Tokens int // estimate
}

// historyComponents splits a conversation into bytes per block kind (user and
// assistant text, tool calls, tool results, thinking, other).
func historyComponents(msgs []wire.Message) map[string]int {
	out := map[string]int{}
	for _, m := range msgs {
		for _, b := range m.Blocks {
			switch b.Type {
			case "text":
				out["history."+m.Role+"_text"] += len(b.Text)
			case "tool_use":
				out["history.tool_calls"] += len(b.Name) + len(b.Input)
			case "tool_result":
				n := len(b.Content)
				for _, c := range b.ContentBlocks {
					n += len(c.Text) + len(c.Data)
				}
				out["history.tool_results"] += n
			case "thinking", "redacted_thinking":
				out["history.thinking"] += len(b.Thinking) + len(b.Signature) + len(b.Data)
			default:
				out["history.other"] += len(b.Text) + len(b.Data)
			}
		}
	}
	return out
}

// contextComponents estimates what the next main-loop request carries: the
// doctrine halves, tool schemas, and the history by kind.
func (s *Session) contextComponents(st *ChatState) []ContextComponent {
	var out []ContextComponent
	add := func(name string, n int) {
		if n > 0 {
			out = append(out, ContextComponent{name, n, compaction.EstimateTextTokens(strings.Repeat("x", n))})
		}
	}
	if stable, volatile, err := st.sys.render(); err == nil {
		layout := len(st.sys.facts["layout"])
		add("doctrine (stable, cached)", len(stable)-layout)
		add("layout", layout)
		add("session context (MEMCODE.md, memory, pointers; cached)", len(st.sys.session))
		add("per-turn volatile (date, room, nudges; uncached)", len(volatile))
	}
	if tb, err := json.Marshal(s.toolDefs()); err == nil {
		add("tool schemas", len(tb))
	}
	hc := historyComponents(st.messages)
	keys := make([]string, 0, len(hc))
	for k := range hc {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		add(k, hc[k])
	}
	return out
}

// ContextReport renders /context. components=false skips the history
// breakdown (the TUI passes false mid-turn, when the conversation is being
// written). detail=true appends the per-request trail from usage.jsonl.
func (s *Session) ContextReport(ctx context.Context, components, detail bool) string {
	var b strings.Builder
	v := s.servedSnapshot()
	win := s.ContextWindow()
	if v.ctxTokens > 0 && win > 0 {
		fmt.Fprintf(&b, "window: %s of %s tokens (%.0f%%) — the latest request's provider-reported input\n",
			thousands(v.ctxTokens), thousands(win), float64(v.ctxTokens)*100/float64(win))
	} else if win > 0 {
		fmt.Fprintf(&b, "window: no request yet · %s-token window\n", thousands(win))
	}
	if v.projectedTokens > 0 && v.projectedTokens != v.ctxTokens {
		fmt.Fprintf(&b, "next request (projected): ~%s tokens\n", thousands(v.projectedTokens))
	}

	if components && s.liveChat != nil {
		comps := s.contextComponents(s.liveChat)
		if len(comps) > 0 {
			b.WriteString("\ncomposition of the next request (estimates, ~4 bytes/token):\n")
			var tot int
			for _, c := range comps {
				tot += c.Tokens
			}
			for _, c := range comps {
				pct := 0.0
				if tot > 0 {
					pct = float64(c.Tokens) * 100 / float64(tot)
				}
				fmt.Fprintf(&b, "  %-52s ~%8s  %4.1f%%\n", c.Name, thousands(c.Tokens), pct)
			}
			fmt.Fprintf(&b, "  %-52s ~%8s\n", "total", thousands(tot))
		}
	}

	if s.runner != nil {
		t := s.runner.Ledger().Total()
		if t.Calls > 0 {
			fmt.Fprintf(&b, "\ninput so far: %s total · %s cached (%.1f%%) · %s cache writes · %s uncached\n",
				thousands(t.TotalInput()), thousands(t.CacheRead), t.CacheUtilization(),
				thousands(t.CacheWrite), thousands(t.In))
			fmt.Fprintf(&b, "output so far: %s (reasoning %s)\n", thousands(t.Out), thousands(t.Reasoning))
			own := s.runner.OwnLedger().Total().Calls
			fmt.Fprintf(&b, "requests: %d (this session %d · sub-agents %d)\n", t.Calls, own, t.Calls-own)
			bp := s.runner.Ledger().ByPurpose()
			keys := make([]string, 0, len(bp))
			for p := range bp {
				keys = append(keys, string(p))
			}
			sort.Slice(keys, func(i, j int) bool { return bp[llm.Purpose(keys[i])].Calls > bp[llm.Purpose(keys[j])].Calls })
			parts := make([]string, 0, len(keys))
			for _, k := range keys {
				st := bp[llm.Purpose(k)]
				parts = append(parts, fmt.Sprintf("%s %d (~%s in)", k, st.Calls, thousands(st.TotalInput())))
			}
			if len(parts) > 0 {
				fmt.Fprintf(&b, "  by purpose: %s\n", strings.Join(parts, " · "))
			}
		}
	}

	compactions := s.countSessionEvents(ctx, events.KindContextCompacted)
	s.mu.Lock()
	spilled, spilledBytes := len(s.spilledArtifacts), 0
	for _, a := range s.spilledArtifacts {
		spilledBytes += a.Bytes
	}
	s.mu.Unlock()
	fmt.Fprintf(&b, "\ncompactions: %d · tool outputs moved to artifacts: %d (%s bytes)\n",
		compactions, spilled, thousands(spilledBytes))

	if detail {
		b.WriteString("\n" + s.perms.line())
		b.WriteString(s.usageDetail(20))
	}
	return strings.TrimRight(b.String(), "\n")
}

// countSessionEvents counts this session's events of one kind.
func (s *Session) countSessionEvents(ctx context.Context, kind events.Kind) int {
	if s.store == nil || s.sessionID == "" {
		return 0
	}
	evs, err := s.store.ListEvents(ctx, store.EventFilter{Kinds: []string{string(kind)}})
	if err != nil {
		return 0
	}
	n := 0
	for _, ev := range evs {
		var p struct {
			SessionID string `json:"session_id"`
		}
		if json.Unmarshal(ev.Payload, &p) == nil && p.SessionID == s.sessionID {
			n++
		}
	}
	return n
}

// usageDetail summarizes usage.jsonl: totals per agent, then the last n requests.
func (s *Session) usageDetail(n int) string {
	var b strings.Builder
	f, err := os.Open(UsageLogPath(s.root, s.sessionID))
	if err != nil {
		return "\nno per-request usage recorded for this session yet.\n"
	}
	defer f.Close()
	var recs []llm.UsageRecord
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 64<<10), 1<<20)
	for sc.Scan() {
		var r llm.UsageRecord
		if json.Unmarshal(sc.Bytes(), &r) == nil && r.Purpose != "" {
			recs = append(recs, r)
		}
	}
	type agg struct {
		calls, in, cached, out int
		purpose                string
		child                  bool
	}
	byAgent := map[string]*agg{}
	var order []string
	for _, r := range recs {
		a := byAgent[r.Agent]
		if a == nil {
			a = &agg{purpose: r.Purpose, child: r.ParentAgent != ""}
			byAgent[r.Agent] = a
			order = append(order, r.Agent)
		}
		a.calls++
		a.in += r.TotalInput()
		a.cached += r.CacheRead
		a.out += r.Output
	}
	fmt.Fprintf(&b, "\nper agent (usage.jsonl, %d requests):\n", len(recs))
	for _, id := range order {
		a := byAgent[id]
		role := "main"
		if a.child {
			role = "child"
		}
		fmt.Fprintf(&b, "  %-12s %-5s %-10s %4d req · in %s (cached %s) · out %s\n",
			id, role, a.purpose, a.calls, thousands(a.in), thousands(a.cached), thousands(a.out))
	}
	if len(recs) > n {
		recs = recs[len(recs)-n:]
	}
	fmt.Fprintf(&b, "last %d requests:\n", len(recs))
	for _, r := range recs {
		fmt.Fprintf(&b, "  %s %-10s #%d %-7s in %8s · cached %8s · write %7s · out %6s · %5dms",
			r.Time.Local().Format("15:04:05"), r.Purpose, r.Attempt, r.Status,
			thousands(r.TotalInput()), thousands(r.CacheRead), thousands(r.CacheWrite), thousands(r.Output), r.LatencyMS)
		if r.TTFTMS > 0 {
			fmt.Fprintf(&b, " (ttft %dms)", r.TTFTMS)
		}
		b.WriteString("\n")
	}
	return b.String()
}

// thousands formats n with thin separators (12,345).
func thousands(n int) string {
	s := fmt.Sprint(n)
	neg := strings.HasPrefix(s, "-")
	if neg {
		s = s[1:]
	}
	for i := len(s) - 3; i > 0; i -= 3 {
		s = s[:i] + "," + s[i:]
	}
	if neg {
		return "-" + s
	}
	return s
}
