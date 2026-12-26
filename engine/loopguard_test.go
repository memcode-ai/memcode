package engine

import (
	"encoding/json"
	"fmt"
	"testing"
	"time"

	"github.com/memcode-ai/memcode/engine/wire"
)

// The guard tolerates productive repetition: a command polled until its
// output changes, and a fix-test cycle whose results differ, never trip it.
func TestLoopGuardAllowsProductiveRepetition(t *testing.T) {
	var g LoopGuard
	use := []wire.Block{{Type: "tool_use", Name: "bash", Input: json.RawMessage(`{"command":"go test ./..."}`)}}
	for i := 0; i < 500; i++ {
		res := []wire.Block{{Type: "tool_result", Content: fmt.Sprintf("FAIL: %d remaining", 500-i), IsError: true}}
		if v, why := g.Observe(use, res); v != LoopOK {
			t.Fatalf("iteration %d tripped: %s", i, why)
		}
	}
}

// A repeating failure (same call, same error) is caught well before the old caps.
func TestLoopGuardRepeatedFailure(t *testing.T) {
	var g LoopGuard
	use := []wire.Block{{Type: "tool_use", Name: "edit_file", Input: json.RawMessage(`{"path":"x","old_string":"nope"}`)}}
	res := []wire.Block{{Type: "tool_result", Content: "old_string not found", IsError: true}}
	var verdicts []LoopVerdict
	for i := 0; i < 2*FailedRepeatLimit; i++ {
		v, _ := g.Observe(use, res)
		verdicts = append(verdicts, v)
	}
	if verdicts[FailedRepeatLimit-1] != LoopNudge || verdicts[2*FailedRepeatLimit-1] != LoopStop {
		t.Fatalf("verdicts = %v", verdicts)
	}
}

// Monitoring is judged by elapsed time: a slow check (a poll, a build, a
// test run) that returns the same output 200 times inside 25 minutes is
// waiting, not looping. Only after a long unchanged span is it nudged, then
// stopped.
func TestLoopGuardPollingIsTimeBased(t *testing.T) {
	var g LoopGuard
	use := []wire.Block{{Type: "tool_use", ID: "p", Name: "bash", Input: json.RawMessage(`{"command":"sleep 7; gh run view 42 --json status"}`)}}
	res := []wire.Block{{Type: "tool_result", ToolUseID: "p", Content: `{"status":"in_progress"}`}}
	now := time.Now()
	for i := 0; i < 200; i++ {
		now = now.Add(7 * time.Second)
		if v, why := g.ObserveBatch(use, res, Batch{Duration: 7 * time.Second, Now: now}); v != LoopOK {
			t.Fatalf("poll %d (%.0f min) flagged: %s", i, now.Sub(now.Add(-time.Duration(i)*7*time.Second)).Minutes(), why)
		}
	}
	now = now.Add(PollNudgeAfter)
	if v, _ := g.ObserveBatch(use, res, Batch{Duration: 7 * time.Second, Now: now}); v != LoopNudge {
		t.Fatalf("unchanged for >30m: verdict %v, want nudge", v)
	}
	now = now.Add(PollStopAfter)
	if v, _ := g.ObserveBatch(use, res, Batch{Duration: 7 * time.Second, Now: now}); v != LoopStop {
		t.Fatalf("unchanged for >2h after the nudge: verdict %v, want stop", v)
	}
}

// Fast identical calls (no waiting) are still a spin and are caught quickly.
func TestLoopGuardFastSpinIsCaught(t *testing.T) {
	var g LoopGuard
	use := []wire.Block{{Type: "tool_use", ID: "r", Name: "read_file", Input: json.RawMessage(`{"path":"a"}`)}}
	res := []wire.Block{{Type: "tool_result", ToolUseID: "r", Content: "same"}}
	var got []LoopVerdict
	now := time.Now()
	for i := 0; i < 2*IdenticalRepeatLimit; i++ {
		now = now.Add(50 * time.Millisecond)
		v, _ := g.ObserveBatch(use, res, Batch{Duration: 20 * time.Millisecond, Now: now})
		got = append(got, v)
	}
	if got[IdenticalRepeatLimit-1] != LoopNudge || got[2*IdenticalRepeatLimit-1] != LoopStop {
		t.Fatalf("verdicts = %v", got)
	}
}

// Verification after a state change is not a repeat: test → edit → test with
// the same failing output (a fix that didn't take yet) never trips the guard.
func TestLoopGuardStateChangeResetsEvidence(t *testing.T) {
	var g LoopGuard
	test := []wire.Block{{Type: "tool_use", ID: "t", Name: "bash", Input: json.RawMessage(`{"command":"go test ./..."}`)}}
	fail := []wire.Block{{Type: "tool_result", ToolUseID: "t", Content: "FAIL TestX", IsError: true}}
	for i := 0; i < 50; i++ {
		edit := []wire.Block{{Type: "tool_use", ID: "e", Name: "edit_file", Input: json.RawMessage(fmt.Sprintf(`{"path":"x.go","old_string":"a%d","new_string":"a%d"}`, i, i+1))}}
		editOK := []wire.Block{{Type: "tool_result", ToolUseID: "e", Content: "ok"}}
		if v, why := g.ObserveBatch(edit, editOK, Batch{Mutated: true}); v != LoopOK {
			t.Fatalf("edit %d flagged: %s", i, why)
		}
		if v, why := g.ObserveBatch(test, fail, Batch{}); v != LoopOK {
			t.Fatalf("re-test %d after an edit flagged: %s", i, why)
		}
	}
}
