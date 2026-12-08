package runtime

import (
	"context"
	"fmt"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/memcode-ai/memcode/internal/sandbox"
)

// toolProcessPolicy is for run_tests and one-shot diagnostics only. These
// tools can execute project code, but have no interface for granting access
// to credentials or extra write paths. Do not inherit any Bash grants.
func (s *Session) toolProcessPolicy() sandbox.Policy {
	p := sandbox.PolicyFor(s.readOnly || s.chatReadOnly, s.root)
	p.DenyNetwork = p.Mode == sandbox.ReadOnly
	return p
}

// runToolProcess launches a fixed argv via the existing sandbox wrapper. No
// policy, unsupported backend, and wrapper failures never lead to a direct run.
func (s *Session) runToolProcess(ctx context.Context, dir, bin string, args ...string) ([]byte, error) {
	p := s.toolProcessPolicy()
	if p.Shield == nil {
		return nil, fmt.Errorf("%s not run: credential shielding is disabled; enable the memcode sandbox", bin)
	}
	if err := sandbox.Blocked(p); err != nil {
		return nil, fmt.Errorf("%s not run: %w; start memcode outside the other sandbox", bin, err)
	}
	if a := sandbox.Probe(); !a.OK {
		return nil, fmt.Errorf("%s not run: credential shielding requires a working OS sandbox: %s", bin, a.Reason)
	}
	path, err := exec.LookPath(bin)
	if err != nil {
		return nil, fmt.Errorf("cannot locate %s: %w", bin, err)
	}
	path, err = filepath.Abs(path)
	if err != nil {
		return nil, fmt.Errorf("cannot resolve %s: %w", bin, err)
	}
	line, ok := sandbox.WrapArgv(append([]string{path}, args...), p)
	if !ok {
		return nil, fmt.Errorf("%s not run: could not apply the credential shield", bin)
	}
	cmd := exec.CommandContext(ctx, "/bin/sh", "-c", line)
	cmd.Dir = dir
	// Filter before starting even the wrapper shell. WrapArgv also emits unsets
	// for valid shell identifiers, but environment keys need not be identifiers.
	env := cmd.Environ()
	scrub := sandbox.ScrubbedEnv(p, env)
	cmd.Env = slices.DeleteFunc(env, func(kv string) bool {
		name, _, _ := strings.Cut(kv, "=")
		_, found := slices.BinarySearch(scrub, name)
		return found
	})
	cmd.WaitDelay = 2 * time.Second // descendants may still hold output pipes after cancellation
	out, err := cmd.CombinedOutput()
	if ctx.Err() != nil {
		return out, fmt.Errorf("%s: %w", bin, ctx.Err())
	}
	if err != nil {
		return out, fmt.Errorf("%s: %w", bin, err)
	}
	return out, nil
}
