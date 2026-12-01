//go:build linux

package sleep

import (
	"os"
	"os/exec"
	"sync"
	"syscall"
	"time"
)

type linuxInhibitor struct{}

func newPlatformInhibitor() Inhibitor { return linuxInhibitor{} }

type linuxHold struct {
	cmd   *exec.Cmd
	pipeW *os.File
	done  chan struct{}
	once  sync.Once
}

func hasSystemDBus() bool {
	if _, err := os.Stat("/run/dbus/system_bus_socket"); err == nil {
		return true
	}
	if _, err := os.Stat("/var/run/dbus/system_bus_socket"); err == nil {
		return true
	}
	return false
}

func (linuxInhibitor) Acquire() (Hold, error) {
	if !hasSystemDBus() {
		return nil, ErrUnsupported
	}
	bin, err := exec.LookPath("systemd-inhibit")
	if err != nil {
		const fallback = "/usr/bin/systemd-inhibit"
		if _, statErr := os.Stat(fallback); statErr != nil {
			return nil, ErrUnsupported
		}
		bin = fallback
	}
	shBin := "/bin/sh"
	if _, err := os.Stat(shBin); err != nil {
		if p, lookErr := exec.LookPath("sh"); lookErr == nil {
			shBin = p
		} else {
			return nil, ErrUnsupported
		}
	}

	// Keep an unshared O_CLOEXEC write-end pipe in memcode and bind the read-end
	// to the child's stdin: closing pipeW releases cleanly on normal exit, and if
	// memcode dies unexpectedly (even SIGKILL), the kernel closes pipeW immediately,
	// delivering EOF so systemd-inhibit releases its logind FD without orphaning.
	pipeR, pipeW, err := os.Pipe()
	if err != nil {
		return nil, err
	}

	// --what=idle blocks only systemd-logind automatic idle actions:
	//   - allows display DPMS / screen blanking normally;
	//   - never overrides explicit user suspend, lid closure, or shutdown.
	cmd := exec.Command(
		bin,
		"--what=idle",
		"--mode=block",
		"--who=memcode",
		"--why=Memcode active task",
		shBin, "-c", "while read -r _; do :; done",
	)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Stdin = pipeR
	cmd.Stdout = nil
	cmd.Stderr = nil
	cmd.Env = []string{"PATH=/usr/bin:/bin"}

	if err := cmd.Start(); err != nil {
		_ = pipeR.Close()
		_ = pipeW.Close()
		return nil, err
	}
	_ = pipeR.Close()

	done := make(chan struct{})
	go func() {
		_ = cmd.Wait()
		close(done)
	}()

	// Give systemd-inhibit a brief window to fail fast if logind/polkit rejects the lock.
	select {
	case <-done:
		_ = pipeW.Close()
		return nil, ErrUnsupported
	case <-time.After(15 * time.Millisecond):
	}

	return &linuxHold{cmd: cmd, pipeW: pipeW, done: done}, nil
}

func (h *linuxHold) Done() <-chan struct{} { return h.done }

func (h *linuxHold) Release() error {
	h.once.Do(func() {
		if h.pipeW != nil {
			_ = h.pipeW.Close()
		}
		select {
		case <-h.done:
			return
		case <-time.After(200 * time.Millisecond):
		}
		if h.cmd.Process != nil {
			_ = syscall.Kill(-h.cmd.Process.Pid, syscall.SIGTERM)
			_ = h.cmd.Process.Kill()
		}
		<-h.done
	})
	return nil
}

func platformPowerSource() PowerSource {
	return parseLinuxPowerSupply("/sys/class/power_supply")
}
