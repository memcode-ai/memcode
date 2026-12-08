//go:build !darwin && !linux

package lsp

import "os/exec"

// The sandbox availability check refuses launch on these platforms.
func isolateServerProcess(*exec.Cmd) {}
