//go:build darwin

package sleep

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"strconv"
	"sync"
	"syscall"
	"time"
)

type darwinInhibitor struct{}

func newPlatformInhibitor() Inhibitor { return darwinInhibitor{} }

type darwinHold struct {
	cmd  *exec.Cmd
	done chan struct{}
	once sync.Once
}

func (darwinInhibitor) Acquire() (Hold, error) {
	bin, err := exec.LookPath("caffeinate")
	if err != nil {
		const fallback = "/usr/bin/caffeinate"
		if _, statErr := os.Stat(fallback); statErr != nil {
			return nil, ErrUnsupported
		}
		bin = fallback
	}

	// -i asserts PreventUserIdleSystemSleep ONLY:
	//   - prevents idle system sleep while allowing the display to sleep normally (-d omitted);
	//   - never overrides explicit user sleep, lid closure, low-battery sleep, or shutdown (-s omitted);
	//   - -w <pid> registers a kernel EVFILT_PROC watch on our PID so caffeinate exits
	//     immediately if memcode terminates unexpectedly (even on SIGKILL), leaving zero orphans;
	//   - no -t timeout flag, avoiding subprocess renewal gaps across long runs.
	cmd := exec.Command(bin, "-i", "-w", strconv.Itoa(os.Getpid()))
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Stdin = nil
	cmd.Stdout = nil
	cmd.Stderr = nil
	cmd.Env = []string{"PATH=/usr/bin:/bin"}

	if err := cmd.Start(); err != nil {
		return nil, err
	}

	done := make(chan struct{})
	go func() {
		_ = cmd.Wait()
		close(done)
	}()

	select {
	case <-done:
		return nil, errors.New("caffeinate exited immediately")
	default:
	}

	return &darwinHold{cmd: cmd, done: done}, nil
}

func (h *darwinHold) Done() <-chan struct{} { return h.done }

func (h *darwinHold) Release() error {
	h.once.Do(func() {
		if h.cmd.Process != nil {
			_ = syscall.Kill(-h.cmd.Process.Pid, syscall.SIGTERM)
			_ = h.cmd.Process.Kill()
		}
		<-h.done
	})
	return nil
}

func platformPowerSource() PowerSource {
	bin := "/usr/bin/pmset"
	if _, err := os.Stat(bin); err != nil {
		if p, lookErr := exec.LookPath("pmset"); lookErr == nil {
			bin = p
		} else {
			return PowerUnknown
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, bin, "-g", "batt")
	cmd.Env = []string{"PATH=/usr/bin:/bin"}
	out, err := cmd.Output()
	if err != nil {
		return PowerUnknown
	}
	return parseDarwinPmset(string(out))
}
