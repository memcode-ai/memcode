// Package anthropicwire is the Anthropic Messages API adapter — the ONE
// implementation of the Messages dialect (cache_control placement, adaptive
// thinking, streaming decode, tool calls, native web search, usage parsing),
// shared by the hosted gateway (its own or the user's BYOK key) and the CLI's
// direct endpoint mode (api.anthropic.com). Transport encoding only — no
// routing policy, no metering.
package anthropic

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"

	anthropicsdk "github.com/anthropics/anthropic-sdk-go"
	"github.com/anthropics/anthropic-sdk-go/bedrock"
	"github.com/anthropics/anthropic-sdk-go/option"
	"github.com/anthropics/anthropic-sdk-go/packages/param"
	"github.com/aws/aws-sdk-go-v2/aws"

	"github.com/memcode-ai/memcode/catalog"
	"github.com/memcode-ai/memcode/internal/providers/provcore"
	"github.com/memcode-ai/memcode/internal/wire"
)

// EnvAnthropicKey is the environment variable holding the Anthropic API key.
const EnvAnthropicKey = "ANTHROPIC_API_KEY"

func init() {
	// Teach the shared retry kernel this vendor's API error shape.
	provcore.RegisterErrorInfo(func(err error) (int, http.Header, bool) {
		var anthErr *anthropicsdk.Error
		if errors.As(err, &anthErr) {
			var hdr http.Header
			if anthErr.Response != nil {
				hdr = anthErr.Response.Header
			}
			return anthErr.StatusCode, hdr, true
		}
		return 0, nil, false
	})
	provcore.RegisterErrorBody(func(err error) (string, bool) {
		var anthErr *anthropicsdk.Error
		if errors.As(err, &anthErr) {
			return anthErr.RawJSON(), true
		}
		return "", false
	})
}

// Anthropic is a minimal ModelProvider backed by the Claude Messages API.
// The struct fields are kept exactly as before so tests can override baseURL.
type Anthropic struct {
	apiKey  string
	http    *http.Client
	baseURL string
	// oauth turns on the Claude Code compatibility mode (Bearer auth + betas +
	// UA, system-identity prepend, mcp__ tool renaming). Set from the token
	// shape at construction — a subscription OAuth token, never a console key.
	oauth bool

	// tokens, when set, supplies the CURRENT credential per request instead of
	// the startup apiKey: a Claude subscription token expires mid-session and
	// may be replaced by a Claude Code re-auth. A 401 asks it for a replacement
	// and retries once, so the session self-heals without a restart.
	tokens TokenSource

	// bedrock, when set, serves the Messages dialect through Amazon Bedrock
	// (InvokeModel / InvokeModelWithResponseStream) with this AWS config:
	// SigV4 or a Bedrock API key instead of x-api-key, the model id in the
	// path, betas moved into the body. Provider-hosted server tools are never
	// sent on this path.
	bedrock *aws.Config
	// catalogKey maps the wire model to the catalog id its facts live under
	// (identity when nil).
	catalogKey func(string) string
}

// SetBedrock switches the adapter to Amazon Bedrock with cfg, sending
// requests through hc (the guarded, binding-checked client).
func (a *Anthropic) SetBedrock(cfg aws.Config, hc *http.Client, catalogKey func(string) string) {
	a.bedrock, a.catalogKey, a.oauth = &cfg, catalogKey, false
	if hc != nil {
		a.http = hc
	}
}

func (a *Anthropic) catalogID(model string) string {
	if a.catalogKey != nil {
		if k := a.catalogKey(model); k != "" {
			return k
		}
	}
	return model
}

// TokenSource is a live credential provider (claudesub.TokenSource).
type TokenSource interface {
	Token() (string, error)
	Rejected(tok string) (string, error)
}

// SetTokenSource makes the adapter resolve its credential per request.
func (a *Anthropic) SetTokenSource(ts TokenSource) { a.tokens = ts }

// currentKey is the credential for the next request: the live source's token
// when one is set, else the static key.
func (a *Anthropic) currentKey() (string, error) {
	if a.tokens == nil {
		return a.apiKey, nil
	}
	return a.tokens.Token()
}

// isAuthError reports a 401 from the Messages API.
func isAuthError(err error) bool {
	var apiErr *anthropicsdk.Error
	return errors.As(err, &apiErr) && apiErr.StatusCode == http.StatusUnauthorized
}

// withAuthHeal runs call with the current key; on a 401 from a live token
// source it asks for a replacement (re-read Claude Code's login, or refresh)
// and runs call ONCE more. A 401 is rejected before any output, so the retry
// never duplicates streamed content.
func withAuthHeal[T any](a *Anthropic, call func(key string) (T, error)) (T, error) {
	key, err := a.currentKey()
	if err != nil {
		var zero T
		return zero, fmt.Errorf("anthropic auth: %w", err)
	}
	val, err := call(key)
	if err == nil || a.tokens == nil || !isAuthError(err) {
		return val, err
	}
	fresh, rerr := a.tokens.Rejected(key)
	if rerr != nil || fresh == "" || fresh == key {
		return val, err // nothing better to try: surface the original 401
	}
	return call(fresh)
}

// apiError keeps the adapter's readable "anthropic <type>: <raw>" message while
// still unwrapping to the SDK error, so status-based policy (401 heal, the
// shared retry kernel) can see the HTTP status.
type apiError struct {
	msg string
	err *anthropicsdk.Error
}

func (e *apiError) Error() string { return e.msg }
func (e *apiError) Unwrap() error { return e.err }

// NewAnthropic returns a client using the given credential. A normal
// sk-ant-api* key takes the clean x-api-key path; a Claude subscription OAuth
// token (cc-*/eyJ*/sk-ant-oat*) turns on the Claude Code compatibility mode
// (see oauth.go). baseURL is left empty so the SDK defaults to
// https://api.anthropic.com; tests override it via a.baseURL = srv.URL.
func NewAnthropic(apiKey string) *Anthropic {
	return &Anthropic{
		apiKey: apiKey,
		http:   provcore.NewTurnHTTPClient(),
		oauth:  isOAuthToken(apiKey),
	}
}

// SetBaseURL points the adapter at a different Messages-API host (tests,
// proxies, enterprise gateways). "" restores the SDK default.
func (a *Anthropic) SetBaseURL(u string) { a.baseURL = u }

// BaseURL reports the configured override ("" = the SDK default).
func (a *Anthropic) BaseURL() string { return a.baseURL }

// clientWithKey builds a per-call SDK client for an explicit credential (the live
// token source's). Building per-call is cheap and is what makes the baseURL test
// override work.
func (a *Anthropic) clientWithKey(key string, extraOpts ...option.RequestOption) anthropicsdk.Client {
	opts := []option.RequestOption{
		option.WithMaxRetries(0), // we run our own bounded retry loop
		option.WithHTTPClient(a.http),
	}
	if a.bedrock != nil {
		// Request options first so the Bedrock adaptation (URL/body rewrite,
		// signing) runs closest to the wire and sees the final request.
		opts = append(opts, extraOpts...)
		opts = append(opts, bedrock.WithConfig(*a.bedrock))
		return anthropicsdk.NewClient(opts...)
	}
	if a.oauth {
		// Bearer auth (NOT x-api-key), the OAuth betas ADDED so the cache-TTL
		// beta survives, and the Claude Code client identity.
		opts = append(opts, option.WithAuthToken(key))
		for _, b := range oauthOnlyBetas {
			opts = append(opts, option.WithHeaderAdd("anthropic-beta", b))
		}
		opts = append(opts,
			option.WithHeader("user-agent", claudeCodeUserAgent()),
			option.WithHeader("x-app", "cli"),
		)
	} else {
		opts = append(opts, option.WithAPIKey(key))
	}
	if a.baseURL != "" {
		opts = append(opts, option.WithBaseURL(a.baseURL))
	}
	opts = append(opts, extraOpts...)
	return anthropicsdk.NewClient(opts...)
}

// Model returns the default model id (for display / StrongProvider). The Anthropic
// provider serves whatever model resolve.go chose; this is the strong-tier default
// (Sonnet — the balanced tier), matching OpenAI.Model()'s Terra default.
func (a *Anthropic) Model() string { return catalog.ModelSonnet }

// wire types mirror the Anthropic Messages API shape.
type wireRequest struct {
	Model        string            `json:"model"`
	MaxTokens    int               `json:"max_tokens"`
	System       any               `json:"system,omitempty"` // string, or []sysBlock with cache_control
	Messages     []wire.Message    `json:"messages"`
	Tools        []wire.ToolDef    `json:"tools,omitempty"`
	ToolChoice   string            `json:"tool_choice,omitempty"` // force this tool (structured output); "" = auto
	Stream       bool              `json:"stream,omitempty"`
	Thinking     *wireThinking     `json:"thinking,omitempty"`
	OutputConfig *wireOutputConfig `json:"output_config,omitempty"`
	// NativeWebSearch: the request carried the CLI's web_search function def, which
	// buildWire strips — wireToParams appends the server-side web_search_20250305 tool
	// instead (a ToolUnionParam member, not a ToolDef, so it can't ride w.Tools).
	NativeWebSearch bool `json:"-"`
	// catalogModel is the catalog id model facts are looked up under. It
	// differs from Model on Amazon Bedrock, where Model is the invocation id
	// (an inference profile) of the same catalog model.
	catalogModel string
}

// wireThinking is the Messages API `thinking` object. Current Opus/Sonnet use
// adaptive thinking ({type:"adaptive"}) and take depth from output_config.effort;
// interleaved (between-tool) thinking is automatic, no beta header. (Opus 4.7/4.8
// are adaptive-ONLY — manual budget_tokens 400s — so we don't implement it.)
type wireThinking struct {
	Type string `json:"type"` // "adaptive" | "disabled"
	// DropUnbound asks the API to drop, rather than 400 on, replayed thinking
	// blocks whose conversation prefix changed (catalog drop_unbound_thinking).
	// It rides as thinking.block_binding plus the binding-controls beta header.
	DropUnbound bool `json:"-"`
}

// thinkingBindingBeta is the beta header block_binding requires.
const thinkingBindingBeta = "thinking-binding-controls-2026-08-01"

// wireOutputConfig carries the top-level `effort` hint (NOT nested under thinking).
type wireOutputConfig struct {
	Effort string `json:"effort,omitempty"` // low | medium | high | xhigh | max
}

// supportsAdaptiveThinking reports whether a model accepts adaptive thinking +
// effort. Conservative: an unrecognized model (or the cheap Haiku classifier tier)
// returns false so we omit thinking and never risk a 400 — cheap paths stay cheap.
func supportsAdaptiveThinking(model string) bool {
	m := strings.ToLower(model)
	return strings.Contains(m, "opus-5") || strings.Contains(m, "fable") ||
		strings.Contains(m, "opus-4-7") || strings.Contains(m, "opus-4-6") ||
		strings.Contains(m, "sonnet-5") || strings.Contains(m, "haiku-5")
}

// acceptsDisabledThinking reports a model that thinks by default but takes an
// explicit {type:"disabled"}. Haiku 5.5 does (Opus 5.5, Sonnet 5.5 and Fable
// 400 on it), and sending it keeps EffortOff plumbing calls unthinking, the way
// Haiku 4.5 served them.
func acceptsDisabledThinking(model string) bool {
	return strings.Contains(strings.ToLower(model), "haiku-5")
}

// thinkingFor maps an abstract Effort onto the concrete wire controls for a model.
// EffortOff or a non-adaptive model → nil/nil, so the request is byte-for-byte what
// it was before thinking existed. Two exceptions: a drop_unbound_thinking model
// always carries the adaptive object (its thinking is always on anyway) so the
// block_binding rides on every request, and a model that accepts an explicit
// disabled gets it at EffortOff.
func thinkingFor(model string, e wire.Effort) (*wireThinking, *wireOutputConfig) {
	drop := catalog.DropsUnboundThinking(model)
	if e == wire.EffortOff || !supportsAdaptiveThinking(model) {
		switch {
		case drop:
			return &wireThinking{Type: "adaptive", DropUnbound: true}, nil
		case e == wire.EffortOff && acceptsDisabledThinking(model):
			return &wireThinking{Type: "disabled"}, nil
		}
		return nil, nil
	}
	// EffortDefault thinks at the model's own default depth: adaptive with no
	// effort hint, so the API applies its default.
	if e == wire.EffortDefault {
		return &wireThinking{Type: "adaptive", DropUnbound: drop}, nil
	}
	return &wireThinking{Type: "adaptive", DropUnbound: drop}, &wireOutputConfig{Effort: string(e)}
}

// sysBlock is a system-prompt text block carrying an optional cache breakpoint.
type sysBlock struct {
	Type         string             `json:"type"` // "text"
	Text         string             `json:"text"`
	CacheControl *wire.CacheControl `json:"cache_control,omitempty"`
}

// ephemeral is the default (5-min) cache-breakpoint marker, used for the
// per-turn conversation prefix (which changes every turn anyway).
var ephemeral = &wire.CacheControl{Type: "ephemeral"}

// ephemeral1h marks the STABLE doctrine+tools prefix with the 1-hour TTL: that prefix
// is byte-identical across turns even when the volatile facts change, so the long TTL
// lets it survive interactive gaps >5min instead of silently expiring.
var ephemeral1h = &wire.CacheControl{Type: "ephemeral", TTL: "1h"}

// cacheParam maps a provider-neutral CacheControl onto the SDK's ephemeral param,
// carrying the optional 1h TTL (default/"" → the SDK's 5-min ephemeral).
func cacheParam(cc *wire.CacheControl) anthropicsdk.CacheControlEphemeralParam {
	p := anthropicsdk.NewCacheControlEphemeralParam()
	if cc != nil && cc.TTL == "1h" {
		p.TTL = anthropicsdk.CacheControlEphemeralTTLTTL1h
	}
	return p
}

// buildWire assembles the wire request for r, decorating cache breakpoints on
// CLONES so the caller's shared system/tools/history are never mutated:
//   - system+tools prefix: a 1h breakpoint on the STABLE system block (system follows
//     tools in cache order, so it covers both) plus one on the last tool def.
//   - conversation prefix: a 5-min breakpoint on the last block of the last message, so
//     each turn caches the full prior history for the next turn to read.
//   - the VOLATILE suffix (date, room, pointers, MEMCODE.md, memory, nudges) rides
//     AFTER that breakpoint, as a trailing text block of the final user message —
//     the placement the OpenAI adapter already uses. In the system prompt it sat in
//     front of the whole conversation (cache order is tools → system → messages), so
//     any change to it — a room flip, a nudge, the date — re-wrote the entire cached
//     history at the cache-write rate. It is never part of the saved history: the
//     next request's prefix matches this one's up to the breakpoint.
func buildWire(r wire.Request, maxTok int, stream bool, ccIdentity string) wireRequest {
	w := wireRequest{Model: r.Model, MaxTokens: maxTok, Stream: stream, catalogModel: r.Model}
	var sys []sysBlock
	// OAuth/Claude-Code path: the identity is its OWN leading block, verbatim. The
	// filter keys on system[0] being EXACTLY the identity string, so it must not be
	// fused with the doctrine (see oauth.go). It rides uncached — the 1h breakpoint
	// on the doctrine block below still covers it (a breakpoint caches everything up
	// to and including it), so the stable prefix stays cached.
	if ccIdentity != "" {
		sys = append(sys, sysBlock{Type: "text", Text: ccIdentity})
		// Restore the product identity so the model doesn't call itself "Claude Code"
		// (the required line above is otherwise the first, most explicit name it sees).
		sys = append(sys, sysBlock{Type: "text", Text: claudeCodeIdentityClarification})
	}
	if r.System != "" {
		// Stable doctrine prefix carries the 1h breakpoint; the volatile suffix rides as a
		// SEPARATE, uncached block AFTER it (so it's still sent, just never cached).
		sys = append(sys, sysBlock{Type: "text", Text: r.System, CacheControl: ephemeral1h})
	}
	if r.SystemSession != "" {
		// Session-scoped context: no breakpoint of its own, but it precedes the
		// history, so the conversation breakpoint caches it (read at 0.1x). It
		// changes rarely; when it does, the history is re-written once.
		sys = append(sys, sysBlock{Type: "text", Text: r.SystemSession})
	}
	volatileTail := r.SystemVolatile != "" && endsWithUser(r.Messages)
	if r.SystemVolatile != "" && !volatileTail {
		// No user message to carry it (an empty or assistant-prefilled
		// conversation): keep it as an uncached system block after the doctrine.
		sys = append(sys, sysBlock{Type: "text", Text: r.SystemVolatile})
	}
	if len(sys) > 0 {
		w.System = sys
	}
	// The web_search function def is stripped BEFORE cache decoration, so the 1h
	// breakpoint lands on the last REAL function tool; wireToParams re-adds the native
	// search tool AFTER it (still covered by the system breakpoint — cache order is
	// tools→system — and stable within a session, so no cache churn).
	fnTools, nativeSearch := provcore.SplitWebSearchTool(r.Tools)
	w.NativeWebSearch = nativeSearch
	if n := len(fnTools); n > 0 {
		tools := make([]wire.ToolDef, n)
		copy(tools, fnTools)
		tools[n-1].CacheControl = ephemeral1h // tools are part of the stable prefix → long TTL
		w.Tools = tools
	}
	w.ToolChoice = r.ToolChoice
	w.Messages = withConversationBreakpoint(r.Messages)
	if volatileTail {
		w.Messages = withVolatileTail(w.Messages, r.SystemVolatile)
	}
	w.Thinking, w.OutputConfig = thinkingFor(r.Model, r.Effort)
	return w
}

func endsWithUser(msgs []wire.Message) bool {
	return len(msgs) > 0 && msgs[len(msgs)-1].Role == "user"
}

// withVolatileTail appends the volatile suffix as a final, uncached text block of
// the last (user) message. withConversationBreakpoint has already cloned that
// message's blocks, so appending never touches the caller's history.
func withVolatileTail(msgs []wire.Message, volatile string) []wire.Message {
	last := &msgs[len(msgs)-1]
	blocks := make([]wire.Block, len(last.Blocks), len(last.Blocks)+1)
	copy(blocks, last.Blocks)
	last.Blocks = append(blocks, wire.TextBlock(volatile))
	return msgs
}

// withConversationBreakpoint returns a copy of msgs with cache_control set on the
// last block of the last message — cloning the touched slices/block so the
// caller's history is left untouched.
func withConversationBreakpoint(msgs []wire.Message) []wire.Message {
	if len(msgs) == 0 {
		return msgs
	}
	out := make([]wire.Message, len(msgs))
	copy(out, msgs)
	last := &out[len(out)-1]
	if len(last.Blocks) == 0 {
		return out
	}
	blocks := make([]wire.Block, len(last.Blocks))
	copy(blocks, last.Blocks)
	blocks[len(blocks)-1].CacheControl = ephemeral
	last.Blocks = blocks
	return out
}

// toolInputSchema maps memcode's full JSON-Schema (a map with type/properties/required/…)
// onto the SDK's ToolInputSchemaParam, which models `properties` and `required` as separate
// fields (and `type` as a constant). Putting the WHOLE schema into .Properties produces a
// double-nested, draft-2020-12-invalid schema that Anthropic rejects — so split it out, and
// carry any other JSON-Schema keywords ($defs, additionalProperties, …) via ExtraFields.
func toolInputSchema(m map[string]any) anthropicsdk.ToolInputSchemaParam {
	s := anthropicsdk.ToolInputSchemaParam{}
	if props, ok := m["properties"]; ok {
		s.Properties = props
	}
	if req, ok := m["required"].([]any); ok {
		for _, r := range req {
			if rs, ok := r.(string); ok {
				s.Required = append(s.Required, rs)
			}
		}
	} else if req, ok := m["required"].([]string); ok {
		s.Required = req
	}
	for k, v := range m {
		switch k {
		case "type", "properties", "required": // modeled explicitly by the SDK param
		default:
			if s.ExtraFields == nil {
				s.ExtraFields = map[string]any{}
			}
			s.ExtraFields[k] = v
		}
	}
	if len(s.ExtraFields) >= 2 {
		// The SDK writes ExtraFields in Go map order, so a schema with two or
		// more extra keywords serialized differently from request to request —
		// and the tool list is part of the cached prefix, so every reordering
		// was a full cache miss. Send the whole schema as one deterministic
		// (key-sorted) JSON object instead.
		full := make(map[string]any, len(m)+1)
		for k, v := range m {
			full[k] = v
		}
		full["type"] = "object"
		if b, err := json.Marshal(full); err == nil {
			return param.Override[anthropicsdk.ToolInputSchemaParam](json.RawMessage(b))
		}
	}
	return s
}

// wireToParams translates the already-cache-decorated wireRequest into SDK params.
// It reuses the tested buildWire output (cache breakpoints, thinking, output_config)
// rather than re-deriving anything.
func wireToParams(w wireRequest) anthropicsdk.MessageNewParams {
	p := anthropicsdk.MessageNewParams{
		Model:     anthropicsdk.Model(w.Model),
		MaxTokens: int64(w.MaxTokens),
	}
	var askForTool string // set when a forced tool_choice must be requested in words

	// System — buildWire emits []sysBlock when r.System != "".
	if blocks, ok := w.System.([]sysBlock); ok {
		sys := make([]anthropicsdk.TextBlockParam, len(blocks))
		for i, sb := range blocks {
			tb := anthropicsdk.TextBlockParam{Text: sb.Text}
			if sb.CacheControl != nil {
				tb.CacheControl = cacheParam(sb.CacheControl)
			}
			sys[i] = tb
		}
		p.System = sys
	}

	// Tools
	if len(w.Tools) > 0 || w.NativeWebSearch {
		tools := make([]anthropicsdk.ToolUnionParam, 0, len(w.Tools)+1)
		for _, td := range w.Tools {
			tp := anthropicsdk.ToolParam{
				Name:        td.Name,
				InputSchema: toolInputSchema(td.InputSchema),
			}
			if td.Description != "" {
				tp.Description = param.NewOpt(td.Description)
			}
			if td.CacheControl != nil {
				tp.CacheControl = cacheParam(td.CacheControl)
			}
			tools = append(tools, anthropicsdk.ToolUnionParam{OfTool: &tp})
		}
		if w.NativeWebSearch {
			// Server-side search on the SERVING request (mirrors the WebSearch side
			// channel's tool). The searched-in answer arrives as ordinary text blocks;
			// the structured server_tool_use / web_search_tool_result blocks are dropped
			// by streamOnce (unknown-typ accumulators produce no Block) — an accepted
			// degradation, identical in fidelity to the old side channel (text only).
			tools = append(tools, anthropicsdk.ToolUnionParam{OfWebSearchTool20250305: &anthropicsdk.WebSearchTool20250305Param{MaxUses: param.NewOpt(int64(5))}})
		}
		p.Tools = tools
		// Force a specific tool when asked (structured output): the model MUST call it, so
		// its JSON arrives in the tool_use input constrained to the tool's input_schema.
		// Models that 400 on a forced choice (Fable 5.1, Opus 5.5) get auto plus a
		// closing instruction instead; the caller's decoder is unchanged.
		if w.ToolChoice != "" {
			if catalog.RejectsForcedToolChoice(w.catalogModel) {
				p.ToolChoice = anthropicsdk.ToolChoiceUnionParam{OfAuto: &anthropicsdk.ToolChoiceAutoParam{}}
				askForTool = w.ToolChoice
			} else {
				p.ToolChoice = anthropicsdk.ToolChoiceParamOfTool(w.ToolChoice)
			}
		}
	}

	// Messages
	p.Messages = make([]anthropicsdk.MessageParam, len(w.Messages))
	for i, msg := range w.Messages {
		var role anthropicsdk.MessageParamRole
		switch msg.Role {
		case "assistant":
			role = anthropicsdk.MessageParamRoleAssistant
		default:
			role = anthropicsdk.MessageParamRoleUser
		}
		content := make([]anthropicsdk.ContentBlockParamUnion, 0, len(msg.Blocks))
		for _, blk := range msg.Blocks {
			// Drop foreign reasoning: an OpenAI reasoning item (id "rs_…") replayed here
			// would be sent as an Anthropic thinking signature → 400 invalid signature.
			// This is what bricked a session after a mid-conversation /model vendor switch.
			if (blk.Type == "thinking" || blk.Type == "redacted_thinking") && strings.HasPrefix(blk.ID, "rs_") {
				continue
			}
			// Anthropic requires every preserved thinking block from the latest assistant
			// message to be byte-for-byte intact. Cache annotations change the serialized
			// block, so never decorate a thinking/redacted_thinking block with the
			// conversation cache breakpoint.
			if blk.Type == "thinking" || blk.Type == "redacted_thinking" {
				blk.CacheControl = nil
			}
			content = append(content, blockToParam(blk))
		}
		p.Messages[i] = anthropicsdk.MessageParam{Role: role, Content: content}
	}
	// Appended to the final user turn rather than the system prompt, so the
	// cached prefix is untouched.
	if n := len(p.Messages); askForTool != "" && n > 0 && p.Messages[n-1].Role == anthropicsdk.MessageParamRoleUser {
		p.Messages[n-1].Content = append(p.Messages[n-1].Content, anthropicsdk.NewTextBlock(
			"Respond only by calling the `"+askForTool+"` tool with your answer. Do not reply in plain text."))
	}

	// Thinking
	if w.Thinking != nil {
		if w.Thinking.Type == "disabled" {
			p.Thinking = anthropicsdk.ThinkingConfigParamUnion{OfDisabled: &anthropicsdk.ThinkingConfigDisabledParam{}}
		} else {
			// Summarized display streams readable reasoning summaries; Claude 5.x
			// defaults to omitted, which shows the user minutes of silence. The
			// signature (what continuity needs) is identical either way.
			adaptive := anthropicsdk.ThinkingConfigAdaptiveParam{Display: anthropicsdk.ThinkingConfigAdaptiveDisplaySummarized}
			if w.Thinking.DropUnbound {
				// The pinned SDK predates block_binding, so it rides as an extra field.
				adaptive.SetExtraFields(map[string]any{
					"block_binding": map[string]any{"prefix_mismatch_behavior": "drop_block"},
				})
			}
			p.Thinking = anthropicsdk.ThinkingConfigParamUnion{OfAdaptive: &adaptive}
		}
	}

	// OutputConfig (effort)
	if w.OutputConfig != nil && w.OutputConfig.Effort != "" {
		p.OutputConfig = anthropicsdk.OutputConfigParam{
			Effort: anthropicsdk.OutputConfigEffort(w.OutputConfig.Effort),
		}
	}

	return p
}

// blockToParam translates one of our Block types into the SDK's content block
// param union. CacheControl is attached when the block carries it.
func blockToParam(b wire.Block) anthropicsdk.ContentBlockParamUnion {
	var cc anthropicsdk.CacheControlEphemeralParam
	hasCacheControl := b.CacheControl != nil
	if hasCacheControl {
		cc = anthropicsdk.NewCacheControlEphemeralParam()
	}

	switch b.Type {
	case "text":
		tp := anthropicsdk.TextBlockParam{Text: b.Text}
		if hasCacheControl {
			tp.CacheControl = cc
		}
		return anthropicsdk.ContentBlockParamUnion{OfText: &tp}

	case "image":
		var mediaType anthropicsdk.Base64ImageSourceMediaType
		var data string
		if b.Source != nil {
			mediaType = anthropicsdk.Base64ImageSourceMediaType(b.Source.MediaType)
			data = b.Source.Data
		}
		ip := anthropicsdk.ImageBlockParam{
			Source: anthropicsdk.ImageBlockParamSourceUnion{
				OfBase64: &anthropicsdk.Base64ImageSourceParam{
					Data:      data,
					MediaType: mediaType,
				},
			},
		}
		if hasCacheControl {
			ip.CacheControl = cc
		}
		return anthropicsdk.ContentBlockParamUnion{OfImage: &ip}

	case "document":
		var data string
		if b.Source != nil {
			data = b.Source.Data
		}
		dp := anthropicsdk.DocumentBlockParam{
			Source: anthropicsdk.DocumentBlockParamSourceUnion{
				OfBase64: &anthropicsdk.Base64PDFSourceParam{
					Data: data,
				},
			},
		}
		if hasCacheControl {
			dp.CacheControl = cc
		}
		return anthropicsdk.ContentBlockParamUnion{OfDocument: &dp}

	case "tool_use":
		var input any
		if len(b.Input) > 0 {
			if err := json.Unmarshal(b.Input, &input); err != nil {
				provcore.LogToolInputMalformed("anthropic", err)
			}
		}
		tp := anthropicsdk.ToolUseBlockParam{ID: b.ID, Name: b.Name, Input: input}
		if hasCacheControl {
			tp.CacheControl = cc
		}
		return anthropicsdk.ContentBlockParamUnion{OfToolUse: &tp}

	case "tool_result":
		// A tool_result's id lives in ToolUseID (json:"tool_use_id"), NOT ID
		// (which is the tool_use block's own id and is empty here). Reading b.ID
		// sends an empty tool_use_id, which fails Anthropic's ^[a-zA-Z0-9_-]+$.
		rp := anthropicsdk.ToolResultBlockParam{ToolUseID: b.ToolUseID}
		if b.IsError {
			rp.IsError = param.NewOpt(true)
		}
		// Structured content (text + image blocks): the path for tool results that
		// include vision (e.g. a browser screenshot). Each content block becomes a
		// part in the tool_result's content union — OfText for text, OfImage (base64)
		// for image. This maps directly onto Anthropic's tool_result content union.
		if len(b.ContentBlocks) > 0 {
			parts := make([]anthropicsdk.ToolResultBlockParamContentUnion, 0, len(b.ContentBlocks))
			for _, cb := range b.ContentBlocks {
				switch cb.Type {
				case "text":
					parts = append(parts, anthropicsdk.ToolResultBlockParamContentUnion{
						OfText: &anthropicsdk.TextBlockParam{Text: cb.Text},
					})
				case "image":
					var mediaType anthropicsdk.Base64ImageSourceMediaType
					var data string
					if cb.Source != nil {
						mediaType = anthropicsdk.Base64ImageSourceMediaType(cb.Source.MediaType)
						data = cb.Source.Data
					}
					parts = append(parts, anthropicsdk.ToolResultBlockParamContentUnion{
						OfImage: &anthropicsdk.ImageBlockParam{
							Source: anthropicsdk.ImageBlockParamSourceUnion{
								OfBase64: &anthropicsdk.Base64ImageSourceParam{
									Data:      data,
									MediaType: mediaType,
								},
							},
						},
					})
				case "document":
					// A read PDF riding in the tool result — the content union takes
					// documents natively (base64 defaults to application/pdf).
					var data string
					if cb.Source != nil {
						data = cb.Source.Data
					}
					parts = append(parts, anthropicsdk.ToolResultBlockParamContentUnion{
						OfDocument: &anthropicsdk.DocumentBlockParam{
							Source: anthropicsdk.DocumentBlockParamSourceUnion{
								OfBase64: &anthropicsdk.Base64PDFSourceParam{Data: data},
							},
						},
					})
				}
			}
			rp.Content = parts
		} else if b.Content != "" {
			rp.Content = []anthropicsdk.ToolResultBlockParamContentUnion{
				{OfText: &anthropicsdk.TextBlockParam{Text: b.Content}},
			}
		}
		if hasCacheControl {
			rp.CacheControl = cc
		}
		return anthropicsdk.ContentBlockParamUnion{OfToolResult: &rp}

	case "thinking":
		// Always send Thinking even when empty — it is load-bearing for multi-turn
		// round-trips: the API requires the signature to validate the prior turn.
		tp := anthropicsdk.ThinkingBlockParam{
			Thinking:  b.Thinking,
			Signature: b.Signature,
		}
		return anthropicsdk.ContentBlockParamUnion{OfThinking: &tp}

	case "redacted_thinking":
		rp := anthropicsdk.RedactedThinkingBlockParam{Data: b.Data}
		return anthropicsdk.ContentBlockParamUnion{OfRedactedThinking: &rp}

	default:
		// Unknown block type — emit as empty text to avoid dropping it silently.
		return anthropicsdk.ContentBlockParamUnion{OfText: &anthropicsdk.TextBlockParam{Text: b.Text}}
	}
}

// Complete satisfies the non-streamed contract by streaming under the hood and
// assembling the full Response, discarding the live deltas. Anthropic's SDK REFUSES
// a true non-streaming request whose estimated time exceeds 10 minutes — for a large
// max_tokens (e.g. an Opus turn) client.go's CalculateNonStreamingTimeout returns
// "streaming is required for operations that may take longer than 10 minutes", which
// the gateway then surfaces as a 502. Streaming sidesteps that ceiling entirely.
//
// This is deliberately Anthropic-ONLY (it lives in this provider): Fireworks/vLLM keep
// their own non-streaming Complete, because streaming there breaks tool-call assembly.
func (a *Anthropic) Complete(ctx context.Context, r wire.Request) (wire.Response, error) {
	return a.Stream(ctx, r, wire.StreamHandler{})
}

// errNoSideModel: a web side channel needs the caller's bound model; it never
// substitutes one of its own.
var errNoSideModel = errors.New("web side channel needs the bound model")

// WebSearch answers a query (or "read this URL: …" request) using Anthropic's
// server-side web_search tool, returning the synthesized text. The API runs the
// searches within the single turn; we just return the assistant's text blocks.
func (a *Anthropic) WebSearch(ctx context.Context, model, query string) (string, wire.Response, error) {
	if model == "" {
		return "", wire.Response{}, errNoSideModel
	}
	if a.apiKey == "" {
		return "", wire.Response{}, fmt.Errorf("no Anthropic API key (set %s)", EnvAnthropicKey)
	}
	params := anthropicsdk.MessageNewParams{
		Model:     anthropicsdk.Model(model),
		MaxTokens: 3000,
		System:    a.sideSystem(provcore.WebSearchSystemPrompt),
		Messages: []anthropicsdk.MessageParam{
			{
				Role:    anthropicsdk.MessageParamRoleUser,
				Content: []anthropicsdk.ContentBlockParamUnion{{OfText: &anthropicsdk.TextBlockParam{Text: query}}},
			},
		},
		Tools: []anthropicsdk.ToolUnionParam{
			{OfWebSearchTool20250305: &anthropicsdk.WebSearchTool20250305Param{MaxUses: param.NewOpt(int64(5))}},
		},
	}
	msg, err := withAuthHeal(a, func(key string) (*anthropicsdk.Message, error) {
		cl := a.clientWithKey(key)
		return provcore.WithRetry(ctx, func() (*anthropicsdk.Message, error) {
			return cl.Messages.New(ctx, params)
		})
	})
	if err != nil {
		var apiErr *anthropicsdk.Error
		if errors.As(err, &apiErr) {
			raw := apiErr.RawJSON()
			return "", wire.Response{Model: model, Backend: "anthropic"}, fmt.Errorf("anthropic %s: %s", string(apiErr.Type()), raw)
		}
		return "", wire.Response{Model: model, Backend: "anthropic"}, err
	}
	// Anthropic splits a web_search reply into MULTIPLE text blocks whenever a span carries a
	// citation — often mid-sentence, e.g. ["Today's top story: ", "something happened."]. These
	// are fragments of ONE continuous string, not separate paragraphs; concatenate them directly
	// (no separator). Joining with "\n" (the old bug) injected a spurious newline at every
	// citation boundary — invisible in most prose, but it split a markdown bullet's "- " marker
	// from its own text onto two lines whenever a citation landed right after the marker.
	var b strings.Builder
	for _, cu := range msg.Content {
		if tb, ok := cu.AsAny().(anthropicsdk.TextBlock); ok && tb.Text != "" {
			b.WriteString(tb.Text)
		}
	}
	return strings.TrimSpace(b.String()), anthropicSideUsage(msg, model), nil
}

// sideSystem builds a side-channel system prompt. On the OAuth path the Claude
// Code identity must lead as its own exact block, same as a turn (buildWire),
// or a subscription token's request is rejected.
func (a *Anthropic) sideSystem(prompt string) []anthropicsdk.TextBlockParam {
	var sys []anthropicsdk.TextBlockParam
	if a.oauth {
		sys = append(sys,
			anthropicsdk.TextBlockParam{Text: claudeCodeSystemPrefix},
			anthropicsdk.TextBlockParam{Text: claudeCodeIdentityClarification})
	}
	if prompt != "" {
		sys = append(sys, anthropicsdk.TextBlockParam{Text: prompt})
	}
	return sys
}

// anthropicSideUsage maps a Messages API result onto the neutral usage shape for
// side-channel metering (websearch/webfetch run on Sonnet). SearchCount carries
// usage.server_tool_use.web_search_requests — each search bills a per-request fee
// on top of tokens (SearchFeeUSD), so a /v1/websearch call meters it too. WebFetch
// naturally reports 0 here: web_fetch has no per-request fee and its requests are
// not counted in web_search_requests.
func anthropicSideUsage(msg *anthropicsdk.Message, model string) wire.Response {
	return wire.Response{
		Model:              model,
		Backend:            "anthropic",
		InputTokens:        int(msg.Usage.InputTokens),
		OutputTokens:       int(msg.Usage.OutputTokens),
		CacheReadTokens:    int(msg.Usage.CacheReadInputTokens),
		CacheWriteTokens:   int(msg.Usage.CacheCreationInputTokens),
		CacheWrite1hTokens: min(int(msg.Usage.CacheCreation.Ephemeral1hInputTokens), int(msg.Usage.CacheCreationInputTokens)),
		ReasoningTokens:    int(msg.Usage.OutputTokensDetails.ThinkingTokens),
		SearchCount:        int(msg.Usage.ServerToolUse.WebSearchRequests),
	}
}

// WebFetch retrieves a URL via Anthropic's server-side web_fetch tool and returns
// its readable content (the fetched document text, falling back to the model's
// text). Handles text + PDF; does NOT render JavaScript pages. No extra charge
// beyond tokens. The URL is in the request context, satisfying web_fetch's
// "URL must appear in context" rule.
func (a *Anthropic) WebFetch(ctx context.Context, model, url string) (string, wire.Response, error) {
	if model == "" {
		return "", wire.Response{}, errNoSideModel
	}
	if a.apiKey == "" {
		return "", wire.Response{}, fmt.Errorf("no Anthropic API key (set %s)", EnvAnthropicKey)
	}
	params := anthropicsdk.MessageNewParams{
		Model:     anthropicsdk.Model(model),
		MaxTokens: 8192,
		System:    a.sideSystem(""),
		Messages: []anthropicsdk.MessageParam{
			{
				Role: anthropicsdk.MessageParamRoleUser,
				Content: []anthropicsdk.ContentBlockParamUnion{
					{OfText: &anthropicsdk.TextBlockParam{Text: "Use the web_fetch tool to fetch this URL: " + url}},
				},
			},
		},
		Tools: []anthropicsdk.ToolUnionParam{
			{OfWebFetchTool20250910: &anthropicsdk.WebFetchTool20250910Param{
				MaxUses:          param.NewOpt(int64(3)),
				MaxContentTokens: param.NewOpt(int64(60000)),
			}},
		},
	}
	// web-fetch may require a beta header depending on API version; add it defensively.
	// ADDED, not set: setting it would drop the OAuth betas a subscription token needs.
	msg, err := withAuthHeal(a, func(key string) (*anthropicsdk.Message, error) {
		cl := a.clientWithKey(key, option.WithHeaderAdd("anthropic-beta", "web-fetch-2025-09-10"))
		return provcore.WithRetry(ctx, func() (*anthropicsdk.Message, error) {
			return cl.Messages.New(ctx, params)
		})
	})
	if err != nil {
		var apiErr *anthropicsdk.Error
		if errors.As(err, &apiErr) {
			raw := apiErr.RawJSON()
			return "", wire.Response{Model: model, Backend: "anthropic"}, fmt.Errorf("anthropic %s: %s", string(apiErr.Type()), raw)
		}
		return "", wire.Response{Model: model, Backend: "anthropic"}, err
	}
	// Prefer the fetched document text from typed result blocks; fall back to text blocks.
	// Same citation-boundary splitting as WebSearch above (see the comment there) — join
	// fragments directly, no inserted separator.
	var doc, text strings.Builder
	fetched := false
	for _, cu := range msg.Content {
		switch v := cu.AsAny().(type) {
		case anthropicsdk.TextBlock:
			if v.Text != "" {
				text.WriteString(v.Text)
			}
		case anthropicsdk.WebFetchToolResultBlock:
			// The typed fetch result: a successful fetch carries the document
			// (a text source holds the readable content verbatim; a base64/PDF
			// source has no inline text to prefer). Error results carry no
			// document — the model's text fallback below explains the failure.
			fetched = true
			if res := v.Content.AsResponseWebFetchResultBlock(); res.Content.Source.Type == "text" {
				doc.WriteString(res.Content.Source.Data)
			}
		}
	}
	if !fetched {
		// The model answered without calling the tool (live: a refusal to
		// reproduce the page). That text is not the page; failing lets the
		// caller read the page directly.
		return "", anthropicSideUsage(msg, model), fmt.Errorf("anthropic web_fetch: the model did not fetch %s", url)
	}
	if strings.TrimSpace(doc.String()) != "" {
		return strings.TrimSpace(doc.String()), anthropicSideUsage(msg, model), nil
	}
	return strings.TrimSpace(text.String()), anthropicSideUsage(msg, model), nil
}

type blockAccum struct {
	typ       string
	id        string
	name      string
	text      strings.Builder
	json      strings.Builder
	thinking  strings.Builder
	signature string
	data      string
}

// Stream sends a streaming Messages request, forwarding text/usage to h as they arrive, and
// returns the fully assembled Response. It runs a bounded, emitted-aware retry for transient
// failures (429/5xx before the first token) — the same pattern the OpenAI provider uses, and
// the reliability the escalation paths (self_heal, plan review) most need. A stream can't
// resume mid-flight, so it only re-attempts when nothing was forwarded to h yet.
func (a *Anthropic) Stream(ctx context.Context, r wire.Request, h wire.StreamHandler) (wire.Response, error) {
	if a.apiKey == "" && a.bedrock == nil {
		return wire.Response{}, fmt.Errorf("no Anthropic API key (set %s)", EnvAnthropicKey)
	}
	// Claude Code compatibility mode: shape the request (identity + mcp__ tool
	// names) once, and restore memcode's tool names on the response.
	var oauthRev map[string]string
	if a.oauth {
		r, oauthRev = oauthEncodeRequest(r)
	}
	resp, err := withAuthHeal(a, func(key string) (wire.Response, error) {
		return provcore.StreamWithRetry(ctx, func() (wire.Response, bool, error) {
			return a.streamOnce(ctx, key, r, h)
		})
	})
	if err == nil {
		oauthDecodeResponse(&resp, oauthRev)
	}
	return resp, err
}

// streamOnce runs a single streaming attempt. emitted reports whether any content bytes were
// forwarded to h (after which retrying would duplicate output for the caller).
func (a *Anthropic) streamOnce(ctx context.Context, key string, r wire.Request, h wire.StreamHandler) (_ wire.Response, emitted bool, _ error) {
	maxTok := r.MaxTokens
	if maxTok == 0 {
		// 0 = uncapped. Anthropic REQUIRES max_tokens, so "uncapped" means the model's
		// own max output from the catalog (a value above the model max would 400).
		// The 4096 floor only covers a model the catalog doesn't declare — routing
		// serves cataloged models, so in practice the catalog value is used.
		if maxTok = catalog.MaxOutputTokens(a.catalogID(r.Model)); maxTok == 0 {
			maxTok = 4096
		}
	}

	ccIdentity := ""
	if a.oauth {
		ccIdentity = claudeCodeSystemPrefix
	}
	ck := a.catalogID(r.Model)
	rc := r
	rc.Model = ck // model facts (thinking shape, forced tool choice) by catalog id
	w := buildWire(rc, maxTok, true, ccIdentity)
	w.Model = r.Model // the wire carries the exact invocation id
	params := wireToParams(w)
	var extra []option.RequestOption
	if catalog.DropsUnboundThinking(ck) {
		extra = append(extra, option.WithHeaderAdd("anthropic-beta", thinkingBindingBeta))
	}
	cl := a.clientWithKey(key, extra...)
	// Bounded first-event and inactivity timeouts: a silent connection is
	// abandoned as a StreamStallError instead of holding the turn on Thinking.
	sctx, watch, stopWatch := provcore.WatchStream(ctx, provcore.StreamFirstEventTimeout, provcore.StreamStallIdle)
	defer stopWatch()
	stream := cl.Messages.NewStreaming(sctx, params)

	builders := map[int]*blockAccum{}
	var order []int
	// u is the message's usage as the vendor reported it (see streamUsage).
	var u streamUsage
	var stopReason string
	notifyUsage := func() {
		if h.Usage != nil {
			h.Usage(u.in, u.out)
		}
	}

	for stream.Next() {
		watch.Touch()
		switch evt := stream.Current().AsAny().(type) {
		case anthropicsdk.MessageStartEvent:
			u.start(evt.Message.Usage)
			notifyUsage()

		case anthropicsdk.ContentBlockStartEvent:
			b := &blockAccum{}
			switch cb := evt.ContentBlock.AsAny().(type) {
			case anthropicsdk.TextBlock:
				// Seed from the start event: with adaptive thinking Anthropic can
				// deliver a short answer's ENTIRE text here (no text_delta ever
				// follows). Discarding it streamed zero deltas and assembled an
				// empty reply — "pong" after a thinking block simply vanished.
				b.typ = "text"
				if cb.Text != "" {
					b.text.WriteString(cb.Text)
					if h.Text != nil {
						h.Text(cb.Text)
						emitted = true
					}
				}
			case anthropicsdk.ToolUseBlock:
				b.typ, b.id, b.name = "tool_use", cb.ID, cb.Name
			case anthropicsdk.ThinkingBlock:
				// Seed from the start event: Anthropic can deliver initial thinking text
				// and/or the signature HERE (not only via deltas — adaptive thinking with
				// display:omitted returns a signature-only start block with no signature_delta).
				// Discarding them corrupted the round-trip: the next turn sent back a
				// thinking block with empty/truncated fields, and Anthropic rejected it as
				// "thinking blocks in the latest assistant message cannot be modified".
				b.typ = "thinking"
				b.thinking.WriteString(cb.Thinking)
				b.signature = cb.Signature
			case anthropicsdk.RedactedThinkingBlock:
				// Capture the opaque Data here — it arrives whole on the start event, not
				// via deltas. Without it the block round-tripped as data:"" and the API
				// rejected the next turn (hard 400 once any redacted thinking appeared).
				b.typ, b.data = "redacted_thinking", cb.Data
			default:
				_ = cb
			}
			builders[int(evt.Index)] = b
			order = append(order, int(evt.Index))

		case anthropicsdk.ContentBlockDeltaEvent:
			b := builders[int(evt.Index)]
			if b == nil {
				continue
			}
			switch d := evt.Delta.AsAny().(type) {
			case anthropicsdk.TextDelta:
				b.text.WriteString(d.Text)
				if h.Text != nil {
					h.Text(d.Text)
					emitted = true // content forwarded — no longer safe to retry this stream
				}
			case anthropicsdk.InputJSONDelta:
				b.json.WriteString(d.PartialJSON)
			case anthropicsdk.ThinkingDelta:
				// Captured for the mandatory round-trip. The summary text also
				// streams to the display-only Reasoning channel; it never joins
				// the reply text.
				b.thinking.WriteString(d.Thinking)
				if h.Reasoning != nil && d.Thinking != "" {
					h.Reasoning(d.Thinking)
				}
			case anthropicsdk.SignatureDelta:
				b.signature += d.Signature
			}

		case anthropicsdk.MessageDeltaEvent:
			if evt.Delta.StopReason != "" {
				stopReason = string(evt.Delta.StopReason)
			}
			u.delta(evt.Usage)
			notifyUsage()
		}
	}
	if err := stream.Err(); err != nil {
		// Return whatever the vendor already billed before the cut — a cancelled or failed
		// stream still costs those tokens, and the Runner meters a response with usage even
		// on error, so this keeps the expensive-failure case visible in /status and the bill.
		// What that is: message_start's usage (input + cache counts, billed
		// once the request was accepted) plus the latest cumulative
		// message_delta, if one arrived before the cut. Output generated after
		// the last reported delta was never counted by the vendor in-stream and
		// is not estimated here.
		partial := u.response(wire.Response{Model: r.Model, Backend: "anthropic"})
		if ctx.Err() != nil {
			return partial, emitted, ctx.Err()
		}
		if watch.Stalled() {
			return partial, emitted, &provcore.StreamStallError{Backend: "anthropic", Idle: watch.Idle()}
		}
		var apiErr *anthropicsdk.Error
		if errors.As(err, &apiErr) {
			raw := apiErr.RawJSON()
			if provcore.IsOverflowMessage(raw) {
				return partial, emitted, &provcore.ContextOverflowError{Backend: "anthropic", Message: raw}
			}
			return partial, emitted, &apiError{msg: fmt.Sprintf("anthropic %s: %s", string(apiErr.Type()), raw), err: apiErr}
		}
		return partial, emitted, fmt.Errorf("anthropic stream: %w", err)
	}

	var blocks []wire.Block
	for _, idx := range order {
		b := builders[idx]
		switch b.typ {
		case "text":
			blocks = append(blocks, wire.Block{Type: "text", Text: b.text.String()})
		case "tool_use":
			input := strings.TrimSpace(b.json.String())
			if input == "" {
				input = "{}"
			}
			blocks = append(blocks, wire.Block{Type: "tool_use", ID: b.id, Name: b.name, Input: json.RawMessage(input)})
		case "thinking":
			// Preserve the thinking block verbatim — Signature is load-bearing for the
			// next turn's round-trip even when the thinking text is empty (omitted).
			blocks = append(blocks, wire.Block{Type: "thinking", Thinking: b.thinking.String(), Signature: b.signature})
		case "redacted_thinking":
			blocks = append(blocks, wire.Block{Type: "redacted_thinking", Data: b.data})
		}
	}
	return u.response(wire.Response{
		StopReason: stopReason, Blocks: blocks,
		Model: r.Model, Backend: "anthropic",
	}), emitted, nil
}

// streamUsage tallies one streamed message's usage. Anthropic (direct and on
// Amazon Bedrock) reports usage twice: message_start carries the input side
// (input_tokens, cache_read/cache_creation_input_tokens and the per-TTL
// cache_creation breakdown) with a placeholder output count, and every
// message_delta carries CUMULATIVE totals for the whole message — output
// always, input/cache fields when the vendor revises them (server tools add
// input mid-message). Because the counts are cumulative, each field takes the
// larger of what it has and the new report: never summed (double billing),
// never lowered by a delta that omits or zeroes a field. input_tokens is
// cache-EXCLUSIVE on this API (cache reads and writes are reported beside it),
// which is wire.Response's disjoint convention as-is.
type streamUsage struct {
	in, out, cacheRead, cacheWrite, cacheWrite1h, thinking int
	// searches: usage.server_tool_use.web_search_requests — the native
	// web_search tool's per-request fee counter (billed upstream per search).
	searches int
}

func (u *streamUsage) raise(dst *int, v int64) {
	if int(v) > *dst {
		*dst = int(v)
	}
}

// start adopts message_start's usage.
func (u *streamUsage) start(m anthropicsdk.Usage) {
	u.raise(&u.in, m.InputTokens)
	u.raise(&u.out, m.OutputTokens)
	u.raise(&u.cacheRead, m.CacheReadInputTokens)
	u.raise(&u.cacheWrite, m.CacheCreationInputTokens)
	u.cacheTTL(m.CacheCreation.Ephemeral1hInputTokens, m.CacheCreation.Ephemeral5mInputTokens)
	u.raise(&u.thinking, m.OutputTokensDetails.ThinkingTokens)
	u.raise(&u.searches, m.ServerToolUse.WebSearchRequests)
}

// delta folds in a message_delta's cumulative usage. The SDK's
// MessageDeltaUsage has no cache_creation field, so the per-TTL breakdown is
// read from the raw JSON when the vendor sends it there.
func (u *streamUsage) delta(d anthropicsdk.MessageDeltaUsage) {
	u.raise(&u.in, d.InputTokens)
	u.raise(&u.out, d.OutputTokens)
	u.raise(&u.cacheRead, d.CacheReadInputTokens)
	u.raise(&u.cacheWrite, d.CacheCreationInputTokens)
	u.raise(&u.thinking, d.OutputTokensDetails.ThinkingTokens)
	u.raise(&u.searches, d.ServerToolUse.WebSearchRequests)
	if raw := d.RawJSON(); strings.Contains(raw, `"cache_creation"`) {
		var x struct {
			CacheCreation *struct {
				H1 int64 `json:"ephemeral_1h_input_tokens"`
				M5 int64 `json:"ephemeral_5m_input_tokens"`
			} `json:"cache_creation"`
		}
		if json.Unmarshal([]byte(raw), &x) == nil && x.CacheCreation != nil {
			u.cacheTTL(x.CacheCreation.H1, x.CacheCreation.M5)
		}
	}
}

// cacheTTL folds in a per-TTL cache-write breakdown. Its sum is the cache
// write total too, so a report whose cache_creation_input_tokens lags the
// breakdown still counts every written token.
func (u *streamUsage) cacheTTL(h1, m5 int64) {
	u.raise(&u.cacheWrite1h, h1)
	u.raise(&u.cacheWrite, h1+m5)
}

// response stamps the tally onto r. CacheWrite1hTokens is a subset of
// CacheWriteTokens; ReasoningTokens a subset of OutputTokens.
func (u streamUsage) response(r wire.Response) wire.Response {
	r.InputTokens, r.OutputTokens = u.in, u.out
	r.CacheReadTokens, r.CacheWriteTokens = u.cacheRead, u.cacheWrite
	r.CacheWrite1hTokens = min(u.cacheWrite1h, u.cacheWrite)
	r.ReasoningTokens = min(u.thinking, u.out)
	r.SearchCount = u.searches
	return r
}
