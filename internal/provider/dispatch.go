package provider

import (
	"errors"
	"strings"

	"github.com/memcode-ai/memcode/internal/bedrock"
	"github.com/memcode-ai/memcode/internal/providers/provcore"
	"github.com/memcode-ai/memcode/internal/wire"
)

// routeInference is the ONLY dispatch path: a request is served by its
// execution binding's source, or refused. There is no family routing, no
// default source and no gateway fallback.
func (l *Lazy) routeInference(r wire.Request) (wire.Request, *conn, *credSource, error) {
	if r.Binding != nil {
		return l.routeBound(r)
	}
	if !l.Connected() {
		return r, nil, nil, ErrNotLoggedIn
	}
	return r, nil, nil, ErrMissingBinding
}

// classifyQuotaErr wraps a source's usage/rate/credit/quota failure as
// ErrQuotaExhausted, carrying the provider's structured reset metadata
// (provcore.Classify). 400/404 (bad request / unknown model — e.g. an id the
// codex backend doesn't serve) are ordinary errors and pass through: a
// model-404 must never read as "subscription exhausted". A limit with a known
// reset is published to the usage gate so every agent on the same credential
// waits instead of rediscovering it.
func classifyQuotaErr(cs *credSource, b *wire.ExecutionBinding, err error) error {
	if err == nil {
		return nil
	}
	var be *bedrock.Error
	if errors.As(err, &be) && be.Class != bedrock.ErrRateLimit {
		return err // a classified Bedrock failure carries its own remedy
	}
	lim := provcore.Classify(err)
	code := lim.Status
	if code == 0 {
		// Compat sources (copilot) surface plain "… http NNN: …" errors rather
		// than extractor-typed SDK errors — sniff the status from the text.
		code = sniffHTTPStatus(err.Error())
	}
	switch lim.Class {
	case provcore.ClassUsageLimit, provcore.ClassCreditsExhausted, provcore.ClassQuota:
	case provcore.ClassRateLimit:
	default:
		if code != 429 && code != 402 {
			return err
		}
		lim.Class = provcore.ClassRateLimit
		if code == 402 {
			lim.Class = provcore.ClassCreditsExhausted
		}
	}
	if code == 0 {
		code = 429
	}
	model := ""
	if b != nil {
		model = b.Model
	}
	exh := &ErrQuotaExhausted{
		Source:  cs.info(),
		Status:  code,
		ResetAt: lim.ResetAt,
		Class:   lim.Class,
		Window:  lim.Window,
		Credits: lim.Credits,
		Key:     gateKey(b, model, lim.ModelScope),
		Err:     err,
	}
	gate.record(exh)
	return exh
}

// sniffHTTPStatus extracts an "http NNN" status from a textual transport
// error, 0 when absent.
func sniffHTTPStatus(msg string) int {
	i := strings.Index(msg, "http ")
	if i < 0 || i+8 > len(msg) {
		return 0
	}
	n := 0
	for _, ch := range msg[i+5 : i+8] {
		if ch < '0' || ch > '9' {
			return 0
		}
		n = n*10 + int(ch-'0')
	}
	return n
}

// restamp overwrites the response's backend with the source's provenance name
// so the via-label, ledger split, and $0 costing are per-turn accurate.
func restamp(resp *wire.Response, cs *credSource) {
	if cs != nil {
		resp.Backend = cs.name()
	}
}
