package openai

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/memcode-ai/memcode/catalog"
	"github.com/memcode-ai/memcode/internal/wire"
)

const evOutText = "event: response.output_text.delta\ndata: {\"type\":\"response.output_text.delta\",\"item_id\":\"msg_1\",\"output_index\":0,\"content_index\":0,\"delta\":\"partial\"}\n\n"

func terminal(typ, usage string) string {
	status := map[string]string{"response.completed": "completed", "response.incomplete": "incomplete", "response.failed": "failed"}[typ]
	extra := ""
	if typ == "response.failed" {
		extra = `"error":{"code":"server_error","message":"boom"},`
	}
	return "event: " + typ + "\ndata: {\"type\":\"" + typ + "\",\"response\":{\"id\":\"r\",\"status\":\"" + status + "\"," + extra +
		"\"output\":[],\"usage\":" + usage + "}}\n\n"
}

type oaUsage struct{ in, out, cr, cw, reasoning int }

func oaGot(r wire.Response) oaUsage {
	return oaUsage{r.InputTokens, r.OutputTokens, r.CacheReadTokens, r.CacheWriteTokens, r.ReasoningTokens}
}

// Responses usage: input_tokens is inclusive of cached_tokens AND
// cache_write_tokens (carved out into the disjoint wire counts), reasoning is a
// subset of output (never re-added). completed / incomplete / failed all carry
// usage; usage is cumulative so the terminal report replaces, never adds.
func TestResponsesUsageAccounting(t *testing.T) {
	const u = `{"input_tokens":1000,"output_tokens":300,"total_tokens":1300,"input_tokens_details":{"cached_tokens":600,"cache_write_tokens":250},"output_tokens_details":{"reasoning_tokens":120}}`
	want := oaUsage{in: 150, out: 300, cr: 600, cw: 250, reasoning: 120}
	cases := []struct {
		name    string
		sse     string
		wantErr bool
		stop    string
	}{
		{"completed", evOutText + terminal("response.completed", u), false, "end_turn"},
		{"incomplete", evOutText + terminal("response.incomplete", u), false, "max_tokens"},
		{"failed after partial output", evOutText + terminal("response.failed", u), true, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			calls := 0
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls++
				w.Header().Set("content-type", "text/event-stream")
				w.Write([]byte(tc.sse))
			}))
			defer srv.Close()
			c := NewOpenAI("sk-test")
			c.baseURL = srv.URL
			resp, err := c.Stream(context.Background(), wire.Request{Model: catalog.ModelTerra}, wire.StreamHandler{Text: func(string) {}})
			if (err != nil) != tc.wantErr {
				t.Fatalf("err = %v", err)
			}
			if calls != 1 {
				t.Fatalf("attempts = %d (output was emitted: never retried)", calls)
			}
			if got := oaGot(resp); got != want {
				t.Fatalf("usage = %+v, want %+v", got, want)
			}
			if resp.TotalInput() != 1000 {
				t.Fatalf("TotalInput = %d, want the reported 1000", resp.TotalInput())
			}
			if !tc.wantErr && resp.StopReason != tc.stop {
				t.Fatalf("stop = %q", resp.StopReason)
			}
		})
	}
}

// A vendor report whose cache counts exceed input_tokens is clamped, never
// producing negative uncached input.
func TestResponsesUsageClampsInconsistentCacheCounts(t *testing.T) {
	var tl usageTally
	tl.in, tl.cacheRead, tl.cacheWrite = 100, 80, 50
	r := tl.response(wire.Response{})
	if r.InputTokens != 0 || r.CacheReadTokens != 80 || r.CacheWriteTokens != 20 {
		t.Fatalf("clamped = %+v", oaGot(r))
	}
}

// A stream cut before any terminal event reports no usage (the Responses API
// only reports it on completed/incomplete/failed): nothing is invented.
func TestResponsesErrorBeforeTerminalReportsNoUsage(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("content-type", "text/event-stream")
		w.Write([]byte(evOutText))
		w.(http.Flusher).Flush()
		select {
		case <-r.Context().Done():
		case <-release:
		}
	}))
	defer srv.Close()
	defer close(release)
	c := NewOpenAI("sk-test")
	c.baseURL = srv.URL
	resp, err := c.Stream(ctx, wire.Request{Model: catalog.ModelTerra}, wire.StreamHandler{Text: func(string) { cancel() }})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v", err)
	}
	if got := oaGot(resp); got != (oaUsage{}) {
		t.Fatalf("usage = %+v, want none (never reported)", got)
	}
}

// A response.failed (server_error) BEFORE any output is retried; its reported
// usage is billed once (carried) and the retry's usage added once.
func TestResponsesRetriedFailedAttemptCarriesReportedUsage(t *testing.T) {
	calls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		w.Header().Set("content-type", "text/event-stream")
		if calls == 1 {
			w.Write([]byte(terminal("response.failed", `{"input_tokens":500,"output_tokens":0,"total_tokens":500,"input_tokens_details":{"cached_tokens":400}}`)))
			return
		}
		w.Write([]byte(evOutText + terminal("response.completed", `{"input_tokens":500,"output_tokens":20,"total_tokens":520,"input_tokens_details":{"cached_tokens":400}}`)))
	}))
	defer srv.Close()
	c := NewOpenAI("sk-test")
	c.baseURL = srv.URL
	resp, err := c.Stream(context.Background(), wire.Request{Model: catalog.ModelTerra}, wire.StreamHandler{})
	if err != nil {
		t.Fatal(err)
	}
	if calls != 2 {
		t.Fatalf("attempts = %d, want 2", calls)
	}
	if got, want := oaGot(resp), (oaUsage{in: 200, out: 20, cr: 800}); got != want {
		t.Fatalf("usage = %+v, want %+v (failed attempt's reported usage + the retry, each once)", got, want)
	}
}
