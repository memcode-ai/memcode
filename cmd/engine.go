package cmd

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/memcode-ai/memcode/internal/config"
	"github.com/memcode-ai/memcode/internal/events"
	"github.com/memcode-ai/memcode/internal/gitsafe"
	"github.com/memcode-ai/memcode/internal/llm"
	"github.com/memcode-ai/memcode/internal/provider"
	"github.com/memcode-ai/memcode/internal/sources"
	"github.com/memcode-ai/memcode/internal/statedir"
	"github.com/memcode-ai/memcode/internal/store"
	"github.com/memcode-ai/memcode/internal/structure"
)

// indexHead* name the State marker recording the HEAD the structural model was last
// scanned at — the signal for auto-refresh (memcode maintains its own model; the
// user never runs `memcode index`).
const indexHeadScope, indexHeadLayer = "repo", "index_head"

// storePath returns the SQLite path for a project rooted at root.
func storePath(root string) string {
	return filepath.Join(statedir.For(root), "state.db")
}

// openProject locates the project root, loads its config and opens the state
// store. If the project hasn't been initialized yet, it self-heals by running
// the deterministic first-run setup (no model call) so the user always gets
// something to work with — first run should give you a working tool, not
// homework. Callers must Close the store.
func openProject(ctx context.Context) (store.Store, *config.Config, error) {
	cfg, err := config.Load(".")
	if errors.Is(err, config.ErrNotInitialized) {
		if cfg, err = ensureInitialized(ctx); err != nil {
			return nil, nil, err
		}
	} else if err != nil {
		return nil, nil, err
	}
	st, err := store.Open(ctx, storePath(cfg.Root))
	if err != nil {
		return nil, nil, err
	}
	// Self-ignore .memcode on EVERY launch — config.Init only runs on first-time
	// init, but an already-initialized project still needs the .gitignore (and the
	// migration of the old `*`+`!.gitignore` template that didn't hide the dir).
	config.EnsureGitignore(cfg.Root)
	freshenIndex(ctx, st, cfg.Root) // re-scan if HEAD moved since last time — no manual `index`
	return st, cfg, nil
}

// newModelRunner builds the active model backend the way every model-backed
// command does: load the gitignored .env into the environment, construct the
// provider from it, and wrap it in a runner.
//
// The runner is pinned to the session model (an endpoint's configured model,
// else the --model/workspace/user/default_model chain for cfg) and binds it
// to one credential source on first use; nil cfg uses the user-level pin.
func newModelRunner(cfg *config.Config) (provider.ModelProvider, *llm.Runner, error) {
	provider.LoadDotEnv()
	// The same backend selection as the TUI: a login's gateway PLUS the
	// attached subscription and exported keys, a configured endpoint, or
	// sources alone. One-shot runs used to dial the gateway only, so `memcode
	// run` spent credits on a model the user's subscription serves.
	prov := provider.NewFromEnvLazy()
	if !prov.Connected() {
		return nil, nil, provider.ErrNotConnected()
	}
	runner := llm.NewRunner(prov)
	pinRunner(prov, runner, cfg)
	return prov, runner, nil
}

// pinRunner settles a standalone runner's model the way interactive sessions
// do, so one-shot commands serve the same selected model, never a default.
func pinRunner(prov provider.ModelProvider, runner *llm.Runner, cfg *config.Config) {
	if epr, ok := prov.(provider.Endpointer); ok {
		if e, on := epr.Endpoint(); on {
			runner.SetPin(e.Model)
			return
		}
	}
	pin, _ := config.ResolvePin(cfg, "")
	runner.SetPin(pin)
}

// openModelProject is openProject plus the model backend — the setup shared by
// every one-shot command that both reads project state and calls the model.
// Callers must Close the returned store; the model for a given purpose stays a
// call-site decision (provider.EffectiveModel(cfg.Models.<X>)).
func openModelProject(ctx context.Context) (store.Store, *config.Config, provider.ModelProvider, *llm.Runner, error) {
	st, cfg, err := openProject(ctx)
	if err != nil {
		return nil, nil, nil, nil, err
	}
	prov, runner, err := newModelRunner(cfg)
	if err != nil {
		st.Close()
		return nil, nil, nil, nil, err
	}
	return st, cfg, prov, runner, nil
}

// ensureInitialized runs the deterministic init/index path (topology + source
// discovery — never the model-backed `learn`) and returns the loaded config.
// Works inside or outside a git repo: outside one, state anchors to the CWD.
func ensureInitialized(ctx context.Context) (*config.Config, error) {
	root, _, err := config.Resolve(".")
	if err != nil {
		return nil, err
	}

	if _, err := config.Init(root, false); err != nil {
		return nil, err
	}
	st, err := store.Open(ctx, storePath(root))
	if err != nil {
		return nil, err
	}
	defer st.Close()

	// First-run setup is silent: it is memcode's own bookkeeping, nothing the user
	// has to know about or act on. Only failures speak (stderr, never stdout).
	res, err := structure.Scan(ctx, st, root)
	if err != nil {
		return nil, err
	}
	srcs, _ := sources.Discover(ctx, root)
	if err := sources.Persist(ctx, st, srcs); err != nil {
		fmt.Fprintf(os.Stderr, "⚠ couldn't persist sources: %v\n", err)
	}
	_, _ = events.Append(ctx, st, events.KindNote, "init", map[string]any{
		"subsystems": len(res.Subsystems), "sources": len(srcs), "auto": true})
	recordIndexHead(ctx, st, currentHead(ctx, root)) // baseline so we don't immediately re-scan

	return config.Load(".")
}

// currentHead returns the repo's HEAD sha, or "" if it can't be determined (no git,
// no commits) — in which case auto-refresh is skipped (nothing reliable to compare).
func currentHead(ctx context.Context, root string) string {
	out, err := gitsafe.CommandContext(ctx, "-C", root, "rev-parse", "HEAD").Output()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}

// recordIndexHead stamps the HEAD the structural model was last scanned at.
func recordIndexHead(ctx context.Context, st store.Store, head string) {
	if head == "" {
		return
	}
	body, _ := json.Marshal(head)
	if err := st.PutState(ctx, store.State{Scope: indexHeadScope, Layer: indexHeadLayer, Body: body, RefreshedAt: time.Now().UTC()}); err != nil {
		fmt.Fprintf(os.Stderr, "⚠ couldn't record index head: %v\n", err)
	}
}

// freshenIndex re-scans the deterministic model when HEAD has moved since the last
// scan — so the user never runs `memcode index` by hand; keeping the model fresh is
// memcode's housekeeping, not theirs. Cheap when nothing changed (one rev-parse + one
// state lookup, no scan); only an actual HEAD change pays for a rescan, with a notice.
// Best-effort: a scan error never blocks the launch (a slightly stale model is fine).
func freshenIndex(ctx context.Context, st store.Store, root string) {
	head := currentHead(ctx, root)
	if head == "" {
		return // non-git / no commits — manual `memcode index` still works
	}
	if cur, ok, _ := st.GetState(ctx, indexHeadScope, indexHeadLayer); ok {
		var last string
		_ = json.Unmarshal(cur.Body, &last)
		if last == head {
			return // already current
		}
	}
	// Success is silent housekeeping — the user shouldn't watch memcode re-index. A
	// FAILURE is actionable, so surface it (the only case worth a word).
	res, err := structure.Scan(ctx, st, root)
	if err != nil {
		fmt.Fprintln(os.Stderr, "⚠ couldn't refresh memcode's codebase model — run `memcode doctor`")
		return
	}
	srcs, _ := sources.Discover(ctx, root)
	if err := sources.Persist(ctx, st, srcs); err != nil {
		fmt.Fprintf(os.Stderr, "⚠ couldn't persist sources: %v\n", err)
	}
	recordIndexHead(ctx, st, head)
	_, _ = events.Append(ctx, st, events.KindNote, "index", map[string]any{
		"subsystems": len(res.Subsystems), "sources": len(srcs), "head": head, "auto": true})
}
