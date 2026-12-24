package cmd

import (
	"context"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/memcode-ai/memcode/internal/agent/runtime"
	"github.com/memcode-ai/memcode/internal/config"
	"github.com/memcode-ai/memcode/internal/provider"
)

// settleStartingModel runs the first-run model check before the session binds.
// It costs a request only until the account has been consulted once. A model
// named on the command line or bound by a parent process is left alone.
func settleStartingModel(ctx context.Context, sess *runtime.Session, cfg *config.Config, override string) {
	if override != "" || strings.TrimSpace(os.Getenv(provider.EnvBindModel)) != "" || !config.UnconfirmedSeed(cfg) {
		return
	}
	fctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	info, err := provider.FetchModels(fctx)
	if notice := sess.SettleStartingModel(cfg, info, err == nil); notice != "" {
		fmt.Fprintln(os.Stderr, notice)
	}
	if err := cfg.Save(); err != nil {
		fmt.Fprintf(os.Stderr, "warning: could not save the model selection: %v\n", err)
	}
}
