// Package sandbox wraps agent shell commands in an OS-level containment layer
// — defense-in-depth UNDER the permission classifier, not a replacement for
// it. The classifier decides whether a command may run; the sandbox bounds
// what a permitted command can touch if it (or something it spawns) misbehaves.
//
// Modes:
//
//	ReadOnly   — read-only sessions (plan/scout shells): the filesystem is
//	             readable but only tmp + tool caches are writable. Always on
//	             for read-only sessions when the platform supports it.
//	Workspace  — the default for every bash call: writes confined to the
//	             workspace (root + its repos' git dirs), tmp, caches and
//	             toolchain stores (workspace.go), plus capability grants.
//	             Network stays available.
//
// Backends: macOS sandbox-exec (Seatbelt), Linux bubblewrap (bwrap) when
// installed. No backend → commands run unwrapped, exactly as before (fail
// open: the sandbox strengthens an existing gate, it must never brick a
// platform). MEMCODE_SANDBOX=0 force-disables wrapping everywhere.
//
// Nesting (probe.go): a process already inside an OS sandbox cannot start
// Seatbelt again. That is NOT "no backend": Probe detects it, Blocked refuses
// the command up front (fail closed), and only an approved outside_sandbox
// run executes it. Sandboxed processes carry MEMCODE_SANDBOX_ACTIVE so tests
// and tools can recognize the condition (the Codex CODEX_SANDBOX pattern).
//
// Possible future backend: macOS 27's Endpoint Security descendants client
// (es_new_descendants_client) authorizes a whole process tree without each
// child applying its own profile, which would remove the nesting limit
// (tracked upstream in openai/codex#38028). Not adopted: it needs an
// entitled ES client and a new OS release.
package sandbox

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"
)

// Mode is the containment level.
type Mode int

const (
	Off Mode = iota
	ReadOnly
	Workspace
)

// Policy is what a wrapped command may touch.
type Policy struct {
	Mode Mode
	Root string // repo root (Workspace mode's writable tree)
	// Scratchpad is the session-scoped writable scratchpad directory for analytical modes.
	Scratchpad string
	// StrictScratchpad confines writes exclusively to Scratchpad (no broad /tmp or ~/.cache),
	// hides host /tmp in bwrap via --tmpfs /tmp, and denies network.
	StrictScratchpad bool
	// DenyNetwork additionally cuts ALL network egress (Seatbelt deny network*,
	// bwrap --unshare-net). Used by mcp_code_exec: with writes confined AND no
	// network, generated code loses its exfiltration channel and can gate at
	// Medium instead of Dangerous. Bash keeps network (builds/tests need it).
	DenyNetwork bool
	// AllowWrite are extra writable trees granted for this command (the bash
	// tool's allow_write capability). Workspace mode only; the command stays
	// sandboxed.
	AllowWrite []string
	// Credentials are catalog classes (or "env:NAME" variables) lifted from
	// the credential shield for this command.
	Credentials []string
	// Shield keeps memcode's own credentials and authority out of the command's
	// reach, in every mode including Off: see shield.go. Set by PolicyFor unless
	// sandboxing is force-disabled.
	Shield *Shield
}

// EnvVar controls sandboxing: "0"/"off"/"false" force-disables all wrapping
// (containment and shield) as the escape hatch. Anything else — unset, "1",
// "workspace" — keeps the default: Workspace containment for normal sessions,
// ReadOnly for read-only ones.
const EnvVar = "MEMCODE_SANDBOX"

// Disabled reports whether the user force-disabled the sandbox.
func Disabled() bool {
	switch strings.ToLower(os.Getenv(EnvVar)) {
	case "0", "off", "false":
		return true
	}
	return false
}

// PolicyFor decides the policy for a bash call: read-only sessions get
// ReadOnly containment, normal sessions Workspace containment; both carry the
// shield.
func PolicyFor(readOnly bool, root string) Policy {
	if Disabled() {
		return Policy{Mode: Off}
	}
	if readOnly {
		return Policy{Mode: ReadOnly, Root: root, Shield: ShieldFor(root)}
	}
	return Policy{Mode: Workspace, Root: root, Shield: ShieldFor(root)}
}

// Contains reports whether a command run under p is actually contained by
// the OS on this host: a writing policy, wrapping available, not nested.
// This is what Auto mode's "contained = allowed" rests on.
func Contains(p Policy) bool {
	return (p.Mode == Workspace || p.Mode == ReadOnly) && Supported(p) && Blocked(p) == nil
}

// seatbeltBin is the absolute path, never PATH-resolved.
const seatbeltBin = "/usr/bin/sandbox-exec"

// Supported reports whether Wrap would ACTUALLY contain under p on this
// platform — callers that scale a permission gate to the containment (mcp_code_exec:
// sandboxed+no-network = Medium, unsandboxed = Dangerous) must know the
// difference between "asked for a sandbox" and "got one". The binary existing
// is not enough: inside another sandbox Seatbelt refuses to start (Probe).
func Supported(p Policy) bool {
	if p.Mode == Off && p.Shield == nil {
		return false
	}
	return Probe().OK
}

var (
	bwrapOnce sync.Once
	bwrapOK   bool
)

// bwrapWorks reports whether bubblewrap can actually create a sandbox here.
// Installed is not enough: containers and CI runners often forbid the user
// namespaces it needs, and wrapping every command in a bwrap that always
// fails would break every command. Probed once per process.
func bwrapWorks() bool {
	bwrapOnce.Do(func() {
		bin, err := exec.LookPath("bwrap")
		if err != nil {
			return
		}
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		bwrapOK = exec.CommandContext(ctx, bin, "--ro-bind", "/", "/", "--dev", "/dev", "--proc", "/proc", "true").Run() == nil
	})
	return bwrapOK
}

// Wrap returns a shell line that runs command under the policy's containment,
// and whether wrapping applies. ok=false means run the command unchanged
// (policy Off, or no backend on this platform). Inside another sandbox
// (Probe().Nested) it still wraps — the line fails closed — so a caller that
// forgot Blocked can never run a command unconfined. The wrapped process and
// everything it starts see MarkerEnv set to the backend name.
func Wrap(command string, p Policy) (string, bool) {
	if (p.Mode == Off && p.Shield == nil) || strings.TrimSpace(command) == "" {
		return command, false
	}
	switch runtime.GOOS {
	case "darwin":
		if _, err := os.Stat(seatbeltBin); err != nil {
			return command, false
		}
		return unsetPrefix(p) + MarkerEnv + "=seatbelt " + tmpEnv(p) + seatbeltBin + " -p " + shq(seatbeltProfile(p)) + " /bin/sh -c " + shq(command), true
	case "linux":
		bwrap, err := exec.LookPath("bwrap")
		if err != nil || !bwrapWorks() {
			return command, false
		}
		return unsetPrefix(p) + MarkerEnv + "=bwrap " + tmpEnv(p) + bwrapLine(bwrap, command, p), true
	default:
		return command, false
	}
}

// tmpEnv points a contained command's TMPDIR at the canonical per-user temp
// dir, so tools write where the policy allows (macOS reports /var/folders,
// the kernel checks /private/var/folders).
func tmpEnv(p Policy) string {
	if p.Mode == Off || p.StrictScratchpad {
		return ""
	}
	var b strings.Builder
	if t := TempDir(); t != "" {
		b.WriteString("TMPDIR=" + shq(t+"/") + " ")
	}
	for _, kv := range PrivateCacheEnv() {
		k, v, _ := strings.Cut(kv, "=")
		b.WriteString(k + "=" + shq(v) + " ")
	}
	return b.String()
}

// seatbeltProfile builds the macOS sandbox profile: allow everything, then
// deny writes, then re-allow the writable set, then the shield, then the
// protected paths inside the writable set (last rule wins).
func seatbeltProfile(p Policy) string {
	var allow []string
	if p.StrictScratchpad {
		allow = append(allow, `(literal "/dev/null")`)
		if p.Scratchpad != "" {
			sp := p.Scratchpad
			if resolved, err := filepath.EvalSymlinks(sp); err == nil {
				sp = resolved
			}
			allow = append(allow, fmt.Sprintf("(subpath %q)", sp))
		}
	} else {
		for _, path := range WritableRoots(p) {
			allow = append(allow, fmt.Sprintf("(subpath %q)", path))
		}
	}
	profile := "(version 1)\n(allow default)"
	if p.Mode != Off || p.StrictScratchpad {
		if len(allow) > 0 {
			profile += "\n(deny file-write*)\n(allow file-write* " + strings.Join(allow, " ") + ")"
		} else {
			profile += "\n(deny file-write*)"
		}
	}
	profile += p.Shield.seatbelt(p.Mode)
	if dirs, files := ProtectedPaths(p); len(dirs)+len(files) > 0 {
		for _, d := range dirs {
			profile += fmt.Sprintf("\n(deny file-write* (subpath %q))", d)
		}
		for _, f := range files {
			// Data and create only for the small pointer files that git itself
			// deletes along with a worktree (`git worktree remove`): once gone they
			// can't be written again.
			ops := "file-write*"
			if disposablePointer(p.Root, f) {
				ops = "file-write-data file-write-create"
			}
			profile += fmt.Sprintf("\n(deny %s (literal %q))", ops, f)
		}
		// Renaming or removing a directory above a protected path would let it be
		// replaced; this denies that and nothing else about the directory.
		for _, d := range PinnedDirs(p) {
			profile += fmt.Sprintf("\n(deny file-write-unlink (literal %q))", d)
		}
	}
	profile += credSeatbelt(p)
	if p.DenyNetwork || p.StrictScratchpad {
		// Last rule wins in SBPL: this overrides the (allow default) for every
		// network operation. Inherited pipes are unaffected (they're fds, not
		// sockets) — the mcp_code_exec bridge keeps working.
		profile += "\n(deny network*)"
	}
	return profile
}

// bwrapLine builds the Linux bubblewrap invocation: read-only root bind, tmp
// and caches (and the workspace, per policy) bound writable.
func bwrapLine(bwrap, command string, p Policy) string {
	rootBind := "--ro-bind"
	if p.Mode == Off && !p.StrictScratchpad {
		rootBind = "--bind" // shield only: everything stays writable except what the shield protects
	}
	args := []string{shq(bwrap), rootBind, "/", "/", "--dev", "/dev", "--proc", "/proc", "--die-with-parent"}
	if p.DenyNetwork || p.StrictScratchpad {
		args = append(args, "--unshare-net") // isolated net namespace: loopback only, no egress
	}
	bindIfExists := func(path string) {
		if st, err := os.Stat(path); err == nil && st.IsDir() {
			args = append(args, "--bind", shq(path), shq(path))
		}
	}
	if p.StrictScratchpad {
		args = append(args, "--tmpfs", "/tmp")
		if p.Scratchpad != "" {
			sp := p.Scratchpad
			if resolved, err := filepath.EvalSymlinks(sp); err == nil {
				sp = resolved
			}
			bindIfExists(sp)
		}
	} else {
		for _, path := range WritableRoots(p) {
			if path != "/dev" {
				bindIfExists(path)
			}
		}
	}
	dirs, files := ProtectedPaths(p)
	// A mount point can't be renamed or removed: bind each pinned directory onto
	// itself (parents first), then lay the read-only binds on top. A protected
	// file that doesn't exist yet can't be covered this way.
	//
	// A bind takes the HOST's view of its source, so it undoes every mount made
	// below it. Pins therefore go BEFORE the shield. The shield then re-binds the
	// working tree, which undoes the pins inside it, so those are repeated after
	// it, except any that would in turn uncover something the shield hid.
	pins := PinnedDirs(p)
	for _, d := range pins {
		bindIfExists(d)
	}
	args = append(args, p.Shield.bwrap(p.Mode)...)
	for _, d := range pins {
		if p.Root != "" && within(d, canon(p.Root)) && !p.Shield.hidesUnder(d) {
			bindIfExists(d)
		}
	}
	for _, d := range append(dirs, files...) {
		if _, err := os.Stat(d); err == nil && !disposablePointer(p.Root, d) {
			// (A mounted pointer file would make `git worktree remove` fail.)
			args = append(args, "--ro-bind", shq(d), shq(d))
		}
	}
	args = append(args, credBwrap(p)...)
	args = append(args, "/bin/sh", "-c", shq(command))
	return strings.Join(args, " ")
}

// shq single-quotes s for POSIX shells (” + the '\” dance).
func shq(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}
