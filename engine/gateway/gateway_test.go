package gateway

import (
	"context"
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
			Model string `json:"model"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		if r.URL.Path != "/v1/chat/completions" || r.Header.Get("Authorization") != "Bearer run-key" || body.Model != "chosen" {
			t.Errorf("path=%s auth=%q model=%q", r.URL.Path, r.Header.Get("Authorization"), body.Model)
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
		Model:   struct{ engine.Model }{New(srv.URL, "run-key")}, // non-streaming
		Request: wire.Request{Model: "chosen"},
		Tools: []engine.Tool{{Def: wire.ToolDef{Name: "now", InputSchema: map[string]any{"type": "object"}}, ReadOnly: true,
			Run: func(context.Context, json.RawMessage) (string, error) { ran = true; return "noon", nil }}},
	}
	res, err := a.Run(context.Background(), []wire.Message{{Role: "user", Blocks: []wire.Block{wire.TextBlock("time?")}}})
	if err != nil || !res.Completed || !ran || res.Text != "all done" {
		t.Fatalf("res=%+v err=%v ran=%v", res, err, ran)
	}
}
