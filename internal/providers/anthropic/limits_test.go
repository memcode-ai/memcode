package anthropic

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/memcode-ai/memcode/internal/providers/provcore"
	"github.com/memcode-ai/memcode/internal/wire"
)

// A Claude subscription 429 with the unified rate-limit headers classifies as a
// usage window with its reset, and the adapter does NOT retry it (one request).
func TestStreamUsageLimitClassifiedNotRetried(t *testing.T) {
	reset := time.Now().Add(5 * time.Hour).Truncate(time.Second)
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.Header().Set("content-type", "application/json")
		w.Header().Set("anthropic-ratelimit-unified-status", "rejected")
		w.Header().Set("anthropic-ratelimit-unified-representative-claim", "five_hour")
		w.Header().Set("anthropic-ratelimit-unified-reset", fmt.Sprint(reset.Unix()))
		w.Header().Set("retry-after", "18000")
		w.WriteHeader(http.StatusTooManyRequests)
		w.Write([]byte(`{"type":"error","error":{"type":"rate_limit_error","message":"This request would exceed your account's rate limit."}}`))
	}))
	defer srv.Close()
	c := NewAnthropic("test-key")
	c.baseURL = srv.URL
	_, err := c.Stream(context.Background(), wire.Request{Model: "m"}, wire.StreamHandler{})
	if err == nil {
		t.Fatal("want an error")
	}
	if n := hits.Load(); n != 1 {
		t.Fatalf("usage limit retried inside the adapter: %d requests", n)
	}
	l := provcore.Classify(err)
	if l.Class != provcore.ClassUsageLimit || l.Window != "5-hour" || !l.ResetAt.Equal(reset) {
		t.Fatalf("classified %+v", l)
	}
}

// A connection that sends headers and then nothing is abandoned at the
// first-event bound as a StreamStallError — never an indefinite wait — and the
// adapter leaves the retry to the runtime.
func TestStreamSilentConnectionTimesOut(t *testing.T) {
	prevFirst := provcore.StreamFirstEventTimeout
	provcore.StreamFirstEventTimeout = 50 * time.Millisecond
	defer func() { provcore.StreamFirstEventTimeout = prevFirst }()
	var hits atomic.Int32
	release := make(chan struct{})
	defer close(release)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.Header().Set("content-type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		w.(http.Flusher).Flush()
		select {
		case <-release:
		case <-r.Context().Done():
		}
	}))
	defer srv.Close()
	c := NewAnthropic("test-key")
	c.baseURL = srv.URL
	start := time.Now()
	_, err := c.Stream(context.Background(), wire.Request{Model: "m"}, wire.StreamHandler{})
	var stall *provcore.StreamStallError
	if !errors.As(err, &stall) {
		t.Fatalf("err = %v, want StreamStallError", err)
	}
	if time.Since(start) > 5*time.Second {
		t.Fatalf("silent stream held for %s", time.Since(start))
	}
	if n := hits.Load(); n != 1 {
		t.Fatalf("stall retried inside the adapter: %d requests", n)
	}
}
