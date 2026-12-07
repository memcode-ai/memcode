package runtime

import (
	"time"

	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"sort"
	"strings"

	"github.com/memcode-ai/memcode/internal/agent/tools"
	"github.com/memcode-ai/memcode/internal/wire"
)

// loopguard.go — pathological-loop detection. Execution has NO cumulative
// tool-call or iteration cap: a large implementation may legitimately need
// thousands of calls. What ends a turn instead is evidence of a STALL:
//
//   - the identical call (same tools, same inputs) returning the identical
//     result over and over — nothing about the world changed between them;
//   - the identical failing call repeating — it will fail the same way again;
//   - a long run of batches that only ever cycles through a handful of calls
//     already made with results already seen (A,B,A,B,…).
//
// The first detection nudges the model with the evidence (it may simply be
// stuck on an approach); a second detection in the same turn stops the turn
// with a clear notice. Productive work never trips it:
//
//   - every new read, edit, command or changed result resets the evidence;
//   - a successful state-changing call (an edit, a patch, a mutating command)
//     between two identical calls means the world changed, so a re-run of a
//     test or build with the same output is verification, not a loop;
//   - WAITING is judged by time, not count: an identical call whose batch took
//     real time (a poll, a build or test run, a sleep-then-check) is a
//     monitor. It is flagged only after it has shown no change for a long
//     wall-clock span (pollNudgeAfter / pollStopAfter), however many polls
//     that took — a fast spin of instant identical calls is flagged quickly.

const (
	// identicalRepeatLimit: the same batch with the same results this many
	// times in a row is a loop (a poll-until-done command still changes output).
	identicalRepeatLimit = 6
	// failedRepeatLimit: the same failing batch with the same error.
	failedRepeatLimit = 4
	// cycleWindow / cycleDistinct: in the last cycleWindow batches, no more
	// than cycleDistinct distinct batch signatures and no novel call.
	cycleWindow   = 40
	cycleDistinct = 3

	// pollBatch: a batch that took at least this long is waiting or doing real
	// work (polling, building, testing), so identical repeats are judged by
	// elapsed time, not by how many there were.
	pollBatch = 5 * time.Second
	// pollNudgeAfter / pollStopAfter: how long a monitor may see no change.
	pollNudgeAfter = 30 * time.Minute
	pollStopAfter  = 2 * time.Hour
)

type loopGuard struct {
	lastCall   string // signature of the previous batch's calls
	lastResult string // signature of the previous batch's results
	repeats    int    // consecutive identical (call, result) batches
	failRepeat int    // consecutive identical failing batches
	recent     []string
	recentAt   []time.Time // when each recent batch started
	seen       map[string]bool
	sinceNovel int // batches since a never-seen (call, result) pair
	nudged     bool
	// Time-based tracking for identical repeats that each took real time.
	sameSince time.Time // when the current run of identical slow batches began
	slow      bool      // every batch in the current identical run took ≥ pollBatch
}

// batchContext is what the loop knows about a batch beyond its calls and
// results: how long it ran and whether it changed state.
type batchContext struct {
	dur     time.Duration
	mutated bool // a state-changing call succeeded (edit, patch, mutating command)
	now     time.Time
}

// loopVerdict is the guard's judgment of one completed batch.
type loopVerdict int

const (
	loopOK loopVerdict = iota
	loopNudge
	loopStop
)

func batchSig(uses []wire.Block) string {
	parts := make([]string, 0, len(uses))
	for _, u := range uses {
		parts = append(parts, u.Name+"\x00"+string(u.Input))
	}
	sort.Strings(parts)
	return hashStrings(parts)
}

func resultSig(results []wire.Block) (sig string, allFailed bool) {
	parts := make([]string, 0, len(results))
	allFailed = len(results) > 0
	for _, r := range results {
		parts = append(parts, r.Content)
		if !r.IsError {
			allFailed = false
		}
	}
	return hashStrings(parts), allFailed
}

func hashStrings(parts []string) string {
	h := sha256.New()
	for _, p := range parts {
		h.Write([]byte(p))
		h.Write([]byte{0})
	}
	return hex.EncodeToString(h.Sum(nil)[:12])
}

// observe records one batch (no timing/state context — tests and callers that
// have none) and returns the verdict plus the evidence line.
func (g *loopGuard) observe(uses, results []wire.Block) (loopVerdict, string) {
	return g.observeCtx(uses, results, batchContext{now: time.Now()})
}

// observeCtx records one batch with its timing and state-change context.
func (g *loopGuard) observeCtx(uses, results []wire.Block, bc batchContext) (loopVerdict, string) {
	if g.seen == nil {
		g.seen = map[string]bool{}
	}
	if bc.now.IsZero() {
		bc.now = time.Now()
	}
	call := batchSig(uses)
	res, failed := resultSig(results)

	// A successful state change means the next identical call is a re-check
	// of a changed world (test → edit → test), not a repeat.
	if bc.mutated {
		g.repeats, g.failRepeat, g.sinceNovel = 0, 0, 0
		g.recent, g.recentAt, g.seen = nil, nil, map[string]bool{}
		g.lastCall, g.lastResult, g.sameSince, g.slow = "", "", time.Time{}, false
	}

	if call == g.lastCall && res == g.lastResult {
		g.repeats++
		if failed {
			g.failRepeat++
		}
		g.slow = g.slow && bc.dur >= pollBatch
	} else {
		g.repeats, g.failRepeat = 1, 0
		if failed {
			g.failRepeat = 1
		}
		g.sameSince, g.slow = bc.now.Add(-bc.dur), bc.dur >= pollBatch
	}
	g.lastCall, g.lastResult = call, res

	// Monitoring: identical batches that each took real time are judged by how
	// long nothing has changed, not by how many checks it took.
	if g.slow && g.repeats > 1 {
		unchanged := bc.now.Sub(g.sameSince)
		switch {
		case g.nudged && unchanged >= pollStopAfter:
			return loopStop, fmt.Sprintf("the same check (%s) has shown no change for %s", callNames(uses), unchanged.Round(time.Minute))
		case !g.nudged && unchanged >= pollNudgeAfter:
			g.nudged = true
			return loopNudge, fmt.Sprintf("the same check (%s) has shown no change for %s", callNames(uses), unchanged.Round(time.Minute))
		}
		return loopOK, ""
	}

	// Novelty is a (call, result) pair never seen before: a re-run whose
	// output changed (polling, a fix-test cycle) is progress, not a cycle.
	step := call + ":" + res
	if g.seen[step] {
		g.sinceNovel++
	} else {
		g.seen[step] = true
		g.sinceNovel = 0
	}
	g.recent = append(g.recent, step)
	g.recentAt = append(g.recentAt, bc.now.Add(-bc.dur))
	if len(g.recent) > cycleWindow {
		g.recent = g.recent[len(g.recent)-cycleWindow:]
		g.recentAt = g.recentAt[len(g.recentAt)-cycleWindow:]
	}
	// A cycle of checks that each waited (several status/log polls in turn) is
	// monitoring: judge it by how long nothing new has appeared.
	cycling := g.sinceNovel >= cycleWindow && distinct(g.recent) <= cycleDistinct
	if cycling && len(g.recentAt) > 0 {
		if span := bc.now.Sub(g.recentAt[0]); span >= time.Duration(cycleWindow)*pollBatch {
			unchanged := span
			switch {
			case g.nudged && unchanged >= pollStopAfter:
				return loopStop, fmt.Sprintf("the same %d checks have shown nothing new for %s", distinct(g.recent), unchanged.Round(time.Minute))
			case !g.nudged && unchanged >= pollNudgeAfter:
				g.nudged = true
				return loopNudge, fmt.Sprintf("the same %d checks have shown nothing new for %s", distinct(g.recent), unchanged.Round(time.Minute))
			}
			cycling = false
		}
	}

	var why string
	switch {
	case g.failRepeat >= failedRepeatLimit:
		why = fmt.Sprintf("the same failing call (%s) returned the same error %d times in a row", callNames(uses), g.failRepeat)
	case g.repeats >= identicalRepeatLimit:
		why = fmt.Sprintf("the same call (%s) returned identical results %d times in a row", callNames(uses), g.repeats)
	case cycling:
		why = fmt.Sprintf("the last %d tool batches only cycled through %d calls already made, with no new result", cycleWindow, distinct(g.recent))
	default:
		return loopOK, ""
	}
	if !g.nudged {
		g.nudged = true
		// Fresh evidence is required for a stop: reset the counters.
		g.repeats, g.failRepeat, g.sinceNovel = 0, 0, 0
		g.recent, g.recentAt = nil, nil
		return loopNudge, why
	}
	return loopStop, why
}

func distinct(sigs []string) int {
	m := map[string]bool{}
	for _, s := range sigs {
		m[s] = true
	}
	return len(m)
}

func callNames(uses []wire.Block) string {
	names := make([]string, 0, len(uses))
	for _, u := range uses {
		names = append(names, u.Name)
	}
	return strings.Join(names, ", ")
}

// loopNudgeText is what the model sees on the first detection.
func loopNudgeText(why string) string {
	return "[runtime: possible loop — " + why + ". Repeating it will not change the outcome. " +
		"Take a different approach, or if you are blocked, say so plainly (ask_user if you need the user). " +
		"If the requested work is complete, stop and report.]"
}

// changedState reports whether a batch successfully changed the workspace:
// an edit or patch whose result is not an error.
func changedState(uses, results []wire.Block) bool {
	ok := map[string]bool{}
	for _, r := range results {
		if !r.IsError {
			ok[r.ToolUseID] = true
		}
	}
	for _, u := range uses {
		if (u.Name == tools.EditFile || u.Name == tools.ApplyPatch) && ok[u.ID] {
			return true
		}
	}
	return false
}
