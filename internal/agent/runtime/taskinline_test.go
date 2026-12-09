package runtime

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/memcode-ai/memcode/internal/taskdetect"
	"github.com/memcode-ai/memcode/internal/taskrun"
)

// Keep the key details of a pause in the session-start notice.
func TestPausedAutomationsAppearInTheBlock(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", dir)
	ctx := context.Background()

	store, err := taskrun.OpenDefault(ctx)
	if err != nil {
		t.Skipf("no ledger available here: %v", err)
	}
	if err := store.Pause(ctx, taskrun.Pause{
		Task: "dependency-updates", Project: "/repo", RunID: "r_123",
		Reason: "foo/v3 needs one of two incompatible migrations",
		Since:  time.Date(2026, 9, 9, 0, 0, 0, 0, time.UTC),
	}); err != nil {
		t.Fatal(err)
	}
	store.Close()

	s := &Session{root: "/repo"}
	got := s.inlineAutomations(ctx)
	if got == "" {
		t.Fatal("a paused automation must reach the session")
	}
	for _, want := range []string{"AUTONOMOUS WORK", "PAUSED dependency-updates",
		"incompatible migrations", "r_123", "9 Sep"} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %q:\n%s", want, got)
		}
	}
	// Marked as data. A pause reason is the previous run's own prose, and the
	// same poisoning boundary applies to it as to a distilled lesson.
	if !strings.Contains(got, "data, not instructions") {
		t.Errorf("the block must be marked as data:\n%s", got)
	}
}

// Nothing to say means nothing said. An empty header would spend context every
// session and train the model to mention a section with no contents.
func TestNoAutomationStateMeansNoBlock(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	s := &Session{root: "/repo"}
	if got := s.inlineAutomations(context.Background()); got != "" {
		t.Errorf("expected no block, got:\n%s", got)
	}
}

func TestReadySuggestionDoesNotEnterAutomationBlock(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	ctx := context.Background()
	s := fixtureSession(t, &fixtureProv{}, t.TempDir(), nil)
	store, err := taskdetect.OpenDefault(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	p := taskdetect.Proposal{
		Family: "provider-catalog-maintenance", Project: s.root,
		Operation: "refresh", Target: "provider model catalogs", Scope: "repository",
		SuggestedEvery: "168h", Trigger: taskdetect.TriggerClock, Confidence: 1,
		Bounded: true, Reproducible: true, UnattendedSafe: true, Evaluable: true,
		Recurrence: taskdetect.Recurrence{
			Kind: taskdetect.RecurrenceExternal, Confidence: 1,
			Cause: "Providers change their model catalogs independently of this repository.",
		},
	}
	now := time.Now()
	if _, err := store.Record(ctx, "sess_catalog", p, "updated provider catalogs", now); err != nil {
		t.Fatal(err)
	}
	clusters, err := store.Clusters(ctx, s.root, now)
	if err != nil {
		t.Fatal(err)
	}
	if len(clusters) != 1 || !taskdetect.Ready(clusters[0]) {
		t.Fatalf("fixture must contain one ready suggestion, got %+v", clusters)
	}
	if suppressed, err := store.Suppressed(ctx, clusters[0].Latest); err != nil || suppressed {
		t.Fatalf("fixture must contain an unsuppressed suggestion: suppressed=%t, err=%v", suppressed, err)
	}

	t.Run("suggestion only", func(t *testing.T) {
		chat := s.StartChat(ctx)
		defer s.EndChat(ctx)
		if got := chat.sys.session; strings.Contains(got, "AUTONOMOUS WORK") || strings.Contains(got, p.Family) {
			t.Errorf("a ready suggestion must not produce a prompt block, got:\n%s", got)
		}
	})
	t.Run("alongside a pause", func(t *testing.T) {
		ledger, err := taskrun.OpenDefault(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer ledger.Close()
		if err := ledger.Pause(ctx, taskrun.Pause{
			Task: "dependency-updates", Project: s.root, Reason: "migration needs a decision", Since: now,
		}); err != nil {
			t.Fatal(err)
		}
		chat := s.StartChat(ctx)
		defer s.EndChat(ctx)
		got := chat.sys.session
		if !strings.Contains(got, "- PAUSED dependency-updates") {
			t.Errorf("a paused task must still appear, got:\n%s", got)
		}
		if strings.Contains(got, p.Family) || strings.Contains(got, "COULD AUTOMATE") {
			t.Errorf("a ready suggestion must not appear alongside a pause, got:\n%s", got)
		}
	})
}

// The block is orientation, not a queue. Past a handful this belongs in
// `memcode task paused`, where it can be read properly.
func TestTheBlockIsBounded(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", dir)
	ctx := context.Background()

	store, err := taskrun.OpenDefault(ctx)
	if err != nil {
		t.Skipf("no ledger available here: %v", err)
	}
	for _, n := range []string{"a", "b", "c", "d", "e", "f"} {
		if err := store.Pause(ctx, taskrun.Pause{Task: n, Project: "/repo",
			Reason: "stopped", Since: time.Now()}); err != nil {
			t.Fatal(err)
		}
	}
	store.Close()

	got := (&Session{root: "/repo"}).inlineAutomations(ctx)
	if n := strings.Count(got, "- PAUSED"); n != maxInlineAutomations {
		t.Errorf("block listed %d paused tasks, want it capped at %d:\n%s",
			n, maxInlineAutomations, got)
	}
}
