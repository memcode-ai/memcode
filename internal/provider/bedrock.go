package provider

// bedrock.go — Amazon Bedrock as a CREDENTIAL SOURCE. A Bedrock connection
// ("bedrock:<name>": one AWS account, region and principal) serves every
// model its discovery found, through the highest-fidelity transport the
// capability registry establishes for that model:
//
//   Claude                 → Anthropic Messages (InvokeModel, the shared anthropic adapter)
//   OpenAI GPT             → Responses (bedrock-runtime /openai/v1, the shared openai adapter)
//   other agent models     → ConverseStream (providers/converse)
//   mantle-only / fallback → Chat Completions (providers/compat on bedrock-mantle)
//
// Catalog models keep one canonical entry (claude-opus-5-5 is the same model
// whether Anthropic or Bedrock serves it); Bedrock-only models are registered
// dynamically under vendor "bedrock". A binding to a Bedrock source captures
// the AWS account, principal, region/endpoint (destination) and exact
// invocation id (wire model): any change refuses the request, nothing falls
// back to another source or payer. Provider-hosted tools are never enabled.

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/aws/aws-sdk-go-v2/service/bedrockruntime"
	"github.com/aws/smithy-go/auth/bearer"

	"github.com/memcode-ai/memcode/catalog"
	"github.com/memcode-ai/memcode/internal/bedrock"
	"github.com/memcode-ai/memcode/internal/providers/anthropic"
	compat "github.com/memcode-ai/memcode/internal/providers/compat"
	"github.com/memcode-ai/memcode/internal/providers/converse"
	"github.com/memcode-ai/memcode/internal/providers/openai"
	"github.com/memcode-ai/memcode/internal/providers/provcore"
	"github.com/memcode-ai/memcode/internal/wire"
)

// bedrockManagers holds the live manager per connection name so the
// provider, the /bedrock UI and the CLI share one session/catalog/access state.
var bedrockManagers struct {
	sync.Mutex
	m map[string]*bedrock.Manager
}

// BedrockManager returns (creating if needed) the shared manager for conn.
// A changed connection (profile/region/routing/pins) replaces the manager.
func BedrockManager(conn bedrock.Connection) *bedrock.Manager {
	bedrockManagers.Lock()
	defer bedrockManagers.Unlock()
	if bedrockManagers.m == nil {
		bedrockManagers.m = map[string]*bedrock.Manager{}
	}
	if m, ok := bedrockManagers.m[conn.Name]; ok && sameConn(m.Conn(), conn) {
		return m
	}
	m := newBedrockManager(conn)
	m.Subscribe(func() {
		registerBedrockModels(m) // one atomic replacement of this connection's dynamic models
		notifyBedrockChange()
	})
	bedrockManagers.m[conn.Name] = m
	return m
}

// bedrockIdentityNote is the connection's footer caution ("root",
// "unverified"), from memory only.
func bedrockIdentityNote(source string) string {
	bedrockManagers.Lock()
	m := bedrockManagers.m[bedrock.ConnectionName(source)]
	bedrockManagers.Unlock()
	if m == nil {
		return ""
	}
	return m.IdentityNote()
}

// bedrockListeners are UI callbacks run when any connection's status,
// catalog or access state changes (the TUI re-renders its footer and swaps an
// open model picker's rows in one step).
var bedrockListeners struct {
	sync.Mutex
	fns []func()
}

// OnBedrockChange registers fn to run after any Bedrock connection changes.
func OnBedrockChange(fn func()) {
	bedrockListeners.Lock()
	bedrockListeners.fns = append(bedrockListeners.fns, fn)
	bedrockListeners.Unlock()
}

func notifyBedrockChange() {
	bedrockListeners.Lock()
	fns := append([]func(){}, bedrockListeners.fns...)
	bedrockListeners.Unlock()
	for _, fn := range fns {
		fn()
	}
}

// BedrockStatusLine summarizes background work across connections for the
// footer: "" when every connection is idle/ready.
func BedrockStatusLine() (string, bool) {
	var busy, failed []string
	bedrockManagers.Lock()
	mgrs := make([]*bedrock.Manager, 0, len(bedrockManagers.m))
	for _, m := range bedrockManagers.m {
		mgrs = append(mgrs, m)
	}
	bedrockManagers.Unlock()
	sort.Slice(mgrs, func(i, j int) bool { return mgrs[i].SourceName() < mgrs[j].SourceName() })
	for _, m := range mgrs { // in memory only: the footer calls this on every render
		st := m.Status()
		switch {
		case st.Busy():
			busy = append(busy, st.String())
		case st.Phase == bedrock.PhaseError && m.Catalog() == nil:
			failed = append(failed, m.SourceName())
		}
	}
	switch {
	case len(busy) == 1:
		return "bedrock " + busy[0], false
	case len(busy) > 1:
		return fmt.Sprintf("bedrock: %d connections updating", len(busy)), false
	case len(failed) > 0:
		return "bedrock: sign-in needed (/bedrock status)", true
	}
	return "", false
}

// newBedrockManager is a test seam.
var newBedrockManager = bedrock.NewManager

func sameConn(a, b bedrock.Connection) bool {
	if a.Profile != b.Profile || a.Region != b.Region || a.EffectiveRouting() != b.EffectiveRouting() || len(a.Targets) != len(b.Targets) {
		return false
	}
	for k, v := range a.Targets {
		if b.Targets[k] != v {
			return false
		}
	}
	return true
}

// SelectableSources narrows a model's serving sources to those the default
// selector should offer: a Bedrock connection only when this account can use
// the model (verified, or available per the free metadata check). Other
// sources pass through. Resolution and explicit /model <model> <source>
// still see every serving source; this only decides what the picker lists.
func SelectableSources(srcs []string, model string) []string {
	out := make([]string, 0, len(srcs))
	for _, s := range srcs {
		if name, ok := strings.CutPrefix(s, bedrock.SourcePrefix); ok {
			bedrockManagers.Lock()
			mgr := bedrockManagers.m[name]
			bedrockManagers.Unlock()
			if mgr != nil && !mgr.Selectable(model) {
				continue
			}
		}
		out = append(out, s)
	}
	return out
}

// BedrockManagers lists the managers of this process's attached connections.
func BedrockManagers() []*bedrock.Manager {
	conns, _ := bedrock.Active()
	out := make([]*bedrock.Manager, 0, len(conns))
	for _, c := range conns {
		out = append(out, BedrockManager(c))
	}
	return out
}

// bedrockStartTimeout bounds one connection's background start-up pass
// (sign-in, discovery when the cache is missing or stale, prices).
var bedrockStartTimeout = 2 * time.Minute

// buildBedrockSources attaches every active Bedrock connection without any
// network on the calling goroutine: each connection's last good catalog is
// loaded from disk at once, and sign-in plus any due refresh run in the
// background. A connection whose credentials fail still attaches (bindings to
// it then fail with the credential remedy instead of the source vanishing).
func buildBedrockSources() []credSource {
	conns, err := bedrock.Active()
	if err != nil && len(conns) == 0 {
		return nil
	}
	var out []credSource
	for _, c := range conns {
		mgr := BedrockManager(c)
		mgr.Prime()
		ctx, cancel := context.WithTimeout(context.Background(), bedrockStartTimeout)
		mgr.StartAsync(ctx, cancel)
		out = append(out, bedrockSource(mgr))
	}
	return out
}

func bedrockSource(mgr *bedrock.Manager) credSource {
	registerBedrockModels(mgr)
	bc := mgr.Conn()
	ep := Endpoint{Name: bc.SourceName(), BaseURL: bedrock.RuntimeBase(bc.Region)}
	rt := &bedrockTurn{mgr: mgr, adapters: map[string]nativeProvider{}}
	return credSource{vendor: bedrock.DynamicVendor, kind: sourceBedrock, ep: ep, br: mgr,
		c: &conn{turn: rt, ep: &ep, br: mgr}}
}

// registerBedrockModels publishes the connection's catalog-unknown models.
func registerBedrockModels(mgr *bedrock.Manager) {
	catalog.RegisterDynamic(mgr.SourceName(), mgr.DynamicModels())
}

// AttachBedrock attaches (or replaces) a Bedrock connection in a running
// session — the /bedrock connect path. Existing bindings to a replaced
// connection keep their captured identity and refuse if it changed.
func (l *Lazy) AttachBedrock(mgr *bedrock.Manager) {
	cs := bedrockSource(mgr)
	for {
		old := l.sources.Load()
		var next []credSource
		if old != nil {
			for _, s := range *old {
				if s.name() != cs.name() {
					next = append(next, s)
				}
			}
		}
		next = append(next, cs)
		if l.sources.CompareAndSwap(old, &next) {
			return
		}
	}
}

// DetachBedrock removes a Bedrock connection from the running session.
func (l *Lazy) DetachBedrock(source string) {
	catalog.UnregisterDynamic(source)
	bedrockManagers.Lock()
	delete(bedrockManagers.m, strings.TrimPrefix(source, bedrock.SourcePrefix))
	bedrockManagers.Unlock()
	for {
		old := l.sources.Load()
		if old == nil {
			return
		}
		var next []credSource
		for _, s := range *old {
			if s.name() != source {
				next = append(next, s)
			}
		}
		if l.sources.CompareAndSwap(old, &next) {
			return
		}
	}
}

// RefreshBedrockModels re-publishes dynamic models after a refresh/test.
func RefreshBedrockModels(mgr *bedrock.Manager) { registerBedrockModels(mgr) }

// bedrockResolveTimeout bounds the (normally network-free) per-request resolve.
const bedrockResolveTimeout = 15 * time.Second

// bedrockTarget resolves a Bedrock source's serving identity for model.
func bedrockTarget(cs credSource, model string) (target, error) {
	ctx, cancel := context.WithTimeout(context.Background(), bedrockResolveTimeout)
	defer cancel()
	r, err := cs.br.Resolve(ctx, model)
	if errors.Is(err, bedrock.ErrNotDiscovered) {
		return target{}, fmt.Errorf("model %q is not served by credential source %q (not found in its Bedrock discovery; run /bedrock refresh)", model, cs.name())
	}
	if err != nil {
		return target{}, fmt.Errorf("credential source %q: %w", cs.name(), err)
	}
	// Vendor and capabilities come from the resolved Bedrock model's own
	// catalog mapping, never from whatever the user-typed name aliases to.
	provider := bedrock.DynamicVendor
	caps := wire.Capabilities{Vision: r.Model.Vision(), PDF: r.Caps.Documents == bedrock.Yes, Reasoning: r.Caps.Reasoning == bedrock.Yes, ContextWindow: r.Caps.Window}
	if r.Model.CatalogID != "" {
		if m, ok := catalog.LookupModel(r.Model.CatalogID); ok && !m.Dynamic {
			provider, caps = m.Vendor, catalogCaps(m)
		}
	}
	// The Bedrock-served window (override > Bedrock registry > exact catalog
	// entry > documented conservative assumption) — never a family default.
	if r.Limits.Window > 0 {
		caps.ContextWindow = r.Limits.Window
	}
	cp := cs
	return target{
		source: cs.name(), provider: provider, account: r.Session.Identity.Account,
		credential: r.Session.CredentialID(), wireModel: r.Choice.Target.InvocationID,
		destination: r.Base, capabilities: caps, c: cs.c, cs: &cp,
	}, nil
}

// toolFreeScopes are operation scopes whose requests never carry tools: an
// advisor question is one prompt and one answer. A Bedrock model without
// (verified) tool use can serve these; every other binding — the session,
// plan review, sub-agents, autonomy — drives tools and requires it.
var toolFreeScopes = map[string]bool{"advisor": true}

// bedrockToolRefusal explains why a model cannot carry tool calls on cs, or
// returns nil when it can (tool use established for this account/target).
func bedrockToolRefusal(name, id, source string, c bedrock.Capability) error {
	if bedrock.AgentReady(c) {
		return nil
	}
	if c.Tools == bedrock.No {
		return fmt.Errorf("%s on %s does not support tool use, so it cannot drive an agent; it can still answer /advisor questions", name, source)
	}
	return fmt.Errorf("%s on %s: tool use is not established for this model — run `/bedrock test %s` once to verify it on this account (it can already answer /advisor questions)", name, source, id)
}

// bedrockScopeCheck refuses binding a model that cannot use tools for a scope
// whose requests carry them.
func bedrockScopeCheck(cs credSource, model, scope string) error {
	if toolFreeScopes[scope] {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), bedrockResolveTimeout)
	defer cancel()
	r, err := cs.br.Resolve(ctx, model)
	if err != nil {
		return nil // bedrockTarget reports resolution errors
	}
	return bedrockToolRefusal(r.Model.Name, r.Model.ID, cs.name(), r.Caps)
}

// bedrockPreflight runs the free metadata access check when a model is bound
// to a Bedrock source, refusing states that are known to fail (agreement
// required, restricted, zero quota) with their remedy. Clean metadata is NOT
// treated as proof of access: the state stays "available, unverified" until
// a real inference succeeds.
func bedrockPreflight(cs credSource, model string) error {
	ctx, cancel := context.WithTimeout(context.Background(), bedrockResolveTimeout)
	defer cancel()
	r, err := cs.br.Resolve(ctx, model)
	if err != nil {
		return nil // bedrockTarget reports resolution errors
	}
	// A target verified by real inference in the last day, or metadata
	// checked within AccessTTL, needs no network to bind (start-up restore
	// stays instant); anything older is re-checked.
	prev := cs.br.AccessFor(r)
	if prev.State == bedrock.StateVerified && time.Since(prev.Verified.At) < 24*time.Hour {
		return nil
	}
	a := cs.br.CheckAccessFresh(ctx, r, bedrock.AccessTTL)
	if !a.State.Blocking() {
		return nil
	}
	detail := a.Detail
	if a.LastError != "" {
		detail = a.LastError
	}
	if detail != "" {
		detail = " (" + detail + ")"
	}
	switch a.State {
	case bedrock.StateAgreementRequired:
		return fmt.Errorf("%s on %s: the model agreement is not in place for AWS account %s (agreement %s)%s — accept the offer in the Bedrock console's model catalog; memcode never accepts agreements for you", r.Model.Name, cs.name(), r.Session.Identity.Account, strings.ToLower(a.Agreement), detail)
	case bedrock.StateZeroQuota:
		return fmt.Errorf("%s on %s: the applied quota for %s inference is 0 in %s — request an increase in Service Quotas, or choose another routing with /bedrock", r.Model.Name, cs.name(), r.Choice.Target.Routing(), r.Session.Region)
	}
	return fmt.Errorf("%s on %s: access restricted (authorization %s, entitlement %s, region %s)%s — if AWS has since resolved this, run `/bedrock test %s` to recheck and retest", r.Model.Name, cs.name(),
		orUnknown(a.Authorization), orUnknown(a.Entitlement), orUnknown(a.RegionAvail), detail, r.Model.ID)
}

func orUnknown(s string) string {
	if s == "" {
		return "unknown"
	}
	return strings.ToLower(s)
}

// bedrockTurn is the turn transport of a Bedrock connection: it routes each
// bound request to the adapter for the model's route.
type bedrockTurn struct {
	mgr       *bedrock.Manager
	reopening atomic.Bool
	mu        sync.Mutex
	adapters  map[string]nativeProvider // key: route|session pointer
}

func (t *bedrockTurn) SetRetryNotify(func(int, error, time.Duration)) {}

func (t *bedrockTurn) Complete(ctx context.Context, r wire.Request) (wire.Response, error) {
	return t.call(ctx, r, nil)
}

func (t *bedrockTurn) Stream(ctx context.Context, r wire.Request, h wire.StreamHandler) (wire.Response, error) {
	return t.call(ctx, r, &h)
}

func (t *bedrockTurn) call(ctx context.Context, r wire.Request, h *wire.StreamHandler) (wire.Response, error) {
	if r.Binding == nil {
		return wire.Response{}, ErrMissingBinding
	}
	if r.Mode != "" && r.SystemVolatile == "" {
		var err error
		if r, err = composeDoctrine(r); err != nil {
			return wire.Response{}, err
		}
	}
	res, err := t.mgr.Resolve(ctx, r.Binding.Model)
	if err != nil {
		return wire.Response{}, err
	}
	r.Model = r.Pin // the bound invocation id, always
	if r.Model != res.Choice.Target.InvocationID {
		return wire.Response{}, fmt.Errorf("bedrock target for %s changed (bound %s, now %s); select again with /model", res.Model.Name, r.Model, res.Choice.Target.InvocationID)
	}
	// Provider-hosted tools are never enabled: they would act outside
	// memcode's permission system. The web_search pseudo-tool is dropped.
	r.Tools, _ = provcore.SplitWebSearchTool(r.Tools)
	// A request that carries tools needs a model whose tool use is
	// established; tool-free requests (advisor questions) need not.
	if len(r.Tools) > 0 {
		if err := bedrockToolRefusal(res.Model.Name, res.Model.ID, t.mgr.SourceName(), res.Caps); err != nil {
			return wire.Response{}, err
		}
	}

	ad, err := t.adapter(res)
	if err != nil {
		return wire.Response{}, err
	}
	var resp wire.Response
	tags := res.Caps.ThinkingTags == bedrock.Yes
	switch {
	case h != nil && tags:
		f := &thinkTagFilter{h: *h}
		hh := *h
		hh.Text = f.text
		resp, err = ad.Stream(ctx, r, hh)
		f.flush()
	case h != nil:
		resp, err = ad.Stream(ctx, r, *h)
	default:
		resp, err = ad.Complete(ctx, r)
	}
	if tags {
		resp.Blocks = stripThinkTags(resp.Blocks)
	}
	// Usage, the canonical model id and the AWS rate card are stamped on every
	// response — a failed attempt that AWS billed (partial output before an
	// error or cancel) is metered at the same list price as a success.
	stamp := func() {
		if res.Model.CatalogID != "" {
			resp.Model = res.Model.CatalogID
		} else {
			resp.Model = res.Model.ID
		}
		if card, ok := t.mgr.Rates(res); ok {
			resp.Rates, resp.Unpriced = &card, false
		} else {
			resp.Rates, resp.Unpriced = nil, true
		}
	}
	if err != nil {
		stamp()
		cerr := bedrock.Classify(err, bedrock.ErrContext{Model: res.Model.Name, Region: res.Session.Region, Account: res.Session.Identity.Account,
			Method: res.Session.Method, Profile: res.Session.Conn.Profile, ZeroQuota: t.mgr.ZeroQuota(res), Route: res.Choice.Route.String()})
		var be *bedrock.Error
		if errors.As(cerr, &be) {
			if be.Class == bedrock.ErrCredentialsExpired || be.Class == bedrock.ErrCredentialsInvalid {
				if t.reopening.CompareAndSwap(false, true) { // single-flight, bounded
					go func() {
						defer t.reopening.Store(false)
						ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
						defer cancel()
						_, _ = t.mgr.Reopen(ctx) // pick up a fresh login for the next call
					}()
				}
			} else if be.Class.State() != "" {
				t.mgr.RecordFailure(res, be)
			}
		}
		return resp, cerr
	}
	v := bedrock.Verified{}
	if len(resp.ToolUses()) > 0 {
		v.Tools = bedrock.Yes
		if len(resp.ToolUses()) > 1 {
			v.ParallelTools = bedrock.Yes
		}
	}
	if resp.CacheReadTokens > 0 || resp.CacheWriteTokens > 0 {
		v.CachePoints = bedrock.Yes
	}
	t.mgr.RecordSuccess(res, v)
	stamp()
	return resp, nil
}

// adapter returns (building once per route and session) the shared adapter
// for a resolved route. A re-authenticated session gets fresh adapters.
func (t *bedrockTurn) adapter(res bedrock.Resolved) (nativeProvider, error) {
	key := fmt.Sprintf("%s|%s|%p|%s", res.Choice.Route, res.Model.ID, res.Session, res.Choice.Target.InvocationID)
	t.mu.Lock()
	defer t.mu.Unlock()
	if a, ok := t.adapters[key]; ok {
		return a, nil
	}
	a, err := buildBedrockAdapter(res, t.mgr.SourceName())
	if err != nil {
		return nil, err
	}
	t.adapters[key] = a
	return a, nil
}

// bedrockHTTP is the guarded turn client (outbound binding checks on every
// request, retries and redirects included).
func bedrockHTTP() *http.Client { return provcore.NewTurnHTTPClient() }

func buildBedrockAdapter(res bedrock.Resolved, source string) (nativeProvider, error) {
	s := res.Session
	guarded := bedrockHTTP()
	catalogKey := func(string) string { return res.Model.CatalogID }
	switch res.Choice.Route.API {
	case bedrock.APIMessages:
		p := anthropic.NewAnthropic("")
		// The SDK picks bearer auth whenever AWS_BEARER_TOKEN_BEDROCK is set in
		// the environment; routing it through the session's signing transport
		// makes the session's own auth method (SigV4 for profiles) the one
		// that reaches the wire.
		p.SetBedrock(s.Config, signedClient(s, bedrock.EndpointRuntime, guarded), catalogKey)
		return p, nil
	case bedrock.APIResponses:
		p := openai.NewOpenAI("bedrock") // placeholder; the signing transport replaces Authorization
		p.SetBaseURL(res.Base)
		p.SetHTTPClient(signedClient(s, res.Choice.Route.Endpoint, guarded))
		p.SetEncryptedReasoning(res.Caps.EncryptedReasoning == bedrock.Yes)
		p.SetBackend(source)
		p.SetCatalogKey(catalogKey)
		p.SetClampEffort(res.Model.CatalogID == "") // unknown floor: never send "none"
		p.SetParallelToolCalls(res.Caps.ParallelTools == bedrock.Yes)
		return p, nil
	case bedrock.APIChat:
		return compat.New(compat.Config{BaseURL: res.Base, HTTPClient: signedClient(s, res.Choice.Route.Endpoint, guarded), Compose: composeDoctrine}), nil
	case bedrock.APIConverse:
		cfg := s.Config.Copy()
		rt := bedrockruntime.NewFromConfig(cfg, func(o *bedrockruntime.Options) {
			o.HTTPClient = guarded
			if s.Bearer != "" {
				o.BearerAuthTokenProvider = bearer.StaticTokenProvider{Token: bearer.Token{Value: s.Bearer}}
				o.AuthSchemePreference = []string{"httpBearerAuth"}
			} else {
				o.BearerAuthTokenProvider = nil
				o.AuthSchemePreference = []string{"sigv4"}
			}
		})
		model := res.Model.ID
		if res.Model.CatalogID != "" {
			model = res.Model.CatalogID
		}
		return converse.New(rt, converse.Options{Backend: source, Model: model, Caps: converseCaps(res)}), nil
	}
	return nil, fmt.Errorf("unsupported Bedrock route %s", res.Choice.Route)
}

func signedClient(s *bedrock.Session, ep bedrock.Endpoint, guarded *http.Client) *http.Client {
	service := "bedrock"
	if ep == bedrock.EndpointMantle {
		service = "bedrock-mantle"
	}
	return &http.Client{Transport: bedrock.NewSigningTransport(s, service, guarded.Transport), Timeout: guarded.Timeout}
}

func converseCaps(res bedrock.Resolved) converse.Capabilities {
	c := res.Caps
	cc := converse.Capabilities{
		Tools: c.Tools == bedrock.Yes, ToolChoice: c.ToolChoice == bedrock.Yes, CachePoints: c.CachePoints == bedrock.Yes,
		NoToolCachePoint: c.CacheTools != bedrock.Yes, // only where a tools checkpoint is established
		Images:           res.Model.Vision(), Documents: c.Documents == bedrock.Yes, Reasoning: c.Reasoning == bedrock.Yes, MaxOutput: res.Limits.MaxOutput,
	}
	if c.ReasoningField == "nova2" {
		cc.ReasoningFields = func(e wire.Effort) map[string]any {
			level := ""
			switch e {
			case wire.EffortLow:
				level = "low"
			case wire.EffortMedium, wire.EffortDefault:
				level = "medium"
			case wire.EffortHigh, wire.EffortXhigh, wire.EffortMax:
				level = "high"
			}
			if level == "" {
				return nil
			}
			return map[string]any{"reasoningConfig": map[string]any{"type": "enabled", "maxReasoningEffort": level}}
		}
	}
	return cc
}

// guardBedrock is conn.guard for a Bedrock connection: the destination,
// credential and wire model are re-resolved from the CURRENT session and must
// equal the binding's.
func guardBedrock(mgr *bedrock.Manager, r wire.Request) error {
	b := r.Binding
	ctx, cancel := context.WithTimeout(context.Background(), bedrockResolveTimeout)
	defer cancel()
	res, err := mgr.Resolve(ctx, b.Model)
	if err != nil {
		return err
	}
	if res.Base != b.Destination || res.Session.CredentialID() != b.Credential || r.Pin != b.WireModel ||
		res.Choice.Target.InvocationID != b.WireModel || (r.Model != "" && r.Model != b.WireModel) {
		return fmt.Errorf("outbound request does not match execution binding (source %s: AWS account, principal, region, endpoint or inference target changed); refused before sending — select again with /model", b.Source)
	}
	if b.Account != "" && res.Session.Identity.Account != b.Account {
		return fmt.Errorf("AWS account changed for %s (bound %s, now %s); refused before sending", b.Source, b.Account, res.Session.Identity.Account)
	}
	return nil
}

// BedrockSourceLoading reports whether source is a Bedrock connection that is
// not yet signed in with its catalog (start-up still running), and returns a
// wait for that point. Restoring a saved selection then happens in the
// background instead of holding up start-up on STS or discovery.
func BedrockSourceLoading(source string) (bool, func(context.Context) error) {
	if !bedrock.IsSource(source) {
		return false, nil
	}
	name := strings.TrimPrefix(source, bedrock.SourcePrefix)
	bedrockManagers.Lock()
	m := bedrockManagers.m[name]
	bedrockManagers.Unlock()
	if m == nil || m.Usable() {
		return false, nil
	}
	return true, m.WaitUsable
}
