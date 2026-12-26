package engine

import (
	"strings"

	"github.com/memcode-ai/memcode/engine/wire"
)

// AppendUserTurn adds a user turn. A history that already ends on a user
// message (tool results, or an interrupted turn) takes the new blocks into it,
// so roles keep alternating.
func AppendUserTurn(msgs []wire.Message, blocks []wire.Block) []wire.Message {
	if n := len(msgs); n > 0 && msgs[n-1].Role == "user" {
		merged := append(append([]wire.Block(nil), msgs[n-1].Blocks...), blocks...)
		msgs[n-1] = wire.Message{Role: "user", Blocks: merged}
		return msgs
	}
	return append(msgs, wire.Message{Role: "user", Blocks: blocks})
}

// NonEmptyAssistant guarantees an assistant message has renderable content: an
// empty or all-blank-text block set becomes a single placeholder. A provider
// rejects an empty message on the NEXT turn, so one left in history would break
// the rest of the conversation.
func NonEmptyAssistant(blocks []wire.Block) []wire.Block {
	for _, b := range blocks {
		if b.Type != "text" || strings.TrimSpace(b.Text) != "" {
			return blocks
		}
	}
	return []wire.Block{{Type: "text", Text: "(no output)"}}
}
