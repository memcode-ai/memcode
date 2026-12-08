package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/memcode-ai/memcode/internal/llm"
	"github.com/memcode-ai/memcode/internal/store"
	"github.com/memcode-ai/memcode/internal/wire"
)

func use(id, name, input string) wire.Block {
	return wire.Block{Type: "tool_use", ID: id, Name: name, Input: json.RawMessage(input)}
}

func result(id, content string, isErr bool) wire.Block {
	return wire.Block{Type: "tool_result", ToolUseID: id, Content: content, IsError: isErr}
}

// fixture: one user turn; an explore whose report names a.go; the parent then
// reads a.go twice (one duplicate, one re-read after explore), runs tests twice
// with no edit between, fails the same command twice, edits, and re-reads.
func fixtureMessages() []wire.Message {
	a := func(bs ...wire.Block) wire.Message { return wire.Message{Role: "assistant", Blocks: bs} }
	u := func(bs ...wire.Block) wire.Message { return wire.Message{Role: "user", Blocks: bs} }
	return []wire.Message{
		u(wire.TextBlock("fix the selector")),
		a(use("1", "explore", `{"question":"where is the selector"}`)),
		u(result("1", "The selector lives in internal/vxui/a.go and is drawn by b.go.", false)),
		a(use("2", "read_file", `{"path":"internal/vxui/a.go"}`)),
		u(result("2", "package vxui", false)),
		a(use("3", "read_file", `{"path":"internal/vxui/a.go"}`)),
		u(result("3", "package vxui", false)),
		a(use("4", "bash", `{"command":"go test ./internal/vxui"}`)),
		u(result("4", "ok", false)),
		a(use("5", "bash", `{"command":"go test ./internal/vxui"}`)),
		u(result("5", "ok", false)),
		a(use("6", "bash", `{"command":"make lint"}`)),
		u(result("6", "boom", true)),
		a(use("7", "bash", `{"command":"make lint"}`)),
		u(result("7", "boom", true)),
		a(use("8", "edit_file", `{"path":"internal/vxui/a.go","old_string":"x","new_string":"y"}`)),
		u(result("8", "ok", false)),
		a(use("9", "read_file", `{"path":"internal/vxui/a.go"}`)),
		u(result("9", "package vxui", false)),
		a(wire.TextBlock("done")),
	}
}

func writeFixture(t *testing.T, withUsage bool) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "sess_fix")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	b, _ := json.Marshal(map[string]any{"session_id": "sess_fix", "messages": fixtureMessages()})
	if err := os.WriteFile(filepath.Join(dir, "messages.json"), b, 0o644); err != nil {
		t.Fatal(err)
	}
	t0 := time.Date(2026, 12, 7, 10, 0, 0, 0, time.UTC)
	ev := `{"ts":"` + t0.Format(time.RFC3339) + `","kind":"session_started"}` + "\n" +
		`{"ts":"` + t0.Add(100*time.Second).Format(time.RFC3339) + `","kind":"session_finished"}` + "\n"
	_ = os.WriteFile(filepath.Join(dir, "events.jsonl"), []byte(ev), 0o644)
	if withUsage {
		f, _ := os.Create(filepath.Join(dir, "usage.jsonl"))
		enc := json.NewEncoder(f)
		recs := []llm.UsageRecord{
			{Purpose: "main_loop", Agent: "ag_main", Input: 1000, CacheRead: 9000, Output: 100, Reasoning: 40, LatencyMS: 2000, Status: "ok"},
			{Purpose: "main_loop", Agent: "ag_main", Input: 500, CacheRead: 11000, CacheWrite: 500, Output: 50, LatencyMS: 3000, Status: "retried"},
			{Purpose: "main_loop", Agent: "ag_main", Input: 200, CacheRead: 11500, Output: 60, LatencyMS: 1000, Status: "ok"},
			{Purpose: "explore", Agent: "ag_child", ParentAgent: "ag_main", Input: 3000, Output: 300, LatencyMS: 4000, Status: "ok"},
			{Purpose: "classify", Agent: "ag_main", Input: 800, Output: 5, LatencyMS: 500, Status: "ok"},
		}
		for _, r := range recs {
			_ = enc.Encode(r)
		}
		f.Close()
	}
	return dir
}

func TestAnalyzeTranscriptPatterns(t *testing.T) {
	r, err := Analyze(writeFixture(t, false), nil)
	if err != nil {
		t.Fatal(err)
	}
	if r.Source != "reconstructed" || r.UserTurns != 1 || r.MainRequests != 10 {
		t.Fatalf("source %q turns %d main %d", r.Source, r.UserTurns, r.MainRequests)
	}
	if r.DupReads != 1 {
		t.Errorf("duplicate reads = %d, want 1 (the post-edit re-read is legitimate)", r.DupReads)
	}
	if r.ParentReReads != 1 || r.ExploreCalls != 1 {
		t.Errorf("explore %d, parent re-reads %d, want 1/1", r.ExploreCalls, r.ParentReReads)
	}
	if r.TestReruns != 1 {
		t.Errorf("test re-runs without edit = %d, want 1", r.TestReruns)
	}
	if r.RepeatedFails != 1 {
		t.Errorf("repeated identical failures = %d, want 1", r.RepeatedFails)
	}
	if r.PeakInput < fixedOverheadTokens || r.AvgInput <= 0 {
		t.Errorf("reconstructed sizes avg %d peak %d", r.AvgInput, r.PeakInput)
	}
}

func TestAnalyzeUsageExact(t *testing.T) {
	gather := []store.Event{{Kind: "gather_summary", Payload: json.RawMessage(`{"session_id":"sess_fix","repeats":{"a.go":3}}`)}}
	r, err := Analyze(writeFixture(t, true), gather)
	if err != nil {
		t.Fatal(err)
	}
	if r.Source != "usage.jsonl" || r.Requests != 5 || r.MainRequests != 3 {
		t.Fatalf("source %q requests %d main %d", r.Source, r.Requests, r.MainRequests)
	}
	if r.CumInput != 10000+12000+11700+3000+800 || r.PeakInput != 12000 || r.AvgInput != (10000+12000+11700)/3 {
		t.Errorf("cum %d peak %d avg %d", r.CumInput, r.PeakInput, r.AvgInput)
	}
	if r.CacheRead != 31500 || r.Uncached != 5500 || r.Retries != 1 || r.SideOverhead != 800 || r.ExploreInput != 3000 {
		t.Errorf("cache %d uncached %d retries %d side %d explore %d", r.CacheRead, r.Uncached, r.Retries, r.SideOverhead, r.ExploreInput)
	}
	if r.InferenceMS != 10500 || r.WallMS != 100000 {
		t.Errorf("inference %d wall %d", r.InferenceMS, r.WallMS)
	}
	if r.GatherRepeats != 2 {
		t.Errorf("gather repeats %d, want 2", r.GatherRepeats)
	}
}

func TestCompositionSplitsProseToolsAndReasoning(t *testing.T) {
	c := composition([]wire.Message{
		{Role: "user", Blocks: []wire.Block{wire.TextBlock("abcd")}},
		{Role: "assistant", Blocks: []wire.Block{{Type: "thinking", Thinking: "hm", Signature: "SIGSIG"}, wire.TextBlock("ok"),
			use("1", "read_file", `{}`)}},
		{Role: "user", Blocks: []wire.Block{result("1", "0123456789", false), result("2", "[offloaded — x]", false)}},
	})
	if c["user_text"] != 4 || c["assistant_text"] != 2 || c["thinking_text"] != 2 || c["reasoning_state_opaque"] != 6 ||
		c["tool_results_inline"] != 10 || c["tool_results_offloaded_pointers"] == 0 || c["tool_calls"] != len("read_file")+2 {
		t.Fatalf("composition = %v", c)
	}
}

// The authorization judge is its own line (purpose authorize, or a classify
// record whose mode is authorize), and prompts are counted by cause.
func TestJudgeAndPromptCauses(t *testing.T) {
	dir := t.TempDir()
	usage := `{"ts":"2026-12-08T00:00:00Z","purpose":"authorize","mode":"authorize","input":300,"output":20,"latency_ms":900,"status":"ok"}
{"ts":"2026-12-08T00:00:01Z","purpose":"classify","mode":"authorize","input":200,"output":10,"latency_ms":700,"status":"ok"}
{"ts":"2026-12-08T00:00:02Z","purpose":"classify","mode":"turn_intent","input":100,"output":5,"latency_ms":300,"status":"ok"}
`
	evs := `{"ts":"2026-12-08T00:00:00Z","kind":"approval","text":"git push origin main","decision":"approved"}
{"ts":"2026-12-08T00:00:01Z","kind":"approval","text":"rm -rf /tmp/x","decision":"denied"}
{"ts":"2026-12-08T00:00:02Z","kind":"approval","text":"go build ./...","decision":"approved"}
`
	os.WriteFile(filepath.Join(dir, "usage.jsonl"), []byte(usage), 0o644)
	os.WriteFile(filepath.Join(dir, "events.jsonl"), []byte(evs), 0o644)
	r, err := Analyze(dir, nil)
	if err != nil {
		t.Fatal(err)
	}
	if r.JudgeCalls != 2 || r.JudgeTokens != 530 || r.JudgeLatencyMS != 1600 {
		t.Errorf("judge calls %d tokens %d latency %d", r.JudgeCalls, r.JudgeTokens, r.JudgeLatencyMS)
	}
	if r.Prompts != 3 || r.PromptCauses["vcsRemote"] != 1 || r.PromptCauses["catastrophic"] != 1 || r.PromptCauses["medium"] != 1 {
		t.Errorf("prompts %d causes %v", r.Prompts, r.PromptCauses)
	}
}
