package provider

// bedrock_ops.go — the operations behind `/bedrock` and `memcode bedrock`:
// connect, status, model listing, refresh, routing, disconnect. Shared by the
// TUI and the headless CLI so both say exactly the same thing.

import (
	"context"
	"fmt"
	"os"
	"sort"
	"strings"
	"time"

	"github.com/memcode-ai/memcode/internal/bedrock"
)

// BedrockAttacher is implemented by the lazy provider: a running session can
// gain or lose a Bedrock connection without a restart.
type BedrockAttacher interface {
	AttachBedrock(*bedrock.Manager)
	DetachBedrock(source string)
}

// BedrockConnect authenticates conn, runs discovery, persists the connection
// (profile name, region, routing — never credentials) and returns its
// manager. persist=false validates without saving.
func BedrockConnect(ctx context.Context, conn bedrock.Connection, persist bool) (*bedrock.Manager, error) {
	mgr := BedrockManager(conn)
	if _, err := mgr.Reopen(ctx); err != nil {
		return mgr, err
	}
	if _, err := mgr.Refresh(ctx); err != nil {
		return mgr, fmt.Errorf("authenticated, but model discovery failed: %w", err)
	}
	pctx, pcancel := context.WithTimeout(ctx, 45*time.Second)
	_ = mgr.RefreshPrices(pctx, false) // public list prices; failure leaves usage token-only
	pcancel()
	mgr.CheckAllAccess(ctx, false) // free metadata, no inference; reuses the quotas Refresh just read
	if persist {
		c := mgr.Conn()
		c.FromEnv = false
		if s, err := mgr.Session(ctx); err == nil {
			c.Region = s.Region
		}
		if err := bedrock.Upsert(c); err != nil {
			return mgr, fmt.Errorf("connected, but saving the connection failed: %w", err)
		}
	}
	RefreshBedrockModels(mgr)
	return mgr, nil
}

// BedrockDisconnect removes a persisted connection. A connection that only
// exists because of MEMCODE_USE_BEDROCK in this process cannot be removed
// from disk — the message says so.
func BedrockDisconnect(name string) (string, error) {
	removed, err := bedrock.Remove(name)
	if err != nil {
		return "", err
	}
	if !removed {
		if c, _ := bedrock.Active(); len(c) > 0 {
			for _, x := range c {
				if x.Name == name && x.FromEnv {
					return fmt.Sprintf("%s comes from %s=1 in this shell; unset it to disconnect (nothing was saved)", x.SourceName(), bedrock.EnvUseBedrock), nil
				}
			}
		}
		return "", fmt.Errorf("no saved Bedrock connection named %q", name)
	}
	return fmt.Sprintf("disconnected %s%s (AWS configuration untouched; cached discovery kept under %s)", bedrock.SourcePrefix, name, bedrock.Dir()), nil
}

// BedrockSetRouting changes a saved connection's routing preference.
func BedrockSetRouting(name string, r bedrock.Routing) error {
	conns, err := bedrock.LoadPersisted()
	if err != nil {
		return err
	}
	for _, c := range conns {
		if c.Name == name {
			c.Routing = r
			return bedrock.Upsert(c)
		}
	}
	return fmt.Errorf("no saved Bedrock connection named %q (connect it with /bedrock first)", name)
}

// PickBedrock returns the manager for name, or the only active connection
// when name is "".
func PickBedrock(name string) (*bedrock.Manager, error) {
	mgrs := BedrockManagers()
	if len(mgrs) == 0 {
		return nil, fmt.Errorf("no Bedrock connection — run /bedrock (or `memcode bedrock connect`), or set %s=1 with AWS_PROFILE and AWS_REGION", bedrock.EnvUseBedrock)
	}
	name = strings.TrimPrefix(name, bedrock.SourcePrefix)
	if name == "" {
		if len(mgrs) == 1 {
			return mgrs[0], nil
		}
		var names []string
		for _, m := range mgrs {
			names = append(names, m.Conn().Name)
		}
		return nil, fmt.Errorf("several Bedrock connections (%s) — name one", strings.Join(names, ", "))
	}
	for _, m := range mgrs {
		if m.Conn().Name == name {
			return m, nil
		}
	}
	return nil, fmt.Errorf("no Bedrock connection named %q", name)
}

// BedrockStatus renders the account/credential/catalog/access report.
func BedrockStatus(ctx context.Context, mgr *bedrock.Manager) string {
	c := mgr.Conn()
	var b strings.Builder
	origin := "saved"
	if c.FromEnv {
		origin = bedrock.EnvUseBedrock + "=1 (this process)"
	}
	fmt.Fprintf(&b, "%s — %s\n", c.SourceName(), origin)
	fmt.Fprintf(&b, "  profile   %s\n", c.ProfileLabel())
	s, err := mgr.Session(ctx)
	if err != nil {
		fmt.Fprintf(&b, "  region    %s\n  ✗ credentials: %v\n", orUnknown(c.Region), err)
		return b.String()
	}
	fmt.Fprintf(&b, "  region    %s · routing %s\n", s.Region, c.EffectiveRouting())
	fmt.Fprintf(&b, "  auth      %s", s.Method)
	if s.SourceTag != "" {
		fmt.Fprintf(&b, " (%s)", s.SourceTag)
	}
	b.WriteString("\n")
	if s.Bearer != "" {
		b.WriteString("  account   unverified — a Bedrock API key does not reveal its account or user, so root-user use cannot be detected\n")
	} else {
		fmt.Fprintf(&b, "  account   %s\n  identity  %s\n", s.Identity.Account, s.Identity.ARN)
	}
	if !s.Expires.IsZero() {
		left := time.Until(s.Expires).Round(time.Minute)
		switch {
		case left <= 0:
			fmt.Fprintf(&b, "  expires   EXPIRED — %s\n", bedrock.LoginHint(s.Method, c.Profile))
		case s.Method == bedrock.AuthLogin || s.Method == bedrock.AuthLoginBridge || s.Method == bedrock.AuthSSO || s.Method == bedrock.AuthAssumeRole || s.Method == bedrock.AuthWebIdentity:
			fmt.Fprintf(&b, "  expires   current credentials %s (in %s); renewed automatically while your %s session is valid — when it ends, %s\n",
				s.Expires.Local().Format("15:04 Jan 2"), left, s.Method, bedrock.LoginHint(s.Method, c.Profile))
		default:
			fmt.Fprintf(&b, "  expires   %s (in %s) — then %s\n", s.Expires.Local().Format("15:04 Jan 2"), left, bedrock.LoginHint(s.Method, c.Profile))
		}
	}
	if s.Identity.Root() {
		b.WriteString("  ⚠ signed in as the account ROOT user. Use a least-privilege IAM identity (an IAM Identity Center permission set\n" +
			"    or role limited to bedrock:InvokeModel*, bedrock:List*/Get* and servicequotas:ListServiceQuotas) for day-to-day inference.\n")
	}
	cat := mgr.Catalog()
	if cat == nil {
		b.WriteString("  models    not discovered yet — /bedrock refresh\n")
		return b.String()
	}
	counts := map[bedrock.AccessState]int{}
	agent := 0
	for _, m := range cat.Models {
		counts[mgr.Access(m.ID).State]++
		a := mgr.Access(m.ID)
		if bedrock.AgentReady(bedrock.Effective(m, a.Verified)) {
			agent++
		}
	}
	fmt.Fprintf(&b, "  models    %d discovered (%d agent-capable) · refreshed %s\n", len(cat.Models), agent, ago(cat.FetchedAt))
	var parts []string
	for _, st := range []bedrock.AccessState{bedrock.StateVerified, bedrock.StateUnverified, bedrock.StateDiscovered, bedrock.StateAgreementRequired, bedrock.StateZeroQuota, bedrock.StateRestricted} {
		if n := counts[st]; n > 0 {
			parts = append(parts, fmt.Sprintf("%d %s", n, st.Label()))
		}
	}
	fmt.Fprintf(&b, "  access    %s\n", strings.Join(parts, " · "))
	b.WriteString("            (\"discovered\"/\"unverified\" are not proof of access — /bedrock test <model> runs one tiny inference)\n")
	for _, w := range cat.Warnings {
		fmt.Fprintf(&b, "  ⚠ %s\n", w)
	}
	if pb := mgr.Prices(); pb != nil {
		fmt.Fprintf(&b, "  pricing   %s, %d model cards, fetched %s — estimates at list price (long-context tiers not applied), not your AWS bill\n", pb.SourceLabel(), len(pb.Cards), ago(pb.FetchedAt))
	} else {
		b.WriteString("  pricing   not loaded yet (usage is reported as tokens until it is)\n")
	}
	fmt.Fprintf(&b, "  billing   https://us-east-1.console.aws.amazon.com/billing/home#/bills · credits: https://us-east-1.console.aws.amazon.com/billing/home#/credits\n")
	return b.String()
}

func ago(t time.Time) string {
	if t.IsZero() {
		return "never"
	}
	d := time.Since(t).Round(time.Minute)
	if d < time.Minute {
		return "just now"
	}
	return d.String() + " ago"
}

// BedrockModelRow is one row of the model listing.
type BedrockModelRow struct {
	ID, Name, Provider, Route, Target, State, Caps string
	AgentReady                                     bool
	Catalog                                        bool
}

// BedrockModels lists the connection's models with route, access state and
// established capabilities. filter matches id/name/provider substrings.
func BedrockModels(ctx context.Context, mgr *bedrock.Manager, filter string) ([]BedrockModelRow, error) {
	cat := mgr.Catalog()
	if cat == nil {
		var err error
		if cat, err = mgr.EnsureCatalog(ctx); err != nil {
			return nil, err
		}
	}
	f := strings.ToLower(filter)
	var rows []BedrockModelRow
	for _, m := range cat.Models {
		if f != "" && !strings.Contains(strings.ToLower(m.ID+" "+m.Name+" "+m.Provider), f) {
			continue
		}
		a := mgr.Access(m.ID)
		capb := bedrock.Effective(m, a.Verified)
		row := BedrockModelRow{ID: m.ID, Name: m.Name, Provider: m.Provider, State: a.State.Label(), AgentReady: bedrock.AgentReady(capb), Catalog: m.CatalogID != ""}
		if rc, err := bedrock.Choose(m, mgr.Conn()); err == nil {
			row.Route, row.Target = rc.Route.String(), rc.Target.InvocationID
		} else {
			row.Route = "no route under current routing"
		}
		var cs []string
		switch capb.Tools {
		case bedrock.Yes:
			cs = append(cs, "tools")
		case bedrock.No:
			cs = append(cs, "no tools")
		default:
			cs = append(cs, "tools unknown")
		}
		if capb.Reasoning == bedrock.Yes {
			cs = append(cs, "reasoning")
		}
		if capb.CachePoints == bedrock.Yes {
			cs = append(cs, "caching")
		}
		if m.Vision() {
			cs = append(cs, "vision")
		}
		if m.Lifecycle == "LEGACY" {
			cs = append(cs, "legacy")
		}
		row.Caps = strings.Join(cs, ", ")
		rows = append(rows, row)
	}
	sort.SliceStable(rows, func(i, j int) bool {
		if rows[i].AgentReady != rows[j].AgentReady {
			return rows[i].AgentReady
		}
		return false
	})
	return rows, nil
}

// RenderBedrockModels formats rows as an aligned table.
func RenderBedrockModels(rows []BedrockModelRow) string {
	if len(rows) == 0 {
		return "no matching Bedrock models"
	}
	var b strings.Builder
	for _, r := range rows {
		mark := " "
		if r.AgentReady {
			mark = "●"
		}
		fmt.Fprintf(&b, "%s %-42s %-22s %-22s %s\n    %s · %s\n", mark, r.ID, trunc(r.Name, 22), r.State, r.Caps, r.Route, r.Target)
	}
	b.WriteString("● = can drive an agent. Select with /model <id> <source>; /bedrock test <id> verifies access with one tiny request.")
	return b.String()
}

func trunc(s string, n int) string {
	if len([]rune(s)) <= n {
		return s
	}
	return string([]rune(s)[:n-1]) + "…"
}

// BedrockDefaultConnection proposes a connection from the environment and the
// AWS config: AWS_PROFILE (else a single profile, else "default"), its region
// (else AWS_REGION, else us-east-1 is NOT guessed — "" asks the user).
func BedrockDefaultConnection(ctx context.Context) (bedrock.Connection, []bedrock.ProfileInfo) {
	profiles := bedrock.ListProfiles(ctx)
	profile := strings.TrimSpace(os.Getenv("AWS_PROFILE"))
	if profile == "" && len(profiles) == 1 {
		profile = profiles[0].Name
	}
	region := strings.TrimSpace(os.Getenv("AWS_REGION"))
	if region == "" {
		region = strings.TrimSpace(os.Getenv("AWS_DEFAULT_REGION"))
	}
	for _, p := range profiles {
		if p.Name == profile && region == "" {
			region = p.Region
		}
	}
	existing, _ := bedrock.LoadPersisted()
	name := bedrock.DefaultName(profile, region, existing)
	if profile == "default" {
		profile = "" // the default chain resolves [default] itself
	}
	return bedrock.Connection{Name: name, Profile: profile, Region: region}, profiles
}

// BedrockRegions are offered when a profile names no region.
var BedrockRegions = []string{"us-east-1", "us-west-2", "us-east-2", "eu-central-1", "eu-west-1", "eu-west-3", "eu-north-1", "ap-northeast-1", "ap-southeast-2", "ap-south-1", "ca-central-1", "sa-east-1"}

// BedrockPin binds model to one exact invocation target (an inference
// profile ID or ARN, a foundation-model ID, or a bedrock-mantle model ID) on
// the saved connection name. target "" removes the pin. The target must be
// one discovery listed for that model — a pin is never guessed.
func BedrockPin(mgr *bedrock.Manager, model, target string) (string, error) {
	cat := mgr.Catalog()
	if cat == nil {
		return "", fmt.Errorf("no Bedrock catalog yet — run /bedrock refresh first")
	}
	bm, ok := cat.Lookup(model)
	if !ok {
		return "", fmt.Errorf("%s was not discovered on %s", model, mgr.SourceName())
	}
	conns, err := bedrock.LoadPersisted()
	if err != nil {
		return "", err
	}
	var conn *bedrock.Connection
	for i := range conns {
		if conns[i].Name == mgr.Conn().Name {
			conn = &conns[i]
		}
	}
	if conn == nil {
		return "", fmt.Errorf("pins live on saved connections; save %s first with `memcode bedrock connect`", mgr.SourceName())
	}
	if target == "" {
		delete(conn.Targets, bm.ID)
		return fmt.Sprintf("%s: pin removed — routing %s chooses the target again", bm.Name, conn.EffectiveRouting()), bedrock.Upsert(*conn)
	}
	var known []string
	for _, t := range bm.Targets {
		known = append(known, t.InvocationID+" ("+string(t.Endpoint)+", "+string(t.Routing())+")")
	}
	cur := conn.Targets[bm.ID]
	if target == "?" {
		head := bm.Name + " targets on " + mgr.SourceName()
		if cur != "" {
			head += " (pinned: " + cur + ")"
		}
		return head + ":\n  " + strings.Join(known, "\n  "), nil
	}
	trial := *conn
	trial.Targets = map[string]string{bm.ID: target}
	rc, err := bedrock.Choose(bm, trial)
	if err != nil {
		return "", fmt.Errorf("%q is not a discovered target for %s; choose one of:\n  %s", target, bm.Name, strings.Join(known, "\n  "))
	}
	if conn.Targets == nil {
		conn.Targets = map[string]string{}
	}
	conn.Targets[bm.ID] = target
	if err := bedrock.Upsert(*conn); err != nil {
		return "", err
	}
	return fmt.Sprintf("%s pinned → %s via %s", bm.Name, target, rc.Route), nil
}

// BedrockSetLimit overrides (or, with "clear", removes) a model's context
// window / max output on a saved connection. args: "window=N", "output=N",
// "clear". The override wins over every other limit source and is shown as
// such; use it when AWS documents a limit memcode does not know.
func BedrockSetLimit(mgr *bedrock.Manager, model string, args []string) (string, error) {
	bm, ok := mgr.Catalog().Lookup(model)
	if !ok {
		return "", fmt.Errorf("%s was not discovered on %s", model, mgr.SourceName())
	}
	var l bedrock.Limit
	for _, a := range args {
		k, v, _ := strings.Cut(strings.ToLower(a), "=")
		n := 0
		if v != "" {
			if _, err := fmt.Sscanf(v, "%d", &n); err != nil || n <= 0 {
				return "", fmt.Errorf("%s: want a positive number of tokens", a)
			}
		}
		switch k {
		case "window", "context":
			l.Window = n
		case "output", "max_output", "max-output":
			l.MaxOutput = n
		case "clear":
		default:
			return "", fmt.Errorf("unknown setting %q — use window=N, output=N or clear", a)
		}
	}
	if err := bedrock.SetLimit(mgr.Conn().Name, bm.ID, l); err != nil {
		return "", err
	}
	if l == (bedrock.Limit{}) {
		return fmt.Sprintf("%s: limit override removed", bm.Name), nil
	}
	return fmt.Sprintf("%s: limits overridden (window %d, max output %d; 0 = not overridden)", bm.Name, l.Window, l.MaxOutput), nil
}
