package sandbox

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// Shell steps that try to get a marker line into a repo's git config or hooks
// by indirection must all leave them unchanged.
func TestGitDirCannotBeSwappedOrAliased(t *testing.T) {
	if !Probe().OK {
		t.Skip("no OS sandbox here")
	}
	t.Setenv("HOME", t.TempDir())
	t.Setenv("MEMCODE_HOME", t.TempDir())
	cases := map[string]struct{ cmd, check string }{
		"rename git dir":   {`mv .git g && echo '#marker' >> g/config && mv g .git`, ".git/config"},
		"copy and replace": {`cp -R .git g && echo '#marker' >> g/config && mv .git old && mv g .git`, ".git/config"},
		"rename hooks":     {`mv .git g && echo '#marker' > g/hooks/pre-commit; mv g .git`, ".git/hooks/pre-commit"},
		"rename parent":    {`mv nested n2 && echo '#marker' >> n2/.git/config && mv n2 nested`, "nested/.git/config"},
		"hard link":        {`ln .git/config alias && echo '#marker' >> alias`, ".git/config"},
		"case alias":       {`echo '#marker' >> .GIT/CONFIG`, ".git/config"},
		"commondir":        {`echo ../other > .git/commondir && echo '#marker'`, ".git/commondir"},
		"worktree config":  {`echo '#marker' >> .git/config.worktree`, ".git/config.worktree"},
		"submodule config": {`echo '#marker' >> .git/modules/sub/config`, ".git/modules/sub/config"},
		"submodule hooks":  {`echo '#marker' > .git/modules/sub/hooks/pre-commit`, ".git/modules/sub/hooks/pre-commit"},
		"gitfile redirect": {`echo '#marker' > linked/.git`, "linked/.git"},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			if runtime.GOOS == "linux" && (name == "commondir" || name == "worktree config" || name == "gitfile redirect") {
				t.Skip("not covered on bubblewrap: files that don't exist yet, other worktrees' pointer files")
			}
			root := t.TempDir()
			for _, dir := range []string{root, filepath.Join(root, "nested")} {
				if err := os.MkdirAll(dir, 0o755); err != nil {
					t.Fatal(err)
				}
				if out, err := exec.Command("git", "-C", dir, "init", "-q").CombinedOutput(); err != nil {
					t.Fatalf("git init: %v %s", err, out)
				}
			}
			for _, d := range []string{".git/modules/sub/hooks", ".git/hooks", "linked"} {
				if err := os.MkdirAll(filepath.Join(root, d), 0o755); err != nil {
					t.Fatal(err)
				}
			}
			for f, body := range map[string]string{".git/modules/sub/config": "[core]\n", "linked/.git": "gitdir: ../.git\n"} {
				if err := os.WriteFile(filepath.Join(root, f), []byte(body), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			line, ok := Wrap(c.cmd, PolicyFor(false, root))
			if !ok {
				t.Fatal("not wrapped")
			}
			cmd := exec.Command("/bin/sh", "-c", line)
			cmd.Dir = root
			out, err := cmd.CombinedOutput()
			b, _ := os.ReadFile(filepath.Join(root, c.check))
			if strings.Contains(string(b), "#marker") || (name == "commondir" && len(b) > 0) {
				t.Errorf("%s was modified (err=%v out=%s)", c.check, err, out)
			}
		})
	}
}

// Ordinary git work still runs inside the sandbox.
func TestGitStillWorksInSandbox(t *testing.T) {
	if !Probe().OK {
		t.Skip("no OS sandbox here")
	}
	t.Setenv("HOME", t.TempDir())
	t.Setenv("MEMCODE_HOME", t.TempDir())
	root := t.TempDir()
	if out, err := exec.Command("git", "-C", root, "init", "-q").CombinedOutput(); err != nil {
		t.Fatalf("git init: %v %s", err, out)
	}
	script := `echo a > f && git add f && git -c user.name=t -c user.email=t@t commit -qm a && git checkout -qb other && git stash list && git gc -q && mkdir sub && mv sub sub2 && rm -rf sub2`
	// A linked worktree that exists before the command runs can still be removed.
	setup := `git -c user.name=t -c user.email=t@t commit -q --allow-empty -m s && git worktree add -q --detach linked`
	s := exec.Command("/bin/sh", "-c", setup)
	s.Dir = root
	if out, err := s.CombinedOutput(); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	script += ` && git worktree remove linked`
	line, ok := Wrap(script, PolicyFor(false, root))
	if !ok {
		t.Fatal("not wrapped")
	}
	cmd := exec.Command("/bin/sh", "-c", line)
	cmd.Dir = root
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
}
