package cloudclient

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestWebModelPayload(t *testing.T) {
	var gotPath string
	var gotBody map[string]string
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

	c := New(srv.URL, "tok")
	if _, err := c.WebSearchModel(context.Background(), "q", "gemini-4-hydrogen"); err != nil {
		t.Fatalf("WebSearchModel: %v", err)
	}
	if gotPath != "/v1/websearch" || gotBody["query"] != "q" || gotBody["model"] != "gemini-4-hydrogen" {
		t.Fatalf("search got (%q, %v)", gotPath, gotBody)
	}

	if _, err := c.WebFetchModel(context.Background(), "https://example.com", "gemini-flash"); err != nil {
		t.Fatalf("WebFetchModel: %v", err)
	}
	if gotPath != "/v1/webfetch" || gotBody["url"] != "https://example.com" || gotBody["model"] != "gemini-flash" {
		t.Fatalf("fetch got (%q, %v)", gotPath, gotBody)
	}

	if _, err := c.WebSearch(context.Background(), "q"); err != nil {
		t.Fatalf("WebSearch: %v", err)
	}
	if _, has := gotBody["model"]; has {
		t.Fatalf("unpinned WebSearch should omit model, got %v", gotBody)
	}
}
