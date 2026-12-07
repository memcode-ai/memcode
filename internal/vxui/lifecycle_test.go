package vxui

import (
	"context"
	"io"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	vaxis "github.com/memcode-ai/vaxis"
	"github.com/memcode-ai/vaxis/ui"

	"github.com/memcode-ai/memcode/internal/agent/permissions"
	"github.com/memcode-ai/memcode/internal/agent/runtime"
	"github.com/memcode-ai/memcode/internal/llm"
	"github.com/memcode-ai/memcode/internal/provider"
	"github.com/memcode-ai/memcode/internal/providers/provcore"
	"github.com/memcode-ai/memcode/internal/store"
	"github.com/memcode-ai/memcode/internal/theme"
	"github.com/memcode-ai/memcode/internal/wire"
)

// lifecycleProvider answers each call with the next scripted result.
type lifecycleProvider struct {
	fakeProvider
	mu    sync.Mutex
	steps []func() (wire.Response, error)
	calls int
}

func (p *lifecycleProvider) Complete(_ context.Context, r wire.Request) (wire.Response, error) {
	p.mu.Lock()
	i := p.calls
	p.calls++
	p.mu.Unlock()
	if i < len(p.steps) {
		return p.steps[i]()
	}
	return wire.Response{StopReason: "end_turn", Blocks: []wire.Block{wire.TextBlock("ACKTOKEN")}}, nil
}

func lifecycleRunner(t *testing.T, prov *lifecycleProvider) (*appState, *runtime.Session, *recBackend, *ui.Runner) {
	t.Helper()
	theme.Set("aurora")
	st, err := store.Open(context.Background(), filepath.Join(t.TempDir(), "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	sess := runtime.New(st, llm.NewRunner(prov), t.TempDir(), "fake-model", permissions.ModeAuto, io.Discard)
	t.Cleanup(func() { sess.EndChat(context.Background()) })
	var s *appState
	root := &stateCapture{appWidget: appWidget{ctx: context.Background(), sess: sess, themeName: "aurora"}, state: &s}
	app := ui.NewApp(root, ui.WithDynamicPrimaryScreen(), ui.WithTheme(uiTheme(theme.Active().Palette)))
	be := &recBackend{ev: make(chan ui.Event)}
	runner := ui.NewRunner(app, be, nil)
	now := time.Now()
	runner.Start(now)
	_ = runner.HandleFrame(now)
	return s, sess, be, runner
}

func statusText(s *appState) string {
	rt, _ := s.statusRow().(ui.RichText)
	var b strings.Builder
	for _, sp := range rt.Spans {
		b.WriteString(sp.Text)
	}
	return b.String()
}

func pumpLifecycle(t *testing.T, be *recBackend, runner *ui.Runner, cond func() bool) {
	t.Helper()
	for i := 0; i < 500; i++ {
		be.drain()
		_ = runner.HandleFrame(time.Now())
		if cond() {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal("condition never met")
}

func submitLine(runner *ui.Runner, text string) {
	now := time.Now()
	for _, r := range text {
		runner.HandleEvent(vaxis.Key{Text: string(r), Keycode: r}, now)
	}
	runner.HandleEvent(vaxis.Key{Keycode: vaxis.KeyEnter}, now)
}

// Every way a turn ends — completed, failed, cancelled while suspended on a
// usage limit — clears the Thinking indicator and returns the UI to idle,
// recording the real terminal state. While suspended, the status row shows the
// reset (not "Thinking…").
func TestTurnEndStatesClearThinking(t *testing.T) {
	// Completed.
	s, _, be, runner := lifecycleRunner(t, &lifecycleProvider{})
	submitLine(runner, "hi")
	pumpLifecycle(t, be, runner, func() bool { return !s.busy() && s.lastResult.State != "" })
	if s.lastResult.State != runtime.TxCompleted || !strings.Contains(statusText(s), "idle") {
		t.Fatalf("completed: state=%v status=%q", s.lastResult.State, statusText(s))
	}

	// Failed: a credit wall with no reset is consumed as one line → TxFailed.
	credits := &provider.ErrQuotaExhausted{Source: provider.SourceInfo{Name: "codex", Kind: "sub"}, Class: provcore.ClassCreditsExhausted, Status: 429}
	s, _, be, runner = lifecycleRunner(t, &lifecycleProvider{steps: []func() (wire.Response, error){
		func() (wire.Response, error) { return wire.Response{}, credits },
	}})
	submitLine(runner, "hi")
	pumpLifecycle(t, be, runner, func() bool { return !s.busy() && s.lastResult.State != "" })
	if s.lastResult.State != runtime.TxFailed || !strings.Contains(statusText(s), "idle") {
		t.Fatalf("failed: state=%v status=%q", s.lastResult.State, statusText(s))
	}

	// Suspended, then cancelled with Esc.
	never := make(chan time.Time)
	restore := runtime.SetUsageClock(time.Now, func(time.Duration) <-chan time.Time { return never })
	defer restore()
	limit := &provider.ErrQuotaExhausted{Source: provider.SourceInfo{Name: "claude-sub", Kind: "sub"}, Class: provcore.ClassUsageLimit,
		Window: "5-hour", ResetAt: time.Now().Add(2 * time.Hour), Status: 429}
	s, sess, be, runner := lifecycleRunner(t, &lifecycleProvider{steps: []func() (wire.Response, error){
		func() (wire.Response, error) { return wire.Response{}, limit },
	}})
	submitLine(runner, "hi")
	pumpLifecycle(t, be, runner, func() bool { _, sus := sess.Suspended(); return sus })
	if st := statusText(s); !strings.Contains(st, "Waiting for usage limit reset") || strings.Contains(st, "Thinking") {
		t.Fatalf("suspended status row = %q", st)
	}
	if !strings.Contains(be.recorded(), "hit your 5-hour limit") {
		t.Fatalf("usage-limit notice missing:\n%s", be.recorded())
	}
	runner.HandleEvent(vaxis.Key{Keycode: vaxis.KeyEsc}, time.Now())
	pumpLifecycle(t, be, runner, func() bool { return !s.busy() && s.lastResult.State != "" })
	if s.lastResult.State != runtime.TxCancelled || !strings.Contains(statusText(s), "idle") {
		t.Fatalf("cancelled: state=%v status=%q", s.lastResult.State, statusText(s))
	}
	if _, sus := sess.Suspended(); sus {
		t.Fatal("suspension still reported after cancel")
	}
}
