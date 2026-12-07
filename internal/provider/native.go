package provider

// native.go — full-fidelity NATIVE endpoints: when the configured endpoint IS
// a provider's own API, the CLI uses the SHARED wire adapter for that
// provider's dialect (the sdk-go providers/* packages) instead of forcing the
// generic chat/completions contract — api.openai.com speaks the Responses API
// (reasoning + tools together, encrypted-reasoning round-trip), exactly the
// same implementation the hosted gateway runs, selected by base URL. One
// implementation per provider protocol, reused everywhere; policy stays in
// the Runner; generic compat endpoints (Ollama, Fireworks, Groq, vLLM, the
// gateway) keep the chat/completions transport.

import (
	"context"
	"errors"
	"net/url"
	"strings"
	"time"

	"github.com/memcode-ai/memcode/internal/providers/anthropic"
	"github.com/memcode-ai/memcode/internal/providers/gemini"
	"github.com/memcode-ai/memcode/internal/providers/openai"
	"github.com/memcode-ai/memcode/internal/providers/provcore"
	"github.com/memcode-ai/memcode/internal/wire"
)

// nativeDefaults maps each native host to the base the vendor SDK would use
// anyway — a configured URL that matches it needs no override; anything else
// (custom port, path prefix, corp proxy on the same hostname) is passed
// through so the user's URL is honored byte-for-byte.
var nativeDefaults = map[string]string{
	"api.openai.com":                    "https://api.openai.com/v1",
	"api.x.ai":                          "https://api.x.ai/v1",
	"api.anthropic.com":                 "https://api.anthropic.com",
	"generativelanguage.googleapis.com": "https://generativelanguage.googleapis.com",
	// The ChatGPT/Codex backend speaks the Responses dialect too — a Codex
	// subscription rides the same adapter, base-overridden to its path.
	"chatgpt.com": "https://chatgpt.com/backend-api/codex",
}

// nativeTurnTransport returns the shared native adapter for an endpoint whose
// base URL is a provider's own API, nil for everything else (generic compat).
func nativeTurnTransport(ep Endpoint) turnTransport {
	u, err := url.Parse(ep.BaseURL)
	if err != nil {
		return nil
	}
	host := strings.ToLower(u.Hostname())
	override := ""
	if def, ok := nativeDefaults[host]; ok {
		if b := strings.TrimRight(ep.BaseURL, "/"); !strings.EqualFold(b, def) {
			override = b
		}
	}
	switch host {
	case "api.openai.com":
		p := openai.NewOpenAI(ep.Key)
		if override != "" {
			p.SetBaseURL(override)
		}
		return &nativeShim{prov: p, web: p}
	case "chatgpt.com":
		// A Codex subscription: the Responses adapter pointed at the ChatGPT
		// backend, carrying the originator + account identity it requires.
		p := openai.NewOpenAI(ep.Key)
		p.SetBaseURL(nativeDefaults[host])
		p.SetExtraHeaders(ep.Headers)
		// The Codex backend rejects the adapter's non-streaming web calls, so
		// they ride its ordinary streamed turn instead.
		return &nativeShim{prov: p, web: turnWeb{t: p}}
	case "api.x.ai":
		p := openai.NewGrok(ep.Key)
		if override != "" {
			p.SetBaseURL(override)
		}
		return &nativeShim{prov: p, web: p}
	case "api.anthropic.com":
		p := anthropic.NewAnthropic(ep.Key)
		if override != "" {
			p.SetBaseURL(override)
		}
		if ep.Tokens != nil {
			p.SetTokenSource(ep.Tokens) // subscription: self-heal expiry / Claude Code re-auth
		}
		return &nativeShim{prov: p, web: p}
	case "generativelanguage.googleapis.com":
		p := gemini.NewGemini(ep.Key)
		if override != "" {
			p.SetBaseURL(override)
		}
		return &nativeShim{prov: p, web: p}
	}
	return nil
}

// nativeProvider is the call surface the shared adapters expose.
type nativeProvider interface {
	Complete(ctx context.Context, r wire.Request) (wire.Response, error)
	Stream(ctx context.Context, r wire.Request, h wire.StreamHandler) (wire.Response, error)
}

// nativeShim adapts a shared wire adapter to the turnTransport seam: it
// finalizes the model (always the bound wire model), composes
// legacy-shaped side calls exactly like the compat transport, and satisfies
// the retry-notify seam (a no-op — the shared adapters run their own bounded
// retry).
type nativeShim struct {
	prov nativeProvider
	web  nativeWeb // the adapter's web side channel; nil when the endpoint can't serve it
}

// nativeWeb is the web side channel the shared adapters expose: a subscription
// or exported key serves web search/fetch on its own credential, on the
// caller's bound wire model — never a model of the adapter's choosing.
type nativeWeb interface {
	WebSearch(ctx context.Context, model, query string) (string, wire.Response, error)
	WebFetch(ctx context.Context, model, url string) (string, wire.Response, error)
}

func (n *nativeShim) finalize(r wire.Request) (wire.Request, error) {
	if r.Mode != "" && r.SystemVolatile == "" {
		var err error
		if r, err = composeDoctrine(r); err != nil {
			return r, err
		}
	}
	// The wire model is the bound one, always: no adapter default stands in.
	r.Model = r.Pin
	if r.Model == "" {
		return r, ErrNoEndpointModel
	}
	return r, nil
}

func (n *nativeShim) Complete(ctx context.Context, r wire.Request) (wire.Response, error) {
	r, err := n.finalize(r)
	if err != nil {
		return wire.Response{}, err
	}
	return n.prov.Complete(ctx, r)
}

func (n *nativeShim) Stream(ctx context.Context, r wire.Request, h wire.StreamHandler) (wire.Response, error) {
	r, err := n.finalize(r)
	if err != nil {
		return wire.Response{}, err
	}
	return n.prov.Stream(ctx, r, h)
}

func (n *nativeShim) SetRetryNotify(func(attempt int, err error, delay time.Duration)) {}

var _ turnTransport = (*nativeShim)(nil)

// turnWeb serves web search as an ordinary streamed turn carrying the native
// web_search tool, for backends that accept nothing else (the Codex
// subscription). The adapter swaps the tool for its vendor's built-in search.
type turnWeb struct {
	t nativeProvider
}

func (w turnWeb) WebSearch(ctx context.Context, model, query string) (string, wire.Response, error) {
	if model == "" {
		return "", wire.Response{}, errors.New("web side channel needs the bound model")
	}
	resp, err := w.t.Stream(ctx, wire.Request{
		Model:    model,
		System:   provcore.WebSearchSystemPrompt,
		Messages: []wire.Message{{Role: "user", Blocks: []wire.Block{wire.TextBlock(query)}}},
		Tools:    []wire.ToolDef{{Name: provcore.WebSearchToolName}},
	}, wire.StreamHandler{})
	return strings.TrimSpace(resp.Text()), resp, err
}

// WebFetch declines: asked to return a page's content, the model refuses
// (live-tested on Codex). The runtime then reads the page with its own local
// HTTP fetch, which also keeps the call off the gateway.
func (w turnWeb) WebFetch(context.Context, string, string) (string, wire.Response, error) {
	return "", wire.Response{}, errTurnWebFetch
}

var errTurnWebFetch = errors.New("web fetch is not served on this subscription; reading the page directly")
