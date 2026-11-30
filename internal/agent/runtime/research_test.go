package runtime

import (
	"context"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/memcode-ai/memcode/internal/agent/input"
	"github.com/memcode-ai/memcode/internal/agent/plan"
	"github.com/memcode-ai/memcode/internal/agent/tools"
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
	foundSP := false
	for _, kv := range env {
		if kv == "MEMCODE_SCRATCHPAD=/tmp/sp" {
			foundSP = true
		}
	}
	if !foundSP {
		t.Error("MEMCODE_SCRATCHPAD not set in sanitizedAnalyticalEnv")
	}
}
