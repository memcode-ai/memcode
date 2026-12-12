package runtime

import (
	"bytes"
	"context"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"

	"github.com/memcode-ai/memcode/internal/agent/permissions"
	"github.com/memcode-ai/memcode/internal/store"
	"github.com/memcode-ai/memcode/internal/wire"
)

// chatGateProvider verifies that headless Submit during plan mode delivers user
// instructions directly without making a plan_followup_intent relevance call.
type chatGateProvider struct {
	verdict         string
	classifierCalls int
}

func (p *chatGateProvider) Complete(_ context.Context, r wire.Request) (wire.Response, error) {
	if r.Mode == "plan_followup_intent" {
		p.classifierCalls++
		return wire.Response{StopReason: "tool_use", Blocks: []wire.Block{
			{Type: "tool_use", Name: "record_plan_relevance", ID: "t1", Input: json.RawMessage(p.verdict)},
		}}, nil
	}
	return wire.Response{StopReason: "end_turn", Blocks: []wire.Block{{Type: "text", Text: "ACKTOKEN"}}}, nil
}

// TestChatSubmitDeliversWhilePlanningWithoutRelevanceGate: headless Submit during
// planning routes user follow-ups straight into the active planning session
// without an LLM relevance gate that could defer corrections.
func TestChatSubmitDeliversWhilePlanningWithoutRelevanceGate(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	var out bytes.Buffer
	prov := &chatGateProvider{verdict: `{"related":false,"title":"Fix the flaky CI job"}`}
	s := newSess(st, prov, t.TempDir(), "sonnet", permissions.ModeAsk, &out)
	chat := s.StartChat(ctx)
	s.EnterPlan(ctx, WithTask("migrate the billing service"))

	s.Submit(ctx, chat, "actually skip billing and fix the flaky CI job first")

	if prov.classifierCalls != 0 {
		t.Fatalf("expected 0 plan_followup_intent classifier calls, got %d", prov.classifierCalls)
	}
	if len(s.planDeferred) != 0 {
		t.Fatalf("message must not be parked behind relevance gate, planDeferred=%#v", s.planDeferred)
	}
	if !strings.Contains(out.String(), "ACKTOKEN") {
		t.Fatalf("expected message to run as a planning turn, output=%q", out.String())
	}
}

func TestChatSubmitRoutesRelatedWhilePlanning(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	var out bytes.Buffer
	prov := &chatGateProvider{verdict: `{"related":true,"title":""}`}
	s := newSess(st, prov, t.TempDir(), "sonnet", permissions.ModeAsk, &out)
	chat := s.StartChat(ctx)
	s.EnterPlan(ctx, WithTask("migrate the billing service"))

	s.Submit(ctx, chat, "also make sure the rollback path is covered")

	if len(s.planDeferred) != 0 {
		t.Fatalf("a related message must not be deferred, got %#v", s.planDeferred)
	}
	if !strings.Contains(out.String(), "ACKTOKEN") {
		t.Fatalf("expected the related message to run a turn, output=%q", out.String())
	}
}
