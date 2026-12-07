package sandbox

import (
	"errors"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"testing"
)

// requireSandbox is sandboxtest.Require for this package's own tests (which
// cannot import sandboxtest: it imports this package). Same verdict function.
func requireSandbox(t *testing.T) {
	t.Helper()
	run, fail, msg := VerdictForTest(Probe(), os.Getenv(TestRequireEnv) == "1", true)
	switch {
	case run:
	case fail:
		t.Fatal(msg)
	default:
		t.Skip(msg)
	}
}

// The probe's interpretation: success is available; Seatbelt's nesting error
// is Nested (an outer sandbox), never "no backend"; any other failure is
// unavailable but not nested.
func TestClassifyProbe(t *testing.T) {
	t.Setenv(MarkerEnv, "")
	t.Setenv("CODEX_SANDBOX", "")
	if a := classifyProbe("seatbelt", nil, ""); !a.OK || a.Nested || a.Backend != "seatbelt" {
		t.Fatalf("success = %+v", a)
	}
	exit71 := errors.New("exit status 71")
	a := classifyProbe("seatbelt", exit71, "sandbox-exec: sandbox_apply: Operation not permitted\n")
	if a.OK || !a.Nested || !strings.Contains(a.Reason, "cannot be nested") {
		t.Fatalf("nested = %+v", a)
	}
	if a := classifyProbe("seatbelt", exit71, "some other failure"); a.OK || a.Nested {
		t.Fatalf("other failure = %+v, want unavailable and not nested", a)
	}
}

// Environment markers label a nested result (Codex's CODEX_SANDBOX, memcode's
// own MEMCODE_SANDBOX_ACTIVE) but never decide it: a marker with a working
// probe is still available.
func TestProbeMarkersLabelButDoNotDecide(t *testing.T) {
	t.Setenv(MarkerEnv, "")
	t.Setenv("CODEX_SANDBOX", "seatbelt")
	a := classifyProbe("seatbelt", errors.New("exit status 71"), "sandbox_apply: Operation not permitted")
	if !a.Nested || !strings.Contains(a.Marker, "CODEX_SANDBOX=seatbelt") || !strings.Contains(a.Reason, "Codex") {
		t.Fatalf("codex marker not named: %+v", a)
	}
	t.Setenv("CODEX_SANDBOX", "")
	t.Setenv(MarkerEnv, "seatbelt")
	if a := classifyProbe("seatbelt", nil, ""); !a.OK {
		t.Fatalf("a marker must not override a working probe: %+v", a)
	}
}

// The single test policy: available runs; unavailable skips with the standard
// prefix; unavailable while CI requires the sandbox FAILS (no hidden skips).
// Execution-only tests still run with no backend (commands run unwrapped) and
// skip only when nested.
func TestVerdictForTest(t *testing.T) {
	if run, fail, _ := VerdictForTest(Availability{OK: true}, true, true); !run || fail {
		t.Fatal("available must run")
	}
	nested := Availability{Backend: "seatbelt", Nested: true, Reason: "nested"}
	for _, enforcement := range []bool{true, false} {
		run, fail, msg := VerdictForTest(nested, false, enforcement)
		if run || fail || !strings.HasPrefix(msg, TestSkipPrefix) {
			t.Fatalf("nested, enforcement=%v = run %v fail %v %q; want a %s skip", enforcement, run, fail, msg, TestSkipPrefix)
		}
		run, fail, msg = VerdictForTest(nested, true, enforcement)
		if run || !fail || !strings.Contains(msg, TestRequireEnv) {
			t.Fatalf("nested, required = run %v fail %v %q; want a failure", run, fail, msg)
		}
	}
	noBackend := Availability{Reason: "bubblewrap (bwrap) is not installed"}
	if run, _, _ := VerdictForTest(noBackend, false, false); !run {
		t.Fatal("execution-only tests must still run with no backend (commands run unwrapped)")
	}
	if run, _, _ := VerdictForTest(noBackend, false, true); run {
		t.Fatal("containment tests must not run without a sandbox")
	}
}

// Nested: commands that need the sandbox are refused up front (fail closed),
// Supported is false (mcp_code_exec gates as unsandboxed), and Wrap still
// wraps, so a caller that skipped Blocked fails closed instead of running
// the command unconfined.
func TestNestedFailsClosed(t *testing.T) {
	restore := SetProbeForTesting(Availability{Backend: "seatbelt", Nested: true, Reason: "outer sandbox"})
	defer restore()
	ro := Policy{Mode: ReadOnly, Root: t.TempDir(), Shield: ShieldFor(t.TempDir())}
	if err := Blocked(ro); !errors.Is(err, ErrNested) {
		t.Fatalf("Blocked(nested) = %v, want ErrNested", err)
	}
	if !strings.Contains(NestedRefusal(Blocked(ro)), "outside_sandbox") {
		t.Fatal("the refusal must name the approved way out")
	}
	if Supported(ro) {
		t.Fatal("Supported must be false when the sandbox cannot start")
	}
	if err := Blocked(Policy{Mode: Off}); err != nil {
		t.Fatalf("a policy that wraps nothing is never blocked: %v", err)
	}
	if runtime.GOOS == "darwin" {
		if _, ok := Wrap("true", ro); !ok {
			t.Fatal("Wrap must still wrap when nested (fail closed)")
		}
	}
	restore()
	defer SetProbeForTesting(Availability{Backend: "seatbelt", OK: true})()
	if err := Blocked(ro); err != nil {
		t.Fatalf("Blocked with a working sandbox = %v", err)
	}
}

// Every wrapped line carries the marker so descendants know they are confined.
func TestWrapCarriesMarker(t *testing.T) {
	line, ok := Wrap("true", Policy{Mode: ReadOnly, Root: t.TempDir()})
	if !ok {
		t.Skip("no sandbox backend on this platform")
	}
	if !strings.HasPrefix(line, MarkerEnv+"=") {
		t.Fatalf("wrapped line does not set %s: %s", MarkerEnv, line)
	}
}

// Real nesting, end to end: a process under memcode's sandbox sees the marker,
// and trying to start Seatbelt again fails with exactly the signature the
// probe classifies as Nested.
func TestNestedSeatbeltIsRecognized(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("Seatbelt nesting is macOS-specific")
	}
	requireSandbox(t)
	line, _ := Wrap(`echo "marker=$`+MarkerEnv+`"; `+seatbeltBin+` -p '(version 1)(allow default)' /usr/bin/true`, Policy{Mode: ReadOnly, Root: t.TempDir()})
	out, err := exec.Command("/bin/sh", "-c", line).CombinedOutput()
	if !strings.Contains(string(out), "marker=seatbelt") {
		t.Fatalf("sandboxed process did not see %s=seatbelt: %s", MarkerEnv, out)
	}
	if a := classifyProbe("seatbelt", err, string(out)); !a.Nested {
		t.Fatalf("inner probe = %+v (err %v, out %q); want Nested", a, err, out)
	}
}
