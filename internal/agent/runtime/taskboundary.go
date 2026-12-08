package runtime

import (
	"encoding/json"
	"fmt"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/memcode-ai/memcode/internal/agent/compaction"
	"github.com/memcode-ai/memcode/internal/events"
	"github.com/memcode-ai/memcode/internal/statedir"
	"github.com/memcode-ai/memcode/internal/wire"
)

// taskboundary.go — deterministic task-boundary eviction. When a new,
// independent request arrives after the previous task finished, the previous
// task's tool outputs stop riding along: each becomes a pointer to a saved
// artifact (or to the file it read), using the same eviction machinery as the
// budget ladder, with no model call. User and assistant prose, decisions and
// the tool calls themselves stay word for word, so the model still sees what
// was done and why, and can re-read anything.
//
// Before anything is replaced the full pre-boundary transcript is archived
// (sessions/<id>/history/NNN-task-boundary.json), so the original conversation
// and every tool output survive on disk byte for byte.
//
// Conservative by construction: it fires only when every signal agrees the old
// task is over and the new message stands alone. A wrong "independent" verdict
// costs a re-read through a pointer; a wrong "continuation" verdict costs only
// what memcode spent before this existed.

// taskBoundaryMinTokens: below this much pre-boundary tool output the one-time
// cache rewrite isn't worth it.
const taskBoundaryMinTokens = 4000

// boundaryState is what runTurn knows about the previous turn before it resets
// its per-turn state.
type boundaryState struct {
	prevFailed  bool // the previous turn ended in an error
	openTodos   int  // unfinished checklist items
	runningJobs int  // background shells / monitors still running
	suspended   bool // a usage-limit suspension is pending or active
	analytical  bool // plan / research / apply
}

// continuationLead are openings that make a message a follow-up to whatever
// came before ("also…", "now run the tests", "no, use X").
var continuationLead = regexp.MustCompile(`(?i)^\s*(also|and|then|now|next|continue|keep|go|again|retry|try|redo|undo|revert|fix|no\b|nope|wait|actually|but|instead|ok|okay|yes|yep|sure|thanks|thank|great|good|nice|perfect|why|how come|what about|same|do it|do that|proceed|finish|commit|push|ship|deploy|run (it|them|the tests?)|\+)`)

// backReference are words that point at earlier conversation.
var backReference = regexp.MustCompile(`(?i)\b(it|that|this|those|these|them|above|previous|previously|earlier|before|again|also|instead|still|too|same|last|the (fix|change|test|tests|error|bug|issue|file|function|plan|result|output|diff|commit|pr))\b`)

// pathish finds file paths and backticked identifiers a message names.
var pathish = regexp.MustCompile("`[^`]{2,80}`|[A-Za-z0-9_.-]+/[A-Za-z0-9_./-]+|[A-Za-z0-9_-]+\\.[a-z]{1,5}\\b")

// independentRequest reports whether text reads as a new, self-contained task
// rather than a continuation, correction or refinement of history.
func independentRequest(text string, history []wire.Message) bool {
	t := strings.TrimSpace(text)
	if len(strings.Fields(t)) < 5 || continuationLead.MatchString(t) || backReference.MatchString(t) {
		return false
	}
	// Naming something the earlier work touched makes it related.
	refs := pathish.FindAllString(t, -1)
	if len(refs) == 0 {
		return true
	}
	var seen strings.Builder
	for _, m := range history {
		for _, b := range m.Blocks {
			if b.Type == "tool_use" {
				seen.Write(b.Input)
				seen.WriteByte('\n')
			}
		}
	}
	h := seen.String()
	for _, r := range refs {
		r = strings.Trim(r, "`")
		if len(r) >= 3 && strings.Contains(h, r) {
			return false
		}
	}
	return true
}

// previousTaskComplete reports whether the history ends on a finished task: the
// last message is the assistant's final answer (text, no open tool call), the
// turn didn't fail, and nothing is still running or waiting.
func previousTaskComplete(st boundaryState, history []wire.Message) bool {
	if st.prevFailed || st.openTodos > 0 || st.runningJobs > 0 || st.suspended || st.analytical || len(history) == 0 {
		return false
	}
	last := history[len(history)-1]
	if last.Role != "assistant" {
		return false
	}
	hasText := false
	for _, b := range last.Blocks {
		if b.Type == "tool_use" {
			return false
		}
		if b.Type == "text" && strings.TrimSpace(b.Text) != "" {
			hasText = true
		}
	}
	return hasText
}

// liveToolResultTokens estimates the tool output still inline in history.
func liveToolResultTokens(history []wire.Message) int {
	n := 0
	for _, m := range history {
		for _, b := range m.Blocks {
			if b.Type != "tool_result" || strings.HasPrefix(b.Content, "[offloaded — ") || b.Content == compaction.OmittedToolResult {
				continue
			}
			n += len(b.Content)
			for _, c := range b.ContentBlocks {
				n += len(c.Text) + len(c.Data)
			}
		}
	}
	return n / 4
}

// boundaryResult describes one task-boundary pass (for telemetry and tests).
type boundaryResult struct {
	Evicted      int
	TokensBefore int // estimated history tokens before
	TokensAfter  int
	Archive      string
}

// evictAtTaskBoundary applies task-boundary eviction to history (the
// conversation BEFORE the new user message is appended) when the previous task
// is complete and text is an independent request. It returns ok=false when it
// did nothing.
func (s *Session) evictAtTaskBoundary(history *[]wire.Message, text string, st boundaryState) (boundaryResult, bool) {
	h := *history
	if !previousTaskComplete(st, h) || !independentRequest(text, h) || liveToolResultTokens(h) < taskBoundaryMinTokens {
		return boundaryResult{}, false
	}
	res := boundaryResult{TokensBefore: compaction.EstimateTokens(h)}
	// Archive first: if the original can't be saved, don't touch anything.
	archive, err := s.archiveHistory(h, "task-boundary")
	if err != nil {
		return boundaryResult{}, false
	}
	res.Archive = archive
	opts := s.evictOpts()
	opts.Pinned = nil // a finished task's hot set is not this task's working set
	res.Evicted = compaction.EvictStaleToolResultsOpts(h, 0, opts)
	if res.Evicted == 0 {
		return res, false
	}
	res.TokensAfter = compaction.EstimateTokens(h)
	s.invalidateBudgetAnchor()
	s.emitTaskBoundary(res)
	return res, true
}

// archiveHistory writes an immutable copy of msgs under sessions/<id>/history.
func (s *Session) archiveHistory(msgs []wire.Message, kind string) (string, error) {
	if s.sessionID == "" || s.root == "" {
		return "", fmt.Errorf("no session storage")
	}
	b, err := json.Marshal(map[string]any{"session_id": s.sessionID, "kind": kind, "messages": msgs})
	if err != nil {
		return "", err
	}
	dir := filepath.Join(statedir.For(s.root), "sessions", s.sessionID, "history")
	name := fmt.Sprintf("%03d-%s.json", s.nextArtifactSeq(false), kind)
	return writeImmutableSessionFile(dir, name, b)
}

// boundaryNote is the text block added to the new user turn after an eviction,
// so the model knows earlier outputs moved and where the full record is.
func boundaryNote(res boundaryResult) string {
	return fmt.Sprintf("[memcode: the previous task is finished; its %d tool output(s) were moved out of context "+
		"(each now names its saved file — read it if this task needs it). Full earlier transcript: %s]",
		res.Evicted, res.Archive)
}

func (s *Session) emitTaskBoundary(res boundaryResult) {
	s.emit(s.bgCtx, events.KindNote, map[string]any{
		"note":          "task_boundary_eviction",
		"evicted":       res.Evicted,
		"tokens_before": res.TokensBefore,
		"tokens_after":  res.TokensAfter,
		"archive":       res.Archive,
	})
}
