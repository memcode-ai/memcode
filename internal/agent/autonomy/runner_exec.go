package autonomy

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/memcode-ai/memcode/engine"
	"github.com/memcode-ai/memcode/engine/wire"
	"github.com/memcode-ai/memcode/internal/agent/continuation"
	"github.com/memcode-ai/memcode/internal/browser/broker"
	"github.com/memcode-ai/memcode/internal/jobs"
	"github.com/memcode-ai/memcode/internal/llm"
	"github.com/memcode-ai/memcode/internal/provider"
)

// Executive is one bounded decision loop for an agent running unattended. Each RunOnce is a
// single bounded wake: read durable state, run one LLM turn with domain-neutral
// tools, journal consequential actions, then complete, schedule the next wake,
// or suspend for human input. It never holds an open loop.
type Executive struct {
	Store   *Store
	Home    string
	AgentID string
	// Objective is the durable outcome this wake advances, read from the
	// agent's configuration (gwconfig.Agent.Objective) rather than the store —
	// a human edits it in one place and it hot-reloads. An empty Objective
	// blocks the run rather than inventing one.
	Objective string
	Runner    *llm.Runner
	Now       func() time.Time
	MaxSteps  int
	// DelegationDepth is this wake's own depth in a delegation chain — 0 for a
	// top-level RunOnce/ResumeSuspended wake. A worker spawned via delegate is
	// itself a plain `memcode run` job, not another Executive, so depth never
	// grows past 1 today; the field exists so ValidateDelegation's depth check
	// means something even before nested Personal-Agent delegation exists.
	DelegationDepth int
}

type RunOutcome struct {
	RunID         string     `json:"run_id"`
	Status        string     `json:"status"`
	Report        string     `json:"report"`
	NextWakeAt    *time.Time `json:"next_wake_at,omitempty"`
	InteractionID string     `json:"interaction_id,omitempty"`
}

func strProp(desc string) map[string]any {
	return map[string]any{"type": "string", "description": desc}
}
func obj(props map[string]any, required ...string) map[string]any {
	m := map[string]any{"type": "object", "properties": props}
	if len(required) > 0 {
		m["required"] = required
	}
	return m
}

var executiveToolDefs = []wire.ToolDef{
	{
		Name:        "subgoal_update",
		Description: "Create or update an intermediate subgoal beneath the objective. Subgoals are agent-generated planning data and never expand authority. Provide id, description, status (pending|active|done|abandoned|blocked), priority, rationale.",
		InputSchema: obj(map[string]any{
			"id":          strProp("stable subgoal id, e.g. sg-1"),
			"description": strProp("what this subgoal achieves"),
			"status":      strProp("pending|active|done|abandoned|blocked"),
			"priority":    map[string]any{"type": "integer", "description": "higher runs first"},
			"rationale":   strProp("why this subgoal exists"),
		}, "id", "description", "status"),
	},
	{
		Name:        "remember",
		Description: "Append something durable to this agent's memory (memory.md in its home), so it is known on every future wake and never has to be asked again. Use it for what you learn about the user and their environment — a preference, a constraint, an answer they gave you. Write one short, self-contained sentence in plain language, including where it came from when that matters (\"Tim said ...\", \"the resume lists ...\").",
		InputSchema: obj(map[string]any{
			"note": strProp("one durable sentence to remember, e.g. \"Tim is a US citizen and needs no visa sponsorship (he confirmed this directly).\""),
		}, "note"),
	},
	{
		Name:        "read_file",
		Description: "Read a file inside an approved filesystem grant (observe).",
		InputSchema: obj(map[string]any{"path": strProp("absolute path within a granted filesystem root")}, "path"),
	},
	{
		Name:        "write_file",
		Description: "Write a file inside an approved filesystem grant (local_mutation). Journaled.",
		InputSchema: obj(map[string]any{
			"path":    strProp("absolute path within a granted writable root"),
			"content": strProp("file contents"),
		}, "path", "content"),
	},
	{
		Name:        "schedule_wake",
		Description: "Schedule the next bounded wake for this objective (interval like 30m, or an RFC3339 time). The agent never runs continuously; it must schedule its next wake.",
		InputSchema: obj(map[string]any{
			"after":  strProp("Go duration from now, e.g. 30m"),
			"at":     strProp("RFC3339 timestamp"),
			"reason": strProp("why the next wake is needed"),
		}),
	},
	{
		Name:        "ask_user",
		Description: "Ask the human a question and suspend durably until answered. The whole wake pauses; answer resumes it with exact continuation. Use for missing info, approval, or clarification.",
		InputSchema: obj(map[string]any{
			"question": strProp("the question for the human"),
			"context":  strProp("what the human needs to know to answer"),
		}, "question"),
	},
	{
		Name:        "report",
		Description: "End this wake with a status report and mark the run completed. Include what was done and the next planned step.",
		InputSchema: obj(map[string]any{"summary": strProp("concise status report")}, "summary"),
	},
	{
		Name:        "delegate",
		Description: "Delegate a bounded task to a scoped worker — a full memcode agent (browser, MCP, shell, filesystem, skills — whatever toolsets you name) running as a detached job, NOT another executive. Use this whenever the objective needs a real capability outside this executive's own 7 tools (browsing a site, calling an MCP tool, running a shell command, editing code). The worker's toolset/consequences must be a subset of this agent's own approved policy — expanding authority is rejected. This wake ends without the result; call check_delegate on a later wake (schedule_wake first) to collect it.",
		InputSchema: obj(map[string]any{
			"task":                 strProp("the bounded task for the worker, self-contained (the worker has no access to this conversation)"),
			"expected_output":      strProp("what a successful result looks like"),
			"completion_condition": strProp("how the worker knows it's done"),
			"toolsets":             map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": "toolsets/tools the worker may use, e.g. [\"browser\"], [\"mcp:gmail\"] — must be a subset of this agent's approved allowed_tools. \"browser\" defaults to the user's OWN already-running, already-logged-in Chrome (existing sessions: Gmail, LinkedIn, etc.) — use \"browser:ephemeral\" instead only when the task genuinely wants a fresh, logged-out profile."},
			"consequences":         map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": "consequence classes this task may incur, e.g. [\"observe\"], [\"external_effect\"] — must be a subset of this agent's approved consequence classes"},
			"max_seconds":          map[string]any{"type": "integer", "description": "wall-clock budget for the worker"},
		}, "task", "expected_output", "completion_condition"),
	},
	{
		Name:        "check_delegate",
		Description: "Check on a job started by delegate. Returns its status (running, done, failed, stopped) and, once finished, its result text. Call this on the wake after you delegated, not the same wake.",
		InputSchema: obj(map[string]any{"job_id": strProp("the job id returned by delegate")}, "job_id"),
	},
}

func toolNames(defs []wire.ToolDef) []string {
	out := make([]string, len(defs))
	for i, d := range defs {
		out[i] = d.Name
	}
	return out
}

// RunOnce executes a single bounded wake for the agent's primary objective.
// It fails closed: no approved policy, inactive objective, or an expired/revoked
// policy all block consequential work before any LLM call is made.
func (e *Executive) RunOnce(ctx context.Context) (RunOutcome, error) {
	if e.Now == nil {
		e.Now = time.Now
	}
	if e.MaxSteps <= 0 {
		e.MaxSteps = 8
	}
	now := e.now().UTC()

	// The objective is configuration (gateway.yaml), not database state — one
	// source, edited by a human, hot-reloaded. The store keeps only what accrues
	// from running: subgoals, actions, policies, interactions.
	if strings.TrimSpace(e.Objective) == "" {
		return RunOutcome{Status: "blocked", Report: "no objective set for this agent"}, nil
	}
	pol, hasPol, err := e.Store.ApprovedPolicy(ctx, "primary")
	if err != nil {
		return RunOutcome{}, err
	}
	if !hasPol {
		return RunOutcome{Status: "blocked", Report: "no approved policy — consequential work is blocked until one is approved (gw_policy)"}, nil
	}
	var policyDoc DelegationPolicy
	if err := json.Unmarshal(pol.Document, &policyDoc); err != nil {
		return RunOutcome{}, fmt.Errorf("approved policy is corrupt: %w", err)
	}
	if !policyDoc.AllowsConsequence(Observe, now) {
		return RunOutcome{Status: "blocked", Report: "approved policy is expired or revoked"}, nil
	}
	if err := ValidateExecutiveBudget(nonzero(policyDoc.MaxSeconds, 600), nonzero(policyDoc.MaxActionsPerPeriod, e.MaxSteps), policyDoc.MaxDelegationDepth); err != nil {
		return RunOutcome{}, err
	}

	// Filter tools to the policy's allowlist (deny wins; empty = all non-suspending core).
	tools := e.allowedTools(policyDoc)
	if len(tools) == 0 {
		return RunOutcome{Status: "blocked", Report: "policy allows no executive tools"}, nil
	}

	runID := fmt.Sprintf("run-%d", now.UnixNano())
	env, _ := json.Marshal(map[string]any{"agent": e.AgentID, "policy_hash": pol.Hash, "tools": toolNames(tools)})
	if err := e.Store.CreateRun(ctx, Run{ID: runID, ObjectiveID: "primary", Status: "running", Envelope: env}); err != nil {
		return RunOutcome{}, err
	}

	// Build the opening user turn; the durable objective/subgoal/fact state rides
	// as the doctrine `state` fact (Mode: personal).
	msgs := []wire.Message{{Role: "user", Blocks: []wire.Block{wire.TextBlock("Advance the objective with one bounded step. Call report when done, schedule_wake to set the next wake, or ask_user if you need the human.")}}}
	out := e.loop(ctx, runID, policyDoc, pol.Hash, msgs, tools)
	_ = e.Store.UpdateRunStatus(ctx, runID, out.Status, json.RawMessage(fmt.Sprintf(`{"report":%q}`, out.Report)))
	return out, nil
}

// loop runs one wake's bounded run of the engine loop over a message history.
// Shared by RunOnce and resume, which re-enters with the saved transcript plus
// the answered tool_result appended.
func (e *Executive) loop(ctx context.Context, runID string, policyDoc DelegationPolicy, policyHash string, msgs []wire.Message, tools []wire.ToolDef) RunOutcome {
	if e.MaxSteps <= 0 {
		e.MaxSteps = 8
	}
	turn := &engine.Turn{}
	h := &wakeHost{e: e, turn: turn, runID: runID, policy: policyDoc, policyHash: policyHash, tools: tools}
	h.out = RunOutcome{RunID: runID, Status: "completed"}
	// Every failure is already recorded in the outcome by the host.
	_, _ = turn.Run(ctx, h, &msgs)
	return h.out
}

// wakeHost is the executive's side of the engine loop: policy-gated tools, a
// step budget per wake, and suspension to ask a human.
type wakeHost struct {
	e          *Executive
	turn       *engine.Turn
	runID      string
	policy     DelegationPolicy
	policyHash string
	tools      []wire.ToolDef

	out       RunOutcome
	suspended bool
	reported  bool
}

var _ engine.Host = (*wakeHost)(nil)

func (h *wakeHost) Call(ctx context.Context, messages *[]wire.Message) (wire.Response, error) {
	resp, err := h.e.Runner.Complete(ctx, llm.MainLoop, wire.Request{
		Mode:     "autonomous",
		Facts:    map[string]string{"state": h.e.stateSummary(h.policy)},
		Messages: *messages,
		Tools:    h.tools,
	})
	// A reply that did not stop for tools has ended the turn: a tool call in it
	// (cut off at the output limit, say) is not run.
	if err == nil && resp.StopReason != "tool_use" {
		var kept []wire.Block
		for _, b := range resp.Blocks {
			if b.Type != "tool_use" {
				kept = append(kept, b)
			}
		}
		resp.Blocks = kept
	}
	return resp, err
}

func (h *wakeHost) Compact(context.Context, *[]wire.Message) (string, bool) { return "", false }

func (h *wakeHost) Failed(ctx context.Context, err error) error {
	h.fail(ctx, "model error: "+err.Error())
	return nil
}

func (h *wakeHost) fail(ctx context.Context, report string) {
	h.out.Status = "failed"
	h.out.Report = report
	_ = h.e.Store.UpdateRunStatus(ctx, h.runID, "failed", json.RawMessage(fmt.Sprintf(`{%q:%q}`, "error", report)))
}

func (h *wakeHost) Steer() (string, func([]wire.Message)) { return "", nil }

func (h *wakeHost) Finish(_ context.Context, _ *[]wire.Message, resp wire.Response) (bool, bool, error) {
	h.out.Report = strings.TrimSpace(resp.Text())
	return false, true, nil
}

func (h *wakeHost) Execute(ctx context.Context, messages []wire.Message, calls []wire.Block) ([]wire.Block, bool, error) {
	var results []wire.Block
	for _, c := range calls {
		res, susp, err := h.e.execTool(ctx, h.runID, h.policy, h.policyHash, c, messages)
		if err != nil {
			results = append(results, wire.Block{Type: "tool_result", ToolUseID: c.ID, Content: "error: " + err.Error(), IsError: true})
			continue
		}
		if susp != nil {
			// Suspension must be the sole tool use; execTool persisted the exact
			// continuation.
			if len(calls) != 1 {
				results = append(results, wire.Block{Type: "tool_result", ToolUseID: c.ID, Content: "ask_user must be the only tool call in a response", IsError: true})
				continue
			}
			h.suspended = true
			h.out.Status = "suspended"
			h.out.InteractionID = susp.ID
			h.out.Report = "waiting for human: " + susp.Question
			break
		}
		if res.report != "" {
			h.out.Report = res.report
			h.reported = true
		}
		if res.nextWake != nil {
			h.out.NextWakeAt = res.nextWake
		}
		results = append(results, wire.Block{Type: "tool_result", ToolUseID: c.ID, Content: res.content})
	}
	return results, false, nil
}

func (h *wakeHost) Executed(context.Context, []wire.Message, wire.Response) error { return nil }

func (h *wakeHost) Stalled(why string, stop bool) error {
	if stop {
		h.fail(context.Background(), "stopped: "+why)
	}
	return nil
}

// Continue ends the wake on a question, a report, or the step budget.
func (h *wakeHost) Continue(ctx context.Context, _ *[]wire.Message) (bool, bool, error) {
	if h.suspended {
		_ = h.e.Store.UpdateRunStatus(ctx, h.runID, "waiting", json.RawMessage(fmt.Sprintf(`{"interaction_id":%q}`, h.out.InteractionID)))
		return true, false, nil
	}
	return h.reported || h.turn.Iteration >= h.e.MaxSteps, true, nil
}

func (h *wakeHost) Notify(engine.Event) {}

func nonzero(v, d int) int {
	if v == 0 {
		return d
	}
	return v
}

func (e *Executive) now() time.Time {
	if e.Now != nil {
		return e.Now()
	}
	return time.Now()
}

// allowedTools filters the executive toolset by policy. The policy's
// AllowedTools is the primary gate: when non-empty, only those tools are
// exposed. Consequence classes are a second gate — a mutation/external tool is
// exposed only if both listed AND its consequence class is allowed. Observe/
// planning tools still require their (implicit) class to pass.
func (e *Executive) allowedTools(p DelegationPolicy) []wire.ToolDef {
	now := e.now().UTC()
	allowed := map[string]bool{}
	restrictByName := len(p.AllowedTools) > 0
	for _, t := range p.AllowedTools {
		allowed[t] = true
	}
	// consequence requirement per tool
	need := map[string]ConsequenceClass{
		"read_file":  Observe,
		"write_file": LocalMutation,
	}
	var out []wire.ToolDef
	for _, d := range executiveToolDefs {
		if restrictByName && !allowed[d.Name] {
			continue // not in the policy's allowlist
		}
		if cons, ok := need[d.Name]; ok && !p.AllowsConsequence(cons, now) {
			continue // consequence class not granted
		}
		out = append(out, d)
	}
	return out
}

// stateSummary renders the durable objective/subgoal/fact state as the doctrine
// `state` fact for the personal mode. It is data, not prompt prose.
func (e *Executive) stateSummary(p DelegationPolicy) string {
	var b strings.Builder
	fmt.Fprintf(&b, "Objective: %s\n", e.Objective)
	fmt.Fprintf(&b, "Policy consequence classes: %v; delegation depth %d.\n", p.ConsequenceClasses, p.MaxDelegationDepth)
	if subs, err := e.Store.ListSubgoals(context.Background(), "primary"); err == nil && len(subs) > 0 {
		b.WriteString("Current subgoals:\n")
		for _, g := range subs {
			fmt.Fprintf(&b, "  - [%s] %s (%s)\n", g.Status, g.Description, g.ID)
		}
	}
	if mem := ReadMemory(e.Home); mem != "" {
		b.WriteString("What you know (memory.md):\n")
		b.WriteString(mem)
		if !strings.HasSuffix(mem, "\n") {
			b.WriteString("\n")
		}
	}
	return b.String()
}

type toolResult struct {
	content  string
	report   string
	nextWake *time.Time
}

type suspensionInfo struct {
	ID, Question string
}

// execTool runs one executive tool under the policy. It returns a result, or a
// suspension if the tool is ask_user.
func (e *Executive) execTool(ctx context.Context, runID string, p DelegationPolicy, policyHash string, call wire.Block, msgs []wire.Message) (toolResult, *suspensionInfo, error) {
	now := e.now().UTC()
	journaling := func(kind, target string, cons ConsequenceClass, req json.RawMessage) (string, error) {
		actID := fmt.Sprintf("act-%d", now.UnixNano())
		_, fresh, err := e.Store.ReserveAction(ctx, ActionIntent{
			ID: actID, ObjectiveID: "primary", RunID: runID, Kind: kind, Target: target,
			Consequence: cons, PolicyHash: policyHash, Request: req,
		})
		if err != nil {
			return "", err
		}
		if !fresh {
			return "", fmt.Errorf("duplicate action rejected")
		}
		return actID, e.Store.MarkActionRunning(ctx, actID)
	}

	switch call.Name {
	case "subgoal_update":
		var in struct {
			ID, Description, Status, Rationale string
			Priority                           int
		}
		if err := json.Unmarshal(call.Input, &in); err != nil {
			return toolResult{}, nil, err
		}
		err := e.Store.UpsertSubgoal(ctx, Subgoal{ID: in.ID, ObjectiveID: "primary", Description: in.Description, Status: in.Status, Priority: in.Priority, Rationale: in.Rationale})
		if err != nil {
			return toolResult{}, nil, err
		}
		return toolResult{content: "subgoal " + in.ID + " recorded"}, nil, nil

	case "remember":
		var in struct {
			Note string `json:"note"`
		}
		if err := json.Unmarshal(call.Input, &in); err != nil {
			return toolResult{}, nil, err
		}
		if err := AppendMemory(e.Home, in.Note); err != nil {
			return toolResult{}, nil, err
		}
		return toolResult{content: "remembered"}, nil, nil

	case "read_file":
		var in struct{ Path string }
		if err := json.Unmarshal(call.Input, &in); err != nil {
			return toolResult{}, nil, err
		}
		data, err := e.readGranted(in.Path)
		if err != nil {
			return toolResult{}, nil, err
		}
		return toolResult{content: data}, nil, nil

	case "write_file":
		var in struct{ Path, Content string }
		if err := json.Unmarshal(call.Input, &in); err != nil {
			return toolResult{}, nil, err
		}
		if !p.AllowsConsequence(LocalMutation, now) {
			return toolResult{}, nil, fmt.Errorf("policy does not allow local_mutation")
		}
		actID, err := journaling("write_file", in.Path, LocalMutation, call.Input)
		if err != nil {
			return toolResult{}, nil, err
		}
		if err := e.writeGranted(in.Path, in.Content); err != nil {
			_ = e.Store.CompleteAction(ctx, actID, ActionFailed, json.RawMessage(fmt.Sprintf(`{%q:%q}`, "error", err.Error())), nil)
			return toolResult{}, nil, err
		}
		_ = e.Store.CompleteAction(ctx, actID, ActionSucceeded, nil, nil)
		return toolResult{content: "wrote " + in.Path}, nil, nil

	case "schedule_wake":
		var in struct{ After, At, Reason string }
		if err := json.Unmarshal(call.Input, &in); err != nil {
			return toolResult{}, nil, err
		}
		var next time.Time
		if in.After != "" {
			d, err := time.ParseDuration(in.After)
			if err != nil {
				return toolResult{}, nil, err
			}
			next = now.Add(d)
		} else if in.At != "" {
			t, err := time.Parse(time.RFC3339, in.At)
			if err != nil {
				return toolResult{}, nil, err
			}
			next = t
		} else {
			return toolResult{}, nil, fmt.Errorf("schedule_wake needs after or at")
		}
		tid := fmt.Sprintf("wake-%d", next.Unix())
		if err := e.Store.CreateTrigger(ctx, Trigger{ID: tid, ObjectiveID: "primary", Kind: "next_wake", Spec: next.Format(time.RFC3339), NextDueAt: &next}); err != nil {
			return toolResult{}, nil, err
		}
		return toolResult{content: "next wake at " + next.Format(time.RFC3339), nextWake: &next}, nil, nil

	case "delegate":
		var in struct {
			Task                string   `json:"task"`
			ExpectedOutput      string   `json:"expected_output"`
			CompletionCondition string   `json:"completion_condition"`
			Toolsets            []string `json:"toolsets"`
			Consequences        []string `json:"consequences"`
			MaxSeconds          int      `json:"max_seconds"`
		}
		if err := json.Unmarshal(call.Input, &in); err != nil {
			return toolResult{}, nil, err
		}
		var consequences []ConsequenceClass
		for _, c := range in.Consequences {
			cls := ConsequenceClass(c)
			if !p.AllowsConsequence(cls, now) {
				return toolResult{}, nil, fmt.Errorf("policy does not allow delegating consequence %q", c)
			}
			consequences = append(consequences, cls)
		}
		browserSession := browserModeFor(in.Toolsets)
		env := ExecutionEnvelope{
			Task: in.Task, ExpectedOutput: in.ExpectedOutput, CompletionCondition: in.CompletionCondition,
			Toolsets: in.Toolsets, Consequences: consequences, ParentRunID: runID,
			Budgets:         jobs.ExecutionBudgets{MaxSeconds: in.MaxSeconds},
			DelegationDepth: e.DelegationDepth + 1,
			AllowDelegation: false, // the worker is a plain memcode run, not another executive — it cannot delegate further
			BrowserSession:  browserSession,
		}
		if err := ValidateDelegation(p, env); err != nil {
			return toolResult{}, nil, err
		}
		if browserSession == BrowserExistingChrome {
			// Fail closed BEFORE spawning anything: a worker that can't reach
			// the broker must never silently run with ephemeral (logged-out)
			// Chrome instead — that would complete "successfully" while doing
			// something other than what was asked and authorized.
			sock, err := broker.SocketPath()
			if err != nil || !broker.NewClient(sock).Reachable() {
				return toolResult{}, nil, fmt.Errorf("existing-Chrome is not available (gateway not running, or existing-Chrome not set up — check with gw_browser) — refusing to fall back to ephemeral Chrome")
			}
		}
		actID, err := journaling("delegate", in.Task, delegateConsequence(consequences), call.Input)
		if err != nil {
			return toolResult{}, nil, err
		}
		workDir, err := e.delegateRoot()
		if err != nil {
			_ = e.Store.CompleteAction(ctx, actID, ActionFailed, json.RawMessage(fmt.Sprintf(`{%q:%q}`, "error", err.Error())), nil)
			return toolResult{}, nil, err
		}
		if _, err := PrepareRunDirectory(e.Home, runID, env); err != nil {
			_ = e.Store.CompleteAction(ctx, actID, ActionFailed, json.RawMessage(fmt.Sprintf(`{%q:%q}`, "error", err.Error())), nil)
			return toolResult{}, nil, err
		}
		// The delegate runs on the executive's own execution binding: the same
		// model on the same source, or it does not start.
		var childEnv []string
		if e.Runner != nil {
			b, bound, berr := e.Runner.Binding()
			if berr != nil {
				_ = e.Store.CompleteAction(ctx, actID, ActionFailed, json.RawMessage(fmt.Sprintf(`{%q:%q}`, "error", berr.Error())), nil)
				return toolResult{}, nil, berr
			}
			if bound {
				childEnv = provider.BindingEnvFor(b)
			}
		}
		job, err := jobs.SpawnWithSpec(jobs.SpawnSpec{
			Env:        childEnv,
			Root:       workDir,
			Task:       fmt.Sprintf("%s\n\nExpected output: %s\nDone when: %s", in.Task, in.ExpectedOutput, in.CompletionCondition),
			Mode:       delegateMode(consequences),
			ToolPolicy: jobs.ToolPolicy{Allowed: in.Toolsets},
			Budgets:    env.Budgets,
			AgentID:    e.AgentID, ObjectiveID: "primary", RunID: runID, ParentRunID: runID,
			PolicyHash: policyHash, BrowserMode: browserSession, ReportBack: true,
		})
		if err != nil {
			_ = e.Store.CompleteAction(ctx, actID, ActionFailed, json.RawMessage(fmt.Sprintf(`{%q:%q}`, "error", err.Error())), nil)
			return toolResult{}, nil, err
		}
		// Link the job to its action so check_delegate can close it out later:
		// RunOnce is one bounded wake, so the worker's result necessarily
		// arrives on a subsequent wake, not this one.
		_ = e.Store.LinkActionJob(ctx, actID, job.ID)
		return toolResult{content: fmt.Sprintf("delegated as job %s — call check_delegate on a later wake to collect the result", job.ID)}, nil, nil

	case "check_delegate":
		var in struct {
			JobID string `json:"job_id"`
		}
		if err := json.Unmarshal(call.Input, &in); err != nil {
			return toolResult{}, nil, err
		}
		workDir, err := e.delegateRoot()
		if err != nil {
			return toolResult{}, nil, err
		}
		job, err := jobs.Get(workDir, in.JobID)
		if err != nil {
			return toolResult{}, nil, fmt.Errorf("no delegated job %q: %w", in.JobID, err)
		}
		if job.Status == jobs.StatusRunning || job.Status == jobs.StatusWaiting {
			return toolResult{content: fmt.Sprintf("job %s still %s", job.ID, job.Status)}, nil, nil
		}
		actID, _ := e.Store.ActionForJob(ctx, in.JobID)
		status, result := ActionSucceeded, json.RawMessage(fmt.Sprintf(`{"result":%q}`, job.Result))
		if job.Status != jobs.StatusDone || job.ExitCode != 0 {
			status, result = ActionFailed, json.RawMessage(fmt.Sprintf(`{"status":%q,"exit_code":%d}`, job.Status, job.ExitCode))
		}
		if actID != "" {
			_ = e.Store.CompleteAction(ctx, actID, status, result, nil)
		}
		return toolResult{content: fmt.Sprintf("job %s %s: %s", job.ID, job.Status, job.Result)}, nil, nil

	case "ask_user":
		var in struct{ Question, Context string }
		if err := json.Unmarshal(call.Input, &in); err != nil {
			return toolResult{}, nil, err
		}
		interactionID := fmt.Sprintf("int-%d", now.UnixNano())
		// Persist the durable interaction (fails if DB write fails → no suspension).
		if err := e.Store.InsertInteraction(ctx, Interaction{
			ID: interactionID, AgentID: e.AgentID, ObjectiveID: "primary", RunID: runID,
			Kind: "question", Question: in.Question, Context: in.Context, ToolUseID: call.ID, Status: "pending",
		}); err != nil {
			return toolResult{}, nil, fmt.Errorf("could not persist interaction: %w", err)
		}
		// Persist the exact continuation for resume (transcript + tool_use_id).
		assistant := msgs[len(msgs)-1]
		if err := writeSuspension(e.Home, runID, interactionID, call, assistant, msgs); err != nil {
			return toolResult{}, nil, fmt.Errorf("could not persist continuation: %w", err)
		}
		return toolResult{}, &suspensionInfo{ID: interactionID, Question: in.Question}, nil

	case "report":
		var in struct{ Summary string }
		if err := json.Unmarshal(call.Input, &in); err != nil {
			return toolResult{}, nil, err
		}
		return toolResult{content: "reported", report: in.Summary}, nil, nil

	default:
		return toolResult{}, nil, fmt.Errorf("unknown executive tool %q", call.Name)
	}
}

// delegateRoot is the project root a delegated worker runs in: the agent's own
// workspace (the same directory write_file treats as always-writable). A
// worker that needs a different project is future work — for now every
// delegated job is rooted here, and jobs.Get must be called against the same
// root to find it again.
func (e *Executive) delegateRoot() (string, error) {
	dir := filepath.Join(e.Home, "workspace")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	return dir, nil
}

// delegateConsequence reports the highest-stakes consequence class in a
// delegated task, for the action journal entry (ReserveAction needs exactly
// one). Order matches the severity ExecutionEnvelope.Consequences is checked
// in: an empty request journals as pure observation.
func delegateConsequence(cs []ConsequenceClass) ConsequenceClass {
	order := []ConsequenceClass{Destructive, LegalAttestation, Financial, ExternalRepresentation, ExternalEffect, LocalMutation, Observe}
	have := map[ConsequenceClass]bool{}
	for _, c := range cs {
		have[c] = true
	}
	for _, c := range order {
		if have[c] {
			return c
		}
	}
	return Observe
}

// delegateMode picks the worker's permission mode from what it's authorized to
// do. Detached jobs have no human to answer approval prompts (SetNoApprover),
// so --ask is the fail-closed choice for anything beyond safe local mutation:
// the worker simply can't perform an action requiring approval, rather than
// silently getting more authority than the policy actually granted it.
func delegateMode(cs []ConsequenceClass) string {
	for _, c := range cs {
		if c != Observe && c != LocalMutation {
			return "ask"
		}
	}
	return "auto"
}

// browserModeFor reports the jobs.SpawnSpec.BrowserMode for a requested
// toolset list. A bare "browser" defaults to BrowserExistingChrome — the
// user's own already-running, already-logged-in Chrome, reached through the
// gateway-owned broker (see internal/browser/broker) — because a Personal
// Agent's whole point is acting as the user, and most useful browser work
// (Gmail, LinkedIn, an ATS, an internal dashboard) requires being signed in.
// "browser:ephemeral" is the explicit opt-down to a fresh, logged-out
// profile, for tasks that genuinely don't want the user's session (e.g.
// visiting a site anonymously). See docs/design/autonomous-agents.md "Browser
// broker trust boundary".
func browserModeFor(toolsets []string) string {
	for _, t := range toolsets {
		switch t {
		case "browser", "browser:existing_chrome":
			return BrowserExistingChrome
		case "browser:ephemeral":
			return BrowserEphemeral
		}
	}
	return ""
}

// readGranted reads a file only if it lies within an approved filesystem grant.
func (e *Executive) readGranted(path string) (string, error) {
	res, err := e.Store.ListResources(context.Background(), "primary")
	if err != nil {
		return "", err
	}
	// The agent's own home is always readable.
	if PathWithinGrant(path, e.Home) {
		b, err := os.ReadFile(path)
		return string(b), err
	}
	for _, r := range res {
		if r.Type == "filesystem" && r.Status == "active" && PathWithinGrant(path, r.Locator) {
			b, err := os.ReadFile(path)
			return string(b), err
		}
	}
	return "", fmt.Errorf("path %s is not within an approved filesystem grant", path)
}

func (e *Executive) writeGranted(path, content string) error {
	res, err := e.Store.ListResources(context.Background(), "primary")
	if err != nil {
		return err
	}
	writable := func(r Resource) bool {
		return r.Type == "filesystem" && r.Status == "active" && (r.AccessMode == "write" || r.AccessMode == "admin") && PathWithinGrant(path, r.Locator)
	}
	// The generated workspace is always writable (agent-owned).
	if PathWithinGrant(path, filepath.Join(e.Home, "workspace")) {
		return os.WriteFile(path, []byte(content), 0o600)
	}
	for _, r := range res {
		if writable(r) {
			return os.WriteFile(path, []byte(content), 0o600)
		}
	}
	return fmt.Errorf("path %s is not within a writable approved filesystem grant", path)
}

// suspensionDir is where this run's continuations live. The executive keeps no
// transcript between wakes, so its continuations sit beside the run rather than
// under a session directory (see continuation.SessionDir for the interactive
// layout).
func suspensionDir(home, runID string) string {
	return filepath.Join(home, "runs", runID)
}

// writeSuspension persists the exact continuation for an ask_user suspension.
// It stores the full message transcript (Messages) because a wake rebuilds its
// context from durable state and has no transcript to append to on resume.
func writeSuspension(home, runID, interactionID string, call wire.Block, assistant wire.Message, msgs []wire.Message) error {
	return continuation.Save(suspensionDir(home, runID), continuation.Suspension{
		RunID: runID, InteractionID: interactionID,
		ToolUseID: call.ID, ToolName: call.Name, ToolInput: json.RawMessage(call.Input),
		Assistant: assistant, Messages: msgs,
	})
}

// ResumeSuspended continues a suspended run after its interaction is answered.
// It loads the saved transcript, appends the exact tool_result for the suspended
// tool_use_id, then re-enters the bounded loop so the model actually continues —
// no replay of completed actions, no fabricated user turn. It marks the
// continuation resolved ONLY after the resumed run finishes, so a failure leaves
// the interaction retryable.
func (e *Executive) ResumeSuspended(ctx context.Context, in Interaction, answer string) (RunOutcome, error) {
	dir := suspensionDir(e.Home, in.RunID)
	s, err := continuation.Load(dir, in.ID)
	if err != nil {
		return RunOutcome{}, fmt.Errorf("no resumable continuation for interaction %q: %w", in.ID, err)
	}
	// Re-load the approved policy (it may have narrowed since suspension).
	pol, hasPol, err := e.Store.ApprovedPolicy(ctx, "primary")
	if err != nil {
		return RunOutcome{}, err
	}
	if !hasPol {
		return RunOutcome{}, fmt.Errorf("policy was revoked while suspended — cannot resume")
	}
	var policyDoc DelegationPolicy
	if err := json.Unmarshal(pol.Document, &policyDoc); err != nil {
		return RunOutcome{}, err
	}
	tools := e.allowedTools(policyDoc)

	// Rebuild the transcript with the exact tool result matching the suspended
	// tool_use_id. Not marked resolved yet — see below.
	msgs, err := s.ResumeMessages(wire.Block{Type: "tool_result", ToolUseID: s.ToolUseID, Content: answer})
	if err != nil {
		return RunOutcome{}, err
	}

	out := e.loop(ctx, in.RunID, policyDoc, pol.Hash, msgs, tools)

	// Mark the continuation resolved once the answer has been consumed: either the
	// run reached a terminal state, or it re-suspended on a new interaction (whose
	// own continuation carries the appended answer forward). A hard resume error
	// leaves it unresolved on purpose, so the answer can be given again.
	if out.Status == "completed" || out.Status == "failed" || out.Status == "suspended" {
		_ = continuation.MarkResolved(dir, in.ID)
		_ = e.Store.UpdateRunStatus(ctx, in.RunID, out.Status, json.RawMessage(fmt.Sprintf(`{"report":%q}`, out.Report)))
	}
	return out, nil
}
