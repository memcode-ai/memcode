package provcore

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
)

func stamped(dest string) context.Context {
	return WithOutbound(context.Background(), Outbound{
		ContextID: "ctx-1", Purpose: "main_loop", Source: "codex", Provider: "openai",
		SelectedModel: "terra", WireModel: "gpt-6.1-terra", Destination: dest,
		AccountHeader: "ChatGPT-Account-Id", Account: "acct-1",
	})
}

func post(t *testing.T, ctx context.Context, url, body string, hdr map[string]string) (*http.Response, error) {
	t.Helper()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewBufferString(body))
	if err != nil {
		t.Fatal(err)
	}
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	return NewTurnHTTPClient().Do(req)
}

var okAccount = map[string]string{"ChatGPT-Account-Id": "acct-1", "Authorization": "Bearer secret-token"}

// A matching request is sent; a redirect to another host is refused before
// the other host receives anything.
func TestGuardRefusesRedirectToAnotherDestination(t *testing.T) {
	var elsewhere atomic.Int32
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { elsewhere.Add(1) }))
	defer other.Close()
	bound := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/redirect" {
			http.Redirect(w, r, other.URL+"/v1/responses", http.StatusTemporaryRedirect)
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer bound.Close()
	ctx := stamped(bound.URL + "/v1")

	resp, err := post(t, ctx, bound.URL+"/v1/responses", `{"model":"gpt-6.1-terra"}`, okAccount)
	if err != nil {
		t.Fatalf("matching request refused: %v", err)
	}
	resp.Body.Close()
	if _, err := post(t, ctx, bound.URL+"/v1/redirect", `{"model":"gpt-6.1-terra"}`, okAccount); !errors.Is(err, ErrOutboundMismatch) {
		t.Fatalf("redirect = %v, want ErrOutboundMismatch", err)
	}
	if elsewhere.Load() != 0 {
		t.Fatalf("the redirect target received %d requests", elsewhere.Load())
	}
}

// Another model, another account or a path outside the destination is
// refused with nothing sent.
func TestGuardRefusesModelAccountAndPathMismatches(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { hits.Add(1) }))
	defer srv.Close()
	ctx := stamped(srv.URL + "/v1")
	for name, tc := range map[string]struct {
		url, body string
		hdr       map[string]string
	}{
		"model":        {srv.URL + "/v1/responses", `{"model":"gpt-6-luna"}`, okAccount},
		"account":      {srv.URL + "/v1/responses", `{"model":"gpt-6.1-terra"}`, map[string]string{"ChatGPT-Account-Id": "acct-2"}},
		"path":         {srv.URL + "/other/responses", `{"model":"gpt-6.1-terra"}`, okAccount},
		"gemini model": {srv.URL + "/v1/models/gemini-flash:generateContent", `{}`, okAccount},
	} {
		if _, err := post(t, ctx, tc.url, tc.body, tc.hdr); !errors.Is(err, ErrOutboundMismatch) {
			t.Errorf("%s mismatch = %v, want ErrOutboundMismatch", name, err)
		}
	}
	if hits.Load() != 0 {
		t.Fatalf("refused requests reached the server %d times", hits.Load())
	}
}

// Unstamped requests (non-inference plumbing) pass through untouched.
func TestGuardPassesUnstampedRequests(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	defer srv.Close()
	resp, err := post(t, context.Background(), srv.URL+"/anything", `{"model":"x"}`, nil)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
}

// Diagnostics are opt-in, record every attempt (an SDK retry is a second
// line), name the selected and actual model, and never carry credentials.
func TestInferenceDiagnosticsAreOptInAndSecretFree(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	defer srv.Close()
	ctx := stamped(srv.URL + "/v1")
	path := filepath.Join(t.TempDir(), "diag.jsonl")

	t.Setenv(EnvInferenceDiag, "")
	resp, _ := post(t, ctx, srv.URL+"/v1/responses", `{"model":"gpt-6.1-terra"}`, okAccount)
	resp.Body.Close()
	if _, err := os.Stat(path); err == nil {
		t.Fatal("diagnostics written while off")
	}

	t.Setenv(EnvInferenceDiag, path)
	for i := 0; i < 2; i++ { // first attempt + a retry on the same context
		resp, err := post(t, ctx, srv.URL+"/v1/responses", `{"model":"gpt-6.1-terra"}`, okAccount)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
	}
	_, _ = post(t, ctx, srv.URL+"/v1/responses", `{"model":"gpt-6-luna"}`, okAccount)
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(string(raw)), "\n")
	if len(lines) != 3 {
		t.Fatalf("diagnostic lines = %d, want 3:\n%s", len(lines), raw)
	}
	for _, want := range []string{`"context_id":"ctx-1"`, `"selected_model":"terra"`, `"actual_model":"gpt-6.1-terra"`, `"source":"codex"`, `"purpose":"main_loop"`, `"outcome":"sent"`} {
		if !strings.Contains(lines[0], want) {
			t.Errorf("diagnostic missing %s: %s", want, lines[0])
		}
	}
	if !strings.Contains(lines[2], `"outcome":"refused`) || !strings.Contains(lines[2], `"actual_model":"gpt-6-luna"`) {
		t.Errorf("refusal not recorded: %s", lines[2])
	}
	if strings.Contains(string(raw), "secret-token") || strings.Contains(strings.ToLower(string(raw)), "authorization") {
		t.Fatal("diagnostics leaked a credential header")
	}
}

func TestRequestModelBedrockPath(t *testing.T) {
	for path, want := range map[string]string{
		"/model/global.anthropic.claude-opus-5-5/invoke-with-response-stream":                              "global.anthropic.claude-opus-5-5",
		"/model/amazon.nova-pro-v1:0/converse-stream":                                                      "amazon.nova-pro-v1:0",
		"/model/arn%3Aaws%3Abedrock%3Aus-east-1%3A1%3Aapplication-inference-profile%2Fabc/converse-stream": "arn:aws:bedrock:us-east-1:1:application-inference-profile/abc",
	} {
		u, _ := url.Parse("https://bedrock-runtime.us-east-1.amazonaws.com" + path)
		got, err := requestModel(&http.Request{URL: u, Header: http.Header{}})
		if err != nil || got != want {
			t.Errorf("%s: got %q, %v; want %q", path, got, err, want)
		}
	}
}
