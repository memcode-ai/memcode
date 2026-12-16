package provider

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net/url"
	"os"
	"sort"
	"strings"
	"time"

	"github.com/memcode-ai/memcode/catalog"
	"github.com/memcode-ai/memcode/internal/bedrock"
	"github.com/memcode-ai/memcode/internal/providers/provcore"
	"github.com/memcode-ai/memcode/internal/wire"
)

// Base source names. Attached subscriptions and exported keys use their own
// names (claude-sub, codex, ownkey:openai, …); the base connection is either
// the hosted gateway or the one exclusive custom endpoint.
const (
	SourceGateway  = "gateway"
	SourceEndpoint = "endpoint"
)

// Binder is the capability the runner uses to establish an execution binding.
// Both the lazy provider and a plain connection implement it, so every
// production inference path can be bound and checked.
type Binder interface {
	// NewExecutionBinding binds a model to an explicitly named credential source.
	NewExecutionBinding(model, source string) (wire.ExecutionBinding, error)
	// DefaultExecutionBinding binds a model selected without a source, which
	// is only possible when exactly one connected source can serve it.
	DefaultExecutionBinding(model string) (wire.ExecutionBinding, error)
	// ServingSources lists the sources that can serve model (selector rows).
	ServingSources(model string) []string
}

// ErrMissingBinding distinguishes a connected but unbound inference request
// from a provider with no configured credentials at all.
var ErrMissingBinding = fmt.Errorf("no execution binding — select a model with /model (optionally /model <model> <source>)")

// endpointCredentialID is the credential identity of an endpoint: a
// subscription (whose tokens rotate by design) is identified by its source and
// account, everything else by its key fingerprint.
func endpointCredentialID(ep Endpoint) string {
	return credentialID(ep.Name, ep.Key, ep.Tokens != nil || SubscriptionEndpointName(ep.Name))
}

// credentialID identifies WHICH configured credential serves a source without
// carrying credential material. A refreshing credential (a subscription token
// source) is identified by its source, since its token legitimately rotates;
// a static key is identified by a one-way fingerprint, so swapping the key is
// detected. This is credential identity, not account identity: most providers
// expose no verifiable account id, and none is required.
func credentialID(source, key string, refreshing bool) string {
	if refreshing {
		return "source:" + source
	}
	if key == "" {
		return "none"
	}
	sum := sha256.Sum256([]byte(key))
	return "key:" + hex.EncodeToString(sum[:8])
}

// target is the concrete serving identity a binding captures.
type target struct {
	source       string
	provider     string
	account      string
	credential   string
	wireModel    string
	destination  string
	capabilities wire.Capabilities
	c            *conn
	cs           *credSource // nil for the base connection
	billing      string      // gateway only: byok_only | credits
}

func (t target) binding(contextID, model, scope string) wire.ExecutionBinding {
	return wire.ExecutionBinding{
		ContextID: contextID, Scope: scope, Model: model, Provider: t.provider, Source: t.source,
		Account: t.account, Credential: t.credential, WireModel: t.wireModel,
		Destination: t.destination, Capabilities: t.capabilities, Billing: t.billing,
	}
}

func catalogCaps(m catalog.CatalogModel) wire.Capabilities {
	return wire.Capabilities{ContextWindow: m.Window, Vision: m.Vision, PDF: m.PDF, Reasoning: m.Reasoning}
}

func validDestination(raw string) bool {
	u, err := url.Parse(raw)
	return err == nil && u.Scheme != "" && u.Host != "" && u.User == nil && u.RawQuery == "" && u.Fragment == ""
}

// gatewayBilling is the credential that pays for model on the gateway: the
// user's own key when the control plane reports one for its vendor, else
// memcode credits. Decided when binding; a key added or removed afterwards
// changes the identity, so the binding refuses instead of switching payer.
func gatewayBilling(model string) string {
	for _, p := range CachedPins() {
		if p.Label == model && p.Byok {
			return "byok_only"
		}
	}
	return "credits"
}

// baseTarget resolves the base connection (gateway or exclusive endpoint).
func baseTarget(c *conn, model, sourceName string) (target, error) {
	if c == nil {
		return target{}, ErrNotLoggedIn
	}
	if c.ep == nil { // hosted gateway: serves catalog labels as-is
		if sourceName != SourceGateway {
			return target{}, fmt.Errorf("credential source %q is unavailable; the active backend is the memcode gateway", sourceName)
		}
		t := target{source: SourceGateway, provider: catalog.ModelVendor(model), credential: c.cred,
			wireModel: model, destination: c.url, c: c, billing: gatewayBilling(model)}
		if m, ok := catalog.LookupModel(model); ok {
			t.capabilities = catalogCaps(m)
		}
		if t.provider == "" {
			t.provider = SourceGateway
		}
		return t, nil
	}
	if sourceName != SourceEndpoint {
		return target{}, fmt.Errorf("credential source %q is unavailable; the active backend is endpoint %q", sourceName, c.ep.Name)
	}
	ep := *c.ep
	t := target{source: SourceEndpoint, provider: "endpoint:" + ep.Name, wireModel: model, destination: ep.BaseURL, c: c,
		credential: endpointCredentialID(ep), account: ep.Account}
	if m, ok := catalog.LookupModel(model); ok {
		t.capabilities = catalogCaps(m)
	}
	if w := ep.LimitsFor(model).ContextWindow; w > 0 {
		t.capabilities.ContextWindow = w
	}
	return t, nil
}

// sourceTarget resolves an attached credential source.
func sourceTarget(cs credSource, model string) (target, error) {
	if cs.br != nil {
		return bedrockTarget(cs, model)
	}
	m, ok := catalog.LookupModel(model)
	if !ok || m.Vendor != cs.vendor {
		return target{}, fmt.Errorf("model %q is not served by credential source %q", model, cs.name())
	}
	// The provider account, where exposed, is part of the identity: a source
	// re-authed as someone else no longer matches. Codex selects the
	// subscription by account header and cannot serve without it.
	account := cs.ep.Account
	if account == "" {
		account = strings.TrimSpace(cs.ep.Headers["ChatGPT-Account-Id"])
	}
	if cs.name() == "codex" && account == "" {
		return target{}, fmt.Errorf("credential source %q has no account identity; run `memcode auth codex` again", cs.name())
	}
	copy := cs
	return target{
		source: cs.name(), provider: m.Vendor, account: account,
		credential: endpointCredentialID(cs.ep),
		wireModel:  m.ID, destination: cs.ep.BaseURL, capabilities: catalogCaps(m), c: cs.c, cs: &copy,
	}, nil
}

// resolveTarget finds the current serving identity for (model, source).
func (l *Lazy) resolveTarget(model, sourceName string) (target, error) {
	// A retired model name is never bound as its replacement — that would
	// serve a different model than the one named. The user selects it.
	if repl, retired := catalog.RetiredReplacement(model); retired {
		return target{}, fmt.Errorf("%s is retired — select %s explicitly with /model %s", model, repl, repl)
	}
	if sourceName == SourceGateway || sourceName == SourceEndpoint {
		return baseTarget(l.c.Load(), model, sourceName)
	}
	sourceName = l.canonicalSourceName(sourceName)
	for _, cs := range l.sourceSet() {
		if cs.name() == sourceName {
			if cs.c == nil {
				break
			}
			return sourceTarget(cs, model)
		}
	}
	return target{}, fmt.Errorf("credential source %q is not attached; attach it with `memcode auth` or choose another with /model <model> <source>", sourceName)
}

// subscriptionRank orders attached subscriptions when two serve the same
// vendor (Codex and Copilot both serve OpenAI models).
func subscriptionRank(name string) int {
	switch name {
	case "claude-sub", "codex", "grok-sub":
		return 0
	case "copilot":
		return 1
	}
	return 2
}

// ServingSources lists the connected sources that serve model, PREFERRED
// FIRST: attached subscriptions (what the user connected to pay for that
// vendor's models), then exported own keys, then the gateway or configured
// endpoint. The first entry is the source a model selected without naming one
// binds to, and the one the model list shows; the rest stay selectable by name
// with /model <model> <source>.
func (l *Lazy) ServingSources(model string) []string {
	var subs, brs, keys, base []string
	if c := l.c.Load(); c != nil {
		if c.ep != nil {
			base = append(base, SourceEndpoint)
		} else if _, ok := catalog.LookupModel(model); ok {
			base = append(base, SourceGateway)
		}
	}
	vendor := catalog.ModelVendor(model)
	for _, cs := range l.sourceSet() {
		if cs.br != nil {
			if cs.br.Serves(model) {
				brs = append(brs, cs.name())
			}
			continue
		}
		if vendor == "" || cs.vendor != vendor {
			continue
		}
		if SubscriptionEndpointName(cs.name()) {
			subs = append(subs, cs.name())
		} else {
			keys = append(keys, cs.name())
		}
	}
	sort.SliceStable(subs, func(i, j int) bool { return subscriptionRank(subs[i]) < subscriptionRank(subs[j]) })
	// Explicitly connected Bedrock accounts rank after subscriptions and
	// before ambient exported keys: /bedrock or MEMCODE_USE_BEDROCK=1 is an
	// explicit choice, an exported key is ambient. Every source stays
	// selectable by name; this order only decides an UNNAMED selection.
	sort.Strings(brs)
	return append(append(append(subs, brs...), keys...), base...)
}

// canonicalSourceName resolves the bare "bedrock" shorthand to the single
// attached Bedrock connection (ambiguous with several: left as is, so the
// lookup fails and names the choices).
func (l *Lazy) canonicalSourceName(name string) string {
	if name != "bedrock" {
		return name
	}
	only := ""
	for _, cs := range l.sourceSet() {
		if cs.br != nil {
			if only != "" {
				return name
			}
			only = cs.name()
		}
	}
	if only == "" {
		return name
	}
	return only
}

// defaultSource is the source for a model selected WITHOUT naming one: the
// preferred serving source (ServingSources[0]).
func (l *Lazy) defaultSource(model string) (string, error) {
	if err := bedrockRequiredGate(); err != nil {
		return "", err
	}
	c := l.ServingSources(model)
	if len(c) == 0 {
		if !l.Connected() {
			return "", ErrNotLoggedIn
		}
		return "", &ErrNoCredential{Model: model, Vendor: catalog.ModelVendor(model), Attached: l.Sources()}
	}
	return c[0], nil
}

func newBinding(t target, model string) (wire.ExecutionBinding, error) {
	if strings.TrimSpace(model) == "" {
		return wire.ExecutionBinding{}, fmt.Errorf("no model selected — run /model to choose one")
	}
	if !validDestination(t.destination) {
		return wire.ExecutionBinding{}, fmt.Errorf("credential source %q has an invalid destination", t.source)
	}
	var id [16]byte
	if _, err := rand.Read(id[:]); err != nil {
		return wire.ExecutionBinding{}, fmt.Errorf("creating execution context: %w", err)
	}
	b := t.binding(hex.EncodeToString(id[:]), model, "")
	return b, b.Validate()
}

// NewExecutionBinding creates a snapshot for an explicitly named source. The
// caller owns the lifecycle: attaching credentials does not replace a binding.
func (l *Lazy) NewExecutionBinding(model, sourceName string) (wire.ExecutionBinding, error) {
	return l.NewScopedExecutionBinding(model, sourceName, "")
}

// ScopedBinder creates bindings for one operation scope ("" = the session).
// The scope decides what the binding must support: an advisor question
// carries no tools, everything else does.
type ScopedBinder interface {
	NewScopedExecutionBinding(model, source, scope string) (wire.ExecutionBinding, error)
	DefaultScopedExecutionBinding(model, scope string) (wire.ExecutionBinding, error)
}

// NewScopedExecutionBinding is NewExecutionBinding for an operation scope.
func (l *Lazy) NewScopedExecutionBinding(model, sourceName, scope string) (wire.ExecutionBinding, error) {
	model, sourceName = strings.TrimSpace(model), strings.TrimSpace(sourceName)
	if model == "" || sourceName == "" {
		return wire.ExecutionBinding{}, fmt.Errorf("select both a model and a credential source")
	}
	t, err := l.resolveTarget(model, sourceName)
	if err != nil {
		return wire.ExecutionBinding{}, err
	}
	if t.cs != nil && t.cs.br != nil {
		if err := bedrockScopeCheck(*t.cs, model, scope); err != nil {
			return wire.ExecutionBinding{}, err
		}
		if err := bedrockPreflight(*t.cs, model); err != nil {
			return wire.ExecutionBinding{}, err
		}
	}
	b, err := newBinding(t, model)
	if err == nil && scope != "" {
		b.Scope = scope
	}
	return b, err
}

// DefaultExecutionBinding binds model to its preferred serving source
// (defaultSource).
func (l *Lazy) DefaultExecutionBinding(model string) (wire.ExecutionBinding, error) {
	return l.DefaultScopedExecutionBinding(model, "")
}

// DefaultScopedExecutionBinding is DefaultExecutionBinding for an operation scope.
func (l *Lazy) DefaultScopedExecutionBinding(model, scope string) (wire.ExecutionBinding, error) {
	model = strings.TrimSpace(model)
	if model == "" {
		if c := l.c.Load(); c != nil && c.ep != nil {
			model = c.ep.Model // an endpoint's configured session model
		}
	}
	if model == "" {
		return wire.ExecutionBinding{}, fmt.Errorf("no model selected — run /model to choose one")
	}
	sourceName, err := l.defaultSource(model)
	if err != nil {
		return wire.ExecutionBinding{}, err
	}
	return l.NewScopedExecutionBinding(model, sourceName, scope)
}

// checkBound verifies a request against its binding and the source's CURRENT
// identity. Any difference refuses before a byte is sent.
func checkBound(r wire.Request, t target) (wire.Request, error) {
	b := *r.Binding
	if r.Pin != b.Model || (r.Model != "" && r.Model != b.WireModel) {
		return r, fmt.Errorf("request does not match execution binding (model %s on %s); select again with /model", b.Model, b.Source)
	}
	if now := t.binding(b.ContextID, b.Model, b.Scope); now != b {
		return r, fmt.Errorf("credential source %q no longer matches the execution binding (credential, account, destination or model changed); select again with /model", b.Source)
	}
	r.Pin = b.WireModel
	return r, nil
}

// routeBound selects only the exact source, credential and destination
// captured by the binding. It never falls back to another source or to the
// gateway.
func (l *Lazy) routeBound(r wire.Request) (wire.Request, *conn, *credSource, error) {
	b := *r.Binding
	if err := b.Validate(); err != nil {
		return r, nil, nil, err
	}
	t, err := l.resolveTarget(b.Model, b.Source)
	if err != nil {
		return r, nil, nil, &ErrBindingRefused{Err: fmt.Errorf("bound credential source unavailable: %w", err)}
	}
	rr, err := checkBound(r, t)
	if err != nil {
		return r, nil, nil, &ErrBindingRefused{Err: err}
	}
	return rr, t.c, t.cs, nil
}

// ErrBedrockRequired: Bedrock was explicitly requested for this process
// (MEMCODE_USE_BEDROCK=1) but it cannot authenticate. A default selection then
// refuses rather than pick another provider or payer. Choosing a source
// explicitly (/model <model> <source>) is still allowed.
type ErrBedrockRequired struct{ Err error }

func (e *ErrBedrockRequired) Error() string {
	return "MEMCODE_USE_BEDROCK=1 asks for Amazon Bedrock, but it is not usable (" + e.Err.Error() +
		"); refusing to run on another provider. Fix the sign-in (/bedrock status), unset MEMCODE_USE_BEDROCK, or choose a source explicitly with /model <model> <source>"
}
func (e *ErrBedrockRequired) Unwrap() error { return e.Err }
func (e *ErrBedrockRequired) NoRetry() bool { return true }

// bedrockRequiredGate enforces the explicit-request policy: with
// MEMCODE_USE_BEDROCK=1, an unbound selection waits briefly for the
// environment connection to sign in and fails closed if it cannot. A Bedrock
// connection that is merely configured (saved) takes no part: it is one
// ordinary source in the normal subscription-first order.
func bedrockRequiredGate() error {
	if !bedrock.EnvRequested() {
		return nil
	}
	bedrockManagers.Lock()
	var envs []*bedrock.Manager
	for _, m := range bedrockManagers.m {
		if m.Conn().FromEnv {
			envs = append(envs, m)
		}
	}
	bedrockManagers.Unlock()
	for _, m := range envs {
		ctx, cancel := context.WithTimeout(context.Background(), bedrockRequiredWait)
		_ = m.WaitUsable(ctx)
		cancel()
		if m.Usable() {
			continue
		}
		err := m.LastError()
		if err == nil {
			err = m.Status().Err
		}
		if err == nil {
			err = errors.New("still signing in")
		}
		return &ErrBedrockRequired{Err: err}
	}
	return nil
}

// bedrockRequiredWait bounds how long an unbound selection waits for the
// explicitly requested connection to finish signing in.
var bedrockRequiredWait = 15 * time.Second

// ErrBindingRefused is a request refused because it no longer matches its
// execution binding (source detached, account/credential/destination changed).
// Only the user can fix it (/model), so it is never retried — a retry cannot
// change the answer and would only stall the turn.
type ErrBindingRefused struct{ Err error }

func (e *ErrBindingRefused) Error() string { return e.Err.Error() }
func (e *ErrBindingRefused) Unwrap() error { return e.Err }

// NoRetry marks the error terminal for the runner's retry/fallback logic.
func (e *ErrBindingRefused) NoRetry() bool { return true }

// sourceName is the binding source name of a base connection.
func (c *conn) sourceName() string {
	if c.ep == nil {
		return SourceGateway
	}
	return SourceEndpoint
}

// NewExecutionBinding binds a model to this connection (non-lazy callers).
func (c *conn) NewExecutionBinding(model, sourceName string) (wire.ExecutionBinding, error) {
	model, sourceName = strings.TrimSpace(model), strings.TrimSpace(sourceName)
	if model == "" || sourceName == "" {
		return wire.ExecutionBinding{}, fmt.Errorf("select both a model and a credential source")
	}
	t, err := baseTarget(c, model, sourceName)
	if err != nil {
		return wire.ExecutionBinding{}, err
	}
	return newBinding(t, model)
}

// ServingSources is the single source of a plain connection.
func (c *conn) ServingSources(string) []string { return []string{c.sourceName()} }

// DefaultExecutionBinding binds a model to this connection.
func (c *conn) DefaultExecutionBinding(model string) (wire.ExecutionBinding, error) {
	if strings.TrimSpace(model) == "" && c.ep != nil {
		model = c.ep.Model
	}
	return c.NewExecutionBinding(model, c.sourceName())
}

// guard is the final pre-transport check on a connection: a bound request
// must match this connection's identity, and an unbound inference request is
// refused. Source connections are reached only through routeBound, which has
// already rewritten Pin to the wire model.
func (c *conn) guard(r wire.Request) error {
	if r.Binding == nil {
		return ErrMissingBinding
	}
	b := r.Binding
	if err := b.Validate(); err != nil {
		return err
	}
	if c.br != nil {
		return guardBedrock(c.br, r)
	}
	dest, cred, billing := c.url, c.cred, gatewayBilling(b.Model)
	if c.ep != nil {
		billing = ""
		dest, cred = c.ep.BaseURL, endpointCredentialID(*c.ep)
	}
	if dest != b.Destination || cred != b.Credential || billing != b.Billing || r.Pin != b.WireModel || (r.Model != "" && r.Model != b.WireModel) {
		return fmt.Errorf("outbound request does not match execution binding (source %s); refused before sending", b.Source)
	}
	return nil
}

// outboundCtx stamps the binding's identity for the transport-level Guard,
// which verifies every HTTP request — each SDK retry and redirect included —
// before it is sent, and records opt-in diagnostics.
func outboundCtx(ctx context.Context, b wire.ExecutionBinding, purpose string) context.Context {
	o := provcore.Outbound{
		ContextID: b.ContextID, Scope: b.Scope, Purpose: purpose, Source: b.Source, Provider: b.Provider,
		SelectedModel: b.Model, WireModel: b.WireModel, Destination: b.Destination,
	}
	if b.Source == "codex" {
		o.AccountHeader, o.Account = "ChatGPT-Account-Id", b.Account
	}
	return provcore.WithOutbound(ctx, o)
}

// bindingCtxKey carries the session's execution binding to side channels.
type bindingCtxKey struct{}

// WithBinding stamps the session's binding on ctx so model-backed side
// channels (web search/fetch) ride the same source, or refuse.
func WithBinding(ctx context.Context, b wire.ExecutionBinding) context.Context {
	return context.WithValue(ctx, bindingCtxKey{}, b)
}

// BindingFrom returns the binding stamped by WithBinding.
func BindingFrom(ctx context.Context) (wire.ExecutionBinding, bool) {
	b, ok := ctx.Value(bindingCtxKey{}).(wire.ExecutionBinding)
	return b, ok
}

// ErrSideChannelUnbound: a model-backed side channel cannot run on the bound
// source. It is refused rather than routed through other credentials.
type ErrSideChannelUnbound struct {
	Capability string
	Source     string
}

// Unwrap reports the gateway-only sentinel when the bound source is a custom
// endpoint, which has no side channels of any kind.
func (e *ErrSideChannelUnbound) Unwrap() error {
	if e.Source == SourceEndpoint {
		return ErrGatewayOnly
	}
	return nil
}

func (e *ErrSideChannelUnbound) Error() string {
	return fmt.Sprintf("%s is not available on the bound credential source %q (it would run on other credentials); select a source that provides it with /model <model> <source>", e.Capability, e.Source)
}

// boundSide resolves which side channel may serve a bound request: the bound
// source's native web tools, or the gateway when the binding IS the gateway.
func (l *Lazy) boundSide(b wire.ExecutionBinding, capability string) (nativeWeb, *conn, string, error) {
	t, err := l.resolveTarget(b.Model, b.Source)
	if err != nil {
		return nil, nil, "", fmt.Errorf("bound credential source unavailable: %w", err)
	}
	if now := t.binding(b.ContextID, b.Model, b.Scope); now != b {
		return nil, nil, "", fmt.Errorf("credential source %q no longer matches the execution binding; select again with /model", b.Source)
	}
	if t.cs != nil {
		if n, ok := t.c.turn.(*nativeShim); ok && n.web != nil {
			return n.web, t.c, b.WireModel, nil
		}
		return nil, nil, "", &ErrSideChannelUnbound{Capability: capability, Source: b.Source}
	}
	if t.source == SourceGateway && t.c.side != nil {
		return nil, t.c, b.Model, nil
	}
	return nil, nil, "", &ErrSideChannelUnbound{Capability: capability, Source: b.Source}
}

// BindingEnv is the environment that hands a detached child its parent's (or
// its task's) execution binding: the child binds exactly this model on this
// source, or refuses to start.
func BindingEnv(model, source string) []string {
	return []string{EnvBindModel + "=" + model, EnvBindSource + "=" + source}
}

// BindingEnvFor hands a child the parent's COMPLETE execution binding: besides
// model and source, the account, the opaque credential reference, the wire
// model (a Bedrock invocation id) and the destination. The child re-derives
// its own binding and must match all of them (VerifyChildBinding).
func BindingEnvFor(b wire.ExecutionBinding) []string {
	return append(BindingEnv(b.Model, b.Source),
		EnvBindAccount+"="+b.Account, EnvBindCredential+"="+b.Credential,
		EnvBindWireModel+"="+b.WireModel, EnvBindDestination+"="+b.Destination)
}

// VerifyChildBinding checks the binding a child derived against the pins its
// parent handed down. A Bedrock child MUST have all of them: it never
// resolves its own account, credential, region, endpoint or invocation id,
// and a mismatch (another account, a re-logged-in profile, a different
// region or route) refuses to run rather than pay from somewhere else.
func VerifyChildBinding(got wire.ExecutionBinding) error {
	if strings.TrimSpace(os.Getenv(EnvBindModel)) == "" {
		return nil
	}
	pins := []struct{ env, name, have string }{
		{EnvBindAccount, "account", got.Account}, {EnvBindCredential, "credential", got.Credential},
		{EnvBindWireModel, "wire model", got.WireModel}, {EnvBindDestination, "destination", got.Destination},
	}
	strict := bedrock.IsSource(got.Source)
	for _, p := range pins {
		want, ok := os.LookupEnv(p.env)
		if !ok {
			if strict {
				return fmt.Errorf("the parent did not hand down its %s pin; refusing to bind a Bedrock source independently", p.name)
			}
			continue
		}
		if want != p.have {
			return fmt.Errorf("the child's %s differs from the parent's execution binding; refusing to run on a different payer — select the model again", p.name)
		}
	}
	return nil
}
