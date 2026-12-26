package engine

import "strings"

// maxToolLeakRounds bounds the re-prompts for a tool call that arrived as text.
const maxToolLeakRounds = 3

// toolLeakNudge follows the model's own failed turn, so it sees what happened.
const toolLeakNudge = "Your previous turn's tool call came through as PLAIN TEXT, not an actual tool call — " +
	"I received the literal `<tool_call>…<arg_key>…<arg_value>…` markup in your message, so NOTHING was " +
	"executed. Re-issue that SAME call as a REAL tool call via the tool-calling mechanism; do NOT write the " +
	"`<tool_call>`/`<arg_key>`/`<arg_value>` tags as text. Make exactly the one call you intended."

// detectLeakedToolCall reports the tool name when an assistant turn carries a
// GLM-style tool-call envelope ("<tool_call>NAME<arg_key>…") as plain text
// instead of a parsed tool_use. Without recovery the loop sees no tool call and
// the turn dead-ends. It returns "" when there is no leak.
func detectLeakedToolCall(text string) string {
	i := strings.Index(text, "<tool_call>")
	if i < 0 {
		return ""
	}
	rest := text[i+len("<tool_call>"):]
	k := strings.Index(rest, "<arg_key>")
	if k < 0 {
		return "" // "<tool_call>" alone isn't the envelope
	}
	name := strings.TrimSpace(rest[:k])
	if name == "" || len(name) > 64 {
		return "tool"
	}
	return name
}
