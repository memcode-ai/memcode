// Command testreport summarizes `go test -json` output with three outcomes
// kept apart: passed, failed, and ENVIRONMENT-BLOCKED (tests skipped because
// memcode's OS sandbox cannot start here, e.g. nested inside another
// Seatbelt sandbox). Other skips are counted separately. It exits non-zero
// when anything failed, so a pipe into it is a complete test gate:
//
//	go test -json ./... | go run ./tools/testreport
package main

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"sort"
	"strings"

	"github.com/memcode-ai/memcode/internal/sandbox"
)

type event struct {
	Action  string
	Package string
	Test    string
	Output  string
}

type report struct {
	passed, skipped        int
	failed, sandboxBlocked []string
	failedPkgs             []string
	failOutput             map[string]*strings.Builder
}

func main() {
	r, err := summarize(os.Stdin, os.Stdout)
	if err != nil {
		fmt.Fprintln(os.Stderr, "testreport:", err)
		os.Exit(2)
	}
	if len(r.failed) > 0 || len(r.failedPkgs) > 0 {
		os.Exit(1)
	}
}

func summarize(in io.Reader, out io.Writer) (*report, error) {
	r := &report{failOutput: map[string]*strings.Builder{}}
	output := map[string]*strings.Builder{} // per test, until its outcome
	sc := bufio.NewScanner(in)
	sc.Buffer(make([]byte, 1<<20), 16<<20)
	for sc.Scan() {
		var e event
		if json.Unmarshal(sc.Bytes(), &e) != nil {
			fmt.Fprintln(out, sc.Text()) // build errors etc. arrive as plain text
			continue
		}
		key := e.Package + "." + e.Test
		switch e.Action {
		case "build-output": // compile errors (go 1.24+): show them verbatim
			fmt.Fprint(out, e.Output)
		case "output":
			if e.Test == "" {
				continue
			}
			b := output[key]
			if b == nil {
				b = &strings.Builder{}
				output[key] = b
			}
			b.WriteString(e.Output)
		case "pass":
			if e.Test != "" {
				r.passed++
			}
			delete(output, key)
		case "skip":
			if e.Test != "" {
				if b := output[key]; b != nil && strings.Contains(b.String(), sandbox.TestSkipPrefix) {
					r.sandboxBlocked = append(r.sandboxBlocked, key)
				} else {
					r.skipped++
				}
			}
			delete(output, key)
		case "fail":
			if e.Test == "" {
				r.failedPkgs = append(r.failedPkgs, e.Package)
				continue
			}
			r.failed = append(r.failed, key)
			r.failOutput[key] = output[key]
			delete(output, key)
		}
	}
	if err := sc.Err(); err != nil {
		return nil, err
	}
	r.print(out)
	return r, nil
}

func (r *report) print(out io.Writer) {
	sort.Strings(r.failed)
	sort.Strings(r.sandboxBlocked)
	for _, k := range r.failed {
		fmt.Fprintf(out, "\n--- FAIL %s\n", k)
		if b := r.failOutput[k]; b != nil {
			fmt.Fprint(out, b.String())
		}
	}
	if len(r.sandboxBlocked) > 0 {
		fmt.Fprintf(out, "\nENVIRONMENT-BLOCKED (memcode's OS sandbox cannot start here, not a pass or a failure):\n")
		for _, k := range r.sandboxBlocked {
			fmt.Fprintf(out, "  %s\n", k)
		}
		fmt.Fprintf(out, "  → run scripts/test-host.sh outside memcode's sandbox (bash with outside_sandbox: true) to execute them\n")
	}
	fmt.Fprintf(out, "\npassed %d · failed %d · environment-blocked %d · other skips %d",
		r.passed, len(r.failed), len(r.sandboxBlocked), r.skipped)
	if n := len(r.failedPkgs); n > 0 {
		fmt.Fprintf(out, " · failed packages %d (%s)", n, strings.Join(r.failedPkgs, ", "))
	}
	fmt.Fprintln(out)
}
