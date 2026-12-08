//go:build darwin || linux

package lsp

import (
	"os"
	"os/exec"
	"syscall"
)

// The outer shell may still be waiting for the sandbox backend. Killing only
// the shell can leave the sandbox and server running after Close/cancellation.
func isolateServerProcess(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	cmd.Cancel = func() error {
		err := syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		if err == syscall.ESRCH {
			return os.ErrProcessDone
		}
		return err
	}
}
