// Package runtime is the agent loop: orient via the context compiler, call
// Claude, execute the tool calls it proposes (under the permission gate),
// capture every step as an event, and stop when the model is done. v0 is the
// minimal organism: state → context → LLM → tools → edit/command → diff → test
// → event.
package runtime

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	stdruntime "runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/memcode-ai/memcode/catalog"
	"github.com/memcode-ai/memcode/internal/agent/edit"
	"github.com/memcode-ai/memcode/internal/agent/gitporcelain"
	"github.com/memcode-ai/memcode/internal/agent/input"
	"github.com/memcode-ai/memcode/internal/agent/jobs"
	"github.com/memcode-ai/memcode/internal/agent/mood"
	"github.com/memcode-ai/memcode/internal/agent/permissions"
	"github.com/memcode-ai/memcode/internal/agent/plan"
	"github.com/memcode-ai/memcode/internal/agent/room"
	"github.com/memcode-ai/memcode/internal/agent/secrets"
	"github.com/memcode-ai/memcode/internal/agent/tools"
	"github.com/memcode-ai/memcode/internal/assemble"
	"github.com/memcode-ai/memcode/internal/bedrock"
	"github.com/memcode-ai/memcode/internal/browser"
	"github.com/memcode-ai/memcode/internal/checkpoint"
	"github.com/memcode-ai/memcode/internal/events"
	"github.com/memcode-ai/memcode/internal/gitsafe"
	"github.com/memcode-ai/memcode/internal/hooks"
	"github.com/memcode-ai/memcode/internal/llm"
	"github.com/memcode-ai/memcode/internal/lsp"
	"github.com/memcode-ai/memcode/internal/mcp"
	"github.com/memcode-ai/memcode/internal/policy"
	"github.com/memcode-ai/memcode/internal/provider"
	"github.com/memcode-ai/memcode/internal/runtimes"
	"github.com/memcode-ai/memcode/internal/sandbox"
	"github.com/memcode-ai/memcode/internal/scripts"
	"github.com/memcode-ai/memcode/internal/sessionlog"
	"github.com/memcode-ai/memcode/internal/sessionprune"
	"github.com/memcode-ai/memcode/internal/skills"
	"github.com/memcode-ai/memcode/internal/sleep"
	"github.com/memcode-ai/memcode/internal/store"
	"github.com/memcode-ai/memcode/internal/textutil"
	"github.com/memcode-ai/memcode/internal/todos"
	"github.com/memcode-ai/memcode/internal/wire"
)

const (
	bashTimeout      = 2 * time.Minute
	searchTimeout    = 30 * time.Second // a content search must never hang the turn
	maxParallelTools = 8                // read-only tool calls in one turn run concurrently, capped
	maxToolOutput    = 8 * 1024
	maxFileRead      = 64 * 1024
	coalesceWindow   = 1500 * time.Millisecond // rapid successive lines merge into one turn
	maxAttachInline  = 8 * 1024
	predictMaxTokens = 1024 // predict is two short sections; no need for the 4096 default

	// maxRetriesClientVisible mirrors the SDK client's retry bound (sdk-go client.maxRetries).
	// Shown in the "⊙ retrying (n/N)" TUI line so the user sees the retry budget. Kept in sync
	// manually — the client's constant is unexported (the SDK doesn't export its retry policy).
	maxRetriesClientVisible = 4
)

// Session runs one agent task against a project.
type Session struct {
	selGen atomic.Int64 // bumped by every explicit model selection (SetPin)

	store   store.Store
	runner  *llm.Runner            // metered model gateway (this session's own Fork; shares the central Ledger)
	prov    provider.ModelProvider // raw provider, ONLY for capability checks (WebSearcher/WebFetcher/doctor)
	purpose llm.Purpose            // ledger purpose for THIS session's main loop (main_loop, or explore for scout sub-agents)
	// usageBase is the runner's own-ledger snapshot when this session id began;
	// the finished event reports own usage since then (see emitSessionFinished).
	usageBase llm.LedgerSnapshot
	// parentSessionID links a delegated worker's session to the session that
	// spawned it (a worker's Run mints its own id).
	parentSessionID string
	root            string
	model           string
	scoutModel      string // model for read-only explore sub-agents (cheap; Luna by default)
	pin             string // the session's PRIMARY model label (resolved once at start; changed only by /model)
	// policy is the user's behavior layer: typed settings on named decision
	// points, resolved deterministically (internal/policy). The delegated model
	// is one policy among several rather than a bespoke field.
	policy          *policy.Resolver
	lastServedModel string // last turn's serving model — cross-family thinking-block hygiene (loop.go)
	pinWindow       int    // the pin's context window from the picker list (0 = unknown; sizes the meter before the first serve)
	mode            permissions.Mode
	modeMu          sync.RWMutex // guards mode: the TUI goroutine cycles it (Shift+Tab // /mode) while the engine reads it at the permission gate
	personality     string       // chosen voice (built-in key or custom text); travels as a fact, tone-only
	personalityRoll string       // the concrete voice "random" rolled for THIS session (set in SetPersonality)
	extraMile       bool         // "extra mile" mode: travels as a fact; the doctrine composer injects an above-and-beyond rule for planner+executor
	effortOverride  wire.Effort  // the session's thinking effort (/effort): medium unless the user picks another; every turn uses it
	out             io.Writer
	width           int // terminal width, for full-row diff backgrounds (0 → fallback)
	approve         func(context.Context, ApprovalRequest) ApprovalDecision
	ask             func(context.Context, AskRequest) AskResponse // HITL clarifying questions
	mu              sync.Mutex                                    // guards output + metric counters during concurrent tool execution, and planCtl.Task/LastPlan for the plan-gate snapshot (PlanGateSnapshot / pinPresentedPlan)
	browserRenderOK bool                                          // user consented to local browser rendering this session
	browserEnabled  bool                                          // --chrome: browser tools are advertised and a Chrome session is lazily launched
	browserSession  *browser.Session                              // the persistent Chrome instance (lazily created on first browser tool call) — guarded by browserMu
	browserMu       sync.Mutex                                    // guards browserSession init/teardown/access: read-only browser tools are parallel-safe, so concurrent goroutines reach browserOrInit
	noContext       bool                                          // cold mode: skip the ContextPack (for A/B evaluation)
	readOnly        bool                                          // explorer mode: no edit_file/bash (a "reader" sub-agent)
	chatReadOnly    bool                                          // ambient read-only for the main session — session-scoped only, never persisted; orthogonal to readOnly (one-shot sub-agent gate) and to plan mode
	toolPolicy      tools.Policy                                  // agent tool policy (toolsets allow/deny); zero = unrestricted
	browserHeadless bool                                          // gateway/service sessions run Chrome headless (no desktop)
	noApprover      bool                                          // detached job: no human can answer approval prompts
	denyCommands    []string                                      // capability ceiling: command patterns this run may never execute
	adminMode       bool                                          // admin session (`memcode admin`): admin tools only, settings doctrine
	adminExec       AdminExecutor                                 // cmd-injected admin operations (engine never imports the gateway layer)
	scope           string                                        // scout/explorer subsystem scope (tags gather telemetry)
	lastText        string                                        // most recent assistant text (for Answer)
	lastErr         error                                         // terminal error of the most recent turn (for one-shot exit codes)
	sessionID       string
	pinnedID        string                            // caller-chosen session id (SetSessionID): StartChat uses it verbatim instead of minting, for gateway conversation continuity
	headSHA         string                            // repo HEAD at session start — provenance stamp for signals emitted this session
	suspension      suspensionState                   // active usage-limit suspension (suspend.go)
	pendingResume   *suspendedMarker                  // usage-limit suspension inherited from a previous process
	turnFailed      atomic.Bool                       // this turn ended on an error (consumed or returned) → TxFailed
	resumeID        string                            // when set, the next StartChat re-enters this session with its saved transcript (see transcript.go)
	allowPending    string                            // permission-provenance note awaiting its surface's header (see allowNote/flushAllowNote)
	hookSet         *hooks.Set                        // user hooks (~/.memcode/hooks.json + project), lazily loaded; see hooks.go
	ckpt            *checkpoint.Log                   // per-session edit pre-images (rewind); recreated with the session id
	curCkpt         *checkpoint.Checkpoint            // the open checkpoint for the RUNNING turn (nil between turns)
	slog            atomic.Pointer[sessionlog.Writer] // append-only episodic log (.memcode/sessions/<id>/); a turn can still be running when the session ends
	releaseLive     func()                            // clears this session's live marker (sessionprune.MarkLive); nil when none
	bgJobs          *jobs.Registry                    // background jobs ($ … & / agent-started servers)
	mcp             *mcp.Manager                      // connected MCP servers + their tools (.mcp.json); nil when none configured
	lspMgr          *lsp.Manager                      // resident language servers (diagnostics + nav); lazily started, detect-and-connect
	lspOnce         sync.Once                         // guards lazy lspMgr creation
	mcpPending      []mcp.ScopedServer                // project-scoped servers awaiting approval (reviewed on the first interactive turn)
	mcpConfigs      map[string]mcp.ServerConfig       // connected servers' configs (invocation grants key to their hash)
	extraMCPServers map[string]mcp.ServerConfig       // set programmatically (e.g. existing-Chrome), merged in at connect time — see SetExtraMCPServers
	mcpInteractive  bool                              // this session can complete interactive flows (approval prompts, OAuth browser)
	mcpErrsShown    int                               // count of MCP connect errors already surfaced (so Add doesn't re-print)
	bgCtx           context.Context                   // LONG-LIVED ctx for jobs (session-scoped, NOT a turn ctx)
	bgCancel        context.CancelFunc                // ends the session scope: EndChat cancels so turn-boundary writes stop
	outcomeCancel   context.CancelFunc                // stops the async post-session learning loop (see EndChat)
	outcomeDone     chan struct{}                     // closed when that loop has fully exited — EndChat joins on it
	bgWork          sync.WaitGroup                    // turn-boundary background work (task-shape classification) — EndChat joins on it
	testEditIntent  bool                              // user explicitly asked to change tests/specs/behavior this turn
	lastUserText    string                            // the user's most recent request (ground truth for the authorization judge)
	auth            authLedger                        // explicit authorizations the user gave, for the authorization judge (authgrant.go)
	redactor        *secrets.Redactor
	sharedAudience  bool                   // the reply is read by a group (SetSharedAudience): publishing refused
	approvals       []permissions.Approval // remembered allow-rules
	observer        UIObserver             // optional front-end tap (TUI); may be nil
	toolNotify      func(label string)     // optional per-tool-call activity tap (job heartbeat); may be nil
	mood            *mood.Tracker          // running interaction-friction reading
	cadence         *mood.CadenceTracker   // message timing (burst / rapid-correction)
	room            room.State             // assessed interaction/room state (drives policy)
	todos           todos.List             // the agent's in-memory work tracker (scratchpad) — guarded by todosMu
	todosMu         sync.Mutex             // guards todos: DeferWhilePlanning mutates it from the TUI intake thread while the engine's runLoop/todoTool read + write it

	planCtl *plan.Controller // plan-mode state (active/revision/models/apply), owned by EnterPlan/ExitPlan (plan.go)

	metrics           metricsState // session accounting counters (tool calls, reads, edit/verify seqs) (metricsstate.go)
	served            servedState  // backend/routing telemetry of the last main call (servedstate.go)
	dispMu            sync.Mutex   // guards served + turnEffort: the TUI render goroutine reads them every frame while the engine writes them mid-turn (separate from mu so a render read never blocks on output I/O)
	turnEffort        wire.Effort  // thinking effort for THIS turn: the session's effort, or the model's own adjustment via the reasoning tool — read under dispMu
	inflightIn        int          // input tokens the provider has reported for the call in flight (0 between calls) — read under dispMu
	inflightOut       int          // output tokens the provider has reported for the call in flight; never estimated — read under dispMu
	reasoningTail     string       // the end of this turn's latest streamed reasoning summary, for the status line — read under dispMu
	reasoningNewCall  bool         // the next reasoning delta starts a new call's summary (replaces reasoningTail) — under dispMu
	lastStreamAt      time.Time    // when the in-flight model call started or last received a chunk (zero between calls) — under dispMu
	liveTools         atomic.Int64 // tool calls this session has run, readable by the render goroutine without s.mu
	latestText        atomic.Pointer[string]
	recentBreadcrumbs []string             // bounded read/search breadcrumbs on explorer sub-agents (under s.mu)
	subMu             sync.Mutex           // guards liveSubs
	liveSubs          map[*Session]liveSub // this session's sub-agents while they run, for the live status rows
	exploreMu         sync.Mutex
	explores          map[string]*exploreHandle
	exploreSeq        atomic.Int64
	exploreEpoch      atomic.Int64
	servingDefault    string               // the everyday serving model (gateway cheap lane) shown before any turn runs — read under dispMu
	turn              *turnState           // per-turn loop state, reset each runLoop (turnstate.go)
	skills            []skills.Skill       // discovered skill catalog (own + Claude Code plugins)
	approvedSkills    map[string]bool      // skills the user said "don't ask again" for (loaded from + persisted to .memcode/skill-approvals)
	approvedArtifacts bool                 // repo-scoped "don't ask again" for artifact publishing (.memcode/artifact-approvals)
	approvedWebsites  map[string]bool      // per-action "don't ask again" for Medium websites actions (.memcode/websites-approvals); Dangerous ones always ask
	nudgedSkills      map[string]bool      // skill triggers already nudged this session (nudge once, don't nag) — see skillNudge
	enabledCaps       map[string]bool      // deferred capability tools turned on this session (monotonic) — see capabilities.go
	siteBuilds        siteBuildWatches     // website builds this session queued and is watching — see sitebuilds.go
	devServers        map[string]devServer // local website dev servers this session started, by source dir — see websites_local.go
	site              *siteWork            // set on a website worker: the site it builds, its preview, the site tool — see sitework.go
	siteHomeAskedFor  string               // the request whose websites create already asked "where should this website live?" — see confirmMemcodeWebsite
	scripts           []scripts.Script     // saved reusable command sequences (.memcode/scripts) — see script.go, scripts_prompt.go
	nudgedScripts     map[string]bool      // script slugs already nudged this session (nudge once, don't nag) — see scriptNudge
	userMd            string               // user's MEMCODE.md instructions, loaded once per session, injected every turn
	memoryMd          string               // durable memory (global + project memory.md), loaded once per session, injected every turn
	supplemental      []ContextItem        // caller-supplied supplemental context (empty for the CLI/Desktop; set only by the agent runtime), injected every turn
	extraSkillRoots   []string             // caller-supplied extra skill roots (a gateway agent's skills dir); empty for the CLI/Desktop
	taskAttachments   []input.Attachment   // caller-resolved attachments for the next submitted turn (gateway channel media); consumed by Submit
	writes            writeGrants          // session-scoped allow_write grants (writegrant.go)
	credGrants        writeGrants          // session-scoped allow_credentials grants (credgrant.go)
	perms             permStats            // permission decisions this session (permdecision.go)
	// outsideRules are "don't ask again" approvals of OUTSIDE-sandbox runs.
	// Session-scoped by design: an outside run executes agent-reachable code
	// unconfined (a test suite compiles the repo; a script imports modules
	// the agent can edit), and no saved rule can pin all of that. Saved
	// permission-file rules never cover an outside run.
	outsideRules []permissions.Approval
	editsAllowed bool // user said "don't ask again for edits" this session (scoped: edits only, not commands; never catastrophic)

	lastCompactSummary string // most recent in-session compaction summary (the warm layer)

	// turn_intent judge state (turnintent.go): the in-flight judgment channel
	// (fired in scoreTurn, joined in runLoop), the judged tier verdict stamped
	// onto every request this turn, the judged thinking baseline the reasoning
	// tool's "auto" restores, the previous judgment (continuation inheritance),
	// and the one-shot plan-hint flag. Engine goroutine only.
	conversational bool // an interactive multi-turn session (StartChat), not a one-shot run
	// runtimeAuth supplies the machine's runtime authorizations for a task
	// trial run. Injected by the host so the engine never reads gateway config.
	runtimeAuth            func() runtimes.Authorizations
	lastCompactAfter       int // est tokens right after the last compaction pass — the back-off baseline
	lastCompactProjected   int // projected tokens right after the last compaction pass
	contextPolicy          ContextPolicy
	compactStrategy        CompactionStrategy // optional test/custom compaction strategy override
	compactMu              sync.Mutex         // serializes compaction passes against concurrent history mutation
	compactionStatus       CompactionStatus   // first-class compaction lifecycle state — read under dispMu
	compactionSeq          atomic.Int64       // incremented on each installed compaction
	turnRunning            atomic.Bool        // true while a foreground runLoop turn owns the conversation
	artifactInitSession    string             // sessionID whose on-disk artifact/report sequence numbers were indexed
	spilledArtifacts       []spilledArtifact  // persisted subagent reports & tool outputs for operational-state recovery
	steeredHistory         []string           // mid-turn user steering notes recorded this session
	queueSnapshot          func() []string    // optional scheduler queue reader for operational-state envelope
	monitorWake            chan struct{}      // non-blocking wake signal when a monitor emits events or terminates
	monitorRateGapOverride time.Duration      // test override for monitor wakeup rate interval
	allowPrivateWSForTest  bool               // test-only flag allowing loopback WebSocket monitors
	sleep                  *sleep.Controller  // shared session-level idle system sleep inhibitor
	activeTurnSleepCtx     atomic.Pointer[context.Context]

	// hotPaths is the cross-turn HOT working set: read_file paths the session
	// keeps re-reading (fed from each turn's gather counts in runLoop's defer,
	// decayed by half per turn, capped at hotPathsCap). The evictor pins a hot
	// path's latest read so it stops thrashing read→evict→re-read. Engine
	// goroutine only — same discipline as s.turn.
	hotPaths map[string]int

	// liveChat is the interactive session's ChatState, wired by StartChat so that a
	// mid-session model switch (SetPin/SetVendor) can strip provider-specific thinking
	// blocks from the live history. nil in headless Run()/Answer() — those build their own
	// ephemeral ChatState and never switch models mid-flight.
	liveChat *ChatState

	batchCkptMu            sync.Mutex
	transcriptMu           sync.Mutex
	batchCkpt              *applyBatchCheckpoint // active tool-batch dispatch checkpointing during apply
	relevantPaths          []string              // repo-relative paths touched by side-effecting tools in this apply
	detachedJobIDs         []string              // detached job IDs spawned during this session
	activeWakeupSuspension *suspendedMarker      // usage-limit marker retained across wakeup until durable progress
	recoveryBanner         string                // concise recovery notice from StartChat for front-ends
	stagedResumeID         string                // session ID staged by memcode{session:"resume <id>"} for turn-boundary handoff

	// steerDrain, when set, returns any mid-turn steer text the user submitted into the ACTIVE
	// transaction while this turn was running; runLoop folds it in at the safe boundary.
	// steerStage / steerDispatched / steerUnstage separate staging from actual provider dispatch.
	steerDrain       func() []string
	steerStage       func() []string
	steerDispatched  func()
	steerUnstage     func()
	pendingSteerSnap func() []string
	steerPeekMu      sync.Mutex
	preStagedSteers  []string
	recoveredSteers  []string

	// planDeferred holds messages the plan-intake classifier judged SEPARATE from the plan
	// being drafted (unrelated to planCtl.Task) — parked here instead of ever reaching the
	// scheduler while planning, so they can't corrupt the plan draft. Drained (FIFO) by
	// DrainPlanDeferred on ExitPlan (Execute or Cancel) and replayed through the scheduler.
	planDeferredMu sync.Mutex
	planDeferred   []separateAsk

	// bg holds finished background results (report-back agents, background shells) posted
	// while a turn runs; runLoop folds them in at the safe boundary. See bgevents.go.
	bg bgEvents

	// judges tracks side-channel classifier outcomes (ok/timeout/err per mode) — the
	// /doctor instrument for silent judge degradation. Own mutex inside; see judge.go.
	judges judgeStats
}

// SetSteerDrain wires the interactive steer source (the transaction scheduler). runLoop
// calls it between tool iterations to fold mid-turn `+steer` input into the active turn.
func (s *Session) SetSteerDrain(f func() []string) { s.steerDrain = f }

// SetSteerStage wires two-phase steering: stage moves buffered steers into request
// assembly, dispatched records actual provider dispatch, and unstage rolls back on
// pre-dispatch failure.
func (s *Session) SetSteerStage(stage func() []string, dispatched, unstage func()) {
	s.steerStage = stage
	s.steerDispatched = dispatched
	s.steerUnstage = unstage
}

// SetPendingSteersSnapshot wires a reader of buffered/staged steers not yet
// dispatched to a provider call so session checkpoints can persist them.
func (s *Session) SetPendingSteersSnapshot(f func() []string) { s.pendingSteerSnap = f }

// Result reports measurable outcomes of a session (used by the A/B harness).
type Result struct {
	SessionID    string   `json:"session_id"`
	Iterations   int      `json:"iterations"`
	ToolCalls    int      `json:"tool_calls"`
	WrongTurns   int      `json:"wrong_turns"` // failed tool calls
	FilesRead    int      `json:"files_read"`
	FilesChanged []string `json:"files_changed"`
	DiffLines    int      `json:"diff_lines"`
	InputTokens  int      `json:"input_tokens"`
	OutputTokens int      `json:"output_tokens"`
	Verified     bool     `json:"verified"` // a verification command passed
}

// New constructs a Session.
func New(st store.Store, runner *llm.Runner, root, model string, mode permissions.Mode, out io.Writer) *Session {
	s := &Session{
		store:       st,
		runner:      runner,
		prov:        runner.Provider(), // raw provider, for capability checks only
		purpose:     llm.MainLoop,      // top-level default; explore sub-agents override to llm.Explore
		root:        root,
		model:       model,
		scoutModel:  catalog.ModelLuna,
		policy:      &policy.Resolver{Session: policy.Set{}},
		mode:        mode,
		out:         out,
		approve:     stdinApprover(out),
		ask:         stdinAsker(out),
		redactor:    secrets.NewFromEnv(),
		mood:        mood.NewTracker(),
		cadence:     mood.NewCadenceTracker(),
		bgJobs:      jobs.New(),
		monitorWake: make(chan struct{}, 1),
		sleep:       newDefaultSleepController(),
		bgCtx:       context.Background(), // replaced with the session ctx in StartChat/Run
		turn:        newTurnState(),       // non-nil default; runLoop replaces it each turn
		planCtl:     &plan.Controller{},
		// Medium is memcode's default effort: the vendor default for Opus 5.5,
		// Haiku 5.5, Gemini 4 Carbon and GPT-6, and quick enough to stay
		// interactive. The user changes it with /effort; it is never auto-picked.
		effortOverride: wire.EffortMedium,
	}
	s.bgJobs.SetMonitorHook(s.beginMonitorSleepLease)
	// Record transient transport retries in the event log rather than printing to
	// scrollback: background classifiers and silent retries would otherwise spam
	// the transcript with raw HTTP errors even when the retry succeeds. Real
	// failures still surface if all retries are exhausted.
	provider.SetRetryNotify(s.prov, func(attempt int, err error, delay time.Duration) {
		s.emit(s.bgCtx, events.KindNote, map[string]any{
			"note":    "transient_gateway_retry",
			"attempt": attempt,
			"max":     maxRetriesClientVisible,
			"delay":   delay.Round(time.Second).String(),
			"error":   err.Error(),
		})
	})
	// Same-model retries after the transport's own are spent: record as a
	// structured diagnostic event rather than polluting user scrollback. If all
	// retries are exhausted, the terminal error still surfaces on the turn.
	if runner != nil {
		runner.SetRetryNotify(func(attempt int, err error, delay time.Duration) {
			s.emit(s.bgCtx, events.KindNote, map[string]any{
				"note":    "same_model_retry",
				"model":   strings.ToLower(provider.DisplayName(s.pin)),
				"attempt": attempt,
				"max":     2,
				"delay":   delay.Round(time.Second).String(),
				"error":   err.Error(),
			})
		})
	}
	return s
}

// Connected reports whether the session's provider has a usable backend —
// hosted gateway credentials OR a configured custom endpoint (the Phase C
// widening; the seam is provider.Connector). Providers without the Connector
// capability (test fakes, futures) count as connected — the mandatory-login
// gate only applies to the real lazy client.
func (s *Session) Connected() bool {
	if c, ok := s.prov.(provider.Connector); ok {
		return c.Connected()
	}
	return true
}

// SignedIn reports whether the session is signed in to memcode itself (the
// hosted gateway), as opposed to Connected, which is also true on an attached
// subscription or a custom endpoint. Providers without the seam (test
// fakes) answer like Connected.
func (s *Session) SignedIn() bool {
	if c, ok := s.prov.(interface{ SignedIn() bool }); ok {
		return c.SignedIn()
	}
	return s.Connected()
}

// Endpoint reports the ACTIVE custom endpoint when the session runs against an
// arbitrary OpenAI-compat backend instead of the memcode gateway (one-wire
// Phase C). ok=false on the hosted gateway, signed out, and providers without
// the Endpointer capability (test fakes). The TUI keys the /model picker, cost
// display, and login-card copy on this; the runtime keys tool gating on it.
// Sources reports the attached credential sources (subscriptions + exported
// keys), empty off the SourceLister seam (exclusive endpoint mode, test fakes).
func (s *Session) Sources() []provider.SourceInfo {
	if lz, ok := s.prov.(provider.SourceLister); ok {
		return lz.Sources()
	}
	return nil
}

func (s *Session) Endpoint() (provider.Endpoint, bool) {
	if e, ok := s.prov.(provider.Endpointer); ok {
		return e.Endpoint()
	}
	return provider.Endpoint{}, false
}

// endpointMode reports the session serves from a custom endpoint — the
// capability-gating signal (no memcode side channels, no server-side search).
func (s *Session) endpointMode() bool {
	_, ok := s.Endpoint()
	return ok
}

// SetCredentials swaps fresh gateway credentials into the provider (the
// /login success path — no restart). No-op without the Connector capability.
func (s *Session) SetCredentials(url, token string) {
	if c, ok := s.prov.(provider.Connector); ok {
		c.SetCredentials(url, token)
	}
	s.InvalidateModels() // fresh org context → fresh control-plane snapshot
}

// InvalidateModels drops the Runner's control-plane snapshot (roles, byok
// coverage, credits state) so the next model call refetches — the hook for
// /login, /apikeys mutations, and anything else that changes selection inputs.
func (s *Session) InvalidateModels() {
	if s.runner != nil {
		s.runner.InvalidateModels()
	}
}

// ClearCredentials disconnects the provider (the /logout path).
func (s *Session) ClearCredentials() {
	if c, ok := s.prov.(interface{ ClearCredentials() }); ok {
		c.ClearCredentials()
	}
	s.InvalidateModels()
}

// AddRedactSecrets registers additional secret values with the session's
// redactor (e.g. the token /login just received) so they never reach
// transcripts, traces, or tool output.
func (s *Session) AddRedactSecrets(values ...string) { s.redactor.Add(values...) }

// SetNoContext puts the session in cold mode (no ContextPack) — for A/B eval.
func (s *Session) SetNoContext(v bool) { s.noContext = v }

// SetBrowserEnabled enables the browser tools (--chrome). When enabled, the
// browser toolset is advertised to the model and a persistent Chrome session is
// lazily launched on the first browser tool call — headed (a visible window,
// ephemeral profile) for interactive sessions, headless for gateway children
// (SetBrowserHeadless). The Chrome process is torn down on CloseBrowser
// (called at session end).
// SetAdmin switches this session into admin mode: the settings assistant for
// the gateway and agents. Admin tools only, no shell, no editor.
func (s *Session) SetAdmin(exec AdminExecutor) {
	s.adminMode = true
	s.adminExec = exec
}

// Restricted reports whether the session is a restricted management console
// (admin): a limited slash whitelist, no repo/coding tools.
func (s *Session) Restricted() bool { return s.adminMode }

// Admin reports whether this is an admin session (the TUI swaps its slash set).
func (s *Session) Admin() bool { return s.adminMode }

func (s *Session) SetBrowserEnabled(enabled bool) {
	s.browserEnabled = enabled
}

// SetExtraMCPServers adds server configs that were NOT discovered from
// .mcp.json (project/user/local config) — currently used for one thing:
// handing this run its own chrome-devtools-mcp connection to the user's
// existing Chrome, after the caller has already acquired a broker lease. The
// caller is responsible for that lease; this only wires the resulting MCP
// server into the session like any other.
func (s *Session) SetExtraMCPServers(servers map[string]mcp.ServerConfig) {
	s.extraMCPServers = servers
}

// BrowserEnabled reports whether --chrome is active (browser tools are advertised
// and a Chrome session may be launched). Used by the TUI's /dispatch to forward
// the capability to spawned sub-agents.
func (s *Session) BrowserEnabled() bool {
	return s.browserEnabled
}

// CloseBrowser tears down the Chrome process if one was launched. Safe to call
// when no browser session exists (nil-safe). Called at session end.
func (s *Session) CloseBrowser() {
	s.browserMu.Lock()
	defer s.browserMu.Unlock()
	if s.browserSession != nil {
		s.browserSession.Close()
		s.browserSession = nil
	}
}

// SetWidth records the terminal width so rendered diffs can fill the full row
// with a background. The TUI calls this on resize.
func (s *Session) SetWidth(w int) { s.width = w }

// diffWidth is the terminal width the diff renderer lays out within. diffRow leaves a
// black margin on BOTH sides (diffMargin), so the colored band is printed at
// width-diffMargin cells and never reaches the right-edge wrap boundary — no need to
// shave a column here. Falls back to a sane default before the first WindowSizeMsg.
func (s *Session) diffWidth() int {
	if s.width <= 8 {
		return 95
	}
	return s.width - 1 // width-1: keep styled diff rows under the scrollback wrap limit so they
	// aren't re-split (and never sit on the terminal's exact-width auto-wrap boundary).
}

// setSessionID assigns this Session's id AND ties the metered Runner to it, so
// every model call carries the session on the wire (the compat `user` field) for
// serving affinity + telemetry. Use this everywhere instead of writing
// s.sessionID directly.
// SetSessionID pins the session id used by the next StartChat, so a caller can
// control continuity itself: the gateway derives a stable id per conversation and
// pins it, and StartChat then does resume-or-create under that id instead of
// minting a fresh one. (Distinct from a leftover sessionID between two chats on
// one Session, which must still mint a new id.)
func (s *Session) SetSessionID(id string) { s.pinnedID = id }

// SetContext supplies caller-provided supplemental context for the run (agent
// runtime, API, CI). Injected every turn after project/user context, in the
// engine's fixed Kind order. The CLI and Desktop never call this, so their
// context is unchanged. Supplemental context is input for this run only — it does
// not write project memory.
func (s *Session) SetContext(items []ContextItem) { s.supplemental = items }

// SetSharedAudience marks a run whose answer is read by a group (a gateway
// job from a group chat): people the workspace's allow-list never authorized.
// Publishing anything (artifacts, websites, share links) is refused outright,
// whatever the mode or a remembered approval, and the agent is told who reads
// its reply.
func (s *Session) SetSharedAudience(on bool) {
	s.sharedAudience = on
	if on {
		s.supplemental = append(s.supplemental, ContextItem{Kind: KindInstruction, Source: "gateway",
			Content: "Your reply is posted to a group chat that can include people who are not authorized for this workspace. " +
				"Answer with conclusions and short excerpts only as needed; never paste file contents, configuration, logs, credentials or personal data into the reply."})
	}
}

// sharedAudienceRefusal is the tool error for a publish attempted from a group.
func sharedAudienceRefusal(what string) string {
	return what + " is not available from a group chat: the result would be visible to people outside this workspace. Ask from a direct message or the CLI."
}

// SetSkillRoots supplies caller-provided EXTRA skill discovery roots (e.g. a
// gateway agent's own skills dir). They rank between repo-local and
// user-global skills, so an agent can carry capabilities without editing the
// project or the user's global skill set. Empty for the CLI and Desktop.
func (s *Session) SetSkillRoots(roots []string) { s.extraSkillRoots = roots }

// SetTaskAttachments supplies caller-resolved attachments for the NEXT
// submitted turn (a gateway job carrying channel media — a photo texted to the
// bot, a PDF emailed to it). They merge into that turn's bundle and ride the
// normal attachment path (caps, downscaling, wire blocks), then clear.
func (s *Session) SetTaskAttachments(atts []input.Attachment) { s.taskAttachments = atts }

func (s *Session) setSessionID(id string) {
	if id != s.sessionID {
		s.auth.reset() // a new session starts with no authorization
	}
	s.sessionID = id
	s.ckpt = checkpoint.New(s.root, id) // rewind points live per session id
	if s.runner != nil {
		s.runner.SetSession(id)
		s.usageBase = s.runner.OwnLedger().Snapshot()
		s.installUsageLog()
	}
}

// SetPurpose sets the ledger purpose of this session's own model calls (the
// explore fan-out marks its scouts llm.Explore).
func (s *Session) SetPurpose(p llm.Purpose) { s.purpose = p }

// Run executes a task end-to-end and returns its metrics.
func (s *Session) Run(ctx context.Context, task string) (Result, error) {
	ctx, endSleep := s.BeginSleepWork(ctx, "run")
	defer endSleep()
	s.setSessionID(newSessionID())
	s.curCkpt = s.ckpt.Begin(task)                 // rewind point for the one-shot's edits
	s.bgCtx = ctx                                  // long-lived: background jobs survive the agent's turns
	s.testEditIntent = userIntendsTestChange(task) // did the task authorize changing tests/specs?
	s.lastUserText = task                          // ground truth for the authorization judge
	s.auth.beginTurn(task)
	defer s.KillAllJobs() // a one-shot headless run must not leave a server orphaned
	s.approvals = s.loadApprovals(ctx)

	// Clean baseline: record HEAD and the already-dirty files so we can attribute
	// only the agent's own changes (not the pre-existing working tree).
	headSHA := gitHead(ctx, s.root)
	dirtyBefore := changedFiles(ctx, s.root)
	beforeHashes := s.hashSet(dirtyBefore) // to detect further edits to pre-dirty files
	started := map[string]any{
		"task": task, "mode": string(s.mode), "model": s.model,
		"head_sha": headSHA, "dirty_before": dirtyBefore}
	if s.parentSessionID != "" {
		started["parent_session_id"] = s.parentSessionID
	}
	s.emit(ctx, events.KindAgentSessionStarted, started)
	s.startSessionLog(headSHA) // open the append-only episodic log
	s.logUser(input.Bundle{Text: task})
	defer s.endSessionLog()

	// Orient. Normal mode embeds the (redacted) ContextPack in the system prompt;
	// cold mode (A/B eval) omits it.
	var sys promptSpec
	if s.noContext {
		s.printf("● cold mode: no context pack\n")
		sys = s.coldSpec()
	} else {
		pack, err := assemble.Context(ctx, s.store, s.root, task)
		if err != nil {
			return Result{}, err
		}
		packJSON, _ := json.MarshalIndent(pack, "", "  ")
		sys = s.execSpec(s.redactor.Redact(string(packJSON)))
	}
	s.skills = skills.DiscoverIn(s.root, s.extraSkillRoots) // recruitable skills for this headless run too
	s.approvedSkills = loadApprovedSkills(s.root)           // honor remembered "don't ask again" skill approvals
	s.approvedArtifacts = loadArtifactApproval(s.root)      // ditto for artifact publishing
	s.approvedWebsites = loadWebsitesApproval(s.root)       // ditto for websites mutating actions
	s.nudgedSkills = map[string]bool{}                      // per-session: a matched skill is nudged once
	if list, err := scripts.List(s.root); err == nil {
		s.scripts = list // saved reusable command sequences for this headless run too
	}
	s.nudgedScripts = map[string]bool{} // per-session: a matched script is nudged once
	s.connectMCP(ctx, false)            // connect .mcp.json servers (headless: no prompts/OAuth)
	defer s.closeMCP()
	// Point at the skill dirs (don't dump blurbs) — the model greps/reads on demand and
	// recruits any discovered skill by name via the skill tool.
	if idx := s.capabilitiesIndex(); idx != "" { // deferred tools: one line each, turned on when needed
		sys = sys.withSession(idx)
	}
	s.prefetchCapabilities(task) // the task names a deferred capability → its tool is on from the first call
	if ptr := skillsPointer(skills.RootsIn(s.root, s.extraSkillRoots)); ptr != "" {
		sys = sys.withSession(ptr)
	}
	if ptr := scriptsPointer(s.scripts); ptr != "" {
		sys = sys.withSession(ptr)
	}
	if kp := knowledgePointer(s.root); kp != "" { // name the built-in knowledge packs (lead with detected stacks)
		sys = sys.withSession(kp)
	}
	if s.userMd = s.userInstructions(ctx); s.userMd != "" { // MEMCODE.md / CLAUDE.md standing instructions
		sys = sys.withSession(s.userMd)
	}
	if s.memoryMd = s.userMemory(ctx); s.memoryMd != "" { // durable memory (global + project), facts not rules
		sys = sys.withSession(s.memoryMd)
	}
	if blk := supplementalBlock(s.supplemental); blk != "" { // caller-supplied context (agent runtime); empty for CLI
		sys = sys.withSession(blk)
	}
	if nudge := s.skillNudge(task); nudge != "" { // the task names an installed skill → point right at it
		sys = sys.withExtra(nudge)
	}
	if nudge := s.scriptNudge(task); nudge != "" { // the task names a saved script → point right at it
		sys = sys.withExtra(nudge)
	}

	messages := []wire.Message{{
		Role:   "user",
		Blocks: []wire.Block{{Type: "text", Text: task}},
	}}

	// The session's effort serves the whole task; nothing re-judges it.
	s.setTurnEffort(s.effortOverride)
	iterations, completed, err := s.runLoop(ctx, sys, &messages)
	if err != nil {
		return Result{}, err
	}

	// Attribute the agent's changes: newly-dirty files plus pre-dirty files whose
	// content the agent changed further.
	changed := newlyChanged(dirtyBefore, changedFiles(ctx, s.root))
	for p, h0 := range beforeHashes {
		if h1, ok := edit.Hash(s.root, p); ok && h1 != h0 {
			changed = append(changed, p) // disjoint from newlyChanged (p was already dirty)
		}
	}

	// Verified only counts if a verification PASSED after the last edit.
	verified := s.metrics.lastVerifyOKSeq > s.metrics.lastEditSeq

	diffStat := gitDiffStat(ctx, s.root, changed)
	usage := s.runner.Ledger().Total()
	s.emitSessionFinished(ctx, map[string]any{
		"iterations":             iterations,
		"head_sha":               headSHA,
		"files_changed_by_agent": changed,
		"diff_summary":           diffStat,
		"verified":               verified,
		"hit_limit":              !completed,
	})

	// Only surface an outcome line when there's something to say: files changed
	// (with the list) or the verification guardrail tripped. A clean no-op run
	// prints nothing — the agent's own reply is the whole output.
	if len(changed) > 0 {
		s.printf("\n  agent changed %d file(s): %s\n", len(changed), strings.Join(changed, ", "))
	}
	// Guardrail: a change must be verified AFTER the last edit, not merely sometime.
	if s.metrics.didEdit && !verified {
		s.printf("  ⚠ files changed but not verified after the last edit\n")
	}

	return Result{
		SessionID:    s.sessionID,
		Iterations:   iterations,
		ToolCalls:    s.metrics.toolCalls,
		WrongTurns:   s.metrics.toolErrors,
		FilesRead:    s.metrics.filesRead,
		FilesChanged: changed,
		DiffLines:    gitDiffLines(ctx, s.root, changed),
		InputTokens:  usage.In,
		OutputTokens: usage.Out,
		Verified:     verified,
	}, nil
}

// gate applies the permission policy for a non-command action (e.g. an edit).
// It returns whether to proceed and, when denied, a reason to feed back to the
// model so it can adjust rather than just seeing "denied".
func (s *Session) gate(ctx context.Context, risk permissions.Risk, catastrophic bool, req ApprovalRequest) (bool, string) {
	// Session-scoped "don't ask again for edits" grant (the card's Remember on an
	// edit). Scoped to EDITS — commands stay gated by mode — and never covers a
	// catastrophic edit (e.g. self-heal weakening a test); that floor is deterministic.
	if s.editsAllowed && !catastrophic {
		return true, ""
	}
	switch permissions.Decide(s.effectiveMode(), risk, catastrophic) {
	case permissions.Allow:
		return true, ""
	case permissions.NeedPrompt:
		d := s.askApproval(ctx, req)
		if !d.Allow {
			return false, orEmpty(d.Reason, "denied by user")
		}
		// Remember on an edit = "stop asking for edits this session" (NOT a global
		// allow-all, NOT a command rule). Never persisted for catastrophic edits.
		if d.Remember && !catastrophic {
			s.editsAllowed = true
			s.printf("  ✓ won't ask again for edits this session\n")
		}
		return true, ""
	default:
		return false, "blocked by permission policy"
	}
}

// askApproval runs the approver and applies the shared bookkeeping: an interrupt
// stops the turn; any non-allow is recorded as a trust signal.
func (s *Session) askApproval(ctx context.Context, req ApprovalRequest) ApprovalDecision {
	d := s.callApprove(ctx, req)
	s.logApproval(req, d) // crisp "what did the user approve/deny" trail
	if d.Interrupt {
		s.turn.interrupted = true
		s.credGrants.clear()
		s.auth.revokeAll("cancelled: the user stopped the task", time.Now())
		s.CancelActiveExplores()
		s.emit(ctx, events.KindInputInterrupted, map[string]any{"during": req.Label})
	}
	if d.Redirect {
		// Deny this action and skip its siblings this batch, but let the turn
		// CONTINUE: the denial (carrying the user's typed feedback as Reason) goes
		// back to the model, which reads it and responds — instead of the turn
		// silently terminating with the feedback unread.
		s.turn.redirected = true
	}
	if !d.Allow {
		s.noteDenied(ctx, req.Title)
	}
	return d
}

// effectiveMode returns the permission mode that gates writes. The room/friction
// signal is ADVISORY ONLY — it drives narration, pacing, and model routing (see
// route.go frictionEscalates: friction → escalate to a stronger model, i.e. "think
// harder"), but it must NEVER tighten an explicit auto/allow-all into ask. allow-all
// is the user's explicit "stop asking" directive; a mood heuristic flipping it back to
// ask is the "eggshells" failure mode (scared to act right when the user wants decisive
// action). The real floors are deterministic and enforced independently: the
// catastrophic flag passed to permissions.Decide, and the authorization judge in
// gateCommand (which already excludes allow-all). Receiving feedback is a cue to act
// decisively on it — not to freeze.
func (s *Session) effectiveMode() permissions.Mode {
	// Plan mode is a read-only inspect shell: auto-run only Safe commands; anything
	// that may mutate must be approved — even under auto/allow-all.
	if s.planCtl.Planning() || s.chatReadOnly {
		return permissions.ModeAsk
	}
	s.modeMu.RLock()
	defer s.modeMu.RUnlock()
	return s.mode
}

// noteDenied records a declined action as a trust signal and nudges friction up.
func (s *Session) noteDenied(ctx context.Context, action string) {
	s.emit(ctx, events.KindActionDenied, map[string]any{"action": action})
	if s.mood != nil {
		s.mood.Bump(0.2, "approval-denied")
	}
}

// Room returns the current assessed room state (for the TUI badge / tests).
func (s *Session) Room() room.State { return s.room }

// LastText returns the most recent assistant message — e.g. the just-proposed plan —
// so the front-end can hand it to the (stateless) advisor for review. The advisor has
// no session access, so without this the plan would never reach it.
func (s *Session) LastText() string { return s.lastText }

// TurnText is what the model said during the CURRENT turn, and whether it said
// anything at all.
//
// Distinct from LastText, which is the newest non-empty reply anywhere in the
// session. A turn that spent every iteration on tool calls answered nothing,
// and reporting the previous turn's words as this turn's result is how a
// consumer ends up acting on a stale answer. spoke=false says "no answer" out
// loud so the caller can treat it as the incomplete run it is.
func (s *Session) TurnText() (text string, spoke bool) {
	if s.turn == nil {
		return "", false
	}
	return s.turn.assistantText, s.turn.spoke
}

// LastError returns the terminal error of the most recent turn (nil on success). Meaningful
// on the synchronous one-shot path (agent -c / resumed one-shot), where a non-nil result must
// surface as a non-zero exit code for scripting/CI.
func (s *Session) LastError() error { return s.lastErr }

// rootIsGit reports whether the session root is a git repo (a .git dir or, for worktrees, a .git
// file). The recoverability downgrade gates on this: without git there's no restore net, so a
// destructive op isn't actually recoverable. Cheap stat; only hit when a destructive command gates.
func (s *Session) rootIsGit() bool {
	_, err := os.Stat(filepath.Join(s.root, ".git"))
	return err == nil
}

// lsp returns the session's resident Language Server manager, created on first use
// (detect-and-connect: individual servers start lazily and only when their binary is on
// PATH). Read-only sub-agents share the parent's manager via the fork path; a bare
// Session with no root still gets a manager that simply reports every language
// unsupported.
func (s *Session) lsp() *lsp.Manager {
	s.lspOnce.Do(func() { s.lspMgr = lsp.NewManager(s.root) })
	return s.lspMgr
}

// allowNote records permission PROVENANCE: why a command ran without a prompt
// (remembered rule, mode classifier, explicit authorization). It is PENDING
// until the surface prints its own header (the ⏺ Bash marker, the $ echo) and
// flushes — so the note attaches to the block it explains instead of floating
// above the previous one.
func (s *Session) allowNote(reason string) { s.allowPending = reason }

// flushAllowNote prints the pending provenance note as a muted ⎿ sub-line.
func (s *Session) flushAllowNote() {
	if s.allowPending == "" {
		return
	}
	s.printf("%s\n", metaStyle.Render("  ⎿ "+s.allowPending))
	s.allowPending = ""
}

// gateCommand applies the policy to a shell command, honoring remembered
// approvals before falling back to the mode/prompt. It returns whether to run,
// the command to actually run (the user may substitute a safer one), and a deny
// reason for the model when refused.
func (s *Session) gateCommand(ctx context.Context, risk permissions.Risk, catastrophic bool, command, cwd string) (bool, string, string) {
	d := decisionFrom(ctx) // a caller that wants the layer (gateShellRun) supplies it
	if d == nil {
		d = &permDecision{}
	}
	d.Risk, d.Catastrophic, d.Head = risk.String(), catastrophic, permissions.RiskHead(command)
	d.Outside, d.Contained = outsideSandboxFrom(ctx), containedFrom(ctx)
	for _, c := range permissions.Analyze(command).Caps {
		d.Caps = append(d.Caps, string(c))
	}
	ok, run, reason := s.gateCommandInner(withDecision(ctx, d), risk, catastrophic, command, cwd)
	d.Allowed = ok
	s.recordDecision(ctx, d)
	return ok, run, reason
}

func (s *Session) gateCommandInner(ctx context.Context, risk permissions.Risk, catastrophic bool, command, cwd string) (bool, string, string) {
	pd := decisionFrom(ctx)
	// CAPABILITY CEILING, checked before anything that could loosen it — before
	// remembered approvals, before the recoverability downgrade, before the
	// authorization judge. A denied command is not a risk judgement to be argued
	// with; it is a power this run does not have. Nothing below may reverse it.
	if matched, denied := permissions.DeniedBy(command, s.denyCommands); denied {
		pd.Layer, pd.Rule = "deny", matched
		return false, command, "this run's capabilities do not include: " + matched
	}
	mr := s.matchRules(ctx, command, cwd, catastrophic)
	if mr.OK {
		// Permission provenance, TERSE: one word of trust signal, not a policy essay.
		s.allowNote("pre-approved")
		pd.Layer, pd.Rule = "rule", mr.Rule.Pattern
		return true, command, ""
	}
	pd.NoRule = orEmpty(mr.Reason, "no rule covers "+orEmpty(mr.Head, "the command"))
	// RECOVERABILITY downgrade: a destructive op whose blast radius is confined to THIS git repo is
	// recoverable (git restores it), so gate it like the edit tool — Medium — not as an always-confirm
	// catastrophe. This fixes the inconsistency the user hit: edit_file deletes/overwrites a file at
	// Medium (auto-runs in auto), but `rm <the same file>` was catastrophic — which always prompts in
	// EVERY mode, so a routine in-repo cleanup nagged endlessly.
	// Only when root is actually a git repo (else there's no recovery net); out-of-repo / remote /
	// disk-level ops keep their floor (RecoverableInRepo is conservative).
	if (catastrophic || risk > permissions.Medium) && s.rootIsGit() && permissions.RecoverableInRepo(command, cwd, s.root) {
		risk, catastrophic = permissions.Medium, false
		if s.effectiveMode() != permissions.ModeAsk {
			// auto / allow-all / plan-apply: runs unprompted, like an edit
			s.allowNote("auto-allowed")
			pd.Layer = "recoverable"
			return true, command, ""
		}
		// ask mode still prompts (ask prompts for any write) — but it's Medium now, so the
		// card's "don't ask again" saves an untrusted (ordinary) rule.
	}
	// CONTAINED = ALLOWED (Auto). A command that will run under working OS
	// containment, isn't catastrophic, and whose every effect is local
	// execution can't reach past the workspace, tmp and caches — the sandbox
	// already answers the question the judge would be asked, so neither the
	// judge nor the user is. External effects (push, deploy, cloud, a POST,
	// a daemon, privileges) aren't contained by a filesystem sandbox and keep
	// going to the judge or the user below.
	if s.effectiveMode() == permissions.ModeAuto && !catastrophic && containedFrom(ctx) && !outsideSandboxFrom(ctx) {
		if v := permissions.Analyze(command); v.LocalOnly() && !v.Catastrophic {
			if risk >= permissions.Medium {
				s.allowNote("sandboxed")
			}
			pd.Layer = "sandboxed"
			return true, command, ""
		}
	}
	base := permissions.Decide(s.effectiveMode(), risk, catastrophic)
	// An EXTERNAL effect (a push, a deploy, a cloud write, sudo) is never
	// routine local work, whatever its risk class: Auto sends it to the judge
	// even when the classifier calls it Medium (a plain `git push`).
	if s.effectiveMode() == permissions.ModeAuto && base == permissions.Allow && risk >= permissions.Medium {
		if ext := permissions.Analyze(command).External(); len(ext) > 0 {
			base = permissions.NeedPrompt
		}
	}
	allowReason := ""
	if base == permissions.Allow && risk >= permissions.Medium {
		allowReason = "auto-allowed" // would have prompted in ask mode
	}
	// Plan APPLY consults the judge too: the approved plan is a standing grant
	// (authLedger.recordPlan), so what it covers runs without a prompt.
	interactive := !s.readOnly && !s.planCtl.Planning()
	// AUTO MODE never asks for routine work (the Claude Code auto-mode contract).
	// Anything below Dangerous already ran above. A non-catastrophic Dangerous command
	// (a deploy, a POST, `gh pr merge`, `docker run`) goes to the classifier INSTEAD of
	// the user: it runs if the user's request covers it, and is BLOCKED otherwise —
	// the agent gets the reason and takes a different approach, nobody is interrupted.
	// Only catastrophic commands (force push, rm outside the repo, dropping a DB,
	// publishing a site) and an unavailable classifier fall through to a prompt.
	if s.effectiveMode() == permissions.ModeAuto && base == permissions.NeedPrompt && !catastrophic && interactive {
		switch d, why := s.authorizeCommand(ctx, command, s.auth.request(s.lastUserText), cwd); d {
		case "allow":
			s.allowNote("auto-reviewed")
			pd.Layer = "judge"
			return true, command, ""
		case "ask", "block":
			pd.Layer = "judge"
			return false, "", "auto mode blocked this (" + orEmpty(why, "it goes beyond what the user asked for") +
				"). Don't retry it as-is: take a different approach, or tell the user it needs their explicit go-ahead."
		}
		// "" = no classifier verdict: fall back to asking, never run unreviewed.
	}
	// ASK MODE: the authorization judge can only REMOVE a prompt the mode already
	// raises (explicit authorization → allow) or harden it (block). It never adds one.
	if s.effectiveMode() == permissions.ModeAsk && base == permissions.NeedPrompt && !catastrophic &&
		risk >= permissions.Medium && interactive {
		switch d, why := s.authorizeCommand(ctx, command, s.auth.request(s.lastUserText), cwd); d {
		case "block":
			pd.Layer = "judge"
			return false, "", "not authorized: " + orEmpty(why, "the user did not authorize this action")
		case "ask":
			base = permissions.NeedPrompt
		case "allow":
			base = permissions.Allow
			allowReason = "auto-allowed"
		}
	}
	switch base {
	case permissions.Allow:
		// Safe reads run silently (attribution on every ls would be spam); anything
		// that would have prompted in ask mode names the gate that let it through.
		if allowReason != "" {
			s.allowNote(allowReason)
		}
		if pd.Layer == "" {
			pd.Layer = "mode"
			if pd.Judge {
				pd.Layer = "judge"
			}
		}
		return true, command, ""
	case permissions.NeedPrompt:
		label := ""
		if outsideSandboxFrom(ctx) {
			if rules, subjects := permissions.RulesFor(command, s.outsideRules, s.matchOptions(ctx, cwd)); len(rules) > 0 {
				label = outsideLabel(rules, subjects)
			}
		} else if rules, subjects := permissions.RulesFor(command, s.approvals, s.matchOptions(ctx, cwd)); len(rules) > 0 {
			label = rememberLabels(rules, subjects)
		}
		d := s.askApproval(ctx, ApprovalRequest{
			Title: command, Label: "Bash command", Detail: cwd,
			Command: command, Cwd: cwd, Editable: true, Risk: risk.String(),
			Reason:        s.promptReason(ctx, command, catastrophic, mr),
			RememberLabel: label,
		})
		pd.Layer = "prompt"
		if !d.Allow {
			return false, "", orEmpty(d.Reason, "denied by user")
		}
		// Honor the user's "don't ask again" UNCONDITIONALLY — the card offered it,
		// the user chose it. It used to be silently dropped for catastrophic
		// commands (the card promised "won't ask again for rm", saved nothing, and
		// re-prompted the very next rm). A rule born from a catastrophic prompt is
		// saved trusted so Match honors it for catastrophic commands too.
		if d.Remember {
			s.rememberApproval(ctx, command, cwd, catastrophic)
		}
		run := command
		if c := strings.TrimSpace(d.Command); c != "" && c != command {
			run = c
			s.printf("  ✎ running your command instead: %s\n", run)
		}
		return true, run, ""
	default:
		pd.Layer = "mode"
		return false, "", "blocked by permission policy"
	}
}

// rememberApproval appends a "don't ask again" rule to the editable
// permissions file, reloads the rules, and re-matches the command that was
// just approved — the confirmation is printed only when the saved rule really
// covers it (a rule that can't match the command it came from is the "it
// keeps asking" bug). The rule is keyed on the canonical executable of the
// part that drove the prompt (permissions.RuleFor); an outside-sandbox
// approval of a file the agent can rewrite is bound to its digest. trusted
// mirrors the prompt: a rule remembered FROM a catastrophic prompt is saved
// trusted, so it covers its own kind; one from an ordinary prompt can't
// approve a future catastrophic compound.
func (s *Session) rememberApproval(ctx context.Context, command, cwd string, trusted bool) {
	opt := s.matchOptions(ctx, cwd)
	if opt.Outside {
		rules, subjects := permissions.RulesFor(command, s.outsideRules, opt)
		for _, rule := range rules {
			rule.Trusted = rule.Trusted || (trusted && len(rules) == 1)
			s.outsideRules = append(s.outsideRules, rule)
		}
		if r := s.matchRules(ctx, command, cwd, trusted); !r.OK {
			s.printf("  ⚠ couldn't derive a rule that covers this command — you'll be asked again\n")
			return
		}
		if len(rules) > 0 {
			s.printf("  ✓ won't ask again for %s\n", outsideLabel(rules, subjects))
		}
		return
	}
	rules, subjects := permissions.RulesFor(command, s.approvals, opt)
	for _, rule := range rules {
		rule.Trusted = rule.Trusted || (trusted && len(rules) == 1)
		if err := permissions.AppendRule(s.root, rule); err != nil {
			s.printf("  ⚠ couldn't save approval: %v — you'll be asked again\n", err)
			return
		}
	}
	s.approvals = s.loadApprovals(ctx)
	if r := s.matchRules(ctx, command, cwd, trusted); !r.OK {
		why := "it doesn't cover `" + orEmpty(r.Head, command) + "`"
		if r.Reason != "" {
			why = r.Reason
		}
		s.printf("  ⚠ saved, but the rules don't match this command (%s) — you'll be asked again\n", why)
		return
	}
	if len(rules) == 0 {
		return // already covered
	}
	s.printf("  ✓ won't ask again for %s\n", rememberLabels(rules, subjects))
}

// outsideLabel is the remember label for an outside-sandbox approval.
func outsideLabel(rules []permissions.Approval, subjects []string) string {
	q := make([]string, len(subjects))
	for i, sub := range subjects {
		q[i] = "`" + sub + "`"
	}
	l := strings.Join(q, ", ") + " outside the sandbox (this session only"
	for _, r := range rules {
		if r.Digest != "" {
			return l + "; agent-editable scripts only while unchanged)"
		}
	}
	return l + ")"
}

// rememberLabels is rememberLabel for every rule a remember saves.
func rememberLabels(rules []permissions.Approval, subjects []string) string {
	if len(rules) == 1 {
		return rememberLabel(rules[0], subjects[0])
	}
	q := make([]string, len(subjects))
	for i, sub := range subjects {
		q[i] = "`" + sub + "`"
	}
	digest := false
	for _, r := range rules {
		digest = digest || r.Digest != ""
	}
	l := strings.Join(q, ", ") + " (each with any arguments, this repo, saved"
	if digest {
		l += "; scripts outside the sandbox only while unchanged"
	}
	return l + ")"
}

// rememberLabel spells out what a remembered rule covers and for how long.
func rememberLabel(rule permissions.Approval, subject string) string {
	l := "`" + subject + "` (any arguments, this repo, saved"
	if rule.Digest != "" {
		l += ", outside the sandbox only while unchanged"
	}
	return l + ")"
}

// matchOptions is the context remembered rules match a command in.
func (s *Session) matchOptions(ctx context.Context, cwd string) permissions.MatchOptions {
	dir := s.root
	if cwd != "" {
		if filepath.IsAbs(cwd) {
			dir = cwd
		} else {
			dir = filepath.Join(s.root, cwd)
		}
	}
	pol := s.shellPolicy()
	return permissions.MatchOptions{
		RuleCwd:       cwd,
		Dir:           dir,
		Outside:       outsideSandboxFrom(ctx),
		AgentWritable: func(p string) bool { return sandbox.Writable(pol, p) },
		Now:           time.Now(),
	}
}

// matchRules checks the remembered rules (catastrophic → trusted rules only).
func (s *Session) matchRules(ctx context.Context, command, cwd string, catastrophic bool) permissions.MatchResult {
	rules := s.approvals
	if outsideSandboxFrom(ctx) {
		rules = s.outsideRules
	} else if len(s.outsideRules) > 0 {
		// An approval to run something OUTSIDE the sandbox covers running it
		// inside, for the same session (strictly less power).
		rules = append(append([]permissions.Approval(nil), s.approvals...), s.outsideRules...)
	}
	// MatchCompound already demands a trusted rule for each catastrophic PART
	// (so the untrusted mkdir/cp rules saved beside a trusted rm still count).
	// Only when the gate calls the command catastrophic and no part explains
	// it (a fork bomb) is the whole match restricted to trusted rules.
	if catastrophic && !permissions.Analyze(command).Catastrophic {
		all := rules
		rules = nil
		for _, a := range all {
			if a.Trusted {
				rules = append(rules, a)
			}
		}
	}
	return permissions.MatchCompound(rules, command, s.matchOptions(ctx, cwd))
}

// promptReason says why a command reached the user, from the layer that
// escalated it — never a generic "dangerous command".
func (s *Session) promptReason(ctx context.Context, command string, catastrophic bool, mr permissions.MatchResult) string {
	var parts []string
	if mr.Reason != "" {
		parts = append(parts, mr.Reason)
	}
	if outsideSandboxFrom(ctx) {
		parts = append(parts, "runs outside the sandbox (it can read credentials and other projects' state)")
	}
	v := permissions.Analyze(command)
	if r := v.Reason(); r != "" {
		parts = append(parts, r)
	}
	if catastrophic {
		parts = append(parts, "can't be undone: "+clip(permissions.RiskSegment(command), 80))
	}
	if len(parts) == 0 {
		parts = append(parts, "changes files: "+clip(permissions.RiskSegment(command), 80))
	}
	return strings.Join(parts, "; ")
}

// firstWord returns a command's binary — its leading token, SKIPPING leading inline
// env-var assignments (`VAR=value cmd …`). Without the skip, `SDK=/path grep …` was
// treated as the binary `SDK=/path` and remembered as the glob `SDK=/path *`, a
// degenerate rule that auto-approves anything with that exact prefix (seen in the wild).
func firstWord(command string) string {
	for _, f := range strings.Fields(strings.TrimSpace(command)) {
		if isEnvAssignment(f) {
			continue // VAR=value prefix — not the command
		}
		return f
	}
	return ""
}

// isEnvAssignment reports whether tok is a leading shell env assignment (NAME=value):
// a valid identifier (letters/digits/underscore, not starting with a digit) before the
// first '='.
func isEnvAssignment(tok string) bool {
	eq := strings.IndexByte(tok, '=')
	if eq <= 0 {
		return false
	}
	for i := 0; i < eq; i++ {
		c := tok[i]
		if c == '_' || (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (i > 0 && c >= '0' && c <= '9') {
			continue
		}
		return false
	}
	return true
}

// rememberPattern derives the approval glob for "don't ask again": "<binary> *",
// matching the card's promise ("don't ask again for <binary> commands"). This
// intentionally covers pipelines that START with the binary (find … | grep …);
// the safety net is that a rule saved from an ORDINARY prompt is untrusted and
// Match requires a Trusted rule for catastrophic commands — so a remembered
// "find *" can't auto-approve "find … | rm -rf …". Only a rule the user saved
// FROM a catastrophic prompt (keyed on that catastrophic binary, e.g. "rm *")
// is trusted to cover its own kind.
func rememberPattern(command string) string {
	// Key on the binary that DROVE the escalation, not the leading token. For a compound
	// `echo … && supabase status` the prompt exists because of `supabase`; keying on the
	// leading `echo` saved a useless+unsafe "echo *" (it auto-approved every echo-led
	// compound while never covering the supabase command the user actually approved).
	// RiskHead returns the highest-risk sub-command's binary (env-assignments + $(...)
	// stripped) and falls back to the leading head for all-safe / single commands.
	rule, _ := permissions.RuleFor(command, permissions.MatchOptions{})
	return rule.Pattern
}

// loadApprovals reads remembered approval rules from the editable
// .memcode/permissions file.
func (s *Session) loadApprovals(context.Context) []permissions.Approval {
	approvals, err := permissions.Load(s.root)
	if err != nil {
		// A corrupt approvals file fails CLOSED (no remembered allows → re-prompt), which is
		// safe — but say so, instead of silently re-prompting all session with no clue why.
		// (An ABSENT file is not an error; permissions.Load returns nil,nil for that.)
		s.printf("⚠ couldn't load saved approvals (%v) — you'll be asked to confirm actions this session\n", err)
		return nil
	}
	return approvals
}

// printf writes to the session output under a lock so concurrent read-only tool
// calls (executed in parallel within a turn) never interleave mid-line.
func (s *Session) printf(format string, a ...any) {
	s.mu.Lock()
	defer s.mu.Unlock()
	fmt.Fprintf(s.out, format, a...)
}

// startSessionLog opens the append-only episodic log for the current session and
// records the opening event. Failures degrade silently — a nil Writer is safe.
func (s *Session) startSessionLog(headSHA string) {
	w, err := sessionlog.Open(s.root, s.sessionID)
	if err != nil {
		// No episodic log this session — recall across compaction degrades silently
		// otherwise, so tell the user rather than letting it vanish.
		s.printf("⚠ episodic session log unavailable (%v) — cross-compaction recall will be limited this session\n", err)
		return
	}
	s.slog.Store(w)
	// Mark the session open so `memcode session delete` and automatic pruning
	// in another process leave it alone while it runs.
	if s.releaseLive != nil {
		s.releaseLive()
	}
	s.releaseLive = sessionprune.MarkLive(s.root, s.sessionID)
	w.Append(sessionlog.Record{Kind: sessionlog.KindSessionStarted, Model: s.model, Mode: string(s.mode), HeadSHA: headSHA})
}

// endSessionLog records the closing event and closes the log.
func (s *Session) endSessionLog() {
	if s.releaseLive != nil {
		s.releaseLive()
		s.releaseLive = nil
	}
	w := s.slog.Swap(nil)
	if w == nil {
		return
	}
	w.Append(sessionlog.Record{Kind: sessionlog.KindSessionFinished})
	_ = w.Close()
}

// logUser records every user turn in the episodic log (redacted). Canonical text
// takes precedence; the marker preserves a manually-constructed attachment-only
// bundle without putting attachment bytes into durable history.
func (s *Session) logUser(b input.Bundle) {
	if s.slog.Load() == nil {
		return
	}
	if text := userTurnLogText(b); text != "" {
		s.slog.Load().Append(sessionlog.Record{Kind: sessionlog.KindUserMessage, Text: s.redactor.Redact(text)})
	}
}

func userTurnLogText(b input.Bundle) string {
	if strings.TrimSpace(b.Text) != "" {
		return b.Text
	}
	if b.AttachmentOnly || len(b.Attachments) > 0 {
		if len(b.Attachments) == 0 {
			return "[attachment-only input]"
		}
		// Count per kind, deterministically ordered, so history says WHAT arrived
		// ("2 image, 1 pdf") without storing bytes or relying on paths.
		counts := map[string]int{}
		for _, a := range b.Attachments {
			counts[string(a.Kind)]++
		}
		kinds := make([]string, 0, len(counts))
		for k := range counts {
			kinds = append(kinds, k)
		}
		sort.Strings(kinds)
		parts := make([]string, 0, len(kinds))
		for _, k := range kinds {
			parts = append(parts, fmt.Sprintf("%d %s", counts[k], k))
		}
		return "[attachment-only input: " + strings.Join(parts, ", ") + "]"
	}
	return ""
}

// logShell records a `$` direct-shell command in the episodic log as a tool call —
// command, output, and exit — so it shows up in recap/commits/search AND can be
// recalled as the "last shell result" for explain/fix-last. Tool "shell" marks it as
// the user's direct lane (vs the agent's "bash" tool); commit/test detection keys on
// Input, so this still surfaces in Commits().
func (s *Session) logShell(command, output string, exitCode int) {
	if s.slog.Load() == nil || strings.TrimSpace(command) == "" {
		return
	}
	s.slog.Load().Append(sessionlog.Record{
		Kind:    sessionlog.KindToolCall,
		Tool:    "shell",
		Input:   s.redactor.Redact(command),
		Content: s.redactor.Redact(truncate(output, shellLogMax)),
		IsError: exitCode != 0,
		Exit:    exitCode,
	})
}

// shellLogMax caps the `$` output kept in the episodic log — enough for the agent to
// explain/fix a failure, without bloating the log with a huge build dump.
const shellLogMax = 4000

// recordTurn appends one model turn to the episodic log: any assistant text and
// each tool/command ACTION (redacted) — the high-level trail you see in the chat,
// not the verbose tool output. This is what the agent self-recalls from.
func (s *Session) recordTurn(text string, uses []wire.Block) {
	if s.slog.Load() == nil {
		return
	}
	if strings.TrimSpace(text) != "" {
		s.slog.Load().Append(sessionlog.Record{Kind: sessionlog.KindAssistantMessage, Text: s.redactor.Redact(text)})
	}
	for _, u := range uses {
		if !loggableTool(u.Name) {
			continue // internal reads/searches are noise, not "what happened"
		}
		s.slog.Load().Append(sessionlog.Record{Kind: sessionlog.KindToolCall, Tool: u.Name, Input: s.redactor.Redact(string(u.Input))})
	}
}

// loggableTool reports whether a tool call is a meaningful action worth keeping in
// the canonical session log. Read-only introspection (file reads, greps, the
// memcode read tool, diffs) is mechanics, not memory — it stays out so the log
// reconstructs "what happened" rather than becoming a stdout landfill.
func loggableTool(name string) bool {
	switch name {
	case tools.ReadFile, tools.ListDir, tools.Ripgrep, tools.GitDiff, tools.Memcode:
		return false
	}
	return true
}

// logApproval records an approval decision — a crisp, high-level "what did the
// user approve/deny" trail (no tool output, just the action + outcome).
func (s *Session) logApproval(req ApprovalRequest, d ApprovalDecision) {
	if s.slog.Load() == nil {
		return
	}
	subject := req.Command
	if subject == "" {
		subject = req.Title
	}
	verb := "denied"
	switch {
	case d.Interrupt:
		verb = "interrupted"
	case d.Allow && d.Remember:
		verb = "approved (remembered)"
	case d.Allow:
		verb = "approved"
	}
	s.slog.Load().Append(sessionlog.Record{Kind: sessionlog.KindApproval, Decision: verb, Text: s.redactor.Redact(subject)})
}

// emitSessionFinished persists KindAgentSessionFinished with THIS session's
// own token/cache accounting merged into extra: the calls its runner made since
// the session id began — not the shared ledger's cumulative total. Sub-agents
// share the parent's ledger, so reporting the shared total made every child
// session re-report everyone's spend, and summing persisted sessions counted
// the same tokens once per child. Own-scoped payloads sum exactly; the marker
// "usage_scope":"own" tells readers which kind of event they hold.
func (s *Session) emitSessionFinished(ctx context.Context, extra map[string]any) {
	payload := map[string]any{}
	for k, v := range extra {
		payload[k] = v
	}
	if s.runner == nil {
		s.emit(ctx, events.KindAgentSessionFinished, payload)
		return
	}
	own := s.runner.OwnLedger().Snapshot().Since(s.usageBase)
	usage := own.Total
	payload["usage_scope"] = "own"
	payload["agent_id"] = s.runner.AgentID()
	if s.parentSessionID != "" {
		payload["parent_session_id"] = s.parentSessionID
	}
	payload["input_tokens"] = usage.In
	payload["output_tokens"] = usage.Out
	payload["reasoning_tokens"] = usage.Reasoning
	payload["cache_read_tokens"] = usage.CacheRead
	payload["cache_write_tokens"] = usage.CacheWrite
	payload["est_cost_usd"] = usage.USD
	if len(own.ByBackend) > 0 {
		backends := make(map[string]map[string]any, len(own.ByBackend))
		for name, st := range own.ByBackend {
			backends[name] = map[string]any{
				"calls":       st.Calls,
				"in":          st.In,
				"out":         st.Out,
				"cache_read":  st.CacheRead,
				"cache_write": st.CacheWrite,
				"usd":         st.USD,
			}
		}
		payload["by_backend"] = backends
	}
	s.emit(ctx, events.KindAgentSessionFinished, payload)
}

// emit records an event tagged with this session's id. Telemetry must never take down a
// call path: a session without a store (bare test fixtures) just drops the event.
func (s *Session) emit(ctx context.Context, kind events.Kind, payload map[string]any) {
	if s.store == nil {
		return
	}
	if payload == nil {
		payload = map[string]any{}
	}
	payload["session_id"] = s.sessionID
	_, _ = events.Append(ctx, s.store, kind, "agent", payload)
}

// Emit is the public alias of emit — the plan.Controller's Session interface needs
// a callable emitter, and interface methods must be exported. Same behavior as emit.
func (s *Session) Emit(ctx context.Context, kind events.Kind, payload map[string]any) {
	s.emit(ctx, kind, payload)
}

// hashSet records content hashes for a set of files (relative to root).
func (s *Session) hashSet(paths []string) map[string]string {
	m := make(map[string]string, len(paths))
	for _, p := range paths {
		if h, ok := edit.Hash(s.root, p); ok {
			m[p] = h
		}
	}
	return m
}

func gitHead(ctx context.Context, root string) string {
	out, err := gitsafe.CommandContext(ctx, "-C", root, "rev-parse", "HEAD").Output()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}

// gitDiffLines returns the total added+deleted lines across the given files,
// counting whole-file line counts for new (untracked) files since those don't
// appear in `git diff`.
func gitDiffLines(ctx context.Context, root string, files []string) int {
	total := 0
	for _, f := range files {
		out, err := gitsafe.CommandContext(ctx, "-C", root, "diff", "--numstat", "--", f).Output()
		if err == nil && len(strings.TrimSpace(string(out))) > 0 {
			fields := strings.Fields(string(out))
			if len(fields) >= 2 {
				if add, e := strconv.Atoi(fields[0]); e == nil {
					total += add
				}
				if del, e := strconv.Atoi(fields[1]); e == nil {
					total += del
				}
				continue
			}
		}
		// Untracked/new file: count its lines.
		if data, e := os.ReadFile(filepath.Join(root, f)); e == nil {
			total += strings.Count(string(data), "\n")
		}
	}
	return total
}

// GitStat is the working-tree summary surfaced in the footer cockpit: how many
// files are dirty and the +/- line churn, split into unstaged (working tree, incl.
// untracked) and staged (index). A clean tree is the zero value.
type GitStat struct {
	Files, Added, Removed                   int // unstaged working tree + untracked
	StagedFiles, StagedAdded, StagedRemoved int // index (git add'd)
}

// Clean reports whether the working tree has nothing uncommitted.
func (g GitStat) Clean() bool {
	return g.Files == 0 && g.StagedFiles == 0 && g.Added == 0 && g.Removed == 0 && g.StagedAdded == 0 && g.StagedRemoved == 0
}

// GitStat computes the current working-tree diffstat. It shells out to git, so the
// TUI must call it OFF the render path (a tea.Cmd), cache the result, and re-run it
// on a throttle / at turn end — never per frame.
func (s *Session) GitStat(ctx context.Context) GitStat {
	var g GitStat
	g.Files, g.Added, g.Removed = numstat(ctx, s.root, false)
	// Untracked files don't appear in `git diff` — count them and their lines. Resolve the
	// untracked set from ONE `git status --porcelain` (the XY prefix already flags "??"),
	// not a per-file `git status -- <f>` (which was 1 porcelain call PER dirty file — the
	// N+1 footer-refresh spam).
	for _, f := range untrackedFiles(ctx, s.root) {
		g.Files++
		if data, e := os.ReadFile(filepath.Join(s.root, f)); e == nil {
			g.Added += strings.Count(string(data), "\n")
		}
	}
	g.StagedFiles, g.StagedAdded, g.StagedRemoved = numstat(ctx, s.root, true)
	return g
}

// untrackedFiles returns the repo's untracked paths from a single porcelain scan (the
// "??" entries). One git call, not one per file.
func untrackedFiles(ctx context.Context, root string) []string {
	out, err := gitsafe.CommandContext(ctx, "-C", root, "status", "--porcelain").Output()
	if err != nil {
		return nil
	}
	var files []string
	for _, line := range strings.Split(strings.TrimRight(string(out), "\n"), "\n") {
		if !strings.HasPrefix(line, "??") || len(line) < 4 {
			continue
		}
		// core.quotePath=true C-quotes non-ASCII paths ("caf\303\251.txt").
		files = append(files, gitporcelain.Unquote(strings.TrimSpace(line[3:])))
	}
	return files
}

// numstat sums files/added/removed from `git diff [--cached] --numstat`.
func numstat(ctx context.Context, root string, staged bool) (files, added, removed int) {
	args := []string{"-C", root, "diff", "--numstat"}
	if staged {
		args = append(args, "--cached")
	}
	out, err := gitsafe.CommandContext(ctx, args...).Output()
	if err != nil {
		return 0, 0, 0
	}
	for _, line := range strings.Split(strings.TrimRight(string(out), "\n"), "\n") {
		f := strings.Fields(line)
		if len(f) < 2 {
			continue
		}
		files++
		if a, e := strconv.Atoi(f[0]); e == nil {
			added += a
		}
		if d, e := strconv.Atoi(f[1]); e == nil {
			removed += d
		}
	}
	return files, added, removed
}

func gitDiffStat(ctx context.Context, root string, files []string) string {
	if len(files) == 0 {
		return ""
	}
	args := append([]string{"-C", root, "diff", "--stat", "--"}, files...)
	out, err := gitsafe.CommandContext(ctx, args...).Output()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}

func newSessionID() string {
	var b [4]byte
	if _, err := rand.Read(b[:]); err != nil {
		// crypto entropy unavailable (a broken host): fall back to a nanosecond stamp so two
		// sessions never collide on the same id — uniqueness matters more than secrecy here.
		return "sess_" + strconv.FormatInt(time.Now().UnixNano(), 16)
	}
	return "sess_" + hex.EncodeToString(b[:])
}

// shellCmd builds a command using the platform's shell (POSIX sh elsewhere,
// PowerShell on Windows).
// shellCmd builds the command WITHOUT binding a context — cancellation is handled by
// jobs.RunForeground, which kills the whole process GROUP (exec.CommandContext only
// kills the direct child, leaving grandchildren to hold the pipe and hang Wait).
func shellCmd(command string) *exec.Cmd {
	var c *exec.Cmd
	if stdruntime.GOOS == "windows" {
		c = exec.Command("powershell", "-NoProfile", "-Command", command)
	} else {
		c = exec.Command("sh", "-c", command)
	}
	c.Env = secrets.ChildEnv(nil) // the agent's commands never get memcode's own credentials
	return c
}

// shellName reports the shell the agent's bash tool uses on this platform.
func shellName() string {
	if stdruntime.GOOS == "windows" {
		return "PowerShell"
	}
	return "POSIX sh"
}

func looksLikeVerify(cmd string) bool {
	c := strings.ToLower(cmd)
	return looksLikeTest(c) || strings.Contains(c, "build") || strings.Contains(c, "vet") ||
		strings.Contains(c, "lint") || strings.Contains(c, "tsc") || strings.Contains(c, "go run")
}

// changedFiles returns paths with uncommitted modifications OR new untracked
// files (so agent-created files are attributed too).
func changedFiles(ctx context.Context, root string) []string {
	out, err := gitsafe.CommandContext(ctx, "-C", root, "status", "--porcelain").Output()
	if err != nil {
		return nil
	}
	var files []string
	for _, line := range strings.Split(strings.TrimRight(string(out), "\n"), "\n") {
		if len(line) < 4 {
			continue
		}
		path := strings.TrimSpace(line[3:]) // strip the XY status prefix
		if idx := strings.Index(path, " -> "); idx >= 0 {
			path = path[idx+4:] // rename: keep the destination
		}
		// core.quotePath=true C-quotes non-ASCII paths (each rename side separately).
		files = append(files, gitporcelain.Unquote(path))
	}
	return files
}

// newlyChanged returns files dirty in after but not in before.
func newlyChanged(before, after []string) []string {
	seen := make(map[string]bool, len(before))
	for _, f := range before {
		seen[f] = true
	}
	var out []string
	for _, f := range after {
		if !seen[f] {
			out = append(out, f)
		}
	}
	return out
}

func looksLikeTest(cmd string) bool {
	c := strings.ToLower(cmd)
	return strings.Contains(c, "test") || strings.Contains(c, "vitest") || strings.Contains(c, "jest")
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return textutil.ClipBytes(s, n) + "\n…(truncated)" // rune-safe byte-budget cut
}

// clip shortens s to at most n runes with a single-line ellipsis — for inline
// progress markers, where the "(truncated)" note and an embedded newline would be
// noise (the reader can see it's clipped).
func clip(s string, n int) string {
	s = strings.ReplaceAll(strings.ReplaceAll(s, "\n", " "), "\r", " ")
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return strings.TrimRight(string(r[:n]), " ") + "…"
}

func orEmpty(s, fallback string) string {
	if s == "" {
		return fallback
	}
	return s
}

// safeJoin resolves rel under root and rejects paths that escape the repo root
// (e.g. "../../.ssh/id_rsa"). Structured file tools must stay inside the repo;
// bash is the explicit, permission-gated escape hatch. The check is BOTH lexical
// AND symlink-aware: a lexical prefix test alone lets an in-repo symlink (./link → /)
// redirect the real write outside the root, so the deepest existing ancestor is
// resolved and re-checked (the classifier's own targetUnderRoot already does this).
func safeJoin(root, rel string) (string, error) {
	rootAbs, err := filepath.Abs(root)
	if err != nil {
		return "", err
	}
	// Canonicalize the root too (e.g. /tmp → /private/tmp on macOS) so the base is real.
	if resolved, err := filepath.EvalSymlinks(rootAbs); err == nil {
		rootAbs = resolved
	}
	var p string
	if filepath.IsAbs(rel) {
		// An ABSOLUTE path inside the root is honored as-is. One that is NOT under
		// the root is re-rooted ONLY when the model plausibly meant repo-relative
		// with a leading slash ("/cli/foo.go") — i.e. the re-rooted parent exists.
		// Everything else errors honestly: unconditionally joining under root built
		// "<root>/Users/x/Desktop" — a fabricated path that passed the prefix check
		// and then failed downstream as an inscrutable "fork/exec /bin/sh: no such
		// file or directory" (the chdir errno blamed on the shell binary).
		p = filepath.Clean(rel)
		if real, err := resolveExisting(p); err == nil {
			p = real // canonicalize (e.g. /tmp → /private/tmp) so the prefix check compares real paths
		}
		if p != rootAbs && !strings.HasPrefix(p, rootAbs+string(os.PathSeparator)) {
			rerooted := filepath.Clean(filepath.Join(rootAbs, rel))
			if st, err := os.Stat(filepath.Dir(rerooted)); err == nil && st.IsDir() {
				p = rerooted
			} else {
				return "", fmt.Errorf("path escapes the repo root: %s", rel)
			}
		}
	} else {
		p = filepath.Clean(filepath.Join(rootAbs, rel))
	}
	if p != rootAbs && !strings.HasPrefix(p, rootAbs+string(os.PathSeparator)) {
		return "", fmt.Errorf("path escapes the repo root: %s", rel)
	}
	// The target may not exist yet (a new file), so resolve symlinks on its longest
	// existing prefix and re-append the tail, then confirm the REAL path stays in root.
	real, err := resolveExisting(p)
	if err != nil {
		return "", fmt.Errorf("can't resolve %s: %w", rel, err) // fail closed: an unresolvable path is never written
	}
	if real != rootAbs && !strings.HasPrefix(real, rootAbs+string(os.PathSeparator)) {
		return "", fmt.Errorf("path escapes the repo root via a symlink: %s", rel)
	}
	return p, nil
}

// repoRel resolves p through safeJoin and returns it relative to the canonical
// repo root — so downstream joins (edit.Apply, edit.Hash) resolve it exactly
// once. Without this, an ABSOLUTE in-root path validated fine here but was then
// re-joined under root by edit.Apply, silently targeting /repo/repo/foo.go.
func (s *Session) repoRel(p string) (string, error) {
	abs, err := safeJoin(s.root, p)
	if err != nil {
		return "", err
	}
	rootAbs, err := filepath.Abs(s.root)
	if err != nil {
		return "", err
	}
	if resolved, err := filepath.EvalSymlinks(rootAbs); err == nil {
		rootAbs = resolved // same canonicalization safeJoin applied to abs
	}
	rel, err := filepath.Rel(rootAbs, abs)
	if err != nil {
		return "", err
	}
	return rel, nil
}

// resolveExisting resolves symlinks on the longest existing prefix of p and re-appends the
// not-yet-existent tail, so a new file is still validated against its real parent directory.
func resolveExisting(p string) (string, error) { return resolveExistingHops(p, 0) }

func resolveExistingHops(p string, hops int) (string, error) {
	cur := p
	var tail []string // deepest-first
	for {
		if resolved, err := filepath.EvalSymlinks(cur); err == nil {
			out := resolved
			for i := len(tail) - 1; i >= 0; i-- {
				out = filepath.Join(out, tail[i])
			}
			return out, nil
		}
		// A DANGLING symlink fails EvalSymlinks like a missing file, yet a write
		// through it lands wherever it points. Follow it by hand (bounded) so the
		// real destination is what gets checked, not the link's own location.
		if fi, err := os.Lstat(cur); err == nil && fi.Mode()&os.ModeSymlink != 0 {
			if hops >= 40 {
				return "", fmt.Errorf("too many symlinks resolving %s", p)
			}
			target, err := os.Readlink(cur)
			if err != nil {
				return "", err
			}
			if !filepath.IsAbs(target) {
				target = filepath.Join(filepath.Dir(cur), target)
			}
			rest := make([]string, 0, len(tail))
			for i := len(tail) - 1; i >= 0; i-- {
				rest = append(rest, tail[i])
			}
			return resolveExistingHops(filepath.Join(append([]string{filepath.Clean(target)}, rest...)...), hops+1)
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return "", fmt.Errorf("no existing ancestor of %s", p)
		}
		tail = append(tail, filepath.Base(cur))
		cur = parent
	}
}

// resolveReadPath resolves a path for READ-ONLY access (read_file, list_dir). An absolute path
// is honored as-is and a relative one resolves against the repo root — so reads can reach
// outside the repo, mirroring `cat`/`ls`. That's deliberate: bash can already read anywhere, so
// repo-scoping reads was friction (an out-of-repo absolute path got silently joined onto root
// and failed as a misleading "not found"), not a real boundary. WRITES stay repo-scoped via
// safeJoin — writing outside the repo should be explicit through gated bash, not edit_file.
func resolveReadPath(root, p string) string {
	if filepath.IsAbs(p) {
		return filepath.Clean(p)
	}
	rootAbs, err := filepath.Abs(root)
	if err != nil {
		rootAbs = root
	}
	return filepath.Clean(filepath.Join(rootAbs, p))
}

// AttachBedrock attaches a Bedrock connection to the running provider
// (/bedrock connect). false when the provider cannot attach sources.
func (s *Session) AttachBedrock(m *bedrock.Manager) bool {
	a, ok := s.prov.(provider.BedrockAttacher)
	if ok {
		a.AttachBedrock(m)
		s.InvalidateModels()
	}
	return ok
}

// DetachBedrock removes a Bedrock connection from the running provider.
func (s *Session) DetachBedrock(source string) {
	if a, ok := s.prov.(provider.BedrockAttacher); ok {
		a.DetachBedrock(source)
		s.InvalidateModels()
	}
}
