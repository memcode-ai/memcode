package runtime

// context_sizes_test.go — measures what a request is made of. It runs the real
// prompt composer (doctrine), the real tool registry, and each provider's real
// request encoder (captured off an httptest server, so nothing is mocked), and
// reports bytes and estimated tokens per component: stable doctrine, layout,
// volatile suffix, tool schemas, and history split by block kind. It also
// records WHERE each provider places the volatile suffix relative to the
// conversation history — the cache-placement question: a volatile block that
// precedes the history invalidates the cached history whenever it changes.
//
// Budgets below are regression ceilings, set from measured values with
// headroom; raise one only with a reason. Set MEMCODE_CONTEXT_SIZES_OUT=<file>
// to write the measurements as JSON (the efficiency audit reads them).

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"testing"

	"github.com/memcode-ai/memcode/internal/agent/compaction"
	"github.com/memcode-ai/memcode/internal/agent/permissions"
	"github.com/memcode-ai/memcode/internal/providers/anthropic"
	"github.com/memcode-ai/memcode/internal/providers/compat"
	"github.com/memcode-ai/memcode/internal/providers/gemini"
	"github.com/memcode-ai/memcode/internal/providers/openai"
	"github.com/memcode-ai/memcode/internal/skills"
	"github.com/memcode-ai/memcode/internal/wire"
)

// sizeRow is one measured component.
type sizeRow struct {
	Mode      string `json:"mode"`
	Component string `json:"component"`
	Bytes     int    `json:"bytes"`
	Tokens    int    `json:"est_tokens"`
}

// placementRow records one provider's encoding of the same request.
type placementRow struct {
	Provider              string `json:"provider"`
	BodyBytes             int    `json:"body_bytes"`
	VolatileBeforeHistory bool   `json:"volatile_before_history"`
	VolatileInSystem      bool   `json:"volatile_in_system_instruction"`
}

// Markers planted in the fixture so placement can be read off the encoded body.
const (
	volatileMarker   = "VOLATILE_MARKER_7f3a"
	firstUserMarker  = "FIRST_USER_MARKER_7f3a"
	historyToolBytes = 4096 // one tool result of a typical file read
)

// historyFixture is a mid-session conversation: a user ask, then rounds of
// thinking + text + tool call / tool result, then a fresh user message.
func historyFixture(rounds int) []wire.Message {
	msgs := []wire.Message{{Role: "user", Blocks: []wire.Block{wire.TextBlock(firstUserMarker + " fix the selector so the model list loads")}}}
	for i := 0; i < rounds; i++ {
		id := fmt.Sprintf("tu_%d", i)
		msgs = append(msgs,
			wire.Message{Role: "assistant", Blocks: []wire.Block{
				{Type: "thinking", Thinking: strings.Repeat("considering the next file to read. ", 12), Signature: "sig"},
				wire.TextBlock("Reading the selector code next."),
				{Type: "tool_use", ID: id, Name: "read_file", Input: json.RawMessage(fmt.Sprintf(`{"path":"internal/vxui/file%d.go"}`, i))},
			}},
			wire.Message{Role: "user", Blocks: []wire.Block{
				{Type: "tool_result", ToolUseID: id, Content: strings.Repeat("x", historyToolBytes)},
			}},
		)
	}
	msgs = append(msgs, wire.Message{Role: "user", Blocks: []wire.Block{wire.TextBlock("now run the tests")}})
	return msgs
}

// captureBody runs one Stream call against srv and returns the request body.
type bodyCapture struct {
	mu   sync.Mutex
	body []byte
}

func (c *bodyCapture) server(t *testing.T) *httptest.Server {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		c.mu.Lock()
		if len(b) > len(c.body) {
			c.body = b
		}
		c.mu.Unlock()
		// 400 is terminal for every adapter: one attempt, no retries.
		w.Header().Set("content-type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"error":{"type":"invalid_request_error","message":"measurement only","code":400,"status":"INVALID_ARGUMENT"}}`))
	}))
	t.Cleanup(srv.Close)
	return srv
}

type streamer interface {
	Stream(ctx context.Context, r wire.Request, h wire.StreamHandler) (wire.Response, error)
}

// encodeAll sends req through each provider's real encoder and reads off the
// body size and where the volatile suffix landed.
func encodeAll(t *testing.T, req wire.Request) []placementRow {
	t.Helper()
	type prov struct {
		name string
		mk   func(base string) streamer
	}
	provs := []prov{
		{"anthropic", func(b string) streamer { a := anthropic.NewAnthropic("sk-ant-api-test"); a.SetBaseURL(b); return a }},
		{"openai", func(b string) streamer { o := openai.NewOpenAI("sk-test"); o.SetBaseURL(b); return o }},
		{"gemini", func(b string) streamer { g := gemini.NewGemini("test-key"); g.SetBaseURL(b); return g }},
		{"compat", func(b string) streamer { return compat.New(compat.Config{BaseURL: b, Token: "t", Model: "m"}) }},
	}
	var rows []placementRow
	for _, p := range provs {
		cap := &bodyCapture{}
		srv := cap.server(t)
		r := req
		r.Model = "measure-model"
		r.Pin = "measure-model"
		_, _ = p.mk(srv.URL).Stream(context.Background(), r, wire.StreamHandler{})
		body := string(cap.body)
		if body == "" {
			t.Errorf("%s: no request captured", p.name)
			continue
		}
		vi := strings.Index(body, volatileMarker)
		hi := strings.Index(body, firstUserMarker)
		row := placementRow{Provider: p.name, BodyBytes: len(body)}
		var m map[string]json.RawMessage
		if json.Unmarshal(cap.body, &m) == nil {
			key := map[string]string{"anthropic": "system", "gemini": "systemInstruction", "openai": "instructions"}[p.name]
			row.VolatileInSystem = key != "" && strings.Contains(string(m[key]), volatileMarker)
		}
		// In the model's (and the cache's) prefix order a system field always
		// precedes the conversation, whatever the JSON field order; otherwise
		// the position inside the message array decides.
		row.VolatileBeforeHistory = row.VolatileInSystem || (vi >= 0 && hi >= 0 && vi < hi)
		rows = append(rows, row)
	}
	return rows
}

func TestContextSizes(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	root := t.TempDir()
	for _, d := range []string{"cmd", "internal", "docs"} {
		_ = os.MkdirAll(filepath.Join(root, d), 0o755)
	}
	_ = os.WriteFile(filepath.Join(root, "go.mod"), []byte("module x\n"), 0o644)

	var rows []sizeRow
	add := func(mode, comp string, n int) {
		rows = append(rows, sizeRow{mode, comp, n, compaction.EstimateTextTokens(strings.Repeat("x", n))})
	}
	overview := strings.Repeat("overview line about a subsystem\n", 40)

	type modeCase struct {
		name     string
		readOnly bool
		spec     func(s *Session) promptSpec
	}
	modes := []modeCase{
		{"chat", false, func(s *Session) promptSpec {
			// The chat turn's volatile extras, as StartChat/runTurn add them; the
			// instruction and memory files are representative fixtures.
			sp := s.chatSpec(overview)
			extras := []struct{ name, text string }{
				{"session.capabilities_index", s.capabilitiesIndex()},
				{"session.skills_pointer", skillsPointer(skills.RootsIn(s.root, nil))},
				{"session.knowledge_pointer", knowledgePointer(s.root)},
				{"session.memcode_md(fixture)", strings.Repeat("- prefer table-driven tests in this repo\n", 100)},
				{"session.memory(fixture)", strings.Repeat("- the gateway lives in another repo\n", 50)},
			}
			for _, e := range extras {
				add("chat", e.name, len(e.text))
				sp = sp.withSession(e.text)
			}
			return sp
		}},
		{"plan", false, func(s *Session) promptSpec { return s.planSpec(overview) }},
		{"exec", false, func(s *Session) promptSpec { return s.execSpec(`{"pack":"` + overview + `"}`) }},
		{"apply", false, func(s *Session) promptSpec { return s.applySpec("# Plan\n1. do the thing\n") }},
		{"scout", true, func(s *Session) promptSpec {
			return promptSpec{mode: "scout", facts: s.baseFacts()}.withFact("scope", "internal")
		}},
	}
	history := historyFixture(8)
	var placements []placementRow
	for _, mc := range modes {
		s := newSess(nil, &recordingProv{}, root, "opus", permissions.ModeAuto, io.Discard)
		s.readOnly = mc.readOnly
		spec := mc.spec(s)
		stable, volatile, err := spec.render()
		if err != nil {
			t.Fatalf("%s: render: %v", mc.name, err)
		}
		layout := spec.facts["layout"]
		add(mc.name, "doctrine.stable", len(stable)-len(layout))
		add(mc.name, "doctrine.layout", len(layout))
		add(mc.name, "doctrine.session", len(spec.session))
		add(mc.name, "doctrine.volatile", len(volatile))
		defs := s.toolDefs()
		if mc.name == "plan" {
			enterPlanForTest(s, "plan the change")
			defs = s.toolDefsFor(context.Background())
		}
		tb, _ := json.Marshal(defs)
		add(mc.name, "tools.schemas", len(tb))
		add(mc.name, "tools.count", len(defs))

		if mc.name == "chat" {
			hc := historyComponents(history)
			keys := make([]string, 0, len(hc))
			for k := range hc {
				keys = append(keys, k)
			}
			sort.Strings(keys)
			for _, k := range keys {
				add("chat", k, hc[k])
			}
			summary := "[conversation summary]\n" + strings.Repeat("- decided X because Y\n", 60)
			add("chat", "compaction.summary_example", len(summary))

			req := wire.Request{System: stable, SystemSession: spec.session, SystemVolatile: volatile + "\n" + volatileMarker,
				Tools: defs, Messages: history, MaxTokens: 4096}
			placements = encodeAll(t, req)
		}
	}

	// Report.
	var b strings.Builder
	fmt.Fprintf(&b, "\n%-6s %-28s %9s %9s\n", "mode", "component", "bytes", "~tokens")
	for _, r := range rows {
		fmt.Fprintf(&b, "%-6s %-28s %9d %9d\n", r.Mode, r.Component, r.Bytes, r.Tokens)
	}
	fmt.Fprintf(&b, "\n%-10s %10s %24s %18s\n", "provider", "body", "volatile_before_history", "volatile_in_system")
	for _, p := range placements {
		fmt.Fprintf(&b, "%-10s %10d %24v %18v\n", p.Provider, p.BodyBytes, p.VolatileBeforeHistory, p.VolatileInSystem)
	}
	t.Log(b.String())
	if out := os.Getenv("MEMCODE_CONTEXT_SIZES_OUT"); out != "" {
		j, _ := json.MarshalIndent(map[string]any{"components": rows, "placement": placements}, "", "  ")
		if err := os.WriteFile(out, j, 0o644); err != nil {
			t.Fatal(err)
		}
	}

	// Budgets (bytes): regression ceilings over measured values.
	budgets := map[string]int{
		"doctrine.stable":   contextBudgetStable,
		"doctrine.volatile": contextBudgetVolatile,
		"doctrine.session":  contextBudgetSession,
		"tools.schemas":     contextBudgetTools,
	}
	for _, r := range rows {
		if max, ok := budgets[r.Component]; ok && r.Bytes > max {
			t.Errorf("%s %s = %d bytes, over its %d-byte budget", r.Mode, r.Component, r.Bytes, max)
		}
	}
	// Cache placement: the native Anthropic and OpenAI adapters keep the volatile
	// suffix after the history, so a volatile change never re-bills the cached
	// conversation. (Gemini and compat still place it first — see
	// docs/EFFICIENCY_AUDIT.md for why they are not moved yet.)
	for _, p := range placements {
		if (p.Provider == "anthropic" || p.Provider == "openai") && p.VolatileBeforeHistory {
			t.Errorf("%s places the volatile suffix before the history", p.Provider)
		}
	}
	// Encoding overhead: a provider body should not balloon past the neutral
	// content it carries.
	var neutral int
	for _, r := range rows {
		if r.Mode == "chat" && (strings.HasPrefix(r.Component, "doctrine.") || strings.HasPrefix(r.Component, "history.") || r.Component == "tools.schemas") {
			neutral += r.Bytes
		}
	}
	for _, p := range placements {
		if float64(p.BodyBytes) > float64(neutral)*contextBudgetEncodeRatio {
			t.Errorf("%s body %d bytes > %.1fx the %d neutral bytes it carries", p.Provider, p.BodyBytes, contextBudgetEncodeRatio, neutral)
		}
	}
}

// Byte budgets for TestContextSizes (see the file comment). Measured
// 2026-12-07/08: chat stable doctrine 20.6 KB; session context 6.9 KB (with the
// 4 KB MEMCODE.md + 1.8 KB memory fixtures); per-turn volatile ~0.1 KB; tool
// schemas 26.7 KB (31 tools); provider bodies ≤1.03x the neutral content.
const (
	contextBudgetStable      = 24 << 10
	contextBudgetVolatile    = 2 << 10  // per-turn only: date, room, voice, nudges
	contextBudgetSession     = 12 << 10 // instruction files, memory, pointers
	contextBudgetTools       = 32 << 10
	contextBudgetEncodeRatio = 1.25
)
