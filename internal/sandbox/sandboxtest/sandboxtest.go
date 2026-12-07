// Package sandboxtest is the ONE place tests decide whether memcode's OS
// sandbox can run here. A test that needs the real sandbox (enforcement
// checks, or anything that executes a wrapped command) calls Require first.
//
//   - sandbox available            → the test runs.
//   - unavailable (nested, no bwrap) → the test is SKIPPED with a reason that
//     starts with SkipPrefix, so reports count it as environment-blocked,
//     never as a pass or a failure.
//   - unavailable but RequireEnv=1 → the test FAILS. CI sets this where a
//     sandbox must exist, so a broken backend cannot hide behind skips.
//
// Under memcode's own sandbox (every agent bash call) Seatbelt cannot nest,
// so these tests skip; run them on the host with scripts/test-host.sh.
package sandboxtest

import (
	"os"
	"testing"

	"github.com/memcode-ai/memcode/internal/sandbox"
)

// RequireEnv makes an unavailable sandbox a test failure instead of a skip.
const RequireEnv = sandbox.TestRequireEnv

// SkipPrefix starts every environment-blocked skip message.
const SkipPrefix = sandbox.TestSkipPrefix

// Require is for tests that check containment itself: they run only where
// memcode's sandbox actually works (else skip, or fail with RequireEnv=1).
func Require(t testing.TB) { t.Helper(); decide(t, true) }

// RequireExecution is for tests that merely run commands through memcode's
// sandboxed paths. They run wherever those commands execute — including
// platforms with no backend, where commands run unwrapped — and skip only when
// memcode is nested inside another sandbox and refuses to run them.
func RequireExecution(t testing.TB) { t.Helper(); decide(t, false) }

func decide(t testing.TB, enforcement bool) {
	t.Helper()
	run, fail, msg := sandbox.VerdictForTest(sandbox.Probe(), os.Getenv(RequireEnv) == "1", enforcement)
	switch {
	case run:
	case fail:
		t.Fatal(msg)
	default:
		t.Skip(msg)
	}
}
