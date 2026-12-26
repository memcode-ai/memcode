package runtime

import (
	"context"
	"errors"
	"fmt"
	"io"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/charmbracelet/x/ansi"
	"github.com/memcode-ai/memcode/engine/wire"
	"github.com/memcode-ai/memcode/internal/agent/input"
	"github.com/memcode-ai/memcode/internal/agent/mood"
	"github.com/memcode-ai/memcode/internal/agent/permissions"
	"github.com/memcode-ai/memcode/internal/agent/room"
	"github.com/memcode-ai/memcode/internal/llm"
	"github.com/memcode-ai/memcode/internal/store"
	"github.com/memcode-ai/memcode/internal/todos"
)

// agent.go is the ONE sub-agent engine. Every "spawn a sub-agent" path in memcode routes through
// spawnAgent: the read-only research scouts (explore), the plan-mode research + review sessions,
// and the first-class `agent` tool. Before this they were three bespoke bodies; now they differ
// only by the AgentSpec they pass. The engine is assembled from the existing primitives —
// New(...) + runner.Fork() (shared ledger, auto spend attribution) and the readOnly tool gate.
// There is no iteration budget: a sub-agent runs until its task is done (the engine loop guard stops stalls).
//
// AgentTier (Fast | Strong) is DELETED. It selected which model LANE a sub-agent
// ran on, via a routing hint that escalated it to a stronger tier. A delegated
// worker is user-work inference: it runs on the session's pinned model, the same
// one the user is paying for and watching in the footer.

// AgentSpec is everything that configures a sub-agent. Defaults (zero value) are a
// mutating, MainLoop-ish agent; callers set what they need.
type AgentSpec struct {
	Task     string      // the self-contained instruction the sub-agent runs to completion
	ReadOnly bool        // read-only (no edits/mutating bash) vs a full mutating agent
	Scope    string      // optional subsystem/path tag (telemetry + scout focus)
	Purpose  llm.Purpose // ledger attribution; also picks the run shape (Explore → scout prompt)
	Effort   wire.Effort // pin the sub-agent's thinking effort ("" = its own per-turn heuristic)
	// Root roots the sub-agent at another folder ("" = the parent's root). Its
	// file tools are confined there, exactly as the parent's are to its own
	// root: a website worker edits the site's managed copy and nothing else.
	Root string
	// Show streams the worker's activity (its tool lines, edits and notes)
	// into the conversation, indented under the caller's marker, instead of
	// discarding it: for long, user-visible work like building a website.
	Show bool
	// Store is the worker's own state store (nil = the parent's). A worker
	// rooted at another project must not be oriented by this one's memory.
	Store store.Store
	// Site makes the worker a website worker: the site tool, a headless
	// browser of its own, and package managers reachable only through it.
	Site *siteWork
}

// AgentResult is a sub-agent's report-back: its final text plus the telemetry callers surface
// (the tool-count + served-by on the marker line).
type AgentResult struct {
	Text      string
	ToolCalls int
	ServedBy  string // which model actually ran it
}

// spawnAgent runs a sub-agent synchronously and returns its report-back. It is the in-process
// Task primitive: the caller (the LLM via a tool, or plan mode) blocks until the sub-agent
// finishes, then acts on the result.
func (s *Session) spawnAgent(ctx context.Context, spec AgentSpec) (AgentResult, error) {
	return s.spawnAgentWithSub(ctx, spec, nil)
}

func (s *Session) spawnAgentWithSub(ctx context.Context, spec AgentSpec, onSub func(*Session)) (AgentResult, error) {
	// Every worker serves the session's execution binding: the same model on
	// the same credential source. Saved worker-model policies are not a second
	// model authority — a worker never runs on anything the user did not select
	// for this session.
	runner := s.runner.Fork()
	model := s.pin // no pin → the worker's binding check refuses; never a default model

	root := s.root
	if spec.Root != "" {
		root = spec.Root
	}
	st := s.store
	if spec.Store != nil {
		st = spec.Store
	}
	var out io.Writer = io.Discard
	if spec.Show {
		out = &nestedOutput{parent: s}
	}
	sub := New(st, runner, root, model, s.effectiveMode(), out)
	sub.SetSleepController(s.sleep) // share parent's single session-level sleep inhibitor
	defer sub.KillAllJobs()         // monitors/shells started by a foreground sub-agent stop when it exits
	if spec.Show {
		if s.width > 8 {
			sub.width = s.width - nestedIndent // its diffs fit beside the rail
		}
		if s.observer != nil {
			sub.observer = toolEvents{s.observer} // protocol clients see the worker's tools too
		}
	}
	sub.policy, sub.pin, sub.pinWindow = s.policy, s.pin, s.pinWindow // a worker's own workers resolve the same way
	sub.contextPolicy = s.contextPolicy
	sub.sessionID = s.sessionID // share session dir for lossless artifact persistence
	// A mutating worker's Run mints its own session id (its events and finish
	// record are its own); the link back to this session is recorded instead.
	sub.parentSessionID = s.sessionID
	// Visible while it runs: the status strip shows each running sub-agent with
	// its elapsed time and tool count, not only once it finishes.
	s.trackSub(sub, subLabel(spec), spec.Task)
	defer s.untrackSub(sub)
	if onSub != nil {
		onSub(sub)
	}
	// The run's capability ceiling binds its workers too.
	sub.denyCommands = append([]string(nil), s.denyCommands...)
	if spec.Site != nil {
		sub.site = spec.Site
		sub.browserHeadless = true // its own invisible Chrome, never the user's window
		sub.denyCommands = append(sub.denyCommands, siteWorkerDeny...)
		defer sub.CloseBrowser()
	}
	if spec.Purpose != "" {
		sub.purpose = spec.Purpose
	} else {
		sub.purpose = llm.Agent
	}
	// A sub-agent thinks at the user's chosen effort, unless it is a reasoning
	// delegate pinning its own depth for the whole run.
	sub.effortOverride = s.effortOverride
	if spec.Effort != "" {
		sub.effortOverride = spec.Effort
	}
	// Share the parent's HITL channel so a MUTATING sub-agent's approvals surface in the same
	// TUI cards (the parent turn is blocked here, so there's no contention). Read-only agents
	// never prompt, so this is harmless for them.
	sub.approve, sub.ask = s.approve, s.ask
	// The worker serves the user's request under the user's standing grants
	// (and the approved plan): it sees them through the session ledger, and a
	// cancel anywhere revokes them for every agent.
	sub.auth.inherit(&s.auth)
	sub.outsideRules = append([]permissions.Approval(nil), s.outsideRules...) // this session's outside approvals

	ctx, endSleep := s.BeginSleepWork(ctx, "subagent")
	defer endSleep()

	// Explore is the read-only RESEARCH shape: scout prompt, evidence-style answer. Answer sets
	// readOnly itself. Everything else is a general task agent on the normal exec prompt, read-only
	// or mutating per the spec, so it can GENERATE/REASON (strong tier) or actually do the work.
	if spec.Purpose == llm.Explore {
		ans, err := sub.Answer(ctx, spec.Scope, spec.Task)
		if err != nil {
			return AgentResult{}, err
		}
		return AgentResult{Text: ans, ToolCalls: sub.metrics.toolCalls, ServedBy: sub.ServedBy()}, nil
	}
	sub.readOnly = spec.ReadOnly
	sub.scope = spec.Scope
	if _, err := sub.Run(ctx, spec.Task); err != nil {
		return AgentResult{}, err
	}
	return AgentResult{Text: sub.lastText, ToolCalls: sub.metrics.toolCalls, ServedBy: sub.ServedBy()}, nil
}

// nestedOutput shows a worker's rendered output inside the parent's, each
// line indented under a dim rail so it reads as the worker's, not the
// conversation's. Partial writes are held until their line completes; runs
// of blank lines collapse to one, and the routing line is the parent's to
// show, not repeated per worker.
// nestedIndent is the rail's width ("  │ ").
const nestedIndent = 4

type nestedOutput struct {
	parent *Session
	mu     sync.Mutex
	buf    strings.Builder
	blank  bool // the last line written was blank
	wrote  bool // anything written yet
}

func (w *nestedOutput) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.buf.Write(p)
	text := w.buf.String()
	i := strings.LastIndexByte(text, '\n')
	if i < 0 {
		return len(p), nil
	}
	w.buf.Reset()
	w.buf.WriteString(text[i+1:])
	for _, line := range strings.Split(text[:i], "\n") {
		if strings.HasPrefix(strings.TrimSpace(ansi.Strip(line)), "⇄") {
			continue
		}
		if strings.TrimSpace(line) == "" {
			if w.blank || !w.wrote {
				continue
			}
			w.blank = true
			w.parent.printf("%s\n", metaStyle.Render("  │"))
			continue
		}
		w.blank, w.wrote = false, true
		w.parent.printf("%s %s\n", metaStyle.Render("  │"), line)
	}
	return len(p), nil
}

// toolEvents forwards only a worker's tool events to the parent's observer:
// its prose is not the assistant's reply, and its turn state isn't the
// session's.
type toolEvents struct{ UIObserver }

func (t toolEvents) Routed(input.Route, string) {}
func (t toolEvents) QueueChanged([]string)      {}
func (t toolEvents) Busy(bool)                  {}
func (t toolEvents) Mood(mood.Reading)          {}
func (t toolEvents) Room(room.State)            {}
func (t toolEvents) Todos(todos.List)           {}
func (t toolEvents) Tokens(int)                 {}
func (t toolEvents) Raw(string)                 {}
func (t toolEvents) AssistantText(string)       {}

// liveSub is a running sub-agent as the status strip shows it.
type liveSub struct {
	label, task string
	started     time.Time
}

// SubagentStatus is one running sub-agent for the TUI: what it is, what it was
// asked, how long it has run and how many tools it has used so far.
type SubagentStatus struct {
	Label, Task string
	Elapsed     time.Duration
	Tools       int
}

// subLabel names a sub-agent the way its finished line does: Explore(scope)
// for a scout, Agent otherwise.
func subLabel(spec AgentSpec) string {
	if spec.Purpose == llm.Explore {
		scope := spec.Scope
		if scope == "" {
			scope = "repo"
		}
		return "Explore(" + scope + ")"
	}
	return "Agent"
}

func (s *Session) trackSub(sub *Session, label, task string) {
	s.subMu.Lock()
	defer s.subMu.Unlock()
	if s.liveSubs == nil {
		s.liveSubs = map[*Session]liveSub{}
	}
	s.liveSubs[sub] = liveSub{label: label, task: task, started: time.Now()}
}

func (s *Session) untrackSub(sub *Session) {
	s.subMu.Lock()
	defer s.subMu.Unlock()
	delete(s.liveSubs, sub)
}

// RunningSubagents lists this session's sub-agents that are still working,
// oldest first.
func (s *Session) RunningSubagents() []SubagentStatus {
	s.subMu.Lock()
	defer s.subMu.Unlock()
	now := time.Now()
	out := make([]SubagentStatus, 0, len(s.liveSubs))
	for sub, ls := range s.liveSubs {
		out = append(out, SubagentStatus{Label: ls.label, Task: ls.task, Elapsed: now.Sub(ls.started), Tools: int(sub.liveTools.Load())})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Elapsed > out[j].Elapsed })
	return out
}

type exploreHandle struct {
	id        string
	sessionID string
	epoch     int64
	scope     string
	question  string
	cancel    context.CancelFunc
	done      chan struct{}
	sub       atomic.Pointer[Session]

	mu          sync.Mutex
	finished    bool
	detached    bool
	cancelled   bool
	consumed    bool
	deliveredBg bool
	res         AgentResult
	err         error
}

func (h *exploreHandle) setSub(sub *Session) {
	h.sub.Store(sub)
}

func (h *exploreHandle) scopeLabel() string {
	if strings.TrimSpace(h.scope) == "" {
		return "repo"
	}
	return h.scope
}

func (h *exploreHandle) partialSummary(redact func(string) string) string {
	sub := h.sub.Load()
	if sub == nil {
		return "0 tool calls yet"
	}
	toolsRun := int(sub.liveTools.Load())
	sub.mu.Lock()
	crumbs := append([]string(nil), sub.recentBreadcrumbs...)
	sub.mu.Unlock()
	var parts []string
	parts = append(parts, fmt.Sprintf("%d tool call(s)", toolsRun))
	if len(crumbs) > 0 {
		parts = append(parts, "inspected: "+strings.Join(crumbs, ", "))
	}
	if p := sub.latestText.Load(); p != nil && strings.TrimSpace(*p) != "" {
		note := strings.TrimSpace(*p)
		if redact != nil {
			note = redact(note)
		}
		parts = append(parts, "interim notes: "+clip(note, 320))
	}
	return strings.Join(parts, "; ")
}

func (s *Session) startExploreHandle(question, scope string) *exploreHandle {
	id := fmt.Sprintf("exp_%d", s.exploreSeq.Add(1))
	baseCtx := s.bgCtx
	if baseCtx == nil {
		baseCtx = context.Background()
	}
	hctx, cancel := context.WithCancel(baseCtx)
	h := &exploreHandle{
		id:        id,
		sessionID: s.sessionID,
		epoch:     s.exploreEpoch.Load(),
		scope:     scope,
		question:  question,
		cancel:    cancel,
		done:      make(chan struct{}),
	}
	s.exploreMu.Lock()
	if s.explores == nil {
		s.explores = map[string]*exploreHandle{}
	}
	s.explores[id] = h
	s.exploreMu.Unlock()

	go func() {
		res, err := s.spawnAgentWithSub(hctx, AgentSpec{
			Task:     question,
			ReadOnly: true,
			Scope:    scope,
			Purpose:  llm.Explore,
		}, h.setSub)
		s.finishExploreHandle(h, res, err)
	}()
	return h
}

func (s *Session) detachExploreHandle(h *exploreHandle) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.finished {
		return false
	}
	h.detached = true
	return true
}

func (s *Session) finishExploreHandle(h *exploreHandle, res AgentResult, err error) {
	epochOK := h.epoch == s.exploreEpoch.Load() && h.sessionID == s.sessionID
	h.mu.Lock()
	h.finished = true
	h.res = res
	h.err = err
	shouldPostBg := h.detached && !h.cancelled && !h.consumed && epochOK
	if !shouldPostBg {
		h.consumed = true
	}
	close(h.done)
	h.mu.Unlock()

	if !epochOK {
		s.removeExploreHandle(h.id)
		return
	}
	if shouldPostBg {
		if err != nil {
			if !errors.Is(err, context.Canceled) {
				s.postBackgroundTagged("explore:"+h.id, fmt.Sprintf("[retained Explore %s (%s) failed]\nquestion: %s\nerror: %s",
					h.id, h.scopeLabel(), h.question, s.redactor.Redact(err.Error())))
			}
			return
		}
		body := s.spillReport("explore-"+h.scopeLabel(), s.redactor.Redact(res.Text))
		s.postBackgroundTagged("explore:"+h.id, fmt.Sprintf("[completed retained Explore %s (%s) · %d tools]\nquestion: %s\n\n%s",
			h.id, h.scopeLabel(), res.ToolCalls, h.question, body))
	}
}

func (s *Session) getExploreHandle(id string) *exploreHandle {
	s.exploreMu.Lock()
	defer s.exploreMu.Unlock()
	if s.explores == nil {
		return nil
	}
	return s.explores[id]
}

func (s *Session) removeExploreHandle(id string) {
	s.exploreMu.Lock()
	defer s.exploreMu.Unlock()
	delete(s.explores, id)
}

func (s *Session) markExploreDeliveredBg(id string) {
	h := s.getExploreHandle(id)
	if h == nil {
		return
	}
	h.mu.Lock()
	h.deliveredBg = true
	h.consumed = true
	h.mu.Unlock()
}

// CancelActiveExplores immediately cancels all active and retained Explore
// handles on this session, advances the explore objective epoch so late
// completions cannot steer a newer objective, and purges queued background
// explore reports. Returns the number of in-flight handles stopped.
func (s *Session) CancelActiveExplores() int {
	if s == nil {
		return 0
	}
	s.exploreEpoch.Add(1)
	s.dropBackgroundPrefix("explore:")
	s.exploreMu.Lock()
	handles := make([]*exploreHandle, 0, len(s.explores))
	for _, h := range s.explores {
		handles = append(handles, h)
	}
	s.explores = nil
	s.exploreMu.Unlock()

	stopped := 0
	for _, h := range handles {
		h.mu.Lock()
		wasRunning := !h.finished && !h.cancelled
		h.cancelled = true
		h.consumed = true
		h.mu.Unlock()
		h.cancel()
		if wasRunning {
			stopped++
		}
	}
	return stopped
}

func (s *Session) cancelExploreByTarget(target string) (cancelled []string, summaries []string, found bool) {
	target = strings.TrimSpace(target)
	if target == "" {
		return nil, nil, false
	}
	if strings.EqualFold(target, "all") {
		s.dropBackgroundPrefix("explore:")
		s.exploreMu.Lock()
		ids := make([]string, 0, len(s.explores))
		for id := range s.explores {
			ids = append(ids, id)
		}
		sort.Strings(ids)
		handles := make([]*exploreHandle, 0, len(ids))
		for _, id := range ids {
			handles = append(handles, s.explores[id])
		}
		s.explores = nil
		s.exploreMu.Unlock()
		for _, h := range handles {
			h.mu.Lock()
			h.cancelled = true
			h.consumed = true
			h.mu.Unlock()
			h.cancel()
			cancelled = append(cancelled, h.id)
			summaries = append(summaries, fmt.Sprintf("%s (%s): %s", h.id, h.scopeLabel(), h.partialSummary(s.redactor.Redact)))
		}
		return cancelled, summaries, len(handles) > 0
	}

	s.dropBackgroundTag("explore:" + target)
	s.exploreMu.Lock()
	h := s.explores[target]
	delete(s.explores, target)
	s.exploreMu.Unlock()
	if h == nil {
		return nil, nil, false
	}
	h.mu.Lock()
	h.cancelled = true
	h.consumed = true
	h.mu.Unlock()
	h.cancel()
	return []string{h.id}, []string{fmt.Sprintf("%s (%s): %s", h.id, h.scopeLabel(), h.partialSummary(s.redactor.Redact))}, true
}
