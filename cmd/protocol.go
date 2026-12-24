package cmd

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"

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
func runStreamJSON(ctx context.Context, mode permissions.Mode, chrome bool, resume, modelFlag string) error {
	st, cfg, prov, runner, err := openModelProject(ctx)
	if err != nil {
		return err
	}
	defer st.Close()
	sess := runtime.New(st, runner, cfg.Root, provider.EffectiveModel(cfg.Models.Coder), mode, io.Discard)
	defer sess.CloseSleepInhibitor()
	sleepMode, _, _ := config.PreventSleep(cfg)
	sess.SetPreventSleepMode(sleepMode)
	sess.SetRuntimeAuth(loadAuthorizations)
	onEndpoint := false
	if epr, ok := prov.(provider.Endpointer); ok {
		if e, on := epr.Endpoint(); on {
			onEndpoint = true
			sess.SetPin(e.Model, e.LimitsFor(e.Model).ContextWindow)
		}
	}
	if !onEndpoint {
		pin, win, warn := config.ResolvePinSeeded(cfg, modelFlag)
		if warn != nil {
			fmt.Fprintf(os.Stderr, "warning: %v\n", warn)
		}
		sess.SetPin(pin, win)
		sess.SetPolicy(sessionPolicy(cfg.Root))
		settleStartingModel(ctx, sess, cfg, modelFlag)
	}
	if bm := strings.TrimSpace(os.Getenv(provider.EnvBindModel)); bm != "" {
		if err := sess.SelectExecutionBinding(bm, strings.TrimSpace(os.Getenv(provider.EnvBindSource))); err != nil {
			return fmt.Errorf("cannot run on the selected model %s (%s): %w", bm, os.Getenv(provider.EnvBindSource), err)
		}
		if b, ok := sess.ExecutionBinding(); ok {
			if err := provider.VerifyChildBinding(b); err != nil {
				return err
			}
		}
	} else if cfg.ExecutionBinding != nil {
		_ = sess.RestoreExecutionBinding(*cfg.ExecutionBinding)
	} else if pin := sess.Pin(); pin != "" {
		if err := sess.SelectExecutionBinding(pin, ""); err != nil && !errors.Is(err, provider.ErrNotLoggedIn) {
			fmt.Fprintf(os.Stderr, "warning: %v\n", err)
		}
	}
	if resume != "" {
		id, err := runtime.ResolveSession(cfg.Root, resume)
		if err != nil {
			return err
		}
		sess.SetResume(id)
	}
	if chrome {
		sess.SetBrowserEnabled(true)
		defer sess.CloseBrowser()
	}
	return protocol.Run(ctx, sess, os.Stdin, os.Stdout)
}
