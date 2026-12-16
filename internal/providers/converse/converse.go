// Package converse is the Amazon Bedrock Converse / ConverseStream adapter: it
// speaks memcode's provider-neutral wire types for Bedrock models that are
// neither Anthropic- nor OpenAI-dialect (Llama, Nova, Mistral, DeepSeek, Qwen,
// …). Transport encoding only — no routing policy, no metering, no client
// construction: the caller hands in a bedrockruntime client already built on
// the guarded turn HTTP client (provcore.NewTurnHTTPClient), so outbound
// enforcement applies to every request this adapter makes.
//
// Everything the adapter may send is gated by Capabilities — what is KNOWN
// about the bound model. A request that needs an unknown capability (tools,
// forced tool choice, images, documents) fails with a clear error instead of
// being silently degraded.
package converse

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/bedrockruntime"
	"github.com/aws/aws-sdk-go-v2/service/bedrockruntime/types"

	"github.com/memcode-ai/memcode/internal/providers/provcore"
	"github.com/memcode-ai/memcode/internal/wire"
)

// RuntimeAPI is the subset of *bedrockruntime.Client the adapter uses (fakeable in tests).
type RuntimeAPI interface {
	Converse(ctx context.Context, in *bedrockruntime.ConverseInput, optFns ...func(*bedrockruntime.Options)) (*bedrockruntime.ConverseOutput, error)
	ConverseStream(ctx context.Context, in *bedrockruntime.ConverseStreamInput, optFns ...func(*bedrockruntime.Options)) (*bedrockruntime.ConverseStreamOutput, error)
}

// Capabilities are what is KNOWN about the bound model; zero values mean
// unknown/unsupported and must not be assumed.
type Capabilities struct {
	Tools       bool // toolConfig may be sent
	ToolChoice  bool // forced toolChoice (any/tool) accepted
	CachePoints bool // cachePoint blocks accepted (system / messages / tools)
	// NoToolCachePoint: the model accepts cachePoint in system and plain
	// messages but rejects it inside toolConfig and in messages carrying tool
	// use/results (Amazon Nova, verified live: "extraneous key [cachePoint] is
	// not permitted"). The system checkpoint still caches the stable prefix.
	NoToolCachePoint bool
	Images           bool
	Documents        bool
	Reasoning        bool // reasoningContent blocks may be returned and must be round-tripped
	// ReasoningFields, when non-nil, returns additionalModelRequestFields for an effort level
	// (model-specific: e.g. {"reasoning_config": {...}}); nil result = send nothing.
	ReasoningFields func(e wire.Effort) map[string]any
	MaxOutput       int // 0 = unknown: send no maxTokens unless the request sets MaxTokens
}

// Options configure an Adapter.
type Options struct {
	Backend string // stamped on wire.Response.Backend (e.g. "bedrock:dev")
	Model   string // canonical model id stamped on wire.Response.Model (NOT the invocation id)
	Caps    Capabilities
}

// Adapter serves wire requests over Bedrock Converse.
type Adapter struct {
	rt  RuntimeAPI
	opt Options
}

// New returns an adapter over rt.
func New(rt RuntimeAPI, opt Options) *Adapter {
	return &Adapter{rt: rt, opt: opt}
}

func (a *Adapter) backend() string {
	if a.opt.Backend != "" {
		return a.opt.Backend
	}
	return "bedrock"
}

func (a *Adapter) model(r wire.Request) string {
	if a.opt.Model != "" {
		return a.opt.Model
	}
	return r.Model
}

// noSDKRetry disables the SDK's own retry for one call: provcore's bounded,
// emitted-aware loop is the only retry layer (the anthropic adapter's
// WithMaxRetries(0) equivalent).
func noSDKRetry(o *bedrockruntime.Options) { o.RetryMaxAttempts = 1 }

// Complete runs a non-streamed Converse call (with the shared retry kernel)
// and assembles the Response.
func (a *Adapter) Complete(ctx context.Context, r wire.Request) (wire.Response, error) {
	req, err := a.build(r)
	if err != nil {
		return wire.Response{}, err
	}
	in := &bedrockruntime.ConverseInput{
		ModelId:                      aws.String(r.Model),
		System:                       req.system,
		Messages:                     req.messages,
		ToolConfig:                   req.tools,
		InferenceConfig:              req.inference,
		AdditionalModelRequestFields: req.extra,
	}
	out, err := provcore.WithRetry(ctx, func() (*bedrockruntime.ConverseOutput, error) {
		return a.rt.Converse(ctx, in, noSDKRetry)
	})
	if err != nil {
		if ctx.Err() != nil {
			return a.stamp(r, wire.Response{}), ctx.Err()
		}
		return a.stamp(r, wire.Response{}), a.wrapErr(err)
	}
	resp := wire.Response{}
	if out != nil {
		applyUsage(&resp, out.Usage)
		if msg, ok := out.Output.(*types.ConverseOutputMemberMessage); ok {
			blocks, err := responseBlocks(msg.Value.Content)
			if err != nil {
				return a.stamp(r, resp), err
			}
			resp.Blocks = blocks
		}
		resp.StopReason = mapStopReason(out.StopReason, resp.Blocks)
	}
	return a.stamp(r, resp), nil
}

func (a *Adapter) stamp(r wire.Request, resp wire.Response) wire.Response {
	resp.Model = a.model(r)
	resp.Backend = a.backend()
	return resp
}

// applyUsage maps Bedrock TokenUsage onto the wire's disjoint counts.
//
// Converse's inputTokens EXCLUDES cache reads and writes. The Bedrock user
// guide (prompt-caching.html) states it: "inputTokens represents only the
// non-cached input tokens … total input tokens = inputTokens +
// cacheReadInputTokens + cacheWriteInputTokens" — exactly wire.Response's
// disjoint InputTokens (TotalInput sums the three), so RateCard.Cost bills
// each token once.
//
// cacheDetails is the per-TTL cache-write breakdown (1h before 5m); its "1h"
// entries are the CacheWrite1hTokens subset billed at the 1h rate. Converse
// reports no separate reasoning-token count, so ReasoningTokens stays 0.
// Usage is a single final report (metadata event / Converse output), so it
// REPLACES the response's counts rather than adding to them.
func applyUsage(resp *wire.Response, u *types.TokenUsage) {
	if u == nil {
		return
	}
	in, out := i32(u.InputTokens), i32(u.OutputTokens)
	cr, cw := i32(u.CacheReadInputTokens), i32(u.CacheWriteInputTokens)
	var w1h int
	for _, d := range u.CacheDetails {
		if d.Ttl == types.CacheTTLOneHour {
			w1h += i32(d.InputTokens)
		}
	}
	if w1h > cw {
		w1h = cw // a subset of cache writes, never more
	}
	resp.InputTokens, resp.OutputTokens, resp.CacheReadTokens, resp.CacheWriteTokens, resp.CacheWrite1hTokens = in, out, cr, cw, w1h
}

func i32(p *int32) int {
	if p == nil {
		return 0
	}
	return int(*p)
}

// mapStopReason normalizes Converse's stop reasons onto the wire vocabulary.
// stop_sequence is a normal end; model_context_window_exceeded truncated the
// output like max_tokens. Guardrail/content-filter/malformed stops pass through
// VERBATIM — the anthropic adapter's handling of "refusal": every caller treats
// an unrecognized stop as a finished turn (end_turn behavior) while the reason
// stays visible on Response.StopReason. Some Bedrock models report end_turn
// even when they emitted tool calls; a turn carrying tool_use blocks is a
// tool_use stop.
func mapStopReason(sr types.StopReason, blocks []wire.Block) string {
	var out string
	switch sr {
	case types.StopReasonEndTurn, types.StopReasonStopSequence, "":
		out = "end_turn"
	case types.StopReasonToolUse:
		out = "tool_use"
	case types.StopReasonMaxTokens, types.StopReasonModelContextWindowExceeded:
		out = "max_tokens"
	default:
		return string(sr)
	}
	if out == "end_turn" {
		for _, b := range blocks {
			if b.Type == "tool_use" {
				return "tool_use"
			}
		}
	}
	return out
}

// responseBlocks maps a Converse output message onto wire blocks.
func responseBlocks(content []types.ContentBlock) ([]wire.Block, error) {
	var blocks []wire.Block
	for _, cb := range content {
		switch v := cb.(type) {
		case *types.ContentBlockMemberText:
			blocks = append(blocks, wire.Block{Type: "text", Text: v.Value})
		case *types.ContentBlockMemberToolUse:
			input := "{}"
			if v.Value.Input != nil {
				raw, err := v.Value.Input.MarshalSmithyDocument()
				if err != nil {
					return nil, fmt.Errorf("bedrock converse: tool_use input: %w", err)
				}
				if s := strings.TrimSpace(string(raw)); s != "" && s != "null" {
					input = s
				}
			}
			blocks = append(blocks, wire.Block{Type: "tool_use", ID: aws.ToString(v.Value.ToolUseId),
				Name: aws.ToString(v.Value.Name), Input: json.RawMessage(input)})
		case *types.ContentBlockMemberReasoningContent:
			switch rc := v.Value.(type) {
			case *types.ReasoningContentBlockMemberReasoningText:
				blocks = append(blocks, wire.Block{Type: "thinking",
					Thinking: aws.ToString(rc.Value.Text), Signature: aws.ToString(rc.Value.Signature)})
			case *types.ReasoningContentBlockMemberRedactedContent:
				blocks = append(blocks, wire.Block{Type: "redacted_thinking",
					Data: base64.StdEncoding.EncodeToString(rc.Value)})
			}
		}
	}
	return blocks, nil
}
