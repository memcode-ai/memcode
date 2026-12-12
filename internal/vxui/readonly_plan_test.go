package vxui

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/memcode-ai/memcode/internal/agent/permissions"
)

// labelsOf extracts the plain labels from a planOptions() result, for assertion convenience.
func labelsOf(opts []choice) []string {
	out := make([]string, len(opts))
	for i, o := range opts {
		out[i] = o.label
	}
	return out
}

func containsLabel(labels []string, want string) bool {
	for _, l := range labels {
		if l == want {
			return true
		}
	}
	return false
}

func mustOpts(as *appState) []choice {
	opts, _ := as.planOptions()
	return opts
}

// TestPlanOptionsReadOnly verifies that Read Only is never lifted or escalated
// through plan approval: the selector approves the plan while keeping Read Only active.
func TestPlanOptionsReadOnly(t *testing.T) {
	as, sess, _, _ := newRecRunnerCapture(t)
	sess.EnterPlan(context.Background())
	sess.SetReadOnlyChat(true)

	as.planCommitAsk = false
	labels := labelsOf(mustOpts(as))
	if !containsLabel(labels, "Approve plan (Read Only stays active)") {
		t.Errorf("Read Only plan selector missing explicit Read Only approval row, got %v", labels)
	}
	if containsLabel(labels, "Execute in Auto") {
		t.Errorf("Read Only plan selector must not offer automatic permission escalation, got %v", labels)
	}

	// Outside Read Only: plain "Execute" (clean tree) or commit-gate variants (dirty tree).
	sess.SetReadOnlyChat(false)
	as.planCommitAsk = false
	labels = labelsOf(mustOpts(as))
	if !containsLabel(labels, "Execute") {
		t.Errorf("outside Read Only, plain \"Execute\" must be offered, got %v", labels)
	}
	as.planCommitAsk = true
	labels = labelsOf(mustOpts(as))
	for _, want := range []string{"Commit first, then execute", "Execute without committing"} {
		if !containsLabel(labels, want) {
			t.Errorf("dirty tree outside Read Only: missing %q, got %v", want, labels)
		}
	}
}

// TestPlanApprovalPreservesPermissionModesAndReadOnly verifies that entering,
// approving, or cancelling a plan preserves Ask, Auto, AllowAll, and Read Only.
func TestPlanApprovalPreservesPermissionModesAndReadOnly(t *testing.T) {
	for _, mode := range []permissions.Mode{permissions.ModeAsk, permissions.ModeAuto, permissions.ModeAllowAll} {
		t.Run(string(mode), func(t *testing.T) {
			as, sess, be, runner := newRecRunnerCapture(t)
			now := time.Now()
			as.setMode(mode)
			as.planStart("do a thing", false)
			waitFor(t, be, runner, now, func() bool { return sess.PlanPresentable() && !as.busy() })
			if got := sess.Mode(); got != mode {
				t.Fatalf("entering/drafting plan changed Mode() = %v, want %v", got, mode)
			}
			as.planExecute()
			waitFor(t, be, runner, now, func() bool { return !as.busy() })
			if got := sess.Mode(); got != mode {
				t.Fatalf("approving plan changed Mode() = %v, want %v", got, mode)
			}
			if strings.Contains(be.recorded(), "yolo") {
				t.Errorf("plan flow emitted stale yolo wording: %s", be.recorded())
			}
		})
	}

	t.Run("read-only", func(t *testing.T) {
		as, sess, be, runner := newRecRunnerCapture(t)
		now := time.Now()
		as.setMode(permissions.ModeAsk)
		sess.SetReadOnlyChat(true)
		as.planStart("do a thing", false)
		waitFor(t, be, runner, now, func() bool { return sess.PlanPresentable() && !as.busy() })

		as.planExecute()

		if !sess.ReadOnlyChat() {
			t.Error("plan approval must NOT lift Read Only")
		}
		if got := sess.Mode(); got != permissions.ModeAsk {
			t.Errorf("Mode() = %v, want %v", got, permissions.ModeAsk)
		}
		if !sess.IsApplying() {
			t.Error("plan approval under Read Only must still pin the approved contract")
		}
		if !strings.Contains(be.recorded(), "Read Only remains active") {
			t.Errorf("expected explicit Read Only notice on approval, got: %s", be.recorded())
		}
	})
}

// TestAutoApproveFromReadOnlyKeepsReadOnlyAndAvoidsYoloWording verifies /yolo
// auto-approves the plan without lifting Read Only, escalating Mode, or printing
// "entering yolo mode".
func TestAutoApproveFromReadOnlyKeepsReadOnlyAndAvoidsYoloWording(t *testing.T) {
	as, sess, be, runner := newRecRunnerCapture(t)
	now := time.Now()
	as.setMode(permissions.ModeAsk)
	sess.SetReadOnlyChat(true)

	as.planStart("do a thing", true)

	waitFor(t, be, runner, now, func() bool {
		return strings.Contains(be.recorded(), "Read Only remains active") && !as.busy()
	})
	if !sess.ReadOnlyChat() {
		t.Error("auto-approval must NOT clear chatReadOnly")
	}
	if got := sess.Mode(); got != permissions.ModeAsk {
		t.Errorf("auto-approval must NOT escalate Mode(), got %v", got)
	}
	if !sess.IsApplying() {
		t.Error("auto-approval must pin the approved plan contract")
	}
	if strings.Contains(be.recorded(), "entering yolo mode") {
		t.Errorf("must not print stale 'entering yolo mode', got: %s", be.recorded())
	}
	if !strings.Contains(be.recorded(), "entering plan mode (auto-approve)") {
		t.Errorf("expected 'entering plan mode (auto-approve)', got: %s", be.recorded())
	}
}
