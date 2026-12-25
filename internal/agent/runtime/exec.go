package runtime

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/memcode-ai/memcode/internal/agent/edit"
	"github.com/memcode-ai/memcode/internal/agent/input"
	"github.com/memcode-ai/memcode/internal/agent/jobs"
	"github.com/memcode-ai/memcode/internal/agent/permissions"
	"github.com/memcode-ai/memcode/internal/agent/secrets"
	"github.com/memcode-ai/memcode/internal/agent/tools"
	"github.com/memcode-ai/memcode/internal/events"
	"github.com/memcode-ai/memcode/internal/gitsafe"
	detachedjobs "github.com/memcode-ai/memcode/internal/jobs"
	"github.com/memcode-ai/memcode/internal/llm"
	"github.com/memcode-ai/memcode/internal/provider"
	"github.com/memcode-ai/memcode/internal/statedir"
	"github.com/memcode-ai/memcode/internal/textutil"
	"github.com/memcode-ai/memcode/internal/wire"

	"sync"

	"github.com/memcode-ai/memcode/internal/repofiles"
	"github.com/memcode-ai/memcode/internal/sandbox"
)

// toolResult is what a tool handler returns: structured content blocks (text
// and/or image) plus an error flag. Most tools return a single text block; the
// browser screenshot tool returns an image block (vision). The error flag maps
// onto the tool_result's is_error field so the model knows the call failed.
type toolResult struct {
	blocks  []wire.Block // content blocks (text, image, …) — the tool's output
	isError bool         // true → the tool_result carries is_error
}

// textResult is the common case: a single text block, no error.
func textResult(text string) toolResult {
	return toolResult{blocks: []wire.Block{wire.TextBlock(text)}}
}

// errResult is an error result: a single text block + is_error.
func errResult(text string) toolResult {
	return toolResult{blocks: []wire.Block{wire.TextBlock(text)}, isError: true}
}

// imageResult is a vision result: an image block (e.g. a browser screenshot).
func imageResult(mediaType string, data []byte) toolResult {
	return toolResult{blocks: []wire.Block{wire.ImageBlock(mediaType, data)}}
}

// documentResult carries a caption plus a native document block (a read PDF).
// The model reads the file directly on the LLM call; for models without
// document input the resolver absorbs the turn to a capable tier.
func documentResult(text string, mediaType string, data []byte) toolResult {
	return toolResult{blocks: []wire.Block{
		wire.TextBlock(text),
		wire.DocumentBlock(mediaType, data),
	}}
}

// text returns the concatenated text of a toolResult's text blocks — for
// display/markers that only deal with text (the model gets the full blocks).
func (r toolResult) text() string {
	var b strings.Builder
	for _, bl := range r.blocks {
		if bl.Type == "text" && bl.Text != "" {
			if b.Len() > 0 {
				b.WriteByte('\n')
			}
			b.WriteString(bl.Text)
		}
	}
	return b.String()
}

// executeBatch runs all of a turn's tool calls and returns their results in the
// model's original order (tool_use[i] → tool_result[i]). Read-only calls run
// CONCURRENTLY (the model already emits several per turn — see isParallelSafe),
// capped by a semaphore; mutating calls run serially inline. Session state the
// concurrent calls touch (output, counters) is mutex-guarded; the store is
// already safe for concurrent use.
func (s *Session) executeBatch(ctx context.Context, uses []wire.Block) []wire.Block {
	results := make([]wire.Block, len(uses))
	result := func(toolCtx context.Context, i int, u wire.Block) {
		tr := s.execute(toolCtx, u)
		// Assemble the tool_result block: use ContentBlocks (structured) when the
		// handler returned blocks, else fall back to flat Content (backwards compat).
		rb := wire.Block{Type: "tool_result", ToolUseID: u.ID, IsError: tr.isError}
		if len(tr.blocks) > 0 {
			rb.ContentBlocks = tr.blocks
			// Also set Content for display paths that only read the flat string —
			// the text blocks' concatenated text, so markers/previews still work.
			rb.Content = tr.text()
		} else {
			rb.Content = ""
		}
		results[i] = rb
	}
	sem := make(chan struct{}, maxParallelTools)
	var wg sync.WaitGroup
	if !s.readOnly {
		stopCancel := context.AfterFunc(ctx, func() { _ = s.CancelActiveExplores() })
		defer stopCancel()
	}
	batchDispCtx, endBatchDisp := s.BeginSleepWork(ctx, "tool-batch")
	for i, u := range uses {
		// Honor an interrupt MID-BATCH: when the user denies one action and chooses to
		// stop/redirect, the remaining tool calls in the same assistant turn must NOT
		// run — otherwise denying edit #1 still silently applies edits #2, #3 (the
		// "I said no but it kept editing" bug). Every tool_use still needs a paired
		// tool_result, so the skipped ones get a benign one rather than being dropped.
		if s.turn.interrupted || s.turn.redirected || ctx.Err() != nil {
			skip := "skipped — you stopped this turn"
			if s.turn.redirected && !s.turn.interrupted {
				skip = "skipped — the user redirected; see their instruction on the denied action above"
			}
			results[i] = wire.Block{Type: "tool_result", ToolUseID: u.ID, Content: skip, IsError: true}
			continue
		}
		if !isParallelSafe(u.Name) {
			if err := s.beforeSideEffectingTool(u); err != nil {
				s.turn.interrupted = true
				s.turn.fatalErr = fmt.Errorf("checkpoint before %s (%s): %w", u.Name, u.ID, err)
				msg := "aborted: pre-dispatch checkpoint failed before executing side-effecting tool"
				results[i] = wire.Block{Type: "tool_result", ToolUseID: u.ID, Content: msg, ContentBlocks: []wire.Block{wire.TextBlock(msg)}, IsError: true}
				continue
			}
			toolCtx, endTool := s.BeginSleepWork(batchDispCtx, "tool:"+u.Name)
			result(toolCtx, i, u) // mutating tool: serial, in place
			endTool()
			if err := s.afterToolResult(u, results[i], true); err != nil {
				s.turn.interrupted = true
				s.turn.fatalErr = fmt.Errorf("checkpoint after %s (%s): %w", u.Name, u.ID, err)
			}
			continue
		}
		toolCtx, endTool := s.BeginSleepWork(ctx, "tool:"+u.Name)
		wg.Add(1)
		go func(toolCtx context.Context, endTool func(), i int, u wire.Block) {
			defer wg.Done()
			defer endTool()
			select {
			case sem <- struct{}{}:
				defer func() { <-sem }()
			case <-toolCtx.Done():
				msg := "cancelled before execution: " + toolCtx.Err().Error()
				results[i] = wire.Block{
					Type:          "tool_result",
					ToolUseID:     u.ID,
					Content:       msg,
					ContentBlocks: []wire.Block{wire.TextBlock(msg)},
					IsError:       true,
				}
				return
			}
			result(toolCtx, i, u)
			_ = s.afterToolResult(u, results[i], false)
		}(toolCtx, endTool, i, u)
	}
	endBatchDisp()
	wg.Wait()
	return results
}

// isParallelSafe reports whether a tool has no side effects and can run
// concurrently with others in the same turn. Mutating tools (edit, bash, todo)
// and anything needing approval stay serial.
func isParallelSafe(name string) bool {
	switch name {
	case tools.ReadFile, tools.ListDir, tools.Glob, tools.Ripgrep, tools.CodeQuery, tools.RepoMap, tools.GitDiff, tools.Memcode, tools.Explore, tools.Trace, tools.Knowledge:
		return true
	case tools.BrowserScreenshot, tools.BrowserText, tools.BrowserConsole, tools.BrowserListTabs:
		return true // read-only browser tools — safe to run concurrently
		// NOT BrowserEval: it runs arbitrary JS, gates at Dangerous, and mutates — stays serial.
	}
	return false
}

// execute runs one proposed tool call under the permission gate, capturing
// events, and returns the result as structured content blocks plus an error flag.
func (s *Session) execute(ctx context.Context, u wire.Block) toolResult {
	s.mu.Lock()
	s.metrics.toolCalls++
	seq := s.metrics.toolCalls
	if s.readOnly {
		s.noteExplorerBreadcrumbLocked(u)
	}
	s.mu.Unlock()
	s.liveTools.Add(1)
	// Redact the tool input before it is persisted — the model may pass a secret
	// (e.g. a bearer token in a command).
	s.emit(ctx, events.KindToolCalled, map[string]any{"tool": u.Name, "input": s.redactor.Redact(string(u.Input))})
	tr := s.dispatch(ctx, u)
	s.mu.Lock()
	if tr.isError {
		s.metrics.toolErrors++
	}
	s.noteCompletionBlockerLocked(seq, u, tr)
	s.mu.Unlock()
	// Central guarantee: no known secret value ever reaches the model — redact
	// the text of every block (images carry no text).
	for i := range tr.blocks {
		if tr.blocks[i].Type == "text" {
			tr.blocks[i].Text = s.redactor.Redact(tr.blocks[i].Text)
		}
	}
	return tr
}

// noteCompletionBlockerLocked records failed tools that are themselves a
// deliverable the user can inspect (PR creation, artifact publish, etc.). The
// todo tracker refuses to mark work done while one is unresolved, so a model
// cannot paper over "GitHub(create PR) · failed" with "Task(done)".
func (s *Session) noteCompletionBlockerLocked(seq int, u wire.Block, tr toolResult) {
	if u.Name == tools.Bash && !tr.isError && s.metrics.blockerLabel == "test run" {
		var in tools.BashInput
		if json.Unmarshal(u.Input, &in) == nil && looksLikeTest(in.Command) {
			s.metrics.blockerSeq = 0
			s.metrics.blockerLabel = ""
			s.metrics.blockerDetail = ""
			return
		}
	}
	label, ok := completionBlockerLabel(u)
	if !ok {
		return
	}
	if tr.isError {
		s.metrics.blockerSeq = seq
		s.metrics.blockerLabel = label
		s.metrics.blockerDetail = s.redactor.Redact(firstLine(tr.text()))
		return
	}
	if s.metrics.blockerLabel == label {
		s.metrics.blockerSeq = 0
		s.metrics.blockerLabel = ""
		s.metrics.blockerDetail = ""
	}
}

func completionBlockerLabel(u wire.Block) (string, bool) {
	switch u.Name {
	case tools.RunTests:
		return "test run", true
	case tools.Diagnostics:
		return "diagnostics check", true
	case tools.GitHub:
		var in tools.GitHubInput
		if json.Unmarshal(u.Input, &in) != nil {
			return "", false
		}
		switch in.Action {
		case "pr_create":
			return "GitHub create PR", true
		case "comment":
			return "GitHub comment", true
		}
	case tools.Artifact:
		var in tools.ArtifactInput
		if json.Unmarshal(u.Input, &in) != nil {
			return "", false
		}
		switch in.Action {
		case "publish":
			return "artifact publish", true
		case "update":
			return "artifact update", true
		case "delete":
			return "artifact delete", true
		}
	case tools.Websites:
		var in tools.WebsitesInput
		if json.Unmarshal(u.Input, &in) != nil {
			return "", false
		}
		switch in.Action {
		case "create":
			return "websites create", true
		case "build":
			return "websites build", true
		case "edit":
			return "websites edit", true
		case "publish":
			return "websites publish", true
		case "unpublish":
			return "websites unpublish", true
		case "delete":
			return "websites delete", true
		case "update":
			return "websites update", true
		case "assets_upload":
			return "websites assets_upload", true
		case "assets_delete":
			return "websites assets_delete", true
		}
	}
	return "", false
}

func (s *Session) dispatch(ctx context.Context, u wire.Block) toolResult {
	// A reader sub-agent has no mutating tools; reject them defensively even if one
	// is somehow proposed (they aren't advertised — see toolDefs). Bash is the
	// exception: it's the gated inspect shell (read-only commands run, mutating ones
	// are gated/rejected per-command in bash()).
	if s.isResearchMode(ctx) {
		switch u.Name {
		case tools.EnterPlan, tools.CancelPlan, tools.ExecutePlan,
			tools.Dispatch, tools.Agent, tools.Monitor, tools.Site, tools.Todo, tools.MCPCodeExec:
			return errResult("denied: " + u.Name + " is unavailable in /research mode")
		}
	}
	if (s.readOnly || s.chatReadOnly) && isMutatingTool(u.Name) && u.Name != tools.Bash {
		who := "read-only explorer"
		switch {
		case s.planCtl.Planning():
			who = "plan mode (research only — no edits until you execute)"
		case s.chatReadOnly:
			who = "a Read Only session (no edits until you leave Read Only — e.g. /plan then Execute)"
		}
		return errResult("denied: this is a " + who + " (no " + u.Name + ")")
	}
	// Tool policy: enforcement at execution too, so a hallucinated call to a
	// tool the policy hid fails closed instead of running.
	if !s.toolPolicy.Empty() && !s.toolPolicy.Allows(u.Name) {
		return errResult("denied: the tool " + u.Name + " is disabled by this agent's tool policy")
	}
	// explore fans out read-only sub-agents (chat + plan), but never nests: an
	// explorer can't spawn more explorers.
	if u.Name == tools.Explore && s.readOnly {
		return errResult("denied: an explorer can't fan out more explorers (no nesting) — investigate with read_file/ripgrep and report instead")
	}
	// Read-only explorers never egress; web is the executive session's call.
	if (u.Name == tools.WebSearch || u.Name == tools.Fetch || u.Name == tools.Artifact || u.Name == tools.Websites) && s.readOnly {
		return errResult("denied: web_search/fetch/artifact/websites aren't available to read-only explorers; gather external facts in the main session")
	}
	// Explorers don't ask the user (only the top-level agent/planner is HITL).
	if s.readOnly && u.Name == tools.AskUser {
		return errResult("denied: a read-only explorer can't do that — investigate and report instead")
	}
	// Read-only gather telemetry (counts only — never blocks; the model decides when it's
	// read enough, and a re-read of changed state must always run).
	s.noteGather(u.Name, u.Input)
	if s.toolNotify != nil {
		s.toolNotify(toolActivityLabel(u.Name, u.Input))
	}
	// A direct call to a deferred tool is honored (and turns it on): the model
	// may know it from earlier in the conversation. Permission gates below are
	// unchanged.
	if tools.IsDeferred(u.Name) {
		s.enableCapability(u.Name)
	}
	switch u.Name {
	case tools.CapabilityTool:
		return s.capabilityTool(u.Input)
	case tools.ReadFile:
		return s.readFile(ctx, u.Input)
	case tools.ListDir:
		return s.listDir(u.Input)
	case tools.Glob:
		return s.globFiles(ctx, u.Input)
	case tools.Ripgrep:
		return s.ripgrep(ctx, u.Input)
	case tools.CodeQuery:
		return s.codeQuery(ctx, u.Input)
	case tools.GitDiff:
		return s.gitDiff(ctx, u.Input)
	case tools.EditFile:
		return s.editFile(ctx, u.Input)
	case tools.ApplyPatch:
		return s.applyPatch(ctx, u.Input)
	case tools.Bash:
		return s.bash(ctx, u.Input)
	case tools.Monitor:
		return s.monitorTool(ctx, u.Input)
	case tools.MCPCodeExec:
		return s.codeExec(ctx, u.Input)
	case tools.Memcode:
		return s.memcodeTool(ctx, u.Input)
	case tools.Todo:
		return s.todoTool(ctx, u.Input)
	case tools.Explore:
		return s.exploreTool(ctx, u.Input)
	case tools.WebSearch:
		return s.webSearchTool(ctx, u.Input)
	case tools.Fetch:
		return s.fetchTool(ctx, u.Input)
	case tools.Trace:
		return s.traceTool(ctx, u.Input)
	case tools.AskUser:
		return s.askUserTool(ctx, u.Input)
	case tools.Skill:
		return s.useSkill(ctx, u.Input)
	case tools.Script:
		return s.useScript(ctx, u.Input)
	case tools.Task:
		var in taskToolInput
		if err := json.Unmarshal(u.Input, &in); err != nil {
			return errResult("bad task input: " + err.Error())
		}
		return textResult(s.useTask(ctx, in))
	case tools.Knowledge:
		return s.useKnowledge(u.Input)
	case tools.EnterPlan:
		return s.enterPlanTool(ctx, u.Input)
	case tools.CancelPlan:
		return s.cancelPlanTool(ctx, u.Input)
	case tools.Reasoning:
		return s.reasoningTool(ctx, u.Input)
	case tools.ExecutePlan:
		return s.executePlanTool(ctx, u.Input)
	case tools.Dispatch:
		return s.dispatchTool(ctx, u.Input)
	case tools.Agent:
		return s.agentTool(ctx, u.Input)
	case tools.RecallPlan:
		return s.recallPlanTool(ctx, u.Input)
	case tools.PreferenceSignal:
		return s.preferenceSignalTool(ctx, u.Input)
	case tools.UserPolicy:
		return s.policyTool(ctx, u.Input)
	case tools.BrowserNavigate:
		return s.browserNavigateTool(ctx, u.Input)
	case tools.BrowserClick:
		return s.browserClickTool(ctx, u.Input)
	case tools.BrowserType:
		return s.browserTypeTool(ctx, u.Input)
	case tools.BrowserScreenshot:
		return s.browserScreenshotTool(ctx, u.Input)
	case tools.BrowserEval:
		return s.browserEvalTool(ctx, u.Input)
	case tools.BrowserText:
		return s.browserTextTool(ctx, u.Input)
	case tools.BrowserScroll:
		return s.browserScrollTool(ctx, u.Input)
	case tools.BrowserPressKey:
		return s.browserPressKeyTool(ctx, u.Input)
	case tools.BrowserHover:
		return s.browserHoverTool(ctx, u.Input)
	case tools.BrowserSelect:
		return s.browserSelectTool(ctx, u.Input)
	case tools.BrowserBack:
		return s.browserBackTool(ctx, u.Input)
	case tools.BrowserForward:
		return s.browserForwardTool(ctx, u.Input)
	case tools.BrowserConsole:
		return s.browserConsoleTool(ctx, u.Input)
	case tools.BrowserNewTab:
		return s.browserNewTabTool(ctx, u.Input)
	case tools.BrowserSwitchTab:
		return s.browserSwitchTabTool(ctx, u.Input)
	case tools.BrowserCloseTab:
		return s.browserCloseTabTool(ctx, u.Input)
	case tools.BrowserWait:
		return s.browserWaitTool(ctx, u.Input)
	case tools.BrowserUpload:
		return s.browserUploadTool(ctx, u.Input)
	case tools.BrowserResize:
		return s.browserResizeTool(ctx, u.Input)
	case tools.BrowserListTabs:
		return s.browserListTabsTool(ctx, u.Input)
	case tools.MCP:
		return s.mcpTool(ctx, u.Input)
	case tools.MCPResource:
		return s.mcpResourceTool(ctx, u.Input)
	case tools.MCPPrompt:
		return s.mcpPromptTool(ctx, u.Input)
	case tools.GwOverview, tools.GwChannel, tools.GwPairing, tools.GwProject, tools.GwAgent, tools.GwSchedule, tools.GwService,
		tools.GwPolicy, tools.GwGrant, tools.GwWake, tools.GwInbox, tools.GwAnswer, tools.GwJournal, tools.GwDoctor, tools.GwBrowser:
		return s.adminTool(ctx, u.Name, u.Input)
	case tools.GitHub:
		return s.githubTool(ctx, u.Input)
	case tools.RunTests:
		return s.runTestsTool(ctx, u.Input)
	case tools.Diagnostics:
		return s.diagnosticsTool(ctx, u.Input)
	case tools.CodeNav:
		return s.codeNavTool(ctx, u.Input)
	case tools.RepoMap:
		return s.repoMapTool(ctx, u.Input)
	case tools.Artifact:
		return s.artifactTool(ctx, u.Input)
	case tools.Websites:
		return s.websitesTool(ctx, u.Input)
	case tools.Site:
		return s.siteTool(ctx, u.Input)
	default:
		if s.mcp.Has(u.Name) { // a namespaced MCP tool name (compat alias for mcp{action:"call"})
			return s.invokeMCP(ctx, mcpOriginDirect, u.Name, u.Input, nil)
		}
		return errResult("unknown tool: " + u.Name)
	}
}

// enterPlanTool is the model's door into plan mode — the same flow /plan opens (research-only
// tools, the planner prompt, clarifying questions, then a proposed plan the USER approves). It
// transitions at this tool-execution boundary, so plan mode owns the NEXT turn cleanly. Idempotent;
// the human still owns approve/execute (the model gets no path to self-approve — see cancelPlanTool).
func (s *Session) enterPlanTool(ctx context.Context, in json.RawMessage) toolResult {
	if s.planCtl.IsApplying() {
		return errResult("An approved plan is already applying. No phase change occurred.")
	}
	if s.planCtl.Planning() {
		return textResult("already in plan mode — keep researching, ask any clarifying questions, then propose the plan for the user to approve.")
	}
	var p tools.EnterPlanInput
	if err := json.Unmarshal(in, &p); err != nil {
		return errResult("enter_plan: malformed input: " + err.Error())
	}
	opts := []PlanOpt{WithTask(s.lastUserText)}
	if p.Yolo {
		opts = append(opts, WithYolo())
	}
	if !s.EnterPlan(ctx, opts...) {
		return errResult("Plan mode did not start. No new plan was opened.")
	}
	s.AnnouncePlan(p.Yolo)
	return textResult("Entered plan mode. Research the task with read-only tools, ASK the user clarifying questions on any decision-blocking fork, then present a concrete step-by-step plan. Do NOT edit or execute — the user approves the plan before anything runs.")
}

// AnnouncePlan prints the standard ⏺ Plan tool-marker line for both /plan
// (slash command) and enter_plan (tool call). Auto-approval is a plan-handoff
// option, never a permission mode.
func (s *Session) AnnouncePlan(autoApprove bool) {
	status := "entering plan mode"
	if autoApprove {
		status = "entering plan mode (auto-approve)"
	}
	s.toolLine(true, "Plan", "", status, false)
}

// cancelPlanTool CANCELS plan mode on the user's behalf (they changed their mind / want out). Cancel
// ONLY: it returns to normal chat and executes NOTHING. Approving-and-executing a plan is the user's
// explicit action (the approval selector), never the model's — so this hardwires approved=false and
// the model is never offered a self-approve path. The result text plans for the MISTAKEN call too
// (a model finishing research and reaching for "exit plan" out of Claude Code habit): it states the
// consequence bluntly and gives the recovery path, so the model can't narrate a plan that isn't there.
func (s *Session) cancelPlanTool(ctx context.Context, _ json.RawMessage) toolResult {
	if !s.planCtl.Planning() {
		return textResult("not in plan mode — nothing to cancel.")
	}
	s.ExitPlan(ctx, false) // approved=false: cancel, never execute
	s.toolLine(true, "Plan", "", "cancelled", false)
	return textResult("Plan mode CANCELLED — the plan was ABANDONED. Nothing was presented to the user and nothing will execute. There is NO plan on the table now, so do not describe one as ready. If the user did NOT ask you to stop planning, this call was a mistake: say so briefly, re-enter plan mode with enter_plan (your research is still in this conversation), and FINISH by writing the plan as your reply — prose, no tool call.")
}

// executePlanTool is the model's APPROVED-execute path: the user, after seeing the plan, told it
// to go. It flips the state machine into the apply phase (ExitPlan approved=true pins the plan as
// the contract and sets Applying) — runTurn then chains straight into execution. This is the fix
// for "typed execute didn't enter the execution phase": the transition is now an explicit,
// state-aware tool call instead of the gate silently treating the message as a plan revision. The
// human still decides (the tool fires only on their execute instruction); the model never
// self-approves on its own initiative (see the tool description), and the apply phase still
// prompts on catastrophic ops.
func (s *Session) executePlanTool(ctx context.Context, _ json.RawMessage) toolResult {
	if !s.planCtl.Planning() {
		return textResult("not in plan mode — there's no plan to execute.")
	}
	if _, draft := s.planCtl.Snapshot(); strings.TrimSpace(draft) == "" && strings.TrimSpace(s.lastText) == "" {
		return errResult("no plan has been proposed yet — present the plan first, then execute once the user approves.")
	}
	s.ExitPlan(ctx, true) // approved=true: pin the plan as the contract, enter the apply phase
	if !s.planCtl.IsApplying() {
		// ExitPlan only arms the apply when there's a plan to run; nothing was pinned.
		return errResult("no plan has been proposed yet — present the plan first, then execute once the user approves.")
	}
	if s.ReadOnlyChat() {
		s.toolLine(true, "Plan", "", "approved (Read Only active)", false)
		return textResult("Plan approved — Read Only remains active, so mutating tools stay blocked until the user explicitly switches permission mode (/mode or Shift+Tab).")
	}
	s.toolLine(true, "Plan", "", "approved — executing", false)
	return textResult("Plan approved — entering the execution phase now. Implement the plan's steps in order.")
}

// exploreTool spawns a read-only sub-agent to investigate one facet and returns
// its findings. Multiple explore calls in a turn run concurrently (explore is
// parallel-safe), each as its own read-only session whose tool calls/narration
// go to io.Discard — only this compact marker and the finding surface. This is
// the model-driven map/reduce: the model emits N explore() calls (map), each
// runs, and the model synthesizes the returned findings (reduce).
func (s *Session) exploreTool(ctx context.Context, input json.RawMessage) toolResult {
	var in tools.ExploreInput
	if err := json.Unmarshal(input, &in); err != nil {
		return errResult(err.Error())
	}
	if cancelTarget := strings.TrimSpace(in.Cancel); cancelTarget != "" {
		cancelled, summaries, found := s.cancelExploreByTarget(cancelTarget)
		if !found {
			if strings.EqualFold(cancelTarget, "all") {
				s.toolLine(true, "Explore", "cancel", "none active", false)
				return textResult("No active retained Explore handles were running.")
			}
			s.toolLine(true, "Explore", cancelTarget, "not active", false)
			return textResult(fmt.Sprintf("Explore handle %q is no longer active (already finished or cancelled).", cancelTarget))
		}
		s.toolLine(true, "Explore", strings.Join(cancelled, ","), "cancelled", false)
		return textResult("Cancelled retained Explore work (" + strings.Join(cancelled, ", ") + ") and suppressed any stale background report.\nPartial progress before cancellation:\n- " + strings.Join(summaries, "\n- "))
	}
	if waitID := strings.TrimSpace(in.Wait); waitID != "" {
		h := s.getExploreHandle(waitID)
		if h == nil {
			return errResult(fmt.Sprintf("unknown or already-completed explore handle %q.", waitID))
		}
		h.mu.Lock()
		wasCancelled := h.cancelled
		alreadyDelivered := h.deliveredBg
		res, err := h.res, h.err
		h.mu.Unlock()
		if wasCancelled {
			return errResult(fmt.Sprintf("explore handle %s was cancelled.", waitID))
		}
		if alreadyDelivered {
			s.removeExploreHandle(waitID)
			if err != nil {
				return s.workerFailed("explore", err)
			}
			return textResult(s.spillReport("explore-"+h.scopeLabel(), s.redactor.Redact(res.Text)))
		}
		return s.awaitExploreHandle(ctx, h)
	}

	q := strings.TrimSpace(in.Question)
	if q == "" {
		return errResult("explore needs a `question` (or `cancel` / `wait` for a retained handle).")
	}
	if f := strings.TrimSpace(in.Focus); f != "" {
		q += " (focus on: " + f + ")"
	}
	h := s.startExploreHandle(q, in.Scope)
	return s.awaitExploreHandle(ctx, h)
}

func (s *Session) awaitExploreHandle(ctx context.Context, h *exploreHandle) toolResult {
	scope := h.scopeLabel()
	finishInline := func() toolResult {
		h.mu.Lock()
		h.consumed = true
		res, err := h.res, h.err
		h.mu.Unlock()
		s.dropBackgroundTag("explore:" + h.id)
		s.removeExploreHandle(h.id)
		if err != nil {
			s.toolLine(true, "Explore", scope, "failed", true)
			s.printf("%s\n", metaStyle.Render("  ⎿ failed: "+clip(err.Error(), 200)))
			return s.workerFailed("explore", err)
		}
		status := fmt.Sprintf("%d tools", res.ToolCalls)
		if res.ServedBy != "" {
			status += " · " + res.ServedBy
		}
		s.toolLine(true, "Explore", scope, status, false)
		s.printf("%s\n", metaStyle.Render("   "+strings.TrimSpace(h.question)))
		return textResult(s.spillReport("explore-"+scope, s.redactor.Redact(res.Text)))
	}

	ticker := time.NewTicker(15 * time.Millisecond)
	defer ticker.Stop()
	for {
		select {
		case <-h.done:
			return finishInline()
		case <-ctx.Done():
			_, _, _ = s.cancelExploreByTarget(h.id)
			<-h.done
			s.toolLine(true, "Explore", scope, "failed", true)
			s.printf("%s\n", metaStyle.Render("  ⎿ failed: "+clip(ctx.Err().Error(), 200)))
			return s.workerFailed("explore", ctx.Err())
		case <-ticker.C:
			if s.turn != nil && s.turn.interrupted {
				_, _, _ = s.cancelExploreByTarget(h.id)
				<-h.done
				s.toolLine(true, "Explore", scope, "interrupted", true)
				return errResult("explore interrupted: the user stopped this turn")
			}
			if s.canYieldExploreOnSteer() && s.hasPendingSteers() {
				if !s.detachExploreHandle(h) {
					<-h.done
					return finishInline()
				}
				partial := h.partialSummary(s.redactor.Redact)
				s.toolLine(true, "Explore", scope, "retained "+h.id, false)
				return textResult(fmt.Sprintf(
					"[Explore retained as handle %s while reading new user steering]\n"+
						"scope: %s\nquestion: %s\nprogress so far: %s\n\n"+
						"This read-only investigation is still running in the background so useful work is not discarded. "+
						"Read the user's steering message that follows:\n"+
						"- If their correction invalidates or supersedes this investigation, cancel it immediately with explore{\"cancel\":%q} (or \"all\").\n"+
						"- If their guidance is additive and you still want these findings now, call explore{\"wait\":%q} — or continue other work and its finished report will fold in automatically.",
					h.id, scope, h.question, partial, h.id, h.id))
			}
		}
	}
}

func (s *Session) canYieldExploreOnSteer() bool {
	return !s.readOnly && s.purpose == llm.MainLoop
}

func (s *Session) noteExplorerBreadcrumbLocked(u wire.Block) {
	if len(s.recentBreadcrumbs) >= 6 {
		return
	}
	var crumb string
	switch u.Name {
	case tools.ReadFile:
		var in tools.ReadFileInput
		if json.Unmarshal(u.Input, &in) == nil && in.Path != "" {
			crumb = in.Path
		}
	case tools.Ripgrep:
		var in tools.RipgrepInput
		if json.Unmarshal(u.Input, &in) == nil && in.Query != "" {
			crumb = "rg:" + clip(in.Query, 32)
		}
	case tools.Glob:
		var in tools.GlobInput
		if json.Unmarshal(u.Input, &in) == nil && in.Pattern != "" {
			crumb = "glob:" + clip(in.Pattern, 32)
		}
	case tools.ListDir:
		var in tools.ListDirInput
		if json.Unmarshal(u.Input, &in) == nil && in.Path != "" {
			crumb = "ls:" + in.Path
		}
	}
	if crumb == "" {
		crumb = u.Name
	}
	crumb = s.redactor.Redact(crumb)
	for _, existing := range s.recentBreadcrumbs {
		if existing == crumb {
			return
		}
	}
	s.recentBreadcrumbs = append(s.recentBreadcrumbs, crumb)
}

const (
	// reportSpillThreshold: a sub-agent report longer than this is written to
	// disk whole and returned as digest + read_file pointer. A 275-tool-call
	// explore whose report gets truncated in-conversation is the most expensive
	// possible way to produce nothing — the audited session ran the same explore
	// three times because its report didn't fit. On disk it participates in
	// range reads and eviction like any file.
	reportSpillThreshold = 16 * 1024
	reportSpillDigest    = 4 * 1024 // how much of the report stays inline as the digest
)

// spillReport persists an oversized sub-agent report under the session dir and
// returns a digest plus a read_file pointer to the full text. Under the
// threshold (or on any write failure) the report passes through unchanged —
// spilling is an optimization, never a failure mode. text must already be
// redacted (it is written to disk verbatim).
func (s *Session) spillReport(kind, text string) string {
	if len(text) <= reportSpillThreshold || s.sessionID == "" {
		return text
	}
	dir := filepath.Join(statedir.For(s.root), "sessions", s.sessionID, "reports")
	seq := s.nextArtifactSeq(true)
	name := fmt.Sprintf("%03d-%s.md", seq, sanitizeReportKind(kind))
	fullPath, err := writeImmutableSessionFile(dir, name, []byte(text))
	if err != nil {
		return text
	}
	s.recordSpilledArtifact(fullPath, kind, len(text))
	cut := reportSpillDigest
	if i := strings.LastIndexByte(text[:cut], '\n'); i > cut/2 {
		cut = i // break at a line boundary so the digest doesn't end mid-sentence
	}
	return text[:cut] + fmt.Sprintf(
		"\n\n[report continues — %s total. Full text saved to %s; read_file it (use start_line/end_line for sections).]",
		byteCount(len(text)), fullPath)
}

// sanitizeReportKind makes a report label filename-safe.
func sanitizeReportKind(kind string) string {
	kind = strings.Map(func(r rune) rune {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '-', r == '_':
			return r
		}
		return '-'
	}, kind)
	if len(kind) > 40 {
		kind = kind[:40]
	}
	return kind
}

// agentTool is the first-class `agent` tool: spawn a sub-agent on the session's model,
// read-only or mutating, run it to completion, and return its result to the
// calling model. This is the unified primitive — explore is its read-only-research sugar, and
// (Phase 2) background runs reuse it via the jobs registry.

// workerFailed reports a delegated worker's failure back to the model, and — when
// the cause is terminal (auth, billing, or a request WE malformed) — also arms the
// turn's fatal error so the loop stops instead of letting the model retry.
//
// A worker that died on a 400 will die on the next 400 identically. Handed back as
// a plain tool error it reads as "that had a bad day, try again", and the model
// does, forever: a dropped Gemini thought-signature produced ~150 identical failed
// calls over 12 minutes before the run gave up on a timeout, with the real cause
// never surfacing anywhere the user could see it.
func (s *Session) workerFailed(kind string, err error) toolResult {
	if llm.IsTerminal(err) {
		s.mu.Lock()
		if s.turn != nil && s.turn.fatalErr == nil {
			s.turn.fatalErr = fmt.Errorf("%s: %w", kind, err)
		}
		s.mu.Unlock()
	}
	return errResult(kind + " failed: " + err.Error())
}

func (s *Session) agentTool(ctx context.Context, input json.RawMessage) toolResult {
	var in tools.AgentInput
	if err := json.Unmarshal(input, &in); err != nil {
		return errResult(err.Error())
	}
	task := strings.TrimSpace(in.Task)
	if task == "" {
		return errResult("agent needs a `task`.")
	}
	if c := strings.TrimSpace(in.Context); c != "" {
		task = "Context:\n" + c + "\n\nTask:\n" + task
	}
	// Background: run detached (reuse the jobs registry) and report the RESULT back to the LLM
	// when it finishes (report-back=true) — unlike fire-and-forget dispatch. The completion poll
	// feeds the persisted result into the engine as a new turn (see vxui agentDoneNotifications).
	// A background agent runs unattended on a substantial task — on the session's
	// pinned model, like every other delegated worker.
	if in.Background {
		env, err := s.ChildBindingEnv()
		if err != nil {
			s.toolLine(true, "Agent", clip(task, 60), "failed", true)
			return errResult("agent (background) cannot start without a model binding: " + err.Error())
		}
		job, err := detachedjobs.SpawnWithSpec(detachedjobs.SpawnSpec{Root: s.root, Task: task, Mode: string(permissions.ModeAuto),
			BrowserMode: browserMode(s.browserEnabled), ReportBack: true, Env: env})
		if err != nil {
			s.toolLine(true, "Agent", clip(task, 60), "failed", true)
			return errResult("agent (background) failed to start: " + err.Error())
		}
		s.noteDetachedJob(job.ID)
		s.toolLine(true, "Agent", clip(task, 60), "background "+job.ID, false)
		return textResult(fmt.Sprintf("started background agent %s (pid %d). It runs detached; "+
			"its RESULT will be delivered back to you as a new turn when it finishes — keep working in the "+
			"meantime, don't wait. Check /agents for status.", job.ID, job.PID))
	}
	res, err := s.spawnAgent(ctx, AgentSpec{Task: task, ReadOnly: in.ReadOnly, Purpose: llm.Agent})
	if err != nil {
		s.toolLine(true, "Agent", clip(task, 60), "failed", true)
		s.printf("%s\n", metaStyle.Render("  ⎿ failed: "+clip(err.Error(), 200)))
		return s.workerFailed("agent", err)
	}
	status := fmt.Sprintf("%d tools", res.ToolCalls)
	if res.ServedBy != "" {
		status += " · " + res.ServedBy
	}
	s.toolLine(true, "Agent", clip(task, 60), status, false)
	return textResult(s.spillReport("agent", s.redactor.Redact(res.Text)))
}

// dispatchTool offloads a discrete block of work to a hands-off background sub-agent.
// It reuses jobs.Spawn (the same detached-child primitive as `memcode run
// --background`): the sub-agent runs the full mutating agent loop as a separate OS
// process, serialized behind the repo writer lock, with NO prompts or clarifying
// questions (a headless child with stdin=nil auto-denies unapproved writes and
// auto-skips ask_user on EOF). Fire-and-forget: the tool returns the job id
// immediately and the main session keeps going. The TUI footer tracks the live
// agent count and surfaces a done-notification when the sub-agent finishes.
func (s *Session) dispatchTool(ctx context.Context, input json.RawMessage) toolResult {
	var in tools.DispatchInput
	if err := json.Unmarshal(input, &in); err != nil {
		return errResult(err.Error())
	}
	task := strings.TrimSpace(in.Task)
	if task == "" {
		return errResult("dispatch needs a `task`.")
	}
	mode := strings.TrimSpace(in.Mode)
	if mode == "" {
		mode = string(permissions.ModeAuto) // a backgrounded agent can't answer prompts
	} else if mode != string(permissions.ModeAuto) && mode != string(permissions.ModeAllowAll) {
		return errResult("dispatch `mode` must be \"auto\" or \"allow-all\" (got " + mode + ")")
	}
	// In --ask mode, dispatching an autonomous mutating agent is a bigger commitment than
	// a single edit — the sub-agent edits/runs commands FREELY with no further prompts. Gate
	// it behind explicit approval. This deliberately does NOT honor the session's
	// "don't ask again for edits" grant (editsAllowed): that covers individual edits, not
	// launching a whole sub-agent. Each dispatch prompts fresh in --ask.
	if s.effectiveMode() == permissions.ModeAsk {
		d := s.askApproval(ctx, ApprovalRequest{
			Title:  clip(task, 60),
			Label:  "Dispatch sub-agent",
			Detail: fmt.Sprintf("hands-off %s-mode agent that edits and runs commands without further prompts", mode),
			Risk:   permissions.Medium.String(),
		})
		if !d.Allow {
			s.toolLine(true, "Dispatch", clip(task, 60), "denied", true)
			return errResult("dispatch denied: " + orEmpty(d.Reason, "the user did not approve launching the sub-agent"))
		}
	}
	env, err := s.ChildBindingEnv()
	if err != nil {
		s.toolLine(true, "Dispatch", clip(task, 60), "failed", true)
		return s.workerFailed("dispatch", err)
	}
	job, err := detachedjobs.SpawnWithSpec(detachedjobs.SpawnSpec{Root: s.root, Task: task, Mode: mode,
		BrowserMode: browserMode(s.browserEnabled), Env: env})
	if err != nil {
		s.toolLine(true, "Dispatch", clip(task, 60), "failed", true)
		s.printf("%s\n", metaStyle.Render("  ⎿ failed: "+clip(err.Error(), 200)))
		return s.workerFailed("dispatch", err)
	}
	s.noteDetachedJob(job.ID)
	s.toolLine(true, "Dispatch", clip(task, 60), fmt.Sprintf("started %s (pid %d)", job.ID, job.PID), false)
	return textResult(fmt.Sprintf("dispatched sub-agent %s (pid %d) — running hands-off in %s mode.\n"+
		"this is FIRE-AND-FORGET: the result goes to the USER (footer agent count + scrollback notification), NOT back to you as a tool result.\n"+
		"you will NOT learn whether the sub-agent succeeded, failed, or what it changed — so do not dispatch work you need to follow up on.\n"+
		"the user can check /agents or `memcode jobs logs %s`, or stop it with /agents stop %s.",
		job.ID, job.PID, mode, job.ID, job.ID))
}

// webSearchTool searches the web for a query via the provider's server-side web
// search. Marker: ⏺ Web Search(<query>).
func (s *Session) webSearchTool(ctx context.Context, input json.RawMessage) toolResult {
	var in tools.WebSearchInput
	if err := json.Unmarshal(input, &in); err != nil {
		return errResult(err.Error())
	}
	query := strings.TrimSpace(in.Query)
	if query == "" {
		return errResult("web_search needs a `query`.")
	}
	ws, ok := s.prov.(provider.WebSearcher)
	if !ok {
		s.toolLine(true, "Web Search", query, "unavailable", true)
		return errResult("web search is not available with the current provider.")
	}
	// Print the marker BEFORE the (multi-second, blocking) call so the card shows at
	// call time, not after the result lands.
	s.toolLine(true, "Web Search", query, "", false)
	sctx, err := s.sideCtx(ctx)
	ans := ""
	if err == nil {
		if mws, ok := s.prov.(provider.MeteredWebSearcher); ok && s.runner != nil {
			start := time.Now()
			var usage wire.Response
			ans, usage, err = mws.WebSearchMetered(sctx, query)
			s.runner.MeterSide(llm.Web, usage, err, start)
		} else {
			ans, err = ws.WebSearch(sctx, query)
		}
	}
	if err != nil {
		// Surface the real error inline — don't swallow it as a bare "· failed".
		s.printf("%s\n", metaStyle.Render("  ⎿ failed: "+clip(err.Error(), 200)))
		return errResult("web search failed: " + err.Error())
	}
	return textResult(s.redactor.Redact(ans))
}

// bashPreview is the short ⎿ output shown under a Bash marker: a brief muted peek at
// stdout (then stderr), so a noisy command (find/grep/test) doesn't flood scrollback.
// "(no output)" when silent. See linesPreview for the clip/truncate rules.
func bashPreview(stdout, stderr string, exitCode int) []string {
	var src string
	switch {
	case stdout != "":
		src = stdout
	case stderr != "":
		src = stderr
	default:
		if exitCode == 0 {
			return []string{"(no output)"}
		}
		return []string{fmt.Sprintf("exit %d", exitCode)}
	}
	return linesPreview(src, 4)
}

// linesPreview clips text to at most maxLines rows for a muted ⎿ preview under a tool
// marker: at most maxLines rows, then a "+N lines" note, each row truncated to one line
// (long lines end in …, never wrapped). Shared by bashPreview and the diagnostics tools
// (diagResult/lspDiagResult) so a long diagnostic dump gets the same short, scannable peek
// a Bash command's output does — instead of a bare red "N line(s)" marker with the actual
// errors visible only to the model, never to the user watching scrollback.
func linesPreview(text string, maxLines int) []string {
	if text == "" {
		return nil
	}
	lines := strings.Split(text, "\n")
	out := lines
	if len(lines) > maxLines {
		out = append(append([]string{}, lines[:maxLines]...), fmt.Sprintf("… +%d lines", len(lines)-maxLines))
	}
	for i, l := range out {
		out[i] = clip(l, 100) // truncate long lines to one row (…), never wrap
	}
	return out
}

// abnormalExitReason returns a legible reason a command did NOT exit normally — the turn was
// cancelled (Esc/Ctrl-C), the bash timeout fired, or it never started — so the UI and the model
// see "interrupted" / "timed out after 2m0s" instead of a meaningless "exit -1" (a signal-kill's
// exit code). "" means it exited normally; use the real exit code. cctx.Err() returns the exact
// context sentinel, so direct comparison is correct (no errors.Is needed).
func abnormalExitReason(cctx context.Context, runErr error, exitCode int) string {
	switch {
	case cctx.Err() == context.DeadlineExceeded:
		return fmt.Sprintf("timed out after %s", bashTimeout)
	case cctx.Err() == context.Canceled:
		return "interrupted"
	case exitCode < 0 && runErr != nil:
		return "could not run: " + runErr.Error()
	default:
		return ""
	}
}

// isMutatingTool reports whether a tool can change the repo or out-of-band
// state — these are withheld during read-only research (explorer / plan mode).
func isMutatingTool(name string) bool {
	switch name {
	case tools.EditFile, tools.ApplyPatch, tools.Bash, tools.Monitor, tools.Todo, tools.MCPCodeExec:
		return true
	}
	return false
}

// reviewTool is the strict read-only whitelist for the tooled plan reviewer — file
// reads, grep, listing, diff, and the deterministic code locator. Deliberately excludes
// bash (no shell execution) and every mutating/egress/sub-agent tool.
func reviewTool(name string) bool {
	switch name {
	case tools.ReadFile, tools.Ripgrep, tools.ListDir, tools.Glob, tools.GitDiff, tools.CodeQuery:
		return true
	}
	return false
}

// toolDefs returns the tools advertised to the model for the current mode.
func (s *Session) toolDefs() []wire.ToolDef {
	if s.adminMode {
		// Admin sessions get the admin registry plus a small file surface for
		// agent homes (instructions, memory, skills): read/edit/search/bash
		// and ask_user. No MCP, no browser, no repo/coding tools — config
		// changes go through the typed gw_* tools, which validate and
		// hot-reload.
		defs := tools.AdminDefs()
		adminExtra := map[string]bool{
			tools.AskUser: true, tools.ReadFile: true, tools.EditFile: true,
			tools.Bash: true, tools.Ripgrep: true, tools.Glob: true,
		}
		for _, d := range tools.Defs() {
			if adminExtra[d.Name] {
				defs = append(defs, d)
			}
		}
		return defs
	}
	defs := tools.Defs()
	out := make([]wire.ToolDef, 0, len(defs))
	for _, d := range defs {
		// A deferred capability's schema rides only once it is on (see
		// capabilities.go); until then the index line and `capability` stand in.
		if tools.IsDeferred(d.Name) && !s.enabledCaps[d.Name] {
			continue
		}
		if s.allowTool(d.Name) {
			out = append(out, d)
		}
	}
	if caps := s.availableCaps(); len(caps) > 0 {
		ids := make([]string, len(caps))
		for i, c := range caps {
			ids[i] = c.Tool
		}
		out = append(out, tools.CapabilityDef(ids))
	}
	// A website worker sees and verifies its site through the site tool.
	if s.site != nil && !s.readOnly {
		out = append(out, tools.SiteDef())
	}
	// Browser tools — only advertised when --chrome is set, and never to read-only
	// explorer sub-agents (the browser is an executive-session capability).
	if s.browserEnabled && !s.readOnly {
		for _, d := range tools.BrowserDefs() {
			if !s.allowTool(d.Name) {
				continue
			}
			out = append(out, d)
		}
	}
	// MCP tools go to the EXECUTIVE only (chat + plan), never to read-only explorer sub-agents
	// (like web/skill tools) — and each call is still gated per-tool in callMCP.
	if !s.readOnly {
		for _, d := range s.mcpToolDefs() {
			if !s.allowTool(d.Name) {
				continue
			}
			out = append(out, d)
		}
	}
	return out
}

// allowTool decides whether a tool is offered in the current mode.
//   - explore fans out read-only sub-agents. Offered in normal chat AND plan mode
//     (decompose a review/research task into parallel per-claim verifiers), but
//     NEVER nested inside an explorer (no sub-agents spawning sub-agents).
//   - explorers (read-only sub-agents): research tools + the bash inspect shell only.
//   - plan mode: research tools + bash + explore + ask_user + web_search/fetch.
//   - normal mode: everything, including explore.
func (s *Session) toolDefsFor(ctx context.Context) []wire.ToolDef {
	defs := s.toolDefs()
	if !s.isResearchMode(ctx) {
		return defs
	}
	out := make([]wire.ToolDef, 0, len(defs))
	for _, d := range defs {
		if s.allowToolIn(ctx, d.Name) {
			out = append(out, d)
		}
	}
	return out
}

func (s *Session) allowToolIn(ctx context.Context, name string) bool {
	if s.isResearchMode(ctx) {
		switch name {
		case tools.EnterPlan, tools.CancelPlan, tools.ExecutePlan,
			tools.Dispatch, tools.Agent, tools.Site, tools.Todo, tools.MCPCodeExec:
			return false
		}
	}
	return s.allowTool(name)
}

func (s *Session) allowTool(name string) bool {
	// The agent's tool policy (agents.<name>.toolsets / disabled_toolsets) is
	// the outermost filter: a tool outside it is never advertised. The risk
	// gate still judges every action of the tools that remain.
	if !s.toolPolicy.Empty() && !s.toolPolicy.Allows(name) {
		return false
	}
	if name == tools.Explore {
		return !s.readOnly // chat + plan, but no nesting inside an explorer
	}
	// Web tools (search / fetch) are available to the executive session — the MODEL
	// judges when a question needs current/external facts (the prompt sets the
	// repo-first policy). Only read-only explorers are hard-denied, so sub-agents
	// never egress on their own. A brittle keyword pre-gate used to hide these and
	// produced "I don't have internet" on obviously web-shaped asks; the model is a
	// far better judge of intent than a regex.
	if name == tools.WebSearch {
		// Server-side search is a memcode gateway side channel; a custom endpoint
		// has no search backend, so the def isn't advertised at all off-gateway
		// (the artifact gate pattern: capability-driven, no vendor cases). fetch
		// stays — it's a LOCAL HTTP fetch that merely loses its server-side
		// PDF/extraction escalation on an endpoint.
		return !s.readOnly && !s.endpointMode()
	}
	if name == tools.Fetch || name == tools.Trace {
		return !s.readOnly
	}
	// A detached job (gateway/channel, background) has no approver: a Dangerous-
	// gated tool would be auto-denied on every call outside allow-all, so don't
	// advertise a tool that can never run.
	if name == tools.BrowserEval && s.noApprover && s.effectiveMode() != permissions.ModeAllowAll {
		return false
	}
	if name == tools.Reasoning {
		// The executive session only: a read-only sub-agent must not recursively
		// delegate to another reasoning call (cost containment, no nesting).
		return !s.readOnly
	}
	if name == tools.Skill {
		// Offered to the executive (chat + plan) when skills were discovered — never to
		// read-only explorer sub-agents. Since the embedded built-in skills (skills/
		// builtin.go) are always discovered, this is effectively always on for the
		// executive: deliberate — a built-in skill the model can't load is useless.
		return !s.readOnly && len(s.skills) > 0
	}
	if name == tools.Knowledge {
		// memcode's built-in packs — offered to the executive (chat + plan), never to read-only
		// explorers. Always on (embedded catalog), unlike skill's discovery condition.
		return !s.readOnly
	}
	if name == tools.Artifact {
		// Publishing needs a memcode.ai account — the tool is invisible when the user
		// isn't logged in (like skill's discovery condition). Executive only; the
		// handler additionally restricts publish/update/delete to execution (list
		// works in plan mode for research).
		return !s.readOnly && os.Getenv(provider.EnvAPIToken) != ""
	}
	if name == tools.Websites {
		// Same account-gating shape as Artifact: invisible when logged out,
		// executive only; the handler further restricts the mutating actions
		// to execution (list/get/builds/preview/assets_list work in plan mode).
		return !s.readOnly && os.Getenv(provider.EnvAPIToken) != ""
	}
	if name == tools.MCPCodeExec {
		// mcp_code_exec is "code execution with MCP" — its bridge surface is MCP-only,
		// so without connected MCP servers it has nothing to orchestrate and is
		// not advertised (the overlap with the standard repo tools made it a pure
		// read proxy; the repo tools live on the direct path only). Executive only.
		return !s.readOnly && s.mcp != nil && len(s.mcp.Tools()) > 0
	}
	if name == tools.EnterPlan {
		// The executive's door INTO plan mode — normal chat only (not while already planning,
		// not during apply, nor to read-only explorers/reviewers).
		return !s.readOnly && !s.planCtl.InFlow()
	}
	if name == tools.CancelPlan || name == tools.ExecutePlan {
		// Offered ONLY while planning: cancel_plan abandons; execute_plan approves+executes (the
		// latter only when the USER says to — see its tool description). Never to read-only explorers.
		return !s.readOnly && s.planCtl.Planning()
	}
	if name == tools.Dispatch {
		// Offload a discrete block to a hands-off background sub-agent. Normal chat only —
		// never from a read-only explorer (no nesting), never from plan mode (plan mode
		// is research-only; dispatching a mutating agent would bypass the plan→approve gate),
		// and never from a Read Only chat session (same reasoning — it would mutate while the
		// UI still says read-only).
		return !s.readOnly && !s.planCtl.Planning() && !s.chatReadOnly
	}
	if name == tools.Agent {
		// First-class sub-agent (run-and-report-back). Executive normal chat only: not a
		// read-only explorer, not plan mode (research-only — a mutating agent would bypass the
		// plan→approve gate), not a Read Only chat session (same reasoning), and NOT from
		// inside a spawned agent (purpose Agent) so it can't recursively fan out agents.
		return !s.readOnly && !s.planCtl.Planning() && !s.chatReadOnly && s.purpose != llm.Agent
	}
	if name == tools.Monitor {
		// Background event monitors run only in normal executive sessions (never in
		// read-only explorers, plan/research modes, Read Only chat, or when bash is
		// blocked by policy).
		if !s.toolPolicy.Empty() && !s.toolPolicy.Allows(tools.Bash) {
			return false
		}
		return !s.readOnly && !s.planCtl.Planning() && !s.planCtl.Researching() && !s.chatReadOnly
	}
	if name == tools.RecallPlan {
		// Read-only recall of a saved plan. Offered in normal chat AND plan mode (resuming or
		// revising a prior plan is a core plan-mode use), but not to read-only scout sub-agents.
		return !s.readOnly
	}
	if s.readOnly && s.purpose == llm.Review {
		// The tooled plan reviewer is a CLAIM-VERIFIER, not a general explorer: a strict
		// read-only whitelist (file reads + grep + diff), and NO shell — even read-only
		// bash — so it can't run arbitrary commands while auditing the plan.
		return reviewTool(name)
	}
	if s.readOnly { // explorer
		if name == tools.AskUser {
			return false
		}
		return !isMutatingTool(name) || name == tools.Bash
	}
	if s.planCtl.Planning() { // plan mode: research-only + the gated inspect shell
		return !isMutatingTool(name) || name == tools.Bash
	}
	return true // normal mode
}

// readHash / noteFileHash / forgetFileHash track the content hash of each file memcode
// has read or written, for the stale-edit guard. Guarded by s.mu — read-only tools run
// concurrently.
func (s *Session) readHash(path string) (string, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	h, ok := s.metrics.readHashes[path]
	return h, ok
}

func (s *Session) noteFileHash(path, hash string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.metrics.readHashes == nil {
		s.metrics.readHashes = map[string]string{}
	}
	s.metrics.readHashes[path] = hash
}

func (s *Session) forgetFileHash(path string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.metrics.readHashes, path)
}

// markRead / markEdited / markVerified record turn metrics under s.mu. The edit/verify
// writes previously ran UNLOCKED while read-only tools in the same batch incremented
// toolCalls under the lock — a data race (and lastEditSeq could capture a torn seq,
// corrupting the verified-after-edit completion gate). All metric mutation now takes s.mu.
func (s *Session) markRead() {
	s.mu.Lock()
	s.metrics.filesRead++
	s.mu.Unlock()
}

// markEdited records an edit for the verified-after-edit completion gate.
// Documentation-only files (README, .gitignore, a license) don't invalidate a
// passing test run: nothing a build or test checks changed. A project wrote its
// .gitignore and README after its tests passed, and the gate refused to close
// the final todo until the tests were rerun for no reason.
func (s *Session) markEdited(path string) {
	if docsOnlyPath(path) {
		return
	}
	s.mu.Lock()
	s.metrics.didEdit = true
	s.metrics.lastEditSeq = s.metrics.toolCalls
	s.mu.Unlock()
}

// docsOnlyPath reports a file no build or test reads: prose docs and VCS or
// license metadata. Data files (.txt, .json, .yaml) are NOT included: tests
// often read them.
func docsOnlyPath(path string) bool {
	base := strings.ToLower(filepath.Base(path))
	switch base {
	case ".gitignore", ".gitattributes", ".editorconfig", "license", "notice", "authors", "codeowners":
		return true
	}
	if strings.HasPrefix(base, "license.") || strings.HasPrefix(base, "changelog") {
		return true
	}
	switch filepath.Ext(base) {
	case ".md", ".mdx", ".markdown", ".rst":
		return true
	}
	return false
}

func (s *Session) markVerified(ok bool) {
	s.mu.Lock()
	s.metrics.didVerify = true
	if ok {
		s.metrics.lastVerifyOKSeq = s.metrics.toolCalls
	}
	s.mu.Unlock()
}

// isPDFFile detects a PDF by extension or magic bytes (the %PDF- header) —
// either alone is enough (a mislabeled download still opens; a .pdf that isn't
// one falls through to the text path harmlessly when the magic is absent and
// the extension lies... extension wins so the intent is honored).
func isPDFFile(path string, data []byte) bool {
	return strings.EqualFold(filepath.Ext(path), ".pdf") || strings.HasPrefix(string(data[:min(len(data), 8)]), "%PDF-")
}

// extractPDFText extracts a PDF's text layer locally via pdftotext (poppler)
// when it's installed. ok=false — no extractor, extraction failed, or (an
// image-only scan) no meaningful text — sends the caller down the native-attach
// fallback. Local extraction is the cheap default: a deck attached natively
// bills per-page image tokens; its text layer is a fraction of that.
func extractPDFText(ctx context.Context, abs string) (string, bool) {
	bin, err := exec.LookPath("pdftotext")
	if err != nil {
		return "", false
	}
	// Derive from the REQUEST ctx (not Background) so a cancelled turn kills the
	// extractor too, bounded by its own 15s cap either way.
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, bin, "-layout", abs, "-").Output()
	if err != nil {
		return "", false
	}
	if len(strings.TrimSpace(string(out))) < 100 {
		return "", false // no real text layer (scan/image deck) → attach natively instead
	}
	return string(out), true
}

func (s *Session) readFile(ctx context.Context, raw json.RawMessage) toolResult {
	var in tools.ReadFileInput
	if err := json.Unmarshal(raw, &in); err != nil {
		return errResult(err.Error())
	}
	pol := s.analysisPolicy(ctx)
	var sp string
	if pol != nil && pol.AllowScratchpad {
		if dir, err := s.ScratchpadDir(); err == nil {
			sp = dir
			in.Path = expandScratchpadEnv(sp, in.Path)
		}
	}
	abs := resolveReadPath(s.root, in.Path) // reads may reach outside the repo (mirrors cat); writes stay scoped
	if sp != "" && !filepath.IsAbs(in.Path) {
		if _, err := os.Stat(abs); err != nil {
			if spAbs, err := resolveScratchpadPath(sp, in.Path); err == nil {
				if _, err := os.Stat(spAbs); err == nil {
					abs = spAbs
				}
			}
		}
	}
	s.markRead()
	secret := secrets.IsSecretPath(in.Path) || secrets.IsSecretPath(abs)
	if real, err := filepath.EvalSymlinks(abs); err == nil && secrets.IsSecretPath(real) {
		secret = true // a link named notes.txt pointing at ~/.aws/credentials is still credentials
	}
	data, err := os.ReadFile(abs)
	if err != nil {
		s.toolLine(false, "Read", in.Path, "not found", true)
		return errResult(err.Error())
	}
	// Hash the WHOLE file even on a range read (we read it anyway) — the
	// stale-edit guard must compare against the full content, never a slice.
	s.noteFileHash(in.Path, edit.HashBytes(data))

	// A PDF is not text. Default: extract the text LOCALLY (a few K tokens)
	// and fall through to the normal read path — ranges, truncation, and
	// redaction all apply to the extracted text. Native attachment (the model
	// reads the file itself: layout, charts, scans) is opt-in via attach:true,
	// or the automatic fallback when there's no extractor or no text layer —
	// per-page image billing makes it the expensive path, not the default.
	// Coercing the raw bytes to a string fed the model 64KB of mojibake.
	isPDF := isPDFFile(in.Path, data)
	if isPDF && !in.Attach {
		if text, ok := extractPDFText(ctx, abs); ok {
			data = []byte(fmt.Sprintf("[text extracted locally from %s — call read_file with attach:true if you need the document itself (layout/charts/images)]\n%s",
				in.Path, text))
			isPDF = false // continue down the normal text path (range/truncate/redact)
		}
	}
	if isPDF {
		if b64 := input.Base64Len(int64(len(data))); b64 > input.MaxPDFB64Bytes {
			s.toolLine(false, "Read", in.Path, "pdf too large", true)
			return errResult(fmt.Sprintf("%s is %dMB — too large to attach (limit ~%dMB). Extract the pages you need first.",
				in.Path, len(data)>>20, input.MaxPDFB64Bytes*3/4>>20))
		}
		s.toolLine(false, "Read", in.Path, fmt.Sprintf("pdf, %dKB attached", len(data)>>10), false)
		return documentResult(fmt.Sprintf("[attached %s as a PDF document — read it from the document block]", in.Path),
			"application/pdf", data)
	}
	content := string(data)
	total := lineCount(content)

	// Optional line range (1-based, inclusive): a re-verification read of a known
	// region costs the lines it needs, not the whole file re-entering context.
	// The body is deliberately UN-numbered — edit_file anchors on exact text, and
	// numbered output poisons old_string anchors — so a single header line names
	// the slice instead. Sliced from the FULL content, so ranges past the 64KB
	// display cap are reachable too.
	ranged := in.StartLine > 0 || in.EndLine > 0
	var header string
	start, end := in.StartLine, in.EndLine
	if ranged {
		if start < 1 {
			start = 1
		}
		if end < start || end > total {
			end = total
		}
		if start > total {
			return errResult(fmt.Sprintf("start_line %d is past the end of %s (%d lines)", in.StartLine, in.Path, total))
		}
		lines := strings.SplitAfter(content, "\n")
		content = strings.Join(lines[start-1:min(end, len(lines))], "")
		header = fmt.Sprintf("[lines %d-%d of %d — %s]\n", start, end, total, in.Path)
	}

	truncated := len(content) > maxFileRead
	if truncated {
		content = textutil.ClipBytes(content, maxFileRead) + "\n…(truncated)" // rune-safe byte-budget cut
	}
	if secret {
		// The agent sees the keys/structure, never the values.
		content = secrets.RedactSecretFile(content)
	}
	status := countNoun(total, "line", "lines") // full file, even when display is truncated/sliced
	if ranged {
		status += fmt.Sprintf(" (lines %d-%d)", start, end)
	}
	if truncated {
		status += " (truncated)"
	}
	if secret {
		status += ", masked"
	}
	if sp != "" && isWithinDir(abs, sp) {
		s.toolLine(true, "Scratchpad", "read", scratchpadRel(sp, abs), false)
		s.toolResult([]string{status})
	} else {
		s.toolLine(false, "Read", in.Path, status, false)
	}
	return textResult(header + content)
}

func (s *Session) listDir(input json.RawMessage) toolResult {
	var in tools.ListDirInput
	if err := json.Unmarshal(input, &in); err != nil {
		return errResult(err.Error())
	}
	rel := in.Path
	if rel == "" {
		rel = "."
	}
	abs := resolveReadPath(s.root, rel) // ls may reach outside the repo (mirrors `ls`); writes stay scoped
	entries, err := os.ReadDir(abs)
	if err != nil {
		return errResult(err.Error())
	}
	// Skip hidden entries (.git, .memcode, .claude, dotfiles) UNLESS the listed path is
	// itself a hidden dir — i.e. the user explicitly asked for it. memcode shouldn't
	// operate on hidden state by default; it's noise (and includes memcode's own logs).
	base := filepath.Base(filepath.Clean(rel))
	explicitHidden := strings.HasPrefix(base, ".") && base != "." && base != ".."
	var dirs, files []string
	hidden := 0
	for _, e := range entries {
		if !explicitHidden && strings.HasPrefix(e.Name(), ".") {
			hidden++
			continue
		}
		if e.IsDir() {
			dirs = append(dirs, e.Name()+"/")
		} else {
			files = append(files, e.Name())
		}
	}
	sort.Strings(dirs)
	sort.Strings(files)
	all := append(dirs, files...)
	s.toolLine(false, "List", rel, countNoun(len(all), "entry", "entries"), false)
	if len(all) == 0 {
		if hidden > 0 {
			return textResult(fmt.Sprintf("(only %d hidden entries — pass the path explicitly to see them)", hidden))
		}
		return textResult("(empty directory)")
	}
	out := strings.Join(all, "\n")
	if hidden > 0 {
		out += fmt.Sprintf("\n(+%d hidden — pass the path explicitly to list)", hidden)
	}
	return textResult(truncate(out, maxToolOutput))
}

// globFiles is repo-native recursive file discovery by name pattern — the guardrailed
// alternative to `bash find`. Backed by repofiles.List (tracked + untracked-not-ignored,
// so .git/.memcode/node_modules/build output are already out), then filtered: hidden
// segments excluded unless include_hidden or the pattern itself names a hidden dir.
func (s *Session) globFiles(ctx context.Context, input json.RawMessage) toolResult {
	var in tools.GlobInput
	if err := json.Unmarshal(input, &in); err != nil {
		return errResult(err.Error())
	}
	if strings.TrimSpace(in.Pattern) == "" {
		return errResult("glob: a pattern is required (e.g. **/*.md)")
	}
	re, err := globToRegexp(in.Pattern)
	if err != nil {
		return errResult("glob: invalid pattern: " + err.Error())
	}
	max := in.MaxResults
	if max <= 0 || max > 1000 {
		max = 200
	}
	allowHidden := in.IncludeHidden || hasHiddenSegment(in.Pattern)
	var out []string
	hidden, capped := 0, false
	for _, f := range repofiles.List(ctx, s.root) {
		if !allowHidden && hasHiddenSegment(f) {
			hidden++
			continue
		}
		if re.MatchString(f) {
			if len(out) >= max {
				capped = true
				break
			}
			out = append(out, f)
		}
	}
	sort.Strings(out)
	globStatus := countNoun(len(out), "file", "files")
	if capped {
		globStatus += " (capped)"
	}
	s.toolLine(false, "Glob", in.Pattern, globStatus, false)
	if len(out) == 0 {
		msg := fmt.Sprintf("no files match %q", in.Pattern)
		if hidden > 0 {
			msg += fmt.Sprintf(" (%d hidden matches omitted — set include_hidden or name the dir)", hidden)
		}
		return textResult(msg)
	}
	res := strings.Join(out, "\n")
	if capped {
		res += fmt.Sprintf("\n…(capped at %d — narrow the pattern or raise max_results)", max)
	}
	if hidden > 0 {
		res += fmt.Sprintf("\n(+%d hidden omitted — set include_hidden)", hidden)
	}
	return textResult(truncate(res, maxToolOutput))
}

// hasHiddenSegment reports whether any path/pattern segment is a dotfile/dotdir
// (".git", ".memcode", ".github", …) — used to keep hidden state out of file
// discovery unless explicitly requested.
func hasHiddenSegment(p string) bool {
	for _, seg := range strings.Split(p, "/") {
		if strings.HasPrefix(seg, ".") && seg != "." && seg != ".." {
			return true
		}
	}
	return false
}

// globToRegexp compiles a glob (with ** for any depth) to an anchored regexp over
// slash-separated paths: ** → any segments, * → within a segment, ? → one char.
func globToRegexp(p string) (*regexp.Regexp, error) {
	var b strings.Builder
	b.WriteString("^")
	for i := 0; i < len(p); {
		c := p[i]
		switch c {
		case '*':
			if i+1 < len(p) && p[i+1] == '*' {
				if i+2 < len(p) && p[i+2] == '/' {
					b.WriteString("(.*/)?") // **/ → zero or more leading segments
					i += 3
				} else {
					b.WriteString(".*") // ** → anything
					i += 2
				}
				continue
			}
			b.WriteString("[^/]*")
			i++
		case '?':
			b.WriteString("[^/]")
			i++
		case '.', '+', '(', ')', '|', '^', '$', '{', '}', '[', ']', '\\':
			b.WriteByte('\\')
			b.WriteByte(c)
			i++
		default:
			b.WriteByte(c)
			i++
		}
	}
	b.WriteString("$")
	return regexp.Compile(b.String())
}

func (s *Session) ripgrep(ctx context.Context, input json.RawMessage) toolResult {
	var in tools.RipgrepInput
	if err := json.Unmarshal(input, &in); err != nil {
		return errResult(err.Error())
	}
	path := "."
	if in.Path != "" {
		if _, err := safeJoin(s.root, in.Path); err != nil {
			return errResult(err.Error())
		}
		path = in.Path
	}
	// Hard timeout so a pathological search can never hang the turn.
	sctx, cancel := context.WithTimeout(ctx, searchTimeout)
	defer cancel()

	// Respect .gitignore (memcode's rule everywhere), and always skip node_modules.
	// The query is a REGEX (rg's default). The git-grep/grep fallbacks default to BASIC
	// regex (BRE), where `|` is a LITERAL char, not alternation — so an `a|b|c` query
	// silently matched NOTHING ("0 matches") whenever rg wasn't a real binary on PATH
	// (a shell-function rg is invisible to exec.LookPath). `-E` puts both fallbacks in
	// EXTENDED regex so alternation/grouping behave like rg.
	var cmd *exec.Cmd
	switch {
	case hasExec("rg"):
		// rg honors .gitignore natively; the glob is the explicit node_modules guard.
		cmd = exec.CommandContext(sctx, "rg", "--line-number", "--no-heading", "--color", "never",
			"--glob", "!**/node_modules/**", in.Query, path)
	case inGitRepo(sctx, s.root):
		// git grep honors .gitignore for tracked AND untracked files (--untracked),
		// so the fallback respects ignores instead of scanning the whole tree.
		cmd = gitsafe.CommandContext(sctx, "-C", s.root, "grep", "-nIE", "--no-color", "--untracked",
			"-e", in.Query, "--", path, ":(exclude,glob)**/node_modules/**")
	default:
		// Last resort (no rg, not a git repo): can't read .gitignore, so exclude a
		// hardcoded set of dependency/build/VCS dirs.
		args := []string{"-rnIE"} // -E: extended regex, so `a|b|c` alternation works (see above)
		for _, d := range searchSkipDirs {
			args = append(args, "--exclude-dir="+d)
		}
		cmd = exec.CommandContext(sctx, "grep", append(args, in.Query, path)...)
	}
	cmd.Dir = s.root
	out, _ := cmd.Output() // non-zero exit just means no matches
	if sctx.Err() == context.DeadlineExceeded {
		s.toolLine(false, "Search", in.Query, "timed out", true)
		return errResult("search timed out after 30s — narrow the query or pass a `path` to scope it.")
	}
	matches := lineCount(strings.TrimRight(string(out), "\n")) // one rg/grep line per match
	s.toolLine(false, "Search", in.Query, countNoun(matches, "match", "matches"), false)
	// rg searches an explicitly named path even when it is gitignored, so a
	// search can reach .env: mask credential files exactly as read_file does.
	return textResult(truncate(secrets.RedactSecretGrep(string(out), path), maxToolOutput))
}

func hasExec(name string) bool { _, err := exec.LookPath(name); return err == nil }

func inGitRepo(ctx context.Context, root string) bool {
	out, err := gitsafe.CommandContext(ctx, "-C", root, "rev-parse", "--is-inside-work-tree").Output()
	return err == nil && strings.TrimSpace(string(out)) == "true"
}

// searchSkipDirs are dependency/build/VCS dirs excluded only on the last-resort
// grep path (no rg, no git) — where .gitignore can't be consulted.
var searchSkipDirs = []string{
	"node_modules", ".git", "dist", "build", ".next", "out", "vendor",
	".venv", "venv", "__pycache__", ".turbo", "target", ".cache", ".memcode",
}

func (s *Session) gitDiff(ctx context.Context, input json.RawMessage) toolResult {
	var in tools.GitDiffInput
	if err := json.Unmarshal(input, &in); err != nil {
		return errResult("git_diff: malformed input: " + err.Error())
	}
	args := []string{"-C", s.root, "diff"}
	if in.Path != "" {
		if _, err := safeJoin(s.root, in.Path); err != nil {
			return errResult(err.Error())
		}
		args = append(args, "--", in.Path)
	}
	out, err := gitsafe.CommandContext(ctx, args...).Output()
	if err != nil {
		return errResult("git diff failed: " + err.Error())
	}
	if len(out) == 0 {
		return textResult("(no changes)")
	}
	return textResult(truncate(secrets.RedactSecretDiff(string(out)), maxToolOutput))
}

func (s *Session) editFile(ctx context.Context, input json.RawMessage) toolResult {
	var in tools.EditFileInput
	if err := json.Unmarshal(input, &in); err != nil {
		return errResult(err.Error())
	}
	if pol := s.analysisPolicy(ctx); pol != nil && pol.AllowScratchpad {
		sp, err := s.ScratchpadDir()
		if err != nil {
			return errResult(err.Error())
		}
		abs, err := resolveScratchpadPath(sp, in.Path)
		if err != nil {
			return errResult("analytical mode only allows edits inside $MEMCODE_SCRATCHPAD: " + err.Error())
		}
		rel, err := filepath.Rel(sp, abs)
		if err != nil {
			return errResult(err.Error())
		}
		res, err := edit.Apply(ctx, sp, rel, in.OldString, in.NewString, in.ReplaceAll)
		if err != nil {
			return errResult(err.Error())
		}
		if res.Created {
			s.toolLine(true, "Scratchpad", "write", rel, false)
			s.toolResult([]string{fmt.Sprintf("Created · %s", countNoun(lineCount(in.NewString), "line", "lines"))})
		} else {
			s.toolLine(true, "Scratchpad", "edit", rel, false)
			s.toolResult([]string{diffSummary(res.Diff)})
		}
		return textResult(fmt.Sprintf("edited %s (scratchpad)", rel))
	}
	// Resolve to a root-relative path ONCE (safeJoin validates + canonicalizes): edit.Apply
	// joins its path argument under root itself, so passing a raw ABSOLUTE in-root path
	// through would double-join it into /repo/repo/foo.go.
	rel, err := s.repoRel(in.Path)
	if err != nil {
		return errResult(err.Error())
	}
	in.Path = rel
	// Transport guard: a CREATE (no old_string anchor) with empty new_string is almost always a
	// DROPPED large payload — the model intended a big file but the content didn't transmit (seen
	// on large writes, on both glm AND opus). Reject with a chunk-it nudge instead of writing a
	// 0-byte file the model then thrashes trying to "fix". (A real empty edit anchors on
	// old_string; intentional empty-file creation is vanishingly rare and `bash: touch` covers it.)
	if in.OldString == "" && strings.TrimSpace(in.NewString) == "" {
		return errResult("edit_file arrived with EMPTY content (no old_string, empty new_string) — for a large file this almost always means the content was too big to transmit in one call. Write it in smaller pieces: create the file with the FIRST chunk, then append the rest with follow-up edits.")
	}
	// A normal edit is Medium. But WEAKENING an existing test/spec/snapshot/fixture
	// (delete/skip a test, drop or change an assertion/expected value) changes WHAT is
	// verified — trust-critical: confirm it even in allow-all, and fail closed when no
	// one can approve. Self-heal must not rewrite the spec to win.
	risk, catastrophic := permissions.Medium, false
	label, detail := "Edit file", "edit_file"
	// Weakening an existing test (delete/skip, or alter an assertion/expected/snapshot/
	// fixture) is a SPEC change. If the user asked to change tests/behavior this turn it's
	// the work (normal policy); otherwise it's a self-heal cheat — confirm even in
	// allow-all, fail closed when headless.
	if isTestPath(in.Path) && weakensTest(in.OldString, in.NewString) && !s.testEditIntent {
		// The THREAT is self-heal silently rewriting a FAILING test to win — gate THAT hard
		// (Dangerous: confirm even in allow-all, fail closed when headless). A deliberate
		// test edit on a NORMAL turn is ordinary, user-visible work (you're iterating on a
		// test, in the loop) — flag it honestly but at NORMAL policy, don't slam a scary
		// "dangerous" gate in front of every test tweak.
		if s.turn.healRounds > 0 {
			risk, catastrophic = permissions.Dangerous, true
			label = "Change what a test verifies"
			detail = "self-heal would weaken an existing test (assertion/expected/snapshot/fixture, or a delete/skip) — confirm only if the old test is stale; otherwise fix the code or ask"
		} else {
			label = "Edit a test assertion" // normal turn → Medium risk (auto-approves in auto mode)
			detail = "changes what an existing test verifies"
		}
	}
	if ok, reason := s.gate(ctx, risk, catastrophic, ApprovalRequest{
		Title: in.Path, Label: label, Detail: detail, Risk: risk.String(),
	}); !ok {
		if catastrophic {
			return errResult("edit blocked: changing what an existing test verifies needs your approval — if tests contradict or one is wrong, ask_user with concrete options instead of editing the test.")
		}
		return errResult("edit denied: " + reason)
	}
	// Stale-edit guard: if the file changed on disk since memcode last read/wrote it
	// (another tool, the user, or CI), the edit is anchored on stale content — refuse and
	// make the agent re-read, rather than clobber or misplace the change.
	if in.OldString != "" {
		if prev, seen := s.readHash(in.Path); seen {
			if cur, ok := edit.Hash(s.root, in.Path); ok && cur != prev {
				s.forgetFileHash(in.Path)
				return errResult(in.Path + " changed on disk since you read it (another tool, the user, or CI) — re-read it and redo the edit against the current content.")
			}
		}
	}
	res, err := edit.Apply(ctx, s.root, in.Path, in.OldString, in.NewString, in.ReplaceAll)
	if err != nil {
		return errResult(err.Error())
	}
	edit.Format(ctx, s.root, res.Path) // auto-format by file type (best-effort, if the tool is installed)
	s.markEdited(res.Path)
	if s.turn.editedPaths == nil {
		s.turn.editedPaths = map[string]bool{}
	}
	s.turn.editedPaths[res.Path] = true // tracked for the completion gate (see runLoop)
	postHash, _ := edit.Hash(s.root, res.Path)
	s.noteFileHash(res.Path, postHash) // memcode's view of the file is now current
	s.emit(ctx, events.KindFileEdited, map[string]any{"path": res.Path, "created": res.Created, "hash": postHash})
	// Claude-style verbs: Update an existing file, Write a new one.
	verb := "Update"
	if res.Created {
		verb = "Write"
	}
	safeDiff := s.redactor.Redact(res.Diff)
	newContent := s.newFilePreviewContent(res.Path, in.NewString)
	if secrets.IsSecretPath(in.Path) {
		// Editing a credential file: mask values in both the diff and new content.
		safeDiff = secrets.RedactSecretFile(safeDiff)
		newContent = secrets.RedactSecretFile(newContent)
	}
	s.toolLine(true, verb, res.Path, "", false)
	if res.Created {
		renderNewFile(s.out, newContent, res.Path, s.diffWidth())
	} else if safeDiff != "" {
		renderDiff(s.out, safeDiff, res.Path, s.diffWidth())
	}
	if safeDiff == "" {
		safeDiff = "(applied; no git diff available)"
	}
	// Self-correction: if the edit left the file unparseable, tell the model in its
	// tool_result so it fixes forward this turn instead of stacking changes on a
	// broken file. Never print LLM-directed "FIX IT" instructions to user scrollback.
	out := "OK, " + verb + " " + res.Path + "\n" + truncate(safeDiff, maxToolOutput)
	if abs, err := safeJoin(s.root, res.Path); err == nil {
		if full, err := os.ReadFile(abs); err == nil {
			if warn := validateEdit(res.Path, string(full)); warn != "" {
				out += "\n\n" + warn
			}
		}
	}
	// Post-edit language-server diagnostics ride in the LLM's tool_result as well
	// (matching applyPatch) without cluttering user scrollback mid-refactor.
	if diag := s.editDiagnostics(ctx, res.Path); diag != "" {
		out += diag
	}
	return textResult(out)
}

// applyPatch applies a set of edits ATOMICALLY: validate all, snapshot all target files,
// apply in order, and on ANY failure restore every file (delete files it created) so the
// tree is exactly as it was. This is the coherent-refactor primitive edit_file lacked —
// a rename-plus-callers change lands whole or not at all.
func (s *Session) applyPatch(ctx context.Context, input json.RawMessage) toolResult {
	var in tools.ApplyPatchInput
	if err := json.Unmarshal(input, &in); err != nil {
		return errResult(err.Error())
	}
	if len(in.Edits) == 0 {
		return errResult("apply_patch needs a non-empty `edits` array.")
	}
	if pol := s.analysisPolicy(ctx); pol != nil && pol.AllowScratchpad {
		sp, err := s.ScratchpadDir()
		if err != nil {
			return errResult(err.Error())
		}
		rels := make([]string, len(in.Edits))
		for i, e := range in.Edits {
			abs, err := resolveScratchpadPath(sp, e.Path)
			if err != nil {
				return errResult("apply_patch: analytical mode only allows edits inside $MEMCODE_SCRATCHPAD: " + err.Error())
			}
			rel, err := filepath.Rel(sp, abs)
			if err != nil {
				return errResult(err.Error())
			}
			rels[i] = rel
		}
		for i, e := range in.Edits {
			if _, err := edit.Apply(ctx, sp, rels[i], e.OldString, e.NewString, e.ReplaceAll); err != nil {
				return errResult("apply_patch: " + err.Error())
			}
		}
		s.toolLine(true, "Patch", fmt.Sprintf("%d files (scratchpad)", len(in.Edits)), strings.Join(dedupePaths(rels), ", "), false)
		return textResult(fmt.Sprintf("applied %d edits in scratchpad", len(in.Edits)))
	}

	// Risk is the MAX across the edits: a self-heal turn weakening any existing test
	// escalates the whole patch (same doctrine as edit_file), so the batch can't smuggle a
	// spec change through the multi-file path.
	risk, catastrophic := permissions.Medium, false
	for _, e := range in.Edits {
		if isTestPath(e.Path) && weakensTest(e.OldString, e.NewString) && !s.testEditIntent && s.turn.healRounds > 0 {
			risk, catastrophic = permissions.Dangerous, true
		}
	}
	// Resolve every path to root-relative ONCE, up front (see editFile: edit.Apply joins
	// under root itself, so a raw absolute in-root path would double-join). Snapshot,
	// rollback, Format, Hash, and editedPaths below all key on the same normalized path.
	for i, e := range in.Edits {
		rel, err := s.repoRel(e.Path)
		if err != nil {
			return errResult("apply_patch: bad path " + e.Path + ": " + err.Error())
		}
		if edit.InGitDir(s.root, rel) {
			return errResult("apply_patch: " + rel + " is inside a git directory, which the file tools don't write (nothing was applied)")
		}
		in.Edits[i].Path = rel
	}
	paths := make([]string, len(in.Edits))
	for i, e := range in.Edits {
		paths[i] = e.Path
	}
	if ok, reason := s.gate(ctx, risk, catastrophic, ApprovalRequest{
		Title: fmt.Sprintf("%d files", len(dedupePaths(paths))), Label: "Apply patch (atomic)",
		Detail: strings.Join(dedupePaths(paths), ", "), Risk: risk.String(),
	}); !ok {
		return errResult("apply_patch denied: " + reason)
	}

	// Stale-edit guard for every anchored edit BEFORE touching anything.
	for _, e := range in.Edits {
		if e.OldString == "" {
			continue
		}
		if prev, seen := s.readHash(e.Path); seen {
			if cur, ok := edit.Hash(s.root, e.Path); ok && cur != prev {
				s.forgetFileHash(e.Path)
				return errResult(e.Path + " changed on disk since you read it — re-read it and redo the patch against current content (nothing was applied).")
			}
		}
	}

	// Snapshot each UNIQUE target's current bytes (or mark absent) so we can roll back.
	type snap struct {
		data    []byte
		existed bool
	}
	snaps := map[string]snap{}
	for _, p := range dedupePaths(paths) {
		abs, err := safeJoin(s.root, p)
		if err != nil {
			return errResult("apply_patch: bad path " + p + ": " + err.Error())
		}
		b, err := os.ReadFile(abs)
		switch {
		case err == nil:
			snaps[p] = snap{data: b, existed: true}
		case os.IsNotExist(err):
			snaps[p] = snap{existed: false}
		default:
			// Exists but unreadable: a rollback could neither restore it nor safely
			// delete it, so don't start the patch at all.
			return errResult("apply_patch: can't read " + p + ": " + err.Error())
		}
	}
	rollback := func() []string {
		var failures []string
		for p, sn := range snaps {
			abs, err := safeJoin(s.root, p)
			if err != nil {
				failures = append(failures, p+": bad path")
				continue
			}
			if sn.existed {
				if err := os.WriteFile(abs, sn.data, 0o644); err != nil {
					failures = append(failures, p+": "+err.Error())
				}
			} else {
				if err := os.Remove(abs); err != nil {
					failures = append(failures, p+": "+err.Error())
				}
			}
		}
		return failures
	}

	// Apply in order; on any failure, roll back EVERYTHING and report.
	var applied []edit.Result
	for i, e := range in.Edits {
		res, err := edit.Apply(ctx, s.root, e.Path, e.OldString, e.NewString, e.ReplaceAll)
		if err != nil {
			rbFailures := rollback()
			msg := fmt.Sprintf("apply_patch: edit %d/%d (%s) failed: %v — rolled back all %d edits, tree unchanged.", i+1, len(in.Edits), e.Path, err, len(in.Edits))
			if len(rbFailures) > 0 {
				msg += fmt.Sprintf(" WARNING: rollback partially failed (%d/%d): %s", len(rbFailures), len(snaps), strings.Join(rbFailures, "; "))
			}
			return errResult(msg)
		}
		applied = append(applied, res)
	}

	// All applied — format, attribute, and note each changed file (same bookkeeping as edit_file).
	if s.turn.editedPaths == nil {
		s.turn.editedPaths = map[string]bool{}
	}
	for _, p := range dedupePaths(paths) {
		edit.Format(ctx, s.root, p)
		s.turn.editedPaths[p] = true
		postHash, _ := edit.Hash(s.root, p)
		s.noteFileHash(p, postHash)
		s.emit(ctx, events.KindFileEdited, map[string]any{"path": p, "hash": postHash, "via": "apply_patch"})
		s.markEdited(p)
	}

	var b strings.Builder
	fmt.Fprintf(&b, "OK, applied %d edits across %d file(s) atomically:\n", len(applied), len(dedupePaths(paths)))
	for i, res := range applied {
		verb := "Update"
		if res.Created {
			verb = "Write"
		}
		s.toolLine(true, verb, res.Path, "", false)
		if res.Created {
			newContent := s.newFilePreviewContent(res.Path, in.Edits[i].NewString)
			if secrets.IsSecretPath(res.Path) {
				newContent = secrets.RedactSecretFile(newContent)
			}
			renderNewFile(s.out, newContent, res.Path, s.diffWidth())
		} else if d := s.redactor.Redact(res.Diff); d != "" {
			renderDiff(s.out, d, res.Path, s.diffWidth())
		}
		fmt.Fprintf(&b, "  %s %s\n", verb, res.Path)
	}
	out := strings.TrimRight(b.String(), "\n")
	// Post-edit syntax + language-server diagnostics for the LLM's tool_result only.
	for _, p := range dedupePaths(paths) {
		if abs, err := safeJoin(s.root, p); err == nil {
			if full, err := os.ReadFile(abs); err == nil {
				if warn := validateEdit(p, string(full)); warn != "" {
					out += "\n\n" + warn
				}
			}
		}
		out += s.editDiagnostics(ctx, p)
	}
	return textResult(out)
}

func (s *Session) newFilePreviewContent(path, fallback string) string {
	if abs, err := safeJoin(s.root, path); err == nil {
		if b, err := os.ReadFile(abs); err == nil {
			return s.redactor.Redact(string(b))
		}
	}
	return s.redactor.Redact(fallback)
}

// dedupePaths returns the unique paths in first-seen order.
func dedupePaths(paths []string) []string {
	seen := map[string]bool{}
	var out []string
	for _, p := range paths {
		if !seen[p] {
			seen[p] = true
			out = append(out, p)
		}
	}
	return out
}

func (s *Session) bash(ctx context.Context, input json.RawMessage) toolResult {
	var in tools.BashInput
	if err := json.Unmarshal(input, &in); err != nil {
		return errResult(err.Error())
	}
	// Transport guard: an empty command is a dropped payload (a large command that didn't
	// transmit), not a real call — nudge to re-issue / chunk instead of running a blank shell.
	if strings.TrimSpace(in.Command) == "" {
		return errResult("bash arrived with an EMPTY command — the content likely didn't transmit. Re-issue it; if it's a large command, split it into smaller steps.")
	}
	if pol := s.analysisPolicy(ctx); pol != nil {
		risk, catastrophic := permissions.ClassifyBash(in.Command)
		return s.runAnalyticalBash(ctx, pol, in, risk, catastrophic)
	}
	var once []string
	rs := &shellRun{}
	if len(in.AllowCredentials) > 0 {
		if in.OutsideSandbox {
			return errResult("allow_credentials and outside_sandbox don't combine: outside the sandbox nothing is hidden. Use allow_credentials and stay sandboxed.")
		}
		var denial string
		if rs.creds, denial = s.gateCredentials(ctx, in.AllowCredentials, in.Command, in.Cwd); denial != "" {
			return errResult("command " + denial)
		}
	}
	if len(in.AllowWrite) > 0 {
		if in.OutsideSandbox {
			return errResult("allow_write and outside_sandbox don't combine: allow_write widens the sandbox, outside_sandbox leaves it. Use allow_write for a blocked write.")
		}
		var denial string
		if once, denial = s.gateWrites(ctx, in.AllowWrite, in.Command, in.Cwd); denial != "" {
			return errResult("command " + denial)
		}
	}
	rs.writes = once
	ok, command, denial := s.gateShellRun(ctx, in.Command, in.Cwd, in.OutsideSandbox, rs)
	if !ok {
		return errResult("command " + denial)
	}
	return s.runGatedCommandRun(ctx, command, in.Cwd, in.Description, in.Background, in.OutsideSandbox, rs)
}

// gateShell is the whole permission decision for a shell command the agent
// asked to run (bash and monitor share it, and the permission replay in
// permreplay_test.go drives it directly): classify, raise for an
// outside-sandbox run, apply the read-only rules, then gateCommand. On refusal
// denial reads "denied: <why>" for the model.
func (s *Session) gateShell(ctx context.Context, command, cwd string, outside bool) (ok bool, run, denial string) {
	return s.gateShellRun(ctx, command, cwd, outside, &shellRun{})
}

// gateShellRun decides whether the command may run. It records likely missing
// credentials for failure guidance, but never widens the credential grant.
func (s *Session) gateShellRun(ctx context.Context, command, cwd string, outside bool, rs *shellRun) (ok bool, run, denial string) {
	grants := rs.writes
	risk, catastrophic := permissions.ClassifyBash(command)
	if outside && risk < permissions.Dangerous {
		// Leaving the sandbox exposes memcode's credentials and authority to the
		// command: never silent, in any mode but allow-all.
		risk = permissions.Dangerous
	}
	readOnly := s.readOnly || s.chatReadOnly
	// Read-only contexts (explore / Read Only chat) under a working ReadOnly
	// sandbox answer the ambiguous middle DETERMINISTICALLY: a Medium command
	// with only local effects runs contained — nothing but tmp and caches is
	// writable and the network is cut (runGatedCommandWrites) — so no LLM call
	// is needed to guess whether it writes. Without a backend, the cheap
	// classifier still resolves Medium (confirm read-only → run; likely
	// mutation → refuse). Deterministic Safe/Dangerous are trusted as-is.
	if readOnly && !catastrophic && risk == permissions.Medium && !outside &&
		sandbox.Contains(s.shellPolicyWith(grants)) && permissions.Analyze(command).LocalOnly() {
		if matched, denied := permissions.DeniedBy(command, s.denyCommands); denied {
			return false, "", "denied: this run's capabilities do not include: " + matched
		}
		s.allowNote("read-only sandbox")
		s.noteMissingCredentials(command, rs)
		return true, command, ""
	}
	if !catastrophic && readOnly {
		risk = s.refineRisk(ctx, command, risk)
	}
	// Read-only contexts are READ-ONLY for bash too.
	if readOnly && (risk > permissions.Safe || catastrophic) {
		who := "a read-only explorer"
		if s.chatReadOnly {
			who = "a Read Only session (no mutation until you leave Read Only — e.g. /plan then Execute)"
		}
		return false, "", "denied: " + who + " runs only read-only commands — this one may modify state. Add it to the PLAN as a step to run on execute; don't run it now."
	}
	gctx := withOutsideSandbox(ctx, outside)
	if !outside {
		gctx = withContained(gctx, sandbox.Contains(s.shellPolicyWith(grants)))
	}
	ok, run, reason := s.gateCommand(gctx, risk, catastrophic, command, cwd)
	if !ok {
		return false, "", "denied: " + reason
	}
	if !outside {
		s.noteMissingCredentials(run, rs)
	}
	if ro, changed := permissions.ReadonlySQLite(run); changed {
		run = ro // a read stays a read even if the query was misjudged
	}
	return true, run, ""
}

func (s *Session) runAnalyticalBash(ctx context.Context, pol *AnalysisPolicy, in tools.BashInput, risk permissions.Risk, catastrophic bool) toolResult {
	if in.Background || in.OutsideSandbox {
		return errResult("analytical mode (plan/research) does not allow background or outside-sandbox bash execution")
	}
	if catastrophic || risk >= permissions.Dangerous {
		return errResult("denied: analytical mode (plan/research) runs only read-only inspection and isolated scratchpad experiments — this command may modify external or protected state.")
	}
	if !pol.AllowScratchpad && risk > permissions.Safe {
		return errResult("denied: analytical mode runs only read-only commands — scratchpad execution is disabled.")
	}
	sp, err := s.ScratchpadDir()
	if err != nil {
		return errResult(err.Error())
	}
	dir := s.root
	if in.Cwd != "" {
		cwd := in.Cwd
		if pol.AllowScratchpad {
			cwd = expandScratchpadEnv(sp, cwd)
		}
		d := filepath.Clean(cwd)
		if !filepath.IsAbs(d) {
			d, err = safeJoin(s.root, cwd)
			if err != nil {
				return errResult(err.Error())
			}
		}
		if fi, err := os.Stat(d); err != nil || !fi.IsDir() {
			return errResult(fmt.Sprintf("cwd %q does not exist", in.Cwd))
		}
		dir = d
	}
	spPolicy := sandbox.Policy{
		Mode:             sandbox.ReadOnly,
		Root:             s.root,
		Scratchpad:       sp,
		StrictScratchpad: true,
		DenyNetwork:      true,
		Shield:           sandbox.ForAnalytical(s.root),
	}
	execCmd := "case \"$(set -o 2>&1)\" in *pipefail*) set -o pipefail;; esac\nset -e\n" + in.Command
	if err := sandbox.Blocked(spPolicy); err != nil {
		return errResult("analytical bash requires memcode's OS sandbox; " + err.Error() + " (refusing unwrapped execution)")
	}
	wrapped, ok := sandbox.Wrap(execCmd, spPolicy)
	if !ok {
		return errResult("analytical bash requires an OS sandbox (sandbox-exec or bwrap); refusing unwrapped execution")
	}
	explicitScratchpad := strings.EqualFold(strings.TrimSpace(in.Context), "scratchpad")
	isScratchpad := pol.AllowScratchpad && (explicitScratchpad || commandTargetsScratchpad(sp, dir, in.Command) || risk > permissions.Safe)
	runCtx, cancel := context.WithTimeout(ctx, bashTimeout)
	defer cancel()
	start := time.Now()
	c := exec.CommandContext(runCtx, "/bin/sh", "-c", wrapped)
	c.Dir = dir
	c.Env = sanitizedAnalyticalEnv(sp)
	out, err := c.CombinedOutput()
	dur := time.Since(start).Round(time.Millisecond)
	exitCode := 0
	if err != nil {
		if ee, ok := err.(*exec.ExitError); ok {
			exitCode = ee.ExitCode()
		} else {
			exitCode = 1
		}
	}
	safe := s.redactor.Redact(in.Command)
	desc := strings.TrimSpace(s.redactor.Redact(in.Description))
	s.logShell(in.Command, string(out), exitCode)
	if isScratchpad {
		s.allowPending = ""
		summary := shortenScratchpadCmd(sp, safe)
		if desc != "" {
			summary = clip(desc, 80)
		}
		s.toolLine(exitCode == 0, "Scratchpad", "run", summary, exitCode != 0)
		resultLines := []string{fmt.Sprintf("exit %d · %s · isolated", exitCode, dur)}
		if exitCode != 0 {
			for i, dl := range bashPreview("", strings.TrimSpace(s.redactor.Redact(string(out))), exitCode) {
				if i >= 2 || dl == fmt.Sprintf("exit %d", exitCode) {
					break
				}
				resultLines = append(resultLines, dl)
			}
		}
		s.toolResult(resultLines)
	} else {
		summary := safe
		if desc != "" {
			summary = clip(desc, 80)
		} else if strings.Contains(summary, "\n") {
			summary = shortenScratchpadCmd("", summary)
		}
		s.toolLine(exitCode == 0, "Bash", summary, fmt.Sprintf("exit %d", exitCode), false)
	}
	if exitCode != 0 {
		return errResult(fmt.Sprintf("exit %d\n%s", exitCode, string(out)))
	}
	return textResult(string(out))
}

// runGatedCommand executes an ALREADY-APPROVED command: resolves cwd, applies the OS
// sandbox, runs it (background job, or foreground with auto-promote), and formats the
// result — everything bash() does after its own gate. Factored out so a caller with its
// OWN single, coarser permission decision (script `run`: one "run this script" approval,
// not a per-command re-classification of what's inside it) can reuse the exact same
// execution/logging/reporting path without going through bash's classify+gate again.
func (s *Session) runGatedCommand(ctx context.Context, command, cwd string, background bool) toolResult {
	return s.runGatedCommandIn(ctx, command, cwd, background, false)
}

// runGatedCommandIn is runGatedCommand with the sandbox choice explicit:
// outside=true (an approved outside_sandbox call) runs unwrapped.
func (s *Session) runGatedCommandIn(ctx context.Context, command, cwd string, background, outside bool) toolResult {
	return s.runGatedCommandWithDesc(ctx, command, cwd, "", background, outside)
}

func (s *Session) runGatedCommandWithDesc(ctx context.Context, command, cwd, description string, background, outside bool) toolResult {
	return s.runGatedCommandRun(ctx, command, cwd, description, background, outside, &shellRun{})
}

// runGatedCommandWrites runs an approved command with this command's one-off
// write grants added to its containment.
func (s *Session) runGatedCommandRun(ctx context.Context, command, cwd, description string, background, outside bool, rs *shellRun) toolResult {
	dir := s.root
	if cwd != "" {
		if pol := s.analysisPolicy(ctx); pol != nil && pol.AllowScratchpad {
			if sp, err := s.ScratchpadDir(); err == nil {
				cwd = expandScratchpadEnv(sp, cwd)
			}
		}
		// Bash is the explicit, permission-gated escape hatch: an ABSOLUTE cwd is
		// honored anywhere on disk (equivalent to `cd /x && …`, which the classifier
		// sees whole) — it used to be silently joined under root into a fabricated
		// path that failed as "fork/exec /bin/sh: no such file or directory" (the
		// chdir errno blamed on the shell binary). Relative cwd stays repo-scoped.
		d := filepath.Clean(cwd)
		if !filepath.IsAbs(d) {
			var err error
			d, err = safeJoin(s.root, cwd)
			if err != nil {
				return errResult(err.Error())
			}
		}
		// Stat NOW so a bad cwd fails with the real reason the model can act on.
		if fi, err := os.Stat(d); err != nil || !fi.IsDir() {
			return errResult(fmt.Sprintf("cwd %q does not exist", cwd))
		}
		dir = d
	}

	// OS sandbox — defense-in-depth UNDER the classifier gate (see internal/
	// sandbox): read-only shells get ReadOnly containment, normal ones Workspace
	// containment (sandbox/workspace.go). No backend → runs unwrapped.
	// The wrapped line is EXECUTION-ONLY: logs, display, and acceptance keep
	// the user-visible command.
	execCommand := command
	sandboxed := false
	pol := s.shellPolicyFor(rs)
	if (s.readOnly || s.chatReadOnly) && pol.Mode == sandbox.ReadOnly {
		// A read-only context's non-Safe command ran on the strength of its
		// containment: cut the network too, so it can't send anything out.
		if r, _ := permissions.ClassifyBash(command); r > permissions.Safe {
			pol.DenyNetwork = true
		}
	}
	if !outside {
		if err := sandbox.Blocked(pol); err != nil {
			// Already inside another OS sandbox: Seatbelt can't nest, so the
			// wrapped command could only die with sandbox_apply. Refuse up
			// front; never run it unconfined without an approved outside run.
			s.toolLine(false, "Bash", s.redactor.Redact(command), "nested sandbox", true)
			return errResult(sandbox.NestedRefusal(err))
		}
		if wrapped, ok := sandbox.Wrap(command, pol); ok {
			execCommand, sandboxed = wrapped, true
		}
	}

	// Long-running (dev server / watcher): start it as a detached background job and
	// return immediately — NEVER block the turn on something that doesn't exit.
	if background {
		v, err := jobs.Start(s.bgJobs, s.bgCtx, execCommand, dir)
		if err != nil {
			return errResult("failed to start background job: " + err.Error())
		}
		safe := s.redactor.Redact(command)
		slot := s.slotForID(v.ID)
		s.logShell(command+" &", fmt.Sprintf("(shell %d)", slot), 0)
		s.toolLine(true, "Bash", safe, fmt.Sprintf("shell %d", slot), false)
		s.flushAllowNote()
		return textResult(fmt.Sprintf("started shell %d (detached — NOT blocking): %s\nIt keeps running until killed or the session ends. A server doesn't exit, so do NOT wait for it to finish — tell the user where to reach it (the port/URL the command serves) and that they can manage it with /tail %d · /kill %d.", slot, safe, slot, slot))
	}

	// Snapshot the dirty set so we attribute only files THIS command changed
	// (not pre-existing working-tree changes).
	before := changedFiles(ctx, s.root)

	// Foreground with auto-promote: run under the turn ctx (so Esc/Ctrl-C still kills it),
	// but if the command outlives the budget we do NOT kill it — it's promoted to a
	// background shell that keeps running and hands its result back as a NEW turn when it
	// finishes. That's what lets a long build/install ("go install …") run to completion
	// instead of being reaped at the 2-minute deadline.
	oc := jobs.RunForegroundOrPromote(s.bgJobs, s.bgCtx, ctx, bashTimeout, execCommand, dir)
	if oc.Promoted != nil {
		slot := s.slotForID(oc.Promoted.ID)
		safe := s.redactor.Redact(command)
		s.logShell(command, fmt.Sprintf("(shell %d, promoted)", slot), 0)
		s.toolLine(true, "Bash", safe, fmt.Sprintf("running… shell %d", slot), false)
		s.flushAllowNote()
		return textResult(fmt.Sprintf("still running after %s — this command outran the turn budget, so I moved it to background shell %d (detached, NOT killed) and it keeps running. Do NOT wait for it or run anything that depends on its result; do other useful work for now, or wrap up. Its result (exit code + output) will be handed back to you as a NEW turn the moment it finishes. You can watch it with /tail %d or stop it with /kill %d.", bashTimeout, slot, slot, slot))
	}
	exitCode := oc.Exit

	kind := events.KindCommandExecuted
	if looksLikeTest(command) {
		kind = events.KindTestRun
	}
	if looksLikeVerify(command) {
		s.markVerified(exitCode == 0)
	}
	safeCommand := s.redactor.Redact(command)
	s.emit(ctx, kind, map[string]any{"command": safeCommand, "cwd": cwd, "exit": exitCode})

	// Claude-Code-style marker: ⏺ Bash(cmd) with a status-colored bullet, then a short
	// output preview as ONE muted ⎿ block (glyph on the first line, continuations aligned).
	o, e := strings.TrimSpace(s.redactor.Redact(oc.Stdout)), strings.TrimSpace(s.redactor.Redact(oc.Stderr))
	if permissions.ReadsSecretPath(command) {
		o = secrets.RedactSecretFile(o) // `cat .env` shows its keys, never their values — same as read_file
	}
	exitReason := "" // "interrupted"/"could not run" instead of a bare "exit -1"
	switch {
	case oc.Killed:
		exitReason = "interrupted"
	case exitCode < 0:
		exitReason = "could not run"
	}
	stat := bashStat(o, exitCode, safeCommand)
	displayCmd := safeCommand
	if d := strings.TrimSpace(s.redactor.Redact(description)); d != "" {
		displayCmd = clip(d, 80)
	}
	s.toolLineStat(true, "Bash", displayCmd, "", stat)
	s.flushAllowNote()
	preview := bashPreview(o, e, exitCode)
	if exitReason != "" && o == "" && e == "" {
		preview = []string{exitReason} // a killed command with no output: show WHY, not a bare "exit -1"
	}
	s.toolResult(preview)

	// Catch out-of-band edits: files this command newly changed (e.g. via sed).
	for _, f := range newlyChanged(before, changedFiles(ctx, s.root)) {
		s.markEdited(f)
		postHash, _ := edit.Hash(s.root, f)
		s.noteFileHash(f, postHash) // memcode changed it via bash — keep the stale-guard view current
		s.emit(ctx, events.KindFileEdited, map[string]any{"path": f, "via": "bash", "hash": postHash})
	}

	var b strings.Builder
	if exitReason != "" {
		fmt.Fprintf(&b, "%s\n", exitReason) // interrupted / timed out / could not run — not "exit code: -1"
	} else {
		fmt.Fprintf(&b, "exit code: %d\n", exitCode)
	}
	if o != "" {
		fmt.Fprintf(&b, "--- stdout ---\n%s\n", s.spillToolOutput("bash-stdout", o, maxToolOutput))
	}
	if e != "" {
		fmt.Fprintf(&b, "--- stderr ---\n%s\n", s.spillToolOutput("bash-stderr", e, maxToolOutput))
	}
	if o == "" && e == "" {
		// Be explicit so the model doesn't mistake a silent success for a broken
		// display: the command ran and printed nothing.
		fmt.Fprintf(&b, "(the command produced no output)\n")
	}
	if sandboxed && exitCode != 0 && sandbox.NestingFailure(o+"\n"+e) {
		fmt.Fprintf(&b, "(this command can't run inside memcode's sandbox: it starts its own sandbox or needs sudo. If it is needed, run it again with outside_sandbox: true — the user is asked first.)\n")
	} else if sandboxed && exitCode != 0 && !s.readOnly && !s.chatReadOnly {
		if hint := sandboxDenialHint(o+"\n"+e, pol, dir); hint != "" {
			fmt.Fprintf(&b, "(%s)\n", hint)
		} else if hint := credentialHint(rs.missing); hint != "" {
			fmt.Fprintf(&b, "(%s)\n", hint)
		}
	}
	// Only a real failure is reported as an error to the model. A partial (a chained sequence whose
	// last step returned non-zero but which produced output) is NOT an error — the exit code is in
	// the text above for the model to weigh, but it isn't told the command "failed".
	tr := textResult(b.String())
	tr.isError = stat == statFail
	return tr
}

// bashStat maps a finished bash command to a marker outcome. exit 0 is success. A command that
// couldn't run — negative exit (no exit / signal-killed), 126 (not executable), 127 (not found)
// — is a real failure. A multi-statement SEQUENCE (a; b; c) that produced output but exited
// non-zero is a PARTIAL success: the work ran, only the last step in the chain returned non-zero
// (e.g. a trailing grep that matched nothing). Any other non-zero exit — a single command or
// pipeline that failed (a broken go build/test) — is a real failure.
func bashStat(stdout string, exitCode int, command string) toolStat {
	switch {
	case exitCode == 0:
		return statOK
	case exitCode < 0 || exitCode == 126 || exitCode == 127:
		return statFail
	case permissions.IsSequence(command) && strings.TrimSpace(stdout) != "":
		return statWarn
	default:
		return statFail
	}
}

// runShell executes a user-typed `$` command directly — the direct-shell lane.
// It is NOT an agent turn: no model, no mood/room. The command runs through the
// SAME gate as the bash tool (catastrophic blocked, risky prompts for approval,
// safe/pre-approved run), renders as HIGH-FIDELITY terminal output (the `$` prompt
// plus the command's raw stdout/stderr, byte-for-byte — emitted through the verbatim
// raw path so it never touches the prose/markdown renderer), and is recorded in the
// episodic log so "what did we do earlier?" includes commands you ran by hand.
func (s *Session) runShell(ctx context.Context, command string) {
	command = strings.TrimSpace(command)
	if command == "" {
		return
	}
	// Trailing `&` → background job (dev servers, watchers, log tails): start it
	// detached and DON'T block the turn.
	if base := strings.TrimSpace(strings.TrimSuffix(command, "&")); base != command && base != "" {
		s.runShellBackground(ctx, base)
		return
	}
	prompt := shellPromptStyle().Render("$") + " " + command

	risk, catastrophic := permissions.ClassifyBash(command)
	ok, run, reason := s.gateCommand(ctx, risk, catastrophic, command, "")
	// Provenance notes explain why the AGENT's command ran without a prompt. Here the
	// USER typed the command — they ARE the authorization, so a "pre-approved" /
	// "auto-allowed" sub-line is noise. Discard it (don't let it leak onto the next
	// agent surface either).
	s.allowPending = ""
	if !ok {
		s.emitRaw(prompt + "\n" + delStyle().Render("✖ "+orEmpty(reason, "denied")))
		return
	}

	if s.observer != nil {
		s.observer.Busy(true)
		defer s.observer.Busy(false)
	}
	ctx, endSleep := s.BeginSleepWork(ctx, "shell")
	defer endSleep()

	cctx, cancel := context.WithTimeout(ctx, bashTimeout)
	defer cancel()
	before := changedFiles(ctx, s.root)

	cmd := shellCmd(run)
	cmd.Dir = s.root
	var stdout, stderr strings.Builder
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	runErr := jobs.RunForeground(cctx, cmd) // process-group run: cancel/timeout reaps the whole tree
	exitCode := -1
	if cmd.ProcessState != nil {
		exitCode = cmd.ProcessState.ExitCode()
	}

	kind := events.KindCommandExecuted
	if looksLikeTest(run) {
		kind = events.KindTestRun
	}
	safeCmd := s.redactor.Redact(run)
	s.emit(ctx, kind, map[string]any{"command": safeCmd, "exit": exitCode, "via": "shell"})
	// Persist command + combined output + exit so it can be recalled as the "last
	// shell result" for explain/fix-last (and shows in recap/commits/search).
	combined := strings.TrimSpace(stdout.String() + "\n" + stderr.String())
	s.logShell(run, combined, exitCode)

	// Build the block VERBATIM: the styled `$` prompt, then the command's raw output
	// exactly as it printed it — no markdown, no branding, blank lines and whitespace
	// preserved. A successful command shows only its output (silent on no output, like
	// a real shell); failures get a red footer.
	var b strings.Builder
	b.WriteString(prompt + "\n")
	if o := strings.TrimRight(sanitizeTermOutput(s.redactor.Redact(stdout.String())), "\n"); o != "" {
		b.WriteString(truncate(o, maxToolOutput) + "\n")
	}
	if e := strings.TrimRight(sanitizeTermOutput(s.redactor.Redact(stderr.String())), "\n"); e != "" {
		b.WriteString(truncate(e, maxToolOutput) + "\n")
	}
	switch exitReason := abnormalExitReason(cctx, runErr, exitCode); {
	case exitReason != "":
		b.WriteString(delStyle().Render("✖ "+exitReason) + "\n") // interrupted / timed out, not "error: context canceled"
	case exitCode != 0:
		b.WriteString(delStyle().Render(fmt.Sprintf("✖ exit %d", exitCode)) + "\n")
	}
	s.emitRaw(strings.TrimRight(b.String(), "\n"))

	// Attribute files this command changed so memcode's state stays accurate.
	for _, f := range newlyChanged(before, changedFiles(ctx, s.root)) {
		s.markEdited(f)
		postHash, _ := edit.Hash(s.root, f)
		s.noteFileHash(f, postHash) // memcode changed it via $ shell — keep the stale-guard view current
		s.emit(ctx, events.KindFileEdited, map[string]any{"path": f, "via": "shell", "hash": postHash})
	}
}

// sanitizeTermOutput strips terminal CONTROL sequences from captured command output so a
// TUI/interactive app's escapes (alt-screen switch, cursor moves, clears, OSC) can't corrupt
// memcode's own screen when the `$` lane shows the output inline — while KEEPING SGR color
// (ESC[…m) so colored banners and build logs still render, matching how Claude Code surfaces
// captured output. Byte-oriented and UTF-8-safe (multibyte runes are ≥0x80, never confused with
// ESC/C0). Also drops bare \r (overwrite) and other C0 controls except \n and \t.
func sanitizeTermOutput(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); {
		c := s[i]
		if c == 0x1b && i+1 < len(s) { // ESC
			switch s[i+1] {
			case '[': // CSI: ESC [ params/intermediates (0x20–0x3f) final (0x40–0x7e)
				j := i + 2
				for j < len(s) && s[j] >= 0x20 && s[j] <= 0x3f {
					j++
				}
				if j < len(s) { // final byte present
					if s[j] == 'm' { // SGR (color/style) — keep verbatim
						b.WriteString(s[i : j+1])
					} // every other CSI (cursor/screen/clear) — drop
					i = j + 1
					continue
				}
				return b.String() // truncated CSI at end — drop the rest
			case ']': // OSC: ESC ] … (BEL | ESC \) — drop entirely (titles, hyperlinks)
				j := i + 2
				for j < len(s) && s[j] != 0x07 && !(s[j] == 0x1b && j+1 < len(s) && s[j+1] == '\\') {
					j++
				}
				switch {
				case j >= len(s):
					return b.String()
				case s[j] == 0x07:
					i = j + 1
				default:
					i = j + 2 // ESC \
				}
				continue
			default: // other 2-byte ESC sequence — drop
				i += 2
				continue
			}
		}
		if c < 0x20 && c != '\n' && c != '\t' { // C0 controls (incl. \r) — drop
			i++
			continue
		}
		b.WriteByte(c)
		i++
	}
	return b.String()
}

// emitRaw prints a block VERBATIM: via the UIObserver's raw path (which the TUI
// routes straight to scrollback, bypassing the markdown/prose renderer) when one is
// attached, else to the plain output writer (already verbatim for the line-REPL).
// High fidelity — no branding, no mangling, whitespace and blank lines intact.
func (s *Session) emitRaw(block string) {
	if s.observer != nil {
		s.observer.Raw(block)
		return
	}
	s.printf("%s\n", block)
}

// browserMode is the spawn spec's browser mode for a session's chrome flag.
func browserMode(chrome bool) string {
	if chrome {
		return "ephemeral"
	}
	return ""
}
