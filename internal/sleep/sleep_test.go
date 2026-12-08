package sleep

import (
	"context"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestParseMode(t *testing.T) {
	cases := []struct {
		raw  string
		want Mode
		ok   bool
	}{
		{"", ModeAC, true},
		{"ac", ModeAC, true},
		{"AC-only", ModeAC, true},
		{"always", ModeAlways, true},
		{"battery", ModeAlways, true},
		{"on", ModeAlways, true},
		{"true", ModeAlways, true},
		{"off", ModeOff, true},
		{"never", ModeOff, true},
		{"disabled", ModeOff, true},
		{"false", ModeOff, true},
		{"0", ModeOff, true},
		{"bogus", ModeAC, false},
	}
	for _, tc := range cases {
		got, ok := ParseMode(tc.raw)
		if got != tc.want || ok != tc.ok {
			t.Errorf("ParseMode(%q) = (%q, %v), want (%q, %v)", tc.raw, got, ok, tc.want, tc.ok)
		}
	}
}

func TestControllerSingleSharedAssertionAndNestedTransitions(t *testing.T) {
	fake := NewFakeInhibitor()
	ctrl := NewController(Options{
		Inhibitor:    fake,
		Power:        func() PowerSource { return PowerAC },
		Mode:         ModeAC,
		PollInterval: -1,
	})
	defer ctrl.Close()

	if ctrl.Active() || fake.AcquireCount() != 0 {
		t.Fatal("controller must start idle without acquiring an assertion")
	}

	// Start outer task lease, then overlap compaction, parallel tools, and subagents:
	// the single OS assertion must be acquired ONCE and preserved continuously.
	taskCtx, endTask := ctrl.BeginWork(context.Background(), "task")
	if !ctrl.Active() || fake.AcquireCount() != 1 {
		t.Fatalf("after task start: active=%v acquires=%d", ctrl.Active(), fake.AcquireCount())
	}

	_, endCompact := ctrl.BeginWork(taskCtx, "compaction")
	endCompact()
	if !ctrl.Active() || fake.AcquireCount() != 1 || fake.ReleaseCount() != 0 {
		t.Fatalf("across compaction: active=%v acquires=%d releases=%d", ctrl.Active(), fake.AcquireCount(), fake.ReleaseCount())
	}

	toolCtx1, endTool1 := ctrl.BeginWork(taskCtx, "tool:explore")
	_, endSub1 := ctrl.BeginWork(toolCtx1, "subagent")
	_, endTool2 := ctrl.BeginWork(taskCtx, "tool:read_file")
	endTool2()
	endSub1()
	endTool1()

	if !ctrl.Active() || fake.AcquireCount() != 1 || fake.ReleaseCount() != 0 || fake.MaxConcurrent() != 1 {
		t.Fatalf("across nested tools/subagents: active=%v acquires=%d releases=%d maxConc=%d",
			ctrl.Active(), fake.AcquireCount(), fake.ReleaseCount(), fake.MaxConcurrent())
	}

	// Out-of-order close: if a parent closes before a child, reparenting preserves
	// the assertion until the child also completes.
	_, endDetachedChild := ctrl.BeginWork(taskCtx, "continuation")
	endTask()
	if !ctrl.Active() || fake.ReleaseCount() != 0 {
		t.Fatalf("expected assertion preserved across continuation handoff: active=%v releases=%d", ctrl.Active(), fake.ReleaseCount())
	}
	endDetachedChild()

	if ctrl.Active() || fake.AcquireCount() != 1 || fake.ReleaseCount() != 1 {
		t.Fatalf("after all work ended: active=%v acquires=%d releases=%d", ctrl.Active(), fake.AcquireCount(), fake.ReleaseCount())
	}
}

func TestControllerUserInputWaitSoloAndConcurrent(t *testing.T) {
	fake := NewFakeInhibitor()
	ctrl := NewController(Options{
		Inhibitor:    fake,
		Power:        func() PowerSource { return PowerAC },
		Mode:         ModeAC,
		PollInterval: -1,
	})
	defer ctrl.Close()

	turnCtx, endTurn := ctrl.BeginWork(context.Background(), "turn")
	toolAskCtx, endToolAsk := ctrl.BeginWork(turnCtx, "tool:ask_user")

	// Solo wait on user input: must release immediately.
	endWait := ctrl.BeginUserWait(toolAskCtx)
	if ctrl.Active() || fake.ReleaseCount() != 1 {
		t.Fatalf("solo user-input wait must release assertion: active=%v releases=%d", ctrl.Active(), fake.ReleaseCount())
	}

	// User answers: must re-acquire immediately.
	endWait()
	if !ctrl.Active() || fake.AcquireCount() != 2 {
		t.Fatalf("resuming after user input must re-acquire: active=%v acquires=%d", ctrl.Active(), fake.AcquireCount())
	}
	endToolAsk()

	// Concurrent work: branch A waits on user input while branch B (e.g. parallel
	// scout or background monitor) is still actively executing.
	branchA, endA := ctrl.BeginWork(turnCtx, "tool:approve")
	_, endB := ctrl.BeginWork(turnCtx, "tool:explore")

	endWaitA := ctrl.BeginUserWait(branchA)
	if !ctrl.Active() || fake.ReleaseCount() != 1 {
		t.Fatalf("assertion must remain active while concurrent branch B is working: active=%v releases=%d", ctrl.Active(), fake.ReleaseCount())
	}

	// Branch B finishes while branch A is STILL waiting for user approval -> now
	// the session is waiting solely on user input and must release immediately.
	endB()
	if ctrl.Active() || fake.ReleaseCount() != 2 {
		t.Fatalf("once concurrent work finishes, waiting branch A must release assertion: active=%v releases=%d", ctrl.Active(), fake.ReleaseCount())
	}

	// User approves branch A -> re-acquires.
	endWaitA()
	if !ctrl.Active() || fake.AcquireCount() != 3 {
		t.Fatalf("approval completion must re-acquire: active=%v acquires=%d", ctrl.Active(), fake.AcquireCount())
	}
	endA()
	endTurn()
	if ctrl.Active() {
		t.Fatal("expected inactive after turn ended")
	}
}

func TestControllerPowerModesAndDynamicBatteryTransitions(t *testing.T) {
	fake := NewFakeInhibitor()
	var power atomic.Int32
	power.Store(int32(PowerBattery))

	ctrl := NewController(Options{
		Inhibitor:    fake,
		Power:        func() PowerSource { return PowerSource(power.Load()) },
		Mode:         ModeAC,
		PollInterval: 20 * time.Millisecond,
	})
	defer ctrl.Close()

	// Default AC mode on battery: must NOT acquire.
	_, endWork := ctrl.BeginWork(context.Background(), "task")
	if ctrl.Active() || fake.AcquireCount() != 0 {
		t.Fatalf("AC mode on battery must not inhibit sleep: active=%v acquires=%d", ctrl.Active(), fake.AcquireCount())
	}

	// Plugging into AC mid-task automatically acquires via power polling.
	power.Store(int32(PowerAC))
	deadline := time.Now().Add(500 * time.Millisecond)
	for !ctrl.Active() && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if !ctrl.Active() || fake.AcquireCount() != 1 {
		t.Fatalf("plugging into AC mid-task should acquire assertion: active=%v acquires=%d", ctrl.Active(), fake.AcquireCount())
	}

	// Unplugging back to battery mid-task automatically releases. The poller
	// clears the hold under the lock and calls Release just after unlocking, so
	// wait for the release itself, not only for Active to drop.
	power.Store(int32(PowerBattery))
	deadline = time.Now().Add(500 * time.Millisecond)
	for (ctrl.Active() || fake.ReleaseCount() < 1) && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if ctrl.Active() || fake.ReleaseCount() != 1 {
		t.Fatalf("unplugging to battery in AC mode should release assertion: active=%v releases=%d", ctrl.Active(), fake.ReleaseCount())
	}

	// Explicit battery-enabled mode ("always") acquires even on battery.
	ctrl.SetMode(ModeAlways)
	if !ctrl.Active() || fake.AcquireCount() != 2 {
		t.Fatalf("ModeAlways on battery must acquire: active=%v acquires=%d", ctrl.Active(), fake.AcquireCount())
	}

	// Explicit disable setting ("off") releases immediately even while work is active.
	ctrl.SetMode(ModeOff)
	if ctrl.Active() || fake.ReleaseCount() != 2 {
		t.Fatalf("ModeOff must release immediately: active=%v releases=%d", ctrl.Active(), fake.ReleaseCount())
	}

	endWork()
}

func TestControllerUnsupportedPlatformAndUnexpectedExit(t *testing.T) {
	fake := NewFakeInhibitor()
	fake.SetError(ErrUnsupported)

	var transitions []bool
	var mu sync.Mutex
	ctrl := NewController(Options{
		Inhibitor:    fake,
		Power:        func() PowerSource { return PowerUnknown }, // desktop without battery
		Mode:         ModeAC,
		PollInterval: -1,
		OnChange: func(active bool) {
			mu.Lock()
			transitions = append(transitions, active)
			mu.Unlock()
		},
	})
	defer ctrl.Close()

	// Unsupported platform degrades gracefully with no error or false positive status.
	_, end1 := ctrl.BeginWork(context.Background(), "task")
	if ctrl.Active() {
		t.Fatal("unsupported inhibitor must report Active() == false")
	}
	end1()

	// Enable backend, acquire, then simulate unexpected helper process crash.
	fake.SetError(nil)
	_, end2 := ctrl.BeginWork(context.Background(), "task2")
	if !ctrl.Active() {
		t.Fatal("expected Active() == true")
	}
	fake.SimulateUnexpectedExit()
	deadline := time.Now().Add(500 * time.Millisecond)
	for ctrl.Active() && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if ctrl.Active() {
		t.Fatal("Active() must clear when underlying helper exits unexpectedly")
	}
	end2()

	// Next task cleanly re-acquires.
	_, end3 := ctrl.BeginWork(context.Background(), "task3")
	if !ctrl.Active() {
		t.Fatal("subsequent task after helper exit should re-acquire")
	}
	end3()

	mu.Lock()
	got := append([]bool(nil), transitions...)
	mu.Unlock()
	want := []bool{true, false, true, false}
	if len(got) != len(want) {
		t.Fatalf("OnChange transitions = %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("OnChange[%d] = %v, want %v (full=%v)", i, got[i], want[i], got)
		}
	}
}

func TestControllerConcurrentStressSingleInhibitor(t *testing.T) {
	fake := NewFakeInhibitor()
	ctrl := NewController(Options{
		Inhibitor:    fake,
		Power:        func() PowerSource { return PowerAC },
		Mode:         ModeAC,
		PollInterval: -1,
	})
	defer ctrl.Close()

	var wg sync.WaitGroup
	for g := 0; g < 24; g++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for i := 0; i < 40; i++ {
				ctx, end := ctrl.BeginWork(context.Background(), "worker")
				if i%3 == 0 {
					subCtx, endSub := ctrl.BeginWork(ctx, "sub")
					if i%6 == 0 {
						endWait := ctrl.BeginUserWait(subCtx)
						endWait()
					}
					endSub()
				}
				if i%5 == 0 {
					_, endRoot := ctrl.BeginRootWork(ctx, "monitor")
					endRoot()
				}
				end()
			}
		}(g)
	}
	wg.Wait()

	if ctrl.Active() {
		t.Fatal("controller must be idle after all concurrent workers finish")
	}
	if fake.MaxConcurrent() > 1 {
		t.Fatalf("MaxConcurrent = %d, want <= 1 (single shared inhibitor violated)", fake.MaxConcurrent())
	}
	if fake.AcquireCount() != fake.ReleaseCount() {
		t.Fatalf("AcquireCount=%d != ReleaseCount=%d", fake.AcquireCount(), fake.ReleaseCount())
	}
}

func TestPowerSourceParsers(t *testing.T) {
	if got := parseDarwinPmset("Now drawing from 'AC Power'\n -InternalBattery-0\t100%; charged"); got != PowerAC {
		t.Fatalf("parseDarwinPmset AC = %v, want PowerAC", got)
	}
	if got := parseDarwinPmset("Now drawing from 'Battery Power'\n -InternalBattery-0\t82%; discharging"); got != PowerBattery {
		t.Fatalf("parseDarwinPmset Battery = %v, want PowerBattery", got)
	}
	if got := parseDarwinPmset("Now drawing from 'UPS Power'"); got != PowerBattery {
		t.Fatalf("parseDarwinPmset UPS = %v, want PowerBattery", got)
	}
	if got := parseDarwinPmset(""); got != PowerUnknown {
		t.Fatalf("parseDarwinPmset empty = %v, want PowerUnknown", got)
	}

	writeSupply := func(root, name string, kv map[string]string) {
		dir := filepath.Join(root, name)
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		for k, v := range kv {
			if err := os.WriteFile(filepath.Join(dir, k), []byte(v+"\n"), 0o644); err != nil {
				t.Fatal(err)
			}
		}
	}

	// Desktop with no battery + Bluetooth peripheral mouse battery -> PowerAC.
	desktop := t.TempDir()
	writeSupply(desktop, "hidpp_battery_0", map[string]string{"type": "Battery", "scope": "Device", "present": "1"})
	if got := parseLinuxPowerSupply(desktop); got != PowerAC {
		t.Fatalf("desktop with peripheral HID battery = %v, want PowerAC", got)
	}

	// Laptop unplugged -> PowerBattery.
	laptopBat := t.TempDir()
	writeSupply(laptopBat, "AC", map[string]string{"type": "Mains", "online": "0"})
	writeSupply(laptopBat, "BAT0", map[string]string{"type": "Battery", "present": "1"})
	if got := parseLinuxPowerSupply(laptopBat); got != PowerBattery {
		t.Fatalf("unplugged laptop = %v, want PowerBattery", got)
	}

	// Laptop plugged in -> PowerAC.
	laptopAC := t.TempDir()
	writeSupply(laptopAC, "AC", map[string]string{"type": "Mains", "online": "1"})
	writeSupply(laptopAC, "BAT0", map[string]string{"type": "Battery", "present": "1"})
	if got := parseLinuxPowerSupply(laptopAC); got != PowerAC {
		t.Fatalf("plugged-in laptop = %v, want PowerAC", got)
	}
}
