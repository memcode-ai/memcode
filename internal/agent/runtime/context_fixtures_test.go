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

	"github.com/memcode-ai/memcode/internal/agent/compaction"
	"github.com/memcode-ai/memcode/internal/agent/permissions"
	"github.com/memcode-ai/memcode/internal/agent/tools"
	"github.com/memcode-ai/memcode/internal/store"
	"github.com/memcode-ai/memcode/internal/todos"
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
	if st == nil {
		var err error
		if st, err = store.Open(context.Background(), filepath.Join(t.TempDir(), "state.db")); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { st.Close() })
	}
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

// Unrelated tasks: task A reads six ~14 KB files and finishes; task B is an
// independent question about something else. Task-boundary eviction moves A's
// tool outputs out of context before B's first request (no model call), keeps
// every tool_use/tool_result pair, and archives the full original transcript.
// Before it existed, B's first request carried all ~166 KB of A's output.
func TestFixtureUnrelatedTasksCarryPriorToolOutput(t *testing.T) {
	ctx := context.Background()
	root, files := fixtureRepo(t)
	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	const taskB = "write a short summary of what the README describes for new contributors"
	prov := &fixtureProv{step: map[string]int{}, script: map[string][]wire.Response{
		"investigate the parser": {readCalls("a", files[:3]), readCalls("b", files[3:]),
			{StopReason: "end_turn", Blocks: []wire.Block{wire.TextBlock("The parser is fine.")}}},
		taskB: {{StopReason: "end_turn", Blocks: []wire.Block{wire.TextBlock("It is empty.")}}},
	}}
	s := fixtureSession(t, prov, root, st)
	chat := s.StartChat(ctx)
	s.Submit(ctx, chat, "investigate the parser")
	s.Submit(ctx, chat, taskB)
	id := s.SessionID()
	s.EndChat(ctx)

	var lastA, firstB *fixtureReq
	for i := range prov.reqs {
		r := &prov.reqs[i]
		if r.task == "investigate the parser" {
			lastA = r
		}
		if r.task == taskB && firstB == nil {
			firstB = r
		}
	}
	if lastA == nil || firstB == nil {
		t.Fatalf("requests not captured: %+v", prov.reqs)
	}
	t.Logf("task A final request: %d msgs, %d history bytes (%d tool results)", lastA.msgs, lastA.historyB, lastA.toolResultB)
	t.Logf("task B first request: %d msgs, %d history bytes (%d tool-result bytes after the boundary)", firstB.msgs, firstB.historyB, firstB.toolResultB)
	if firstB.toolResultB > 5_000 {
		t.Fatalf("task B carried %d tool-result bytes of the finished task A", firstB.toolResultB)
	}
	if firstB.msgs != lastA.msgs+2 {
		t.Fatalf("history shape changed: A %d msgs, B %d (only pointers may change)", lastA.msgs, firstB.msgs)
	}
	assertBoundaryRecoverable(t, root, id, 6)
}

// assertBoundaryRecoverable checks a session after a task-boundary eviction:
// pairs intact, the archive holds every original output, the saved transcript
// carries pointers, and the boundary note names the archive.
func assertBoundaryRecoverable(t *testing.T, root, id string, wantArchived int) {
	t.Helper()
	msgs, err := loadTranscript(root, id)
	if err != nil {
		t.Fatal(err)
	}
	if err := compaction.ValidateHistory(msgs); err != nil {
		t.Fatalf("tool_use/tool_result association broken: %v", err)
	}
	var archive string
	for _, m := range msgs {
		for _, b := range m.Blocks {
			if b.Type == "text" && strings.Contains(b.Text, "Full earlier transcript: ") {
				archive = strings.TrimSuffix(strings.SplitN(b.Text, "Full earlier transcript: ", 2)[1], "]")
			}
			if b.Type == "tool_result" && !strings.HasPrefix(b.Content, "[offloaded") {
				t.Fatalf("a pre-boundary tool output is still inline: %.80q", b.Content)
			}
		}
	}
	if archive == "" {
		t.Fatal("no boundary note naming the archive")
	}
	raw, err := os.ReadFile(archive)
	if err != nil {
		t.Fatalf("archive unreadable: %v", err)
	}
	var arc struct {
		Messages []wire.Message `json:"messages"`
	}
	if err := json.Unmarshal(raw, &arc); err != nil {
		t.Fatal(err)
	}
	full := 0
	for _, m := range arc.Messages {
		for _, b := range m.Blocks {
			if b.Type == "tool_result" && strings.Contains(b.Content, "line of parser file") {
				full++
			}
		}
	}
	if full != wantArchived {
		t.Fatalf("archive holds %d original outputs, want %d", full, wantArchived)
	}
}

// Continuations, corrections and refinements never trigger the boundary, and
// neither does an unfinished task: the earlier output stays inline.
func TestFixtureTaskBoundaryKeepsContinuations(t *testing.T) {
	for _, tc := range []struct {
		name, next string
		openTodo   bool
	}{
		{"refinement", "also check the error handling in parser3.go", false},
		{"correction", "no, use a table-driven test for the tokenizer instead", false},
		{"names a file A read", "summarize how parser2.go handles whitespace for the docs", false},
		{"short go-ahead", "go ahead", false},
		{"open checklist", "write a short summary of what the README describes for new contributors", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			root, files := fixtureRepo(t)
			prov := &fixtureProv{step: map[string]int{}, script: map[string][]wire.Response{
				"investigate the parser": {readCalls("a", files),
					{StopReason: "end_turn", Blocks: []wire.Block{wire.TextBlock("The parser is fine.")}}},
				tc.next: {{StopReason: "end_turn", Blocks: []wire.Block{wire.TextBlock("ok")}}},
			}}
			s := fixtureSession(t, prov, root, nil)
			chat := s.StartChat(ctx)
			s.Submit(ctx, chat, "investigate the parser")
			if tc.openTodo {
				s.todosMu.Lock()
				s.todos = todos.List{{Title: "fix the tokenizer", Status: todos.StatusPending}}
				s.todosMu.Unlock()
			}
			s.Submit(ctx, chat, tc.next)
			s.EndChat(ctx)
			last := prov.reqs[len(prov.reqs)-1]
			if last.toolResultB < 60_000 {
				t.Fatalf("%s: earlier output evicted (%d bytes left)", tc.name, last.toolResultB)
			}
		})
	}
}

// After a boundary eviction the saved session restarts with the pointers, not
// the payloads, and the evicted outputs stay recoverable from disk. A new
// independent task in the restarted process gets the boundary too.
func TestFixtureTaskBoundarySurvivesRestart(t *testing.T) {
	ctx := context.Background()
	root, files := fixtureRepo(t)
	const taskB = "write a short summary of what the README describes for new contributors"
	const taskC = "list three ideas for improving the release checklist process overall"
	script := map[string][]wire.Response{
		"investigate the parser": {readCalls("a", files),
			{StopReason: "end_turn", Blocks: []wire.Block{wire.TextBlock("The parser is fine.")}}},
		taskB: {{StopReason: "end_turn", Blocks: []wire.Block{wire.TextBlock("It is empty.")}}},
		taskC: {readCalls("c", files[:2]), {StopReason: "end_turn", Blocks: []wire.Block{wire.TextBlock("Three ideas.")}}},
	}
	s := fixtureSession(t, &fixtureProv{step: map[string]int{}, script: script}, root, nil)
	chat := s.StartChat(ctx)
	id := s.SessionID()
	s.Submit(ctx, chat, "investigate the parser")
	s.Submit(ctx, chat, taskB)
	s.EndChat(ctx)
	assertBoundaryRecoverable(t, root, id, 6)

	prov2 := &fixtureProv{step: map[string]int{}, script: script}
	s2 := fixtureSession(t, prov2, root, nil)
	s2.SetResume(id)
	chat2 := s2.StartChat(ctx)
	if got := prov2; len(got.reqs) != 0 {
		t.Fatal("unexpected request before the first turn")
	}
	s2.Submit(ctx, chat2, taskC)
	s2.EndChat(ctx)
	if first := prov2.reqs[0]; first.toolResultB > 5_000 {
		t.Fatalf("restarted session re-inflated evicted output: %d bytes", first.toolResultB)
	}
}

// A usage-limit suspension (pending or active) or an analytical phase means the
// task is not over: no boundary, whatever the message says.
func TestTaskBoundaryNeverDuringSuspensionOrPlan(t *testing.T) {
	hist := []wire.Message{
		{Role: "user", Blocks: []wire.Block{wire.TextBlock("investigate")}},
		{Role: "assistant", Blocks: []wire.Block{wire.TextBlock("done")}},
	}
	for name, st := range map[string]boundaryState{
		"suspended":    {suspended: true},
		"analytical":   {analytical: true},
		"failed":       {prevFailed: true},
		"running jobs": {runningJobs: 1},
		"open todos":   {openTodos: 2},
	} {
		if previousTaskComplete(st, hist) {
			t.Errorf("%s: treated as complete", name)
		}
	}
	if !previousTaskComplete(boundaryState{}, hist) {
		t.Error("a finished, idle task must count as complete")
	}
	open := append(hist[:1:1], wire.Message{Role: "assistant", Blocks: []wire.Block{{Type: "tool_use", ID: "x", Name: "bash"}}})
	if previousTaskComplete(boundaryState{}, open) {
		t.Error("an open tool call is not a finished task")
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
