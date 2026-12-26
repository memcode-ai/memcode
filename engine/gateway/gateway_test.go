package gateway

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/memcode-ai/memcode/engine"
	"github.com/memcode-ai/memcode/engine/wire"
)

// An agent hosted on this model sends its own token and chosen model, and runs
// a tool the model asks for.
func TestAgentThroughTheGateway(t *testing.T) {
	calls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Model   string `json:"model"`
			Billing string `json:"memcode_billing"`
			Binding struct {
				Model, Source, Billing, Credential string
			} `json:"memcode_binding"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		if r.URL.Path != "/v1/chat/completions" || r.Header.Get("Authorization") != "Bearer run-key" || body.Model != "chosen" {
			t.Errorf("path=%s auth=%q model=%q", r.URL.Path, r.Header.Get("Authorization"), body.Model)
		}
		// The gateway refuses a turn not bound to this model, key and payer.
		sum := sha256.Sum256([]byte("run-key"))
		b := body.Binding
		if body.Billing != "byok_only" || b.Billing != "byok_only" || b.Model != "chosen" || b.Source != "gateway" || b.Credential != "key:"+hex.EncodeToString(sum[:8]) {
			t.Errorf("billing=%q binding=%+v", body.Billing, b)
		}
		calls++
		msg := `{"role":"assistant","content":"all done"}`
		finish := "stop"
		if calls == 1 {
			msg = `{"role":"assistant","tool_calls":[{"id":"c1","type":"function","function":{"name":"now","arguments":"{}"}}]}`
			finish = "tool_calls"
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"choices":[{"message":` + msg + `,"finish_reason":"` + finish + `"}]}`))
	}))
	defer srv.Close()

	ran := false
	a := &engine.Agent{
		Model:   struct{ engine.Model }{New(srv.URL, "run-key", OwnKey)}, // non-streaming
		Request: wire.Request{Model: "chosen"},
		Tools: []engine.Tool{{Def: wire.ToolDef{Name: "now", InputSchema: map[string]any{"type": "object"}}, ReadOnly: true,
			Run: func(context.Context, json.RawMessage) (string, error) { ran = true; return "noon", nil }}},
	}
	res, err := a.Run(context.Background(), []wire.Message{{Role: "user", Blocks: []wire.Block{wire.TextBlock("time?")}}})
	if err != nil || !res.Completed || !ran || res.Text != "all done" {
		t.Fatalf("res=%+v err=%v ran=%v", res, err, ran)
	}
}
