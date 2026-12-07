package provider

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/memcode-ai/memcode/internal/wire"

	"github.com/memcode-ai/memcode/internal/providers/provcore"
)

// Concurrent agents on one exhausted credential: the first refusal publishes
// the provider's reset to the shared gate, and every other agent bound to the
// same credential is refused LOCALLY (FromGate) until then — the provider sees
// one request, not one per agent. The binding (model, source) is untouched.
func TestUsageGateSharesExhaustedCredential(t *testing.T) {
	ResetUsageGate()
	t.Cleanup(ResetUsageGate)
	reset := time.Now().Add(2 * time.Hour).Truncate(time.Second)
	anth := &fakeVendor{status: 429, errBody: fmt.Sprintf(`{"error":{"type":"usage_limit_reached","resets_at":%d,"limit_window_minutes":300}}`, reset.Unix())}
	srv := anth.serve()
	defer srv.Close()
	l := lazyWith(nil, []credSource{sourceFor(t, "anthropic", "claude-sub", "claude-sonnet-5", srv.URL, nil)})
	b, err := l.NewExecutionBinding("sonnet", "claude-sub")
	if err != nil {
		t.Fatal(err)
	}
	r := req("sonnet")
	r.Binding = &b

	_, err = l.Complete(context.Background(), r)
	var first *ErrQuotaExhausted
	if !errors.As(err, &first) || first.FromGate || first.Class != provcore.ClassUsageLimit || !first.ResetAt.Equal(reset) || !first.Suspendable() {
		t.Fatalf("first refusal: %#v", err)
	}

	var wg sync.WaitGroup
	errs := make([]error, 5)
	for i := range errs {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			rr := req("sonnet")
			bb := b
			rr.Binding = &bb
			_, errs[i] = l.Complete(context.Background(), rr)
		}(i)
	}
	wg.Wait()
	for i, e := range errs {
		var exh *ErrQuotaExhausted
		if !errors.As(e, &exh) || !exh.FromGate || !exh.ResetAt.Equal(reset) {
			t.Fatalf("agent %d: %v, want a local gate refusal with the shared reset", i, e)
		}
	}
	anth.mu.Lock()
	n := len(anth.models)
	anth.mu.Unlock()
	if n != 1 {
		t.Fatalf("provider saw %d requests, want 1 (agents must not hammer an exhausted credential)", n)
	}

	// After the reset the gate lifts by itself and the provider is asked again.
	prev := timeNow
	timeNow = func() time.Time { return reset.Add(time.Second) }
	defer func() { timeNow = prev }()
	anth.mu.Lock()
	anth.status = 0
	anth.mu.Unlock()
	if _, err := l.Complete(context.Background(), r); err != nil {
		t.Fatalf("after reset: %v", err)
	}
}

// The gate persists across processes when a directory is configured.
func TestUsageGatePersistsAcrossProcesses(t *testing.T) {
	ResetUsageGate()
	t.Cleanup(ResetUsageGate)
	UsageGateDir = t.TempDir()
	t.Cleanup(func() { UsageGateDir = "" })
	reset := time.Now().Add(time.Hour)
	exh := &ErrQuotaExhausted{Source: SourceInfo{Name: "codex"}, Class: provcore.ClassUsageLimit, ResetAt: reset, Key: "codex|cred|acct"}
	gate.record(exh)
	ResetUsageGate() // a fresh process: nothing in memory
	e, ok := gate.lookup("codex|cred|acct", time.Now())
	if !ok || !e.ResetAt.Equal(reset) {
		t.Fatalf("persisted entry not visible to a new process: %+v ok=%v", e, ok)
	}
}

// A limit with no reset time is never published: nothing knows when it ends.
func TestUsageGateIgnoresLimitWithoutReset(t *testing.T) {
	ResetUsageGate()
	t.Cleanup(ResetUsageGate)
	gate.record(&ErrQuotaExhausted{Class: provcore.ClassCreditsExhausted, Key: "k"})
	if _, ok := gate.lookup("k", time.Now()); ok {
		t.Fatal("a reset-less limit was gated")
	}
}

// The notice is one Claude Code style line.
func TestQuotaNotice(t *testing.T) {
	loc, err := time.LoadLocation("Asia/Saigon")
	if err != nil {
		t.Skip("tzdata unavailable")
	}
	now := time.Date(2026, 12, 7, 10, 0, 0, 0, loc)
	prev := timeNow
	timeNow = func() time.Time { return now }
	defer func() { timeNow = prev }()
	exh := &ErrQuotaExhausted{Source: SourceInfo{Name: "claude-sub", Kind: "sub"}, Class: provcore.ClassUsageLimit,
		Window: "5-hour", ResetAt: time.Date(2026, 12, 7, 15, 40, 0, 0, loc), Credits: "out of usage credits"}
	want := "You've hit your 5-hour limit · resets 3:40pm (Asia/Saigon) · out of usage credits"
	if got := exh.Notice(loc); got != want {
		t.Fatalf("got  %q\nwant %q", got, want)
	}
	noReset := &ErrQuotaExhausted{Source: SourceInfo{Name: "codex", Kind: "sub"}, Class: provcore.ClassCreditsExhausted}
	if got := noReset.Notice(loc); got != "Your codex subscription is out of usage credits · no reset time reported" || noReset.Suspendable() {
		t.Fatalf("no-reset notice %q suspendable=%v", got, noReset.Suspendable())
	}
}

// A replaced credential is a different credential: a limit recorded for the
// old key does not hold the new one (and nothing ever switches to another
// credential on its own).
func TestUsageGateCredentialReplacement(t *testing.T) {
	ResetUsageGate()
	t.Cleanup(ResetUsageGate)
	old := &wire.ExecutionBinding{Source: "ownkey:openai", Credential: "fp-old", Model: "terra"}
	gate.record(&ErrQuotaExhausted{Class: provcore.ClassUsageLimit, ResetAt: time.Now().Add(time.Hour), Key: gateKey(old, "terra", false)})
	if _, held := gate.hold(old); !held {
		t.Fatal("old credential must be held")
	}
	replaced := *old
	replaced.Credential = "fp-new"
	if _, held := gate.hold(&replaced); held {
		t.Fatal("a replaced credential must not inherit the old key's limit")
	}
}

// Persisted gate state is written atomically, owner-only, and carries no
// credential material — only the reset, the class and the source's name.
func TestUsageGateFileHasNoCredentials(t *testing.T) {
	ResetUsageGate()
	t.Cleanup(ResetUsageGate)
	UsageGateDir = t.TempDir()
	t.Cleanup(func() { UsageGateDir = "" })
	b := &wire.ExecutionBinding{Source: "claude-sub", Credential: "claude-sub", Account: "acct-123", Model: "sonnet"}
	key := gateKey(b, "sonnet", false)
	gate.record(&ErrQuotaExhausted{Source: SourceInfo{Vendor: "anthropic", Name: "claude-sub", Kind: "sub"},
		Class: provcore.ClassUsageLimit, ResetAt: time.Now().Add(time.Hour), Key: key, Err: errors.New("Bearer sk-ant-oat-SECRET")})
	p := gateFile(key)
	info, err := os.Stat(p)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Errorf("gate file mode %v, want 0600", info.Mode().Perm())
	}
	data, _ := os.ReadFile(p)
	for _, secret := range []string{"SECRET", "Bearer", "acct-123", key} {
		if strings.Contains(string(data), secret) {
			t.Errorf("gate file exposes %q: %s", secret, data)
		}
	}
	if matches, _ := filepath.Glob(filepath.Join(UsageGateDir, "*.tmp*")); len(matches) != 0 {
		t.Errorf("non-atomic leftovers: %v", matches)
	}
}
