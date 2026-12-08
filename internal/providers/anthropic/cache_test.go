package anthropic

import (
	"encoding/json"
	"testing"

	"github.com/memcode-ai/memcode/internal/wire"
)

func TestBuildWireCacheBreakpoints(t *testing.T) {
	r := wire.Request{
		System: "you are memcode",
		Tools: []wire.ToolDef{
			{Name: "read_file", Description: "read"},
			{Name: "bash", Description: "run"},
		},
		Messages: []wire.Message{
			{Role: "user", Blocks: []wire.Block{{Type: "text", Text: "hi"}}},
			{Role: "assistant", Blocks: []wire.Block{
				{Type: "text", Text: "thinking"},
				{Type: "tool_use", ID: "t1", Name: "bash"},
			}},
		},
	}
	w := buildWire(r, 4096, false, "")

	// System becomes a cache-marked text block array.
	sys, ok := w.System.([]sysBlock)
	if !ok || len(sys) != 1 || sys[0].CacheControl == nil || sys[0].Text != "you are memcode" {
		t.Fatalf("system not a cached block: %#v", w.System)
	}
	// Only the LAST tool carries cache_control.
	if w.Tools[0].CacheControl != nil || w.Tools[len(w.Tools)-1].CacheControl == nil {
		t.Fatalf("cache_control must be on last tool only: %#v", w.Tools)
	}
	// Only the last block of the last message carries cache_control.
	lastMsg := w.Messages[len(w.Messages)-1]
	if lastMsg.Blocks[0].CacheControl != nil || lastMsg.Blocks[len(lastMsg.Blocks)-1].CacheControl == nil {
		t.Fatalf("cache_control must be on the last block of the last message only: %#v", lastMsg.Blocks)
	}

	// CRITICAL: the caller's structs must be untouched (no in-place mutation).
	if r.Tools[len(r.Tools)-1].CacheControl != nil {
		t.Fatal("buildWire mutated the caller's tools slice")
	}
	if r.Messages[len(r.Messages)-1].Blocks[1].CacheControl != nil {
		t.Fatal("buildWire mutated the caller's message blocks")
	}

	// And it must serialize to the documented JSON shape — the stable doctrine block
	// carries the 1h breakpoint (it's byte-identical across turns; see the volatile-split test).
	b, _ := json.Marshal(w.System)
	if got := string(b); got != `[{"type":"text","text":"you are memcode","cache_control":{"type":"ephemeral","ttl":"1h"}}]` {
		t.Fatalf("system JSON = %s", got)
	}
}

// With no user message to carry it, the volatile facts ride as a SECOND, uncached
// system block AFTER the stable one, so a fact change never busts the doctrine prefix.
func TestBuildWireSplitsVolatileSystem(t *testing.T) {
	r := wire.Request{System: "DOCTRINE", SystemVolatile: "[voice — tone only] be playful"}
	w := buildWire(r, 4096, false, "")
	sys, ok := w.System.([]sysBlock)
	if !ok || len(sys) != 2 {
		t.Fatalf("system should split into stable + volatile blocks, got %#v", w.System)
	}
	if sys[0].Text != "DOCTRINE" || sys[0].CacheControl == nil || sys[0].CacheControl.TTL != "1h" {
		t.Fatalf("stable block must be the doctrine with a 1h breakpoint: %#v", sys[0])
	}
	if sys[1].Text != "[voice — tone only] be playful" || sys[1].CacheControl != nil {
		t.Fatalf("volatile block must follow uncached: %#v", sys[1])
	}
	// No volatile → a single cached block (unchanged behaviour).
	if w := buildWire(wire.Request{System: "DOCTRINE"}, 4096, false, ""); len(w.System.([]sysBlock)) != 1 {
		t.Fatalf("no volatile → single system block, got %#v", w.System)
	}
}

func TestBuildWireEmpty(t *testing.T) {
	w := buildWire(wire.Request{}, 4096, false, "")
	if w.System != nil || len(w.Tools) != 0 || len(w.Messages) != 0 {
		t.Fatalf("empty request should stay empty: %#v", w)
	}
}

// The OAuth/Claude-Code path emits the identity as its OWN leading system block,
// verbatim and uncached, ahead of the doctrine. Anthropic's OAuth filter rejects
// the request (bare rate_limit_error) unless system[0] is EXACTLY the identity
// string — fusing it onto the doctrine block was the whole bug.
func TestBuildWireOAuthIdentityIsOwnBlock(t *testing.T) {
	r := wire.Request{System: "DOCTRINE", SystemVolatile: "[voice] playful"}
	w := buildWire(r, 4096, false, claudeCodeSystemPrefix)
	sys, ok := w.System.([]sysBlock)
	if !ok || len(sys) != 4 {
		t.Fatalf("oauth system should be identity + clarification + doctrine + volatile, got %#v", w.System)
	}
	if sys[0].Text != claudeCodeSystemPrefix || sys[0].CacheControl != nil {
		t.Fatalf("system[0] must be the identity VERBATIM and uncached: %#v", sys[0])
	}
	if sys[1].Text != claudeCodeIdentityClarification || sys[1].CacheControl != nil {
		t.Fatalf("system[1] must be the identity clarification, uncached: %#v", sys[1])
	}
	if sys[2].Text != "DOCTRINE" || sys[2].CacheControl == nil || sys[2].CacheControl.TTL != "1h" {
		t.Fatalf("system[2] must be the doctrine carrying the 1h breakpoint: %#v", sys[2])
	}
	// Identity-only (e.g. a classifier call with no doctrine) → identity + clarification.
	if w := buildWire(wire.Request{}, 4096, false, claudeCodeSystemPrefix); len(w.System.([]sysBlock)) != 2 {
		t.Fatalf("identity-only → identity + clarification blocks, got %#v", w.System)
	}
}

// In a conversation the volatile suffix rides AFTER the history breakpoint, as the
// last (uncached) block of the final user message — never in the system prompt,
// where it preceded the whole history and a change re-wrote all of it. Two requests
// that differ only in volatile text therefore share a byte-identical prefix through
// the conversation breakpoint, and the caller's history is never mutated.
func TestBuildWireVolatileAfterHistoryKeepsPrefixStable(t *testing.T) {
	hist := []wire.Message{
		{Role: "user", Blocks: []wire.Block{wire.TextBlock("fix it")}},
		{Role: "assistant", Blocks: []wire.Block{{Type: "tool_use", ID: "t1", Name: "read_file", Input: json.RawMessage(`{}`)}}},
		{Role: "user", Blocks: []wire.Block{{Type: "tool_result", ToolUseID: "t1", Content: "body"}}},
	}
	a := buildWire(wire.Request{System: "DOCTRINE", SystemVolatile: "room: repair", Messages: hist}, 4096, false, "")
	b := buildWire(wire.Request{System: "DOCTRINE", SystemVolatile: "room: explain", Messages: hist}, 4096, false, "")
	if sys := a.System.([]sysBlock); len(sys) != 1 || sys[0].Text != "DOCTRINE" {
		t.Fatalf("system must be the doctrine alone, got %#v", a.System)
	}
	last := a.Messages[len(a.Messages)-1].Blocks
	if len(last) != 2 || last[0].Type != "tool_result" || last[0].CacheControl == nil ||
		last[1].Text != "room: repair" || last[1].CacheControl != nil {
		t.Fatalf("final message must be [tool_result + breakpoint, volatile uncached], got %#v", last)
	}
	prefix := func(w wireRequest) string {
		m := w.Messages
		cut := make([]wire.Message, len(m))
		copy(cut, m)
		lb := cut[len(cut)-1].Blocks
		cut[len(cut)-1].Blocks = lb[:len(lb)-1] // everything up to and including the breakpoint
		j, _ := json.Marshal(struct {
			S any
			T any
			M any
		}{w.System, w.Tools, cut})
		return string(j)
	}
	if prefix(a) != prefix(b) {
		t.Fatal("a volatile change altered the cached prefix")
	}
	if len(hist[2].Blocks) != 1 || hist[2].Blocks[0].CacheControl != nil {
		t.Fatalf("caller history mutated: %#v", hist[2].Blocks)
	}
}

// Session-scoped context stays in the cached prefix (an uncached system block
// before the history, covered by the conversation breakpoint); only the small
// per-turn volatile half trails the history.
func TestBuildWireSessionContextStaysInPrefix(t *testing.T) {
	hist := []wire.Message{{Role: "user", Blocks: []wire.Block{wire.TextBlock("hi")}}}
	w := buildWire(wire.Request{System: "DOCTRINE", SystemSession: "MEMCODE.md rules", SystemVolatile: "[today]", Messages: hist}, 100, false, "")
	sys := w.System.([]sysBlock)
	if len(sys) != 2 || sys[1].Text != "MEMCODE.md rules" || sys[1].CacheControl != nil {
		t.Fatalf("system = %#v", sys)
	}
	last := w.Messages[0].Blocks
	if len(last) != 2 || last[1].Text != "[today]" {
		t.Fatalf("volatile must trail the history: %#v", last)
	}
}
