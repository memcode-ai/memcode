package runtime

import (
	"context"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/memcode-ai/memcode/internal/agent/permissions"
	"github.com/memcode-ai/memcode/internal/agent/tools"
	"github.com/memcode-ai/memcode/internal/sandbox"
	"github.com/memcode-ai/memcode/internal/sandbox/sandboxtest"
	"github.com/memcode-ai/memcode/internal/store"
)

// run_tests parses go test -json into a structured summary: counts + the failing test's
// name and output. Runs a real one-pass/one-fail module.
func TestRunTestsGoStructured(t *testing.T) {
	if testing.Short() {
		t.Skip("nested go test")
	}
	sandboxtest.Require(t)
	root := t.TempDir()
	must := func(name, body string) {
		if err := os.WriteFile(filepath.Join(root, name), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	must("go.mod", "module tmptest\n\ngo 1.22\n")
	must("x_test.go", `package tmptest
import "testing"
func TestPasses(t *testing.T) {}
func TestFails(t *testing.T) { t.Fatal("boom-marker") }
`)

	st, err := store.Open(context.Background(), filepath.Join(t.TempDir(), "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	s := newSess(st, captureProviderNil{}, root, "auto", permissions.ModeAuto, io.Discard)

	in, _ := json.Marshal(tools.RunTestsInput{})
	r := s.runTestsTool(context.Background(), in)
	if !r.isError {
		t.Fatal("failing test run should be an error tool result")
	}
	out := r.text()
	if !strings.Contains(out, "1 passed, 1 failed") {
		t.Fatalf("summary wrong: %q", out)
	}
	if !strings.Contains(out, "TestFails") {
		t.Errorf("failing test not named: %q", out)
	}
	if !strings.Contains(out, "boom-marker") {
		t.Errorf("failure output not surfaced: %q", out)
	}
	// A run with no failures marks verify OK and reports clean.
	in2, _ := json.Marshal(tools.RunTestsInput{Run: "TestPasses"})
	r2 := s.runTestsTool(context.Background(), in2)
	if r2.isError {
		t.Fatalf("passing test run should not be an error: %q", r2.text())
	}
	if !strings.Contains(r2.text(), "1 passed, 0 failed") {
		t.Fatalf("filtered run wrong: %q", r2.text())
	}
}

func TestRunTestsProcessPolicy(t *testing.T) {
	t.Setenv(sandbox.EnvVar, "")
	s := &Session{root: t.TempDir()}
	s.credGrants.add("npm")
	s.writes.add(t.TempDir())
	for _, tc := range []struct {
		name                   string
		readOnly, chatReadOnly bool
		mode                   sandbox.Mode
	}{
		{"workspace", false, false, sandbox.Workspace},
		{"explorer", true, false, sandbox.ReadOnly},
		{"read-only chat", false, true, sandbox.ReadOnly},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s.readOnly, s.chatReadOnly = tc.readOnly, tc.chatReadOnly
			p := s.toolProcessPolicy()
			if p.Mode != tc.mode || p.Root != s.root || p.Shield == nil || !p.Shield.Creds || p.DenyNetwork != (tc.mode == sandbox.ReadOnly) {
				t.Fatalf("incorrect process policy: %+v", p)
			}
			if len(p.Credentials) != 0 || len(p.AllowWrite) != 0 {
				t.Fatalf("unexpected Bash grants: %+v", p)
			}
			got := sandbox.ScrubbedEnv(p, []string{"NPM_TOKEN=synthetic", "PATH=/usr/bin", "GO_ENV=ordinary"})
			if len(got) != 1 || got[0] != "NPM_TOKEN" {
				t.Fatalf("scrubbed names = %v; want NPM_TOKEN only", got)
			}
		})
	}
}

func TestRunTestsRefusesWithoutShield(t *testing.T) {
	for _, tc := range []struct {
		name, setting, want string
		availability        sandbox.Availability
	}{
		{"disabled", "off", "credential shielding is disabled", sandbox.Availability{OK: true}},
		{"missing", "", "synthetic unavailable backend", sandbox.Availability{Reason: "synthetic unavailable backend"}},
		{"nested", "", "synthetic nested backend", sandbox.Availability{Nested: true, Reason: "synthetic nested backend"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(sandbox.EnvVar, tc.setting)
			t.Cleanup(sandbox.SetProbeForTesting(tc.availability))
			s := newSess(nil, captureProviderNil{}, t.TempDir(), "auto", permissions.ModeAuto, io.Discard)
			s.metrics.toolCalls = 1
			results := []toolResult{
				s.runGoTests(context.Background(), s.root, tools.RunTestsInput{}),
				s.runGenericTests(context.Background(), s.root, "echo", []string{"unexpected runner output"}, tools.RunTestsInput{}),
			}
			for _, r := range results {
				if !r.isError || !strings.Contains(r.text(), tc.want) || strings.Contains(r.text(), "\nunexpected runner output") {
					t.Errorf("expected refusal without subprocess output, got %q", r.text())
				}
			}
			if s.metrics.lastVerifyOKSeq != 0 {
				t.Fatal("refused test run marked verification successful")
			}
		})
	}
}

func TestRunTestsGoPartialPassIsFailure(t *testing.T) {
	sandboxtest.Require(t)
	root := t.TempDir()
	for name, body := range map[string]string{
		"go.mod":        "module example.com/partial\n\ngo 1.22\n",
		"x_test.go":     "package partial\nimport \"testing\"\nfunc TestOK(t *testing.T) {}\n",
		"broken/bad.go": "package broken\nvar X int = \"not an int\"\n",
	} {
		path := filepath.Join(root, name)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	s := newSess(nil, captureProviderNil{}, root, "auto", permissions.ModeAuto, io.Discard)
	s.metrics.toolCalls = 1
	r := s.runTestsTool(context.Background(), json.RawMessage(`{}`))
	if !r.isError || !strings.Contains(r.text(), "1 passed") || !strings.Contains(r.text(), "broken/bad.go") || s.metrics.lastVerifyOKSeq != 0 {
		t.Fatalf("partial pass should report the compile error and not verify: %s", r.text())
	}
}

func TestRunTestsAdvertised(t *testing.T) {
	st, _ := store.Open(context.Background(), filepath.Join(t.TempDir(), "state.db"))
	defer st.Close()
	s := newSess(st, captureProviderNil{}, t.TempDir(), "auto", permissions.ModeAuto, io.Discard)
	if !hasTool(s.toolDefs(), tools.RunTests) {
		t.Fatal("run_tests should be advertised")
	}
}

func TestResolveTestRoot(t *testing.T) {
	parent := t.TempDir()
	sub := filepath.Join(parent, "memcode")
	pkg := filepath.Join(sub, "internal", "doctrine")
	if err := os.MkdirAll(pkg, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(sub, "go.mod"), []byte("module example.com/m\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	dir, rel := resolveTestRoot(parent, "memcode/internal/doctrine/...")
	if dir != sub || rel != "./internal/doctrine/..." {
		t.Fatalf("got (%q, %q), want (%q, %q)", dir, rel, sub, "./internal/doctrine/...")
	}
	if r := detectTestRunner(dir); r != "go" {
		t.Fatalf("detectTestRunner(%q) = %q, want go", dir, r)
	}
}

func TestResolveAffectedTestRoots(t *testing.T) {
	parent := t.TempDir()
	projA := filepath.Join(parent, "projA")
	projB := filepath.Join(parent, "projB")
	_ = os.MkdirAll(filepath.Join(projA, "pkg"), 0o755)
	_ = os.MkdirAll(filepath.Join(projB, "src"), 0o755)
	_ = os.WriteFile(filepath.Join(projA, "go.mod"), []byte("module a\n"), 0o644)
	_ = os.WriteFile(filepath.Join(projB, "package.json"), []byte(`{"devDependencies":{"jest":"1"}}`), 0o644)

	roots := resolveAffectedTestRoots(parent, map[string]bool{
		"projA/pkg/foo.go": true,
		"projA/pkg/bar.go": true,
		"projB/src/app.ts": true,
		"README.md":        true,
	})
	if len(roots) != 2 || roots[0] != projA || roots[1] != projB {
		t.Fatalf("got %v, want [%s %s]", roots, projA, projB)
	}
}

func TestRunTestsMultiRepoAndNestedResolution(t *testing.T) {
	parent := t.TempDir()
	goProj := filepath.Join(parent, "app-go")
	goPkg := filepath.Join(goProj, "internal", "core")
	pyProj := filepath.Join(parent, "app-py")
	pyTests := filepath.Join(pyProj, "tests")
	nestedGo := filepath.Join(goProj, "submod", "pkg")

	for _, d := range []string{goPkg, pyTests, nestedGo} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(goProj, "go.mod"), []byte("module example.com/app\n\ngo 1.22\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(goPkg, "core.go"), []byte("package core\nfunc Val() int { return 1 }\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(goPkg, "core_test.go"), []byte("package core\nimport \"testing\"\nfunc TestVal(t *testing.T) { if Val() != 1 { t.Fatal() } }\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	// Sibling Python project with test_*.py in tests/ (previously triggered parent-level Python detection).
	if err := os.WriteFile(filepath.Join(pyTests, "test_sample.py"), []byte("def test_ok():\n    assert 1 == 1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	// Nested Go module inside app-go.
	nestedRoot := filepath.Join(goProj, "submod")
	if err := os.WriteFile(filepath.Join(nestedRoot, "go.mod"), []byte("module example.com/sub\n\ngo 1.22\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(nestedGo, "sub_test.go"), []byte("package pkg\nimport \"testing\"\nfunc TestSub(t *testing.T) {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	// 1. Explicit Go package target under multi-repo parent must select app-go + go runner.
	dir, rel, runner, err := resolveTestTarget(parent, "app-go/internal/core")
	if err != nil || dir != goProj || rel != "./internal/core" || runner != "go" {
		t.Fatalf("explicit Go dir = (%q, %q, %q, %v)", dir, rel, runner, err)
	}

	// 2. Explicit Go file target resolves to its package dir so go test runs cleanly.
	dir, rel, runner, err = resolveTestTarget(parent, "app-go/internal/core/core_test.go")
	if err != nil || dir != goProj || rel != "./internal/core" || runner != "go" {
		t.Fatalf("explicit Go file = (%q, %q, %q, %v)", dir, rel, runner, err)
	}

	// 3. Explicit Python test target under multi-repo parent selects app-py + python runner.
	dir, rel, runner, err = resolveTestTarget(parent, "app-py/tests/test_sample.py")
	if err != nil || dir != pyProj || rel != "tests/test_sample.py" || (runner != "pytest" && runner != "unittest") {
		t.Fatalf("explicit Python file = (%q, %q, %q, %v)", dir, rel, runner, err)
	}

	// 4. Nested Go module resolves to submod, not outer app-go.
	dir, rel, runner, err = resolveTestTarget(parent, "app-go/submod/pkg")
	if err != nil || dir != nestedRoot || rel != "./pkg" || runner != "go" {
		t.Fatalf("nested Go module = (%q, %q, %q, %v)", dir, rel, runner, err)
	}

	// 5. Invalid and out-of-root targets return errors.
	if _, _, _, err := resolveTestTarget(parent, "nonexistent/pkg"); err == nil {
		t.Fatal("expected error for nonexistent target")
	}
	if _, _, _, err := resolveTestTarget(parent, "../outside"); err == nil {
		t.Fatal("expected error for outside-root target")
	}

	// 6. End-to-end RunTests from multi-repo parent executes Go tests & reports metadata.
	st, err := store.Open(context.Background(), filepath.Join(t.TempDir(), "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	s := newSess(st, captureProviderNil{}, parent, "auto", permissions.ModeAuto, io.Discard)

	t.Run("execution", func(t *testing.T) {
		sandboxtest.Require(t)
		in, _ := json.Marshal(tools.RunTestsInput{Path: "app-go/internal/core"})
		res := s.runTestsTool(context.Background(), in)
		if res.isError {
			t.Fatalf("RunTests Go under multi-repo parent failed: %s", res.text())
		}
		for _, want := range []string{"project_root: " + goProj, "runner: go", "working_dir: " + goProj, "command: go test -json ./internal/core", "1 passed, 0 failed"} {
			if !strings.Contains(res.text(), want) {
				t.Errorf("missing %q in output:\n%s", want, res.text())
			}
		}

	})

	// 7. No-target RunTests under ambiguous multi-repo parent reports ambiguity.
	emptyIn, _ := json.Marshal(tools.RunTestsInput{})
	ambig := s.runTestsTool(context.Background(), emptyIn)
	if !ambig.isError || !strings.Contains(ambig.text(), "multiple independent projects") {
		t.Fatalf("expected ambiguity error, got isError=%v: %s", ambig.isError, ambig.text())
	}
}

func TestResolveTestTargetMixedLanguage(t *testing.T) {
	repo := t.TempDir()
	for _, d := range []string{filepath.Join(repo, "pkg"), filepath.Join(repo, "pytests")} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	_ = os.WriteFile(filepath.Join(repo, "go.mod"), []byte("module example.com/mix\n"), 0o644)
	_ = os.WriteFile(filepath.Join(repo, "pyproject.toml"), []byte("[tool.pytest.ini_options]\n"), 0o644)
	_ = os.WriteFile(filepath.Join(repo, "pkg", "a_test.go"), []byte("package pkg\n"), 0o644)
	_ = os.WriteFile(filepath.Join(repo, "pytests", "test_a.py"), []byte("def test_a(): pass\n"), 0o644)

	_, _, rGo, err := resolveTestTarget(repo, "pkg/a_test.go")
	if err != nil || rGo != "go" {
		t.Fatalf("mixed-lang Go file = (%q, %v), want go", rGo, err)
	}
	_, _, rPy, err := resolveTestTarget(repo, "pytests/test_a.py")
	if err != nil || rPy != "pytest" {
		t.Fatalf("mixed-lang Python file = (%q, %v), want pytest", rPy, err)
	}
	_, _, rPyDir, err := resolveTestTarget(repo, "pytests")
	if err != nil || rPyDir != "pytest" {
		t.Fatalf("mixed-lang Python dir = (%q, %v), want pytest", rPyDir, err)
	}
}
