package runtime

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/memcode-ai/memcode/internal/agent/tools"
)

// runTestsTool runs the repo's tests and returns a STRUCTURED pass/fail summary — the
// counts plus the failing test names and their output — instead of a raw log the model
// has to scan. It auto-detects the runner from the repo, running Go's structured -json
// output when it's a Go module (per-test results, precise), and a generic run for
// pytest/jest (summary line + tail). Marks the verify metric like a `go test` bash run.
func (s *Session) runTestsTool(ctx context.Context, input json.RawMessage) toolResult {
	var in tools.RunTestsInput
	if err := json.Unmarshal(input, &in); err != nil {
		return errResult(err.Error())
	}
	cctx, cancel := context.WithTimeout(ctx, bashTimeout)
	defer cancel()

	if in.Path == "" {
		if detectExplicitRunner(s.root) == "" {
			if roots := resolveAffectedTestRoots(s.root, s.turn.editedPaths); len(roots) > 0 {
				if len(roots) == 1 {
					return s.runTestsInDir(cctx, roots[0], "", in)
				}
				var out strings.Builder
				anyErr := false
				for i, dir := range roots {
					if i > 0 {
						out.WriteString("\n\n")
					}
					rel, err := filepath.Rel(s.root, dir)
					if err != nil || rel == "." {
						rel = dir
					}
					fmt.Fprintf(&out, "== %s ==\n", filepath.ToSlash(rel))
					res := s.runTestsInDir(cctx, dir, "", in)
					if res.isError {
						anyErr = true
					}
					out.WriteString(res.text())
				}
				s.markVerified(!anyErr)
				if anyErr {
					return errResult(out.String())
				}
				return textResult(out.String())
			}
			subprojects := discoverSubprojects(s.root)
			if len(subprojects) > 1 {
				var names []string
				for _, sp := range subprojects {
					rel, err := filepath.Rel(s.root, sp.dir)
					if err != nil {
						rel = sp.dir
					}
					names = append(names, fmt.Sprintf("%s (%s)", filepath.ToSlash(rel), sp.runner))
				}
				return errResult("multiple independent projects found under workspace root (" +
					strings.Join(names, ", ") + "); specify path to target one project.")
			}
			if len(subprojects) == 1 {
				return s.runTestsInDir(cctx, subprojects[0].dir, subprojects[0].runner, in)
			}
		}
		return s.runTestsInDir(cctx, s.root, "", in)
	}

	workDir, relPath, runner, err := resolveTestTarget(s.root, in.Path)
	if err != nil {
		return errResult(err.Error())
	}
	in.Path = relPath
	return s.runTestsInDir(cctx, workDir, runner, in)
}

func (s *Session) runTestsInDir(ctx context.Context, workDir, runner string, in tools.RunTestsInput) toolResult {
	if runner == "" {
		runner = detectTestRunner(workDir)
	}
	switch runner {
	case "go":
		return s.runGoTests(ctx, workDir, in)
	case "pytest":
		return s.runGenericTests(ctx, workDir, "pytest", pytestArgs(in), in)
	case "unittest":
		return s.runGenericTests(ctx, workDir, pythonBin(), unittestArgs(in), in)
	case "jest":
		return s.runGenericTests(ctx, workDir, "npx", jestArgs(in), in)
	case "npm":
		return s.runGenericTests(ctx, workDir, "npm", []string{"test", "--silent"}, in)
	case "cargo":
		return s.runGenericTests(ctx, workDir, "cargo", cargoArgs(in), in)
	case "make":
		return s.runGenericTests(ctx, workDir, "make", []string{"test"}, in)
	default:
		return errResult("run_tests couldn't detect a test runner here (go.mod, pyproject.toml, Python test files, package.json, Cargo.toml or a Makefile test target). " +
			"Run the project's tests with bash instead: a passing bash test run counts as verification, including for completing the final todo.")
	}
}

// resolveAffectedTestRoots returns sorted unique sub-project roots for the
// files edited in the current turn when s.root is a multi-repo parent.
func resolveAffectedTestRoots(root string, edited map[string]bool) []string {
	seen := map[string]bool{}
	var roots []string
	for p := range edited {
		dir, _ := resolveTestRoot(root, p)
		if dir == root && detectTestRunner(root) == "" {
			continue
		}
		if !seen[dir] {
			seen[dir] = true
			roots = append(roots, dir)
		}
	}
	sort.Strings(roots)
	return roots
}

// resolveTestRoot finds the nearest enclosing project/module root for path.
func resolveTestRoot(root, path string) (string, string) {
	dir, rel, _, err := resolveTestTarget(root, path)
	if err != nil {
		// Synthetic/deleted paths (e.g. from editedPaths) still map to their enclosing manifest.
		cleanRoot := filepath.Clean(root)
		cand := filepath.Clean(filepath.Join(cleanRoot, strings.TrimSuffix(strings.TrimSuffix(path, "/..."), "...")))
		for d := cand; len(d) >= len(cleanRoot) && (d == cleanRoot || strings.HasPrefix(d, cleanRoot+string(filepath.Separator))); d = filepath.Dir(d) {
			if detectExplicitRunner(d) != "" {
				return d, formatTargetRel(d, cand, false, path, detectExplicitRunner(d))
			}
			if d == cleanRoot {
				break
			}
		}
		return root, path
	}
	return dir, rel
}

func resolveTestTarget(root, path string) (string, string, string, error) {
	cleanRoot := filepath.Clean(root)
	if path == "" {
		return cleanRoot, "", detectTestRunner(cleanRoot), nil
	}
	trimmed := strings.TrimSuffix(path, "/...")
	trimmed = strings.TrimSuffix(trimmed, "...")
	if trimmed == "" {
		trimmed = "."
	}
	var absTarget string
	if filepath.IsAbs(trimmed) {
		absTarget = filepath.Clean(trimmed)
	} else {
		absTarget = filepath.Clean(filepath.Join(cleanRoot, trimmed))
	}
	if absTarget != cleanRoot && !strings.HasPrefix(absTarget, cleanRoot+string(filepath.Separator)) {
		return "", "", "", fmt.Errorf("test target %q is outside workspace root %q", path, cleanRoot)
	}
	st, err := os.Stat(absTarget)
	if err != nil {
		return "", "", "", fmt.Errorf("test target %q does not exist", path)
	}
	startDir := absTarget
	if !st.IsDir() {
		startDir = filepath.Dir(absTarget)
	}
	lang := inferTargetLanguage(absTarget, st.IsDir(), path)

	// Pass 1: walk upward looking for explicit project manifests, preferring
	// a manifest that matches the target language if one exists.
	var firstExplicitDir, firstExplicitRunner string
	for d := startDir; ; d = filepath.Dir(d) {
		if r := matchingExplicitRunner(d, lang); r != "" {
			return d, formatTargetRel(d, absTarget, st.IsDir(), path, r), r, nil
		}
		if firstExplicitDir == "" {
			if r := detectExplicitRunner(d); r != "" {
				firstExplicitDir, firstExplicitRunner = d, r
			}
		}
		if d == cleanRoot || len(d) <= len(cleanRoot) {
			break
		}
	}
	if firstExplicitDir != "" && (lang == "" || lang == runnerLanguage(firstExplicitRunner)) {
		return firstExplicitDir, formatTargetRel(firstExplicitDir, absTarget, st.IsDir(), path, firstExplicitRunner), firstExplicitRunner, nil
	}

	// Pass 2: no matching explicit manifest; walk upward for heuristic Python
	// test layout, stopping at the nearest directory (never jumping across
	// sibling repos via parent-level globbing unless at startDir).
	for d := startDir; ; d = filepath.Dir(d) {
		if d != cleanRoot || startDir == cleanRoot {
			if r := detectPythonRunner(d); r != "" {
				// If target is inside a conventional tests/ or test/ subdir and its parent
				// is the enclosing Python project root (not workspace root), anchor at parent.
				if base := filepath.Base(d); (base == "tests" || base == "test") && d != cleanRoot {
					parent := filepath.Dir(d)
					if (parent != cleanRoot || startDir == cleanRoot) && detectPythonRunner(parent) != "" {
						d = parent
					}
				}
				return d, formatTargetRel(d, absTarget, st.IsDir(), path, r), r, nil
			}
		}
		if d == cleanRoot || len(d) <= len(cleanRoot) {
			break
		}
	}

	if firstExplicitDir != "" {
		return firstExplicitDir, formatTargetRel(firstExplicitDir, absTarget, st.IsDir(), path, firstExplicitRunner), firstExplicitRunner, nil
	}
	return "", "", "", fmt.Errorf("could not detect a project root or test runner for %q", path)
}

func formatTargetRel(projectDir, absTarget string, isDir bool, origPath, runner string) string {
	// Go expects package paths, not individual .go files (which exclude sibling files).
	target := absTarget
	if runner == "go" && !isDir && strings.HasSuffix(absTarget, ".go") {
		target = filepath.Dir(absTarget)
		isDir = true
	}
	rel, err := filepath.Rel(projectDir, target)
	if err != nil || rel == "." {
		if strings.HasSuffix(origPath, "/...") || strings.HasSuffix(origPath, "...") {
			return "./..."
		}
		return ""
	}
	rel = filepath.ToSlash(rel)
	if runner == "go" {
		rel = "./" + rel
		if strings.HasSuffix(origPath, "/...") {
			rel += "/..."
		}
	}
	return rel
}

func inferTargetLanguage(absTarget string, isDir bool, origPath string) string {
	if strings.HasSuffix(origPath, "/...") || strings.HasSuffix(origPath, "...") {
		return "go"
	}
	if !isDir {
		switch filepath.Ext(absTarget) {
		case ".go":
			return "go"
		case ".py":
			return "python"
		case ".js", ".jsx", ".ts", ".tsx", ".mjs", ".cjs":
			return "js"
		case ".rs":
			return "rust"
		}
		return ""
	}
	entries, err := os.ReadDir(absTarget)
	if err != nil {
		return ""
	}
	var hasGo, hasPy, hasJS, hasRS bool
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		switch filepath.Ext(e.Name()) {
		case ".go":
			hasGo = true
		case ".py":
			hasPy = true
		case ".js", ".jsx", ".ts", ".tsx":
			hasJS = true
		case ".rs":
			hasRS = true
		}
	}
	count := 0
	lang := ""
	for _, pair := range []struct {
		ok   bool
		name string
	}{{hasGo, "go"}, {hasPy, "python"}, {hasJS, "js"}, {hasRS, "rust"}} {
		if pair.ok {
			count++
			lang = pair.name
		}
	}
	if count == 1 {
		return lang
	}
	return ""
}

func runnerLanguage(runner string) string {
	switch runner {
	case "go":
		return "go"
	case "pytest", "unittest":
		return "python"
	case "jest", "npm":
		return "js"
	case "cargo":
		return "rust"
	default:
		return ""
	}
}

func matchingExplicitRunner(dir, lang string) string {
	if lang == "" {
		return detectExplicitRunner(dir)
	}
	switch lang {
	case "go":
		if exists(filepath.Join(dir, "go.mod")) {
			return "go"
		}
	case "python":
		if exists(filepath.Join(dir, "pyproject.toml")) || exists(filepath.Join(dir, "pytest.ini")) || exists(filepath.Join(dir, "setup.cfg")) {
			return "pytest"
		}
	case "js":
		if b, err := os.ReadFile(filepath.Join(dir, "package.json")); err == nil {
			s := string(b)
			if strings.Contains(s, "\"jest\"") || strings.Contains(s, "\"vitest\"") {
				return "jest"
			}
			if hasNpmTestScript(b) {
				return "npm"
			}
		}
	case "rust":
		if exists(filepath.Join(dir, "Cargo.toml")) {
			return "cargo"
		}
	}
	return ""
}

type subproject struct {
	dir    string
	runner string
}

func discoverSubprojects(root string) []subproject {
	entries, err := os.ReadDir(root)
	if err != nil {
		return nil
	}
	var out []subproject
	for _, e := range entries {
		if !e.IsDir() || strings.HasPrefix(e.Name(), ".") {
			continue
		}
		d := filepath.Join(root, e.Name())
		if r := detectExplicitRunner(d); r != "" {
			out = append(out, subproject{dir: d, runner: r})
		} else if r := detectPythonRunner(d); r != "" {
			out = append(out, subproject{dir: d, runner: r})
		}
	}
	return out
}

func detectPythonRunner(root string) string {
	if hasPythonTests(root) {
		if _, err := exec.LookPath("pytest"); err == nil {
			return "pytest"
		}
		return "unittest"
	}
	return ""
}

// detectExplicitRunner picks a runner strictly from explicit project manifests.
func detectExplicitRunner(root string) string {
	if exists(filepath.Join(root, "go.mod")) {
		return "go"
	}
	if exists(filepath.Join(root, "pyproject.toml")) || exists(filepath.Join(root, "pytest.ini")) || exists(filepath.Join(root, "setup.cfg")) {
		return "pytest"
	}
	if b, err := os.ReadFile(filepath.Join(root, "package.json")); err == nil {
		s := string(b)
		if strings.Contains(s, "\"jest\"") || strings.Contains(s, "\"vitest\"") {
			return "jest"
		}
		if hasNpmTestScript(b) {
			return "npm"
		}
	}
	if exists(filepath.Join(root, "Cargo.toml")) {
		return "cargo"
	}
	if hasMakeTestTarget(filepath.Join(root, "Makefile")) {
		return "make"
	}
	return ""
}

// detectTestRunner picks a runner from repo markers, most specific first: explicit
// manifests first, then Python test files (pytest when installed, else unittest).
func detectTestRunner(root string) string {
	if r := detectExplicitRunner(root); r != "" {
		return r
	}
	return detectPythonRunner(root)
}

// hasPythonTests reports test_*.py / *_test.py files at the root, in tests/ or
// test/, or one package level down (pkg/tests/), the layouts unittest and
// pytest discover.
func hasPythonTests(root string) bool {
	for _, pat := range []string{"test_*.py", "*_test.py", "tests/test_*.py", "test/test_*.py", "*/tests/test_*.py", "*/test_*.py"} {
		if m, _ := filepath.Glob(filepath.Join(root, pat)); len(m) > 0 {
			return true
		}
	}
	return false
}

// hasNpmTestScript reports a real "test" script (not npm init's placeholder
// that only prints "no test specified" and exits 1).
func hasNpmTestScript(pkg []byte) bool {
	var p struct {
		Scripts map[string]string `json:"scripts"`
	}
	if json.Unmarshal(pkg, &p) != nil {
		return false
	}
	t := strings.TrimSpace(p.Scripts["test"])
	return t != "" && !strings.Contains(t, "no test specified")
}

// hasMakeTestTarget reports a Makefile with a `test:` target.
func hasMakeTestTarget(path string) bool {
	b, err := os.ReadFile(path)
	if err != nil {
		return false
	}
	for _, line := range strings.Split(string(b), "\n") {
		if strings.HasPrefix(line, "test:") {
			return true
		}
	}
	return false
}

// pythonBin is the interpreter for unittest runs: python3 where it exists.
func pythonBin() string {
	if _, err := exec.LookPath("python3"); err == nil {
		return "python3"
	}
	return "python"
}

func unittestArgs(in tools.RunTestsInput) []string {
	args := []string{"-m", "unittest"}
	if in.Run != "" {
		return append(args, "-k", in.Run)
	}
	if in.Path != "" && strings.HasSuffix(in.Path, ".py") {
		return append(args, in.Path)
	}
	args = append(args, "discover")
	if in.Path != "" {
		args = append(args, "-s", in.Path)
	}
	return args
}

func cargoArgs(in tools.RunTestsInput) []string {
	args := []string{"test", "-q"}
	if in.Run != "" {
		args = append(args, in.Run)
	}
	return args
}

func exists(p string) bool { _, err := os.Stat(p); return err == nil }

// goTestEvent is one line of `go test -json` output.
type goTestEvent struct {
	Action  string `json:"Action"` // run | pass | fail | skip | output
	Package string `json:"Package"`
	Test    string `json:"Test"`
	Output  string `json:"Output"`
}

// runGoTests runs `go test -json` and reduces the event stream to a structured summary:
// pass/fail/skip counts and, for each failing test, its captured output.
func (s *Session) runGoTests(ctx context.Context, dir string, in tools.RunTestsInput) toolResult {
	pkg := "./..."
	if in.Path != "" {
		pkg = in.Path
	}
	args := []string{"test", "-json"}
	if in.Run != "" {
		args = append(args, "-run", in.Run)
	}
	args = append(args, pkg)
	start := time.Now()
	out, runErr := s.runToolProcess(ctx, dir, "go", args...)
	dur := time.Since(start).Round(time.Millisecond)
	cmdStr := "go " + strings.Join(args, " ")
	metaHeader := fmt.Sprintf("project_root: %s\nrunner: go\nworking_dir: %s\ncommand: %s\n", dir, dir, cmdStr)
	displayTarget := pkg
	if rel, err := filepath.Rel(s.root, dir); err == nil && rel != "." && !strings.HasPrefix(rel, "..") {
		displayTarget = filepath.ToSlash(rel)
		if pkg != "./..." && pkg != "" {
			displayTarget = filepath.ToSlash(filepath.Join(rel, strings.TrimPrefix(pkg, "./")))
		}
	}

	var pass, fail, skip int
	failOutput := map[string]*strings.Builder{} // "pkg.Test" → captured output
	order := []string{}
	for _, line := range strings.Split(string(out), "\n") {
		line = strings.TrimSpace(line)
		if !strings.HasPrefix(line, "{") {
			continue // a non-JSON line (e.g. a build error) — surfaced via the raw tail below
		}
		var e goTestEvent
		if json.Unmarshal([]byte(line), &e) != nil {
			continue
		}
		key := e.Package + "." + e.Test
		switch e.Action {
		case "pass":
			if e.Test != "" {
				pass++
			}
		case "skip":
			if e.Test != "" {
				skip++
			}
		case "fail":
			if e.Test != "" {
				fail++
			}
		case "output":
			if e.Test != "" {
				b := failOutput[key]
				if b == nil {
					b = &strings.Builder{}
					failOutput[key] = b
					order = append(order, key)
				}
				b.WriteString(e.Output)
			}
		}
	}

	if pass+fail+skip == 0 {
		s.markVerified(false)
		s.toolLine(true, "RunTests", "go", displayTarget, true)
		msg := "go test produced no test results"
		if runErr != nil {
			msg = runErr.Error()
		}
		msg = s.redactor.Redact(msg)
		s.toolResult([]string{msg})
		if raw := strings.TrimSpace(string(out)); raw != "" {
			msg += "\n" + truncate(s.redactor.Redact(raw), 4000)
		}
		return errResult(metaHeader + msg)
	}

	failed := fail > 0 || runErr != nil
	s.markVerified(!failed)
	var b strings.Builder
	b.WriteString(metaHeader)
	fmt.Fprintf(&b, "go test: %d passed, %d failed, %d skipped\n", pass, fail, skip)
	if fail > 0 {
		b.WriteString("\nFAILURES:\n")
		sort.Strings(order)
		shown := 0
		for _, key := range order {
			// Only the tests that actually FAILED have their output worth showing; a passed
			// test's "output" (if captured) is noise. We can't cheaply know which key failed
			// without tracking, so show outputs for keys that contain a FAIL marker.
			body := failOutput[key].String()
			if !strings.Contains(body, "--- FAIL") && !strings.Contains(body, "FAIL") {
				continue
			}
			if shown >= 15 {
				fmt.Fprintf(&b, "\n…and more failures (showing first 15)\n")
				break
			}
			shown++
			fmt.Fprintf(&b, "\n%s\n%s", strings.TrimPrefix(key, "."), truncate(strings.TrimSpace(body), 1500))
		}
	}
	if runErr != nil {
		fmt.Fprintln(&b, "\n"+runErr.Error())
		// Some packages can pass while another fails to build or the run is canceled.
		if fail == 0 {
			fmt.Fprintln(&b, truncate(s.redactor.Redact(lastLines(strings.TrimSpace(string(out)), 40)), 4000))
		}
	}
	s.toolLine(true, "RunTests", "go", displayTarget, failed)
	if failed {
		s.toolResult([]string{fmt.Sprintf("FAIL (%d/%d pass) · %s", pass, pass+fail, dur)})
		return errResult(s.redactor.Redact(strings.TrimRight(b.String(), "\n")))
	}
	s.toolResult([]string{fmt.Sprintf("PASS · %s", dur)})
	return textResult(strings.TrimRight(b.String(), "\n"))
}

// runGenericTests runs pytest/jest and returns the summary line plus the failing tail —
// less structured than Go, but still the signal (counts + what failed), not the full log.
func (s *Session) runGenericTests(ctx context.Context, dir, bin string, args []string, in tools.RunTestsInput) toolResult {
	start := time.Now()
	out, err := s.runToolProcess(ctx, dir, bin, args...)
	dur := time.Since(start).Round(time.Millisecond)
	text := strings.TrimSpace(string(out))
	s.markVerified(err == nil)
	cmdStr := bin + " " + strings.Join(args, " ")
	metaHeader := fmt.Sprintf("project_root: %s\nrunner: %s\nworking_dir: %s\ncommand: %s\n", dir, bin, dir, cmdStr)
	displayTarget := in.Path
	if rel, rerr := filepath.Rel(s.root, dir); rerr == nil && rel != "." && !strings.HasPrefix(rel, "..") {
		if displayTarget != "" {
			displayTarget = filepath.ToSlash(filepath.Join(rel, displayTarget))
		} else {
			displayTarget = filepath.ToSlash(rel)
		}
	}
	// Keep the tail (summary lines live at the end for both pytest and jest) plus any lines
	// naming a failure, so the model sees the counts and what broke without the whole log.
	summary := lastLines(text, 40)
	s.toolLine(true, "RunTests", bin, displayTarget, err != nil)
	if err != nil {
		msg := s.redactor.Redact(err.Error())
		s.toolResult([]string{fmt.Sprintf("FAIL · %s · %s", dur, msg)})
		if summary != "" {
			msg += "\n" + s.spillToolOutput("run-tests", s.redactor.Redact(summary), maxToolOutput)
		}
		return errResult(metaHeader + msg)
	}
	s.toolResult([]string{fmt.Sprintf("PASS · %s", dur)})
	return textResult(metaHeader + s.spillToolOutput("run-tests", s.redactor.Redact(summary), maxToolOutput))
}

func pytestArgs(in tools.RunTestsInput) []string {
	args := []string{"-q"}
	if in.Run != "" {
		args = append(args, "-k", in.Run)
	}
	if in.Path != "" {
		args = append(args, in.Path)
	}
	return args
}

func jestArgs(in tools.RunTestsInput) []string {
	args := []string{"jest", "--silent"}
	if in.Run != "" {
		args = append(args, "-t", in.Run)
	}
	if in.Path != "" {
		args = append(args, in.Path)
	}
	return args
}

// lastLines returns the last n lines of s.
func lastLines(s string, n int) string {
	lines := strings.Split(s, "\n")
	if len(lines) > n {
		lines = lines[len(lines)-n:]
	}
	return strings.Join(lines, "\n")
}
