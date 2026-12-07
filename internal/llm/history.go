package llm

import (
	"strings"

	"github.com/memcode-ai/memcode/catalog"
	"github.com/memcode-ai/memcode/internal/wire"
)

// scrubForeignThinking drops thinking/redacted_thinking blocks FOREIGN to the
// serving vendor: a /model switch (or history from an older session) can
// otherwise replay one vendor's
// reasoning into another vendor's request — a hard 400. Per-block and
// ID-aware, matching the adapters' own wire hygiene: OpenAI reasoning items
// carry "rs_" ids and survive an openai serve; Anthropic thinking blocks
// (no "rs_" prefix) survive an anthropic serve; every other vendor has no
// reasoning round-trip, so all thinking is dropped there. Copy-on-write:
// shared history slices are never mutated.
func scrubForeignThinking(req *wire.Request, servingLabel string) {
	vendor := catalog.ModelVendor(servingLabel)
	drop := func(b wire.Block) bool {
		if b.Type != "thinking" && b.Type != "redacted_thinking" {
			return false
		}
		openaiNative := strings.HasPrefix(b.ID, "rs_")
		switch vendor {
		case "anthropic":
			return openaiNative
		case "openai":
			return !openaiNative
		default:
			return true
		}
	}
	for i := range req.Messages {
		m := &req.Messages[i]
		if m.Role != "assistant" {
			continue
		}
		dirty := false
		for _, b := range m.Blocks {
			if drop(b) {
				dirty = true
				break
			}
		}
		if !dirty {
			continue
		}
		kept := make([]wire.Block, 0, len(m.Blocks))
		for _, b := range m.Blocks {
			if drop(b) {
				continue
			}
			kept = append(kept, b)
		}
		m.Blocks = kept
	}
}

// dropEmptyAssistant removes assistant messages that would reach the vendor
// with nothing in them: no text, no tool call, no reasoning block. A failed or
// empty turn could leave one in the history (the 503'd Carbon turn,
// 2026-11-27), or scrubForeignThinking could empty one by stripping another
// vendor's reasoning, and every later request then failed with "assistant
// message has no content" on every model. Dropping it is lossless: there was
// nothing to say. Consecutive user turns are accepted by every vendor.
func dropEmptyAssistant(req *wire.Request) {
	empty := 0
	for _, m := range req.Messages {
		if m.Role == "assistant" && !hasContent(m) {
			empty++
		}
	}
	if empty == 0 {
		return
	}
	// A NEW slice: req.Messages shares its backing array with the session's
	// own history, which must not be rewritten under it.
	kept := make([]wire.Message, 0, len(req.Messages)-empty)
	for _, m := range req.Messages {
		if m.Role == "assistant" && !hasContent(m) {
			continue
		}
		kept = append(kept, m)
	}
	req.Messages = kept
}

func hasContent(m wire.Message) bool {
	for _, b := range m.Blocks {
		switch b.Type {
		case "text":
			if strings.TrimSpace(b.Text) != "" {
				return true
			}
		default: // tool_use, thinking, redacted_thinking, images, documents
			return true
		}
	}
	return false
}
