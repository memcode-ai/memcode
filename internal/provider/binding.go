package provider

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net/url"
	"strings"

	"github.com/memcode-ai/memcode/catalog"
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
	// DefaultExecutionBinding binds a model to the ONE credential source
	// configured to serve it, and fails when that is ambiguous. The result is
	// then immutable for the execution.
	DefaultExecutionBinding(model string) (wire.ExecutionBinding, error)
}

// ErrMissingBinding distinguishes a connected but unbound inference request
// from a provider with no configured credentials at all.
var ErrMissingBinding = fmt.Errorf("no execution binding — select a model with /model (optionally /model <model> <source>)")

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
}

func (t target) binding(contextID, model string) wire.ExecutionBinding {
	return wire.ExecutionBinding{
		ContextID: contextID, Model: model, Provider: t.provider, Source: t.source,
		Account: t.account, Credential: t.credential, WireModel: t.wireModel,
		Destination: t.destination, Capabilities: t.capabilities,
	}
}

func catalogCaps(m catalog.CatalogModel) wire.Capabilities {
	return wire.Capabilities{ContextWindow: m.Window, Vision: m.Vision, PDF: m.PDF, Reasoning: m.Reasoning}
}

func validDestination(raw string) bool {
	u, err := url.Parse(raw)
	return err == nil && u.Scheme != "" && u.Host != "" && u.User == nil && u.RawQuery == "" && u.Fragment == ""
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
			wireModel: model, destination: c.url, c: c}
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
		credential: credentialID(ep.Name, ep.Key, ep.Tokens != nil)}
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
	m, ok := catalog.LookupModel(model)
	if !ok || m.Vendor != cs.vendor {
		return target{}, fmt.Errorf("model %q is not served by credential source %q", model, cs.name())
	}
	// Codex selects the subscription by account header; the source cannot
	// serve without it, so it is part of the identity.
	account := strings.TrimSpace(cs.ep.Headers["ChatGPT-Account-Id"])
	if cs.name() == "codex" && account == "" {
		return target{}, fmt.Errorf("credential source %q has no account identity; run `memcode auth codex` again", cs.name())
	}
	copy := cs
	return target{
		source: cs.name(), provider: m.Vendor, account: account,
		credential: credentialID(cs.ep.Name, cs.ep.Key, cs.ep.Tokens != nil),
		wireModel:  m.ID, destination: cs.ep.BaseURL, capabilities: catalogCaps(m), c: cs.c, cs: &copy,
	}, nil
}

// resolveTarget finds the current serving identity for (model, source).
func (l *Lazy) resolveTarget(model, sourceName string) (target, error) {
	if sourceName == SourceGateway || sourceName == SourceEndpoint {
		return baseTarget(l.c.Load(), model, sourceName)
	}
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

// ErrAmbiguousSource: more than one attached credential serves the model, and
// nothing explicit says which. The binding is never chosen by list order.
type ErrAmbiguousSource struct {
	Model   string
	Choices []string
}

func (e *ErrAmbiguousSource) Error() string {
	return fmt.Sprintf("%s can be served by %s — choose one with /model %s <source>",
		e.Model, strings.Join(e.Choices, " or "), e.Model)
}

// defaultSource names the ONE credential source configured to serve model.
// Attaching a subscription or exporting a key is the user's explicit consent
// that its vendor's models serve on it ("its models now serve on it"), so a
// single attached source of the model's vendor is the answer; several are
// ambiguous and refused. With none, the base connection (the gateway or the
// configured endpoint) serves.
func (l *Lazy) defaultSource(model string) (string, error) {
	vendor := catalog.ModelVendor(model)
	var matches []string
	for _, cs := range l.sourceSet() {
		if vendor != "" && cs.vendor == vendor {
			matches = append(matches, cs.name())
		}
	}
	switch {
	case len(matches) == 1:
		return matches[0], nil
	case len(matches) > 1:
		return "", &ErrAmbiguousSource{Model: model, Choices: matches}
	}
	if base := l.c.Load(); base != nil {
		return base.sourceName(), nil
	}
	if len(l.sourceSet()) == 0 {
		return "", ErrNotLoggedIn
	}
	return "", &ErrNoCredential{Model: model, Vendor: vendor, Attached: l.Sources()}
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
	b := t.binding(hex.EncodeToString(id[:]), model)
	return b, b.Validate()
}

// NewExecutionBinding creates a snapshot for an explicitly named source. The
// caller owns the lifecycle: attaching credentials does not replace a binding.
func (l *Lazy) NewExecutionBinding(model, sourceName string) (wire.ExecutionBinding, error) {
	model, sourceName = strings.TrimSpace(model), strings.TrimSpace(sourceName)
	if model == "" || sourceName == "" {
		return wire.ExecutionBinding{}, fmt.Errorf("select both a model and a credential source")
	}
	t, err := l.resolveTarget(model, sourceName)
	if err != nil {
		return wire.ExecutionBinding{}, err
	}
	return newBinding(t, model)
}

// DefaultExecutionBinding binds model to the one credential source configured
// to serve it (defaultSource).
func (l *Lazy) DefaultExecutionBinding(model string) (wire.ExecutionBinding, error) {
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
	return l.NewExecutionBinding(model, sourceName)
}

// checkBound verifies a request against its binding and the source's CURRENT
// identity. Any difference refuses before a byte is sent.
func checkBound(r wire.Request, t target) (wire.Request, error) {
	b := *r.Binding
	if r.Pin != b.Model || (r.Model != "" && r.Model != b.WireModel) {
		return r, fmt.Errorf("request does not match execution binding (model %s on %s); select again with /model", b.Model, b.Source)
	}
	if now := t.binding(b.ContextID, b.Model); now != b {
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
		return r, nil, nil, fmt.Errorf("bound credential source unavailable: %w", err)
	}
	rr, err := checkBound(r, t)
	if err != nil {
		return r, nil, nil, err
	}
	return rr, t.c, t.cs, nil
}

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
	dest, cred := c.url, c.cred
	if c.ep != nil {
		dest, cred = c.ep.BaseURL, credentialID(c.ep.Name, c.ep.Key, c.ep.Tokens != nil)
	}
	if dest != b.Destination || cred != b.Credential || r.Pin != b.WireModel || (r.Model != "" && r.Model != b.WireModel) {
		return fmt.Errorf("outbound request does not match execution binding (source %s); refused before sending", b.Source)
	}
	return nil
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
	if now := t.binding(b.ContextID, b.Model); now != b {
		return nil, nil, "", fmt.Errorf("credential source %q no longer matches the execution binding; select again with /model", b.Source)
	}
	if t.cs != nil {
		if n, ok := t.c.turn.(*nativeShim); ok && n.web != nil {
			return n.web, nil, "", nil
		}
		return nil, nil, "", &ErrSideChannelUnbound{Capability: capability, Source: b.Source}
	}
	if t.source == SourceGateway && t.c.side != nil {
		return nil, t.c, b.Model, nil
	}
	return nil, nil, "", &ErrSideChannelUnbound{Capability: capability, Source: b.Source}
}
