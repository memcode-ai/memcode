package gitsafe

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// Repository config that names programs must not run them when memcode inspects
// the repository.
func TestInspectionRunsNoConfiguredPrograms(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	root := t.TempDir()
	marker := filepath.Join(t.TempDir(), "ran")
	git := func(args ...string) {
		t.Helper()
		c := exec.Command("git", append([]string{"-C", root, "-c", "user.name=t", "-c", "user.email=t@t"}, args...)...)
		if out, err := c.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v %s", args, err, out)
		}
	}
	write := func(p, body string, mode os.FileMode) {
		t.Helper()
		if err := os.WriteFile(p, []byte(body), mode); err != nil {
			t.Fatal(err)
		}
	}
	git("init", "-q")
	write(filepath.Join(root, "f"), "a\n", 0o644)
	git("add", "f")
	git("commit", "-qm", "a")
	prog := filepath.Join(t.TempDir(), "prog")
	write(prog, "#!/bin/sh\necho x >> '"+marker+"'\n", 0o755)
	write(filepath.Join(root, ".git", "hooks", "post-index-change"), "#!/bin/sh\necho x >> '"+marker+"'\n", 0o755)
	git("config", "core.fsmonitor", prog)
	git("config", "diff.external", prog)
	write(filepath.Join(root, "f"), "b\n", 0o644)
	for _, args := range [][]string{{"status", "--porcelain"}, {"diff"}, {"log", "-p", "--ext-diff"}, {"ls-files", "-m"}} {
		if args[0] == "log" {
			args = args[:2]
		}
		c := Command(append([]string{"-C", root}, args...)...)
		if out, err := c.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v %s", args, err, out)
		}
		if _, err := os.Stat(marker); err == nil {
			t.Fatalf("git %v ran a program from the repository's config", args)
		}
	}
}

// Every git call in memcode goes through this package.
func TestNoDirectGitCalls(t *testing.T) {
	root, err := filepath.Abs("../..")
	if err != nil {
		t.Fatal(err)
	}
	fset := token.NewFileSet()
	err = filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			if path != root && (strings.HasPrefix(d.Name(), ".") || d.Name() == "node_modules" || d.Name() == "gitsafe") {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return nil
		}
		f, err := parser.ParseFile(fset, path, nil, 0)
		if err != nil {
			return err
		}
		ast.Inspect(f, func(n ast.Node) bool {
			call, ok := n.(*ast.CallExpr)
			if !ok {
				return true
			}
			sel, ok := call.Fun.(*ast.SelectorExpr)
			if !ok {
				return true
			}
			pkg, ok := sel.X.(*ast.Ident)
			if !ok || pkg.Name != "exec" {
				return true
			}
			i := 0
			if sel.Sel.Name == "CommandContext" {
				i = 1
			} else if sel.Sel.Name != "Command" {
				return true
			}
			if len(call.Args) > i {
				if lit, ok := call.Args[i].(*ast.BasicLit); ok {
					if s, err := strconv.Unquote(lit.Value); err == nil && s == "git" {
						t.Errorf("%s: use gitsafe.Command, not exec.%s(\"git\", …)", fset.Position(call.Pos()), sel.Sel.Name)
					}
				}
			}
			return true
		})
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}
