package converse

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"strings"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/bedrockruntime"
	"github.com/aws/aws-sdk-go-v2/service/bedrockruntime/types"

	"github.com/memcode-ai/memcode/internal/providers/provcore"
	"github.com/memcode-ai/memcode/internal/wire"
)

// eventStream is the slice of *bedrockruntime.ConverseStreamEventStream the
// adapter consumes: events arrive on a channel that closes at end of stream
// (or on error, which Err then reports); Close releases the connection.
type eventStream interface {
	Events() <-chan types.ConverseStreamOutput
	Err() error
	Close() error
}

// streamOpener lets a test fake hand back synthetic event streams (a real
// ConverseStreamOutput's stream is unexported and can't be constructed).
type streamOpener interface {
	openStream(ctx context.Context, in *bedrockruntime.ConverseStreamInput) (eventStream, error)
}

func (a *Adapter) openStream(ctx context.Context, in *bedrockruntime.ConverseStreamInput) (eventStream, error) {
	if so, ok := a.rt.(streamOpener); ok {
		return so.openStream(ctx, in)
	}
	out, err := a.rt.ConverseStream(ctx, in, noSDKRetry)
	if err != nil {
		return nil, err
	}
	if out == nil || out.GetStream() == nil {
		return nil, errors.New("bedrock converse: ConverseStream returned no event stream")
	}
	return out.GetStream(), nil
}

// Stream runs ConverseStream, forwarding text/reasoning/usage to h, and returns
// the assembled Response. Transient failures retry through the shared kernel
// ONLY while nothing has been forwarded to h (a stream can't resume).
func (a *Adapter) Stream(ctx context.Context, r wire.Request, h wire.StreamHandler) (wire.Response, error) {
	req, err := a.build(r)
	if err != nil {
		return wire.Response{}, err
	}
	in := &bedrockruntime.ConverseStreamInput{
		ModelId:                      aws.String(r.Model),
		System:                       req.system,
		Messages:                     req.messages,
		ToolConfig:                   req.tools,
		InferenceConfig:              req.inference,
		AdditionalModelRequestFields: req.extra,
	}
	return provcore.StreamWithRetry(ctx, func() (wire.Response, bool, error) {
		return a.streamOnce(ctx, r, in, h)
	})
}

type accum struct {
	typ       string // text | tool_use | thinking | redacted_thinking
	id, name  string
	text      strings.Builder
	json      strings.Builder
	signature string
	redacted  []byte
}

func (a *Adapter) streamOnce(ctx context.Context, r wire.Request, in *bedrockruntime.ConverseStreamInput, h wire.StreamHandler) (_ wire.Response, emitted bool, _ error) {
	sctx, watch, stopWatch := provcore.WatchStream(ctx, provcore.StreamFirstEventTimeout, provcore.StreamStallIdle)
	defer stopWatch()

	var resp wire.Response
	es, err := a.openStream(sctx, in)
	if err != nil {
		return a.stamp(r, resp), false, a.streamErr(ctx, watch, err)
	}
	defer es.Close()

	builders := map[int32]*accum{}
	var order []int32
	get := func(idx int32, typ string) *accum {
		b := builders[idx]
		if b == nil {
			b = &accum{typ: typ}
			builders[idx] = b
			order = append(order, idx)
		}
		if b.typ == "" {
			b.typ = typ
		}
		return b
	}
	var stop types.StopReason
	stopped := false

	events := es.Events()
loop:
	for {
		var ev types.ConverseStreamOutput
		var ok bool
		select {
		case ev, ok = <-events:
		case <-sctx.Done():
			break loop
		}
		if !ok {
			break loop
		}
		watch.Touch()
		switch e := ev.(type) {
		case *types.ConverseStreamOutputMemberContentBlockStart:
			idx := aws.ToInt32(e.Value.ContentBlockIndex)
			if tu, ok := e.Value.Start.(*types.ContentBlockStartMemberToolUse); ok {
				b := get(idx, "tool_use")
				b.typ, b.id, b.name = "tool_use", aws.ToString(tu.Value.ToolUseId), aws.ToString(tu.Value.Name)
			}
		case *types.ConverseStreamOutputMemberContentBlockDelta:
			idx := aws.ToInt32(e.Value.ContentBlockIndex)
			switch d := e.Value.Delta.(type) {
			case *types.ContentBlockDeltaMemberText:
				b := get(idx, "text")
				b.text.WriteString(d.Value)
				if h.Text != nil && d.Value != "" {
					h.Text(d.Value)
					emitted = true // content forwarded — no longer safe to retry
				}
			case *types.ContentBlockDeltaMemberToolUse:
				get(idx, "tool_use").json.WriteString(aws.ToString(d.Value.Input))
			case *types.ContentBlockDeltaMemberReasoningContent:
				switch rd := d.Value.(type) {
				case *types.ReasoningContentBlockDeltaMemberText:
					b := get(idx, "thinking")
					b.text.WriteString(rd.Value)
					if h.Reasoning != nil && rd.Value != "" {
						h.Reasoning(rd.Value)
					}
				case *types.ReasoningContentBlockDeltaMemberSignature:
					get(idx, "thinking").signature += rd.Value
				case *types.ReasoningContentBlockDeltaMemberRedactedContent:
					b := get(idx, "redacted_thinking")
					b.typ = "redacted_thinking"
					b.redacted = append(b.redacted, rd.Value...)
				}
			}
		case *types.ConverseStreamOutputMemberMessageStop:
			stop, stopped = e.Value.StopReason, true
		case *types.ConverseStreamOutputMemberMetadata:
			if e.Value.Usage != nil {
				applyUsage(&resp, e.Value.Usage)
				if h.Usage != nil {
					h.Usage(resp.InputTokens, resp.OutputTokens)
				}
			}
		}
	}
	cerr := es.Close()
	serr := es.Err()
	if serr == nil {
		serr = cerr
	}
	if ctx.Err() != nil || watch.Stalled() || (serr != nil) {
		if serr == nil {
			serr = sctx.Err()
		}
		return a.stamp(r, resp), emitted, a.streamErr(ctx, watch, serr)
	}
	if !stopped {
		return a.stamp(r, resp), emitted, errors.New("bedrock converse: stream ended before messageStop")
	}

	for _, idx := range order {
		b := builders[idx]
		switch b.typ {
		case "text":
			resp.Blocks = append(resp.Blocks, wire.Block{Type: "text", Text: b.text.String()})
		case "tool_use":
			input := strings.TrimSpace(b.json.String())
			if input == "" {
				input = "{}"
			}
			resp.Blocks = append(resp.Blocks, wire.Block{Type: "tool_use", ID: b.id, Name: b.name, Input: json.RawMessage(input)})
		case "thinking":
			resp.Blocks = append(resp.Blocks, wire.Block{Type: "thinking", Thinking: b.text.String(), Signature: b.signature})
		case "redacted_thinking":
			resp.Blocks = append(resp.Blocks, wire.Block{Type: "redacted_thinking", Data: base64.StdEncoding.EncodeToString(b.redacted)})
		}
	}
	resp.StopReason = mapStopReason(stop, resp.Blocks)
	return a.stamp(r, resp), emitted, nil
}

// streamErr classifies a stream failure: caller cancellation wins, then a
// stall, then the AWS error (wrapped, original reachable).
func (a *Adapter) streamErr(ctx context.Context, watch *provcore.StallWatch, err error) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if watch.Stalled() {
		return &provcore.StreamStallError{Backend: a.backend(), Idle: watch.Idle()}
	}
	return a.wrapErr(err)
}
