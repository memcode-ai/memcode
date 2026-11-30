package runtime

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/memcode-ai/memcode/internal/statedir"
)

// AnalysisPolicy governs shared analytical behavior for plan and research modes.
type AnalysisPolicy struct {
	Mode              string
	ReflectionMode    string
	AllowScratchpad   bool
	ExecutionApproval bool
}

var (
	PlanPolicy = AnalysisPolicy{
		Mode:              "plan",
		ReflectionMode:    "reflect",
		AllowScratchpad:   true,
		ExecutionApproval: true,
	}
	ResearchPolicy = AnalysisPolicy{
		Mode:              "research",
		ReflectionMode:    "research_reflect",
		AllowScratchpad:   true,
		ExecutionApproval: false,
	}
)

type researchTurnCtxKey struct{}

func withResearchTurn(ctx context.Context) context.Context {
	return context.WithValue(ctx, researchTurnCtxKey{}, true)
}

func isResearchTurn(ctx context.Context) bool {
	if ctx == nil {
		return false
	}
	v, _ := ctx.Value(researchTurnCtxKey{}).(bool)
	return v
}

func (s *Session) analysisPolicy(ctx context.Context) *AnalysisPolicy {
	if isResearchTurn(ctx) {
		p := ResearchPolicy
		return &p
	}
	if s != nil && s.planCtl.Planning() {
		p := PlanPolicy
		return &p
	}
	return nil
}

// ScratchpadDir returns the session-scoped scratchpad directory under
// $TMPDIR/memcode/<project-id>/<session-id>/scratchpad, creating it (0700) on first use.
func (s *Session) ScratchpadDir() (string, error) {
	if s.root == "" {
		return "", fmt.Errorf("scratchpad unavailable: session root is empty")
	}
	sid := s.sessionID
	if sid == "" {
		sid = "default"
	}
	projID := filepath.Base(statedir.For(s.root))
	dir := filepath.Join(os.TempDir(), "memcode", projID, sid, "scratchpad")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", fmt.Errorf("create scratchpad dir: %w", err)
	}
	if resolved, err := filepath.EvalSymlinks(dir); err == nil {
		dir = resolved
	}
	return dir, nil
}

// resolveScratchpadPath resolves p inside scratchpadDir, rejecting any path
// that escapes scratchpadDir (including via symlinks or ..).
func resolveScratchpadPath(scratchpadDir, p string) (string, error) {
	if p == "" {
		return "", fmt.Errorf("empty path")
	}
	// If p is absolute, make it relative to scratchpadDir if it's inside it.
	if filepath.IsAbs(p) {
		cleanScratch := filepath.Clean(scratchpadDir)
		cleanP := filepath.Clean(p)
		if cleanP == cleanScratch {
			return "", fmt.Errorf("path %q must name a file inside scratchpad", p)
		}
		rel, err := filepath.Rel(cleanScratch, cleanP)
		if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			return "", fmt.Errorf("path %q is outside scratchpad %q", p, scratchpadDir)
		}
		p = rel
	}
	return safeJoin(scratchpadDir, p)
}

// sanitizedAnalyticalEnv returns a copy of os.Environ() with credential/API-key
// variables stripped and MEMCODE_SCRATCHPAD set to scratchpad.
func sanitizedAnalyticalEnv(scratchpad string) []string {
	isSecret := func(k string) bool {
		u := strings.ToUpper(k)
		if strings.HasPrefix(u, "AWS_") {
			return true
		}
		for _, pat := range []string{"KEY", "TOKEN", "SECRET", "PASSWORD", "CREDENTIAL"} {
			if strings.Contains(u, pat) {
				return true
			}
		}
		return false
	}
	var env []string
	for _, kv := range os.Environ() {
		k, _, ok := strings.Cut(kv, "=")
		if !ok || k == "MEMCODE_SCRATCHPAD" || isSecret(k) {
			continue
		}
		env = append(env, kv)
	}
	if scratchpad != "" {
		env = append(env, "MEMCODE_SCRATCHPAD="+scratchpad)
	}
	return env
}

// AnnounceResearch prints the /research turn header to scrollback.
func (s *Session) AnnounceResearch(topic string) {
	s.toolLine(true, "Research", "", topic, false)
}
