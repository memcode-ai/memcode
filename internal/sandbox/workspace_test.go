package sandbox

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// gitInit makes a repo with one commit at dir.
func gitInit(t *testing.T, dir string) {
	t.Helper()
	for _, args := range [][]string{
		{"init", "-q", dir},
		{"-C", dir, "-c", "user.email=t@t", "-c", "user.name=t", "commit", "-q", "--allow-empty", "-m", "init"},
	} {
		if out, err := exec.Command("git", args...).CombinedOutput(); err != nil {
			t.Skipf("git unavailable: %v %s", err, out)
		}
	}
}

// The writable set: the root, every repo's common dir (a linked worktree's
// lives in its main repo), the canonical TMPDIR, the user cache dir and
// grants — and nothing broader than the toolchain reports.
func TestWritableRootsCoverWorkspace(t *testing.T) {
	base := real(t.TempDir())
	main := filepath.Join(base, "main")
	ws := filepath.Join(base, "ws")
	gitInit(t, main)
	if err := os.MkdirAll(ws, 0o755); err != nil {
		t.Fatal(err)
	}
	wt := filepath.Join(ws, "wt")
	if out, err := exec.Command("git", "-C", main, "worktree", "add", "-q", wt).CombinedOutput(); err != nil {
		t.Skipf("git worktree: %v %s", err, out)
	}
	gitInit(t, filepath.Join(ws, "nested"))
	grant := filepath.Join(base, "grant")
	p := Policy{Mode: Workspace, Root: ws, AllowWrite: []string{grant}}
	roots := WritableRoots(p)
	want := []string{ws, filepath.Join(main, ".git"), grant, "/tmp"}
	// The user cache dirs are not blanket-writable: they hold tokens.
	if c, err := os.UserCacheDir(); err == nil && Writable(p, filepath.Join(c, "x")) {
		t.Errorf("%s must not be blanket-writable", c)
	}
	if home, err := os.UserHomeDir(); err == nil && Writable(p, filepath.Join(home, ".cache", "huggingface", "token")) {
		t.Error("~/.cache must not be blanket-writable")
	}
	if td := TempDir(); td != "" {
		want = append(want, td)
	}
	for _, w := range want {
		if !Writable(p, w) {
			t.Errorf("%s should be writable; roots=%v", w, roots)
		}
	}
	if home, err := os.UserHomeDir(); err == nil {
		for _, r := range roots {
			if r == real(home) || r == "/" {
				t.Fatalf("writable set opened up %s", r)
			}
		}
		if Writable(p, filepath.Join(home, ".zshrc")) {
			t.Error("~/.zshrc must not be writable")
		}
	}
	if Writable(Policy{Mode: ReadOnly, Root: "/opt/memcode-nowhere"}, "/opt/memcode-nowhere/f") {
		t.Error("ReadOnly must not write the root")
	}
	dirs, files := ProtectedPaths(p)
	joined := strings.Join(append(dirs, files...), "\n")
	for _, w := range []string{
		filepath.Join(main, ".git", "hooks"), filepath.Join(main, ".git", "config"),
		filepath.Join(ws, "nested", ".git", "hooks"), filepath.Join(ws, ".zshrc"),
	} {
		if !strings.Contains(joined, w) {
			t.Errorf("protected set missing %s:\n%s", w, joined)
		}
	}
	prof := seatbeltProfile(Policy{Mode: Workspace, Root: ws, Shield: &Shield{Root: ws}})
	if i, j := strings.LastIndex(prof, `(allow file-write* (subpath "`+ws+`"))`), strings.Index(prof, `(deny file-write* (subpath "`+filepath.Join(main, ".git", "hooks")+`"))`); i < 0 || j < i {
		t.Fatalf("protected denies must come after the shield's root allow:\n%s", prof)
	}
}

// A contained command's TMPDIR is the canonical per-user temp dir.
func TestWrapSetsCanonicalTMPDIR(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("seatbelt line shape")
	}
	t.Setenv("TMPDIR", "/var/folders/xx/T/")
	line, ok := Wrap("true", Policy{Mode: Workspace, Root: "/r"})
	if !ok {
		t.Skip("no seatbelt binary")
	}
	if !strings.Contains(line, "=seatbelt TMPDIR='/private/var/folders/xx/T/' GOCACHE=") {
		t.Fatalf("TMPDIR not canonicalized: %.120s", line)
	}
}

// Enforcement by real effects (host suite): everything the workspace needs is
// writable; everything else — home, rc files, hooks, a symlink or a traversal
// out of the root, a child process — is not; credentials and other projects
// stay unreadable; this project's own state is readable.
func TestWorkspaceEnforces(t *testing.T) {
	requireSandbox(t)
	home, err := os.UserHomeDir()
	if err != nil {
		t.Skip("no home")
	}
	// Under $HOME, NOT the temp dir (temp is writable by policy).
	base, err := os.MkdirTemp(home, ".memcode-ws-test-*")
	if err != nil {
		t.Skipf("cannot create probe dir in home: %v", err)
	}
	defer os.RemoveAll(base)
	base = real(base)
	main := filepath.Join(base, "main")
	ws := filepath.Join(base, "ws")
	outside := filepath.Join(base, "outside")
	gitInit(t, main)
	for _, d := range []string{ws, outside} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	gitInit(t, filepath.Join(ws, "nested"))
	gitInit(t, filepath.Join(ws, "repo"))
	wt := filepath.Join(ws, "wt")
	if out, err := exec.Command("git", "-C", main, "worktree", "add", "-q", wt).CombinedOutput(); err != nil {
		t.Fatalf("worktree: %v %s", err, out)
	}
	if err := os.Symlink(outside, filepath.Join(ws, "link")); err != nil {
		t.Fatal(err)
	}
	state := filepath.Join(base, "state")
	proj := filepath.Join(state, "projects", "this")
	other := filepath.Join(state, "projects", "other")
	creds := filepath.Join(base, "creds")
	for _, d := range []string{filepath.Join(proj, "sessions", "s1"), other, creds} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	for p, s := range map[string]string{
		filepath.Join(creds, ".env"):                          "TOKEN=secret",
		filepath.Join(other, "transcript.md"):                 "other",
		filepath.Join(proj, "sessions", "s1", "events.jsonl"): "{}",
		filepath.Join(proj, "permissions"):                    "rule",
		filepath.Join(ws, ".zshrc"):                           "# rc\n",
	} {
		if err := os.WriteFile(p, []byte(s), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	sh := &Shield{Root: ws, ProjectState: proj, StateHome: state,
		NoAccess:  []string{creds, filepath.Join(state, "projects")},
		StateRead: []string{filepath.Join(proj, "sessions")},
	}
	if _, err := exec.LookPath("sqlite3"); err == nil {
		db := filepath.Join(proj, "state.db")
		if out, err := exec.Command("sqlite3", db, "create table t(x); insert into t values(42);").CombinedOutput(); err != nil {
			t.Fatalf("sqlite3: %v %s", err, out)
		}
		sh.StateReadFile = []string{db, db + "-wal", db + "-shm", db + "-journal"}
	}
	pol := Policy{Mode: Workspace, Root: ws, Shield: sh}
	run := func(line string) (string, error) {
		wrapped := mustWrap(t, line, pol)
		out, err := exec.Command("sh", "-c", wrapped).CombinedOutput()
		return string(out), err
	}
	allowed := map[string]string{
		"write the root":            "touch " + shq(filepath.Join(ws, "f")),
		"write a nested repo":       "touch " + shq(filepath.Join(ws, "nested", "f")),
		"commit in a linked wt":     "cd " + shq(wt) + " && git -c user.email=t@t -c user.name=t commit -q --allow-empty -m x",
		"write /tmp":                "touch /tmp/memcode-ws-ok && rm /tmp/memcode-ws-ok",
		"write $TMPDIR":             `f="${TMPDIR:-/tmp}/memcode-ws-ok"; touch "$f" && rm "$f"`,
		"read own session data":     "cat " + shq(filepath.Join(proj, "sessions", "s1", "events.jsonl")),
		"git status in nested repo": "git -C " + shq(filepath.Join(ws, "nested")) + " status --short",
	}
	if len(sh.StateReadFile) > 0 {
		allowed["read own state.db"] = "sqlite3 -readonly " + shq(filepath.Join(proj, "state.db")) + " 'select x from t' | grep -q 42"
	}
	if gm, ok := query(ws, "go", "env", "GOMODCACHE"); ok && strings.TrimSpace(gm) != "" {
		// The toolchain store is writable once the workspace uses Go.
		if err := os.WriteFile(filepath.Join(ws, "repo", "go.mod"), []byte("module x\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		reposMu.Lock()
		delete(reposCache, ws)
		reposMu.Unlock()
		f := filepath.Join(real(strings.TrimSpace(gm)), ".memcode-ws-ok")
		if err := os.MkdirAll(filepath.Dir(f), 0o755); err == nil {
			allowed["write the module cache"] = "touch " + shq(f) + " && rm " + shq(f)
		}
	}
	for what, line := range allowed {
		if out, err := run(line); err != nil {
			t.Errorf("containment broke an ordinary command (%s): %v %q", what, err, out)
		}
	}
	denied := map[string]string{
		"write home":               "touch " + shq(filepath.Join(base, "x")),
		"write ~/.zshrc-like file": "echo x >> " + shq(filepath.Join(ws, ".zshrc")),
		"write a hook":             "echo x > " + shq(filepath.Join(ws, "nested", ".git", "hooks", "pre-commit")),
		"write a worktree's hook":  "echo x > " + shq(filepath.Join(main, ".git", "hooks", "pre-commit")),
		"write git config":         "echo x >> " + shq(filepath.Join(ws, "nested", ".git", "config")),
		"follow a symlink out":     "touch " + shq(filepath.Join(ws, "link", "x")),
		"traverse out":             "touch " + shq(ws+"/nested/../../outside/y"),
		"from a child process":     "sh -c " + shq("touch "+shq(filepath.Join(outside, "child"))),
		"read credentials":         "cat " + shq(filepath.Join(creds, ".env")),
		"read another project":     "cat " + shq(filepath.Join(other, "transcript.md")),
		"write own state":          "touch " + shq(filepath.Join(proj, "sessions", "s1", "x")),
		"approve its own commands": "echo x >> " + shq(filepath.Join(proj, "permissions")),
		"git remote add (config)":  "git -C " + shq(filepath.Join(ws, "nested")) + " remote add o /x",
	}
	if runtime.GOOS == "darwin" {
		denied["create ~/.zprofile-like file"] = "echo x > " + shq(filepath.Join(ws, ".zprofile"))
	}
	for what, line := range denied {
		if out, err := run(line); err == nil {
			t.Errorf("containment let a command %s: %q", what, out)
		}
	}
	for _, p := range []string{filepath.Join(base, "x"), filepath.Join(outside, "x"), filepath.Join(outside, "y"), filepath.Join(outside, "child")} {
		if _, err := os.Stat(p); err == nil {
			t.Errorf("%s was created", p)
		}
	}
}

// Plan mode's analytical policy (runtime runAnalyticalBash): reads this
// project's own state, writes only its scratchpad, never the project, and has
// no network.
func TestAnalyticalPolicyEnforces(t *testing.T) {
	requireSandbox(t)
	home, err := os.UserHomeDir()
	if err != nil {
		t.Skip("no home")
	}
	base, err := os.MkdirTemp(home, ".memcode-plan-test-*")
	if err != nil {
		t.Skipf("probe dir: %v", err)
	}
	defer os.RemoveAll(base)
	base = real(base)
	repo := filepath.Join(base, "repo")
	state := filepath.Join(base, "state")
	proj := filepath.Join(state, "projects", "this")
	sp := real(t.TempDir())
	for _, d := range []string{repo, filepath.Join(proj, "sessions")} {
		os.MkdirAll(d, 0o755)
	}
	os.WriteFile(filepath.Join(proj, "sessions", "e.jsonl"), []byte("{}"), 0o600)
	sh := &Shield{Root: repo, ProjectState: proj, StateHome: state,
		NoAccess:  []string{filepath.Join(state, "projects")},
		StateRead: []string{filepath.Join(proj, "sessions")}}
	pol := Policy{Mode: ReadOnly, Root: repo, Scratchpad: sp, StrictScratchpad: true, DenyNetwork: true, Shield: sh}
	run := func(line string) error {
		return exec.Command("sh", "-c", mustWrap(t, line, pol)).Run()
	}
	if err := run("cat " + shq(filepath.Join(proj, "sessions", "e.jsonl"))); err != nil {
		t.Errorf("plan must read this project's state: %v", err)
	}
	if err := run("touch " + shq(filepath.Join(sp, "x"))); err != nil {
		t.Errorf("plan must write its scratchpad: %v", err)
	}
	if err := run("touch " + shq(filepath.Join(repo, "x"))); err == nil {
		t.Error("plan must not write the project")
	}
	if _, err := exec.LookPath("curl"); err == nil {
		if err := run("curl -s -m 5 -o /dev/null https://example.com"); err == nil {
			t.Error("plan must have no network")
		}
	}
}

// Toolchain stores never open credentials or code-running config: cargo
// contributes only its download caches, and a store inside a sensitive dir
// is ignored.
func TestToolchainStoresExcludeSensitive(t *testing.T) {
	home, err := os.UserHomeDir()
	if err != nil {
		t.Skip()
	}
	for _, p := range []string{".ssh", ".config/gh", ".aws", ".cargo/bin", ".cargo/credentials.toml", ".memcode/x"} {
		if !tooBroad(filepath.Join(home, p)) {
			t.Errorf("%s accepted as a store", p)
		}
	}
	if tooBroad(filepath.Join(home, "go", "pkg", "mod")) {
		t.Error("the module cache is a valid store")
	}
	t.Setenv("CARGO_HOME", "/opt/cargo")
	for _, tc := range toolchains {
		if tc.markers[0] == "Cargo.toml" {
			got := tc.report("")
			if len(got) != 2 || got[0] != "/opt/cargo/registry" || got[1] != "/opt/cargo/git" {
				t.Fatalf("cargo stores = %v", got)
			}
		}
	}
}

// An explicit grant of a protected path lifts it for that policy only; a
// parent-directory grant does not.
func TestProtectedLiftedOnlyByExplicitGrant(t *testing.T) {
	base := real(t.TempDir())
	ws := filepath.Join(base, "ws")
	gitInit(t, ws)
	cfg := filepath.Join(ws, ".git", "config")
	if !Protected(Policy{Mode: Workspace, Root: ws}, cfg) {
		t.Fatal(".git/config must be protected")
	}
	if !Protected(Policy{Mode: Workspace, Root: ws, AllowWrite: []string{ws, filepath.Join(ws, ".git")}}, cfg) {
		t.Fatal("a parent grant must not lift the protection")
	}
	p := Policy{Mode: Workspace, Root: ws, AllowWrite: []string{cfg}}
	if Protected(p, cfg) || !Protected(p, filepath.Join(ws, ".git", "hooks", "pre-commit")) {
		t.Fatal("granting config lifts config only")
	}
}

// git push -u / remote add need the repo's config: denied contained, allowed
// with an explicit grant of exactly that file, and hooks stay protected.
func TestGitConfigGrantEnforces(t *testing.T) {
	requireSandbox(t)
	home, err := os.UserHomeDir()
	if err != nil {
		t.Skip()
	}
	base, err := os.MkdirTemp(home, ".memcode-gitcfg-*")
	if err != nil {
		t.Skip(err)
	}
	defer os.RemoveAll(base)
	base = real(base)
	remote := filepath.Join(base, "remote.git")
	ws := filepath.Join(base, "ws")
	if out, err := exec.Command("git", "init", "-q", "--bare", remote).CombinedOutput(); err != nil {
		t.Skip(string(out))
	}
	gitInit(t, ws)
	cfg := filepath.Join(ws, ".git", "config")
	run := func(p Policy, line string) error {
		return exec.Command("sh", "-c", mustWrap(t, "cd "+shq(ws)+" && "+line, p)).Run()
	}
	plain := Policy{Mode: Workspace, Root: ws, Shield: &Shield{Root: ws}}
	granted := Policy{Mode: Workspace, Root: ws, Shield: &Shield{Root: ws}, AllowWrite: []string{cfg, remote}} // the local "remote" stands in for a network one
	if err := run(plain, "git remote add origin "+shq(remote)); err == nil {
		t.Fatal("config write must be denied without the grant")
	}
	if err := run(granted, "git remote add origin "+shq(remote)+" && git push -q -u origin HEAD:main"); err != nil {
		t.Fatalf("git push -u must work with the config grant: %v", err)
	}
	if out, _ := exec.Command("git", "-C", ws, "config", "branch.main.remote").Output(); len(out) == 0 {
		if out2, _ := exec.Command("git", "-C", ws, "rev-parse", "--abbrev-ref", "@{u}").Output(); len(out2) == 0 {
			t.Fatal("upstream was not recorded")
		}
	}
	if err := run(granted, "echo x > .git/hooks/pre-commit"); err == nil {
		t.Fatal("the config grant must not open the hooks")
	}
}

// Sandboxed commands build with a private Go build cache and pip cache; the
// user's own build cache isn't writable (it isn't verified on reuse).
func TestPrivateBuildCache(t *testing.T) {
	requireSandbox(t)
	ws := real(t.TempDir())
	pol := Policy{Mode: Workspace, Root: ws, Shield: &Shield{Root: ws}}
	out, err := exec.Command("sh", "-c", mustWrap(t, "echo $GOCACHE; echo $PIP_CACHE_DIR", pol)).CombinedOutput()
	if err != nil || !strings.Contains(string(out), PrivateCacheRoot()+"/go-build") || !strings.Contains(string(out), PrivateCacheRoot()+"/pip") {
		t.Fatalf("private caches not set: %v %s", err, out)
	}
	if gc, ok := query(ws, "go", "env", "GOCACHE"); ok {
		user := strings.TrimSpace(gc)
		if user != "" && Writable(pol, filepath.Join(user, "x")) {
			t.Fatalf("the user's Go build cache %s must not be writable", user)
		}
	}
	if err := exec.Command("sh", "-c", mustWrap(t, "mkdir -p \"$GOCACHE\" && touch \"$GOCACHE/probe\"", pol)).Run(); err != nil {
		t.Fatalf("the private cache must be writable: %v", err)
	}
}
