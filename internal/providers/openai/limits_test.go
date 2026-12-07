package openai

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/memcode-ai/memcode/internal/providers/provcore"
	"github.com/memcode-ai/memcode/internal/wire"
)

// Codex subscription exhaustion: HTTP 429 usage_limit_reached with resets_at.
// The SDK error survives wrapping (%w), the reset is read from the body, and
// the adapter makes exactly one request.
func TestStreamCodexUsageLimitHTTP(t *testing.T) {
	reset := time.Now().Add(3 * time.Hour).Truncate(time.Second)
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.Header().Set("content-type", "application/json")
		w.Header().Set("x-codex-primary-used-percent", "100")
		w.Header().Set("x-codex-primary-window-minutes", "300")
		w.WriteHeader(http.StatusTooManyRequests)
		fmt.Fprintf(w, `{"error":{"type":"usage_limit_reached","message":"The usage limit has been reached","plan_type":"plus","resets_at":%d,"limit_window_minutes":300}}`, reset.Unix())
	}))
	defer srv.Close()
	o := NewOpenAI("sk-test")
	o.baseURL = srv.URL
	_, err := o.Stream(context.Background(), wire.Request{Model: "gpt-5.5"}, wire.StreamHandler{})
	if err == nil {
		t.Fatal("want an error")
	}
	if n := hits.Load(); n != 1 {
		t.Fatalf("usage limit retried inside the adapter: %d requests", n)
	}
	l := provcore.Classify(err)
	if l.Class != provcore.ClassUsageLimit || !l.ResetAt.Equal(reset) || l.Window != "5-hour" {
		t.Fatalf("classified %+v (err %v)", l, err)
	}
}

// The same limit delivered mid-stream as an SSE error event keeps its code and
// reset metadata.
func TestStreamCodexUsageLimitSSE(t *testing.T) {
	reset := time.Now().Add(90 * time.Minute).Truncate(time.Second)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("content-type", "text/event-stream")
		fmt.Fprintf(w, "event: response.created\ndata: {\"type\":\"response.created\",\"response\":{\"id\":\"r1\"}}\n\n")
		fmt.Fprintf(w, "event: error\ndata: {\"type\":\"error\",\"code\":\"usage_limit_reached\",\"message\":\"The usage limit has been reached\",\"resets_at\":%d}\n\n", reset.Unix())
	}))
	defer srv.Close()
	o := NewOpenAI("sk-test")
	o.baseURL = srv.URL
	_, err := o.Stream(context.Background(), wire.Request{Model: "gpt-5.5"}, wire.StreamHandler{})
	l := provcore.Classify(err)
	if l.Class != provcore.ClassUsageLimit || !l.ResetAt.Equal(reset) {
		t.Fatalf("classified %+v (err %v)", l, err)
	}
}
