package runtime

import (
	"bufio"
	"context"
	"encoding/json"
	"os"
	"strings"
	"testing"

	"github.com/memcode-ai/memcode/internal/agent/ledger"
	"github.com/memcode-ai/memcode/internal/llm"
	"github.com/memcode-ai/memcode/internal/store"
	"github.com/memcode-ai/memcode/internal/wire"
)

// A session with sub-agents: every finish event reports only its own calls, so
// the persisted sum equals the shared ledger (no child re-reporting the
// parent's cumulative spend), and usage.jsonl holds one line per request whose
// sum is the session total.
func TestSessionUsageNotDoubleCountedAndLogged(t *testing.T) {
	prov := &recordingProv{}
	s := policySession(t, prov)
	ctx := context.Background()
	s.setSessionID("sess_usage_parent")

	if _, err := s.runner.Complete(ctx, llm.MainLoop, wire.Request{Messages: []wire.Message{{Role: "user", Blocks: []wire.Block{wire.TextBlock("parent call")}}}}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.spawnAgent(ctx, AgentSpec{Task: "scout", ReadOnly: true, Purpose: llm.Explore}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.spawnAgent(ctx, AgentSpec{Task: "worker", ReadOnly: true}); err != nil {
		t.Fatal(err)
	}
	s.emitSessionFinished(ctx, map[string]any{"interactive": true})

	evs, err := s.store.ListEvents(ctx, store.EventFilter{Kinds: []string{"agent_session_finished", "agent_session_started"}})
	if err != nil {
		t.Fatal(err)
	}
	shared := s.runner.Ledger().Total()
	sum := ledger.SummarizePersistedCache(evs)
	if sum.Total.In != shared.In || sum.Total.Out != shared.Out {
		t.Fatalf("persisted sum in=%d out=%d, shared ledger in=%d out=%d — a child re-reported shared spend",
			sum.Total.In, sum.Total.Out, shared.In, shared.Out)
	}
	if sum.Sessions != 3 {
		t.Fatalf("finished sessions = %d, want 3 (parent, scout, worker)", sum.Sessions)
	}
	// the worker's own session links back to the parent
	var linked bool
	for _, ev := range evs {
		var p map[string]any
		_ = json.Unmarshal(ev.Payload, &p)
		if p["parent_session_id"] == "sess_usage_parent" && ev.Kind == "agent_session_finished" {
			linked = true
		}
	}
	if !linked {
		t.Fatal("worker finish event carries no parent_session_id")
	}

	f, err := os.Open(UsageLogPath(s.root, "sess_usage_parent"))
	if err != nil {
		t.Fatalf("usage.jsonl not written: %v", err)
	}
	defer f.Close()
	var n, in int
	purposes := map[string]int{}
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		var rec llm.UsageRecord
		if err := json.Unmarshal(sc.Bytes(), &rec); err != nil {
			t.Fatal(err)
		}
		n++
		in += rec.Input
		purposes[rec.Purpose]++
	}
	if n != shared.Calls || in != shared.In {
		t.Fatalf("usage.jsonl %d lines / in %d, ledger %d calls / in %d", n, in, shared.Calls, shared.In)
	}
	if purposes[string(llm.Explore)] == 0 || purposes[string(llm.Agent)] == 0 {
		t.Fatalf("purposes = %v, want explore and agent attributed", purposes)
	}

	rep := s.ContextReport(ctx, false, true)
	for _, want := range []string{"requests: ", "sub-agents", "per agent (usage.jsonl", "last ", "explore"} {
		if !strings.Contains(rep, want) {
			t.Fatalf("/context --detail missing %q:\n%s", want, rep)
		}
	}
}
