package main

import (
	"strings"
	"testing"

	"github.com/memcode-ai/memcode/internal/sandbox"
)

// Sandbox-blocked skips are counted apart from passes, failures and ordinary
// skips; a failure makes the run fail.
func TestSummarizeSeparatesEnvironmentBlocked(t *testing.T) {
	in := strings.Join([]string{
		`{"Action":"pass","Package":"p","Test":"TestOK"}`,
		`{"Action":"output","Package":"p","Test":"TestSbx","Output":"    x_test.go:1: ` + sandbox.TestSkipPrefix + ` nested\n"}`,
		`{"Action":"skip","Package":"p","Test":"TestSbx"}`,
		`{"Action":"output","Package":"p","Test":"TestPy","Output":"python3 not on PATH\n"}`,
		`{"Action":"skip","Package":"p","Test":"TestPy"}`,
		`{"Action":"output","Package":"p","Test":"TestBad","Output":"boom\n"}`,
		`{"Action":"fail","Package":"p","Test":"TestBad"}`,
		`{"Action":"fail","Package":"p"}`,
	}, "\n")
	var out strings.Builder
	r, err := summarize(strings.NewReader(in), &out)
	if err != nil {
		t.Fatal(err)
	}
	if r.passed != 1 || r.skipped != 1 || len(r.sandboxBlocked) != 1 || len(r.failed) != 1 || len(r.failedPkgs) != 1 {
		t.Fatalf("report = %+v", r)
	}
	s := out.String()
	for _, want := range []string{"--- FAIL p.TestBad", "boom", "ENVIRONMENT-BLOCKED", "p.TestSbx", "passed 1 · failed 1 · environment-blocked 1 · other skips 1"} {
		if !strings.Contains(s, want) {
			t.Errorf("report missing %q:\n%s", want, s)
		}
	}
}
