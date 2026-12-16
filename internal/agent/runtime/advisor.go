package runtime

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strings"

	"github.com/memcode-ai/memcode/internal/llm"
	"github.com/memcode-ai/memcode/internal/provider"
	"github.com/memcode-ai/memcode/internal/wire"
)

// Operation scopes for bindings the user selects for ONE operation, separate
// from the session's own binding.
const (
	ScopeAdvisor = "advisor"
	ScopeReview  = "review"
)

// ErrCannotBind: the provider has no execution bindings at all (test fakes
// and other non-production providers). Only the session model can be set on
// it, as a plain pin.
var ErrCannotBind = errors.New("this backend cannot bind a selected model to a source")

// CanBind reports whether the provider establishes execution bindings.
func (s *Session) CanBind() bool {
	_, ok := s.prov.(provider.Binder)
	return ok
}

// OperationBinding creates the operation-scoped execution binding the user
// selected for an advisor question or a plan review: the named model on the
// named credential source ("" = the one source configured to serve that model;
// ambiguous configurations are refused, never resolved by order). The
// session's own binding is never read or changed.
func (s *Session) OperationBinding(model, source, scope string) (wire.ExecutionBinding, error) {
	model, source = strings.TrimSpace(model), strings.TrimSpace(source)
	if model == "" {
		return wire.ExecutionBinding{}, fmt.Errorf("choose a model")
	}
	binder, ok := s.prov.(provider.Binder)
	if !ok {
		return wire.ExecutionBinding{}, ErrCannotBind
	}
	var (
		b   wire.ExecutionBinding
		err error
	)
	scoped, isScoped := s.prov.(provider.ScopedBinder)
	switch {
	case isScoped && source == "":
		b, err = scoped.DefaultScopedExecutionBinding(model, scope)
	case isScoped:
		b, err = scoped.NewScopedExecutionBinding(model, source, scope)
	case source == "":
		b, err = binder.DefaultExecutionBinding(model)
	default:
		b, err = binder.NewExecutionBinding(model, source)
	}
	if err != nil {
		return wire.ExecutionBinding{}, err
	}
	b.Scope = scope
	return b, nil
}

// AskAdvisor sends a question (plus light session context) to the advisor the
// user selected — exactly b's model on b's credential source, on an
// operation-scoped fork — and returns its advice. effort is the reasoning
// depth (low|medium|high; "" → high). This is a deliberate user action
// (/advisor, or "Ask an advisor" in plan mode). Returns (text, ok).
func (s *Session) AskAdvisor(ctx context.Context, question, effort string, b wire.ExecutionBinding) (string, bool) {
	ctx, endSleep := s.BeginSleepWork(ctx, "advisor")
	defer endSleep()
	if b.Scope != ScopeAdvisor {
		return "advisor error: the advisor needs its own selected model and source", false
	}
	runner, err := s.runner.ForkWithBinding(b)
	if err != nil {
		return "advisor error: " + err.Error(), false
	}
	q := strings.TrimSpace(question)
	if q == "" {
		q = "Given the current memcode session, advise the single best path forward right now. Be specific and decisive."
	}
	if strings.TrimSpace(effort) == "" {
		effort = "high"
	}
	prompt := fmt.Sprintf("Repo: %s\n\n%s", filepath.Base(s.Root()), q)
	resp, err := runner.Complete(ctx, llm.Advisor, wire.Request{
		Mode:     "advisor",
		Effort:   wire.Effort(effort),
		Messages: []wire.Message{{Role: "user", Blocks: []wire.Block{wire.TextBlock(prompt)}}},
	})
	if err != nil {
		return "advisor error: " + provider.FriendlyError(err), false
	}
	advice := strings.TrimSpace(resp.Text())
	if advice == "" {
		return "advisor error: " + b.Model + " returned no advice", false
	}
	return advice, true
}

// ReviewPlanWith runs a ONE-SHOT plan critique on the model and credential
// source the USER selected ("Review with another model"), bound by b.
//
// This is deliberately its own category: not utility inference (it is not
// plumbing, and the user chose it), and not routing (nothing selected it on the
// user's behalf). It is an explicit, user-directed second opinion, scoped to
// this one operation.
//
// The binding runs on an ephemeral fork. The session pin and binding, the
// workspace store, and the user store are untouched, the footer keeps showing
// the session model, and any revision the critique prompts runs back on the
// session's own binding. Returns the critique prose and the model that
// produced it.
func (s *Session) ReviewPlanWith(ctx context.Context, plan string, b wire.ExecutionBinding) (string, string) {
	ctx, endSleep := s.BeginSleepWork(ctx, "plan-review")
	defer endSleep()
	plan = strings.TrimSpace(plan)
	if plan == "" {
		return "", ""
	}
	msgs := []wire.Message{{Role: "user", Blocks: []wire.Block{{Type: "text", Text: "=== PLAN ===\n" + plan}}}}
	v, servedBy := s.reviewWithTools(ctx, msgs, b)

	var out strings.Builder
	if sum := strings.TrimSpace(v.Summary); sum != "" {
		out.WriteString(sum)
	}
	for _, is := range v.Issues {
		if d := strings.TrimSpace(is.Detail); d != "" {
			out.WriteString("\n- " + d)
		}
	}
	if fb := strings.TrimSpace(v.Feedback); fb != "" {
		out.WriteString("\n\n" + fb)
	}
	text := strings.TrimSpace(out.String())
	if text == "" {
		text = "No issues raised."
	}
	return text, servedBy
}

// ChildBindingEnv is the environment that makes a detached child (a
// background agent, a dispatch) run on this session's execution binding —
// the same model on the same source — or refuse to start.
func (s *Session) ChildBindingEnv() ([]string, error) {
	b, ok, err := s.runner.Binding()
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, nil // a provider without bindings (test fakes)
	}
	return provider.BindingEnvFor(b), nil
}
