package vxui

import (
	"context"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/memcode-ai/vaxis/ui"

	"github.com/memcode-ai/memcode/internal/agent/permissions"
	"github.com/memcode-ai/memcode/internal/agent/runtime"
	"github.com/memcode-ai/memcode/internal/authflow"
	"github.com/memcode-ai/memcode/internal/policy"
	"github.com/memcode-ai/memcode/internal/provider"
	"github.com/memcode-ai/memcode/internal/theme"
)

const planExecuteInstruction = "Begin implementing the approved plan now, working its steps in order."

// runSlash dispatches a /command. Returns true if the app should quit.
// Aliases (slashAliases) resolve to their canonical command BEFORE the switch, so the map
// is the single source of truth for dispatch — add an alias there and it dispatches; no
// second case label to forget. The switch below only ever sees canonical names.
func (s *appState) runSlash(line string) (quit bool) {
	fields := strings.Fields(line)
	cmd := strings.ToLower(fields[0])
	if canon, ok := slashAliases[cmd]; ok {
		cmd = canon
	}
	args := strings.TrimSpace(strings.TrimPrefix(line, fields[0]))
	// Mandatory login: gateway-backed commands prompt for /login instead of
	// dispatching. Local commands (the slash catalog's whitelist) always work.
	if !s.w.sess.Connected() && !isLocalSlash(cmd) {
		s.signedOutNotice()
		return false
	}
	switch cmd {
	case "/quit":
		return true
	case "/help":
		s.sysln(slashHelp(s.w.sess.Restricted()))
	case "/login":
		s.loginSlash()
	case "/logout":
		s.logoutSlash()
	case "/whoami":
		s.whoamiSlash()
	case "/web":
		if testing.Testing() {
			s.sysln("opening https://memcode.ai …")
		} else if err := authflow.OpenBrowser("https://memcode.ai"); err != nil {
			s.sysln("couldn't open browser automatically: " + err.Error() + "\nhttps://memcode.ai")
		} else {
			s.sysln("opening https://memcode.ai …")
		}
	case "/mode":
		if s.w.sess.Researching() {
			s.w.sess.ExitPlan(s.w.ctx, false)
		}
		switch args {
		case "":
			s.cycleMode()
		case "ask", "auto", "allow-all":
			s.setReadOnlyChat(false)
			s.setMode(permissions.Mode(args))
		case "read-only":
			s.setReadOnlyChat(true)
		default:
			s.sysln("usage: /mode ask|auto|allow-all|read-only")
			return false
		}
		s.sysln("mode → " + s.modeLabel())
	case "/model":
		s.modelSlash(args)
	case "/apikeys":
		s.apikeysSlash()
	case "/websites":
		s.websitesSlash()
	case "/artifacts":
		s.artifactsSlash()
	case "/theme":
		if args != "" {
			if theme.Set(args) {
				s.SetState(func() { s.sty = makeStyles(theme.Active().Palette) })
				s.persistTheme()
				s.sysln("theme → " + args)
			} else {
				s.sysln("unknown theme " + args)
			}
			return false
		}
		names := theme.Names()
		// Highlight (and revert-to, on Esc) the RESOLVED theme, not the persisted
		// choice: with "random" persisted, Chosen() would highlight the random row
		// and an Esc would re-roll a whole new theme instead of restoring this one.
		cur := theme.Active().Name
		sel := 0
		for i, n := range names {
			if n == cur {
				sel = i
			}
		}
		s.SetState(func() {
			s.themeNames = names
			s.themeSel = sel
			s.themeOrig = cur
			s.themePicking = true
		})
	case "/arch":
		s.sysln(s.w.sess.ArchDoc())
	case "/jobs":
		s.sysln(s.w.sess.JobsRender())
	case "/tail":
		s.sysln(s.w.sess.TailJobArg(args))
	case "/kill":
		s.sysln(s.w.sess.KillJobArg(args))
	case "/dispatch":
		s.dispatchSlash(args)
	case "/agents":
		s.agentsSlash(args)
	case "/status":
		in, out := s.w.sess.Tokens()
		model := s.w.sess.DisplayModel()
		if model == "" {
			model = s.w.sess.Model()
		}
		line := fmt.Sprintf("model %s · mode %s · branch %s · ↑%d/↓%d tokens",
			provider.ShortModel(model), s.w.sess.Mode(), s.branch, in, out)
		if uncachedIn, _, cr, cw, _ := s.w.sess.Spend(); cr > 0 {
			line += fmt.Sprintf(" · %s %.1f%%", cacheGlyph, cacheHitRate(uncachedIn, cr, cw))
		}
		if theme.Chosen() == "random" { // only when the roll is the ONE unknowable: name what it picked
			line += " · theme " + theme.Active().Name + " (random roll)"
		}
		s.sysln(line)
	case "/policy", "/policies":
		// The same view the policy tool's `show` returns: every effective
		// setting and where it came from. Per-field resolution across four
		// layers is only comprehensible if the source is visible.
		s.sysln(s.w.sess.PolicySummary())
	case "/plan":
		s.planStart(args, false)
	case "/research":
		s.researchStart(args)
	case "/yolo":
		s.planStart(args, true)
	case "/cost", "/costp", "/costby":
		s.sysln(s.costDetail(cmd != "/cost"))
	case "/goal":
		if strings.TrimSpace(args) == "" {
			s.sysln("usage: /goal <what you're trying to do>")
			return false
		}
		if id, err := s.w.sess.AddObjective(s.w.ctx, args); err != nil {
			s.sysln(fmt.Sprintf("couldn't record goal: %v", err))
		} else {
			s.sysln(fmt.Sprintf("recorded objective %s", id))
		}
	case "/personality":
		if strings.TrimSpace(args) == "" {
			s.openPersonality() // no arg → open the voice picker
			return false
		}
		s.setPersonalityArg(args) // explicit arg → set + persist directly
	case "/extramile":
		switch strings.ToLower(strings.TrimSpace(args)) {
		case "":
			s.openExtraMile() // no arg → open the on/off selector
			return false
		case "on", "1", "true", "yes":
			s.applyExtraMile(true)
		case "off", "0", "false", "no":
			s.applyExtraMile(false)
		default:
			s.sysln("/extramile takes on or off (or no arg to pick)")
		}
	case "/effort":
		switch strings.ToLower(strings.TrimSpace(args)) {
		case "":
			s.openEffort() // no arg → open the selector, like /model and /extramile
			return false
		case "default", "low", "medium", "high", "xhigh", "max":
			s.applyEffort(strings.ToLower(strings.TrimSpace(args)))
		default:
			s.sysln("/effort takes default, low, medium, high, xhigh or max (or no arg to pick)")
		}
	case "/clear":
		s.clearChat()
	case "/resume":
		s.resumeChat(args)
	case "/fork":
		s.forkChat(args)
	case "/rewind":
		s.openRewind(args)
	case "/next", "/recap", "/overview", "/doctor":
		// /doctor is whitelisted signed-out, but its full run is model-backed —
		// report the local picture instead of dispatching a doomed call.
		if cmd == "/doctor" && !s.w.sess.Connected() {
			s.sysln("doctor (signed out — local checks only):\n" +
				"  ✗ gateway: not signed in — run /login to connect\n" +
				"  · config: " + provider.GlobalEnvPath() + "\n" +
				"  (model-backed checks run after sign-in)")
			return false
		}
		name := strings.TrimPrefix(cmd, "/")
		s.runAsync(func(ctx context.Context) string {
			out, _ := s.w.sess.Intelligence(ctx, name, args)
			return out
		})
	case "/compact":
		s.runAsync(func(ctx context.Context) string { return s.w.sess.Compact(ctx, s.chat) })
	case "/advisor":
		// /advisor is a deliberate user action — async like /next /recap /overview /doctor.
		// The args ARE the question; empty args get the default "advise the best path forward"
		// prompt (handled inside AskAdvisor). Effort "high" — a second opinion should think hard.
		s.runAsync(func(ctx context.Context) string {
			advice, _ := s.w.sess.AskAdvisor(ctx, args, "high")
			return advice
		})
	case "/sync":
		s.openSync()
	case "/todos": // /todo is a pure alias (slashAliases → /todos), resolved above
		if len(s.todos) == 0 {
			s.sysln("no active tasks.")
			return false
		}
		s.sysln("Tasks " + s.todos.Summary())
		s.sysln(s.todos.Render("  "))
	case "/debug":
		in, out := s.w.sess.Tokens()
		cr, cw := s.w.sess.CacheStats()
		model := s.w.sess.Model()
		serving := s.w.sess.ServingModel()
		servedBy := s.w.sess.ServedBy()
		pin := s.w.sess.Pin()
		if pin == "" {
			pin = "none"
		}
		ctxTokens, win := s.w.sess.ContextTokens(), s.w.sess.ContextWindow()
		pct := 0
		if win > 0 {
			pct = ctxTokens * 100 / win
		}
		trace := "off"
		if os.Getenv("MEMCODE_TRACE") != "" {
			trace = "on"
		}
		sources := ""
		if b, ok := s.w.sess.ExecutionBinding(); ok {
			sources += fmt.Sprintf("\n  bound %s on %s", b.Model, b.Source)
		}
		for _, src := range s.w.sess.Sources() {
			label := provider.ServingLabel(src.Name) + " subscription"
			if src.Kind == "ownkey" {
				label = "your " + src.Vendor + " key"
			}
			sources += fmt.Sprintf("\n  source %s (%s) → %s models", src.Name, label, src.Vendor)
		}
		sleepState := "idle"
		if s.w.sess.SleepInhibited() {
			sleepState = "awake"
		}
		uncachedIn, _, _, _, _ := s.w.sess.Spend()
		s.sysln(fmt.Sprintf("session %s\n  model %s (serving %s, backend %s)\n  pin %s\n  mode %s%s\n  ↑%d ↓%d tokens · cache %d read / %d write (%.1f%% hit)\n  context %d/%d (%d%%)\n  sleep %s (%s)\n  wire trace %s",
			s.w.sess.SessionID(), model, serving, servedBy, pin, s.w.sess.Mode(), sources, in, out, cr, cw, cacheHitRate(uncachedIn, cr, cw), ctxTokens, win, pct, s.w.sess.PreventSleepMode(), sleepState, trace))
	default:
		s.sysln("unknown command " + cmd + " — try /help")
	}
	return false
}

// costDetail formats session spend (the /cost output), optionally with the by-purpose breakdown.
func (s *appState) costDetail(byPurpose bool) string {
	in, out, cr, cw, usd := s.w.sess.Spend()
	if in+out+cr+cw == 0 {
		return "no spend yet this session."
	}
	ep, onEndpoint := s.w.sess.Endpoint()
	showUSD := costShowsUSD(onEndpoint, s.w.sess.Pin())
	// Money truth per credential source: subscription/key turns bill NOTHING to memcode —
	// sub turns are $0 (the API-value estimate stays, labeled as
	// not-a-charge), own-key turns are the user's own provider dollars.
	onSub := onEndpoint && provider.SubscriptionEndpointName(ep.Name)
	var billed, subUSD, keyUSD float64
	for _, bs := range s.w.sess.SpendByBackend() {
		if _, kind, ok := provider.BackendSource(bs.Backend); ok {
			if kind == "sub" {
				subUSD += bs.USD
			} else {
				keyUSD += bs.USD
			}
			continue
		}
		billed += bs.USD
	}
	var b strings.Builder
	b.WriteString("session spend (estimate):\n")
	fmt.Fprintf(&b, "  ↑ input    %-8s  cache: %s read · %s write (%.1f%% hit)\n", fmtTokens(in), fmtTokens(cr), fmtTokens(cw), cacheHitRate(in, cr, cw))
	fmt.Fprintf(&b, "  ↓ output   %-8s\n", fmtTokens(out))
	if onSub {
		fmt.Fprintf(&b, "  ~ cost     $0 · %s subscription (≈$%.2f API value)", provider.ServingLabel(ep.Name), usd)
	} else if subUSD > 0 || keyUSD > 0 {
		fmt.Fprintf(&b, "  ~ cost     $%.2f billed to memcode credits", billed)
		if subUSD > 0 {
			fmt.Fprintf(&b, "\n             $0 on your subscription (≈$%.2f API value)", subUSD)
		}
		if keyUSD > 0 {
			fmt.Fprintf(&b, "\n             ~$%.2f on your own API key (billed by the provider)", keyUSD)
		}
	} else if showUSD {
		fmt.Fprintf(&b, "  ~ cost     $%.2f", usd)
	} else {
		b.WriteString("  ~ cost     — (custom endpoint, model not in the rate catalog: token counts only)")
	}
	if byPurpose {
		b.WriteString("\n\n  by purpose:\n")
		for _, ps := range s.w.sess.SpendByPurpose() {
			fmt.Fprintf(&b, "  %-9s %2d call  ↑%-7s ↓%-7s", ps.Purpose, ps.Calls, fmtTokens(ps.TotalInput()), fmtTokens(ps.Out))
			if showUSD {
				fmt.Fprintf(&b, "  $%.2f", ps.USD)
			}
			b.WriteString("\n")
		}
	}
	return strings.TrimRight(b.String(), "\n")
}

// costShowsUSD decides whether /cost prints $ figures: always on the memcode
// backend; on a custom endpoint only when the session model is in the embedded
// catalog (a real rate card). An uncataloged local model would be priced off
// the defaults card — a fabricated figure for a bill nobody is sending — so
// token counts stand alone there.
func costShowsUSD(onEndpoint bool, model string) bool {
	return !onEndpoint || provider.CatalogKnows(model)
}

// clearChat ends the current conversation and starts a fresh one (new session id, empty history).
func (s *appState) clearChat() {
	if s.busy() {
		s.sysln("can't clear mid-turn — wait for the current task to finish")
		return
	}
	if s.w.sess.Analytical() {
		s.w.sess.ExitPlan(s.w.ctx, false)
	}
	s.SetState(func() { s.planChoosing = false })
	s.w.sess.EndChat(s.w.ctx)
	s.chat = s.w.sess.StartChat(s.w.ctx)
	s.sysln("new session — conversation cleared (scroll up for history).")
}

// resumeChat re-enters a saved session with its full conversation history.
// Bare /resume picks the most recent OTHER session (so it's useful right after
// /clear or a fresh launch); /resume <id-or-prefix> targets one explicitly.
func (s *appState) resumeChat(ref string) {
	if s.busy() {
		s.sysln("can't resume mid-turn — wait for the current task to finish")
		return
	}
	root := s.w.sess.Root()
	id := ""
	if strings.TrimSpace(ref) == "" {
		for _, cand := range runtime.ResumableSessions(root) {
			if cand != s.w.sess.SessionID() {
				id = cand
				break
			}
		}
		if id == "" {
			s.sysln("no other session to resume — sessions become resumable once they have a turn")
			return
		}
	} else {
		var err error
		if id, err = runtime.ResolveSession(root, strings.TrimSpace(ref)); err != nil {
			s.sysln(err.Error())
			return
		}
	}
	if s.w.sess.Analytical() {
		s.w.sess.ExitPlan(s.w.ctx, false)
	}
	s.SetState(func() { s.planChoosing = false })
	s.w.sess.EndChat(s.w.ctx)
	s.w.sess.SetResume(id)
	s.chat = s.w.sess.StartChat(s.w.ctx)
	s.sysln("↩ resumed " + id + " — the conversation continues where it left off.")
}

// forkChat copies a session's transcript (+ checkpoints) to a NEW session id and
// enters it — the original stays untouched and independently resumable. Bare /fork
// forks the current session; /fork <id-or-prefix> forks another. The episodic log is
// not duplicated (recall would double-count), so the fork starts its own from here.
func (s *appState) forkChat(ref string) {
	if s.busy() {
		s.sysln("can't fork mid-turn — wait for the current task to finish")
		return
	}
	root := s.w.sess.Root()
	src := s.w.sess.SessionID()
	if strings.TrimSpace(ref) != "" {
		var err error
		if src, err = runtime.ResolveSession(root, strings.TrimSpace(ref)); err != nil {
			s.sysln(err.Error())
			return
		}
	}
	// Fork FIRST: a failure (e.g. no turns saved yet) leaves the live session running.
	newID, err := runtime.ForkSession(root, src)
	if err != nil {
		s.sysln("nothing to fork yet — " + err.Error())
		return
	}
	if s.w.sess.Analytical() {
		s.w.sess.ExitPlan(s.w.ctx, false)
	}
	s.SetState(func() { s.planChoosing = false })
	s.w.sess.EndChat(s.w.ctx)
	s.w.sess.SetResume(newID)
	s.chat = s.w.sess.StartChat(s.w.ctx)
	s.sysln("⑂ forked " + src + " → " + newID + " — this thread is now independent of the original.")
}

// researchStart enters research mode on the shared analytical lifecycle controller and
// runs the research turn through the scheduler.
func (s *appState) researchStart(topic string) {
	if s.busy() {
		s.sysln("can't start research mid-turn — wait for the current turn to finish")
		return
	}
	topic = strings.TrimSpace(topic)
	if topic == "" {
		s.sysln("usage: /research <question>")
		return
	}
	leftovers := s.w.sess.DrainPlanDeferred()
	s.w.sess.EnterResearch(s.w.ctx, topic)
	s.w.sess.AnnounceResearch()
	s.flushAppend()
	s.ectx.AppendString("\n")
	s.lastBlank = true
	s.route(s.sched.Accept(topic, runtime.GateInput{Internal: true, Research: true}))
	for _, text := range leftovers {
		s.w.sess.DeferWhilePlanning(text, "")
	}
}

// planStart enters plan mode and runs the planning turn (research-only) through the scheduler.
// yolo auto-resolves HITL questions and auto-executes the plan (no selector).
func (s *appState) planStart(task string, yolo bool) {
	if s.busy() {
		s.sysln("can't start a plan mid-turn — wait for the current turn to finish")
		return
	}
	if strings.TrimSpace(task) == "" {
		s.sysln("usage: /" + map[bool]string{false: "plan", true: "yolo"}[yolo] + " <task>")
		return
	}
	// Leftovers from an uncleanly-abandoned prior plan run get carried forward, not
	// vanished: EnterPlan below nils the defer buffer as a last resort, so anything still
	// parked (e.g. a classify verdict that landed after that plan's drain) is captured
	// here and re-parked against the NEW plan (after EnterPlan, below) — it drains at this
	// plan's exit like any other separate ask. Starting them as turns here instead would
	// race the EnterPlan right after (the turn could see Active=true and run as a plan turn).
	leftovers := s.w.sess.DrainPlanDeferred()
	if yolo {
		s.w.sess.EnterPlan(s.w.ctx, runtime.WithYolo(), runtime.WithTask(task))
	} else {
		s.w.sess.EnterPlan(s.w.ctx, runtime.WithTask(task))
	}
	s.w.sess.AnnouncePlan(yolo)
	s.flushAppend()
	s.ectx.AppendString("\n")
	s.lastBlank = true
	s.route(s.sched.Accept(task, runtime.GateInput{Internal: true}))
	// Re-park the prior plan's leftovers against this plan (titles were already consumed
	// by their first defer; the raw-text fallback keeps them visible on the fresh list).
	for _, text := range leftovers {
		s.w.sess.DeferWhilePlanning(text, "")
	}
}

// drainPlanDeferred replays messages the intake gate parked during the plan — ONE
// function for every exit, sink policy from runtime.PlanDrainSink: after Execute the
// items queue behind the just-accepted apply instruction; after Cancel nothing is
// ahead so they start right away (route handles both — the scheduler decides). The
// carry-forward sink (new plan) stays in planStart, which must capture BEFORE
// EnterPlan wipes the buffer. Internal: these were already classified separate.
func (s *appState) drainPlanDeferred(exit runtime.PlanExit) {
	if runtime.PlanDrainSink(exit) == runtime.SinkCarryForward {
		return // planStart owns the capture/re-park two-step
	}
	for _, text := range s.w.sess.DrainPlanDeferred() {
		s.route(s.sched.Accept(text, runtime.GateInput{Internal: true}))
	}
}

// planExecute approves the plan (pins it as the contract) and runs the apply turn.
func (s *appState) planExecute() {
	s.w.sess.ExitPlan(s.w.ctx, true)
	s.SetState(func() { s.planChoosing = false })
	s.sysln("Plan approved. Executing in " + string(s.w.sess.Mode()) + " mode.")
	s.route(s.sched.Accept(planExecuteInstruction, runtime.GateInput{Internal: true}))
	// Replay whatever the plan-intake classifier parked as SEPARATE while this plan was
	// being drafted — they queue behind the apply instruction just Accepted above, so they
	// run once the plan's execution is actually done, exactly as the user asked.
	s.drainPlanDeferred(runtime.ExitExecute)
}

// planExecuteAs leaves Read Only (if active) in the given mode — the selector's explicit
// choice between "Execute" (stays Ask) and "Execute in Auto" — then runs the normal
// approve+execute path. planExecute() itself is unchanged: it already prints "Executing in
// <current mode>", which is now correct because the mode was just set here, before it reads it.
func (s *appState) planExecuteAs(mode permissions.Mode) {
	s.exitReadOnlyForExecution(mode)
	s.planExecute()
}

// planOptions builds the plan-ready selector: labels and their actions from ONE place, so the
// render and the key handler can never disagree on what each index does. When the selector was
// raised over a dirty tree (planCommitAsk), the Execute row splits into commit-first / without-
// committing variants — the commit decision rides the selector instead of a second card. When
// the session is in Read Only (planCommitAsk is independent), the row ALSO splits into "Execute"
// (stays Ask) / "Execute in Auto" — a third, orthogonal axis composed the same way, not a special
// case bolted on. The two axes together can legitimately show 4 rows for a dirty tree + Read Only:
// an honest rendering of two independent choices, not a bug.
func (s *appState) planOptions() (opts []choice, acts []func()) {
	add := func(label string, act func()) {
		opts = append(opts, choice{label: label})
		acts = append(acts, act)
	}
	execRows := func(plain string) {
		if !s.w.sess.ReadOnlyChat() {
			if !s.planCommitAsk {
				add(plain, s.planExecute)
				return
			}
			add("Commit first, then execute", func() {
				s.w.sess.CommitGateChoice(s.w.ctx, true)
				s.planExecute()
			})
			add("Execute without committing", func() {
				s.w.sess.CommitGateChoice(s.w.ctx, false)
				s.planExecute()
			})
			return
		}
		if !s.planCommitAsk {
			add(plain, func() { s.planExecuteAs(permissions.ModeAsk) })
			add(plain+" in Auto", func() { s.planExecuteAs(permissions.ModeAuto) })
			return
		}
		add("Commit first, then execute", func() {
			s.w.sess.CommitGateChoice(s.w.ctx, true)
			s.planExecuteAs(permissions.ModeAsk)
		})
		add("Execute without committing", func() {
			s.w.sess.CommitGateChoice(s.w.ctx, false)
			s.planExecuteAs(permissions.ModeAsk)
		})
		add("Commit first, then execute in Auto", func() {
			s.w.sess.CommitGateChoice(s.w.ctx, true)
			s.planExecuteAs(permissions.ModeAuto)
		})
		add("Execute in Auto without committing", func() {
			s.w.sess.CommitGateChoice(s.w.ctx, false)
			s.planExecuteAs(permissions.ModeAuto)
		})
	}
	// Whether review and advice are offered at all is POLICY: mode off hides
	// the row entirely, offer shows it, always means it already ran before the
	// card appeared (see planReadyPolicy). The card renders what the user asked
	// for rather than one fixed set of rows.
	reviewMode := s.planPolicyMode(policy.PlanReview)
	advisorMode := s.planPolicyMode(policy.PlanAdvisor)

	if s.planStage == 1 {
		add("Revise plan with the review", s.planReviseWithAdvice)
		execRows("Execute plan as is")
	} else {
		execRows("Execute")
		if reviewMode != policy.ModeOff {
			// A configured reviewer runs on the model the user named; without
			// one, they pick per plan.
			if m := s.planPolicyModel(policy.PlanReview); m != "" {
				add("Review with "+m, func() { s.planReviewWithModel(m, m) })
			} else {
				add("Review with another model", func() { s.openModelPickerFor("review") })
			}
		}
		if advisorMode != policy.ModeOff {
			add("Ask an advisor", s.planAskAdvisor)
		}
	}
	add("Cancel", s.planCancel)
	return opts, acts
}

// planAskAdvisor sends the live plan to the external advisor for a second opinion, then
// re-raises the selector at the "advised" stage. The advice is PROSE — it never enters the turn
// loop, so the live plan (lastText) is untouched and "Execute plan as is" runs the original.
func (s *appState) planAskAdvisor() {
	if s.busy() {
		s.sysln("busy — wait for the current task to finish")
		return
	}
	plan := strings.TrimSpace(s.w.sess.LastText())
	if plan == "" {
		s.sysln("no plan to review yet — propose one first.")
		return
	}
	q := "Review this implementation PLAN (it states its own task under \"Goal\"). Advise whether to " +
		"proceed, the single biggest risk, and anything missing or over-built. Be decisive.\n\n" +
		"=== PLAN ===\n" + plan
	actx := s.beginPlanSideCall()
	s.sysln("◆ advisor  reviewing the plan…")
	s.startSpinner()
	go func() {
		advice, ok := s.w.sess.AskAdvisor(actx, q, "medium")
		commitAsk := s.w.sess.CommitGateNeeded(s.w.ctx) // recheck off the UI thread — the tree may have changed
		s.rt.Dispatch(func() {
			if s.endPlanSideCall(actx, commitAsk) {
				return
			}
			if !ok {
				// An error or "unavailable" string is a status, not advice: show it,
				// and keep the card at its current stage so "Revise plan with the
				// review" never folds an error message into the plan.
				s.sysln(strings.TrimSpace(advice))
				return
			}
			s.printBlock(advice)
			s.SetState(func() {
				s.planAdvice = advice
				s.planStage = 1
			})
		})
	}()
}

// beginPlanSideCall marks the plan card's advisor/review call as a cancellable async op:
// Ctrl+C (and Esc) reach it through asyncCancel like any runAsync op. Returns the call's ctx.
func (s *appState) beginPlanSideCall() context.Context {
	actx, cancel := context.WithCancel(s.w.ctx)
	in0, out0 := s.w.sess.Tokens()
	s.SetState(func() {
		s.planChoosing = false
		s.setBusy(runtime.OwnerAsync)
		s.asyncCancel = cancel
		s.turnStart = time.Now()
		s.turnIn0 = in0
		s.turnOut0 = out0
	})
	return actx
}

// endPlanSideCall (UI thread) settles a plan side call: clears busy/asyncCancel and
// re-raises the plan card. It reports true when the call was interrupted, in which case
// the card returns at its previous stage and the caller must not use the result.
func (s *appState) endPlanSideCall(actx context.Context, commitAsk bool) bool {
	interrupted := actx.Err() != nil // capture BEFORE cancel (which sets Err)
	cancel := s.asyncCancel
	s.flushAppend()
	s.SetState(func() {
		s.setBusy(runtime.OwnerNone)
		s.asyncCancel = nil
		s.planChoosing = true
		s.planChoice = 0
		s.planCommitAsk = commitAsk
	})
	if cancel != nil {
		cancel()
	}
	s.refreshFooter()
	if interrupted {
		s.sysln("(interrupted)")
	}
	return interrupted
}

// planPolicyMode resolves a plan target's mode, honouring any override the
// user attached to THIS plan ("review this one with kimi").
func (s *appState) planPolicyMode(target policy.Target) string {
	return s.planPolicyResolved(target).Mode()
}

// planPolicyModel resolves a plan target's configured model, "" when the user
// has not named one and should be asked per plan.
func (s *appState) planPolicyModel(target policy.Target) string {
	r := s.planPolicyResolved(target)
	// Only report a model the user actually chose. Inheriting the primary here
	// would silently turn "review my plan" into "the plan reviews itself".
	if src := r.Source("model"); src == policy.ScopeInherited || src == policy.ScopeDefault {
		return ""
	}
	return r.Model("model")
}

func (s *appState) planPolicyResolved(target policy.Target) policy.Resolved {
	pol := s.w.sess.Policy()
	if pol == nil {
		return policy.Resolved{Target: target, Values: map[string]policy.Value{}}
	}
	if over := s.w.sess.PlanPolicyOverride(string(target)); len(over) > 0 {
		return pol.Resolve(target, policy.Override(target, over))
	}
	return pol.Resolve(target)
}

// planReviewWithModel runs ONE critique of the live plan on a model the user
// named, then re-raises the selector at the "advised" stage so the same
// "Revise plan with advice" row can fold it in.
//
// This replaces the AUTOMATIC cross-model review that used to run on every
// drafted plan. That existed because Automatic could put planning on a cheap
// model, making an independent stronger check worth its cost; with the user's
// own model drafting, the honest replacement is asking, not assuming.
//
// The review model is EPHEMERAL: it critiques and disappears. The session pin,
// the workspace store, and the user store are untouched, the footer keeps
// showing the session model, and the revision itself runs back on the pin.
func (s *appState) planReviewWithModel(label, display string) {
	if s.busy() {
		s.sysln("busy — wait for the current task to finish")
		return
	}
	plan := strings.TrimSpace(s.w.sess.LastText())
	if plan == "" {
		s.sysln("no plan to review yet — propose one first.")
		return
	}
	shown := display
	if shown == "" {
		shown = label
	}
	pinBefore := s.w.sess.Pin()
	actx := s.beginPlanSideCall()
	s.sysln("◆ review  " + shown + " is reading the plan…")
	s.startSpinner()
	go func() {
		review, servedBy := s.w.sess.ReviewPlanWith(actx, plan, label)
		commitAsk := s.w.sess.CommitGateNeeded(s.w.ctx) // recheck off the UI thread
		s.rt.Dispatch(func() {
			interrupted := s.endPlanSideCall(actx, commitAsk)
			// Belt and braces: an ephemeral override that leaked into the session
			// pin would be a per-request model switch reappearing by the back
			// door, so say so loudly rather than let it pass.
			if now := s.w.sess.Pin(); now != pinBefore {
				s.sysln("internal: the review changed the session model (" + pinBefore + " → " + now + ") — it must not; please report this")
			}
			if interrupted {
				return // a cancelled review reads as "No issues raised." — never present it
			}
			if servedBy != "" && servedBy != shown {
				s.sysln("  ⎿ reviewed by " + servedBy)
			}
			s.printBlock(review)
			s.SetState(func() {
				s.planAdvice = review
				s.planStage = 1
			})
		})
	}()
}

// planReviseWithAdvice spends a planning turn folding the advisor's review into the plan (the
// agent can research to verify the advice; the advisor can't). The refined plan becomes live.
func (s *appState) planReviseWithAdvice() {
	advice := strings.TrimSpace(s.planAdvice)
	if advice == "" {
		s.sysln("no advisor advice to apply.")
		return
	}
	instruction := "Revise the plan to incorporate this external review, keeping it grounded in the repo " +
		"(you may research to verify its suggestions before adopting them). Note anything you deliberately " +
		"reject and why.\n\n=== REVIEW ===\n" + advice
	s.SetState(func() { s.planChoosing = false; s.clearComposerInput() })
	s.sysln("◆ advisor  folding the review into the plan…")
	s.route(s.sched.Accept(instruction, runtime.GateInput{Internal: true}))
}

func (s *appState) planCancel() {
	s.w.sess.ExitPlan(s.w.ctx, false)
	s.SetState(func() { s.planChoosing = false })
	s.sysln("Plan cancelled.")
	// Nothing else is queued ahead of these on cancel — they start right away.
	s.drainPlanDeferred(runtime.ExitCancel)
}

// planRevise feeds free-text feedback as another planning turn (plan mode is still active).
func (s *appState) planRevise(feedback string) {
	s.SetState(func() {
		s.planChoosing = false
		s.clearComposerInput()
	})
	s.ectx.AppendTextLn([]ui.TextSpan{
		{Text: composerPrompt, Style: s.sty.muted},
		{Text: feedback, Style: s.sty.user},
	})
	s.ectx.AppendString("\n")
	s.lastBlank = true
	s.route(s.sched.Accept(feedback, runtime.GateInput{Internal: true}))
}

// pendingAlwaysStep reports which plan step the user has set to mode=always, so
// it runs instead of being offered. Review wins when both are set: a critique of
// the plan is more specific than general advice, and running both unprompted
// would spend twice on one plan without being asked to.
func (s *appState) pendingAlwaysStep() string {
	if s.planPolicyMode(policy.PlanReview) == policy.ModeAlways {
		return "review"
	}
	if s.planPolicyMode(policy.PlanAdvisor) == policy.ModeAlways {
		return "advisor"
	}
	return ""
}

// runAlwaysStep runs a mode=always plan step. This is not a decision: the user
// said "always", so the only thing being evaluated is their own setting.
func (s *appState) runAlwaysStep(step string) {
	switch step {
	case "review":
		if m := s.planPolicyModel(policy.PlanReview); m != "" {
			s.planReviewWithModel(m, m)
			return
		}
		// always with no model named: fall back to asking, rather than
		// picking one on the user's behalf.
		s.openModelPickerFor("review")
	case "advisor":
		s.planAskAdvisor()
	}
}
