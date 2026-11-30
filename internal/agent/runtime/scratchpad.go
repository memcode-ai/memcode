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
	Mode               string
	ReflectionMode     string
	AllowScratchpad    bool
	ExecutionApproval  bool
	AskBeforeSynthesis bool
}

var (
	PlanPolicy = AnalysisPolicy{
		Mode:               "plan",
		ReflectionMode:     "reflect",
		AllowScratchpad:    true,
		ExecutionApproval:  true,
		AskBeforeSynthesis: true,
	}
	ResearchPolicy = AnalysisPolicy{
		Mode:               "research",
		ReflectionMode:     "research_reflect",
		AllowScratchpad:    true,
		ExecutionApproval:  false,
		AskBeforeSynthesis: false,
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

func (s *Session) isResearchMode(ctx context.Context) bool {
	return isResearchTurn(ctx) || (s != nil && s.planCtl.Researching())
}

func (s *Session) analysisPolicy(ctx context.Context) *AnalysisPolicy {
	if s.isResearchMode(ctx) {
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
	if err := os.MkdirAll(filepath.Join(dir, "tmp"), 0o700); err != nil {
		return "", fmt.Errorf("create scratchpad tmp dir: %w", err)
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
// variables stripped and MEMCODE_SCRATCHPAD, TMPDIR, TMP, TEMP set into scratchpad.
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
		if !ok || k == "MEMCODE_SCRATCHPAD" || k == "TMPDIR" || k == "TMP" || k == "TEMP" || isSecret(k) {
			continue
		}
		env = append(env, kv)
	}
	if scratchpad != "" {
		tmpDir := filepath.Join(scratchpad, "tmp")
		env = append(env,
			"MEMCODE_SCRATCHPAD="+scratchpad,
			"TMPDIR="+tmpDir,
			"TMP="+tmpDir,
			"TEMP="+tmpDir,
		)
	}
	return env
}

func isWithinDir(path, dir string) bool {
	if path == "" || dir == "" {
		return false
	}
	cleanPath := filepath.Clean(path)
	cleanDir := filepath.Clean(dir)
	if cleanPath == cleanDir {
		return true
	}
	rel, err := filepath.Rel(cleanDir, cleanPath)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

func scratchpadRel(sp, abs string) string {
	if rel, err := filepath.Rel(filepath.Clean(sp), filepath.Clean(abs)); err == nil && rel != "." && !strings.HasPrefix(rel, "..") {
		return rel
	}
	return filepath.Base(abs)
}

func expandScratchpadEnv(sp, s string) string {
	if sp == "" || s == "" {
		return s
	}
	s = strings.ReplaceAll(s, "${MEMCODE_SCRATCHPAD}", sp)
	s = strings.ReplaceAll(s, "$MEMCODE_SCRATCHPAD", sp)
	return s
}

func shortenScratchpadCmd(sp, cmd string) string {
	if sp != "" {
		cmd = strings.ReplaceAll(cmd, sp+string(filepath.Separator), "")
		cmd = strings.ReplaceAll(cmd, sp, ".")
	}
	cmd = strings.ReplaceAll(cmd, "${MEMCODE_SCRATCHPAD}/", "")
	cmd = strings.ReplaceAll(cmd, "$MEMCODE_SCRATCHPAD/", "")
	if strings.Contains(cmd, "\n") {
		lines := stripHeredocBodies(strings.Split(strings.ReplaceAll(cmd, "\r\n", "\n"), "\n"))
		var all, kept []string
		for _, raw := range lines {
			line := strings.TrimSpace(raw)
			if line == "" {
				continue
			}
			all = append(all, line)
			if isScratchpadBoilerplate(line) {
				continue
			}
			kept = append(kept, line)
		}
		if len(kept) == 0 {
			kept = all
		}
		cmd = strings.Join(kept, " ; ")
	} else {
		cmd = strings.TrimSpace(cmd)
	}
	return clip(cmd, 80)
}

func isScratchpadBoilerplate(line string) bool {
	for _, prefix := range []string{"export TMPDIR=", "export TMP=", "export TEMP=", "TMPDIR=", "TMP=", "TEMP="} {
		if strings.HasPrefix(line, prefix) {
			return true
		}
	}
	if strings.HasPrefix(line, "mkdir ") && (strings.Contains(line, "$TMPDIR") || strings.Contains(line, "${TMPDIR}") ||
		strings.Contains(line, "$MEMCODE_SCRATCHPAD") || strings.Contains(line, "${MEMCODE_SCRATCHPAD}")) {
		return true
	}
	return false
}

func commandTargetsScratchpad(sp, dir, command string) bool {
	if isWithinDir(dir, sp) {
		return true
	}
	if sp == "" {
		return false
	}
	if strings.Contains(command, "$MEMCODE_SCRATCHPAD") || strings.Contains(command, "${MEMCODE_SCRATCHPAD}") ||
		strings.Contains(command, "$TMPDIR") || strings.Contains(command, "${TMPDIR}") ||
		strings.Contains(command, "$TMP") || strings.Contains(command, "${TMP}") ||
		strings.Contains(command, "$TEMP") || strings.Contains(command, "${TEMP}") ||
		strings.Contains(command, sp) {
		return true
	}
	for _, tok := range strings.Fields(command) {
		tok = strings.Trim(tok, `"'()[]{};,&|`)
		if tok == "" {
			continue
		}
		if _, rhs, ok := strings.Cut(tok, "="); ok {
			tok = strings.Trim(rhs, `"'`)
		}
		expanded := expandScratchpadEnv(sp, tok)
		if filepath.IsAbs(expanded) && isWithinDir(expanded, sp) {
			return true
		}
	}
	return false
}

func diffSummary(diff string) string {
	var added, deleted int
	for _, line := range strings.Split(diff, "\n") {
		if strings.HasPrefix(line, "+++") || strings.HasPrefix(line, "---") {
			continue
		}
		if strings.HasPrefix(line, "+") {
			added++
		} else if strings.HasPrefix(line, "-") {
			deleted++
		}
	}
	if added == 0 && deleted == 0 {
		return "edited"
	}
	return fmt.Sprintf("+%d/-%d", added, deleted)
}

// AnnounceResearch prints the /research turn header to scrollback.
func (s *Session) AnnounceResearch() {
	s.toolLine(true, "Research", "", "entering research mode", false)
}
