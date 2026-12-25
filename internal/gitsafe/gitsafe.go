// Package gitsafe builds the git commands memcode itself runs. Those run
// outside the agent's sandbox, in a repository whose config the user may not
// have written, so they must not start programs that config names.
//
// Leaf package (stdlib only).
package gitsafe

import (
	"context"
	"os/exec"
	"strings"
)

// Command is exec.Command("git", args...) with the hardening below.
func Command(args ...string) *exec.Cmd {
	return exec.Command("git", Args(args...)...)
}

// CommandContext is Command bound to ctx.
func CommandContext(ctx context.Context, args ...string) *exec.Cmd {
	return exec.CommandContext(ctx, "git", Args(args...)...)
}

// reads are the subcommands that only inspect: no repository hook is part of
// what they're asked to do.
var reads = map[string]bool{
	"blame": true, "branch": true, "cat-file": true, "check-ignore": true, "diff": true,
	"for-each-ref": true, "grep": true, "log": true, "ls-files": true, "ls-tree": true,
	"merge-base": true, "merge-tree": true, "remote": true, "rev-list": true, "rev-parse": true,
	"show": true, "status": true, "symbolic-ref": true,
}

// Args returns args with the hardening applied:
//   - core.fsmonitor is always off (a config value git runs as a program);
//   - inspecting subcommands also run no hooks (commit, push and worktree keep
//     the user's hooks, which they expect to run);
//   - diff, log and show use no external diff or textconv program.
func Args(args ...string) []string {
	i := subcommand(args)
	out := []string{"-c", "core.fsmonitor=false"}
	if i < 0 {
		return append(out, args...)
	}
	sub := args[i]
	if reads[sub] {
		out = append(out, "-c", "core.hooksPath=/dev/null")
	}
	out = append(out, args[:i+1]...)
	switch sub {
	case "diff", "log", "show":
		out = append(out, "--no-ext-diff", "--no-textconv")
	}
	return append(out, args[i+1:]...)
}

// subcommand is the index of the git subcommand in args, or -1.
func subcommand(args []string) int {
	for i := 0; i < len(args); i++ {
		switch a := args[i]; {
		case a == "-C" || a == "-c" || a == "--git-dir" || a == "--work-tree" || a == "--namespace":
			i++
		case strings.HasPrefix(a, "-"):
		default:
			return i
		}
	}
	return -1
}
