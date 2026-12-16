package anthropic

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/memcode-ai/memcode/internal/wire"
)

// sseEvents renders (event, data) pairs as an SSE body.
func sseEvents(pairs ...string) string {
	var b strings.Builder
	for i := 0; i+1 < len(pairs); i += 2 {
		b.WriteString("event: " + pairs[i] + "\ndata: " + pairs[i+1] + "\n\n")
	}
	return b.String()
}

const (
	evTextStart = `{"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`
	evTextDelta = `{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"partial"}}`
	evTextStop  = `{"type":"content_block_stop","index":0}`
	evStop      = `{"type":"message_stop"}`
)

func msgStart(usage string) string {
	return `{"type":"message_start","message":{"id":"m","type":"message","role":"assistant","content":[],"model":"m","usage":` + usage + `}}`
}

func msgDelta(usage string) string {
	return `{"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":` + usage + `}`
}

type usageWant struct{ in, out, cr, cw, cw1h, think int }

func gotUsage(r wire.Response) usageWant {
	return usageWant{r.InputTokens, r.OutputTokens, r.CacheReadTokens, r.CacheWriteTokens, r.CacheWrite1hTokens, r.ReasoningTokens}
}

// Usage accounting across every stream shape: message_start only, revised by
// message_delta (incl. the per-TTL cache_creation breakdown), and cumulative
// deltas that must be max'ed, never summed or lowered.
func TestStreamUsageAccounting(t *testing.T) {
	cases := []struct {
		name string
		sse  string
		want usageWant
	}{
		{"usage only in message_start (delta reports output only)", sseEvents(
			"message_start", msgStart(`{"input_tokens":50,"output_tokens":1,"cache_read_input_tokens":900,"cache_creation_input_tokens":300,"cache_creation":{"ephemeral_1h_input_tokens":200,"ephemeral_5m_input_tokens":100}}`),
			"content_block_start", evTextStart, "content_block_delta", evTextDelta, "content_block_stop", evTextStop,
			"message_delta", msgDelta(`{"output_tokens":20}`),
			"message_stop", evStop),
			usageWant{in: 50, out: 20, cr: 900, cw: 300, cw1h: 200}},
		{"message_delta revises input, cache and the 1h breakdown", sseEvents(
			"message_start", msgStart(`{"input_tokens":50,"output_tokens":1,"cache_read_input_tokens":0,"cache_creation_input_tokens":0}`),
			"content_block_start", evTextStart, "content_block_delta", evTextDelta, "content_block_stop", evTextStop,
			"message_delta", msgDelta(`{"input_tokens":60,"output_tokens":30,"cache_read_input_tokens":10,"cache_creation_input_tokens":400,"cache_creation":{"ephemeral_1h_input_tokens":250,"ephemeral_5m_input_tokens":150},"output_tokens_details":{"thinking_tokens":12}}`),
			"message_stop", evStop),
			usageWant{in: 60, out: 30, cr: 10, cw: 400, cw1h: 250, think: 12}},
		{"breakdown without a total still counts every written token", sseEvents(
			"message_start", msgStart(`{"input_tokens":5,"output_tokens":1}`),
			"message_delta", msgDelta(`{"output_tokens":3,"cache_creation":{"ephemeral_1h_input_tokens":70,"ephemeral_5m_input_tokens":30}}`),
			"message_stop", evStop),
			usageWant{in: 5, out: 3, cw: 100, cw1h: 70}},
		{"cumulative deltas take the final value, never a sum", sseEvents(
			"message_start", msgStart(`{"input_tokens":50,"output_tokens":1,"cache_creation_input_tokens":300,"cache_creation":{"ephemeral_1h_input_tokens":300,"ephemeral_5m_input_tokens":0}}`),
			"content_block_start", evTextStart, "content_block_delta", evTextDelta, "content_block_stop", evTextStop,
			"message_delta", `{"type":"message_delta","delta":{},"usage":{"output_tokens":10,"input_tokens":50,"cache_creation_input_tokens":300}}`,
			"message_delta", msgDelta(`{"output_tokens":25,"input_tokens":0,"cache_creation_input_tokens":0,"cache_read_input_tokens":0}`),
			"message_stop", evStop),
			usageWant{in: 50, out: 25, cw: 300, cw1h: 300}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("content-type", "text/event-stream")
				w.Write([]byte(tc.sse))
			}))
			defer srv.Close()
			c := NewAnthropic("test-key")
			c.baseURL = srv.URL
			var lastIn, lastOut int
			resp, err := c.Stream(context.Background(), wire.Request{Model: "m"}, wire.StreamHandler{
				Text:  func(string) {},
				Usage: func(in, out int) { lastIn, lastOut = in, out },
			})
			if err != nil {
				t.Fatal(err)
			}
			if got := gotUsage(resp); got != tc.want {
				t.Fatalf("usage = %+v, want %+v", got, tc.want)
			}
			if lastIn != tc.want.in || lastOut != tc.want.out {
				t.Fatalf("handler saw in=%d out=%d", lastIn, lastOut)
			}
			// Complete (non-streaming contract) assembles the same usage.
			cresp, err := c.Complete(context.Background(), wire.Request{Model: "m"})
			if err != nil || gotUsage(cresp) != tc.want {
				t.Fatalf("Complete usage = %+v err %v", gotUsage(cresp), err)
			}
		})
	}
}

// A stream cut by an error event after partial output returns the usage the
// vendor reported before the cut (message_start's input side + the last
// delta), once, alongside the error — and is never retried (output emitted).
func TestStreamErrorAfterPartialOutputKeepsReportedUsage(t *testing.T) {
	calls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		w.Header().Set("content-type", "text/event-stream")
		w.Write([]byte(sseEvents(
			"message_start", msgStart(`{"input_tokens":40,"output_tokens":1,"cache_read_input_tokens":500,"cache_creation_input_tokens":60,"cache_creation":{"ephemeral_1h_input_tokens":60,"ephemeral_5m_input_tokens":0}}`),
			"content_block_start", evTextStart, "content_block_delta", evTextDelta,
			"message_delta", `{"type":"message_delta","delta":{},"usage":{"output_tokens":9}}`,
			"error", `{"type":"error","error":{"type":"overloaded_error","message":"Overloaded"}}`)))
	}))
	defer srv.Close()
	c := NewAnthropic("test-key")
	c.baseURL = srv.URL
	resp, err := c.Stream(context.Background(), wire.Request{Model: "m"}, wire.StreamHandler{Text: func(string) {}})
	if err == nil {
		t.Fatal("want error")
	}
	if calls != 1 {
		t.Fatalf("attempts = %d, want 1 (output already emitted)", calls)
	}
	if got, want := gotUsage(resp), (usageWant{in: 40, out: 9, cr: 500, cw: 60, cw1h: 60}); got != want {
		t.Fatalf("partial usage = %+v, want %+v", got, want)
	}
	if resp.Backend != "anthropic" || resp.Model != "m" {
		t.Fatalf("partial not tagged: %+v", resp)
	}
}

// A request cancelled mid-stream returns ctx.Err() with the usage reported so
// far (message_start was billed); nothing beyond what the vendor reported.
func TestStreamCancelledMidStreamKeepsReportedUsage(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("content-type", "text/event-stream")
		w.Write([]byte(sseEvents(
			"message_start", msgStart(`{"input_tokens":70,"output_tokens":1,"cache_read_input_tokens":30}`),
			"content_block_start", evTextStart, "content_block_delta", evTextDelta)))
		w.(http.Flusher).Flush()
		select { // hold the stream open until the client goes away
		case <-r.Context().Done():
		case <-release:
		}
	}))
	defer srv.Close()
	defer close(release)
	c := NewAnthropic("test-key")
	c.baseURL = srv.URL
	resp, err := c.Stream(ctx, wire.Request{Model: "m"}, wire.StreamHandler{Text: func(string) { cancel() }})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want context.Canceled", err)
	}
	if got, want := gotUsage(resp), (usageWant{in: 70, out: 1, cr: 30}); got != want {
		t.Fatalf("cancelled usage = %+v, want %+v", got, want)
	}
}

// A transient failure BEFORE any output (no message_start → no usage) is
// retried, and the retry's usage is the only usage: nothing is invented for
// the failed attempt, nothing double counted.
func TestStreamRetryBeforeOutputCountsOnlyReportedUsage(t *testing.T) {
	calls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		if calls == 1 {
			w.Header().Set("content-type", "application/json")
			w.WriteHeader(529)
			w.Write([]byte(`{"type":"error","error":{"type":"overloaded_error","message":"Overloaded"}}`))
			return
		}
		w.Header().Set("content-type", "text/event-stream")
		w.Write([]byte(sseEvents(
			"message_start", msgStart(`{"input_tokens":11,"output_tokens":1}`),
			"message_delta", msgDelta(`{"output_tokens":4}`),
			"message_stop", evStop)))
	}))
	defer srv.Close()
	c := NewAnthropic("test-key")
	c.baseURL = srv.URL
	resp, err := c.Stream(context.Background(), wire.Request{Model: "m"}, wire.StreamHandler{})
	if err != nil {
		t.Fatal(err)
	}
	if calls != 2 {
		t.Fatalf("attempts = %d", calls)
	}
	if got, want := gotUsage(resp), (usageWant{in: 11, out: 4}); got != want {
		t.Fatalf("usage = %+v, want %+v", got, want)
	}
}
