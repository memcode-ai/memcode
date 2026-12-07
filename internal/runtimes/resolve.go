package runtimes

import (
	"fmt"
	"strings"
)

// Strategy is retained only to READ task files written before runtime
// selection became explicit. A task runs on exactly one runtime and one model,
// both named; nothing walks a preference list or falls back to another.
type Strategy string

const (
	// StrategyExplicit: the task runs on runtime.allowed[0] and nothing else.
	StrategyExplicit Strategy = "explicit"
	// StrategyHosted: the task runs on memcode's gateway.
	StrategyHosted Strategy = "hosted_only"
	// StrategyPreferAuthorized is RETIRED: it walked an ordered list and fell
	// back to the gateway. A task still carrying it runs only if its list names
	// exactly one runtime; otherwise it is refused with the fix.
	StrategyPreferAuthorized Strategy = "prefer_authorized_subscription"
)

// ValidStrategy reports whether s names a strategy a task file may carry.
func ValidStrategy(s Strategy) bool {
	switch s {
	case StrategyPreferAuthorized, StrategyHosted, StrategyExplicit:
		return true
	}
	return false
}

// Strategies lists the strategies new tasks use, for error messages.
func Strategies() []Strategy {
	return []Strategy{StrategyExplicit, StrategyHosted}
}

// Policy is a task's runtime, as authored.
type Policy struct {
	Strategy Strategy
	// Allowed names the task's runtime (exactly one).
	Allowed []string
	// Model is the catalog model the task runs on.
	Model string
}

// Env is the machine's answer to "what is available and what is allowed".
type Env struct {
	Available      []string
	Authorizations Authorizations
	Task           string
	Run            string
}

func (e Env) available(id string) bool {
	for _, a := range e.Available {
		if a == id {
			return true
		}
	}
	return false
}

// Resolution is the frozen decision, recorded on the run so it stays
// explainable long after the machine's state has changed.
type Resolution struct {
	// What was asked for.
	RequestedStrategy Strategy
	RequestedModel    string
	// What it resolved to: exactly what was asked for.
	Runtime          string
	Model            string
	CredentialSource string
	// Source is the execution-binding source name the run binds to
	// ("claude-sub", "codex", "copilot", "grok-sub", "gateway").
	Source string
	// Which permission was relied on. Empty for the hosted gateway, which needs
	// none.
	AuthID    string
	AuthScope Scope
	// Why explains the choice in one line, for the run record.
	Why string
}

// ErrNoRuntime means nothing authorized and capable remains.
type ErrNoRuntime struct {
	Reason string
	// Offer lists runtimes that are present but unauthorized — the actionable
	// part, because the fix is usually one authorization away.
	Offer []string
}

func (e ErrNoRuntime) Error() string { return e.Reason }

// Resolve returns the task's runtime and model exactly as authored, or
// refuses. There is no preference walk, no default model and no fallback: a
// task whose runtime is unauthorized, absent, unable to serve its model, or
// not named at all is blocked with the fix, never moved somewhere else.
func Resolve(p Policy, env Env) (Resolution, error) {
	res := Resolution{RequestedStrategy: p.Strategy, RequestedModel: p.Model}
	model := strings.TrimSpace(p.Model)
	if model == "" || model == ModelAuto {
		return Resolution{}, ErrNoRuntime{Reason: "the task names no model — set runtime.model to the model it should run on"}
	}
	var id string
	switch {
	case p.Strategy == StrategyHosted && len(p.Allowed) == 0:
		id = Hosted
	case len(p.Allowed) == 1:
		id = p.Allowed[0]
	case len(p.Allowed) == 0:
		return Resolution{}, ErrNoRuntime{Reason: "the task names no runtime — set runtime.allowed to the one runtime it should run on"}
	default:
		return Resolution{}, ErrNoRuntime{Reason: fmt.Sprintf(
			"the task lists several runtimes (%s); a task runs on exactly one — keep one in runtime.allowed",
			strings.Join(p.Allowed, ", "))}
	}
	r, ok := Get(id)
	if !ok {
		return Resolution{}, ErrNoRuntime{Reason: fmt.Sprintf("unknown runtime %q", id)}
	}
	if r.Kind != KindHosted && !env.available(id) {
		return Resolution{}, ErrNoRuntime{Reason: fmt.Sprintf("runtime %q is not present on this machine", id)}
	}
	if !env.Authorizations.Authorized(id, env.Task, env.Run) {
		return Resolution{}, ErrNoRuntime{Reason: fmt.Sprintf("runtime %q is not authorized for autonomous tasks", id), Offer: offerFor(id, env)}
	}
	if !r.CanServe(Need{Model: model}) {
		return Resolution{}, ErrNoRuntime{Reason: fmt.Sprintf("runtime %q cannot serve model %q", id, model)}
	}
	res.Runtime, res.Model, res.CredentialSource, res.Source = r.ID, model, r.CredentialSource, r.Source
	res.Why = "the task's runtime and model"
	if g, ok := env.Authorizations.Find(r.ID, env.Task, env.Run); ok {
		res.AuthID, res.AuthScope = g.ID, g.Scope
	}
	return res, nil
}

// offerFor names a runtime worth authorizing, when THAT is what is missing.
func offerFor(id string, env Env) []string {
	if env.available(id) && !env.Authorizations.Authorized(id, env.Task, env.Run) {
		return []string{id}
	}
	return nil
}
