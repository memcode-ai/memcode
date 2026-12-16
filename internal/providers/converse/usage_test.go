package converse

import (
	"context"
	"errors"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/bedrockruntime"
	"github.com/aws/aws-sdk-go-v2/service/bedrockruntime/types"

	"github.com/memcode-ai/memcode/internal/wire"
)

type cvUsage struct{ in, out, cr, cw, cw1h int }

func cvGot(r wire.Response) cvUsage {
	return cvUsage{r.InputTokens, r.OutputTokens, r.CacheReadTokens, r.CacheWriteTokens, r.CacheWrite1hTokens}
}

func metaTTLEv(in, out, read, write int32, details ...types.CacheDetail) types.ConverseStreamOutput {
	ev := metaEv(in, out, read, write).(*types.ConverseStreamOutputMemberMetadata)
	ev.Value.Usage.CacheDetails = details
	return ev
}

func ttl(t types.CacheTTL, n int32) types.CacheDetail {
	return types.CacheDetail{Ttl: t, InputTokens: aws.Int32(n)}
}

// Converse's metadata usage: inputTokens is already cache-exclusive (Bedrock
// prompt-caching guide), cache read/write map 1:1, and cacheDetails' "1h"
// entry is the 1h-billed subset of cache writes.
func TestConverseMetadataUsage(t *testing.T) {
	cases := []struct {
		name string
		meta types.ConverseStreamOutput
		want cvUsage
	}{
		{"no cache", metaEv(120, 40, 0, 0), cvUsage{in: 120, out: 40}},
		{"cache read only", metaEv(28, 294, 1898, 0), cvUsage{in: 28, out: 294, cr: 1898}},
		{"cache write 5m only", metaTTLEv(28, 253, 0, 1898, ttl(types.CacheTTLFiveMinutes, 1898)), cvUsage{in: 28, out: 253, cw: 1898}},
		{"cache write split 1h + 5m", metaTTLEv(10, 5, 300, 1000, ttl(types.CacheTTLOneHour, 700), ttl(types.CacheTTLFiveMinutes, 300)),
			cvUsage{in: 10, out: 5, cr: 300, cw: 1000, cw1h: 700}},
		{"1h detail never exceeds the write total", metaTTLEv(1, 1, 0, 100, ttl(types.CacheTTLOneHour, 500)), cvUsage{in: 1, out: 1, cw: 100, cw1h: 100}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fr := &fakeRT{streams: []func() (eventStream, error){streamOf(nil, textEv(0, "x"), stopEv(types.StopReasonEndTurn), tc.meta)}}
			resp, err := New(fr, Options{Caps: allCaps}).Stream(context.Background(), baseReq(), wire.StreamHandler{})
			if err != nil {
				t.Fatal(err)
			}
			if got := cvGot(resp); got != tc.want {
				t.Fatalf("usage = %+v, want %+v", got, tc.want)
			}
			// Complete maps the same TokenUsage the same way.
			u := tc.meta.(*types.ConverseStreamOutputMemberMetadata).Value.Usage
			fc := &fakeRT{convOut: &bedrockruntime.ConverseOutput{StopReason: types.StopReasonEndTurn, Usage: u,
				Output: &types.ConverseOutputMemberMessage{Value: types.Message{Role: types.ConversationRoleAssistant,
					Content: []types.ContentBlock{&types.ContentBlockMemberText{Value: "x"}}}}}}
			cresp, err := New(fc, Options{Caps: allCaps}).Complete(context.Background(), baseReq())
			if err != nil || cvGot(cresp) != tc.want {
				t.Fatalf("Complete usage = %+v err %v", cvGot(cresp), err)
			}
		})
	}
}

// Converse reports usage only in the trailing metadata event. A stream that
// errors (or is cancelled) after partial output, before metadata, therefore
// carries no usage: none is invented.
func TestConverseInterruptedStreamReportsNoUsage(t *testing.T) {
	throttle := &types.ModelStreamErrorException{Message: aws.String("cut")}
	fr := &fakeRT{streams: []func() (eventStream, error){streamOf(throttle, textEv(0, "partial"))}}
	resp, err := New(fr, Options{Caps: allCaps}).Stream(context.Background(), baseReq(), wire.StreamHandler{Text: func(string) {}})
	if err == nil {
		t.Fatal("want error")
	}
	if got := cvGot(resp); got != (cvUsage{}) {
		t.Fatalf("usage = %+v, want none", got)
	}

	ctx, cancel := context.WithCancel(context.Background())
	ch := make(chan types.ConverseStreamOutput, 1)
	ch <- textEv(0, "partial")
	open := &fakeStream{ch: ch} // never closed: only cancellation ends it
	fr2 := &fakeRT{streams: []func() (eventStream, error){func() (eventStream, error) { return open, nil }}}
	resp, err = New(fr2, Options{Caps: allCaps}).Stream(ctx, baseReq(), wire.StreamHandler{Text: func(string) { cancel() }})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want context.Canceled", err)
	}
	if got := cvGot(resp); got != (cvUsage{}) {
		t.Fatalf("cancelled usage = %+v, want none", got)
	}
}

// Metadata that arrived before a late stream error is kept (billed) and
// returned once alongside the error.
func TestConverseErrorAfterMetadataKeepsUsage(t *testing.T) {
	cut := &types.ModelStreamErrorException{Message: aws.String("late")}
	fr := &fakeRT{streams: []func() (eventStream, error){streamOf(cut, textEv(0, "x"), stopEv(types.StopReasonEndTurn), metaEv(9, 3, 4, 0))}}
	resp, err := New(fr, Options{Caps: allCaps}).Stream(context.Background(), baseReq(), wire.StreamHandler{Text: func(string) {}})
	if err == nil {
		t.Fatal("want error")
	}
	if got := cvGot(resp); got != (cvUsage{in: 9, out: 3, cr: 4}) {
		t.Fatalf("usage = %+v", got)
	}
}
