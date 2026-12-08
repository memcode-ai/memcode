// Package compaction is the PURE, testable core of in-session context compaction:
// deciding WHERE to cut a running conversation and rendering the cut-off part into
// a plain transcript for an Anthropic summarizer. It owns no model call and no I/O
// — the runtime orchestrates those — so the load-bearing invariant (never split a
// tool_use from its tool_result) can be proven in isolation.
//
// The doctrine (three layers — hot raw turns / warm summary / cold session log)
// lives in COMPACTION.md. This package implements the warm layer's mechanics.
package compaction

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"strings"
	"sync"

	"github.com/memcode-ai/memcode/internal/textutil"
	"github.com/memcode-ai/memcode/internal/wire"
)

// charsPerToken is the baseline prose heuristic (~4 chars/token). Dense code,
// JSON, hex digests, and opaque reasoning signatures tokenize more densely and
// are weighted accordingly in EstimateTextTokens / EstimateBlockTokens.
const charsPerToken = 4

var toolSchemaTokCache sync.Map // "name:descLen" → int tokens

// EstimateTextTokens estimates the token count of s, weighting punctuation-heavy
// code/JSON/hex and multibyte runes more densely than plain English prose while
// keeping ordinary letter runs at ~4 chars/token.
func EstimateTextTokens(s string) int {
	n := len(s)
	if n == 0 {
		return 0
	}
	// Sample up to 4KB to classify token density in O(1) for huge strings.
	sample := s
	if len(sample) > 4096 {
		sample = sample[:2048] + sample[len(sample)-2048:]
	}
	denseBytes := 0
	nonASCII := 0
	digits := 0
	for i := 0; i < len(sample); i++ {
		b := sample[i]
		switch {
		case b >= 0x80:
			nonASCII++
		case b >= '0' && b <= '9':
			digits++
		case (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') || b == ' ':
			// standard prose byte
		default:
			denseBytes++
		}
	}
	sl := len(sample)
	// Hex/numeric/JSON/code strings average ~2.5-3.0 bytes/token on BPE tokenizers.
	if sl > 0 && (denseBytes*4 >= sl || (digits*3 >= sl && denseBytes+digits >= sl/2) || nonASCII*3 >= sl) {
		return (n*10 + 27) / 28 // ~2.8 bytes/token
	}
	if sl > 0 && (denseBytes*8 >= sl || digits*5 >= sl) {
		return (n*10 + 33) / 34 // ~3.4 bytes/token
	}
	return (n + charsPerToken - 1) / charsPerToken
}

// EstimateBlockTokens estimates the prompt tokens occupied by a single wire.Block,
// including reasoning history, provider-opaque thought signatures (Gemini Opaque),
// tool inputs, and nested multimodal ContentBlocks (images/PDFs even when Content
// also carries a short caption).
func EstimateBlockTokens(b wire.Block) int {
	tok := EstimateTextTokens(b.Text) +
		EstimateTextTokens(b.Content) +
		EstimateTextTokens(string(b.Input)) +
		EstimateTextTokens(b.Thinking)
	if len(b.Data) > 0 {
		// Redacted-thinking / opaque reasoning payload is base64-heavy (~2.6 bytes/token).
		tok += (len(b.Data)*10 + 25) / 26
	}
	if len(b.Signature) > 0 {
		// Gemini thoughtSignature & Anthropic thinking signature (~2.6 bytes/token).
		tok += (len(b.Signature)*10 + 25) / 26
	}
	if b.Source != nil && len(b.Source.Data) > 0 {
		tok += estimateMediaTokens(b.Type, len(b.Source.Data))
	}
	for _, cb := range b.ContentBlocks {
		if b.Content == "" {
			tok += EstimateTextTokens(cb.Text)
		}
		if cb.Source != nil && len(cb.Source.Data) > 0 {
			tok += estimateMediaTokens(cb.Type, len(cb.Source.Data))
		}
	}
	// Small per-block framing overhead (role/tool_use_id/JSON envelope).
	if b.Type == "tool_use" || b.Type == "tool_result" {
		tok += 8
	}
	return tok
}

func estimateMediaTokens(kind string, base64Len int) int {
	if kind == "document" {
		return max(base64Len/6, 1500)
	}
	return max(base64Len/8, 1200)
}

// EstimateToolTokens estimates the prompt tokens consumed by tool definitions,
// caching each definition's token estimate by a SHA-256 fingerprint of its
// complete definition (name, description, and canonical marshaled InputSchema).
func EstimateToolTokens(tools []wire.ToolDef) int {
	if len(tools) == 0 {
		return 0
	}
	total := 16 // tool-list framing
	for _, t := range tools {
		schema, _ := json.Marshal(t.InputSchema)
		h := sha256.New()
		h.Write([]byte(t.Name))
		h.Write([]byte{0})
		h.Write([]byte(t.Description))
		h.Write([]byte{0})
		h.Write(schema)
		key := h.Sum(nil)
		cacheKey := string(key)
		if v, ok := toolSchemaTokCache.Load(cacheKey); ok {
			total += v.(int)
			continue
		}
		tok := EstimateTextTokens(t.Name) + EstimateTextTokens(t.Description) + ((len(schema)*10 + 29) / 30) + 12
		toolSchemaTokCache.Store(cacheKey, tok)
		total += tok
	}
	return total
}

// EstimateRequestTokens estimates the total input prompt tokens of an already-composed
// wire.Request (system prompt + volatile system facts + tool schemas + messages).
func EstimateRequestTokens(req wire.Request) int {
	tok := EstimateTextTokens(req.System) + EstimateTextTokens(req.SystemSession) + EstimateTextTokens(req.SystemVolatile)
	tok += EstimateToolTokens(req.Tools)
	tok += EstimateTokens(req.Messages)
	return tok
}

// EstimateTokens approximates the prompt size of a message slice across all text,
// tool arguments/results, reasoning blocks, opaque signatures, and media blocks.
func EstimateTokens(messages []wire.Message) int {
	tok := 0
	for _, m := range messages {
		tok += 4 // per-message framing
		for _, b := range m.Blocks {
			tok += EstimateBlockTokens(b)
		}
	}
	return tok
}

// isTurnStart reports whether a message BEGINS a new user turn — a user message
// that carries author-written content (text/image/document), NOT a carrier of
// tool_result blocks (which belong to the assistant's prior turn). Turn starts are
// the ONLY safe split boundaries: everything between two of them is exactly one
// complete turn, so cutting there can never separate a tool_use from its result.
func isTurnStart(m wire.Message) bool {
	if m.Role != "user" {
		return false
	}
	for _, b := range m.Blocks {
		if b.Type == "tool_result" {
			continue
		}
		return true // any author-written block (text/image/document)
	}
	return false
}

// turnStarts returns the indices of every real user-turn boundary in order.
func turnStarts(messages []wire.Message) []int {
	var idx []int
	for i, m := range messages {
		if isTurnStart(m) {
			idx = append(idx, i)
		}
	}
	return idx
}

// Plan splits a conversation into a HEAD to summarize and a TAIL to keep verbatim,
// cutting at a user-turn boundary so the last keepRecent turns survive raw and no
// tool_use/tool_result pair is ever divided. ok is false when the session is still
// short enough that there's nothing worth compacting (≤ keepRecent turns).
func Plan(messages []wire.Message, keepRecent int) (head, tail []wire.Message, ok bool) {
	if keepRecent < 1 {
		keepRecent = 1
	}
	starts := turnStarts(messages)
	if len(starts) <= keepRecent {
		return nil, nil, false // not enough completed turns to compact yet
	}
	split := starts[len(starts)-keepRecent] // first index of the kept tail
	if split <= 0 {
		return nil, nil, false
	}
	return messages[:split], messages[split:], true
}

// PlanIntraTurn splits a single long tool-heavy turn at a verified tool-step
// boundary where all tool_use/tool_result IDs in head and tail are complete and
// self-contained (zero orphaned IDs on either side of the cut), keeping at least
// the last keepSteps closed assistant rounds verbatim.
func PlanIntraTurn(messages []wire.Message, keepSteps int) (head, tail []wire.Message, ok bool) {
	if keepSteps < 1 {
		keepSteps = 1
	}
	// Precompute where each tool_use ID is declared and where each tool_result
	// references it so a cut is accepted ONLY when every ID is closed within its
	// own partition.
	useIdx := map[string]int{}
	resIdx := map[string][]int{}
	for mi, m := range messages {
		for _, b := range m.Blocks {
			switch b.Type {
			case "tool_use":
				if b.ID != "" {
					useIdx[b.ID] = mi
				}
			case "tool_result":
				if b.ToolUseID != "" {
					resIdx[b.ToolUseID] = append(resIdx[b.ToolUseID], mi)
				}
			}
		}
	}

	validCut := func(cut int) bool {
		if cut <= 0 || cut >= len(messages) {
			return false
		}
		// Cut must start cleanly at an assistant turn following a user message, or at a user turn start.
		if !(messages[cut].Role == "assistant" && messages[cut-1].Role == "user") && !isTurnStart(messages[cut]) {
			return false
		}
		for id, uPos := range useIdx {
			rPositions := resIdx[id]
			if len(rPositions) == 0 {
				return false // incomplete/unmatched tool_use cannot be split safely
			}
			for _, rPos := range rPositions {
				if (uPos < cut) != (rPos < cut) {
					return false // cut separates tool_use from its tool_result
				}
			}
		}
		for id, rPositions := range resIdx {
			uPos, exists := useIdx[id]
			if !exists {
				return false
			}
			for _, rPos := range rPositions {
				if (uPos < cut) != (rPos < cut) {
					return false
				}
			}
		}
		return true
	}

	var splits []int
	for i := 2; i < len(messages); i++ {
		if validCut(i) {
			splits = append(splits, i)
		}
	}
	if len(splits) <= keepSteps {
		return nil, nil, false
	}
	cut := splits[len(splits)-keepSteps]
	return messages[:cut], messages[cut:], true
}

// CountTurns reports how many user-turn boundaries a message slice contains — used
// for the "summarized N earlier turns" telemetry and status line.
func CountTurns(messages []wire.Message) int {
	return len(turnStarts(messages))
}

// toolOutputClip caps how much of a single tool result survives into the
// transcript. Tool output (grep/test/build dumps) bloats fastest and matters least
// to the summary — clip it hard; the model keeps the gist, not the firehose.
const toolOutputClip = 220

// proseClip caps a single user/assistant text block. Generous — the actual prose
// of the conversation is what we most want the summarizer to see.
const proseClip = 4000

// Render flattens the head messages into a plain-text transcript for the
// summarizer. It is deliberately lossy in the safe direction: tool mechanics are
// reduced to a one-liner and tool output is clipped, while user/assistant prose is
// preserved nearly whole. The output carries NO doctrine — it is pure session
// content; the compaction prompt lives server-side.
func Render(messages []wire.Message) string {
	var b strings.Builder
	for _, m := range messages {
		for _, blk := range m.Blocks {
			switch blk.Type {
			case "text":
				if t := strings.TrimSpace(blk.Text); t != "" {
					who := "User"
					if m.Role == "assistant" {
						who = "Assistant"
					}
					fmt.Fprintf(&b, "%s: %s\n", who, clip(t, proseClip))
				}
			case "image", "document":
				fmt.Fprintf(&b, "User: [attached %s]\n", blk.Type)
			case "tool_use":
				fmt.Fprintf(&b, "Assistant called %s(%s)\n", blk.Name, clip(strings.TrimSpace(string(blk.Input)), toolOutputClip))
			case "tool_result":
				mark := "result"
				if blk.IsError {
					mark = "error"
				}
				if c := strings.TrimSpace(blk.Content); c != "" {
					clipped := clip(c, toolOutputClip)
					if art := ExtractArtifactPath(c); art != "" && !strings.Contains(clipped, art) {
						clipped += " [saved at " + art + "]"
					}
					fmt.Fprintf(&b, "  (%s: %s)\n", mark, clipped)
				}
			}
		}
	}
	return strings.TrimRight(b.String(), "\n")
}

// RenderBounded renders messages for the compactor and guarantees the resulting
// transcript stays within maxTokens (when maxTokens > 0) so the compaction
// request itself always fits inside its model's context budget. When trimming
// is needed, it preserves the initial user framing/decisions, all saved-artifact
// and file-edit lines from the middle, and the most recent turns in head.
func RenderBounded(messages []wire.Message, maxTokens int) string {
	full := Render(messages)
	if maxTokens <= 0 || EstimateTextTokens(full) <= maxTokens {
		return full
	}
	lines := strings.Split(full, "\n")
	if len(lines) <= 4 {
		return textutil.ClipBytes(full, maxTokens*3)
	}
	// Budget ~30% to earliest context, ~15% to preserved middle landmarks, ~55% to newest turns.
	maxBytes := maxTokens * 3
	headBudget := maxBytes * 30 / 100
	midBudget := maxBytes * 15 / 100
	tailBudget := maxBytes - headBudget - midBudget

	var headLines []string
	usedHead := 0
	headEnd := 0
	for i, ln := range lines {
		if usedHead+len(ln)+1 > headBudget {
			break
		}
		headLines = append(headLines, ln)
		usedHead += len(ln) + 1
		headEnd = i + 1
	}

	var tailLines []string
	usedTail := 0
	tailStart := len(lines)
	for i := len(lines) - 1; i >= headEnd; i-- {
		if usedTail+len(lines[i])+1 > tailBudget {
			break
		}
		tailLines = append(tailLines, lines[i])
		usedTail += len(lines[i]) + 1
		tailStart = i
	}
	// Reverse tailLines back into chronological order.
	for l, r := 0, len(tailLines)-1; l < r; l, r = l+1, r-1 {
		tailLines[l], tailLines[r] = tailLines[r], tailLines[l]
	}

	var midLines []string
	usedMid := 0
	omitted := 0
	for i := headEnd; i < tailStart; i++ {
		ln := lines[i]
		isLandmark := strings.Contains(ln, "[saved at ") ||
			strings.Contains(ln, "saved to ") ||
			strings.Contains(ln, "edit_file(") ||
			strings.Contains(ln, "apply_patch(") ||
			strings.Contains(ln, "[steering") ||
			strings.HasPrefix(ln, "User:")
		if isLandmark && usedMid+len(ln)+1 <= midBudget {
			midLines = append(midLines, ln)
			usedMid += len(ln) + 1
		} else {
			omitted++
		}
	}

	var out strings.Builder
	out.WriteString(strings.Join(headLines, "\n"))
	if omitted > 0 || len(midLines) > 0 {
		fmt.Fprintf(&out, "\n[… %d intermediate lines condensed to fit compactor budget …]\n", omitted)
		if len(midLines) > 0 {
			out.WriteString(strings.Join(midLines, "\n"))
			out.WriteByte('\n')
		}
	} else if len(headLines) > 0 && len(tailLines) > 0 {
		out.WriteByte('\n')
	}
	out.WriteString(strings.Join(tailLines, "\n"))
	return strings.TrimSpace(out.String())
}

// ExtractArtifactPath extracts a persisted report/artifact file path from a
// spilled tool_result or pointer string, returning "" when none is present.
func ExtractArtifactPath(content string) string {
	for _, marker := range []string{"Full text saved to ", "saved to ", "saved on disk at ", "[saved at "} {
		idx := strings.Index(content, marker)
		if idx < 0 {
			continue
		}
		rest := content[idx+len(marker):]
		end := len(rest)
		for i := 0; i < len(rest); i++ {
			switch rest[i] {
			case ';', '\n', '\r', ']':
				end = i
				goto done
			}
			if rest[i] == ' ' && i+3 < len(rest) && (strings.HasPrefix(rest[i:], " — ") || strings.HasPrefix(rest[i:], " - ") || strings.HasPrefix(rest[i:], " (use")) {
				end = i
				goto done
			}
		}
	done:
		if p := strings.TrimSpace(rest[:end]); p != "" {
			return p
		}
	}
	return ""
}

// OmittedToolResult is the LEGACY blank placeholder; offloadRef now writes a TYPED pointer back to
// the source instead (below). Kept so isOffloaded still recognizes results elided by older builds.
const OmittedToolResult = "[earlier tool output omitted to keep this turn within the context window]"

// offloadPrefix marks a tool_result whose payload has been replaced by a compact pointer, so the
// eviction pass can tell an already-offloaded block from a live one and never re-process it.
const offloadPrefix = "[offloaded — "

// isOffloaded reports whether a tool_result's content is already a pointer (the typed form or the
// legacy blank), not a live payload.
func isOffloaded(content string) bool {
	return content == OmittedToolResult || strings.HasPrefix(content, offloadPrefix)
}

// offloadRef renders a tool_result as a compact, TYPED pointer back to its source instead of its
// full payload — so older outputs stop riding the context window every iteration. A file read is
// already on disk, so the pointer just names the path ("re-read to restore") — fully lossless.
// Other outputs name how to re-fetch. name/input come from the matching tool_use (by tool_use_id).
func offloadRef(name string, input json.RawMessage) string {
	switch name {
	case "read_file":
		if p := jsonStr(input, "path"); p != "" {
			if a, b := jsonInt(input, "start_line"), jsonInt(input, "end_line"); a > 0 || b > 0 {
				return fmt.Sprintf("%sread_file %s lines %d-%d — content is on disk; re-read that range to restore it]", offloadPrefix, p, a, b)
			}
			return offloadPrefix + "read_file " + p + " — content is on disk; re-read the file to restore it]"
		}
	case "ripgrep", "glob", "list_dir", "code_query", "git_diff":
		if a := jsonStr(input, "pattern", "query", "path"); a != "" {
			return offloadPrefix + name + " " + a + " — re-run to restore]"
		}
		return offloadPrefix + name + " output — re-run to restore]"
	case "bash":
		if c := jsonStr(input, "command"); c != "" {
			return offloadPrefix + "bash `" + clipArg(c, 80) + "` output — re-run to restore]"
		}
	}
	if name != "" {
		return offloadPrefix + name + " output omitted]"
	}
	return OmittedToolResult
}

// jsonInt returns an integer field from a tool_use input object (0 when absent).
func jsonInt(input json.RawMessage, key string) int {
	if len(input) == 0 {
		return 0
	}
	var m map[string]any
	if json.Unmarshal(input, &m) != nil {
		return 0
	}
	if f, ok := m[key].(float64); ok {
		return int(f)
	}
	return 0
}

// jsonStr returns the first present non-empty string field among keys in a tool_use input object.
func jsonStr(input json.RawMessage, keys ...string) string {
	if len(input) == 0 {
		return ""
	}
	var m map[string]any
	if json.Unmarshal(input, &m) != nil {
		return ""
	}
	for _, k := range keys {
		if s, ok := m[k].(string); ok && s != "" {
			return s
		}
	}
	return ""
}

func clipArg(s string, max int) string {
	s = strings.ReplaceAll(s, "\n", " ")
	if len([]rune(s)) > max {
		return string([]rune(s)[:max-1]) + "…"
	}
	return s
}

// EvictOpts tunes EvictStaleToolResultsOpts beyond the keep count.
type EvictOpts struct {
	// Pinned reports whether a read_file path is HOT — the session has observed
	// it being re-read (typically right after a prior eviction), so evicting it
	// again just forces another re-read.
	Pinned func(path string) bool
	// SaveArtifact optionally persists a non-read_file tool_result's original
	// text content to session storage before offloading.
	SaveArtifact func(toolName, toolUseID, content string) string
	// SaveBlockArtifact optionally persists a full wire.Block (including
	// structured ContentBlocks such as images, PDFs, or multi-part MCP results)
	// to persistent storage before offloading, returning its path.
	SaveBlockArtifact func(toolName, toolUseID string, block wire.Block) string
	// PreserveIfUnsaved prevents EvictStaleToolResultsOpts from discarding a
	// non-read_file tool_result when persistent artifact storage fails or is
	// unavailable — never drop the only recoverable copy of an effectful result.
	PreserveIfUnsaved bool
}

// EvictStaleToolResults offloads the payload of OLD tool_result blocks — replacing each with a TYPED
// pointer (offloadRef) back to its source — so a long turn stops re-sending stale grep/read/test
// dumps every iteration. It is RELEVANCE-FIRST, not purely age-based:
//   - a SUPERSEDED read (an earlier read of a file that's read AGAIN later) is offloaded eagerly,
//     even if recent — the newer copy is authoritative, so the older is dead weight; and
//   - among what's left, the most recent keepRecent stay verbatim (the active working set).
//
// A file read's pointer is lossless (the file is on disk; re-read to restore); other outputs name
// how to re-fetch. It NEVER removes a block — only swaps payload for a pointer — so tool_use↔
// tool_result adjacency holds. Returns how many it offloaded.
func EvictStaleToolResults(messages []wire.Message, keepRecent int) int {
	return EvictStaleToolResultsOpts(messages, keepRecent, EvictOpts{})
}

// EvictStaleToolResultsOpts is EvictStaleToolResults with options (hot-path pinning).
func EvictStaleToolResultsOpts(messages []wire.Message, keepRecent int, opts EvictOpts) int {
	if keepRecent < 0 {
		keepRecent = 0
	}
	// tool_use id → its call, so each evicted result points precisely back to what produced it.
	calls := map[string]wire.Block{}
	for mi := range messages {
		for bi := range messages[mi].Blocks {
			if b := messages[mi].Blocks[bi]; b.Type == "tool_use" && b.ID != "" {
				calls[b.ID] = b
			}
		}
	}
	type loc struct {
		m, b       int
		superseded bool
	}
	var locs []loc
	for mi := range messages {
		for bi := range messages[mi].Blocks {
			bl := messages[mi].Blocks[bi]
			// Structured-only results (empty Content but ContentBlocks set — e.g.
			// screenshots) are candidates too; they were the LARGEST blocks and the
			// old Content-only check skipped them entirely.
			if bl.Type == "tool_result" && !isOffloaded(bl.Content) &&
				(bl.Content != "" || len(bl.ContentBlocks) > 0) {
				locs = append(locs, loc{m: mi, b: bi})
			}
		}
	}
	// Mark superseded reads: the LAST live read for a given path+range wins; earlier reads of the
	// SAME slice are stale the moment it's read again. Ranges are distinct working-set members —
	// reading lines 500-600 must NOT supersede a live read of lines 1-100 — but a later FULL read
	// covers every range of that path and supersedes them all.
	readPath := func(l loc) string {
		c := calls[messages[l.m].Blocks[l.b].ToolUseID]
		if c.Name != "read_file" {
			return ""
		}
		return jsonStr(c.Input, "path")
	}
	readKey := func(l loc) string {
		c := calls[messages[l.m].Blocks[l.b].ToolUseID]
		if c.Name != "read_file" {
			return ""
		}
		p := jsonStr(c.Input, "path")
		if p == "" {
			return ""
		}
		if a, b := jsonInt(c.Input, "start_line"), jsonInt(c.Input, "end_line"); a > 0 || b > 0 {
			return fmt.Sprintf("%s\x00%d-%d", p, a, b)
		}
		return p
	}
	lastRead := map[string]int{} // path or path\x00range → newest live read of that slice
	lastFull := map[string]int{} // path → newest live FULL read
	for i, l := range locs {
		if k := readKey(l); k != "" {
			lastRead[k] = i
			if !strings.ContainsRune(k, '\x00') {
				lastFull[k] = i
			}
		}
	}
	for i := range locs {
		k := readKey(locs[i])
		if k == "" {
			continue
		}
		if lastRead[k] != i {
			locs[i].superseded = true
			continue
		}
		if strings.ContainsRune(k, '\x00') { // a range read — a LATER full read covers it
			if fi, ok := lastFull[readPath(locs[i])]; ok && fi > i {
				locs[i].superseded = true
			}
		}
	}
	// Keep the most recent keepRecent NON-superseded raw (the active working set); offload the
	// rest — except the latest live read of a PINNED (hot) path, which survives the cutoff.
	kept, n := 0, 0
	for i := len(locs) - 1; i >= 0; i-- {
		l := locs[i]
		if !l.superseded {
			if kept < keepRecent {
				kept++
				continue
			}
			if opts.Pinned != nil {
				if p := readPath(l); p != "" && opts.Pinned(p) {
					continue
				}
			}
		}
		bl := &messages[l.m].Blocks[l.b]
		c := calls[bl.ToolUseID]
		art := ExtractArtifactPath(bl.Content)
		if art == "" && c.Name != "read_file" {
			if opts.SaveBlockArtifact != nil && (strings.TrimSpace(bl.Content) != "" || len(bl.ContentBlocks) > 0) {
				art = opts.SaveBlockArtifact(c.Name, bl.ToolUseID, *bl)
			} else if opts.SaveArtifact != nil && strings.TrimSpace(bl.Content) != "" {
				art = opts.SaveArtifact(c.Name, bl.ToolUseID, bl.Content)
			}
		}
		if art == "" && !isPureRepoReadTool(c.Name) && opts.PreserveIfUnsaved {
			// Persistence failed or no session storage is active for a potentially
			// effectful/external tool: keep the inline payload intact rather than
			// discarding the only recoverable copy.
			continue
		}
		if art != "" {
			label := c.Name
			if label == "" {
				label = "tool"
			}
			bl.Content = fmt.Sprintf("%s%s output saved on disk at %s — call read_file(%s, start_line, end_line) to inspect without re-running]",
				offloadPrefix, label, art, art)
		} else {
			bl.Content = offloadRef(c.Name, c.Input)
		}
		// Drop the structured payload only after replacement succeeded.
		bl.ContentBlocks = nil
		n++
	}
	return n
}

func isPureRepoReadTool(name string) bool {
	switch name {
	case "read_file", "ripgrep", "glob", "list_dir", "code_query", "repo_map", "git_diff", "diagnostics", "code_nav":
		return true
	default:
		return false
	}
}

// CloneMessages returns an independent deep copy of messages so compaction can
// build and validate candidate history without mutating live session state.
func CloneMessages(messages []wire.Message) []wire.Message {
	if len(messages) == 0 {
		return nil
	}
	out := make([]wire.Message, len(messages))
	for i, m := range messages {
		out[i] = wire.Message{Role: m.Role}
		if len(m.Blocks) > 0 {
			out[i].Blocks = make([]wire.Block, len(m.Blocks))
			for j, b := range m.Blocks {
				out[i].Blocks[j] = cloneBlock(b)
			}
		}
	}
	return out
}

func cloneBlock(b wire.Block) wire.Block {
	cp := b
	if len(b.Input) > 0 {
		cp.Input = append(json.RawMessage(nil), b.Input...)
	}
	if b.Source != nil {
		src := *b.Source
		cp.Source = &src
	}
	if len(b.ContentBlocks) > 0 {
		cp.ContentBlocks = make([]wire.Block, len(b.ContentBlocks))
		for i, cb := range b.ContentBlocks {
			cp.ContentBlocks[i] = cloneBlock(cb)
		}
	}
	return cp
}

// ValidateHistory verifies structural invariants on a candidate compacted
// message slice before atomic installation: non-empty, starts with a user
// message, strict user/assistant role alternation, non-empty blocks, and 100%
// closed tool_use ↔ tool_result ID completeness.
func ValidateHistory(messages []wire.Message) error {
	if len(messages) == 0 {
		return fmt.Errorf("compacted history is empty")
	}
	if messages[0].Role != "user" {
		return fmt.Errorf("compacted history must start with user role, got %q", messages[0].Role)
	}
	useIDs := map[string]int{}
	resIDs := map[string]int{}
	for i, m := range messages {
		if m.Role != "user" && m.Role != "assistant" {
			return fmt.Errorf("invalid message role %q at index %d", m.Role, i)
		}
		if i == 1 && messages[0].Role == "user" && m.Role != "assistant" {
			return fmt.Errorf("compacted checkpoint summary must be followed by an assistant message, got %q", m.Role)
		}
		if len(m.Blocks) == 0 {
			return fmt.Errorf("empty blocks on %s message at index %d", m.Role, i)
		}
		for _, b := range m.Blocks {
			switch b.Type {
			case "tool_use":
				if b.ID == "" {
					return fmt.Errorf("tool_use with empty ID at message %d", i)
				}
				useIDs[b.ID]++
			case "tool_result":
				if b.ToolUseID == "" {
					return fmt.Errorf("tool_result with empty tool_use_id at message %d", i)
				}
				resIDs[b.ToolUseID]++
			}
		}
	}
	for id := range useIDs {
		if resIDs[id] == 0 {
			return fmt.Errorf("orphaned tool_use %q has no matching tool_result", id)
		}
	}
	for id := range resIDs {
		if useIDs[id] == 0 {
			return fmt.Errorf("orphaned tool_result %q has no matching tool_use", id)
		}
	}
	return nil
}

// PartitionForStagedSummary splits head chronologically into contiguous message
// chunks whose rendered transcript tokens each fit within maxStageTokens,
// cutting preferentially at closed tool-pair boundaries rather than discarding
// middle turns.
func PartitionForStagedSummary(head []wire.Message, maxStageTokens int) [][]wire.Message {
	if len(head) == 0 {
		return nil
	}
	if maxStageTokens <= 0 || EstimateTextTokens(Render(head)) <= maxStageTokens {
		return [][]wire.Message{head}
	}
	var stages [][]wire.Message
	start := 0
	curTok := 0
	for i := 0; i < len(head); i++ {
		msgTok := EstimateTextTokens(Render(head[i : i+1]))
		if i > start && curTok+msgTok > maxStageTokens {
			stages = append(stages, head[start:i])
			start = i
			curTok = 0
		}
		curTok += msgTok
	}
	if start < len(head) {
		stages = append(stages, head[start:])
	}
	return stages
}

// clip collapses whitespace-runs lightly and truncates s to at most n bytes with a
// single-line ellipsis, so one transcript entry stays compact. Rune-safe cut: a
// byte slice could split a multibyte rune and emit invalid UTF-8.
func clip(s string, n int) string {
	s = strings.TrimSpace(s)
	if len(s) <= n {
		return s
	}
	return textutil.ClipBytes(s, n) + "…"
}
