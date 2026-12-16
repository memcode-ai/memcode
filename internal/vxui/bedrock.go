package vxui

// bedrock.go — the /bedrock management interface: connect an AWS account
// (profiles, auth methods and regions detected from the existing AWS config),
// status, model listing, refresh, explicit inference tests, routing and
// disconnect. Bedrock is a credential source: models are still chosen with
// /model; this command manages the connection.

import (
	"context"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/memcode-ai/vaxis"
	"github.com/memcode-ai/vaxis/ui"

	"github.com/memcode-ai/memcode/internal/bedrock"
	"github.com/memcode-ai/memcode/internal/provider"
)

// bedrockPick is the generic list modal /bedrock uses for its choices.
type bedrockPick struct {
	title  string
	rows   []choice
	nav    listNav // windowed + searchable like every picker
	onPick func(i int)
}

// visible returns the indexes of rows matching the search.
func (p *bedrockPick) visible() []int {
	q := strings.ToLower(strings.TrimSpace(p.nav.filter))
	out := make([]int, 0, len(p.rows))
	for i, r := range p.rows {
		if q == "" || strings.Contains(strings.ToLower(r.label), q) {
			out = append(out, i)
		}
	}
	return out
}

const bedrockUsage = "usage: /bedrock [status|models [filter]|refresh|test <model>|routing <global|geo|in-region|application>|pin <model> [id]|unpin <model>|limit <model> window=N|connect|disconnect] [connection]"

func (s *appState) bedrockSlash(args string) {
	f := strings.Fields(args)
	sub := ""
	if len(f) > 0 {
		sub = strings.ToLower(f[0])
		f = f[1:]
	}
	arg := func(i int) string {
		if i < len(f) {
			return f[i]
		}
		return ""
	}
	switch sub {
	case "":
		s.bedrockMenu()
	case "connect", "add":
		s.bedrockConnectFlow()
	case "status":
		s.runAsyncAs("checking Bedrock", func(ctx context.Context) string {
			return s.bedrockEach(ctx, arg(0), provider.BedrockStatus)
		})
	case "models", "list":
		s.runAsyncAs("listing Bedrock models", func(ctx context.Context) string {
			mgr, err := provider.PickBedrock(arg(1))
			if err != nil {
				return "✗ " + err.Error()
			}
			rows, err := provider.BedrockModels(ctx, mgr, arg(0))
			if err != nil {
				return "✗ " + err.Error()
			}
			return provider.RenderBedrockModels(rows)
		})
	case "refresh":
		s.runAsyncAs("refreshing Bedrock discovery", func(ctx context.Context) string {
			return s.bedrockRefresh(ctx, arg(0))
		})
	case "test":
		if arg(0) == "" {
			s.bedrockTestPicker(arg(1))
			return
		}
		s.runAsyncAs("testing "+arg(0)+" on Bedrock", func(ctx context.Context) string {
			return bedrockTest(ctx, arg(0), arg(1))
		})
	case "routing":
		r, ok := bedrock.ParseRouting(arg(0))
		if arg(0) == "" || !ok {
			s.sysln("usage: /bedrock routing <global|geo|in-region|application> [connection]\n  global = cross-Region worldwide (preferred, falls back to narrower); geo = stay in the region's geography; in-region = no cross-Region routing; application = only your application inference profiles")
			return
		}
		mgr, err := provider.PickBedrock(arg(1))
		if err != nil {
			s.sysln("✗ " + err.Error())
			return
		}
		if err := provider.BedrockSetRouting(mgr.Conn().Name, r); err != nil {
			s.sysln("✗ " + err.Error())
			return
		}
		s.bedrockReattach(mgr.Conn().Name)
		s.sysln(fmt.Sprintf("%s routing → %s. Existing model selections keep their bound target and refuse if it would change; pick the model again with /model to re-bind.", mgr.SourceName(), r))
	case "pin", "unpin":
		if arg(0) == "" {
			s.sysln("usage: /bedrock pin <model> [invocation-id] [connection]   (no id lists the discovered targets)\n       /bedrock unpin <model> [connection]")
			return
		}
		target, connArg := arg(1), arg(2)
		if sub == "unpin" {
			target, connArg = "", arg(1)
		} else if target == "" {
			target = "?"
		}
		mgr, err := provider.PickBedrock(connArg)
		if err != nil {
			s.sysln("✗ " + err.Error())
			return
		}
		msg, err := provider.BedrockPin(mgr, arg(0), target)
		if err != nil {
			s.sysln("✗ " + err.Error())
			return
		}
		s.bedrockReattach(mgr.Conn().Name)
		s.sysln(msg + ". Existing selections keep their bound target; pick the model again with /model to re-bind.")
	case "limit", "limits":
		if arg(0) == "" || arg(1) == "" {
			s.sysln("usage: /bedrock limit <model> window=N [output=N] | /bedrock limit <model> clear   (overrides the context window / max output memcode assumes)")
			return
		}
		mgr, err := provider.PickBedrock("")
		if err != nil {
			s.sysln("✗ " + err.Error())
			return
		}
		msg, err := provider.BedrockSetLimit(mgr, arg(0), f[1:])
		if err != nil {
			s.sysln("✗ " + err.Error())
			return
		}
		s.bedrockReattach(mgr.Conn().Name)
		s.sysln(msg)
	case "disconnect", "remove":
		mgr, err := provider.PickBedrock(arg(0))
		if err != nil {
			s.sysln("✗ " + err.Error())
			return
		}
		name := mgr.Conn().Name
		msg, err := provider.BedrockDisconnect(name)
		if err != nil {
			s.sysln("✗ " + err.Error())
			return
		}
		if !mgr.Conn().FromEnv {
			s.w.sess.DetachBedrock(mgr.SourceName())
		}
		s.sysln(msg)
	default:
		s.sysln(bedrockUsage)
	}
}

// bedrockEach runs fn for the named connection, or every active one.
func (s *appState) bedrockEach(ctx context.Context, name string, fn func(context.Context, *bedrock.Manager) string) string {
	if name != "" {
		mgr, err := provider.PickBedrock(name)
		if err != nil {
			return "✗ " + err.Error()
		}
		return fn(ctx, mgr)
	}
	mgrs := provider.BedrockManagers()
	if len(mgrs) == 0 {
		return "No Bedrock connection. Run /bedrock to connect an AWS account (your existing AWS profiles are detected), or start memcode with " + bedrock.EnvUseBedrock + "=1 AWS_PROFILE=… AWS_REGION=…"
	}
	var out []string
	for _, m := range mgrs {
		out = append(out, fn(ctx, m))
	}
	return strings.Join(out, "\n")
}

func (s *appState) bedrockRefresh(ctx context.Context, name string) string {
	return s.bedrockEach(ctx, name, func(ctx context.Context, mgr *bedrock.Manager) string {
		before := 0
		if c := mgr.Catalog(); c != nil {
			before = len(c.Models)
		}
		if _, err := mgr.Reopen(ctx); err != nil {
			return "✗ " + mgr.SourceName() + ": " + err.Error()
		}
		cat, err := mgr.Refresh(ctx)
		if err != nil {
			kept := ""
			if cat != nil {
				kept = fmt.Sprintf(" — keeping the last good catalog (%d models, %s)", len(cat.Models), cat.FetchedAt.Local().Format("Jan 2 15:04"))
			}
			return "✗ " + mgr.SourceName() + ": discovery failed: " + err.Error() + kept
		}
		perr := mgr.RefreshPrices(ctx, true)
		mgr.CheckAllAccess(ctx, false) // Refresh just re-read the quotas
		provider.RefreshBedrockModels(mgr)
		msg := fmt.Sprintf("✓ %s: %d models (was %d)", mgr.SourceName(), len(cat.Models), before)
		for _, w := range cat.Warnings {
			msg += "\n  ⚠ " + w
		}
		if perr != nil {
			msg += "\n  ⚠ pricing refresh failed (previous prices kept): " + perr.Error()
		}
		return msg
	})
}

func bedrockTest(ctx context.Context, model, conn string) string {
	mgr, err := provider.PickBedrock(conn)
	if err != nil {
		return "✗ " + err.Error()
	}
	if cm, ok := lookupBedrockModel(mgr, model); ok {
		model = cm
	}
	p := provider.BedrockTest(ctx, mgr, model)
	if p.Err != nil && p.Model == "" {
		return "✗ " + model + ": " + p.Err.Error()
	}
	return p.String()
}

// lookupBedrockModel accepts a catalog label (opus) or a Bedrock id.
func lookupBedrockModel(mgr *bedrock.Manager, model string) (string, bool) {
	if mgr.Serves(model) {
		return model, true
	}
	if c := mgr.Catalog(); c != nil {
		l := strings.ToLower(model)
		for _, m := range c.Models {
			if strings.ToLower(m.Name) == l {
				return m.ID, true
			}
		}
	}
	return "", false
}

// bedrockReattach rebuilds a connection's manager after its saved config
// changed, so the running session uses the new settings.
func (s *appState) bedrockReattach(name string) {
	conns, _ := bedrock.Active()
	for _, c := range conns {
		if c.Name == name {
			mgr := provider.BedrockManager(c)
			mgr.Prime() // the last good catalog, at once; sign-in and any due refresh follow in the background
			s.w.sess.AttachBedrock(mgr)
			ctx, cancel := context.WithTimeout(s.w.ctx, 2*time.Minute)
			mgr.StartAsync(ctx, cancel)
		}
	}
}

// bedrockMenu: connect when nothing is connected; otherwise the management menu.
func (s *appState) bedrockMenu() {
	mgrs := provider.BedrockManagers()
	if len(mgrs) == 0 {
		s.bedrockConnectFlow()
		return
	}
	type action struct {
		label, desc string
		run         func()
	}
	var acts []action
	for _, m := range mgrs {
		m := m
		c := m.Conn()
		state := "connected"
		if err := m.LastError(); err != nil {
			state = "credentials need attention"
		}
		acts = append(acts,
			action{"Status · " + c.SourceName(), fmt.Sprintf("%s · %s · %s", c.ProfileLabel(), c.Region, state), func() {
				s.runAsyncAs("checking Bedrock", func(ctx context.Context) string { return provider.BedrockStatus(ctx, m) })
			}},
			action{"Models · " + c.SourceName(), "what this account can run, with access state and route", func() {
				s.runAsyncAs("listing Bedrock models", func(ctx context.Context) string {
					rows, err := provider.BedrockModels(ctx, m, "")
					if err != nil {
						return "✗ " + err.Error()
					}
					return provider.RenderBedrockModels(rows)
				})
			}},
			action{"Test a model · " + c.SourceName(), "one tiny inference to verify access and tool use", func() { s.bedrockTestPicker(c.Name) }},
			action{"Refresh discovery · " + c.SourceName(), "re-list models, profiles, quotas and prices", func() {
				s.runAsyncAs("refreshing Bedrock discovery", func(ctx context.Context) string { return s.bedrockRefresh(ctx, c.Name) })
			}},
			action{"Routing · " + c.SourceName(), "now " + string(c.EffectiveRouting()), func() { s.bedrockRoutingPicker(c.Name) }},
		)
		if !c.FromEnv {
			acts = append(acts, action{"Disconnect · " + c.SourceName(), "forget this connection (AWS config untouched)", func() { s.bedrockSlash("disconnect " + c.Name) }})
		}
	}
	acts = append(acts, action{"Connect another AWS account or region", "", s.bedrockConnectFlow})
	rows := make([]choice, len(acts))
	for i, a := range acts {
		rows[i] = choice{label: a.label, desc: a.desc}
	}
	s.openBedrockPick("Amazon Bedrock", rows, 0, func(i int) { acts[i].run() })
}

func (s *appState) bedrockRoutingPicker(name string) {
	opts := []struct {
		r    bedrock.Routing
		desc string
	}{
		{bedrock.RoutingGlobal, "cross-Region worldwide where offered (often cheaper, more headroom); falls back to geo, then in-region"},
		{bedrock.RoutingGeo, "stay within the region's geography (data residency); never global"},
		{bedrock.RoutingInRegion, "process only in the selected region; models offered only through profiles become unavailable"},
		{bedrock.RoutingApplication, "only your application inference profiles"},
	}
	rows := make([]choice, len(opts))
	for i, o := range opts {
		rows[i] = choice{label: string(o.r), desc: o.desc}
	}
	s.openBedrockPick("Bedrock routing for "+bedrock.SourcePrefix+name, rows, 0, func(i int) {
		s.bedrockSlash("routing " + string(opts[i].r) + " " + name)
	})
}

func (s *appState) bedrockTestPicker(conn string) {
	mgr, err := provider.PickBedrock(conn)
	if err != nil {
		s.sysln("✗ " + err.Error())
		return
	}
	s.runAsyncAs("loading Bedrock models", func(ctx context.Context) string {
		rows, err := provider.BedrockModels(ctx, mgr, "")
		if err != nil {
			return "✗ " + err.Error()
		}
		ch := make([]choice, len(rows))
		for i, r := range rows {
			ch[i] = choice{label: r.ID, desc: r.State + " · " + r.Caps}
		}
		s.rt.Dispatch(func() {
			s.openBedrockPick("Test which model on "+mgr.SourceName()+"? (one request, ≤256 output tokens)", ch, 0, func(i int) {
				id := rows[i].ID
				s.runAsyncAs("testing "+id+" on Bedrock", func(ctx context.Context) string { return bedrockTest(ctx, id, mgr.Conn().Name) })
			})
		})
		return ""
	})
}

// bedrockConnectFlow: profile → region → connect. A profile that already
// names a region connects after one selection.
func (s *appState) bedrockConnectFlow() {
	ctx := s.w.ctx
	proposed, profiles := provider.BedrockDefaultConnection(ctx)
	type opt struct {
		profile, region string
		method          bedrock.AuthMethod
	}
	var opts []opt
	rows := []choice{}
	sel := 0
	for _, p := range profiles {
		if p.Name == proposed.Profile || (proposed.Profile == "" && p.Name == "default") {
			sel = len(opts)
		}
		desc := string(p.Method)
		if p.Region != "" {
			desc += " · " + p.Region
		}
		opts = append(opts, opt{profile: p.Name, region: p.Region, method: p.Method})
		rows = append(rows, choice{label: p.Name, desc: desc})
	}
	opts = append(opts, opt{profile: ""})
	rows = append(rows, choice{label: "environment / default chain", desc: "AWS_ACCESS_KEY_ID…, container or instance role"})
	keyAt := -1
	if strings.TrimSpace(os.Getenv(bedrock.EnvBearerToken)) != "" {
		keyAt = len(opts)
		opts = append(opts, opt{profile: ""})
		rows = append(rows, choice{label: "Bedrock API key", desc: "the key in AWS_BEARER_TOKEN_BEDROCK · account not verifiable"})
	}
	if len(profiles) == 0 {
		sel = 0
	}
	s.openBedrockPick("Connect Amazon Bedrock — which AWS profile?", rows, sel, func(i int) {
		o := opts[i]
		region := o.region
		if region == "" && o.profile == proposed.Profile {
			region = proposed.Region
		}
		connect := func(region string) {
			existing, _ := bedrock.LoadPersisted()
			profile := o.profile
			if profile == "default" {
				profile = ""
			}
			c := bedrock.Connection{Name: bedrock.DefaultName(o.profile, region, existing), Profile: profile, Region: region}
			if i == keyAt {
				c.Auth, c.Name = bedrock.AuthKindBearer, bedrock.DefaultName("bedrock-key", region, existing)
			}
			label := "connecting Bedrock (" + c.ProfileLabel() + ", " + region + ")"
			pending := provider.BedrockManager(c)
			s.SetState(func() { s.brConnecting = pending })
			s.runAsyncAs(label, func(ctx context.Context) string {
				defer s.rt.Dispatch(func() { s.SetState(func() { s.brConnecting = nil }) })
				mgr, err := provider.BedrockConnect(ctx, c, true)
				if err != nil {
					if ctx.Err() != nil {
						return "Bedrock connect cancelled — nothing was saved"
					}
					return "✗ " + err.Error()
				}
				s.w.sess.AttachBedrock(mgr)
				return "✓ connected " + mgr.SourceName() + "\n" + provider.BedrockStatus(ctx, mgr) +
					"\nModels from this account now appear in /model (Claude and other catalog models gain the source " + mgr.SourceName() + ")."
			})
		}
		if region != "" {
			connect(region)
			return
		}
		rr := make([]choice, len(provider.BedrockRegions))
		for j, r := range provider.BedrockRegions {
			rr[j] = choice{label: r}
		}
		s.openBedrockPick("Region for "+o.profile, rr, 0, func(j int) { connect(provider.BedrockRegions[j]) })
	})
}

func (s *appState) openBedrockPick(title string, rows []choice, sel int, onPick func(int)) {
	s.SetState(func() {
		s.brPick = &bedrockPick{title: title, rows: rows, nav: listNav{sel: sel}, onPick: onPick}
	})
}

// handleBedrockKey drives the /bedrock list modal. Owns the keyboard.
func (s *appState) handleBedrockKey(key vaxis.Key) ui.EventResult {
	p := s.brPick
	vis := p.visible()
	switch key.String() {
	case "Enter":
		if len(vis) == 0 {
			return ui.EventHandled
		}
		i := vis[min(p.nav.sel, len(vis)-1)]
		s.SetState(func() { s.brPick = nil })
		p.onPick(i)
		return ui.EventHandled
	case "Escape":
		if p.nav.filter != "" {
			s.SetState(func() { p.nav.clear() })
		} else {
			s.SetState(func() { s.brPick = nil })
		}
		return ui.EventHandled
	}
	nav := p.nav
	nav.key(key, len(vis), pickerRows(s.height))
	s.SetState(func() { p.nav = nav })
	return ui.EventHandled
}

func (s *appState) bedrockPickerView() ui.Widget {
	p := s.brPick
	vis := p.visible()
	n := len(vis)
	rows := []ui.Widget{ui.RichText{Spans: []ui.TextSpan{{Text: p.title, Style: s.sty.brand}}}}
	top, end := p.nav.window(n, pickerRows(s.height))
	opts := make([]choice, 0, end-top)
	for _, i := range vis[top:end] {
		opts = append(opts, p.rows[i])
	}
	rows = append(rows, s.optionList(opts, min(p.nav.sel, max(0, n-1))-top, false)...)
	status := "type to search"
	if p.nav.filter != "" {
		status = "search: " + p.nav.filter + "▏"
	}
	if pos := p.nav.position(n); pos != "" {
		status += " · " + pos
	} else {
		status += " · no match"
	}
	rows = append(rows, ui.RichText{Spans: []ui.TextSpan{{Text: status, Style: s.sty.muted}}}, s.hintRow("↑↓ PgUp/PgDn · Enter · Esc cancel"))
	return s.card(rows...)
}

// bedrockChanged runs on the UI thread after a Bedrock connection's status,
// catalog or access state changed: the footer re-renders, and an open session
// model picker swaps to the new rows in one step, keeping the highlighted
// model when it still exists.
func (s *appState) bedrockChanged() {
	if m := s.brConnecting; m != nil && s.asyncLabel != "" {
		if st := m.Status(); st.Phase != bedrock.PhaseIdle && st.Phase != bedrock.PhaseReady {
			s.SetState(func() { s.asyncLabel = "connecting Bedrock · " + st.String() })
		}
	}
	if !s.modelPicking || s.modelTyping {
		s.SetState(func() {})
		return
	}
	fresh := s.selectorEntries(provider.CachedPins(), s.modelPickPurpose)
	if sameEntries(fresh, s.modelEntries) {
		s.SetState(func() {})
		return
	}
	s.SetState(func() { s.replaceModelEntries(fresh) })
}
