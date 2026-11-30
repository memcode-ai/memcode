package doctrine

import (
	"strings"
	"testing"
)

// Ported verbatim from api/internal/server/prompts_size_test.go (one-wire
// Phase B) — same budgets, same inputs; the gateway copy keeps its own until
// Phase D. Doctrine rides every call in its mode — its size is baseline
// context. Measured 2026-07-13: chat ~13.0KB (~3.2k tokens), exec ~12.2KB,
// plan ~9.2KB, apply ~9.5KB. Ceilings ~20% above: hitting one means doctrine
// crept — tighten the prose or raise the ceiling consciously in the same
// commit (in BOTH copies while the gateway one exists).
//
// 2026-07-23: law 14 grew a confirmed-standing-preference exception (~275B,
// coreLaws — rides chat/exec/apply) so the agent stops re-asking about a
// follow-through the user already promoted to a standing preference. exec/chat
// still fit the existing ceiling; apply's was already near its cap, so its
// ceiling is raised here, consciously, in this same commit.
//
// 2026-07-25: law 15 added (secrets hygiene, ~430B, coreLaws — rides
// chat/exec/apply): never expose credentials in output, redact what surfaces,
// manage keys by reference. Ceilings for the three coreLaws modes raised
// consciously in this same commit.
//
// 2026-10-14: sessionRecallDoctrine grew a one-line exception (~85B, chat/exec
// only) — a bare greeting ("hi") is not a status question and must not dump
// OPEN THREADS or trigger a git/session dig; without it a plain "hi" got the
// full thread-accounting treatment meant for "where are we?". chat's ceiling
// nudged 18_000 -> 18_100 to fit it; exec still clears 16_000 unchanged.
//
// 2026-10-14: sessionRecallDoctrine grew a second paragraph (~430B, chat/exec
// only) — confidence is per-CLAIM, not per-source: git proves a change exists
// but is weaker evidence of who/why/whether it closes a thread; a tool's
// transcript proves intent/attempt but is weaker evidence of what survived to
// disk; sources agreeing raises confidence in THAT claim, disagreeing must be
// surfaced, never silently resolved by ranking one source above another (the
// rule the new cross-source memory — package observe, Claude Code/Codex
// adapters — depends on). chat's ceiling raised 18_100 -> 18_600, exec's
// 16_000 -> 16_400, both consciously, in this same commit.
//
// 2026-11-27: missingToolDoctrine (CLI-only "command not found" rule) replaced
// by the general obstacleDoctrine (~760B net, chat/exec/apply): diagnose a
// failure, discover the environment's sanctioned route, continue the intended
// path, never silently substitute or bypass a safeguard. An agent hit a refused
// package install and hand-rolled a replacement without saying so. Ceilings
// raised consciously: chat 18_600 -> 19_400, exec 16_400 -> 17_200, apply
// 13_100 -> 13_900.
func TestDoctrineBudgets(t *testing.T) {
	facts := map[string]string{
		"root": "/x", "platform": "darwin/arm64", "shell": "zsh",
		"overview": "Subsystems: a, b", "pack": "{}", "plan": "1. step",
	}
	budgets := map[string]int{
		// chat/exec/apply raised (2026-09-12) for core law 15, the standing-
		// responsibility judgement. It earns ~600B in all three because it is
		// the rule that decides whether a request produces work or produces an
		// automation, and getting that wrong is invisible: the user is answered,
		// and then re-asks the same thing next month. apply is the mode least
		// likely to need it, but the laws are shared on purpose — forking them
		// per mode is how two prompts drift into disagreeing about the rules.
		// chat raised 17_000 -> 18_000 (2026-09-12) for automationDoctrine.
		// chat only: it governs how the AUTONOMOUS WORK block is surfaced at
		// session start, and no other mode ever sees that block. Its length is
		// almost entirely the "then stop" half — mention it once and move on —
		// because the failure it prevents is a model that turns background
		// state into an interrogation at the top of every session — and, added
		// after review, a model that PASTES the block. Its labels and run ids
		// are internal plumbing; shown to a user they are unreadable noise, and
		// nothing but this rule stops "mention it" being read as "print it".
		"chat": 19_400, "exec": 17_200, "plan": 11_100, "research": 11_100, "research_reflect": 2_000, "apply": 13_900,
		"review": 2_400, "compact": 1_700, "distill": 1_600,
		// task_shape is the largest judge on purpose: it makes THREE independent
		// judgements (is this automatable, is there a causal reason it will
		// recur, and does a clock or the user's own work start it) and carries
		// the taxonomies that keep each from collapsing into "it looks
		// scriptable". Raised deliberately from 1_500 when prospective reasoning
		// was added, and from 2_800 when the trigger test was (release and
		// deploy steps were being offered as schedules).
		"task_shape": 3_900, "adhere": 1_100, "classify": 900, "extract": 900, "facts": 1_100,
		"turn_intent": 2_500,
	}
	for mode, budget := range budgets {
		stable, _, err := Compose(mode, facts, "", "gpt-5.6-sol", false)
		if err != nil {
			t.Errorf("Compose(%s): %v", mode, err)
			continue
		}
		if len(stable) > budget {
			t.Errorf("%s doctrine = %dB (~%d tokens) — over its %dB budget", mode, len(stable), len(stable)/4, budget)
		}
	}
}

func TestResearchNudges(t *testing.T) {
	for _, nudge := range []string{"wrapup", "force"} {
		f := map[string]string{"root": "/tmp", "platform": "darwin", "nudge": nudge}
		_, varPart, err := Compose("research", f, "", "gpt-5.6-sol", false)
		if err != nil {
			t.Fatalf("Compose(research, %s): %v", nudge, err)
		}
		if strings.Contains(varPart, "Write the FINAL plan NOW") || strings.Contains(varPart, "did NOT produce a plan") {
			t.Errorf("research mode with nudge=%s leaked plan nudge: %s", nudge, varPart)
		}
	}
}
