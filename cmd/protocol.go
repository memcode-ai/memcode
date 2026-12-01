package cmd

import (
	"context"
	"io"
	"os"

	"github.com/memcode-ai/memcode/internal/agent/permissions"
	"github.com/memcode-ai/memcode/internal/agent/protocol"
	"github.com/memcode-ai/memcode/internal/agent/runtime"
	"github.com/memcode-ai/memcode/internal/config"
	"github.com/memcode-ai/memcode/internal/provider"
)

// runStreamJSON drives an interactive session over the stream-json control protocol
// (newline-delimited JSON on stdin/stdout) instead of the TUI — the machine surface
// the sdk/agent wrapper drives as a subprocess. stdout carries ONLY protocol events,
// so nothing here prints to it; the session's output is redirected into
// assistant_delta events and diagnostics go to stderr.
func runStreamJSON(ctx context.Context, mode permissions.Mode, chrome bool) error {
	st, cfg, _, runner, err := openModelProject(ctx)
	if err != nil {
		return err
	}
	defer st.Close()
	// Model is the gateway's call (server-owned selection); the session model is a
	// display placeholder. Output is redirected by protocol.Run via SetOutput, so the
	// io.Discard here is never used for protocol bytes.
	sess := runtime.New(st, runner, cfg.Root, provider.EffectiveModel(cfg.Models.Coder), mode, io.Discard)
	defer sess.CloseSleepInhibitor()
	sleepMode, _, _ := config.PreventSleep(cfg)
	sess.SetPreventSleepMode(sleepMode)
	// A trial run inside task creation may need a subscription runtime, and only
	// the CLI knows what this machine has been authorised for. Passed as a
	// function so a grant made mid-session is visible without a restart.
	sess.SetRuntimeAuth(loadAuthorizations)
	if chrome {
		sess.SetBrowserEnabled(true)
		defer sess.CloseBrowser()
	}
	return protocol.Run(ctx, sess, os.Stdin, os.Stdout)
}
