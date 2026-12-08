package runtime

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"sync"

	"github.com/memcode-ai/memcode/internal/events"
)

// permdecision.go — every shell permission decision, recorded: which layer
// decided (deny, rule, sandboxed, judge, prompt, …), what matched, why no
// rule did, whether the judge ran. Emitted as a KindNote "permission_decision"
// (command HEAD only — never arguments) and tallied for /context --detail.

// permDecision is one gateCommand outcome.
type permDecision struct {
	Layer        string // deny | rule | recoverable | sandboxed | judge | mode | prompt
	Rule         string // matched rule (or deny pattern)
	Grant        int    // standing grant the judge cited
	NoRule       string // why no remembered rule covered it
	Judge        bool   // the authorization judge ran
	Allowed      bool
	Risk         string
	Catastrophic bool
	Caps         []string
	Head         string
	Outside      bool
	Contained    bool
}

type decisionKey struct{}

func withDecision(ctx context.Context, d *permDecision) context.Context {
	return context.WithValue(ctx, decisionKey{}, d)
}

func decisionFrom(ctx context.Context) *permDecision {
	d, _ := ctx.Value(decisionKey{}).(*permDecision)
	return d
}

// permStats tallies decisions for the session.
type permStats struct {
	mu      sync.Mutex
	prompts int
	judge   int
	byLayer map[string]int // allowed without a prompt, by layer
	denied  int
}

func (p *permStats) add(d *permDecision) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.byLayer == nil {
		p.byLayer = map[string]int{}
	}
	if d.Judge {
		p.judge++
	}
	switch {
	case d.Layer == "prompt":
		p.prompts++
	case d.Allowed:
		p.byLayer[d.Layer]++
	default:
		p.denied++
	}
}

// line renders the /context --detail permissions line.
func (p *permStats) line() string {
	p.mu.Lock()
	defer p.mu.Unlock()
	var parts []string
	keys := make([]string, 0, len(p.byLayer))
	for k := range p.byLayer {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		parts = append(parts, fmt.Sprintf("%s %d", k, p.byLayer[k]))
	}
	auto := "none"
	if len(parts) > 0 {
		auto = strings.Join(parts, " · ")
	}
	return fmt.Sprintf("permissions: %d prompts · %d judge calls · %d refused · allowed without asking: %s\n",
		p.prompts, p.judge, p.denied, auto)
}

// recordDecision emits the decision note and tallies it.
func (s *Session) recordDecision(ctx context.Context, d *permDecision) {
	s.perms.add(d)
	payload := map[string]any{
		"note": "permission_decision", "layer": d.Layer, "allowed": d.Allowed,
		"judge": d.Judge, "risk": d.Risk, "catastrophic": d.Catastrophic,
		"caps": d.Caps, "head": d.Head, "outside_sandbox": d.Outside, "contained": d.Contained,
	}
	if d.Rule != "" {
		payload["rule"] = d.Rule
	}
	if d.Grant > 0 {
		payload["grant_id"] = d.Grant
	}
	if d.NoRule != "" && d.Layer != "rule" {
		payload["no_rule"] = d.NoRule
	}
	s.emit(ctx, events.KindNote, payload)
}
