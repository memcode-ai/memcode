package sandbox

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"sync"
	"time"
)

// MarkerEnv is set to the backend name ("seatbelt" or "bwrap") in every
// process memcode starts under its OS sandbox — the equivalent of Codex's
// CODEX_SANDBOX=seatbelt. A process that inherits it knows it is already
// confined. It is deliberately NOT EnvVar (MEMCODE_SANDBOX), which is the
// user's on/off/workspace switch: overwriting that in children would silently
// change a nested memcode's policy.
const MarkerEnv = "MEMCODE_SANDBOX_ACTIVE"

// externalMarkers are environment markers other agents set on the processes
// they sandbox. Like MarkerEnv they only explain a failed probe; the probe
// itself is authoritative.
var externalMarkers = []struct{ env, value, who string }{
	{MarkerEnv, "", "memcode's own sandbox"},
	{"CODEX_SANDBOX", "seatbelt", "the Codex sandbox"},
}

// Availability is whether this process can start memcode's OS sandbox.
type Availability struct {
	Backend string // "seatbelt", "bwrap", or "" (no backend on this platform)
	OK      bool   // a sandbox can actually be applied here
	// Nested: the backend exists but refuses to start because this process is
	// already confined by another sandbox (macOS Seatbelt cannot nest).
	Nested bool
	Marker string // the external-sandbox marker that explains Nested, if any
	Reason string // human-readable why-not when !OK
}

// ErrNested is returned (wrapped) by Blocked: the policy needs memcode's
// sandbox, and the process is already inside another one.
var ErrNested = errors.New("memcode is running inside another OS sandbox and cannot apply its own")

var (
	probeOnce     sync.Once
	probeResult   Availability
	probeOverride *Availability
	probeMu       sync.RWMutex
)

// Probe reports, once per process, whether memcode's sandbox can actually
// start here. It runs the backend with an allow-everything profile: success
// means wrapped commands will run; "sandbox_apply: Operation not permitted"
// means an outer sandbox already confines this process. Environment markers
// only label the result — they are not trusted on their own.
func Probe() Availability {
	probeMu.RLock()
	if o := probeOverride; o != nil {
		probeMu.RUnlock()
		return *o
	}
	probeMu.RUnlock()
	probeOnce.Do(func() { probeResult = probeNow() })
	return probeResult
}

// SetProbeForTesting replaces Probe's result until the returned restore runs.
// Tests use it to exercise the nested path on any machine.
func SetProbeForTesting(a Availability) (restore func()) {
	probeMu.Lock()
	prev := probeOverride
	probeOverride = &a
	probeMu.Unlock()
	return func() {
		probeMu.Lock()
		probeOverride = prev
		probeMu.Unlock()
	}
}

func probeNow() Availability {
	switch runtime.GOOS {
	case "darwin":
		if _, err := os.Stat(seatbeltBin); err != nil {
			return Availability{Reason: "sandbox-exec not found"}
		}
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		out, err := exec.CommandContext(ctx, seatbeltBin, "-p", "(version 1)(allow default)", "/usr/bin/true").CombinedOutput()
		return classifyProbe("seatbelt", err, string(out))
	case "linux":
		if _, err := exec.LookPath("bwrap"); err != nil {
			return Availability{Reason: "bubblewrap (bwrap) is not installed"}
		}
		if bwrapWorks() {
			return Availability{Backend: "bwrap", OK: true}
		}
		a := Availability{Backend: "bwrap", Reason: "bubblewrap cannot create namespaces here"}
		if m := externalMarker(); m != "" {
			a.Nested, a.Marker = true, m
			a.Reason += " (inside " + m + ")"
		}
		return a
	}
	return Availability{Reason: "no OS sandbox backend on " + runtime.GOOS}
}

// classifyProbe interprets the probe run. Pure, so the nested signature is
// regression-tested without needing an outer sandbox.
func classifyProbe(backend string, err error, output string) Availability {
	if err == nil {
		return Availability{Backend: backend, OK: true}
	}
	a := Availability{Backend: backend, Reason: fmt.Sprintf("%s probe failed: %v %s", backend, err, strings.TrimSpace(output))}
	if NestingFailure(output) {
		a.Nested = true
		a.Marker = externalMarker()
		a.Reason = "this process is already inside an OS sandbox"
		if a.Marker != "" {
			a.Reason += " (" + a.Marker + ")"
		}
		a.Reason += ", and macOS Seatbelt cannot be nested"
	}
	return a
}

// externalMarker names the sandbox an environment marker says we are in.
func externalMarker() string {
	for _, m := range externalMarkers {
		v := os.Getenv(m.env)
		if v != "" && (m.value == "" || v == m.value) {
			return m.who + " " + m.env + "=" + v
		}
	}
	return ""
}

// Blocked reports whether p needs memcode's sandbox but this process cannot
// apply it because it is nested in another one. Callers refuse up front with
// this error instead of running a command that would only fail with
// sandbox_apply — and never fall back to running it unconfined. The one way
// out is an explicitly approved outside-sandbox run.
func Blocked(p Policy) error {
	if p.Mode == Off && p.Shield == nil {
		return nil
	}
	if a := Probe(); a.Nested {
		return fmt.Errorf("%w: %s", ErrNested, a.Reason)
	}
	return nil
}

// NestedRefusal is the agent-facing message for a Blocked command.
func NestedRefusal(err error) string {
	return "not run: " + err.Error() + ". memcode does not run commands unconfined on its own. " +
		"If this command is needed, run it again with outside_sandbox: true (the user is asked first), " +
		"or start memcode outside the other sandbox."
}

// Test policy, shared by package sandboxtest and this package's own tests
// (which cannot import sandboxtest without a cycle).
const (
	// TestRequireEnv=1 turns an unavailable sandbox into a test failure (CI).
	TestRequireEnv = "MEMCODE_TEST_REQUIRE_SANDBOX"
	// TestSkipPrefix starts every environment-blocked skip message, so test
	// reports count those skips apart from passes and failures.
	TestSkipPrefix = "SANDBOX-UNAVAILABLE:"
)

// VerdictForTest decides what a sandbox-dependent test does: run, fail (the
// sandbox is required but missing), or skip with a standard reason.
// enforcement=true: the test checks containment itself, so it needs a working
// sandbox. enforcement=false: the test only needs commands to EXECUTE, which
// they do unless memcode is nested (no backend → they run unwrapped, the
// documented fail-open), so it runs everywhere except nested.
func VerdictForTest(a Availability, required, enforcement bool) (run, fail bool, msg string) {
	if a.OK || (!enforcement && !a.Nested) {
		return true, false, ""
	}
	if required {
		return false, true, fmt.Sprintf("%s=1 but memcode's OS sandbox is unavailable: %s", TestRequireEnv, a.Reason)
	}
	return false, false, fmt.Sprintf("%s %s; run scripts/test-host.sh outside memcode's sandbox to execute it", TestSkipPrefix, a.Reason)
}
