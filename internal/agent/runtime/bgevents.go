package runtime

import (
	"strings"
	"sync"

	"github.com/memcode-ai/memcode/internal/wire"
)

// Background results (a report-back agent finished, a background shell exited) are
// the outcome of work the agent itself started, so they belong to the agent's loop,
// not the user's input queue. While a turn runs they are posted here and folded into
// that turn at the loop's safe boundary (after a tool_result, before the next model
// call), the way Claude Code delivers task notifications. Nothing is waiting in the
// queue behind the turn, and the model never mistakes a result for something the user
// typed. Whatever the running turn did not reach (it ended on that model call) is
// taken back by the frontend at turn end and starts a turn of its own.
type bgItem struct {
	tag  string
	text string
}

type bgEvents struct {
	mu    sync.Mutex
	items []bgItem
}

// PostBackground queues a finished background result for the ACTIVE turn. Safe from
// any goroutine. The text is the same report the idle path hands over as a turn.
func (s *Session) PostBackground(text string) {
	s.postBackgroundTagged("", text)
}

func (s *Session) postBackgroundTagged(tag, text string) {
	if strings.TrimSpace(text) == "" {
		return
	}
	s.bg.mu.Lock()
	s.bg.items = append(s.bg.items, bgItem{tag: tag, text: text})
	s.bg.mu.Unlock()
}

func (s *Session) dropBackgroundTag(tag string) bool {
	if tag == "" {
		return false
	}
	s.bg.mu.Lock()
	defer s.bg.mu.Unlock()
	removed := false
	kept := s.bg.items[:0]
	for _, it := range s.bg.items {
		if it.tag == tag {
			removed = true
			continue
		}
		kept = append(kept, it)
	}
	s.bg.items = kept
	return removed
}

func (s *Session) dropBackgroundPrefix(prefix string) int {
	if prefix == "" {
		return 0
	}
	s.bg.mu.Lock()
	defer s.bg.mu.Unlock()
	removed := 0
	kept := s.bg.items[:0]
	for _, it := range s.bg.items {
		if strings.HasPrefix(it.tag, prefix) {
			removed++
			continue
		}
		kept = append(kept, it)
	}
	s.bg.items = kept
	return removed
}

// TakeBackground removes and returns every background result not yet delivered. The
// loop calls it at its safe boundary; the frontend calls it after a turn ends, to start
// a turn for results the finished turn never reached.
func (s *Session) TakeBackground() []string {
	s.bg.mu.Lock()
	raw := s.bg.items
	s.bg.items = nil
	s.bg.mu.Unlock()
	if len(raw) == 0 {
		return nil
	}
	out := make([]string, len(raw))
	for i, it := range raw {
		out[i] = it.text
		if id, ok := strings.CutPrefix(it.tag, "explore:"); ok {
			s.markExploreDeliveredBg(id)
		}
	}
	return out
}

// backgroundNote frames delivered results as runtime events: the model must know they
// are results of its own background work, not user input to reconcile like a steer.
func backgroundNote(items []string) string {
	var b strings.Builder
	b.WriteString("[runtime event — not from the user] Background work you started has finished while this turn was running. Its result follows; use it where it bears on the task.")
	for _, it := range items {
		b.WriteString("\n\n")
		b.WriteString(strings.TrimSpace(it))
	}
	return b.String()
}

// foldBackground appends pending background results and unread monitor event
// batches to the conversation at the loop's safe boundary. Returns how many
// items were folded.
func (s *Session) foldBackground(messages *[]wire.Message) int {
	items := s.TakeBackground()
	for _, mr := range s.DrainMonitorReports() {
		items = append(items, mr.PromptText)
	}
	if len(items) == 0 {
		return 0
	}
	*messages = append(*messages, wire.Message{Role: "user", Blocks: []wire.Block{{Type: "text", Text: backgroundNote(items)}}})
	return len(items)
}
