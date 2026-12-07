package cloudclient

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/memcode-ai/memcode/internal/wire"
)

// Side channels carry the bound model, its payer and the binding claim, so the
// gateway can validate them and never charge credits for a byok_only binding.
func TestWebBindingPayload(t *testing.T) {
	var gotPath string
	var gotBody map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		gotBody = nil
		if err := json.NewDecoder(r.Body).Decode(&gotBody); err != nil {
			t.Fatalf("decode: %v", err)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"text":"ok"}`))
	}))
	defer srv.Close()

	b := wire.ExecutionBinding{ContextID: "ctx1", Model: "gemini-flash", Source: "gateway", Billing: "byok_only", Credential: "key:abcd"}
	c := New(srv.URL, "tok")
	if _, err := c.WebSearchModel(context.Background(), "q", b); err != nil {
		t.Fatalf("WebSearchModel: %v", err)
	}
	claim, _ := gotBody["memcode_binding"].(map[string]any)
	if gotPath != "/v1/websearch" || gotBody["query"] != "q" || gotBody["model"] != "gemini-flash" ||
		gotBody["memcode_billing"] != "byok_only" || claim["context_id"] != "ctx1" || claim["credential"] != "key:abcd" || claim["billing"] != "byok_only" {
		t.Fatalf("search got (%q, %v)", gotPath, gotBody)
	}
	if _, err := c.WebFetchModel(context.Background(), "https://example.com", b); err != nil {
		t.Fatalf("WebFetchModel: %v", err)
	}
	if gotPath != "/v1/webfetch" || gotBody["url"] != "https://example.com" || gotBody["memcode_billing"] != "byok_only" {
		t.Fatalf("fetch got (%q, %v)", gotPath, gotBody)
	}
}
