package provcore

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// outbound.go — the LAST check before inference bytes leave the machine. The
// provider layer stamps the execution binding's identity on the request
// context (WithOutbound); every HTTP request a vendor SDK or the compat
// transport makes on that context — the first attempt, its internal retries,
// and any redirect it follows — passes through Guard, which refuses a request
// that goes somewhere else, names another model, or carries another account.
// A refused request is never sent.

// Outbound is the binding identity a request must match, plus the purpose
// labels diagnostics report. It carries no credential material.
type Outbound struct {
	ContextID     string
	Scope         string
	Purpose       string
	Source        string
	Provider      string
	SelectedModel string
	WireModel     string
	Destination   string // the bound base URL; requests must stay under it
	AccountHeader string // header that selects the account, when the source uses one
	Account       string // its required value
}

type outboundKey struct{}

// WithOutbound stamps the binding identity requests on ctx must match.
func WithOutbound(ctx context.Context, o Outbound) context.Context {
	return context.WithValue(ctx, outboundKey{}, o)
}

// OutboundFrom returns the identity stamped by WithOutbound.
func OutboundFrom(ctx context.Context) (Outbound, bool) {
	o, ok := ctx.Value(outboundKey{}).(Outbound)
	return o, ok
}

// ErrOutboundMismatch: the request would have left on a different
// destination, model or account than its execution binding.
var ErrOutboundMismatch = errors.New("outbound request does not match its execution binding")

// Guard wraps base so every request carrying an Outbound stamp is verified
// before it is sent. Unstamped requests (non-inference plumbing, adapter unit
// tests) pass through; the provider layer refuses unbound inference before it
// reaches a transport.
func Guard(base http.RoundTripper) http.RoundTripper {
	if base == nil {
		base = http.DefaultTransport
	}
	if g, ok := base.(*guard); ok {
		return g
	}
	return &guard{base: base}
}

type guard struct{ base http.RoundTripper }

func (g *guard) RoundTrip(req *http.Request) (*http.Response, error) {
	o, ok := OutboundFrom(req.Context())
	if !ok {
		return g.base.RoundTrip(req)
	}
	actual, err := checkOutbound(req, o)
	diagnose(o, req, actual, err)
	if err != nil {
		return nil, err
	}
	return g.base.RoundTrip(req)
}

// checkOutbound verifies destination, account and wire model, returning the
// model the request actually names ("" when it names none).
func checkOutbound(req *http.Request, o Outbound) (string, error) {
	dest, err := url.Parse(o.Destination)
	if err != nil || dest.Host == "" {
		return "", fmt.Errorf("%w: binding destination %q is invalid", ErrOutboundMismatch, o.Destination)
	}
	if !strings.EqualFold(req.URL.Scheme, dest.Scheme) || !strings.EqualFold(req.URL.Host, dest.Host) {
		return "", fmt.Errorf("%w: %s://%s is not the bound destination %s://%s (redirect or base-URL drift)",
			ErrOutboundMismatch, req.URL.Scheme, req.URL.Host, dest.Scheme, dest.Host)
	}
	if prefix := strings.TrimRight(dest.Path, "/"); prefix != "" && !strings.HasPrefix(req.URL.Path, prefix) {
		return "", fmt.Errorf("%w: path %s is outside the bound destination", ErrOutboundMismatch, req.URL.Path)
	}
	if o.AccountHeader != "" && req.Header.Get(o.AccountHeader) != o.Account {
		return "", fmt.Errorf("%w: the request selects a different account", ErrOutboundMismatch)
	}
	actual, err := requestModel(req)
	if err != nil {
		return "", err
	}
	if actual != "" && o.WireModel != "" && actual != o.WireModel {
		return actual, fmt.Errorf("%w: the request names model %q, bound to %q", ErrOutboundMismatch, actual, o.WireModel)
	}
	return actual, nil
}

// requestModel extracts the model a request names: the JSON body's top-level
// "model" (OpenAI, Anthropic, compat), or the /models/{model}: path segment
// (Gemini). The body is restored for the real send.
func requestModel(req *http.Request) (string, error) {
	// Amazon Bedrock runtime: /model/{modelId}/invoke[-with-response-stream] and
	// /model/{modelId}/converse[-stream], the id path-escaped (an ARN carries
	// ':' and '/'). Checked on the escaped path so an escaped '/' stays inside
	// the segment.
	if ep := req.URL.EscapedPath(); strings.HasPrefix(ep, "/model/") {
		seg := strings.TrimPrefix(ep, "/model/")
		if j := strings.Index(seg, "/"); j >= 0 {
			seg = seg[:j]
		}
		if id, err := url.PathUnescape(seg); err == nil && id != "" {
			return id, nil
		}
	}
	if i := strings.Index(req.URL.Path, "/models/"); i >= 0 {
		rest := req.URL.Path[i+len("/models/"):]
		if j := strings.IndexAny(rest, ":/"); j >= 0 {
			rest = rest[:j]
		}
		if rest != "" {
			return rest, nil
		}
	}
	if req.Body == nil || req.Body == http.NoBody {
		return "", nil
	}
	var raw []byte
	if req.GetBody != nil {
		rc, err := req.GetBody()
		if err != nil {
			return "", err
		}
		raw, err = io.ReadAll(rc)
		rc.Close()
		if err != nil {
			return "", err
		}
	} else {
		var err error
		raw, err = io.ReadAll(req.Body)
		req.Body.Close()
		if err != nil {
			return "", err
		}
		req.Body = io.NopCloser(bytes.NewReader(raw))
		req.GetBody = func() (io.ReadCloser, error) { return io.NopCloser(bytes.NewReader(raw)), nil }
	}
	var body struct {
		Model string `json:"model"`
	}
	if json.Unmarshal(raw, &body) != nil {
		return "", nil // not a JSON body: nothing names a model
	}
	return body.Model, nil
}

// EnvInferenceDiag opts in to outbound inference diagnostics: "1" writes JSON
// lines to ~/.memcode/diagnostics/inference.jsonl, any other value is the file
// path to write. Off by default.
const EnvInferenceDiag = "MEMCODE_INFERENCE_DIAG"

var diagMu sync.Mutex

// diagnose records one verified (or refused) outbound inference request: the
// execution context, selected and actual model, provider, source, purpose and
// destination. Never headers, query strings, bodies or credentials.
func diagnose(o Outbound, req *http.Request, actual string, err error) {
	v := strings.TrimSpace(os.Getenv(EnvInferenceDiag))
	if v == "" || v == "0" {
		return
	}
	path := v
	if v == "1" || strings.EqualFold(v, "true") {
		home, herr := os.UserHomeDir()
		if herr != nil {
			return
		}
		path = filepath.Join(home, ".memcode", "diagnostics", "inference.jsonl")
	}
	rec := map[string]any{
		"time": time.Now().UTC().Format(time.RFC3339Nano), "context_id": o.ContextID, "scope": o.Scope,
		"purpose": o.Purpose, "source": o.Source, "provider": o.Provider,
		"selected_model": o.SelectedModel, "wire_model": o.WireModel, "actual_model": actual,
		"method": req.Method, "host": req.URL.Host, "path": req.URL.Path, "outcome": "sent",
	}
	if err != nil {
		rec["outcome"] = "refused: " + err.Error()
	}
	line, merr := json.Marshal(rec)
	if merr != nil {
		return
	}
	diagMu.Lock()
	defer diagMu.Unlock()
	if os.MkdirAll(filepath.Dir(path), 0o700) != nil {
		return
	}
	f, ferr := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if ferr != nil {
		return
	}
	defer f.Close()
	_, _ = f.Write(append(line, '\n'))
}
