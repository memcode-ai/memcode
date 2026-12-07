package runtime

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/memcode-ai/memcode/internal/agent/input"
	"github.com/memcode-ai/memcode/internal/agent/permissions"
	"github.com/memcode-ai/memcode/internal/agent/plan"
	"github.com/memcode-ai/memcode/internal/agent/tools"
	"github.com/memcode-ai/memcode/internal/llm"
	"github.com/memcode-ai/memcode/internal/sandbox"
	"github.com/memcode-ai/memcode/internal/store"
	"github.com/memcode-ai/memcode/internal/wire"
)

func TestResearchScratchpadContainment(t *testing.T) {
	root := t.TempDir()
	s := &Session{root: root, sessionID: "test-research-sp", out: io.Discard}
	sp, err := s.ScratchpadDir()
	if err != nil {
		t.Fatalf("ScratchpadDir: %v", err)
	}
	if _, err := os.Stat(sp); err != nil {
		t.Fatalf("scratchpad dir not created: %v", err)
	}

	// Relative path inside scratchpad succeeds.
	p, err := resolveScratchpadPath(sp, "exp/test.txt")
	if err != nil || !strings.HasPrefix(p, sp) {
		t.Fatalf("resolveScratchpadPath relative failed: p=%q err=%v", p, err)
	}

	// Escape via .. fails.
	if _, err := resolveScratchpadPath(sp, "../escape.txt"); err == nil {
		t.Fatal("expected .. escape to fail")
	}

	// Absolute path in repo root fails.
	if _, err := resolveScratchpadPath(sp, filepath.Join(root, "main.go")); err == nil {
		t.Fatal("expected repo root path to fail")
	}

	// editFile in research mode writes to scratchpad, denies repo root.
	ctx := withResearchTurn(context.Background())
	inOK, _ := json.Marshal(tools.EditFileInput{Path: "note.txt", NewString: "hello"})
	if res := s.editFile(ctx, inOK); res.isError {
		t.Fatalf("editFile in scratchpad failed: %s", res.text())
	}
	inBad, _ := json.Marshal(tools.EditFileInput{Path: filepath.Join(root, "bad.txt"), NewString: "nope"})
	if res := s.editFile(ctx, inBad); !res.isError {
		t.Fatal("expected editFile in repo root to be denied")
	}
}

func TestResearchToolEnforcement(t *testing.T) {
	root := t.TempDir()
	s := &Session{root: root, sessionID: "test-research-tools"}
	ctx := withResearchTurn(context.Background())

	defs := s.toolDefsFor(ctx)
	forbidden := map[string]bool{
		tools.EnterPlan: true, tools.CancelPlan: true, tools.ExecutePlan: true,
		tools.Dispatch: true, tools.Agent: true, tools.Site: true,
		tools.Todo: true, tools.MCPCodeExec: true,
	}
	for _, d := range defs {
		if forbidden[d.Name] {
			t.Errorf("toolDefsFor(research) exposed forbidden tool %q", d.Name)
		}
	}
	for name := range forbidden {
		res := s.dispatch(ctx, wire.Block{Type: "tool_use", Name: name, Input: json.RawMessage(`{}`)})
		if !res.isError {
			t.Errorf("dispatch(%q) in research mode should fail", name)
		}
	}

	// skill install denied
	skIn, _ := json.Marshal(tools.SkillInput{Install: "owner/repo@skill"})
	if res := s.useSkill(ctx, skIn); !res.isError {
		t.Error("useSkill(install) should be denied in research mode")
	}
}

func TestResearchIntakeIsolation(t *testing.T) {
	act := decideIntake(input.Queue, GateInput{
		Phase:    plan.Researching,
		Research: true,
	}, false, 0, time.Time{}, time.Now())
	if act != ActStartTurn {
		t.Fatalf("decideIntake(Research:true) = %v, want ActStartTurn", act)
	}
}

func TestSanitizedAnalyticalEnv(t *testing.T) {
	t.Setenv("OPENAI_API_KEY", "sk-secret")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "aws-secret")
	t.Setenv("GITHUB_TOKEN", "ghp-secret")
	env := sanitizedAnalyticalEnv("/tmp/sp")
	for _, kv := range env {
		if strings.HasPrefix(kv, "OPENAI_API_KEY=") ||
			strings.HasPrefix(kv, "AWS_SECRET_ACCESS_KEY=") ||
			strings.HasPrefix(kv, "GITHUB_TOKEN=") {
			t.Errorf("secret env var leaked: %s", kv)
		}
	}
	foundSP, foundTmp := false, false
	for _, kv := range env {
		if kv == "MEMCODE_SCRATCHPAD=/tmp/sp" {
			foundSP = true
		}
		if kv == "TMPDIR=/tmp/sp/tmp" {
			foundTmp = true
		}
	}
	if !foundSP {
		t.Error("MEMCODE_SCRATCHPAD not set in sanitizedAnalyticalEnv")
	}
	if !foundTmp {
		t.Error("TMPDIR not set to /tmp/sp/tmp in sanitizedAnalyticalEnv")
	}
}

func TestResearchPolicyFlags(t *testing.T) {
	if ResearchPolicy.AskBeforeSynthesis {
		t.Error("ResearchPolicy.AskBeforeSynthesis should be false")
	}
	if ResearchPolicy.ExecutionApproval {
		t.Error("ResearchPolicy.ExecutionApproval should be false")
	}
	if !ResearchPolicy.AllowScratchpad {
		t.Error("ResearchPolicy.AllowScratchpad should be true")
	}
	if !PlanPolicy.AskBeforeSynthesis {
		t.Error("PlanPolicy.AskBeforeSynthesis should be true")
	}
}

func TestResearchUncertaintiesNote(t *testing.T) {
	refl := reflection{
		Unknowns: []unknown{
			{Question: "Which DB?", Kind: "user_only"},
			{Question: "Latency under 10k rps", Kind: "non_blocking"},
			{Question: "Check go.mod", Kind: "tool_answerable"},
		},
	}
	note := researchUncertaintiesNote(refl)
	if !strings.Contains(note, "Which DB?") || !strings.Contains(note, "Latency under 10k rps") {
		t.Errorf("expected user_only and non_blocking in note, got %q", note)
	}
	if strings.Contains(note, "Check go.mod") {
		t.Errorf("tool_answerable should not be in uncertainties note, got %q", note)
	}
}

func TestScratchpadHelpers(t *testing.T) {
	sp := "/tmp/memcode/proj/sess/scratchpad"
	if !isWithinDir(sp+"/exp.py", sp) {
		t.Error("expected exp.py to be within scratchpad")
	}
	if isWithinDir("/tmp/other/exp.py", sp) {
		t.Error("expected /tmp/other/exp.py to be outside scratchpad")
	}
	if got := scratchpadRel(sp, sp+"/sub/data.json"); got != "sub/data.json" {
		t.Errorf("scratchpadRel = %q, want sub/data.json", got)
	}
	if got := expandScratchpadEnv(sp, "$MEMCODE_SCRATCHPAD/run.sh"); got != sp+"/run.sh" {
		t.Errorf("expandScratchpadEnv = %q", got)
	}
	if got := shortenScratchpadCmd(sp, "python3 "+sp+"/exp.py"); got != "python3 exp.py" {
		t.Errorf("shortenScratchpadCmd = %q", got)
	}
	if !commandTargetsScratchpad(sp, "/repo", "python3 $MEMCODE_SCRATCHPAD/exp.py") {
		t.Error("expected commandTargetsScratchpad to detect $MEMCODE_SCRATCHPAD/exp.py")
	}
	if !commandTargetsScratchpad(sp, "/repo", "export TMPDIR=\"$MEMCODE_SCRATCHPAD\"\nmkdir -p \"$TMPDIR/tmp\"") {
		t.Error("expected commandTargetsScratchpad to detect TMPDIR=$MEMCODE_SCRATCHPAD")
	}
	if got := shortenScratchpadCmd(sp, "export TMPDIR=\"$MEMCODE_SCRATCHPAD\"\nmkdir -p \"$TMPDIR/tmp\"\npython3 -m tools.bench"); got != "python3 -m tools.bench" {
		t.Errorf("multiline shortenScratchpadCmd = %q, want %q", got, "python3 -m tools.bench")
	}
	if commandTargetsScratchpad(sp, "/repo", "git status") {
		t.Error("expected git status not to target scratchpad")
	}
	if got := diffSummary("--- a\n+++ b\n+one\n+two\n-old\n"); got != "+2/-1" {
		t.Errorf("diffSummary = %q, want +2/-1", got)
	}
}

func TestAnalyticalScratchpadExecution(t *testing.T) {
	if _, err := exec.LookPath("python3"); err != nil {
		t.Skip("python3 not available")
	}
	if _, ok := sandbox.Wrap("true", sandbox.Policy{Mode: sandbox.ReadOnly, Root: t.TempDir(), StrictScratchpad: true}); !ok {
		t.Skip("OS sandbox (sandbox-exec or bwrap) not available")
	}

	for _, mode := range []string{"research", "plan"} {
		t.Run(mode, func(t *testing.T) {
			ctx := context.Background()
			root := t.TempDir()
			if err := os.MkdirAll(filepath.Join(root, "tools"), 0o755); err != nil {
				t.Fatal(err)
			}
			// Python module that verifies TMPDIR/MEMCODE_SCRATCHPAD isolation:
			// temp writes succeed, project root writes fail with PermissionError/OSError.
			py := `import os, sys, tempfile
root = sys.argv[1]
sp = os.environ.get("MEMCODE_SCRATCHPAD", "")
tmpdir = tempfile.gettempdir()
assert sp and os.path.isdir(sp), f"missing MEMCODE_SCRATCHPAD={sp!r}"
assert tmpdir.startswith(sp), f"tmpdir {tmpdir!r} not in scratchpad {sp!r}"
with open(os.path.join(tmpdir, "bench_out.txt"), "w") as f:
    f.write("ok")
try:
    with open(os.path.join(root, "mutated.txt"), "w") as f:
        f.write("bad")
    raise AssertionError("expected project write to be denied by OS sandbox")
except OSError:
    pass
print("BENCH_OK")
`
			if err := os.WriteFile(filepath.Join(root, "tools", "bench.py"), []byte(py), 0o644); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(root, "tools", "__init__.py"), nil, 0o644); err != nil {
				t.Fatal(err)
			}

			st, err := store.Open(ctx, filepath.Join(t.TempDir(), "state.db"))
			if err != nil {
				t.Fatal(err)
			}
			defer st.Close()

			var buf bytes.Buffer
			s := newSess(st, captureProviderNil{}, root, "ask", permissions.ModeAsk, &buf)
			asked := 0
			s.approve = func(_ context.Context, req ApprovalRequest) ApprovalDecision {
				asked++
				return ApprovalDecision{Allow: false, Reason: "unexpected prompt"}
			}
			if mode == "research" {
				ctx = withResearchTurn(ctx)
			} else {
				s.EnterPlan(ctx)
			}

			// 1. Exact multiline command class: export TMPDIR + mkdir -p + python3 module from repo.
			cmd := "export TMPDIR=\"$MEMCODE_SCRATCHPAD\"\nmkdir -p \"$TMPDIR/tmp\"\nexport TMPDIR=\"$TMPDIR/tmp\"\npython3 -m tools.bench " + root
			in, _ := json.Marshal(tools.BashInput{Command: cmd})
			res := s.bash(ctx, in)
			if res.isError || !strings.Contains(res.text(), "BENCH_OK") {
				t.Fatalf("multiline scratchpad benchmark failed: err=%v out=%q", res.isError, res.text())
			}
			if asked != 0 {
				t.Fatalf("scratchpad benchmark must not trigger approval selector, asked=%d", asked)
			}
			if _, err := os.Stat(filepath.Join(root, "mutated.txt")); !os.IsNotExist(err) {
				t.Fatal("project root was mutated despite analytical sandbox")
			}
			if _, err := os.Stat(filepath.Join(root, ".memcode", "permissions")); !os.IsNotExist(err) {
				t.Fatal("persistent project permissions file must not be created")
			}
			outStr := buf.String()
			if !strings.Contains(outStr, "Scratchpad") || !strings.Contains(outStr, "isolated") {
				t.Fatalf("expected concise Scratchpad(run) isolated marker, got:\n%s", outStr)
			}
			if strings.Contains(outStr, "export TMPDIR") {
				t.Fatalf("marker should not dump boilerplate export TMPDIR, got:\n%s", outStr)
			}

			// 2. Explicit context:"scratchpad" + description without manual TMPDIR/mkdir boilerplate.
			buf.Reset()
			in2, _ := json.Marshal(tools.BashInput{
				Command:     "python3 -m tools.bench " + root,
				Context:     "scratchpad",
				Description: "Acceptance V1 & V2",
			})
			res2 := s.bash(ctx, in2)
			if res2.isError || !strings.Contains(res2.text(), "BENCH_OK") {
				t.Fatalf("direct python3 benchmark failed: err=%v out=%q", res2.isError, res2.text())
			}
			if asked != 0 {
				t.Fatalf("direct python3 benchmark must not prompt, asked=%d", asked)
			}
			if !strings.Contains(buf.String(), "Scratchpad(run)") || !strings.Contains(buf.String(), "Acceptance V1 & V2") {
				t.Fatalf("expected Scratchpad(run) · Acceptance V1 & V2, got:\n%s", buf.String())
			}

			// 3. Multiline / pipeline failure must NOT report exit 0 just because trailing echo/tail succeeded.
			buf.Reset()
			inFail, _ := json.Marshal(tools.BashInput{
				Command:     "python3 -c 'import sys; sys.exit(2)' | tail -n 5\necho trailing_ok",
				Context:     "scratchpad",
				Description: "Failing pipeline",
			})
			resFail := s.bash(ctx, inFail)
			if !resFail.isError {
				t.Fatalf("failing pipeline + trailing echo must report error, got ok: %q", resFail.text())
			}
			if strings.Contains(resFail.text(), "trailing_ok") {
				t.Fatalf("set -e should have stopped before trailing echo, got: %q", resFail.text())
			}

			// 4. Intended scratchpad workflow: edit_file writes 400-line script, bash runs it with
			// context:"scratchpad" + description, read_file reads the output JSON. Also verify 2>/dev/null works.
			buf.Reset()
			var script strings.Builder
			script.WriteString("import json, os, tempfile\n")
			for i := 0; i < 395; i++ {
				script.WriteString("x_" + string(rune('a'+i%26)) + " = " + `{"k": "v"}` + "\n")
			}
			script.WriteString("out_path = os.path.join(os.environ['MEMCODE_SCRATCHPAD'], 'forensic_v2.json')\n")
			script.WriteString("with open(out_path, 'w') as f:\n    json.dump({'status': 'ok'}, f)\n")
			script.WriteString("print('WORKFLOW_OK')\n")

			inWrite, _ := json.Marshal(tools.EditFileInput{
				Path:      "forensic_diag.py",
				NewString: script.String(),
			})
			resWrite := s.editFile(ctx, inWrite)
			if resWrite.isError {
				t.Fatalf("scratchpad editFile failed: %s", resWrite.text())
			}
			if !strings.Contains(buf.String(), "Scratchpad(write)") || !strings.Contains(buf.String(), "forensic_diag.py") {
				t.Fatalf("expected Scratchpad(write) · forensic_diag.py, got:\n%s", buf.String())
			}

			buf.Reset()
			inRun, _ := json.Marshal(tools.BashInput{
				Command:     `python3 "$MEMCODE_SCRATCHPAD/forensic_diag.py" 2>/dev/null`,
				Context:     "scratchpad",
				Description: "Forensic pipeline analysis",
			})
			resRun := s.bash(ctx, inRun)
			if resRun.isError || !strings.Contains(resRun.text(), "WORKFLOW_OK") {
				t.Fatalf("scratchpad script run failed: err=%v out=%q", resRun.isError, resRun.text())
			}
			if asked != 0 {
				t.Fatalf("scratchpad run must not prompt, asked=%d", asked)
			}
			if !strings.Contains(buf.String(), "Scratchpad(run)") || !strings.Contains(buf.String(), "Forensic pipeline analysis") {
				t.Fatalf("expected Scratchpad(run) · Forensic pipeline analysis, got:\n%s", buf.String())
			}

			buf.Reset()
			inRead, _ := json.Marshal(tools.ReadFileInput{Path: "forensic_v2.json"})
			resRead := s.readFile(ctx, inRead)
			if resRead.isError || !strings.Contains(resRead.text(), `"status": "ok"`) {
				t.Fatalf("scratchpad readFile failed: err=%v out=%q", resRead.isError, resRead.text())
			}
			if !strings.Contains(buf.String(), "Scratchpad(read)") || !strings.Contains(buf.String(), "forensic_v2.json") {
				t.Fatalf("expected Scratchpad(read) · forensic_v2.json, got:\n%s", buf.String())
			}

			// 5. Failed command includes concise diagnostic in TUI while preserving full stderr for model.
			buf.Reset()
			inDiag, _ := json.Marshal(tools.BashInput{
				Command:     "python3 -c 'import sys; sys.stderr.write(\"boom_detail_line\\n\"); sys.exit(1)'",
				Context:     "scratchpad",
				Description: "Diagnostic failure",
			})
			resDiag := s.bash(ctx, inDiag)
			if !resDiag.isError || !strings.Contains(resDiag.text(), "boom_detail_line") {
				t.Fatalf("failed command should return full stderr to model, got err=%v out=%q", resDiag.isError, resDiag.text())
			}
			if !strings.Contains(buf.String(), "boom_detail_line") {
				t.Fatalf("failed command TUI output should include concise diagnostic, got:\n%s", buf.String())
			}

			// 6. Ordinary repo inspection stays Bash(...).
			buf.Reset()
			in3, _ := json.Marshal(tools.BashInput{Command: "ls tools"})
			res3 := s.bash(ctx, in3)
			if res3.isError || asked != 0 {
				t.Fatalf("ls tools failed or prompted: err=%v asked=%d out=%q", res3.isError, asked, res3.text())
			}
			if !strings.Contains(buf.String(), "Bash(") || strings.Contains(buf.String(), "Scratchpad(") {
				t.Fatalf("ordinary inspection should render as Bash, got:\n%s", buf.String())
			}

			// 7. Dangerous/external command is denied without prompting.
			in4, _ := json.Marshal(tools.BashInput{Command: "gcloud run deploy"})
			res4 := s.bash(ctx, in4)
			if !res4.isError || asked != 0 {
				t.Fatalf("dangerous command should be denied without prompting: err=%v asked=%d", res4.isError, asked)
			}
		})
	}
}

func TestToolLineStatBoundsMultilineAndHeredocs(t *testing.T) {
	var buf bytes.Buffer
	s := &Session{root: t.TempDir(), out: &buf}

	var big strings.Builder
	big.WriteString("python3 - << 'PYEOF'\n")
	for i := 0; i < 400; i++ {
		big.WriteString("print('line_should_not_appear')\n")
	}
	big.WriteString("PYEOF\n")

	s.toolLineStat(true, "Bash", big.String(), "", statOK)
	s.toolLineStat(true, "Scratchpad", "run", big.String(), statOK)

	out := buf.String()
	if strings.Contains(out, "line_should_not_appear") {
		t.Fatalf("toolLineStat leaked heredoc body:\n%s", out)
	}
	if lines := strings.Split(strings.TrimSpace(out), "\n"); len(lines) != 2 {
		t.Fatalf("expected exactly 2 single-line markers, got %d:\n%s", len(lines), out)
	}
}

func TestResearchModeContinuityAndTransitions(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	s := newSess(st, captureProviderNil{}, root, "ask", permissions.ModeAsk, io.Discard)
	s.EnterResearch(ctx, "investigate moonlight scaling")

	if !s.Researching() || !s.Analytical() || s.Planning() {
		t.Fatalf("expected Researching=true, Analytical=true, Planning=false; got R=%v A=%v P=%v",
			s.Researching(), s.Analytical(), s.Planning())
	}
	if s.PlanPresentable() {
		t.Fatal("research mode must never report PlanPresentable (no execution selector)")
	}

	// Simulate an interrupted turn followed by a continuation turn using plain context.Background()
	// (no per-turn withResearchTurn flag): session-level research mode must preserve ResearchPolicy,
	// scratchpad edits, project write denial, and tool restrictions.
	pol := s.analysisPolicy(ctx)
	if pol == nil || pol.Mode != "research" || !pol.AllowScratchpad || pol.ExecutionApproval {
		t.Fatalf("continuation turn lost ResearchPolicy: %+v", pol)
	}
	inOK, _ := json.Marshal(tools.EditFileInput{Path: "cont_note.txt", NewString: "continued"})
	if res := s.editFile(ctx, inOK); res.isError {
		t.Fatalf("continuation editFile in scratchpad failed: %s", res.text())
	}
	inRepo, _ := json.Marshal(tools.EditFileInput{Path: filepath.Join(root, "prod.go"), NewString: "bad"})
	if res := s.editFile(ctx, inRepo); !res.isError {
		t.Fatal("continuation turn must still deny project root edits")
	}
	if res := s.dispatch(ctx, wire.Block{Type: "tool_use", Name: tools.Todo, Input: json.RawMessage(`{}`)}); !res.isError {
		t.Fatal("continuation turn must still deny forbidden tools in research mode")
	}

	// Explicit transition to /plan switches cleanly from research to plan mode.
	s.EnterPlan(ctx, WithTask("plan the fix"))
	if !s.Planning() || s.Researching() {
		t.Fatalf("after EnterPlan: Planning=%v Researching=%v, want true/false", s.Planning(), s.Researching())
	}

	// Explicit ExitPlan returns to normal mode (neither planning nor researching), so unrelated
	// requests do not inherit analytical restrictions.
	s.ExitPlan(ctx, false)
	if s.Analytical() || s.Planning() || s.Researching() || s.analysisPolicy(ctx) != nil {
		t.Fatal("after ExitPlan, session must not retain analytical state")
	}
}

func TestResearchModePreservesPromptCacheAndSkipsMidTurnEviction(t *testing.T) {
	t.Setenv("MEMCODE_COMPACT_BUDGET", "1000")
	ctx := context.Background()
	root := t.TempDir()
	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	s := newSess(st, captureProviderNil{}, root, "ask", permissions.ModeAsk, io.Discard)
	s.EnterResearch(ctx, "investigate cache stability")

	// 1. Mid-turn and turn-start eviction must be a no-op in research mode (just like plan mode),
	// so earlier tool_result blocks in *messages are not rewritten mid-research (which would bust
	// the provider's prefix cache).
	var msgs []wire.Message
	for i := 0; i < 15; i++ {
		id := "t" + string(rune('a'+i))
		msgs = append(msgs,
			wire.Message{Role: "assistant", Blocks: []wire.Block{{Type: "tool_use", ID: id, Name: "read_file", Input: json.RawMessage(`{"path":"x.go"}`)}}},
			wire.Message{Role: "user", Blocks: []wire.Block{{Type: "tool_result", ToolUseID: id, Content: strings.Repeat("payload ", 500)}}},
		)
	}
	s.evictOnTurnStart(&msgs)
	s.manageInTurnContext(ctx, &msgs)
	for _, m := range msgs {
		for _, b := range m.Blocks {
			if b.Type == "tool_result" && strings.Contains(b.Content, "offloaded") {
				t.Fatal("research mode must not evict/rewrite earlier tool_results mid-turn (prefix-cache bust)")
			}
		}
	}

	// 2. Stable system prefix in research mode must stay byte-identical across turns even when
	// dynamic scratchpad / volatile extras are attached (dynamic items belong in SystemVolatile).
	spec1 := s.planSpec("Subsystems: a, b").withMode("research").withExtra("[scratchpad: /tmp/sp1]")
	spec2 := s.planSpec("Subsystems: a, b").withMode("research").withExtra("[scratchpad: /tmp/sp2]")
	req1 := spec1.request(wire.Request{})
	req2 := spec2.request(wire.Request{})
	if req1.System == "" || req1.System != req2.System {
		t.Fatalf("research stable system prefix changed across turns (cache bust):\nreq1=%q\nreq2=%q", req1.System, req2.System)
	}
	if !strings.HasSuffix(req1.SystemVolatile, "[scratchpad: /tmp/sp1]") {
		t.Fatalf("dynamic scratchpad path must sit at the end of SystemVolatile, got %q", req1.SystemVolatile)
	}
}

type scriptedStreamProvider struct {
	mu    sync.Mutex
	steps []func(req wire.Request, h wire.StreamHandler) (wire.Response, error)
	calls int
	reqs  []wire.Request
}

func (p *scriptedStreamProvider) Complete(ctx context.Context, req wire.Request) (wire.Response, error) {
	return p.Stream(ctx, req, wire.StreamHandler{})
}

func (p *scriptedStreamProvider) Stream(_ context.Context, req wire.Request, h wire.StreamHandler) (wire.Response, error) {
	p.mu.Lock()
	idx := p.calls
	p.calls++
	p.reqs = append(p.reqs, req)
	var fn func(wire.Request, wire.StreamHandler) (wire.Response, error)
	if idx < len(p.steps) {
		fn = p.steps[idx]
	}
	p.mu.Unlock()
	if fn == nil {
		return wire.Response{Blocks: []wire.Block{wire.TextBlock("default")}, Model: req.Pin, Backend: "gemini"}, nil
	}
	return fn(req, h)
}

func TestSharedStreamStallRecoveryLifecycle(t *testing.T) {
	prevBackoff := streamRetryBackoff
	streamRetryBackoff = func(int) time.Duration { return time.Millisecond }
	defer func() { streamRetryBackoff = prevBackoff }()

	prevDelays := llm.SetSameModelRetryDelays() // disable runner's 10s/30s backoff so we test complete()'s stall recovery directly
	defer prevDelays()

	ctx := context.Background()
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "data.txt"), []byte("hello-world"), 0o644); err != nil {
		t.Fatal(err)
	}
	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	stallErr := fmt.Errorf("memcode api: gemini stream stalled: no data for 5m0s")

	// 1. Full research turn with stream stalls across tool-use loop, executive reflection, and final synthesis:
	// - Call 0 (main_loop): returns read_file("data.txt")
	// - Call 1 (main_loop after tool_result): stalls!
	// - Call 2 (main_loop retry): succeeds with no tool calls -> enters reflectGate
	// - Call 3 (reflectGate): stalls!
	// - Call 4 (reflectGate retry): succeeds with decision="synthesize" -> enters synthesizePlan
	// - Call 5 (draftPlan synth): emits partial reasoning, then stalls!
	// - Call 6 (draftPlan synth retry): succeeds with final synthesis report.
	prov := &scriptedStreamProvider{
		steps: []func(wire.Request, wire.StreamHandler) (wire.Response, error){
			func(req wire.Request, _ wire.StreamHandler) (wire.Response, error) {
				return wire.Response{
					Model: "gemini-4-neon", Backend: "gemini",
					Blocks: []wire.Block{{
						Type:  "tool_use",
						ID:    "read-1",
						Name:  tools.ReadFile,
						Input: json.RawMessage(`{"path":"data.txt"}`),
					}},
				}, nil
			},
			func(wire.Request, wire.StreamHandler) (wire.Response, error) {
				return wire.Response{Model: "gemini-4-neon", Backend: "gemini"}, stallErr
			},
			func(wire.Request, wire.StreamHandler) (wire.Response, error) {
				return wire.Response{
					Model: "gemini-4-neon", Backend: "gemini",
					Blocks: []wire.Block{wire.TextBlock("gathered enough")},
				}, nil
			},
			func(wire.Request, wire.StreamHandler) (wire.Response, error) {
				return wire.Response{Model: "gemini-4-neon", Backend: "gemini"}, stallErr
			},
			func(wire.Request, wire.StreamHandler) (wire.Response, error) {
				return wire.Response{
					Model: "gemini-4-neon", Backend: "gemini",
					Blocks: []wire.Block{{
						Type:  "tool_use",
						ID:    "refl-1",
						Name:  "record_reflection",
						Input: json.RawMessage(`{"sufficient":true,"decision":"synthesize"}`),
					}},
				}, nil
			},
			func(_ wire.Request, h wire.StreamHandler) (wire.Response, error) {
				if h.Reasoning != nil {
					h.Reasoning("partial thought before stall")
				}
				return wire.Response{Model: "gemini-4-neon", Backend: "gemini"}, stallErr
			},
			func(wire.Request, wire.StreamHandler) (wire.Response, error) {
				return wire.Response{
					Model: "gemini-4-neon", Backend: "gemini",
					Blocks: []wire.Block{wire.TextBlock(strings.Repeat("Grounded research synthesis report. ", 15))},
				}, nil
			},
		},
	}

	var buf bytes.Buffer
	s := newSess(st, prov, root, "gemini-neon", permissions.ModeAsk, &buf)
	s.EnterResearch(ctx, "analyze data.txt")

	msgs := []wire.Message{{Role: "user", Blocks: []wire.Block{wire.TextBlock("analyze data.txt")}}}
	spec := s.planSpec("Subsystems: a").withMode("research")
	_, completed, err := s.runLoop(ctx, spec, &msgs)
	if err != nil || !completed {
		t.Fatalf("runLoop failed to recover from stream stalls: completed=%v err=%v", completed, err)
	}
	if prov.calls != 7 {
		t.Fatalf("expected 7 provider calls across 3 recovered stalls, got %d", prov.calls)
	}
	// Verify read_file tool executed only ONCE (not re-executed when subsequent calls stalled).
	toolResults := 0
	for _, m := range msgs {
		for _, b := range m.Blocks {
			if b.Type == "tool_result" {
				toolResults++
			}
		}
	}
	if toolResults != 1 {
		t.Fatalf("tool must execute exactly once across stall recovery, got %d tool_results", toolResults)
	}
	out := buf.String()
	if !strings.Contains(out, "Grounded research synthesis report.") {
		t.Fatalf("missing final synthesis in output:\n%s", out)
	}
	if strings.Contains(out, "retrying") || strings.Contains(out, "stream stalled") {
		t.Fatalf("recoverable stream stalls must not pollute scrollback:\n%s", out)
	}

	// 2. Exhausted recovery attempts surface the terminal error after 1 + maxStallRetries calls:
	// a SILENT stream already spent its idle timeout, so it gets one same-call retry, not
	// maxStreamRetries (nested layers must not multiply five-minute stalls).
	provExhaust := &scriptedStreamProvider{
		steps: []func(wire.Request, wire.StreamHandler) (wire.Response, error){
			func(wire.Request, wire.StreamHandler) (wire.Response, error) { return wire.Response{}, stallErr },
			func(wire.Request, wire.StreamHandler) (wire.Response, error) { return wire.Response{}, stallErr },
			func(wire.Request, wire.StreamHandler) (wire.Response, error) { return wire.Response{}, stallErr },
			func(wire.Request, wire.StreamHandler) (wire.Response, error) { return wire.Response{}, stallErr },
		},
	}
	sExhaust := newSess(st, provExhaust, root, "gemini-neon", permissions.ModeAsk, io.Discard)
	_, err = sExhaust.complete(ctx, llm.MainLoop, wire.Request{Messages: msgs}, 0, false)
	if err == nil || !strings.Contains(err.Error(), "stream stalled") {
		t.Fatalf("expected terminal stall error after exhausting retries, got %v", err)
	}
	if provExhaust.calls != 1+maxStallRetries {
		t.Fatalf("exhausted calls = %d, want %d", provExhaust.calls, 1+maxStallRetries)
	}

	// 3. Explicit user cancellation aborts immediately without retrying.
	cctx, cancel := context.WithCancel(ctx)
	provCancel := &scriptedStreamProvider{
		steps: []func(wire.Request, wire.StreamHandler) (wire.Response, error){
			func(wire.Request, wire.StreamHandler) (wire.Response, error) {
				cancel()
				return wire.Response{}, stallErr
			},
		},
	}
	sCancel := newSess(st, provCancel, root, "gemini-neon", permissions.ModeAsk, io.Discard)
	_, err = sCancel.complete(cctx, llm.MainLoop, wire.Request{Messages: msgs}, 0, false)
	if err == nil {
		t.Fatal("expected error on cancelled context")
	}
	if provCancel.calls != 1 {
		t.Fatalf("cancelled context must not retry: calls = %d, want 1", provCancel.calls)
	}
}

func TestModelSwitchPropagationInAnalyticalTurns(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	s := newSess(st, captureProviderNil{}, t.TempDir(), "gemini-neon", permissions.ModeAsk, io.Discard)
	s.EnterResearch(ctx, "investigate scaling")
	s.recordServed(func(v *servedState) {
		v.model = "gemini-4-neon"
		v.backend = "gemini"
	})

	// User switches model mid-research from Neon to Carbon ("gemini-pro").
	s.SetPin("gemini-pro", 1_000_000)

	if got := s.ServingModel(); got != "gemini-pro" {
		t.Fatalf("ServingModel() after SetPin = %q, want gemini-pro (stale neon must be cleared)", got)
	}
	if got := s.DisplayModel(); got != "gemini-pro" {
		t.Fatalf("DisplayModel() after SetPin = %q, want gemini-pro", got)
	}

	// Exiting research mode must preserve the newly selected model, not revert to gemini-neon.
	s.ExitPlan(ctx, false)
	if got := s.Model(); got != "gemini-pro" {
		t.Fatalf("Model() after ExitPlan = %q, want gemini-pro", got)
	}
}

func TestResearchFollowupPromptIsModeAware(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	prov := &scriptedStreamProvider{
		steps: []func(req wire.Request, _ wire.StreamHandler) (wire.Response, error){
			func(req wire.Request, _ wire.StreamHandler) (wire.Response, error) {
				return wire.Response{
					Blocks: []wire.Block{{
						Type:  "tool_use",
						ID:    "rel-1",
						Name:  "record_plan_relevance",
						Input: json.RawMessage(`{"related":true,"title":""}`),
					}},
				}, nil
			},
		},
	}
	s := newSess(st, prov, t.TempDir(), "sonnet", permissions.ModeAsk, io.Discard)
	s.EnterResearch(ctx, "investigate chart parser complexity")
	related, _ := s.ClassifyPlanMessage(ctx, "continue?", "investigate chart parser complexity", "draft findings")
	if !related {
		t.Fatal("expected continuation to be classified related")
	}
	if len(prov.reqs) != 1 {
		t.Fatalf("expected 1 classify request, got %d", len(prov.reqs))
	}
	prompt := prov.reqs[0].Messages[0].Blocks[0].Text
	if !strings.Contains(prompt, "RESEARCH TOPIC") || !strings.Contains(prompt, "CURRENT RESEARCH FINDINGS") {
		t.Fatalf("expected research-aware classify prompt headers, got:\n%s", prompt)
	}
}

func TestResearchExitsOnSynthesisButStaysOnInterrupt(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	// 1. Interrupted/errored research before synthesis finishes MUST stay in
	// research mode so typing "continue" resumes with scratchpad/read-only policy.
	cctx, cancel := context.WithCancel(ctx)
	provInterrupt := &scriptedStreamProvider{
		steps: []func(wire.Request, wire.StreamHandler) (wire.Response, error){
			func(wire.Request, wire.StreamHandler) (wire.Response, error) {
				cancel()
				return wire.Response{}, context.Canceled
			},
		},
	}
	s := newSess(st, provInterrupt, t.TempDir(), "gemini-pro", permissions.ModeAsk, io.Discard)
	s.EnterResearch(ctx, "investigate parser")
	msgs := []wire.Message{{Role: "user", Blocks: []wire.Block{wire.TextBlock("investigate parser")}}}
	_, completed, err := s.runLoop(cctx, s.planSpec("Subsystems: a").withMode("research"), &msgs)
	if completed || err != nil {
		t.Fatalf("interrupted runLoop: completed=%v err=%v", completed, err)
	}
	if !s.Researching() || !s.Analytical() {
		t.Fatal("interrupted research must remain in research mode so 'continue' resumes cleanly")
	}

	// 2. Once synthesis completes, research mode exits automatically (unlike /plan,
	// there is no approval card to wait on).
	provComplete := &scriptedStreamProvider{
		steps: []func(wire.Request, wire.StreamHandler) (wire.Response, error){
			func(wire.Request, wire.StreamHandler) (wire.Response, error) {
				return wire.Response{Blocks: []wire.Block{wire.TextBlock("done gathering")}}, nil
			},
			func(wire.Request, wire.StreamHandler) (wire.Response, error) {
				return wire.Response{
					Blocks: []wire.Block{{
						Type:  "tool_use",
						ID:    "refl-1",
						Name:  "record_reflection",
						Input: json.RawMessage(`{"sufficient":true,"decision":"synthesize"}`),
					}},
				}, nil
			},
			func(wire.Request, wire.StreamHandler) (wire.Response, error) {
				return wire.Response{
					Blocks: []wire.Block{wire.TextBlock(strings.Repeat("Final research synthesis report. ", 10))},
				}, nil
			},
		},
	}
	sDone := newSess(st, provComplete, t.TempDir(), "gemini-pro", permissions.ModeAsk, io.Discard)
	sDone.EnterResearch(ctx, "investigate parser")
	msgsDone := []wire.Message{{Role: "user", Blocks: []wire.Block{wire.TextBlock("investigate parser")}}}
	_, completed, err = sDone.runLoop(ctx, sDone.planSpec("Subsystems: a").withMode("research"), &msgsDone)
	if err != nil || !completed {
		t.Fatalf("completed runLoop failed: completed=%v err=%v", completed, err)
	}
	if sDone.Researching() || sDone.Analytical() {
		t.Fatalf("completed research synthesis must exit research mode; got Researching=%v Analytical=%v",
			sDone.Researching(), sDone.Analytical())
	}
}

func TestResearchPreTurnAndReactiveOverflowCompaction(t *testing.T) {
	t.Setenv("MEMCODE_COMPACT_BUDGET", "500")
	ctx := context.Background()
	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	// Part 1: Starting a brand-new /research (EnterResearch called before runTurn)
	// over oversized prior history (even just 2 huge turns <= compactKeepRecent)
	// compacts the finished prior turn before Turn 1 starts, while mid-session
	// continuations (after BeginTurn) skip proactive compaction.
	provPre := &scriptedStreamProvider{
		steps: []func(wire.Request, wire.StreamHandler) (wire.Response, error){
			func(req wire.Request, _ wire.StreamHandler) (wire.Response, error) {
				if req.Mode != "compact" {
					t.Fatalf("expected compact side-call, got mode=%q", req.Mode)
				}
				return wire.Response{Blocks: []wire.Block{wire.TextBlock("Dense summary of turn 1.")}}, nil
			},
		},
	}
	s := newSess(st, provPre, t.TempDir(), "gemini-pro", permissions.ModeAsk, io.Discard)
	chat := &ChatState{
		messages: []wire.Message{
			{Role: "user", Blocks: []wire.Block{wire.TextBlock(strings.Repeat("turn1-ask ", 300))}},
			{Role: "assistant", Blocks: []wire.Block{wire.TextBlock(strings.Repeat("turn1-synthesis ", 400))}},
			{Role: "user", Blocks: []wire.Block{wire.TextBlock("short follow-up")}},
			{Role: "assistant", Blocks: []wire.Block{wire.TextBlock("short reply")}},
		},
	}
	s.EnterResearch(ctx, "second research question")
	if s.planCtl.HasStartedTurn() {
		t.Fatal("HasStartedTurn must be false before BeginTurn")
	}
	s.compactIfNeeded(ctx, chat)
	if provPre.calls != 1 {
		t.Fatalf("expected pre-turn compaction on fresh /research entry, got %d calls", provPre.calls)
	}
	if !strings.Contains(chat.messages[0].Blocks[0].Text, "Dense summary of turn 1.") {
		t.Fatalf("expected compacted summary at head of chat.messages, got %q", chat.messages[0].Blocks[0].Text)
	}

	// Once turn 1 starts (BeginTurn), mid-research continuations must NOT proactively compact.
	s.planCtl.BeginTurn()
	s.lastCompactAfter = 0
	chat.messages = append(chat.messages,
		wire.Message{Role: "user", Blocks: []wire.Block{wire.TextBlock(strings.Repeat("in-flight ", 500))}},
		wire.Message{Role: "assistant", Blocks: []wire.Block{wire.TextBlock("working")}},
	)
	s.compactIfNeeded(ctx, chat)
	if provPre.calls != 1 {
		t.Fatalf("mid-research continuation must skip proactive compactIfNeeded, calls=%d", provPre.calls)
	}

	// Part 2: If a /research turn genuinely hits wire.ErrContextOverflow in runLoop,
	// reactive recovery offloads/compacts and retries instead of failing the turn.
	provOverflow := &scriptedStreamProvider{
		steps: []func(wire.Request, wire.StreamHandler) (wire.Response, error){
			// 1st main_loop call overflows
			func(wire.Request, wire.StreamHandler) (wire.Response, error) {
				return wire.Response{}, wire.ErrContextOverflow
			},
			// Reactive compactor side-call summarizes prior turn (keep=1 because 2 turns total)
			func(req wire.Request, _ wire.StreamHandler) (wire.Response, error) {
				if req.Mode != "compact" {
					t.Fatalf("expected compact call after overflow, got mode=%q", req.Mode)
				}
				return wire.Response{Blocks: []wire.Block{wire.TextBlock("Compacted prior research.")}}, nil
			},
			// Retried main_loop succeeds (no tools -> enters reflectGate)
			func(wire.Request, wire.StreamHandler) (wire.Response, error) {
				return wire.Response{Blocks: []wire.Block{wire.TextBlock("evidence ready")}}, nil
			},
			// reflectGate -> synthesize
			func(wire.Request, wire.StreamHandler) (wire.Response, error) {
				return wire.Response{
					Blocks: []wire.Block{{
						Type:  "tool_use",
						ID:    "refl-ov",
						Name:  "record_reflection",
						Input: json.RawMessage(`{"sufficient":true,"decision":"synthesize"}`),
					}},
				}, nil
			},
			// draftPlan synthesis succeeds
			func(wire.Request, wire.StreamHandler) (wire.Response, error) {
				return wire.Response{
					Blocks: []wire.Block{wire.TextBlock(strings.Repeat("Recovered research synthesis. ", 10))},
				}, nil
			},
		},
	}
	var out bytes.Buffer
	sOv := newSess(st, provOverflow, t.TempDir(), "gemini-pro", permissions.ModeAsk, &out)
	sOv.EnterResearch(ctx, "new topic")
	ovMsgs := []wire.Message{
		{Role: "user", Blocks: []wire.Block{wire.TextBlock(strings.Repeat("prior research ", 500))}},
		{Role: "assistant", Blocks: []wire.Block{wire.TextBlock(strings.Repeat("prior synthesis ", 500))}},
		{Role: "user", Blocks: []wire.Block{wire.TextBlock("new research prompt")}},
	}
	_, completed, err := sOv.runLoop(ctx, sOv.planSpec("Subsystems: a").withMode("research"), &ovMsgs)
	if err != nil || !completed {
		t.Fatalf("research runLoop must recover from ErrContextOverflow: completed=%v err=%v", completed, err)
	}
	if !strings.Contains(out.String(), "Recovered research synthesis.") {
		t.Fatalf("expected recovered synthesis in output, got:\n%s", out.String())
	}
}
