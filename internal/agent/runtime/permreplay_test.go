package runtime

import (
	"bufio"
	"context"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"testing"

	"github.com/memcode-ai/memcode/internal/agent/permissions"
	"github.com/memcode-ai/memcode/internal/store"
	"github.com/memcode-ai/memcode/internal/wire"
)

// permreplay_test.go — the deterministic permission replay behind
// tools/permreport: recorded shell calls go through the real gateShell with a
// fake judge that counts every side call and an approver that approves with
// "don't ask again". Nothing runs; only the decision is measured.

// replayCall is one recorded bash/monitor call (tools/permreport's Call).
type replayCall struct {
	Root           string `json:"root"`
	Session        string `json:"session"`
	Mode           string `json:"mode"`
	Tool           string `json:"tool"`
	Command        string `json:"command"`
	Cwd            string `json:"cwd"`
	OutsideSandbox bool   `json:"outside_sandbox"`
	Background     bool   `json:"background"`
}

// replayStats counts the gate's outcomes.
type replayStats struct {
	Calls           int            `json:"calls"`
	Prompts         int            `json:"prompts"`
	RepeatedPrompts int            `json:"repeated_prompts"` // a command with the same risk head was already approved with "don't ask again" (loose)
	ExactRepeats    int            `json:"exact_repeats"`    // the IDENTICAL command was already approved with "don't ask again"
	JudgeCalls      int            `json:"judge_calls"`      // authorization judge
	RiskCalls       int            `json:"risk_calls"`       // LLM risk refinement (read-only contexts)
	JudgeBlocked    int            `json:"judge_blocked"`
	Denied          int            `json:"denied"`
	Allowed         map[string]int `json:"allowed_by"` // provenance note ("" = silent Safe)
	PromptCauses    map[string]int `json:"prompt_causes"`
	RepeatedHeads   []string       `json:"repeated_heads,omitempty"`
	JudgedHeads     map[string]int `json:"judged_heads,omitempty"`
	JudgeCauses     map[string]int `json:"judge_causes,omitempty"` // outside_sandbox | <external capability> | local (must be 0 when contained)
	PromptedHeads   map[string]int `json:"prompted_heads,omitempty"`
	RepeatedSamples []string       `json:"repeated_samples,omitempty"`
}

func newReplayStats() *replayStats {
	return &replayStats{Allowed: map[string]int{}, PromptCauses: map[string]int{}, JudgedHeads: map[string]int{}, PromptedHeads: map[string]int{}, JudgeCauses: map[string]int{}}
}

// countingJudge answers every side call: "ask" for authorization, "unknown"
// for risk refinement. It counts calls by request mode.
type countingJudge struct {
	mu    sync.Mutex
	calls map[string]int
}

func (j *countingJudge) Complete(_ context.Context, r wire.Request) (wire.Response, error) {
	j.mu.Lock()
	j.calls[r.Mode]++
	j.mu.Unlock()
	v := `{"risk":"unknown","confidence":0}`
	if r.Mode == "authorize" {
		v = `{"decision":"ask","reason":"replay"}`
	}
	return wire.Response{StopReason: "end_turn", Blocks: []wire.Block{{Type: "text", Text: v}}}, nil
}

func (j *countingJudge) take() map[string]int {
	j.mu.Lock()
	defer j.mu.Unlock()
	out := j.calls
	j.calls = map[string]int{}
	return out
}

// promptCause names why a call reached the user.
func promptCause(c replayCall) string {
	risk, cat := permissions.ClassifyBash(c.Command)
	switch {
	case c.OutsideSandbox:
		return "outside_sandbox"
	case cat:
		return "catastrophic"
	default:
		return strings.ToLower(risk.String())
	}
}

// replayCalls runs calls through gateShell, one Session per recorded session
// (remembered rules persist per root through MEMCODE_HOME, which the caller
// must point at a temp dir).
func replayCalls(t *testing.T, calls []replayCall) map[string]*replayStats {
	t.Helper()
	ctx := context.Background()
	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	judge := &countingJudge{calls: map[string]int{}}
	sessions := map[string]*Session{}
	approvedHeads := map[string]bool{}
	approvedExact := map[string]bool{}
	out := map[string]*replayStats{"all": newReplayStats()}
	for _, c := range calls {
		mode := permissions.Mode(c.Mode)
		switch mode {
		case permissions.ModeAsk, permissions.ModeAuto, permissions.ModeAllowAll:
		default:
			mode = permissions.ModeAsk
		}
		root := c.Root
		if st, err := os.Stat(root); err != nil || !st.IsDir() {
			root = t.TempDir()
		}
		key := c.Session + "\x00" + string(mode)
		s := sessions[key]
		if s == nil {
			s = newSess(st, judge, root, "sonnet", mode, io.Discard)
			s.sessionID = "replay_" + c.Session
			s.lastUserText = "continue the task"
			s.auth.beginTurn(s.lastUserText)
			s.approvals = s.loadApprovals(ctx) // a real session loads saved rules at start
			sessions[key] = s
		}
		prompted := false
		s.approve = func(context.Context, ApprovalRequest) ApprovalDecision {
			prompted = true
			return ApprovalDecision{Allow: true, Remember: true}
		}
		s.allowPending = ""
		outside := c.OutsideSandbox
		if outside && os.Getenv("MEMCODE_PERM_NATIVE") == "1" && readsOwnState(c.Command) {
			// The shield now lets a command read this project's own state; a
			// run that left the sandbox only for that would stay inside.
			outside = false
			c.OutsideSandbox = false
		}
		ok, _, _ := s.gateShell(ctx, c.Command, c.Cwd, outside)
		jc := judge.take()
		for _, k := range []string{"all", string(mode)} {
			r := out[k]
			if r == nil {
				r = newReplayStats()
				out[k] = r
			}
			r.Calls++
			r.JudgeCalls += jc["authorize"]
			if jc["authorize"] > 0 {
				r.JudgedHeads[permissions.RiskHead(c.Command)]++
				cause := "local"
				if c.OutsideSandbox {
					cause = "outside_sandbox"
				} else if ext := permissions.Analyze(c.Command).External(); len(ext) > 0 {
					cause = string(ext[0])
				}
				r.JudgeCauses[cause]++
			}
			r.RiskCalls += jc["classify"]
			switch {
			case prompted:
				r.Prompts++
				r.PromptCauses[promptCause(c)]++
				r.PromptedHeads[permissions.RiskHead(c.Command)]++
				if approvedExact[c.Root+"\x00"+c.Cwd+"\x00"+c.Command] {
					r.ExactRepeats++
				}
				head := c.Root + "\x00" + rememberPattern(c.Command)
				if approvedHeads[head] {
					r.RepeatedPrompts++
					if len(r.RepeatedHeads) < 40 {
						r.RepeatedHeads = append(r.RepeatedHeads, permissions.RiskHead(c.Command))
					}
					if len(r.RepeatedSamples) < 12 {
						r.RepeatedSamples = append(r.RepeatedSamples, clip(c.Command, 160))
					}
				}
			case ok:
				r.Allowed[s.allowPending]++
			case jc["authorize"] > 0:
				r.JudgeBlocked++
			default:
				r.Denied++
			}
		}
		if prompted {
			approvedExact[c.Root+"\x00"+c.Cwd+"\x00"+c.Command] = true
			approvedHeads[c.Root+"\x00"+rememberPattern(c.Command)] = true
		}
	}
	for _, r := range out {
		sort.Strings(r.RepeatedHeads)
	}
	return out
}

// readsOwnState: a recorded outside_sandbox run whose reason was reading
// memcode's state for this project (transcripts, state.db, usage trail).
func readsOwnState(cmd string) bool {
	for _, k := range []string{".memcode/projects", "state.db", "usage.jsonl", "usagereport", "permreport"} {
		if strings.Contains(cmd, k) {
			return true
		}
	}
	return false
}

// TestPermReplay replays a recorded corpus (tools/permreport). Skipped unless
// MEMCODE_PERM_CORPUS names one.
func TestPermReplay(t *testing.T) {
	corpus := os.Getenv("MEMCODE_PERM_CORPUS")
	if corpus == "" {
		t.Skip("set MEMCODE_PERM_CORPUS (tools/permreport does)")
	}
	t.Setenv("MEMCODE_HOME", t.TempDir())
	f, err := os.Open(corpus)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	var calls []replayCall
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 1<<20), 64<<20)
	for sc.Scan() {
		var c replayCall
		if json.Unmarshal(sc.Bytes(), &c) == nil {
			calls = append(calls, c)
		}
	}
	rep := replayCalls(t, calls)
	b, _ := json.MarshalIndent(rep, "", "  ")
	if p := os.Getenv("MEMCODE_PERM_REPORT"); p != "" {
		if err := os.WriteFile(p, b, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	t.Logf("%s", b)
}
