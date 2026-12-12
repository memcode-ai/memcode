// Package runtime: this file is the thin seam to the read-only intelligence
// Engine (internal/agent/introspect). The commands themselves were carved off the
// Session god-object into their own leaf package; Session supplies the Engine its
// state plus the few runtime-internal callbacks it needs and otherwise just delegates.
package runtime

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/memcode-ai/memcode/internal/agent/introspect"
	"github.com/memcode-ai/memcode/internal/statedir"
	"github.com/memcode-ai/memcode/internal/wire"
)

// introspect builds the intelligence Engine over this Session's current state. The
// Engine holds no state of its own, so a fresh one per call is cheap and always
// reflects the latest sessionID / personality / lastUserText.
func (s *Session) introspect() *introspect.Engine {
	return introspect.New(introspect.Deps{
		Root:          s.root,
		Store:         s.store,
		Runner:        s.runner,
		Prov:          s.prov,
		Redactor:      s.redactor,
		SessionID:     s.sessionID,
		Model:         s.model,
		Personality:   s.personality,
		LastUserText:  s.lastUserText,
		ToolLine:      s.toolLine,
		Complete:      s.sideComplete,     // side-channel calls ride the instrumented plumbing (wire trace)
		ExtraChecks:   s.classifierChecks, // /doctor shows this session's classifier ok/timeout/err traffic
		ChatRequest:   func(r wire.Request) wire.Request { return s.chatSpec("").request(r) },
		Jobs:          s.introspectJobs, // shell management stays on Session (bgjobs.go)
		SessionStatus: s.inspectSessionStatus,
		ResumeSession: s.stageSessionResume,
	})
}

func (s *Session) inspectSessionStatus(ref string) (introspect.SessionSnapshotSummary, bool) {
	id := strings.TrimSpace(ref)
	if id == "" {
		return introspect.SessionSnapshotSummary{}, false
	}
	snap, err := loadTranscriptSnapshot(s.root, id)
	if err != nil {
		if resolved, rerr := ResolveSession(s.root, id); rerr == nil {
			id = resolved
			snap, err = loadTranscriptSnapshot(s.root, id)
		}
	}
	var out introspect.SessionSnapshotSummary
	out.SessionID = id
	if err == nil {
		out.Resumable = true
		out.SavedAt = snap.SavedAt
		out.Status = "chat"
		if snap.Suspension != nil || func() bool { _, ok := loadSuspendedMarker(s.root, id); return ok }() {
			out.Status = "suspended"
		}
		if snap.Apply != nil {
			out.HasApprovedPlan = true
			out.ApprovedRevision = snap.Apply.Revision
			switch snap.ApplyOutcome {
			case "":
				if out.Status != "suspended" {
					out.Status = "applying"
				}
			default:
				out.Status = snap.ApplyOutcome
			}
		}
		if snap.Execution != nil {
			out.Objective = snap.Execution.Objective
			out.VerificationOutstanding = snap.Execution.VerificationOutstanding
			out.RelevantPaths = append([]string(nil), snap.Execution.RelevantPaths...)
			out.Artifacts = append([]string(nil), snap.Execution.Artifacts...)
			if len(snap.Execution.Todos) > 0 {
				out.TodoSummary = snap.Execution.Todos.Summary()
				for _, line := range strings.Split(strings.TrimSpace(snap.Execution.Todos.Render("")), "\n") {
					if strings.TrimSpace(line) != "" {
						out.TodoLines = append(out.TodoLines, strings.TrimSpace(line))
					}
				}
			}
			for _, op := range snap.Execution.Operations {
				if !op.ResultRecorded && op.Status != opNotStarted {
					out.UncertainOps = append(out.UncertainOps, fmt.Sprintf("%s (%s)", op.Tool, op.ID))
				}
			}
		}
	}
	// Discover any spilled report/evicted artifacts in the session directory without reading them.
	sessDir := filepath.Join(statedir.For(s.root), "sessions", id)
	if entries, derr := os.ReadDir(sessDir); derr == nil {
		seen := make(map[string]bool, len(out.Artifacts))
		for _, a := range out.Artifacts {
			seen[a] = true
		}
		for _, e := range entries {
			if e.IsDir() {
				continue
			}
			name := e.Name()
			if name == transcriptFile || name == suspendedFile || name == "events.jsonl" || name == "transcript.md" {
				continue
			}
			full := filepath.Join(sessDir, name)
			if !seen[full] {
				seen[full] = true
				out.Artifacts = append(out.Artifacts, full)
			}
		}
		sort.Strings(out.Artifacts)
	}
	if err != nil && len(out.Artifacts) == 0 {
		return introspect.SessionSnapshotSummary{}, false
	}
	return out, true
}

func (s *Session) stageSessionResume(_ context.Context, ref string) (string, error) {
	if s.readOnly || s.planCtl.Planning() {
		return "", fmt.Errorf("session resume is unavailable in read-only or planning mode")
	}
	if s.liveChat == nil {
		return "", fmt.Errorf("session resume requires an active interactive chat session")
	}
	id, err := ResolveSession(s.root, ref)
	if err != nil {
		return "", err
	}
	if err := s.CanResume(id); err != nil {
		return "", err
	}
	if id == s.sessionID {
		return "already active in session " + id, nil
	}
	s.mu.Lock()
	s.stagedResumeID = id
	s.mu.Unlock()
	return fmt.Sprintf("staged recovery of %s — switching into its saved conversation and execution state now.", id), nil
}

func (s *Session) hasStagedResume() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.stagedResumeID != ""
}

func (s *Session) takeStagedResume() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	id := s.stagedResumeID
	s.stagedResumeID = ""
	return id
}

// memcodeTool dispatches the single `memcode` agent tool (see introspect.Engine.MemcodeTool).
func (s *Session) memcodeTool(ctx context.Context, input json.RawMessage) toolResult {
	text, isErr := s.introspect().MemcodeTool(ctx, input)
	return toolResult{blocks: []wire.Block{wire.TextBlock(text)}, isError: isErr}
}

// Intelligence runs a read-only memcode command for the TUI's "orient me" shortcuts.
func (s *Session) Intelligence(ctx context.Context, command, arg string) (string, bool) {
	ctx, endSleep := s.BeginSleepWork(ctx, "intelligence")
	defer endSleep()
	return s.introspect().Intelligence(ctx, command, arg)
}

// PersonalityBlurb returns a one-line greeting in the currently-set voice (best-effort).
func (s *Session) PersonalityBlurb(ctx context.Context) string {
	return s.introspect().PersonalityBlurb(ctx)
}

// ArchDoc renders the repo's architecture diagrams verbatim from its docs (deterministic).
func (s *Session) ArchDoc() string { return s.introspect().ArchDoc() }

// planIntentTimeout keeps the ambiguity resolver tight — it sits on the interactive
// composer path, and its fail-open answer (false) just runs an ordinary turn.
const planIntentTimeout = 8 * time.Second

// recordPlanIntentTool forces the yes/no as schema-constrained tool_use input — replaces
// the old strings.Contains scrape of prose JSON.
var recordPlanIntentTool = wire.ToolDef{
	Name:        "record_plan_intent",
	Description: "Record whether the user is asking for an implementation PLAN to be drafted before any work. Call exactly once.",
	InputSchema: map[string]any{
		"type": "object",
		"properties": map[string]any{
			"plan": map[string]any{"type": "boolean"},
		},
		"required": []string{"plan"},
	},
}

// ClassifyPlanIntent resolves the AMBIGUOUS middle of plan-request detection — the
// front-end's deterministic heuristic handles clear yes/no and only escalates here when
// "plan" is present but the intent is unclear. Lives on Session (not the introspect
// Engine) so it rides the shared judge plumbing (traced, failure-counted). Best-effort:
// any error/timeout/parse miss → false, so ambiguity never hijacks an ordinary turn
// into plan mode.
func (s *Session) ClassifyPlanIntent(ctx context.Context, text string) bool {
	var out struct {
		Plan bool `json:"plan"`
	}
	if s.classifyToolCall(ctx, "plan_intent", recordPlanIntentTool, s.redactor.Redact(text), planIntentTimeout, &out) != nil {
		return false
	}
	return out.Plan
}
