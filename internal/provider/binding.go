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

// Base lane names. Family lanes (subscriptions, own keys) use their
// backendName; the base connection is either the hosted gateway or the one
// exclusive custom endpoint.
const (
	LaneGateway  = "gateway"
	LaneEndpoint = "endpoint"
)

// Binder is the capability the runner uses to establish an execution binding.
// Both the lazy provider and a plain connection implement it, so every
// production inference path can be bound and checked.
type Binder interface {
	// NewExecutionBinding binds a model to an explicitly named lane.
	NewExecutionBinding(model, lane string) (wire.ExecutionBinding, error)
	// DefaultExecutionBinding binds a model to the lane the configured
	// credentials serve it on. The result is then immutable for the execution.
	DefaultExecutionBinding(model string) (wire.ExecutionBinding, error)
}

// ErrMissingBinding distinguishes a connected but unbound inference request
// from a provider with no configured credentials at all.
var ErrMissingBinding = fmt.Errorf("no execution binding — select a model with /model (optionally /model <model> <lane>)")

// credentialID identifies WHICH configured credential serves a lane without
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
	lane         string
	provider     string
	account      string
	credential   string
	wireModel    string
	destination  string
	capabilities wire.Capabilities
	c            *conn
	ln           *lane // nil for the base connection
}

func (t target) binding(contextID, model string) wire.ExecutionBinding {
	return wire.ExecutionBinding{
		ContextID: contextID, Model: model, Provider: t.provider, Lane: t.lane,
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
func baseTarget(c *conn, model, laneName string) (target, error) {
	if c == nil {
		return target{}, ErrNotLoggedIn
	}
	if c.ep == nil { // hosted gateway: serves catalog labels as-is
		if laneName != LaneGateway {
			return target{}, fmt.Errorf("credential lane %q is unavailable; the active backend is the memcode gateway", laneName)
		}
		t := target{lane: LaneGateway, provider: catalog.ModelVendor(model), credential: c.cred,
			wireModel: model, destination: c.url, c: c}
		if m, ok := catalog.LookupModel(model); ok {
			t.capabilities = catalogCaps(m)
		}
		if t.provider == "" {
			t.provider = LaneGateway
		}
		return t, nil
	}
	if laneName != LaneEndpoint {
		return target{}, fmt.Errorf("credential lane %q is unavailable; the active backend is endpoint %q", laneName, c.ep.Name)
	}
	ep := *c.ep
	t := target{lane: LaneEndpoint, provider: "endpoint:" + ep.Name, wireModel: model, destination: ep.BaseURL, c: c,
		credential: credentialID(ep.Name, ep.Key, ep.Tokens != nil)}
	if m, ok := catalog.LookupModel(model); ok {
		t.capabilities = catalogCaps(m)
	}
	if w := ep.LimitsFor(model).ContextWindow; w > 0 {
		t.capabilities.ContextWindow = w
	}
	return t, nil
}

// laneTarget resolves an attached family lane by its backend name.
func laneTarget(ln lane, model string) (target, error) {
	m, ok := catalog.LookupModel(model)
	if !ok || m.Vendor != ln.vendor {
		return target{}, fmt.Errorf("model %q is not served by credential lane %q", model, ln.backendName())
	}
	// Codex selects the subscription by account header; the lane cannot serve
	// without it, so it is part of the identity.
	account := strings.TrimSpace(ln.ep.Headers["ChatGPT-Account-Id"])
	if ln.backendName() == "codex" && account == "" {
		return target{}, fmt.Errorf("credential lane %q has no account identity; run `memcode auth codex` again", ln.backendName())
	}
	copy := ln
	return target{
		lane: ln.backendName(), provider: m.Vendor, account: account,
		credential: credentialID(ln.ep.Name, ln.ep.Key, ln.ep.Tokens != nil),
		wireModel:  m.ID, destination: ln.ep.BaseURL, capabilities: catalogCaps(m), c: ln.c, ln: &copy,
	}, nil
}

// resolveTarget finds the current serving identity for (model, lane).
func (l *Lazy) resolveTarget(model, laneName string) (target, error) {
	if laneName == LaneGateway || laneName == LaneEndpoint {
		return baseTarget(l.c.Load(), model, laneName)
	}
	for _, ln := range l.laneSet() {
		if ln.backendName() == laneName {
			if ln.c == nil {
				break
			}
			return laneTarget(ln, model)
		}
	}
	return target{}, fmt.Errorf("credential lane %q is not attached; select an attached lane", laneName)
}

// defaultLane names the lane the configured credentials serve model on: the
// model's vendor lane when one is attached, else the base connection. It is
// the same family rule route uses, evaluated ONCE at binding time.
func (l *Lazy) defaultLane(model string) (string, error) {
	base := l.c.Load()
	vendor := catalog.ModelVendor(model)
	for _, ln := range l.laneSet() {
		if vendor != "" && ln.vendor == vendor {
			return ln.backendName(), nil
		}
	}
	if base != nil {
		return base.laneName(), nil
	}
	if len(l.laneSet()) == 0 {
		return "", ErrNotLoggedIn
	}
	return "", &ErrNoLane{Model: model, Vendor: vendor, Attached: l.Lanes()}
}

func newBinding(t target, model string) (wire.ExecutionBinding, error) {
	if strings.TrimSpace(model) == "" {
		return wire.ExecutionBinding{}, fmt.Errorf("no model selected — run /model to choose one")
	}
	if !validDestination(t.destination) {
		return wire.ExecutionBinding{}, fmt.Errorf("credential lane %q has an invalid destination", t.lane)
	}
	var id [16]byte
	if _, err := rand.Read(id[:]); err != nil {
		return wire.ExecutionBinding{}, fmt.Errorf("creating execution context: %w", err)
	}
	b := t.binding(hex.EncodeToString(id[:]), model)
	return b, b.Validate()
}

// NewExecutionBinding creates a snapshot for an explicitly named lane. The
// caller owns the lifecycle: attaching credentials does not replace a binding.
func (l *Lazy) NewExecutionBinding(model, laneName string) (wire.ExecutionBinding, error) {
	model, laneName = strings.TrimSpace(model), strings.TrimSpace(laneName)
	if model == "" || laneName == "" {
		return wire.ExecutionBinding{}, fmt.Errorf("select both a model and credential lane")
	}
	t, err := l.resolveTarget(model, laneName)
	if err != nil {
		return wire.ExecutionBinding{}, err
	}
	return newBinding(t, model)
}

// DefaultExecutionBinding binds model to the lane its configured credentials
// serve it on.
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
	laneName, err := l.defaultLane(model)
	if err != nil {
		return wire.ExecutionBinding{}, err
	}
	return l.NewExecutionBinding(model, laneName)
}

// checkBound verifies a request against its binding and the lane's CURRENT
// identity. Any difference refuses before a byte is sent.
func checkBound(r wire.Request, t target) (wire.Request, error) {
	b := *r.Binding
	if r.Pin != b.Model || (r.Model != "" && r.Model != b.WireModel) {
		return r, fmt.Errorf("request does not match execution binding (model %s on %s); select again with /model", b.Model, b.Lane)
	}
	if now := t.binding(b.ContextID, b.Model); now != b {
		return r, fmt.Errorf("credential lane %q no longer matches the execution binding (credential, account, destination or model changed); select again with /model", b.Lane)
	}
	r.Pin = b.WireModel
	return r, nil
}

// routeBound selects only the exact lane, credential and destination captured
// by the binding. It never falls back to a different lane or to the gateway.
func (l *Lazy) routeBound(r wire.Request) (wire.Request, *conn, *lane, error) {
	b := *r.Binding
	if err := b.Validate(); err != nil {
		return r, nil, nil, err
	}
	t, err := l.resolveTarget(b.Model, b.Lane)
	if err != nil {
		return r, nil, nil, fmt.Errorf("bound lane unavailable: %w", err)
	}
	rr, err := checkBound(r, t)
	if err != nil {
		return r, nil, nil, err
	}
	return rr, t.c, t.ln, nil
}

// laneName is the binding lane of a base connection.
func (c *conn) laneName() string {
	if c.ep == nil {
		return LaneGateway
	}
	return LaneEndpoint
}

// NewExecutionBinding binds a model to this connection (non-lazy callers).
func (c *conn) NewExecutionBinding(model, laneName string) (wire.ExecutionBinding, error) {
	model, laneName = strings.TrimSpace(model), strings.TrimSpace(laneName)
	if model == "" || laneName == "" {
		return wire.ExecutionBinding{}, fmt.Errorf("select both a model and credential lane")
	}
	t, err := baseTarget(c, model, laneName)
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
	return c.NewExecutionBinding(model, c.laneName())
}

// guard is the final pre-transport check on a connection: a bound request
// must match this connection's identity, and an unbound inference request is
// refused. Lane connections are reached only through routeBound, which has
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
		return fmt.Errorf("outbound request does not match execution binding (lane %s); refused before sending", b.Lane)
	}
	return nil
}

// bindingCtxKey carries the session's execution binding to side channels.
type bindingCtxKey struct{}

// WithBinding stamps the session's binding on ctx so model-backed side
// channels (web search/fetch) ride the same lane, or refuse.
func WithBinding(ctx context.Context, b wire.ExecutionBinding) context.Context {
	return context.WithValue(ctx, bindingCtxKey{}, b)
}

// BindingFrom returns the binding stamped by WithBinding.
func BindingFrom(ctx context.Context) (wire.ExecutionBinding, bool) {
	b, ok := ctx.Value(bindingCtxKey{}).(wire.ExecutionBinding)
	return b, ok
}

// ErrSideChannelUnbound: a model-backed side channel cannot run on the bound
// lane. It is refused rather than routed through other credentials.
type ErrSideChannelUnbound struct {
	Capability string
	Lane       string
}

func (e *ErrSideChannelUnbound) Error() string {
	return fmt.Sprintf("%s is not available on the bound credential lane %q (it would run on other credentials); select a lane that provides it with /model <model> <lane>", e.Capability, e.Lane)
}

// boundSide resolves which side channel may serve a bound request: the bound
// lane's native web tools, or the gateway when the binding IS the gateway.
func (l *Lazy) boundSide(b wire.ExecutionBinding, capability string) (nativeWeb, *conn, string, error) {
	t, err := l.resolveTarget(b.Model, b.Lane)
	if err != nil {
		return nil, nil, "", fmt.Errorf("bound lane unavailable: %w", err)
	}
	if now := t.binding(b.ContextID, b.Model); now != b {
		return nil, nil, "", fmt.Errorf("credential lane %q no longer matches the execution binding; select again with /model", b.Lane)
	}
	if t.ln != nil {
		if n, ok := t.c.turn.(*nativeShim); ok && n.web != nil {
			return n.web, nil, "", nil
		}
		return nil, nil, "", &ErrSideChannelUnbound{Capability: capability, Lane: b.Lane}
	}
	if t.lane == LaneGateway && t.c.side != nil {
		return nil, t.c, b.Model, nil
	}
	return nil, nil, "", &ErrSideChannelUnbound{Capability: capability, Lane: b.Lane}
}
