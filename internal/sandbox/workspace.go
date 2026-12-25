package sandbox

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"time"
)

// workspace.go — what "contained" means for an ordinary bash call: the set of
// trees a Workspace-mode command may write, and the paths inside them it may
// not. Everything here is canonical (symlinks resolved), because the kernel
// checks resolved paths: /tmp is /private/tmp on macOS, and a workspace
// symlink that points outside must not drag its target into the writable set.
//
// Writable:
//   - the policy root, plus the git common dir of every repo under it (a linked
//     worktree's objects and refs live in its main repo's .git);
//   - /tmp and the user's $TMPDIR (the wrapped command's TMPDIR is set to it);
//   - the OS user cache dir (and ~/.cache, the XDG default many CLIs use on
//     macOS too);
//   - stores the workspace's own toolchains REPORT (go env GOMODCACHE, npm
//     config get cache, …), detected by marker file — no hardcoded list of
//     home-directory paths;
//   - capability grants (Policy.AllowWrite).
//
// Protected inside those: each git dir's hooks, config, config.worktree and
// commondir (its own, its worktrees' and its submodules'), the "gitdir:" file
// of a linked checkout, and the root's shell startup files. A hook or a config
// value is code that runs later, outside any sandbox. The git dirs and the
// directories above them can't be renamed or removed either (PinnedDirs), or a
// protected file could be swapped out from under its path.

// probeTimeout bounds each toolchain/git query.
const probeTimeout = 2 * time.Second

// Canon is canon for callers outside the package: absolute, symlinks resolved
// on the longest existing prefix.
func Canon(p string) string { return canon(p) }

// canon resolves symlinks on the longest existing prefix (see real).
func canon(p string) string {
	if p == "" {
		return ""
	}
	if !filepath.IsAbs(p) {
		if a, err := filepath.Abs(p); err == nil {
			p = a
		}
	}
	return real(p)
}

// TempDir is the per-user temp dir a contained command uses, canonical
// (on macOS /private/var/folders/…/T). Empty when $TMPDIR is unset or /tmp.
func TempDir() string {
	t := strings.TrimSpace(os.Getenv("TMPDIR"))
	if t == "" {
		return ""
	}
	c := canon(t)
	if c == "/tmp" || c == "/private/tmp" {
		return ""
	}
	return c
}

// PrivateCacheRoot is where sandboxed commands keep the caches that would be
// unsafe to share with the user's own (unsandboxed) builds: an agent command
// that could write the user's Go build cache could plant an object file the
// user's next `go build` links without checking. Canonical; created lazily.
func PrivateCacheRoot() string {
	c, err := os.UserCacheDir()
	if err != nil {
		return ""
	}
	return canon(filepath.Join(c, "memcode-sandbox"))
}

// PrivateCacheEnv redirects the unverified caches to PrivateCacheRoot.
func PrivateCacheEnv() []string {
	r := PrivateCacheRoot()
	if r == "" {
		return nil
	}
	_ = os.MkdirAll(r, 0o700)
	return []string{"GOCACHE=" + filepath.Join(r, "go-build"), "PIP_CACHE_DIR=" + filepath.Join(r, "pip")}
}

// baseWritable is the temp set, independent of the workspace. The user cache
// dirs (~/Library/Caches, ~/.cache) are NOT here: they also hold tokens (e.g.
// ~/.cache/huggingface/token) and app updater payloads. Caches a command
// needs come from the toolchains the workspace uses (toolchainStores).
func baseWritable() []string {
	paths := []string{"/tmp", "/private/tmp", "/dev"}
	if t := TempDir(); t != "" {
		paths = append(paths, t)
	}
	if r := PrivateCacheRoot(); r != "" {
		paths = append(paths, r)
	}
	return paths
}

// WritableRoots is every tree a command under p may write, canonical and
// de-duplicated. ReadOnly gets only temp + caches; Off (no containment) and
// StrictScratchpad policies return nil.
func WritableRoots(p Policy) []string {
	if p.StrictScratchpad || p.Mode == Off {
		return nil
	}
	paths := baseWritable()
	if p.Root != "" {
		// Read-only sessions need the build caches too (go vet, go list).
		paths = append(paths, toolchainStores(p.Root, reposUnder(p.Root))...)
	}
	if p.Mode == Workspace {
		if p.Root != "" {
			repos := reposUnder(p.Root)
			paths = append(paths, canon(p.Root))
			for _, r := range repos {
				if d := gitCommonDir(r); d != "" {
					paths = append(paths, d)
				}
			}
		}
		for _, w := range p.AllowWrite {
			paths = append(paths, canon(w))
		}
	}
	return dedupe(paths)
}

// Writable reports whether path falls inside a writable root of p.
func Writable(p Policy, path string) bool {
	c := canon(path)
	for _, r := range WritableRoots(p) {
		if within(c, r) {
			return true
		}
	}
	return false
}

// within reports whether p is root or under it.
func within(p, root string) bool {
	return p == root || strings.HasPrefix(p, strings.TrimSuffix(root, "/")+"/")
}

// ProtectedPaths are write-denied even inside the writable roots: see the list
// at the top of this file.
func ProtectedPaths(p Policy) (dirs, files []string) {
	if p.Mode != Workspace || p.Root == "" {
		return nil, nil
	}
	root := canon(p.Root)
	for _, g := range gitDirs(p.Root) {
		names := []string{"config", "config.worktree", "commondir"}
		if linkedGitDir(g) {
			names = names[1:] // a linked worktree has no config of its own
		} else {
			dirs = append(dirs, filepath.Join(g, "hooks"))
		}
		for _, name := range names {
			files = append(files, filepath.Join(g, name))
		}
	}
	for _, r := range reposUnder(p.Root) {
		dotGit := filepath.Join(r, ".git")
		if st, err := os.Lstat(dotGit); err == nil && !st.IsDir() {
			files = append(files, canon(dotGit))
		}
	}
	for _, rc := range []string{".bashrc", ".bash_profile", ".bash_login", ".profile", ".zshrc", ".zshenv", ".zprofile", ".zlogin"} {
		files = append(files, filepath.Join(root, rc))
	}
	return liftGranted(dedupe(dirs), p.AllowWrite), liftGranted(dedupe(files), p.AllowWrite)
}

// gitDirs is every git directory reachable from the repos under root: each
// repo's own and common dir, plus the worktree and submodule dirs inside them.
func gitDirs(root string) []string {
	var out []string
	var add func(g string)
	add = func(g string) {
		out = append(out, g)
		if ents, err := os.ReadDir(filepath.Join(g, "worktrees")); err == nil {
			for _, e := range ents {
				if e.IsDir() {
					out = append(out, filepath.Join(g, "worktrees", e.Name()))
				}
			}
		}
		// Submodule names may contain slashes: walk down to each git dir.
		var walk func(dir string, depth int)
		walk = func(dir string, depth int) {
			ents, err := os.ReadDir(dir)
			if err != nil || depth > 6 {
				return
			}
			for _, e := range ents {
				if !e.IsDir() {
					continue
				}
				sub := filepath.Join(dir, e.Name())
				if _, err := os.Stat(filepath.Join(sub, "HEAD")); err == nil {
					add(sub)
				} else if _, err := os.Stat(filepath.Join(sub, "config")); err == nil {
					add(sub)
				} else {
					walk(sub, depth+1)
				}
			}
		}
		walk(filepath.Join(g, "modules"), 0)
	}
	for _, r := range reposUnder(root) {
		for _, g := range []string{gitCommonDir(r), canon(filepath.Join(r, ".git"))} {
			if g == "" {
				continue
			}
			if st, err := os.Stat(g); err != nil || !st.IsDir() {
				continue // a worktree's .git is a FILE: its hooks/config are the common dir's
			}
			add(g)
		}
	}
	return dedupe(out)
}

// linkedGitDir reports a linked worktree's private git dir
// (<common>/worktrees/<name>).
func linkedGitDir(g string) bool { return filepath.Base(filepath.Dir(g)) == "worktrees" }

// disposablePointer reports a protected file that git itself deletes along with
// a linked checkout other than the root: that worktree's pointer files. They
// are protected against writes, but don't pin their directories, so
// `git worktree remove` keeps working.
func disposablePointer(root, f string) bool {
	root = canon(root)
	own := "" // the root's git dir when the root is itself a linked worktree
	if data, err := os.ReadFile(filepath.Join(root, ".git")); err == nil {
		if d, ok := strings.CutPrefix(strings.TrimSpace(string(data)), "gitdir:"); ok {
			if d = strings.TrimSpace(d); !filepath.IsAbs(d) {
				d = filepath.Join(root, d)
			}
			own = canon(d)
		}
	}
	dir := filepath.Dir(f)
	switch filepath.Base(f) {
	case "commondir", "config.worktree":
		return linkedGitDir(dir) && dir != own
	case ".git":
		return dir != root
	}
	return false
}

// PinnedDirs are the directories that must stay where they are for
// ProtectedPaths to mean anything: every directory, inside a writable root,
// above a protected git path. Their contents stay writable. Parents come
// before children.
func PinnedDirs(p Policy) []string {
	dirs, files := ProtectedPaths(p)
	if len(dirs)+len(files) == 0 {
		return nil
	}
	roots := WritableRoots(p)
	var out []string
	for _, path := range append(dirs, files...) {
		if disposablePointer(p.Root, path) {
			continue
		}
		for d := filepath.Dir(path); d != filepath.Dir(d); d = filepath.Dir(d) {
			inside := false
			for _, r := range roots {
				inside = inside || within(d, r)
			}
			if !inside {
				break
			}
			out = append(out, d)
		}
	}
	out = dedupe(out)
	sort.Strings(out)
	return out
}

// liftGranted drops a protected path that a grant names EXACTLY (or names a
// path inside): the user approved writing that protected thing for this
// command or session (allow_write: [".git/config"] for `git push -u`). A
// grant of a parent directory never lifts it.
func liftGranted(paths, grants []string) []string {
	var out []string
	for _, p := range paths {
		lifted := false
		for _, g := range grants {
			if within(canon(g), p) {
				lifted = true
			}
		}
		if !lifted {
			out = append(out, p)
		}
	}
	return out
}

// Protected reports whether path is write-protected inside p's writable set
// (a repo's hooks/config, a startup file, a git dir that may not be moved) and
// not lifted by a grant.
func Protected(p Policy, path string) bool {
	c := canon(path)
	dirs, files := ProtectedPaths(p)
	for _, d := range PinnedDirs(p) {
		if c == d && filepath.Base(d) == ".git" {
			return true
		}
	}
	for _, d := range dirs {
		if within(c, d) {
			return true
		}
	}
	for _, f := range files {
		if c == f {
			return true
		}
	}
	return false
}

func dedupe(in []string) []string {
	seen := map[string]bool{}
	var out []string
	for _, p := range in {
		if p != "" && !seen[p] {
			seen[p] = true
			out = append(out, p)
		}
	}
	return out
}

// skipDirs are never searched for nested repos.
var skipDirs = map[string]bool{"node_modules": true, "vendor": true, ".git": true, "dist": true, "build": true, ".next": true, "target": true}

var (
	reposMu    sync.Mutex
	reposCache = map[string][]string{}
)

// reposUnder lists the git repos at root and up to two levels below it
// (a workspace folder of checkouts, a nested repo), cached per root.
func reposUnder(root string) []string {
	root = canon(root)
	reposMu.Lock()
	if r, ok := reposCache[root]; ok {
		reposMu.Unlock()
		return r
	}
	reposMu.Unlock()
	var repos []string
	var walk func(dir string, depth int)
	walk = func(dir string, depth int) {
		if _, err := os.Lstat(filepath.Join(dir, ".git")); err == nil {
			repos = append(repos, dir)
		}
		if depth == 2 {
			return
		}
		ents, err := os.ReadDir(dir)
		if err != nil {
			return
		}
		for _, e := range ents {
			if e.IsDir() && !skipDirs[e.Name()] && !strings.HasPrefix(e.Name(), ".") {
				walk(filepath.Join(dir, e.Name()), depth+1)
			}
		}
	}
	walk(root, 0)
	sort.Strings(repos)
	reposMu.Lock()
	reposCache[root] = repos
	reposMu.Unlock()
	return repos
}

var (
	commonMu    sync.Mutex
	commonCache = map[string]string{}
)

// gitCommonDir is repo's shared git dir (for a linked worktree, the main
// repo's .git), canonical; "" when git can't say. Cached per repo.
func gitCommonDir(repo string) string {
	commonMu.Lock()
	if d, ok := commonCache[repo]; ok {
		commonMu.Unlock()
		return d
	}
	commonMu.Unlock()
	d := ""
	if out, ok := query(repo, "git", "-c", "core.fsmonitor=false", "-c", "core.hooksPath=/dev/null", "rev-parse", "--path-format=absolute", "--git-common-dir"); ok {
		d = canon(strings.TrimSpace(out))
	}
	commonMu.Lock()
	commonCache[repo] = d
	commonMu.Unlock()
	return d
}

// query runs a short-lived probe command with the shared timeout.
func query(dir string, name string, args ...string) (string, bool) {
	bin, err := exec.LookPath(name)
	if err != nil {
		return "", false
	}
	ctx, cancel := context.WithTimeout(context.Background(), probeTimeout)
	defer cancel()
	c := exec.CommandContext(ctx, bin, args...)
	c.Dir = dir
	out, err := c.Output()
	if err != nil {
		return "", false
	}
	return string(out), true
}

// toolchain maps a marker file to the command that reports where that
// toolchain keeps its shared store. Values are paths, one per line.
type toolchain struct {
	markers []string
	report  func(dir string) []string
}

var toolchains = []toolchain{
	{[]string{"go.mod", "go.work"}, func(dir string) []string {
		// The module cache only: modules are verified against go.sum when
		// downloaded and extracted read-only. The BUILD cache is not
		// verified, so sandboxed commands get a private one (PrivateCacheEnv).
		out, _ := query(dir, "go", "env", "GOMODCACHE")
		return strings.Split(out, "\n")
	}},
	{[]string{"package.json"}, func(dir string) []string {
		out, _ := query(dir, "npm", "config", "get", "cache")
		paths := []string{out}
		if _, err := os.Stat(filepath.Join(dir, "pnpm-lock.yaml")); err == nil {
			p, _ := query(dir, "pnpm", "store", "path")
			paths = append(paths, p)
		}
		return paths
	}},
	{[]string{"Cargo.toml"}, func(string) []string {
		// Only the download caches: $CARGO_HOME itself also holds
		// credentials.toml, config.toml (build wrappers) and bin/ (on PATH).
		h := os.Getenv("CARGO_HOME")
		if h == "" {
			home, err := os.UserHomeDir()
			if err != nil {
				return nil
			}
			h = filepath.Join(home, ".cargo")
		}
		return []string{filepath.Join(h, "registry"), filepath.Join(h, "git")}
	}},
	// Python: no shared store — pip's wheel cache isn't hash-verified on
	// reuse, so sandboxed commands use a private one (PrivateCacheEnv).
}

var (
	storesMu    sync.Mutex
	storesCache = map[int]map[string]bool{} // toolchain index → reported stores, once per process
)

// toolchainStores returns the stores of every toolchain whose marker appears
// at root or in a repo under it. Each toolchain is asked once per process.
func toolchainStores(root string, repos []string) []string {
	dirs := append([]string{canon(root)}, repos...)
	var out []string
	for i, tc := range toolchains {
		at := ""
		for _, d := range dirs {
			for _, m := range tc.markers {
				if _, err := os.Stat(filepath.Join(d, m)); err == nil && at == "" {
					at = d
				}
			}
		}
		if at == "" {
			continue
		}
		storesMu.Lock()
		got, ok := storesCache[i]
		storesMu.Unlock()
		if !ok {
			got = map[string]bool{}
			for _, p := range tc.report(at) {
				if p = strings.TrimSpace(p); filepath.IsAbs(p) && !tooBroad(p) {
					got[canon(p)] = true
				}
			}
			storesMu.Lock()
			storesCache[i] = got
			storesMu.Unlock()
		}
		for p := range got {
			out = append(out, p)
		}
	}
	sort.Strings(out)
	return out
}

// tooBroad rejects a reported store that would open up a whole home or the
// filesystem root (a misconfigured GOMODCACHE=$HOME must not uncontain $HOME).
func tooBroad(p string) bool {
	c := canon(p)
	if c == "/" || runtime.GOOS == "windows" {
		return true
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return false
	}
	if c == canon(home) || within(canon(home), c) {
		return true
	}
	// A store that is, contains, or sits inside a credentials/config tree
	// (a misconfigured GOMODCACHE=~/.config/x) must not become writable.
	for _, d := range sensitiveHomeDirs {
		sd := canon(filepath.Join(home, d))
		if within(c, sd) || within(sd, c) {
			return true
		}
	}
	return false
}

// sensitiveHomeDirs hold credentials or configuration that runs code.
var sensitiveHomeDirs = []string{".ssh", ".aws", ".gnupg", ".config", ".kube", ".docker", ".memcode",
	".claude", ".codex", ".netrc", ".npmrc", ".pypirc", ".gitconfig", ".local/bin", "Library/Keychains",
	"Library/LaunchAgents", ".cargo/bin", ".cargo/credentials.toml", "go/bin"}
