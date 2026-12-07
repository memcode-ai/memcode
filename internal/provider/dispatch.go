package provider

import (
	"strings"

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

// classifyQuotaErr wraps a source's terminal quota/rate failure as
// ErrQuotaExhausted. 400/404 (bad request / unknown model — e.g. an id the
// codex backend doesn't serve) are ordinary errors and pass through: a
// model-404 must never read as "subscription exhausted".
func classifyQuotaErr(cs *credSource, err error) error {
	if err == nil {
		return nil
	}
	code, hdr, isAPI := provcore.APIErrorInfo(err)
	if !isAPI {
		// Compat sources (copilot) surface plain "… http NNN: …" errors rather
		// than extractor-typed SDK errors — sniff the status from the text.
		code = sniffHTTPStatus(err.Error())
	}
	if code != 429 && code != 402 {
		return err
	}
	exh := &ErrQuotaExhausted{
		Source: cs.info(),
		Status: code,
		Err:    err,
	}
	if hdr != nil {
		if d := provcore.RetryAfter(hdr); d > 0 {
			exh.ResetAt = timeNow().Add(d)
		}
	}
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
