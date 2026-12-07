package vxui

import (
	"context"
	"strings"

	"github.com/memcode-ai/memcode/catalog"
	"github.com/memcode-ai/memcode/internal/agent/runtime"
	"github.com/memcode-ai/memcode/internal/policy"
)

// secondopinion.go — the advisor and "review with another model". Both run on
// an execution binding the user selects for that one operation (the same
// abstraction, and the same selector, as the session's own model); neither
// touches the session's binding, and nothing — here or on the gateway —
// chooses their model.

// advisorSlash handles /advisor:
//
//	/advisor                         open the selector, then ask the default question
//	/advisor <question…>             open the selector, then ask the question
//	/advisor <model> [source] [question…]
//
// The first word is a model when it names one (a catalog model, or one of the
// endpoint's models) that some connected source can serve; the next word is a
// source when that model can be served by it.
func (s *appState) advisorSlash(args string) {
	fields := strings.Fields(args)
	if len(fields) > 0 && s.namesModel(fields[0]) {
		model := fields[0]
		if sources := s.w.sess.ServingSources(model); len(sources) > 0 {
			source, rest := "", fields[1:]
			if len(rest) > 0 {
				for _, src := range sources {
					if src == rest[0] {
						source, rest = src, rest[1:]
						break
					}
				}
			}
			s.adviseWith(model, source, strings.Join(rest, " "))
			return
		}
	}
	s.SetState(func() { s.advisorQuestion = strings.TrimSpace(args) })
	s.openModelSelector(pickAdvisor)
}

// namesModel reports whether word is a model id rather than the start of a
// question.
func (s *appState) namesModel(word string) bool {
	if _, ok := catalog.LookupModel(word); ok {
		return true
	}
	if ep, ok := s.w.sess.Endpoint(); ok {
		if word == s.w.sess.Pin() || word == ep.Model {
			return true
		}
		for _, m := range ep.Models {
			if m == word {
				return true
			}
		}
	}
	return false
}

// adviseWith asks the advisor on (model, source) — "" source only when one
// connected source can serve the model.
func (s *appState) adviseWith(model, source, question string) {
	s.SetState(func() { s.advisorQuestion = "" })
	b, err := s.w.sess.OperationBinding(model, source, runtime.ScopeAdvisor)
	if err != nil {
		s.sysln("advisor: " + err.Error())
		return
	}
	s.sysln("◆ advisor  " + b.Model + " · " + b.Source)
	s.runAsync(func(ctx context.Context) string {
		advice, _ := s.w.sess.AskAdvisor(ctx, question, "high", b)
		return advice
	})
}

// planAskAdvisor offers the plan to an advisor: on the model the user set for
// plan advice (policy), else the one they pick now.
func (s *appState) planAskAdvisor() {
	if m := s.planPolicyModel(policy.PlanAdvisor); m != "" {
		s.planAdviseWith(m, "")
		return
	}
	s.openModelSelector(pickPlanAdvisor)
}

// planAdviseWith sends the live plan to the selected advisor for a second
// opinion, then re-raises the selector at the "advised" stage. The advice is
// PROSE — it never enters the turn loop, so the live plan (lastText) is
// untouched and "Execute plan as is" runs the original.
func (s *appState) planAdviseWith(model, source string) {
	if s.busy() {
		s.sysln("busy — wait for the current task to finish")
		return
	}
	plan := strings.TrimSpace(s.w.sess.LastText())
	if plan == "" {
		s.sysln("no plan to review yet — propose one first.")
		return
	}
	b, err := s.w.sess.OperationBinding(model, source, runtime.ScopeAdvisor)
	if err != nil {
		s.sysln("advisor: " + err.Error())
		return
	}
	q := "Review this implementation PLAN (it states its own task under \"Goal\"). Advise whether to " +
		"proceed, the single biggest risk, and anything missing or over-built. Be decisive.\n\n" +
		"=== PLAN ===\n" + plan
	actx := s.beginPlanSideCall()
	s.sysln("◆ advisor  " + b.Model + " · " + b.Source + " reviewing the plan…")
	s.startSpinner()
	go func() {
		advice, ok := s.w.sess.AskAdvisor(actx, q, "medium", b)
		commitAsk := s.w.sess.CommitGateNeeded(s.w.ctx) // recheck off the UI thread — the tree may have changed
		s.rt.Dispatch(func() {
			if s.endPlanSideCall(actx, commitAsk) {
				return
			}
			if !ok {
				// An error is a status, not advice: show it, and keep the card at
				// its current stage so "Revise plan with the review" never folds
				// an error message into the plan.
				s.sysln(strings.TrimSpace(advice))
				return
			}
			s.printBlock(advice)
			s.SetState(func() {
				s.planAdvice = advice
				s.planStage = 1
			})
		})
	}()
}

// planReviewWithModel runs ONE critique of the live plan on the model and
// source the user selected (source "" only when one connected source can
// serve the model), then re-raises the selector at the "advised" stage so the
// same "Revise plan with advice" row can fold it in.
//
// The review binding is EPHEMERAL: it critiques and disappears. The session
// pin and binding, the workspace store, and the user store are untouched, the
// footer keeps showing the session model, and the revision itself runs back
// on the session's own binding.
func (s *appState) planReviewWithModel(label, source, display string) {
	if s.busy() {
		s.sysln("busy — wait for the current task to finish")
		return
	}
	plan := strings.TrimSpace(s.w.sess.LastText())
	if plan == "" {
		s.sysln("no plan to review yet — propose one first.")
		return
	}
	b, err := s.w.sess.OperationBinding(label, source, runtime.ScopeReview)
	if err != nil {
		s.sysln("review: " + err.Error())
		return
	}
	shown := display
	if shown == "" {
		shown = label
	}
	before, hadBinding := s.w.sess.ExecutionBinding()
	pinBefore := s.w.sess.Pin()
	actx := s.beginPlanSideCall()
	s.sysln("◆ review  " + shown + " · " + b.Source + " is reading the plan…")
	s.startSpinner()
	go func() {
		review, servedBy := s.w.sess.ReviewPlanWith(actx, plan, b)
		commitAsk := s.w.sess.CommitGateNeeded(s.w.ctx) // recheck off the UI thread
		s.rt.Dispatch(func() {
			interrupted := s.endPlanSideCall(actx, commitAsk)
			// Belt and braces: a review binding that leaked into the session
			// would be a per-request model switch by the back door.
			after, hasBinding := s.w.sess.ExecutionBinding()
			if now := s.w.sess.Pin(); now != pinBefore || hasBinding != hadBinding || after != before {
				s.sysln("internal: the review changed the session's model selection (" + pinBefore + " → " + now + ") — it must not; please report this")
			}
			if interrupted {
				return // a cancelled review reads as "No issues raised." — never present it
			}
			if servedBy != "" && servedBy != shown {
				s.sysln("  ⎿ reviewed by " + servedBy)
			}
			s.printBlock(review)
			s.SetState(func() {
				s.planAdvice = review
				s.planStage = 1
			})
		})
	}()
}
