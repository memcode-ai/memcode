//go:build darwin

package sleep

import (
	"os/exec"
	"strconv"
	"syscall"
	"testing"
	"time"
)

func TestDarwinCaffeinateAcquireReleaseAndNoOrphanOnKill(t *testing.T) {
	if _, err := exec.LookPath("caffeinate"); err != nil {
		t.Skip("caffeinate not available")
	}

	inh := NewPlatformInhibitor()
	hold, err := inh.Acquire()
	if err != nil {
		t.Fatalf("Acquire failed: %v", err)
	}
	dh, ok := hold.(*darwinHold)
	if !ok || dh.cmd == nil || dh.cmd.Process == nil {
		_ = hold.Release()
		t.Fatalf("expected *darwinHold with live caffeinate process")
	}
	pid := dh.cmd.Process.Pid
	if err := syscall.Kill(pid, 0); err != nil {
		_ = hold.Release()
		t.Fatalf("expected caffeinate pid %d to be running: %v", pid, err)
	}

	if err := hold.Release(); err != nil {
		t.Fatalf("Release failed: %v", err)
	}
	// Process was waited and reaped inside Release, so signal 0 must fail with ESRCH.
	if err := syscall.Kill(pid, 0); err == nil {
		t.Fatalf("caffeinate pid %d still alive after Release", pid)
	}

	// Verify `caffeinate -i -w <target>` exits automatically when the watched target
	// dies via SIGKILL (preventing orphaned caffeinate processes on unexpected crash).
	target := exec.Command("/bin/sleep", "30")
	if err := target.Start(); err != nil {
		t.Fatalf("starting target sleep: %v", err)
	}
	defer func() { _ = target.Process.Kill(); _ = target.Wait() }()

	caf := exec.Command("caffeinate", "-i", "-w", strconv.Itoa(target.Process.Pid))
	if err := caf.Start(); err != nil {
		t.Fatalf("starting caffeinate -w: %v", err)
	}
	cafDone := make(chan error, 1)
	go func() { cafDone <- caf.Wait() }()

	// Abruptly SIGKILL the watched target process.
	_ = target.Process.Kill()
	_ = target.Wait()

	select {
	case <-cafDone:
		// caffeinate exited automatically via kernel kqueue EVFILT_PROC watch.
	case <-time.After(2 * time.Second):
		_ = caf.Process.Kill()
		t.Fatal("caffeinate -w did not exit after watched process was SIGKILLed")
	}
}
