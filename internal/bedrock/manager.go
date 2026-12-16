package bedrock

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/bedrock"
	"github.com/aws/aws-sdk-go-v2/service/pricing"
	sq "github.com/aws/aws-sdk-go-v2/service/servicequotas"

	"github.com/memcode-ai/memcode/catalog"
	"github.com/memcode-ai/memcode/internal/wire"
)

// Expiration policies. Each kind of state ages on its own clock, so a refresh
// of one never forces a refetch of the others:
//
//	credentials   — the SDK's own credential cache (refreshes before expiry);
//	                identity is re-verified with STS whenever the access key id
//	                changes, and reused for an unchanged key (IdentityTTL)
//	catalog       — CatalogTTL, refreshed in the background; the last good
//	                catalog is served until a refresh succeeds
//	access        — AccessTTL per model metadata check; QuotaTTL for the
//	                applied-quota listing
//	pricing       — priceTTL (pricing.go)
const (
	CatalogTTL = 24 * time.Hour
	AccessTTL  = time.Hour
	QuotaTTL   = 6 * time.Hour
)

// Phase is what a connection's background work is doing right now.
type Phase string

const (
	PhaseIdle        Phase = ""
	PhaseSigningIn   Phase = "signing in"
	PhaseDiscovering Phase = "discovering models"
	PhaseAccess      Phase = "checking access"
	PhasePricing     Phase = "loading prices"
	PhaseReady       Phase = "ready"
	PhaseError       Phase = "error"
)

// Status is a connection's observable progress, for the UI.
type Status struct {
	Phase       Phase
	Step        string // the step within the phase ("inference profiles")
	Done, Total int    // progress within the phase when countable
	Err         error  // set with PhaseError (the last good catalog is still served)
	Since       time.Time
}

// Busy reports whether background work is in progress.
func (s Status) Busy() bool {
	return s.Phase == PhaseSigningIn || s.Phase == PhaseDiscovering || s.Phase == PhaseAccess || s.Phase == PhasePricing
}

// String renders the status for a footer or a progress line.
func (s Status) String() string {
	switch {
	case s.Phase == PhaseError && s.Err != nil:
		return "error: " + s.Err.Error()
	case s.Total > 0:
		return fmt.Sprintf("%s %d/%d", s.Phase, s.Done, s.Total)
	case s.Step != "":
		return string(s.Phase) + " (" + s.Step + ")"
	}
	return string(s.Phase)
}

// Manager owns one connection's live state: the authenticated session, the
// discovery catalog, the access book and the price book. Safe for concurrent
// use. Sign-in and discovery are single-flight: concurrent callers share one
// in-progress attempt instead of repeating STS or listing calls.
type Manager struct {
	mu      sync.Mutex
	conn    Connection
	sess    *Session
	openErr error
	openAt  time.Time
	opening chan struct{} // non-nil while a sign-in is in flight
	cat     *Catalog
	primed  bool          // cat/access came from disk before sign-in (display only)
	refresh chan struct{} // non-nil while a discovery is in flight
	refErr  error         // result of the in-flight/last discovery
	started chan struct{} // closed when Start's initial pass finishes
	usable  chan struct{} // closed once Start has signed in and has a catalog (prices/quotas may still load)
	access  *AccessBook
	prices  *PriceBook
	status  Status
	subs    []func()

	// test seams
	control func(aws.Config) ControlAPI
	quotas  func(aws.Config) QuotaAPI
	meta    func(aws.Config) MetadataAPI
	price   func(aws.Config) PricingAPI
	mantle  func(*Session) MantleLister
	opener  func(context.Context, Connection) (*Session, error)
	// publicPrice fetches the public price list (a plain HTTPS client that
	// never carries AWS credentials).
	publicPrice func(ctx context.Context, region string) (*PriceBook, error)
}

// NewManager returns an unopened manager for conn.
func NewManager(conn Connection) *Manager {
	return &Manager{conn: conn,
		control: func(c aws.Config) ControlAPI { return bedrock.NewFromConfig(c) },
		quotas:  func(c aws.Config) QuotaAPI { return sq.NewFromConfig(c) },
		meta:    func(c aws.Config) MetadataAPI { return bedrock.NewFromConfig(c) },
		price: func(c aws.Config) PricingAPI {
			cc := c.Copy()
			cc.Region = "us-east-1" // the Price List Query API endpoint
			return pricing.NewFromConfig(cc)
		},
		mantle: NewMantleLister,
		opener: Open,
		publicPrice: func(ctx context.Context, region string) (*PriceBook, error) {
			return FetchPublicPrices(ctx, nil, region)
		},
	}
}

// Conn returns the connection.
func (m *Manager) Conn() Connection {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.conn
}

// IdentityNote is a short, in-memory (no network) caution for the footer:
// "root" when signed in as the account root user, "unverified" when the
// identity cannot be established (a Bedrock API key reveals neither account
// nor user, so root use cannot be ruled out), "" otherwise or before sign-in.
func (m *Manager) IdentityNote() string {
	m.mu.Lock()
	s := m.sess
	m.mu.Unlock()
	switch {
	case s == nil:
		return ""
	case s.Bearer != "":
		return "unverified"
	case s.Identity.Root():
		return "root"
	}
	return ""
}

// SourceName is the binding source name.
func (m *Manager) SourceName() string { return m.Conn().SourceName() }

// Subscribe registers fn to run (on its own goroutine) whenever the status,
// catalog or access state changes.
func (m *Manager) Subscribe(fn func()) {
	m.mu.Lock()
	m.subs = append(m.subs, fn)
	m.mu.Unlock()
}

func (m *Manager) notify() {
	m.mu.Lock()
	subs := append([]func(){}, m.subs...)
	m.mu.Unlock()
	for _, fn := range subs {
		go fn()
	}
}

// Status returns the connection's current background status.
func (m *Manager) Status() Status {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.status
}

func (m *Manager) setStatus(st Status) {
	st.Since = time.Now()
	m.mu.Lock()
	m.status = st
	m.mu.Unlock()
	m.notify()
}

// Prime loads the connection's last good catalog, access book and price book
// from disk for its last verified identity, with no network and no
// credential access, so models can be listed the moment memcode starts. The
// primed state is display-only: nothing binds until a real sign-in confirms
// the identity, and a sign-in as anyone else discards it.
func (m *Manager) Prime() {
	conn := m.Conn()
	id, region, ok := LastIdentity(conn)
	if !ok {
		return
	}
	ghost := &Session{Conn: conn, Region: region, Identity: id}
	cat, _ := LoadCatalog(ghost)
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.sess != nil || m.cat != nil {
		return
	}
	if cat != nil {
		m.cat, m.primed = cat, true
	}
	m.access = LoadAccess(ghost)
	m.prices = LoadPrices(region)
}

// StartAsync begins the connection's background start-up (see Start) and
// returns at once. Resolve calls made before it finishes wait for it (bounded
// by their own context) instead of failing on a missing catalog.
func (m *Manager) StartAsync(ctx context.Context, cancel context.CancelFunc) {
	m.mu.Lock()
	done := make(chan struct{})
	m.started, m.usable = done, make(chan struct{})
	m.mu.Unlock()
	go func() {
		defer cancel()
		defer close(done)
		m.Start(ctx)
	}()
}

// Usable reports whether the connection is signed in with a catalog that
// belongs to that identity — i.e. binding needs no network beyond checks.
func (m *Manager) Usable() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.sess != nil && m.cat != nil && !m.primed
}

// WaitUsable blocks until the start-up pass has signed in and has a catalog
// (or has finished, or ctx ends); prices and quotas may still be loading.
func (m *Manager) WaitUsable(ctx context.Context) error {
	m.mu.Lock()
	usable, started := m.usable, m.started
	m.mu.Unlock()
	if usable != nil {
		select {
		case <-usable:
		case <-started:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	if m.Catalog() == nil {
		if err := m.LastError(); err != nil {
			return err
		}
		if st := m.Status(); st.Err != nil {
			return st.Err
		}
		return ErrNotDiscovered
	}
	return nil
}

// Start runs the connection's start-up pass: sign in (reusing the verified
// identity for an unchanged key), then discover only if the catalog is
// missing or older than CatalogTTL, then load prices if stale. Bounded by
// ctx. Safe to call more than once; each pass reports progress via Status.
func (m *Manager) Start(ctx context.Context) {
	m.setStatus(Status{Phase: PhaseSigningIn})
	s, err := m.Session(ctx)
	if err != nil {
		m.setStatus(Status{Phase: PhaseError, Err: err})
		return
	}
	if cat := m.Catalog(); cat == nil {
		if _, err := m.discover(ctx, false); err != nil {
			m.setStatus(Status{Phase: PhaseError, Err: err})
			return
		}
	}
	m.markUsable()
	if cat := m.Catalog(); time.Since(cat.FetchedAt) > CatalogTTL {
		if _, err := m.discover(ctx, false); err != nil {
			m.setStatus(Status{Phase: PhaseError, Err: err}) // the stale catalog keeps serving
			return
		}
	}
	if m.Prices().Stale() {
		_ = m.RefreshPrices(ctx, false) // unpriced until it works; never fatal
	}
	// Applied quotas (a slow, paginated listing — 1,000+ quotas) are only
	// ever read in the background or on an explicit test/refresh, never on
	// a path that blocks binding.
	if s.Bearer == "" {
		m.setStatus(Status{Phase: PhaseAccess, Step: "applied quotas"})
		_ = m.refreshQuotas(ctx, false)
	}
	if s.Bearer == "" {
		m.CheckPendingAccess(ctx) // free metadata only; narrows the model picker as results land
	}
	m.setStatus(Status{Phase: PhaseReady})
}

func (m *Manager) markUsable() {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.usable != nil {
		select {
		case <-m.usable:
		default:
			close(m.usable)
		}
	}
}

// reopenAfter throttles re-authentication attempts after a failure so a
// request loop never hammers STS; an explicit Reopen bypasses it.
const reopenAfter = 5 * time.Second

// Session returns the authenticated session. It signs in on first use, joins
// a sign-in already in flight, re-verifies the identity when the credential
// key changed (refreshed or switched credentials), and retries a failed
// sign-in at most every reopenAfter.
func (m *Manager) Session(ctx context.Context) (*Session, error) {
	for {
		m.mu.Lock()
		if s := m.sess; s != nil {
			m.mu.Unlock()
			if !s.KeyChanged(ctx) {
				return s, nil
			}
			return m.signIn(ctx, false) // joins a re-verification already in flight
		}
		if ch := m.opening; ch != nil {
			m.mu.Unlock()
			select {
			case <-ch:
				continue
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}
		if m.openErr != nil && time.Since(m.openAt) < reopenAfter {
			err := m.openErr
			m.mu.Unlock()
			return nil, err
		}
		m.mu.Unlock()
		return m.signIn(ctx, false)
	}
}

// Reopen forces re-authentication now (after a login, or to detect an
// account switch). The catalog and access book reload for the new identity.
func (m *Manager) Reopen(ctx context.Context) (*Session, error) { return m.signIn(ctx, true) }

// signIn is the single-flight sign-in: without force it joins an attempt
// already in flight and shares its result; force (an explicit Reopen) awaits
// any in-flight attempt and then opens anew.
func (m *Manager) signIn(ctx context.Context, force bool) (*Session, error) {
	m.mu.Lock()
	for m.opening != nil {
		ch := m.opening
		m.mu.Unlock()
		select {
		case <-ch:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
		m.mu.Lock()
		if !force && (m.sess != nil || m.openErr != nil) {
			s, err := m.sess, m.openErr
			m.mu.Unlock()
			return s, err
		}
	}
	ch := make(chan struct{})
	m.opening = ch
	conn := m.conn
	m.mu.Unlock()

	s, err := m.opener(ctx, conn)

	m.mu.Lock()
	m.opening = nil
	close(ch)
	m.openAt = time.Now()
	if err != nil {
		m.sess, m.openErr = nil, err
		m.mu.Unlock()
		m.notify()
		return nil, err
	}
	m.sess, m.openErr = s, nil
	changed := false
	if m.cat != nil && (m.cat.Principal != s.CredentialID() || m.cat.Region != s.Region) {
		m.cat, changed = nil, true // identity or region changed: never serve another account's catalog
	}
	if m.cat == nil {
		if c, _ := LoadCatalog(s); c != nil {
			m.cat, changed = c, true
		}
	}
	m.primed = false
	if m.access == nil || m.access.Principal != s.CredentialID() || m.access.Region != s.Region {
		m.access, changed = LoadAccess(s), true
	}
	if m.prices == nil || m.prices.Region != s.Region {
		m.prices = LoadPrices(s.Region)
	}
	m.mu.Unlock()
	if changed {
		m.notify()
	}
	return s, nil
}

// LastError is the last authentication error (nil when open).
func (m *Manager) LastError() error {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.openErr
}

// Catalog returns the current catalog (nil before the first discovery). It
// may be the primed, not-yet-signed-in snapshot; Resolve never binds on that.
func (m *Manager) Catalog() *Catalog {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.cat
}

// EnsureCatalog returns the cached catalog, discovering once if none exists.
func (m *Manager) EnsureCatalog(ctx context.Context) (*Catalog, error) {
	if _, err := m.Session(ctx); err != nil {
		return m.Catalog(), err
	}
	if c := m.Catalog(); c != nil {
		return c, nil
	}
	return m.discover(ctx, false) // quotas load lazily (first bind/test/status)
}

// Refresh re-runs discovery and the quota listing. On failure the previous
// catalog stays in place (and on disk) and the error is returned.
func (m *Manager) Refresh(ctx context.Context) (*Catalog, error) { return m.discover(ctx, true) }

// discover is the single-flight discovery: a caller arriving while one is in
// flight waits for it and shares its result.
func (m *Manager) discover(ctx context.Context, quotas bool) (*Catalog, error) {
	m.mu.Lock()
	if ch := m.refresh; ch != nil {
		m.mu.Unlock()
		select {
		case <-ch:
		case <-ctx.Done():
			return m.Catalog(), ctx.Err()
		}
		m.mu.Lock()
		cat, err := m.cat, m.refErr
		m.mu.Unlock()
		if quotas && err == nil {
			m.refreshQuotas(ctx, true)
		}
		return cat, err
	}
	ch := make(chan struct{})
	m.refresh = ch
	m.mu.Unlock()

	cat, err := m.runDiscovery(ctx, quotas)

	m.mu.Lock()
	m.refresh, m.refErr = nil, err
	close(ch)
	m.mu.Unlock()
	return cat, err
}

func (m *Manager) runDiscovery(ctx context.Context, quotas bool) (*Catalog, error) {
	s, err := m.Session(ctx)
	if err != nil {
		return m.Catalog(), err
	}
	m.setStatus(Status{Phase: PhaseDiscovering})
	// Applied quotas (a long, serial listing) load concurrently with the
	// model listings instead of after them.
	var qerr error
	var qdone chan struct{}
	if quotas && s.Bearer == "" {
		qdone = make(chan struct{})
		go func() {
			defer close(qdone)
			qerr = m.refreshQuotas(ctx, true)
		}()
	}
	progress := func(step string, done, total int) {
		m.setStatus(Status{Phase: PhaseDiscovering, Step: step, Done: done, Total: total})
	}
	cat, err := DiscoverWithProgress(ctx, s, m.control(s.Config), m.mantle(s), progress)
	if err != nil {
		if qdone != nil {
			<-qdone
		}
		m.setStatus(Status{Phase: PhaseError, Err: err})
		return m.Catalog(), err
	}
	_ = SaveCatalog(s, cat)
	m.mu.Lock()
	m.cat, m.primed = cat, false
	m.mu.Unlock()
	if quotas {
		if s.Bearer != "" {
			cat.Warnings = append(cat.Warnings, "applied quotas need AWS credentials (SigV4); a Bedrock API key cannot read Service Quotas, so zero-quota detection is unavailable")
		} else if qdone != nil {
			m.setStatus(Status{Phase: PhaseAccess, Step: "applied quotas"})
			<-qdone
			if qerr != nil {
				cat.Warnings = append(cat.Warnings, "reading applied quotas: "+qerr.Error())
			}
		}
	}
	m.setStatus(Status{Phase: PhaseReady})
	return cat, nil
}

// RefreshPrices re-reads AWS list prices when stale (or force). The public,
// unauthenticated AWS Price List bulk files are the source for every auth
// method — no credentials are sent and no pricing:GetProducts permission is
// needed, so a Bedrock API key gets estimates too. The signed Price List
// Query API is the fallback when the public files cannot be read and SigV4
// credentials exist. Failure keeps the previous book.
func (m *Manager) RefreshPrices(ctx context.Context, force bool) error {
	region := m.Conn().Region
	var s *Session
	if ss, err := m.Session(ctx); err == nil {
		s, region = ss, ss.Region
	} else if region == "" {
		return err
	}
	m.mu.Lock()
	cur := m.prices
	m.mu.Unlock()
	if !force && !cur.Stale() {
		return nil
	}
	m.setStatus(Status{Phase: PhasePricing})
	b, err := m.publicPrice(ctx, region)
	if err != nil && s != nil && s.Bearer == "" {
		if b2, err2 := FetchPrices(ctx, m.price(s.Config), region); err2 == nil {
			b, err = b2, nil
		}
	}
	if err != nil {
		m.setStatus(Status{Phase: PhaseReady}) // unpriced is not a connection error
		return err
	}
	m.mu.Lock()
	m.prices = b
	m.mu.Unlock()
	m.setStatus(Status{Phase: PhaseReady})
	return nil
}

// Resolved is everything needed to bind and serve one model on this
// connection.
type Resolved struct {
	Model   Model
	Choice  RouteChoice
	Caps    Capability
	Session *Session
	Base    string // binding destination
	Limits  Limits // context window / max output for this target, with their source
}

// ErrNotDiscovered: the model is not in this connection's catalog.
var ErrNotDiscovered = errors.New("not offered by this Bedrock connection")

// ErrDiscovering: the connection has no catalog yet and discovery is running.
var ErrDiscovering = errors.New("bedrock discovery is still running for this connection — try again in a moment")

// Resolve maps a canonical model id (or catalog label) onto this
// connection's exact target. It needs a signed-in session (joining one in
// flight); with no catalog yet it waits for the start-up pass, bounded by ctx.
func (m *Manager) Resolve(ctx context.Context, model string) (Resolved, error) {
	s, err := m.Session(ctx)
	if err != nil {
		return Resolved{}, err
	}
	cat := m.Catalog()
	if cat == nil {
		m.mu.Lock()
		started, inflight := m.started, m.refresh
		m.mu.Unlock()
		for _, ch := range []chan struct{}{started, inflight} {
			if ch == nil {
				continue
			}
			select {
			case <-ch:
			case <-ctx.Done():
				return Resolved{}, ErrDiscovering
			}
		}
		cat = m.Catalog()
	}
	bm, ok := cat.Lookup(model)
	if !ok {
		return Resolved{}, ErrNotDiscovered
	}
	rc, err := Choose(bm, m.Conn())
	if err != nil {
		return Resolved{}, err
	}
	m.mu.Lock()
	v := Verified{}
	if m.access != nil {
		if a := m.access.Models[bm.ID]; a.Verified.Target == rc.Target.InvocationID {
			v = a.Verified
		}
	}
	m.mu.Unlock()
	caps := EffectiveOn(bm, v, rc.Route)
	return Resolved{Model: bm, Choice: rc, Caps: caps, Session: s, Base: rc.Base(s.Region), Limits: LimitsFor(bm, caps, m.Conn())}, nil
}

// Serves reports (without network) whether the catalog offers model.
func (m *Manager) Serves(model string) bool {
	_, ok := m.Catalog().Lookup(model)
	return ok
}

// Access returns the stored access record for a model, with its state
// derived for the target the connection's routing currently chooses.
func (m *Manager) Access(id string) Access {
	cat := m.Catalog()
	conn := m.Conn()
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.access == nil {
		return Access{State: StateDiscovered}
	}
	if bm, ok := cat.Find(id); ok {
		if rc, err := Choose(bm, conn); err == nil {
			return m.access.For(bm, rc)
		}
	}
	a, ok := m.access.Models[id]
	if !ok {
		a.State = StateDiscovered
	}
	return a
}

// AccessFor derives the state of the exact resolved target (no network).
func (m *Manager) AccessFor(r Resolved) Access {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.access == nil {
		return Access{State: StateDiscovered, Target: r.Choice.Target.InvocationID}
	}
	return m.access.For(r.Model, r.Choice)
}

// CheckAccess runs the free metadata checks for a model on its route.
func (m *Manager) CheckAccess(ctx context.Context, r Resolved) Access {
	return m.checkAccess(ctx, r, false)
}

// CheckAccessFresh is CheckAccess that reuses a metadata check for the same
// target younger than maxAge (no network then).
func (m *Manager) CheckAccessFresh(ctx context.Context, r Resolved, maxAge time.Duration) Access {
	a := m.AccessFor(r)
	if !a.CheckedAt.IsZero() && time.Since(a.CheckedAt) < maxAge && a.State != StateDiscovered {
		return a
	}
	return m.CheckAccess(ctx, r)
}

// RecheckAccess forces fresh quotas and metadata for one target — the
// explicit retest path for a model whose stored state may be stale.
func (m *Manager) RecheckAccess(ctx context.Context, r Resolved) Access {
	return m.checkAccess(ctx, r, true)
}

func (m *Manager) checkAccess(ctx context.Context, r Resolved, forceQuotas bool) Access {
	m.mu.Lock()
	book := m.access
	m.mu.Unlock()
	if book == nil {
		return Access{State: StateDiscovered}
	}
	if forceQuotas {
		_ = m.refreshQuotas(ctx, true) // explicit retest: read them now
	} // otherwise the stored quotas (kept fresh in the background) are used
	res := FetchMeta(ctx, m.meta(r.Session.Config), r.Model, r.Choice)
	m.mu.Lock()
	a := book.Apply(r.Model, r.Choice, res)
	m.mu.Unlock()
	m.saveAccess()
	m.notify()
	return a
}

// RecordSuccess marks a model verified by a real inference.
func (m *Manager) RecordSuccess(r Resolved, v Verified) {
	m.mu.Lock()
	if m.access != nil {
		prev := m.access.Models[r.Model.ID]
		m.access.RecordSuccess(r.Model.ID, r.Choice, v)
		if prev.State == StateVerified && prev.Verified.Target == r.Choice.Target.InvocationID && v.Tools == Unknown && prev.LastErrorAt.Before(prev.Verified.At) {
			m.mu.Unlock()
			return // nothing new: skip the disk write on every turn
		}
	}
	m.mu.Unlock()
	m.saveAccess()
	m.notify()
}

// RecordFailure stores a classified inference failure on the resolved target.
func (m *Manager) RecordFailure(r Resolved, e *Error) {
	m.mu.Lock()
	if m.access != nil {
		m.access.RecordFailure(r.Model.ID, r.Choice, e)
	}
	m.mu.Unlock()
	m.saveAccess()
	m.notify()
}

// ZeroQuota reports whether the stored quotas show 0 for the exact target's
// quota scope (global profile, geo profile, in-Region, or bedrock-mantle).
func (m *Manager) ZeroQuota(r Resolved) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.access == nil {
		return false
	}
	sc := scopeOf(r.Choice)
	if sc == "" {
		return false
	}
	v, ok := m.access.QuotasFor(r.Model)[sc]
	return ok && v == 0
}

func (m *Manager) saveAccess() {
	m.mu.Lock()
	s, b := m.sess, m.access
	var cp AccessBook
	if b != nil {
		cp = *b
		cp.Models = make(map[string]Access, len(b.Models))
		for k, v := range b.Models {
			cp.Models[k] = v
		}
		cp.Quotas = append([]Quota(nil), b.Quotas...)
	}
	m.mu.Unlock()
	if s != nil && b != nil {
		_ = SaveAccess(s, &cp)
	}
}

// Rates returns the AWS list-price card for a resolved target; ok=false
// means unpriced.
func (m *Manager) Rates(r Resolved) (wire.RateCard, bool) {
	m.mu.Lock()
	pb := m.prices
	m.mu.Unlock()
	return pb.RatesFor(r.Model, r.Choice)
}

// Prices returns the current price book (nil if none).
func (m *Manager) Prices() *PriceBook {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.prices
}

// DynamicModels are the catalog entries to register for models the shipped
// catalog does not know. Capabilities carry only established facts.
func (m *Manager) DynamicModels() []catalog.CatalogModel {
	cat := m.Catalog()
	if cat == nil {
		return nil
	}
	conn := m.Conn()
	verified := map[string]Verified{}
	m.mu.Lock()
	prices := m.prices
	if m.access != nil {
		for id, a := range m.access.Models {
			verified[id] = a.Verified
		}
	}
	m.mu.Unlock()
	var out []catalog.CatalogModel
	for _, bm := range cat.Models {
		if bm.CatalogID != "" {
			continue
		}
		v := verified[bm.ID]
		c := Effective(bm, v)
		desc := "via Amazon Bedrock"
		if !AgentReady(c) {
			if c.Tools == No {
				desc = "no tool use — advisor questions only, not an agent model"
			} else {
				desc = "tool use unverified — run /bedrock test " + bm.ID
			}
		}
		if bm.Lifecycle == "LEGACY" {
			desc += " · legacy"
		}
		l := LimitsFor(bm, c, conn)
		if n := LimitsNote(l, bm.ID); n != "" {
			desc += " · " + n
		}
		cm := catalog.CatalogModel{
			ID: bm.ID, Label: bm.ID, Vendor: DynamicVendor, Name: bm.Name, Group: bm.Provider,
			Desc: desc, Window: l.Window, MaxOutput: l.MaxOutput, Vision: bm.Vision(),
			PDF: c.Documents == Yes, Reasoning: c.Reasoning == Yes, Pinnable: true,
		}
		// AWS's list price for the target routing chooses, when the Price
		// List carries this exact model; otherwise no price at all.
		if rc, err := Choose(bm, conn); err == nil {
			if card, ok := prices.RatesFor(bm, rc); ok {
				cm.PriceIn, cm.PriceOut, cm.PriceCacheRead = card.Input, card.Output, card.CacheRead
			}
		}
		out = append(out, cm)
	}
	return out
}

// Selectable reports whether the default model selector may offer model: this
// account's access is verified, or available per the free metadata check.
// Agreement-required, restricted, zero-quota and not-yet-checked models are
// hidden (they stay listed, with their state, by /bedrock models). A bearer-key
// session cannot run the metadata checks, so there access is unknowable and
// nothing is hidden on that basis.
func (m *Manager) Selectable(model string) bool {
	cat := m.Catalog()
	bm, ok := cat.Lookup(model)
	if !ok {
		return false
	}
	switch m.Access(bm.ID).State {
	case StateVerified, StateUnverified:
		return true
	case StateDiscovered:
		m.mu.Lock()
		defer m.mu.Unlock()
		return m.sess != nil && m.sess.Bearer != ""
	}
	return false
}

// DynamicVendor is the vendor of runtime-registered Bedrock models: only a
// Bedrock connection can serve them (their ids are Bedrock ids).
const DynamicVendor = "bedrock"

// CheckAllAccess runs the free metadata access check (no inference) for every
// discovered model on its current route, 8 at a time, reporting progress.
// force re-reads the applied quotas even when they are fresh. Models without
// a route under the routing restriction are skipped.
func (m *Manager) CheckAllAccess(ctx context.Context, force bool) {
	m.sweepAccess(ctx, force, false)
}

// CheckPendingAccess is the background pass: the same free metadata check
// (never inference), but only for models never checked or checked longer ago
// than AccessTTL, so a warm start makes no calls.
func (m *Manager) CheckPendingAccess(ctx context.Context) {
	m.sweepAccess(ctx, false, true)
}

func (m *Manager) sweepAccess(ctx context.Context, force, pendingOnly bool) {
	s, err := m.Session(ctx)
	cat := m.Catalog()
	if err != nil || cat == nil {
		return
	}
	m.mu.Lock()
	book := m.access
	m.mu.Unlock()
	if book == nil {
		return
	}
	// Quotas (a long serial listing, skipped when fresh) load concurrently
	// with the metadata calls; states are derived once both are in.
	qdone := make(chan struct{})
	go func() {
		defer close(qdone)
		_ = m.refreshQuotas(ctx, force)
	}()
	meta := m.meta(s.Config)
	conn := m.Conn()
	type job struct {
		bm  Model
		rc  RouteChoice
		res MetaResult
	}
	var jobs []*job
	m.mu.Lock()
	for _, bm := range cat.Models {
		if pendingOnly {
			if a, ok := book.Models[bm.ID]; ok && !a.CheckedAt.IsZero() && time.Since(a.CheckedAt) < AccessTTL {
				continue
			}
		}
		if rc, err := Choose(bm, conn); err == nil {
			jobs = append(jobs, &job{bm: bm, rc: rc})
		}
	}
	m.mu.Unlock()
	if pendingOnly && len(jobs) == 0 {
		<-qdone
		return
	}
	m.setStatus(Status{Phase: PhaseAccess, Done: 0, Total: len(jobs)})
	sem := make(chan struct{}, 8)
	var wg sync.WaitGroup
	var dmu sync.Mutex
	done := 0
	for _, j := range jobs {
		if ctx.Err() != nil {
			break
		}
		wg.Add(1)
		sem <- struct{}{}
		go func(j *job) {
			defer wg.Done()
			defer func() { <-sem }()
			j.res = FetchMeta(ctx, meta, j.bm, j.rc)
			dmu.Lock()
			done++
			n := done
			dmu.Unlock()
			if n%8 == 0 || n == len(jobs) {
				m.setStatus(Status{Phase: PhaseAccess, Done: n, Total: len(jobs)})
			}
		}(j)
	}
	wg.Wait()
	select {
	case <-qdone:
	default:
		m.setStatus(Status{Phase: PhaseAccess, Step: "applied quotas"})
		<-qdone
	}
	m.mu.Lock()
	for _, j := range jobs {
		if ctx.Err() != nil {
			break
		}
		book.Apply(j.bm, j.rc, j.res)
	}
	m.mu.Unlock()
	m.saveAccess()
	m.setStatus(Status{Phase: PhaseReady})
}

// refreshQuotas reloads applied quotas when older than QuotaTTL (or force).
// Network outside the lock; a failure keeps the previous list.
func (m *Manager) refreshQuotas(ctx context.Context, force bool) error {
	s, err := m.Session(ctx)
	if err != nil {
		return err
	}
	if s.Bearer != "" {
		return nil // Service Quotas needs SigV4 credentials
	}
	m.mu.Lock()
	book := m.access
	stale := book != nil && (force || book.QuotasAt.IsZero() || time.Since(book.QuotasAt) > QuotaTTL)
	m.mu.Unlock()
	if !stale {
		return nil
	}
	tmp := &AccessBook{}
	if err := tmp.RefreshQuotas(ctx, m.quotas(s.Config)); err != nil {
		return err
	}
	m.mu.Lock()
	book.Quotas, book.QuotasAt = tmp.Quotas, tmp.QuotasAt
	m.mu.Unlock()
	m.saveAccess()
	return nil
}
