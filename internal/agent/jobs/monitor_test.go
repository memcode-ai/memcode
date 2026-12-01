package jobs

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

func TestMonitorFiniteWatchDedupAndRawLog(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("unix shell fixture")
	}
	reg := New()
	defer reg.KillAll()

	logFile := filepath.Join(t.TempDir(), "monitors", "001-gh-release.log")
	wakeCh := make(chan struct{}, 8)

	// Simulate polling a GitHub Actions release workflow: repeated "in_progress" lines
	// should deduplicate, blank lines & stderr stay in raw log only, and exit 0 finishes.
	script := `
echo "release=queued"
echo ""
echo "release=in_progress"
echo "release=in_progress"
echo "release=in_progress"
echo "rate-limit header debug" >&2
echo "release=completed:success assets=7"
`
	v, err := StartMonitor(reg, context.Background(), MonitorConfig{
		Command:     script,
		Cwd:         t.TempDir(),
		Description: "Watch v0.56.20 release workflow",
		Timeout:     5 * time.Second,
		LogPath:     logFile,
		DedupWindow: 10 * time.Second,
		RateMinGap:  -1,
		OnWake: func() {
			select {
			case wakeCh <- struct{}{}:
			default:
			}
		},
	})
	if err != nil {
		t.Fatalf("StartMonitor: %v", err)
	}
	if reg.Running() != 0 {
		t.Fatalf("monitors must not inflate shell Running() count, got %d", reg.Running())
	}

	// Wait for completion.
	deadline := time.After(4 * time.Second)
	var allEvents []string
	var sawDone bool
	var totalDupes int
	for !sawDone {
		select {
		case <-wakeCh:
		case <-time.After(30 * time.Millisecond):
		case <-deadline:
			t.Fatal("timed out waiting for finite monitor to finish")
		}
		for _, b := range reg.DrainMonitorBatches() {
			allEvents = append(allEvents, b.Events...)
			totalDupes += b.SuppressedDupes
			if b.Done {
				sawDone = true
				if b.Status != Exited || b.Exit != 0 {
					t.Fatalf("expected clean Exited(0), got status=%s exit=%d note=%q", b.Status, b.Exit, b.TerminalNote)
				}
			}
		}
	}

	// Only the 3 unique transitions should surface as events; 2 duplicate "in_progress" suppressed!
	want := []string{"release=queued", "release=in_progress", "release=completed:success assets=7"}
	if strings.Join(allEvents, "|") != strings.Join(want, "|") {
		t.Fatalf("events = %#v, want %#v", allEvents, want)
	}
	if totalDupes != 2 {
		t.Fatalf("suppressedDupes = %d, want 2", totalDupes)
	}

	// A second drain returns nothing (exact-once cursor).
	if extra := reg.DrainMonitorBatches(); len(extra) != 0 {
		t.Fatalf("expected empty drain after completion, got %+v", extra)
	}

	// Raw 0600 log preserves ALL lines including duplicates and stderr!
	fi, err := os.Stat(logFile)
	if err != nil {
		t.Fatalf("stat raw log: %v", err)
	}
	if perm := fi.Mode().Perm(); perm != 0o600 {
		t.Fatalf("monitor log perm = %o, want 0600", perm)
	}
	raw, _ := os.ReadFile(logFile)
	if strings.Count(string(raw), "release=in_progress") != 3 || !strings.Contains(string(raw), "rate-limit header debug") {
		t.Fatalf("raw log did not preserve full unfiltered output:\n%s", raw)
	}
	if tail, ok := reg.Tail(v.ID, 5); !ok || !strings.Contains(tail, "completed:success") {
		t.Fatalf("Tail(%d) = %q (ok=%v)", v.ID, tail, ok)
	}
}

func TestMonitorBackpressureRateLimitingAndFloodProtection(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("unix shell fixture")
	}
	reg := New()
	defer reg.KillAll()

	var wakes atomic.Int32
	// Emit 120 unique lines rapidly with MaxQueue=16 and RateMinGap=200ms (burst=3).
	_, err := StartMonitor(reg, context.Background(), MonitorConfig{
		Command:     `i=1; while [ $i -le 120 ]; do echo "event_$i"; i=$((i+1)); done`,
		Cwd:         t.TempDir(),
		Description: "Burst stream",
		Timeout:     5 * time.Second,
		MaxQueue:    16,
		DedupWindow: -1,
		RateMinGap:  200 * time.Millisecond,
		Burst:       3,
		OnWake:      func() { wakes.Add(1) },
	})
	if err != nil {
		t.Fatal(err)
	}

	deadline := time.Now().Add(4 * time.Second)
	for reg.RunningMonitors() > 0 && time.Now().Before(deadline) {
		time.Sleep(15 * time.Millisecond)
	}

	batches := reg.DrainMonitorBatches()
	if len(batches) != 1 {
		t.Fatalf("expected 1 coalesced batch, got %d", len(batches))
	}
	b := batches[0]
	if len(b.Events) > 16 || b.Coalesced != 120-16 {
		t.Fatalf("backpressure failed: events=%d coalesced=%d (want <=16 events, 104 coalesced)", len(b.Events), b.Coalesced)
	}
	// Rate limiter must have throttled 120 lines down to a handful of wake signals (burst 3 + finish).
	if w := wakes.Load(); w > 8 {
		t.Fatalf("rate limiter failed: %d wakeups for 120 burst lines", w)
	}

	// Runaway flood exceeding MaxRawBytes (32 KiB in test) is stopped and reaped automatically.
	floodV, err := StartMonitor(reg, context.Background(), MonitorConfig{
		Command:     `yes "flooding_output_line_0123456789abcdef" | head -n 5000`,
		Cwd:         t.TempDir(),
		Description: "Runaway flooder",
		Timeout:     5 * time.Second,
		MaxRawBytes: 32 << 10,
	})
	if err != nil {
		t.Fatal(err)
	}
	deadline = time.Now().Add(4 * time.Second)
	for reg.RunningMonitors() > 0 && time.Now().Before(deadline) {
		time.Sleep(15 * time.Millisecond)
	}
	mv, ok := reg.GetMonitor(floodV.ID)
	if !ok || mv.Status != TimedOut {
		t.Fatalf("runaway flood monitor status = %+v, want TimedOut", mv)
	}
}

func TestMonitorTimeoutCancellationAndProcessGroupCleanup(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("unix process-group check")
	}
	reg := New()
	defer reg.KillAll()

	dir := t.TempDir()
	pidFile1 := filepath.Join(dir, "child1.pid")
	// Spawn a background child inside the monitor script to verify full process-group cleanup on timeout!
	cmdTimeout := `sleep 60 & echo $! > "` + pidFile1 + `"; echo "watching"; wait`
	v1, err := StartMonitor(reg, context.Background(), MonitorConfig{
		Command:     cmdTimeout,
		Cwd:         dir,
		Description: "Timeout watch",
		Timeout:     150 * time.Millisecond,
		RateMinGap:  -1,
	})
	if err != nil {
		t.Fatal(err)
	}

	deadline := time.Now().Add(4 * time.Second)
	for reg.RunningMonitors() > 0 && time.Now().Before(deadline) {
		time.Sleep(15 * time.Millisecond)
	}
	mv1, _ := reg.GetMonitor(v1.ID)
	if mv1.Status != TimedOut {
		t.Fatalf("expected TimedOut status, got %s", mv1.Status)
	}
	batches := reg.DrainMonitorBatches()
	if len(batches) == 0 || !batches[len(batches)-1].Done || !strings.Contains(batches[len(batches)-1].TerminalNote, "deadline") {
		t.Fatalf("expected deadline notice on timeout, got %+v", batches)
	}
	assertPIDDead(t, pidFile1)

	// Explicit Kill (cancellation) reaps child tree and emits NO post-kill batch!
	pidFile2 := filepath.Join(dir, "child2.pid")
	cmdCancel := `sleep 60 & echo $! > "` + pidFile2 + `"; sleep 60`
	v2, err := StartMonitor(reg, context.Background(), MonitorConfig{
		Command:     cmdCancel,
		Cwd:         dir,
		Description: "Cancelled watch",
		Timeout:     30 * time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}
	waitForFile(t, pidFile2)
	if !reg.Kill(v2.ID) {
		t.Fatal("Kill should return true for running monitor")
	}
	assertPIDDead(t, pidFile2)
	if postKill := reg.DrainMonitorBatches(); len(postKill) != 0 {
		t.Fatalf("cancelled monitor must not emit post-kill batches, got %+v", postKill)
	}
}

func TestWebSocketMonitorSSRFGuardAndEventStream(t *testing.T) {
	reg := New()
	defer reg.KillAll()

	// 1. Private/loopback/metadata/credentialed WebSocket URLs MUST be rejected by default!
	for _, bad := range []string{
		"ws://127.0.0.1:9999/events",
		"ws://169.254.169.254/latest/meta-data",
		"wss://user:secret@example.com/feed",
		"http://example.com/not-ws",
	} {
		if _, err := StartMonitor(reg, context.Background(), MonitorConfig{WSURL: bad}); err == nil {
			t.Fatalf("expected SSRF/validation rejection for %q", bad)
		}
	}

	// 2. Valid WebSocket stream (with test loopback opt-in) delivers text & binary placeholders.
	upgrader := websocket.Upgrader{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer c.Close()
		_ = c.WriteMessage(websocket.TextMessage, []byte("deploy:started\nenv=prod"))
		_ = c.WriteMessage(websocket.BinaryMessage, make([]byte, 64))
		_ = c.WriteControl(websocket.CloseMessage, websocket.FormatCloseMessage(websocket.CloseNormalClosure, ""), time.Now().Add(time.Second))
	}))
	defer srv.Close()

	wsURL := "ws" + strings.TrimPrefix(srv.URL, "http")
	_, err := StartMonitor(reg, context.Background(), MonitorConfig{
		WSURL:          wsURL,
		Description:    "Deploy WS feed",
		Timeout:        5 * time.Second,
		RateMinGap:     -1,
		AllowPrivateWS: true,
	})
	if err != nil {
		t.Fatalf("StartMonitor WS: %v", err)
	}

	deadline := time.Now().Add(3 * time.Second)
	for reg.RunningMonitors() > 0 && time.Now().Before(deadline) {
		time.Sleep(15 * time.Millisecond)
	}
	batches := reg.DrainMonitorBatches()
	var got []string
	for _, b := range batches {
		got = append(got, b.Events...)
	}
	if len(got) != 2 || !strings.Contains(got[0], "deploy:started") || got[1] != "[binary frame, 64 bytes]" {
		t.Fatalf("unexpected WS events: %#v", got)
	}
}

func waitForFile(t *testing.T, path string) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if b, err := os.ReadFile(path); err == nil && strings.TrimSpace(string(b)) != "" {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", path)
}

func assertPIDDead(t *testing.T, pidFile string) {
	t.Helper()
	b, err := os.ReadFile(pidFile)
	if err != nil {
		return
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(b)))
	if err != nil || pid <= 0 {
		return
	}
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		err := syscall.Kill(pid, 0)
		if errors.Is(err, syscall.ESRCH) {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("child pid %d survived monitor termination (process group leak)", pid)
}
