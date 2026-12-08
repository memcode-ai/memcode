package runtime

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/memcode-ai/memcode/internal/agent/permissions"
	"github.com/memcode-ai/memcode/internal/agent/tools"
	"github.com/memcode-ai/memcode/internal/store"
	"github.com/memcode-ai/memcode/internal/wire"
)

// scriptedJudge answers the authorization judge from a script (one verdict per
// call, the last repeating) and records every payload it was sent.
type scriptedJudge struct {
	mu       sync.Mutex
	verdicts []string
	sent     []string
}

func (p *scriptedJudge) Complete(_ context.Context, r wire.Request) (wire.Response, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	var b strings.Builder
	for _, m := range r.Messages {
		for _, bl := range m.Blocks {
			b.WriteString(bl.Text)
		}
	}
	p.sent = append(p.sent, b.String())
	v := p.verdicts[0]
	if len(p.verdicts) > 1 {
		p.verdicts = p.verdicts[1:]
	}
	return wire.Response{StopReason: "end_turn", Blocks: []wire.Block{{Type: "text", Text: v}}}, nil
}

func (p *scriptedJudge) last() string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.sent[len(p.sent)-1]
}

func judgeSession(t *testing.T, mode permissions.Mode, verdicts ...string) (*Session, *scriptedJudge) {
	t.Helper()
	st, err := store.Open(context.Background(), filepath.Join(t.TempDir(), "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	j := &scriptedJudge{verdicts: verdicts}
	s := newSess(st, j, t.TempDir(), "sonnet", mode, io.Discard)
	s.sessionID = "sess_auth"
	return s, j
}

const authMsg = "Fix the sandbox tests. I authorize the necessary outside-sandbox execution of the Memcode test suite."
const authQuote = "I authorize the necessary outside-sandbox execution of the Memcode test suite"

// judge runs the authorization judge on the session's current request, the
// way gateCommand does.
func judge(s *Session, ctx context.Context, cmd string) (string, string) {
	return s.authorizeCommand(ctx, cmd, s.auth.request(s.lastUserText), "")
}

// An authorization given in one message survives a later correction and a
// "continue": the judge is shown it as a standing authorization (the quote,
// not the earlier conversation) and allows by citing it.
func TestAuthorizationPersistsAcrossMessages(t *testing.T) {
	s, j := judgeSession(t, permissions.ModeAuto,
		`{"decision":"allow","reason":"explicit","grant_quote":"`+authQuote+`"}`,
		`{"decision":"allow","reason":"standing","grant_id":1}`)
	ctx := withOutsideSandbox(context.Background(), true)
	s.auth.beginTurn(authMsg)
	if d, _ := judge(s, ctx, "go test ./..."); d != "allow" {
		t.Fatalf("first judgement = %q", d)
	}
	if g := s.auth.active(); len(g) != 1 || g[0].Quote != authQuote || !strings.Contains(g[0].Message, "Fix the sandbox tests") {
		t.Fatalf("grant not recorded with provenance: %+v", g)
	}
	for _, next := range []string{"no, restore the original selector instead", "continue"} {
		s.auth.beginTurn(next) // a correction, then task continuation
		if d, why := judge(s, ctx, "go test ./..."); d != "allow" {
			t.Fatalf("after %q: decision %q (%s); the earlier authorization was forgotten", next, d, why)
		}
		p := j.last()
		if !strings.Contains(p, "STANDING AUTHORIZATIONS") || !strings.Contains(p, authQuote) {
			t.Fatalf("judge was not shown the standing authorization:\n%s", p)
		}
		if strings.Contains(p, "Fix the sandbox tests") {
			t.Fatalf("judge was sent the earlier conversation, not just the grant:\n%s", p)
		}
		if !strings.Contains(p, next) {
			t.Fatalf("judge did not see the current request %q", next)
		}
	}
}

// Notes the user adds mid-task reach the judge as part of the current request.
func TestAuthorizationSeesSteers(t *testing.T) {
	s, j := judgeSession(t, permissions.ModeAuto, `{"decision":"ask"}`)
	s.auth.beginTurn("fix the bug")
	s.recordSteerConstraint([]string{"also run the deploy script when done"})
	judge(s, context.Background(), "./deploy.sh")
	if p := j.last(); !strings.Contains(p, "fix the bug") || !strings.Contains(p, "also run the deploy script") {
		t.Fatalf("the steer did not reach the judge:\n%s", p)
	}
}

// The verdict cannot broaden: a quote the user never wrote, a grant that does
// not exist, or a scope-less "yes" do not create standing authorization.
func TestAuthorizationNeverBroadens(t *testing.T) {
	s, _ := judgeSession(t, permissions.ModeAuto,
		`{"decision":"allow","grant_quote":"the user authorized deploying to production"}`,
		`{"decision":"allow","grant_id":7}`,
		`{"decision":"allow","grant_quote":"yes"}`)
	s.auth.beginTurn("run the tests")
	if d, _ := judge(s, context.Background(), "./deploy.sh"); d != "ask" {
		t.Fatalf("fabricated quote: decision %q, want ask", d)
	}
	if d, _ := judge(s, context.Background(), "./deploy.sh"); d != "ask" {
		t.Fatalf("nonexistent grant: decision %q, want ask", d)
	}
	s.auth.beginTurn("yes")
	if d, _ := judge(s, context.Background(), "git push"); d != "allow" {
		t.Fatalf("a direct yes still authorizes the current command, got %q", d)
	}
	if g := s.auth.active(); len(g) != 0 {
		t.Fatalf("no standing authorization may come from these: %+v", g)
	}
}

// The user withdrawing an authorization ends it: the judge reports it, the
// ledger revokes it, and a later citation of it is refused.
func TestAuthorizationRevokedByUser(t *testing.T) {
	s, j := judgeSession(t, permissions.ModeAuto,
		`{"decision":"allow","grant_quote":"`+authQuote+`"}`,
		`{"decision":"ask","reason":"withdrawn","revoke_ids":[1]}`,
		`{"decision":"allow","grant_id":1}`)
	ctx := withOutsideSandbox(context.Background(), true)
	s.auth.beginTurn(authMsg)
	judge(s, ctx, "go test ./...")
	s.auth.beginTurn("stop running anything outside the sandbox")
	if d, _ := judge(s, ctx, "go test ./..."); d != "ask" {
		t.Fatalf("withdrawal: decision %q, want ask", d)
	}
	if len(s.auth.active()) != 0 {
		t.Fatal("the withdrawn authorization is still active")
	}
	s.auth.beginTurn("continue")
	if d, _ := judge(s, ctx, "go test ./..."); d != "ask" {
		t.Fatalf("citing a revoked authorization: decision %q, want ask", d)
	}
	if strings.Contains(j.last(), "STANDING AUTHORIZATIONS") {
		t.Fatal("a revoked authorization was still shown to the judge")
	}
}

// Cancelling the task (Esc / Ctrl+C cancel the transaction) ends its
// authorizations; so does an interrupt from an approval card, and a new session.
func TestAuthorizationEndsOnCancellationAndNewSession(t *testing.T) {
	grant := func(s *Session) {
		t.Helper()
		s.auth.beginTurn(authMsg)
		if _, ok, _ := s.auth.record(authQuote, authMsg, time.Now()); !ok || len(s.auth.active()) != 1 {
			t.Fatal("setup: grant not recorded")
		}
	}

	s, _ := judgeSession(t, permissions.ModeAuto, `{"decision":"ask"}`)
	grant(s)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	s.bgCtx = context.Background()
	s.RunTransaction(ctx, &ChatState{}, &Transaction{ID: "tx_1", Text: "$ true"})
	if g := s.auth.active(); len(g) != 0 {
		t.Fatalf("cancelled task kept its authorization: %+v", g)
	}

	s2, _ := judgeSession(t, permissions.ModeAuto, `{"decision":"ask"}`)
	grant(s2)
	s2.approve = func(context.Context, ApprovalRequest) ApprovalDecision { return ApprovalDecision{Interrupt: true} }
	s2.askApproval(context.Background(), ApprovalRequest{Title: "x"})
	if len(s2.auth.active()) != 0 {
		t.Fatal("interrupt from an approval card kept the authorization")
	}

	s3, _ := judgeSession(t, permissions.ModeAuto, `{"decision":"ask"}`)
	grant(s3)
	s3.auth.beginTurn("continue") // an ordinary next turn keeps it
	if len(s3.auth.active()) != 1 {
		t.Fatal("a continuation turn dropped the authorization")
	}
	s3.setSessionID("sess_new")
	if len(s3.auth.active()) != 0 {
		t.Fatal("a new session inherited the authorization")
	}
}

// End to end in auto mode: the authorization in the first message lets an
// outside-sandbox command run on a LATER "continue" turn (it used to be
// blocked as "not clearly authorized"), and only by citing it.
func TestOutsideSandboxRunAuthorizedOnLaterTurn(t *testing.T) {
	s, j := judgeSession(t, permissions.ModeAuto,
		`{"decision":"allow","grant_quote":"`+authQuote+`"}`,
		`{"decision":"allow","grant_id":1}`)
	out := filepath.Join(t.TempDir(), "ran")
	cmd := fmt.Sprintf(`{"command":"touch %s","outside_sandbox":true}`, out)
	s.auth.beginTurn(authMsg)
	s.lastUserText = authMsg
	if r := s.dispatch(context.Background(), tu("a", tools.Bash, cmd)); r.isError {
		t.Fatalf("first turn: %s", r.text())
	}
	os.Remove(out)
	s.auth.beginTurn("continue")
	s.lastUserText = "continue"
	if r := s.dispatch(context.Background(), tu("b", tools.Bash, cmd)); r.isError {
		t.Fatalf("continue turn was blocked: %s", r.text())
	}
	if _, err := os.Stat(out); err != nil {
		t.Fatal("the authorized command did not run")
	}
	if !strings.Contains(j.last(), "OUTSIDE memcode's OS sandbox") {
		t.Fatal("judge was not told the command leaves the sandbox")
	}
}

// Approving a plan registers it as a standing grant, and apply consults the
// judge: a command the plan covers runs without a prompt.
func TestPlanApplyUsesPlanGrant(t *testing.T) {
	s, j := judgeSession(t, permissions.ModeAuto, `{"decision":"allow","reason":"step 2","grant_id":1}`)
	prompted := false
	s.approve = func(context.Context, ApprovalRequest) ApprovalDecision { prompted = true; return Denied("") }
	s.lastUserText = "execute"
	s.auth.beginTurn("execute")
	armApplyForTest(s, "1. build\n2. deploy the site with vercel deploy --prod")
	s.auth.recordPlan(s.planCtl.ApplyContract(), time.Now())
	ok, _, why := s.gateCommand(context.Background(), permissions.Dangerous, false, "vercel deploy --prod", "")
	if !ok || prompted {
		t.Fatalf("a command the approved plan covers must run during apply: ok=%v prompted=%v %s", ok, prompted, why)
	}
	if p := j.last(); !strings.Contains(p, "the plan the user approved") || !strings.Contains(p, "vercel deploy --prod") {
		t.Fatalf("the judge must see the approved plan:\n%s", p)
	}
	// A newer plan supersedes the old grant.
	s.auth.recordPlan("1. other work", time.Now())
	if g := s.auth.active(); len(g) != 1 || !strings.Contains(g[0].Quote, "other work") {
		t.Fatalf("only the latest plan is a standing grant: %+v", g)
	}
}

// A worker sees the parent's standing grants and the USER's request (never
// its own agent-written task as the request); a cancel anywhere revokes them
// for every agent.
func TestWorkerInheritsAndLosesGrants(t *testing.T) {
	parent, _ := judgeSession(t, permissions.ModeAuto, `{"decision":"ask"}`)
	parent.auth.beginTurn(authMsg)
	if _, verified, persisted := parent.auth.record(authQuote, authMsg, time.Now()); !verified || !persisted {
		t.Fatal("grant not recorded")
	}
	var worker authLedger
	worker.inherit(&parent.auth)
	worker.reset()                                      // a worker's Run mints a new id: must not wipe the session's grants
	worker.beginTurn("run go test outside the sandbox") // the agent's words
	if g := worker.active(); len(g) != 1 || g[0].Quote != authQuote {
		t.Fatalf("worker must inherit the parent's grants: %+v", g)
	}
	if r := worker.request("fallback"); !strings.Contains(r, "Fix the sandbox tests") || strings.Contains(r, "run go test outside") {
		t.Fatalf("worker's request must be the user's, not the agent's task: %q", r)
	}
	worker.revokeAll("cancelled: the user stopped the task", time.Now())
	if len(parent.auth.active()) != 0 || len(worker.active()) != 0 {
		t.Fatal("a cancel must revoke the grants everywhere")
	}
}

// A user correction or follow-up keeps standing grants (beginTurn replaces
// the request, not the grants).
func TestCorrectionKeepsGrants(t *testing.T) {
	var l authLedger
	l.beginTurn(authMsg)
	l.record(authQuote, authMsg, time.Now())
	l.beginTurn("no, that's wrong — use the other selector")
	if len(l.active()) != 1 {
		t.Fatal("a correction must not drop standing grants")
	}
}
