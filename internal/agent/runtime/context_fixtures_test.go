package runtime

// context_fixtures_test.go — deterministic efficiency fixtures (recorded,
// scripted providers; no network). They MEASURE what the next request carries
// in two situations the audit asks about, and lock the current behavior so a
// change to it is a visible, deliberate diff:
//
//   - unrelated tasks in one session: a finished investigation's tool outputs
//     ride every request of the next, unrelated task until a budget trigger;
//   - suspend then restart: a resumed session re-sends its whole history on
//     its first request.
//
// Run with -v to see the numbers (the efficiency audit cites them).

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/memcode-ai/memcode/internal/agent/permissions"
	"github.com/memcode-ai/memcode/internal/agent/tools"
	"github.com/memcode-ai/memcode/internal/store"
	"github.com/memcode-ai/memcode/internal/wire"
)

// fixtureProv scripts a session turn by turn. Each user task maps to a list of
// responses; it records the message bytes of every main-loop request.
type fixtureProv struct {
	mu      sync.Mutex
	script  map[string][]wire.Response // first-user-text keyword -> responses
	step    map[string]int
	reqs    []fixtureReq
	current string
}

type fixtureReq struct {
	task        string
	msgs        int
	historyB    int // bytes of message content
	toolResultB int
}

func (p *fixtureProv) Complete(_ context.Context, r wire.Request) (wire.Response, error) {
	if r.Purpose != "main_loop" {
		return wire.Response{StopReason: "end_turn", Blocks: []wire.Block{wire.TextBlock("n/a")}}, nil
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	// The task is the latest real user text.
	for i := len(r.Messages) - 1; i >= 0; i-- {
		m := r.Messages[i]
		if m.Role != "user" {
			continue
		}
		found := false
		for _, b := range m.Blocks {
			if b.Type != "text" {
				continue
			}
			for k := range p.script {
				if strings.Contains(b.Text, k) {
					p.current, found = k, true
				}
			}
		}
		if found {
			break
		}
	}
	hc := historyComponents(r.Messages)
	var tot int
	for _, n := range hc {
		tot += n
	}
	p.reqs = append(p.reqs, fixtureReq{p.current, len(r.Messages), tot, hc["history.tool_results"]})
	steps := p.script[p.current]
	i := p.step[p.current]
	p.step[p.current]++
	if i >= len(steps) {
		return wire.Response{StopReason: "end_turn", Blocks: []wire.Block{wire.TextBlock("done")}, InputTokens: 1, OutputTokens: 1}, nil
	}
	resp := steps[i]
	resp.InputTokens, resp.OutputTokens = 1, 1
	return resp, nil
}

func (p *fixtureProv) Stream(ctx context.Context, r wire.Request, _ wire.StreamHandler) (wire.Response, error) {
	return p.Complete(ctx, r)
}

func readCalls(prefix string, files []string) wire.Response {
	var bs []wire.Block
	for i, f := range files {
		bs = append(bs, wire.Block{Type: "tool_use", ID: fmt.Sprintf("%s%d", prefix, i), Name: tools.ReadFile,
			Input: json.RawMessage(fmt.Sprintf(`{"path":%q}`, f))})
	}
	return wire.Response{StopReason: "tool_use", Blocks: bs}
}

func fixtureSession(t *testing.T, prov *fixtureProv, root string, st store.Store) *Session {
	t.Helper()
	s := newSess(st, prov, root, "sonnet", permissions.ModeAuto, io.Discard)
	s.SetPin("sonnet", 200_000)
	s.SetApprover(func(context.Context, ApprovalRequest) ApprovalDecision { return ApprovalDecision{Allow: true} })
	return s
}

func fixtureRepo(t *testing.T) (string, []string) {
	t.Helper()
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	root := t.TempDir()
	var files []string
	for i := 0; i < 6; i++ {
		f := fmt.Sprintf("parser%d.go", i)
		body := "package parser\n\n" + strings.Repeat(fmt.Sprintf("// line of parser file %d with some code in it\n", i), 300)
		if err := os.WriteFile(filepath.Join(root, f), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
		files = append(files, f)
	}
	return root, files
}

// Unrelated tasks: task A reads six ~14 KB files and finishes; task B is a
// one-line question about something else. B's first request still carries all
// of A's tool output — the whole conversation is the context until a budget
// trigger (50% eviction / 80–85% compaction) fires, which a 200K window this
// small session never reaches.
func TestFixtureUnrelatedTasksCarryPriorToolOutput(t *testing.T) {
	ctx := context.Background()
	root, files := fixtureRepo(t)
	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	prov := &fixtureProv{step: map[string]int{}, script: map[string][]wire.Response{
		"investigate the parser": {readCalls("a", files[:3]), readCalls("b", files[3:]),
			{StopReason: "end_turn", Blocks: []wire.Block{wire.TextBlock("The parser is fine.")}}},
		"what does the README say": {{StopReason: "end_turn", Blocks: []wire.Block{wire.TextBlock("It is empty.")}}},
	}}
	s := fixtureSession(t, prov, root, st)
	chat := s.StartChat(ctx)
	s.Submit(ctx, chat, "investigate the parser")
	s.Submit(ctx, chat, "what does the README say")
	s.EndChat(ctx)

	var lastA, firstB *fixtureReq
	for i := range prov.reqs {
		r := &prov.reqs[i]
		if r.task == "investigate the parser" {
			lastA = r
		}
		if r.task == "what does the README say" && firstB == nil {
			firstB = r
		}
	}
	if lastA == nil || firstB == nil {
		t.Fatalf("requests not captured: %+v", prov.reqs)
	}
	t.Logf("task A final request: %d msgs, %d history bytes (%d tool results)", lastA.msgs, lastA.historyB, lastA.toolResultB)
	t.Logf("task B first request: %d msgs, %d history bytes (%d tool results carried from task A)", firstB.msgs, firstB.historyB, firstB.toolResultB)
	if firstB.toolResultB < 6*10_000 {
		t.Fatalf("task B carried %d tool-result bytes; the fixture expects A's ~80 KB to ride along (behavior changed — update the audit)", firstB.toolResultB)
	}
}

// Suspend then restart: the resumed session's first request re-sends the whole
// saved history (messages.json), byte for byte. Nothing is re-derived and
// nothing is dropped; with a provider cache the prefix is a cache hit only if
// the restart lands inside the cache TTL with identical system and tools.
func TestFixtureResumeResendsHistory(t *testing.T) {
	ctx := context.Background()
	root, files := fixtureRepo(t)
	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	script := map[string][]wire.Response{
		"investigate the parser": {readCalls("a", files),
			{StopReason: "end_turn", Blocks: []wire.Block{wire.TextBlock("The parser is fine.")}}},
		"continue": {{StopReason: "end_turn", Blocks: []wire.Block{wire.TextBlock("Continuing.")}}},
	}
	prov := &fixtureProv{step: map[string]int{}, script: script}
	s := fixtureSession(t, prov, root, st)
	chat := s.StartChat(ctx)
	id := s.SessionID()
	s.Submit(ctx, chat, "investigate the parser")
	s.EndChat(ctx)
	before := prov.reqs[len(prov.reqs)-1]

	prov2 := &fixtureProv{step: map[string]int{}, script: script}
	s2 := fixtureSession(t, prov2, root, st)
	s2.SetResume(id)
	chat2 := s2.StartChat(ctx)
	s2.Submit(ctx, chat2, "continue")
	s2.EndChat(ctx)
	if len(prov2.reqs) == 0 {
		t.Fatal("no request after resume")
	}
	after := prov2.reqs[0]
	t.Logf("last request before suspend: %d msgs, %d bytes; first after restart: %d msgs, %d bytes (%d tool results)",
		before.msgs, before.historyB, after.msgs, after.historyB, after.toolResultB)
	if after.toolResultB < before.toolResultB {
		t.Fatalf("resume dropped history: %d tool-result bytes before, %d after", before.toolResultB, after.toolResultB)
	}
}
