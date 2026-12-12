package runtime

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/memcode-ai/memcode/internal/agent/plan"
	"github.com/memcode-ai/memcode/internal/agent/tools"
	"github.com/memcode-ai/memcode/internal/atomicfile"
	detachedjobs "github.com/memcode-ai/memcode/internal/jobs"
	"github.com/memcode-ai/memcode/internal/statedir"
	"github.com/memcode-ai/memcode/internal/todos"
	"github.com/memcode-ai/memcode/internal/wire"
)

// Transcript persistence — the byte-for-byte provider message history, saved at
// every turn boundary so a session can be RE-ENTERED (`memcode run --continue`,
// `/resume`), not just recalled. It complements the episodic log: events.jsonl
// is what happened (memory); messages.json is the live conversation state
// (resumption). Snapshot, not append — compaction rewrites history, so the
// newest snapshot is always the whole truth. Thinking blocks round-trip
// verbatim through wire.Block, which is what the API requires on resume.

const transcriptFile = "messages.json"

type transcript struct {
	SessionID     string              `json:"session_id"`
	SavedAt       time.Time           `json:"saved_at"`
	Messages      []wire.Message      `json:"messages"`
	Version       int                 `json:"version,omitempty"`
	Apply         *plan.ApplySnapshot `json:"apply,omitempty"`
	Execution     *executionSnapshot  `json:"execution,omitempty"`
	ApplyOutcome  string              `json:"apply_outcome,omitempty"`
	Suspension    *suspendedMarker    `json:"suspension,omitempty"`
	PendingSteers []string            `json:"pending_steers,omitempty"`
	PendingQueue  []string            `json:"pending_queue,omitempty"`
}

const transcriptVersion = 1

type operationStatus string

const (
	opNotStarted operationStatus = "not_started"
	opUncertain  operationStatus = "uncertain"
	opComplete   operationStatus = "complete"
)

type detachedJobRef struct {
	ID     string `json:"id"`
	Status string `json:"status"`
}

type executionSnapshot struct {
	Objective               string                 `json:"objective,omitempty"`
	Todos                   todos.List             `json:"todos,omitempty"`
	Binding                 *wire.ExecutionBinding `json:"binding,omitempty"`
	Root                    string                 `json:"root"`
	Head                    string                 `json:"head,omitempty"`
	VerificationOutstanding bool                   `json:"verification_outstanding,omitempty"`
	Phase                   string                 `json:"phase,omitempty"`
	CleanWorktree           bool                   `json:"clean_worktree,omitempty"`
	Branch                  string                 `json:"branch,omitempty"`
	WorktreeStatus          string                 `json:"worktree_status,omitempty"`
	RelevantPaths           []string               `json:"relevant_paths,omitempty"`
	PathHashes              map[string]string      `json:"path_hashes,omitempty"`
	Operations              []operationReference   `json:"operations,omitempty"`
	PartialResults          []wire.Block           `json:"partial_results,omitempty"`
	RunningJobs             []string               `json:"running_jobs,omitempty"`
	DetachedJobs            []detachedJobRef       `json:"detached_jobs,omitempty"`
	Artifacts               []string               `json:"artifacts,omitempty"`
	CompactionSummary       string                 `json:"compaction_summary,omitempty"`
}

type applyBatchCheckpoint struct {
	messages       []wire.Message
	ops            []operationReference
	partialResults []wire.Block
}

type recoveryReconciliation struct {
	HardBlocker              string
	UncertainOps             []operationReference
	NotStartedOps            []operationReference
	StoppedLocalJobs         []string
	MissingDetachedJobs      []string
	DetachedJobNotes         []string
	BranchChanged            string
	HeadChanged              string
	AlteredRelevantPaths     []string
	UnrelatedWorktreeChanges []string
}

func (r recoveryReconciliation) NeedsAttention() bool {
	return len(r.UncertainOps) > 0 ||
		len(r.StoppedLocalJobs) > 0 ||
		len(r.MissingDetachedJobs) > 0 ||
		r.BranchChanged != "" ||
		r.HeadChanged != "" ||
		len(r.AlteredRelevantPaths) > 0 ||
		len(r.UnrelatedWorktreeChanges) > 0
}

func (r recoveryReconciliation) Summary() string {
	if r.HardBlocker != "" {
		return r.HardBlocker
	}
	var parts []string
	for _, op := range r.UncertainOps {
		parts = append(parts, fmt.Sprintf("outcome of %s (%s) is uncertain; inspect actual state before retrying", op.Tool, op.ID))
	}
	if len(r.StoppedLocalJobs) > 0 {
		parts = append(parts, fmt.Sprintf("background shell job(s) from the previous process stopped (%s) and need reconciliation", strings.Join(r.StoppedLocalJobs, ", ")))
	}
	if len(r.MissingDetachedJobs) > 0 {
		parts = append(parts, fmt.Sprintf("detached job(s) stopped or missing (%s); do not respawn or infer success without checking output", strings.Join(r.MissingDetachedJobs, ", ")))
	}
	if r.BranchChanged != "" {
		parts = append(parts, r.BranchChanged)
	}
	if r.HeadChanged != "" {
		parts = append(parts, r.HeadChanged)
	}
	if len(r.AlteredRelevantPaths) > 0 {
		parts = append(parts, "previously edited path(s) changed since checkpoint: "+strings.Join(r.AlteredRelevantPaths, ", "))
	}
	if len(r.UnrelatedWorktreeChanges) > 0 {
		parts = append(parts, "unrelated uncommitted file(s) present (do not reset or overwrite): "+strings.Join(r.UnrelatedWorktreeChanges, ", "))
	}
	return strings.Join(parts, "; ")
}

func (r recoveryReconciliation) PromptNote(sessionID string, rev int, list todos.List) string {
	var b strings.Builder
	fmt.Fprintf(&b, "[RECOVERY RECONCILIATION — session %s · approved plan rev %d]\n", sessionID, rev)
	if len(list) > 0 {
		fmt.Fprintf(&b, "Checklist status: %s\n", list.Summary())
	}
	for _, op := range r.UncertainOps {
		target := ""
		if len(op.Paths) > 0 {
			target = " [" + strings.Join(op.Paths, ", ") + "]"
		}
		fmt.Fprintf(&b, "- UNCERTAIN OPERATION: %s (%s)%s — dispatched before interruption with no recorded result. Inspect actual repository/system state first; NEVER blindly repeat an external or irreversible side effect.\n", op.Tool, op.ID, target)
	}
	for _, op := range r.NotStartedOps {
		fmt.Fprintf(&b, "- NOT STARTED: %s (%s) — never dispatched before the previous process exited.\n", op.Tool, op.ID)
	}
	if len(r.StoppedLocalJobs) > 0 {
		fmt.Fprintf(&b, "- STOPPED IN-PROCESS JOBS: %s terminated with the previous process and were NOT respawned.\n", strings.Join(r.StoppedLocalJobs, ", "))
	}
	for _, note := range r.DetachedJobNotes {
		fmt.Fprintf(&b, "- DETACHED JOB: %s (do not respawn missing/stopped jobs or assume success).\n", note)
	}
	if r.BranchChanged != "" {
		fmt.Fprintf(&b, "- REPOSITORY DRIFT: %s.\n", r.BranchChanged)
	}
	if r.HeadChanged != "" {
		fmt.Fprintf(&b, "- REPOSITORY DRIFT: %s.\n", r.HeadChanged)
	}
	if len(r.AlteredRelevantPaths) > 0 {
		fmt.Fprintf(&b, "- ALTERED RELEVANT FILES: %s changed since the last checkpoint — inspect before editing.\n", strings.Join(r.AlteredRelevantPaths, ", "))
	}
	if len(r.UnrelatedWorktreeChanges) > 0 {
		fmt.Fprintf(&b, "- UNRELATED WORKTREE CHANGES: %s — preserve untouched; do NOT reset, revert, or overwrite unrelated work.\n", strings.Join(r.UnrelatedWorktreeChanges, ", "))
	}
	return strings.TrimSpace(b.String())
}

// reconcileExecution compares the saved execution baseline against actual
// repository, operation, and job state. HardBlocker is non-empty when the
// baseline cannot be trusted at all (wrong root, missing git repo, unentered
// phase); otherwise NeedsAttention() reports drift or uncertain effects that
// automatic unattended wakeups must pause on and interactive continuation must
// reconcile explicitly.
func (s *Session) reconcileExecution(ctx context.Context, x *executionSnapshot) recoveryReconciliation {
	var rec recoveryReconciliation
	if x == nil {
		rec.HardBlocker = "execution state was not recorded"
		return rec
	}
	if x.Root != s.root {
		rec.HardBlocker = "repository baseline is unavailable or changed"
		return rec
	}
	if x.Phase != "applying" && x.Phase != "suspended" {
		rec.HardBlocker = "the saved approval had not entered execution"
		return rec
	}
	curHead := gitHead(ctx, s.root)
	if x.Head == "" || curHead == "" {
		rec.HardBlocker = "repository baseline is unavailable or changed"
		return rec
	}
	for _, op := range x.Operations {
		if op.ResultRecorded {
			continue
		}
		if op.Status == opNotStarted {
			rec.NotStartedOps = append(rec.NotStartedOps, op)
			continue
		}
		rec.UncertainOps = append(rec.UncertainOps, op)
	}
	if len(x.RunningJobs) > 0 {
		rec.StoppedLocalJobs = append([]string(nil), x.RunningJobs...)
	}
	for _, dj := range x.DetachedJobs {
		job, err := detachedjobs.Get(s.root, dj.ID)
		if err != nil {
			rec.MissingDetachedJobs = append(rec.MissingDetachedJobs, dj.ID)
			rec.DetachedJobNotes = append(rec.DetachedJobNotes, fmt.Sprintf("%s: metadata missing (%v)", dj.ID, err))
			continue
		}
		rec.DetachedJobNotes = append(rec.DetachedJobNotes, fmt.Sprintf("%s: status=%s", dj.ID, job.Status))
		if dj.Status == detachedjobs.StatusRunning && job.Status == detachedjobs.StatusStopped {
			rec.MissingDetachedJobs = append(rec.MissingDetachedJobs, dj.ID)
		}
	}
	curBranch, curClean, curStatus := recoveryWorktreeState(ctx, s.root)
	if x.Branch == "" || curBranch == "" {
		rec.HardBlocker = "worktree or branch needs reconciliation"
		return rec
	}
	if curBranch != x.Branch {
		rec.BranchChanged = fmt.Sprintf("branch changed from %s to %s", x.Branch, curBranch)
	}
	if curHead != x.Head {
		rec.HeadChanged = fmt.Sprintf("HEAD changed from %s to %s", shortRef(x.Head), shortRef(curHead))
	}
	for _, rel := range x.RelevantPaths {
		if want, ok := x.PathHashes[rel]; ok {
			if got := hashRepoPath(s.root, rel); got != want {
				rec.AlteredRelevantPaths = append(rec.AlteredRelevantPaths, rel)
			}
		}
	}
	sort.Strings(rec.AlteredRelevantPaths)
	savedLines := porcelainPaths(x.WorktreeStatus)
	relevantSet := make(map[string]bool, len(x.RelevantPaths))
	for _, p := range x.RelevantPaths {
		relevantSet[p] = true
	}
	if x.WorktreeStatus == "" && x.CleanWorktree && !curClean {
		for p := range porcelainPaths(curStatus) {
			if !relevantSet[p] {
				rec.UnrelatedWorktreeChanges = append(rec.UnrelatedWorktreeChanges, p)
			}
		}
	} else {
		for p, line := range porcelainPaths(curStatus) {
			if prev, ok := savedLines[p]; (!ok || prev != line) && !relevantSet[p] {
				rec.UnrelatedWorktreeChanges = append(rec.UnrelatedWorktreeChanges, p)
			}
		}
	}
	sort.Strings(rec.UnrelatedWorktreeChanges)
	return rec
}

func (s *Session) recoveryBlocker(ctx context.Context, x *executionSnapshot) string {
	rec := s.reconcileExecution(ctx, x)
	if rec.HardBlocker != "" {
		return rec.HardBlocker
	}
	return rec.Summary()
}

func shortRef(sha string) string {
	if len(sha) > 12 {
		return sha[:12]
	}
	return sha
}

func porcelainPaths(porcelain string) map[string]string {
	out := make(map[string]string)
	for _, raw := range strings.Split(porcelain, "\n") {
		if len(raw) < 4 {
			continue
		}
		p := strings.TrimSpace(raw[3:])
		if idx := strings.Index(p, " -> "); idx >= 0 {
			p = strings.TrimSpace(p[idx+4:])
		}
		p = strings.Trim(p, `"`)
		if p != "" {
			out[filepath.ToSlash(filepath.Clean(p))] = raw
		}
	}
	return out
}

func recoveryWorktree(ctx context.Context, root string) (string, bool) {
	branch, clean, _ := recoveryWorktreeState(ctx, root)
	return branch, clean
}

func recoveryWorktreeState(ctx context.Context, root string) (string, bool, string) {
	git := func(args ...string) ([]byte, error) {
		cmd := exec.CommandContext(ctx, "git", args...)
		cmd.Dir = root
		return cmd.Output()
	}
	branch, err := git("rev-parse", "--abbrev-ref", "HEAD")
	if err != nil {
		return "", false, ""
	}
	status, err := git("status", "--porcelain", "--untracked-files=all")
	if err != nil {
		return strings.TrimSpace(string(branch)), false, ""
	}
	porcelain := strings.TrimRight(string(status), "\n")
	return strings.TrimSpace(string(branch)), len(status) == 0, porcelain
}

func hashRepoPath(root, rel string) string {
	full := filepath.Join(root, filepath.FromSlash(rel))
	b, err := os.ReadFile(full)
	if err != nil {
		if os.IsNotExist(err) {
			return "missing"
		}
		return "unreadable"
	}
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

func normalizeRepoRel(root, p string) string {
	p = strings.TrimSpace(p)
	if p == "" {
		return ""
	}
	abs := p
	if !filepath.IsAbs(abs) {
		abs = filepath.Join(root, abs)
	}
	abs = filepath.Clean(abs)
	if rel, err := filepath.Rel(filepath.Clean(root), abs); err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return filepath.ToSlash(rel)
	}
	return filepath.ToSlash(abs)
}

func toolTargetPaths(root string, u wire.Block) []string {
	var raw []string
	switch u.Name {
	case tools.EditFile:
		var in tools.EditFileInput
		if json.Unmarshal(u.Input, &in) == nil && in.Path != "" {
			raw = append(raw, in.Path)
		}
	case tools.ApplyPatch:
		var in tools.ApplyPatchInput
		if json.Unmarshal(u.Input, &in) == nil {
			for _, e := range in.Edits {
				if e.Path != "" {
					raw = append(raw, e.Path)
				}
			}
		}
	}
	seen := make(map[string]bool, len(raw))
	var out []string
	for _, p := range raw {
		rel := normalizeRepoRel(root, p)
		if rel != "" && !seen[rel] {
			seen[rel] = true
			out = append(out, rel)
		}
	}
	sort.Strings(out)
	return out
}

type operationReference struct {
	ID             string          `json:"id"`
	Tool           string          `json:"tool"`
	SideEffecting  bool            `json:"side_effecting,omitempty"`
	Status         operationStatus `json:"status,omitempty"`
	ResultRecorded bool            `json:"result_recorded"`
	ResultError    bool            `json:"result_error,omitempty"`
	Paths          []string        `json:"paths,omitempty"`
	DetachedJobID  string          `json:"detached_job_id,omitempty"`
}

func operationReferences(root string, messages []wire.Message, overlay []operationReference) []operationReference {
	var refs []operationReference
	pending := make(map[string]int)
	for _, message := range messages {
		for _, b := range message.Blocks {
			switch b.Type {
			case "tool_use":
				pending[b.ID] = len(refs)
				refs = append(refs, operationReference{
					ID:            b.ID,
					Tool:          b.Name,
					SideEffecting: !isParallelSafe(b.Name),
					Status:        opUncertain,
					Paths:         toolTargetPaths(root, b),
				})
			case "tool_result":
				if i, ok := pending[b.ToolUseID]; ok {
					refs[i].Status = opComplete
					refs[i].ResultRecorded = true
					refs[i].ResultError = b.IsError
					delete(pending, b.ToolUseID)
				}
			}
		}
	}
	if len(overlay) > 0 {
		byID := make(map[string]operationReference, len(overlay))
		for _, ov := range overlay {
			byID[ov.ID] = ov
		}
		for i := range refs {
			if ov, ok := byID[refs[i].ID]; ok {
				refs[i] = ov
			}
		}
	}
	return refs
}

// reconcileUnmatchedToolUses ensures a restored message slice never has
// dangling tool_use blocks when an interruption occurred mid-batch. Confirmed
// partial results are restored verbatim; not-started and uncertain calls get
// explicit synthetic error results so nothing is silently re-executed.
func reconcileUnmatchedToolUses(messages []wire.Message, x *executionSnapshot) []wire.Message {
	if len(messages) == 0 {
		return messages
	}
	last := messages[len(messages)-1]
	if last.Role != "assistant" {
		return messages
	}
	var uses []wire.Block
	for _, b := range last.Blocks {
		if b.Type == "tool_use" {
			uses = append(uses, b)
		}
	}
	if len(uses) == 0 {
		return messages
	}
	partialByID := make(map[string]wire.Block)
	opByID := make(map[string]operationReference)
	if x != nil {
		for _, pr := range x.PartialResults {
			if pr.Type == "tool_result" && pr.ToolUseID != "" {
				partialByID[pr.ToolUseID] = pr
			}
		}
		for _, op := range x.Operations {
			opByID[op.ID] = op
		}
	}
	results := make([]wire.Block, 0, len(uses))
	for _, u := range uses {
		if pr, ok := partialByID[u.ID]; ok {
			results = append(results, pr)
			continue
		}
		op, hasOp := opByID[u.ID]
		if hasOp && op.Status == opNotStarted {
			msg := fmt.Sprintf("NOT STARTED: previous session exited before dispatching %s (%s).", u.Name, u.ID)
			results = append(results, wire.Block{
				Type:          "tool_result",
				ToolUseID:     u.ID,
				IsError:       true,
				Content:       msg,
				ContentBlocks: []wire.Block{wire.TextBlock(msg)},
			})
			continue
		}
		msg := fmt.Sprintf("OUTCOME UNCERTAIN: previous session exited after dispatching %s (%s) before recording its result. Inspect actual state before retrying; do NOT blindly repeat side-effecting or irreversible operations.", u.Name, u.ID)
		results = append(results, wire.Block{
			Type:          "tool_result",
			ToolUseID:     u.ID,
			IsError:       true,
			Content:       msg,
			ContentBlocks: []wire.Block{wire.TextBlock(msg)},
		})
	}
	out := append([]wire.Message(nil), messages...)
	return append(out, wire.Message{Role: "user", Blocks: results})
}

func (s *Session) recordRelevantPaths(paths ...string) {
	if len(paths) == 0 {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	seen := make(map[string]bool, len(s.relevantPaths)+len(paths))
	for _, p := range s.relevantPaths {
		seen[p] = true
	}
	for _, p := range paths {
		rel := normalizeRepoRel(s.root, p)
		if rel != "" && !seen[rel] {
			seen[rel] = true
			s.relevantPaths = append(s.relevantPaths, rel)
		}
	}
	sort.Strings(s.relevantPaths)
}

func (s *Session) noteDetachedJob(id string) {
	id = strings.TrimSpace(id)
	if id == "" {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, existing := range s.detachedJobIDs {
		if existing == id {
			return
		}
	}
	s.detachedJobIDs = append(s.detachedJobIDs, id)
}

func (s *Session) beginApplyBatch(messages []wire.Message, uses []wire.Block) error {
	if !s.conversational || !s.planCtl.IsApplying() {
		return nil
	}
	ops := make([]operationReference, len(uses))
	anySideEffect := false
	for i, u := range uses {
		se := !isParallelSafe(u.Name)
		if se {
			anySideEffect = true
		}
		ops[i] = operationReference{
			ID:            u.ID,
			Tool:          u.Name,
			SideEffecting: se,
			Status:        opNotStarted,
			Paths:         toolTargetPaths(s.root, u),
		}
	}
	msgCopy := append([]wire.Message(nil), messages...)
	s.batchCkptMu.Lock()
	s.batchCkpt = &applyBatchCheckpoint{messages: msgCopy, ops: ops}
	s.batchCkptMu.Unlock()
	if !anySideEffect {
		return nil
	}
	if err := s.persistTranscript(&ChatState{messages: msgCopy}); err != nil {
		s.clearApplyBatch()
		return err
	}
	return nil
}

func (s *Session) beforeSideEffectingTool(u wire.Block) error {
	if !s.conversational || !s.planCtl.IsApplying() {
		return nil
	}
	paths := toolTargetPaths(s.root, u)
	s.recordRelevantPaths(paths...)
	s.batchCkptMu.Lock()
	if s.batchCkpt == nil {
		s.batchCkptMu.Unlock()
		return nil
	}
	prevStatus := opNotStarted
	idx := -1
	for i := range s.batchCkpt.ops {
		if s.batchCkpt.ops[i].ID == u.ID {
			idx = i
			prevStatus = s.batchCkpt.ops[i].Status
			s.batchCkpt.ops[i].Status = opUncertain
			break
		}
	}
	msgs := append([]wire.Message(nil), s.batchCkpt.messages...)
	s.batchCkptMu.Unlock()
	if err := s.persistTranscript(&ChatState{messages: msgs}); err != nil {
		if idx >= 0 {
			s.batchCkptMu.Lock()
			if s.batchCkpt != nil && idx < len(s.batchCkpt.ops) {
				s.batchCkpt.ops[idx].Status = prevStatus
			}
			s.batchCkptMu.Unlock()
		}
		return err
	}
	return nil
}

func (s *Session) afterToolResult(u wire.Block, rb wire.Block, persist bool) error {
	paths := toolTargetPaths(s.root, u)
	if !rb.IsError {
		s.recordRelevantPaths(paths...)
	}
	if !s.conversational || !s.planCtl.IsApplying() {
		return nil
	}
	s.batchCkptMu.Lock()
	if s.batchCkpt == nil {
		s.batchCkptMu.Unlock()
		return nil
	}
	for i := range s.batchCkpt.ops {
		if s.batchCkpt.ops[i].ID == u.ID {
			s.batchCkpt.ops[i].Status = opComplete
			s.batchCkpt.ops[i].ResultRecorded = true
			s.batchCkpt.ops[i].ResultError = rb.IsError
			break
		}
	}
	s.batchCkpt.partialResults = append(s.batchCkpt.partialResults, rb)
	msgs := append([]wire.Message(nil), s.batchCkpt.messages...)
	s.batchCkptMu.Unlock()
	if !persist {
		return nil
	}
	return s.persistTranscript(&ChatState{messages: msgs})
}

func (s *Session) clearApplyBatch() {
	s.batchCkptMu.Lock()
	s.batchCkpt = nil
	s.batchCkptMu.Unlock()
}

func (s *Session) snapshotExecution(messages []wire.Message) *executionSnapshot {
	s.batchCkptMu.Lock()
	var overlay []operationReference
	var partial []wire.Block
	if s.batchCkpt != nil {
		overlay = append([]operationReference(nil), s.batchCkpt.ops...)
		partial = append([]wire.Block(nil), s.batchCkpt.partialResults...)
	}
	s.batchCkptMu.Unlock()

	x := &executionSnapshot{
		Objective:      s.lastUserText,
		Root:           s.root,
		Head:           s.headSHA,
		Operations:     operationReferences(s.root, messages, overlay),
		PartialResults: partial,
	}
	x.Branch, x.CleanWorktree, x.WorktreeStatus = recoveryWorktreeState(context.Background(), s.root)
	s.todosMu.Lock()
	x.Todos = append(todos.List(nil), s.todos...)
	s.todosMu.Unlock()

	pathSet := make(map[string]bool)
	for _, op := range x.Operations {
		if op.ResultRecorded || op.Status == opUncertain {
			for _, p := range op.Paths {
				pathSet[p] = true
			}
		}
	}
	s.mu.Lock()
	x.VerificationOutstanding = s.metrics.didEdit && s.metrics.lastVerifyOKSeq <= s.metrics.lastEditSeq
	for _, p := range s.relevantPaths {
		pathSet[p] = true
	}
	jobIDs := append([]string(nil), s.detachedJobIDs...)
	for _, art := range s.spilledArtifacts {
		if art.Path != "" {
			x.Artifacts = append(x.Artifacts, art.Path)
		}
	}
	x.CompactionSummary = s.lastCompactSummary
	s.mu.Unlock()

	if len(pathSet) > 0 {
		x.RelevantPaths = make([]string, 0, len(pathSet))
		x.PathHashes = make(map[string]string, len(pathSet))
		for p := range pathSet {
			x.RelevantPaths = append(x.RelevantPaths, p)
			x.PathHashes[p] = hashRepoPath(s.root, p)
		}
		sort.Strings(x.RelevantPaths)
	}
	for _, id := range jobIDs {
		status := "missing"
		if job, err := detachedjobs.Get(s.root, id); err == nil {
			status = string(job.Status)
		}
		x.DetachedJobs = append(x.DetachedJobs, detachedJobRef{ID: id, Status: status})
	}
	if s.bgJobs != nil {
		for _, job := range s.bgJobs.List() {
			x.RunningJobs = append(x.RunningJobs, fmt.Sprint(job.ID))
		}
	}
	if b, ok := s.ExecutionBinding(); ok {
		x.Binding = &b
	}
	return x
}

func transcriptPath(root, id string) string {
	return filepath.Join(statedir.For(root), "sessions", id, transcriptFile)
}

// persistTranscript snapshots the chat history for resume (atomic tmp+rename).
// Ordinary chat can treat a failed checkpoint as best-effort. Apply dispatch
// must check the error before running tools.
func (s *Session) collectPendingInputs() (pendingSteers, pendingQueue []string) {
	s.mu.Lock()
	if len(s.recoveredSteers) > 0 {
		pendingSteers = append(pendingSteers, s.recoveredSteers...)
	}
	if len(s.preStagedSteers) > 0 {
		pendingSteers = append(pendingSteers, s.preStagedSteers...)
	}
	s.mu.Unlock()
	if s.pendingSteerSnap != nil {
		pendingSteers = append(pendingSteers, s.pendingSteerSnap()...)
	}
	if s.queueSnapshot != nil {
		pendingQueue = append(pendingQueue, s.queueSnapshot()...)
	}
	return pendingSteers, pendingQueue
}

func (s *Session) persistTranscript(st *ChatState) error {
	s.transcriptMu.Lock()
	defer s.transcriptMu.Unlock()
	return s.persistTranscriptLocked(st)
}

func (s *Session) persistTranscriptLocked(st *ChatState) error {
	if s.sessionID == "" || st == nil || len(st.messages) == 0 {
		return fmt.Errorf("no session history to checkpoint")
	}
	p := transcriptPath(s.root, s.sessionID)
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		return err
	}
	sus := st.snapshotSuspension
	if sus == nil && st.applyOutcome != "cancelled" && st.applyOutcome != "complete" {
		s.mu.Lock()
		sus = s.activeWakeupSuspension
		s.mu.Unlock()
	}
	pendingSteers, pendingQueue := s.collectPendingInputs()
	t := transcript{
		SessionID:     s.sessionID,
		SavedAt:       time.Now().UTC(),
		Messages:      st.messages,
		Version:       transcriptVersion,
		Suspension:    sus,
		Apply:         s.planCtl.SnapshotApply(),
		PendingSteers: pendingSteers,
		PendingQueue:  pendingQueue,
	}
	if t.Apply == nil && st.terminalApply != nil {
		t.Apply = st.terminalApply
	}
	if t.Apply != nil && st.applyOutcome != "" {
		t.ApplyOutcome = st.applyOutcome
	}
	if t.Apply != nil {
		t.Execution = st.recoveredExecution
		if t.ApplyOutcome != "" && st.terminalExecution != nil {
			t.Execution = st.terminalExecution
		}
		if t.Execution == nil && !st.recoveredApply {
			t.Execution = s.snapshotExecution(st.messages)
			t.Execution.Phase = st.checkpointPhase
			if t.Execution.Phase == "" {
				t.Execution.Phase = "applying"
			}
			if t.Suspension != nil {
				t.Execution.Phase = "suspended"
			}
		}
	}
	b, err := json.Marshal(t)
	if err != nil {
		return err
	}
	if err := atomicfile.WriteFile(p, b, 0o600); err != nil {
		s.printf("⚠ couldn't save transcript (%v) — checkpoint not updated\n", err)
		return err
	}
	return nil
}

// ValidateResume checks an exact session before a caller replaces its current chat.
func ValidateResume(root, id string) error {
	_, err := loadTranscriptSnapshot(root, id)
	return err
}

// CanResume checks whether session s can switch to resuming id without tearing
// down the live chat first.
func (s *Session) CanResume(id string) error {
	if s.pinnedID != "" && id != s.pinnedID {
		return fmt.Errorf("cannot resume %s into pinned session %s", id, s.pinnedID)
	}
	return ValidateResume(s.root, id)
}

// ConsumeRecoveryBanner returns and clears any concise recovery summary staged
// by StartChat so TUI/CLI front-ends can display it once.
func (s *Session) ConsumeRecoveryBanner() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := s.recoveryBanner
	s.recoveryBanner = ""
	return out
}

// PersistPendingInputs updates the on-disk session snapshot with newly buffered
// steering or queued inputs when a resumable transcript already exists (or from
// idle st when no turn is currently mutating it).
func (s *Session) PersistPendingInputs(st *ChatState) {
	if s == nil || s.sessionID == "" {
		return
	}
	if s.bgCtx != nil && s.bgCtx.Err() != nil {
		return
	}
	s.transcriptMu.Lock()
	defer s.transcriptMu.Unlock()
	if t, err := loadTranscriptSnapshot(s.root, s.sessionID); err == nil && len(t.Messages) > 0 {
		t.SavedAt = time.Now().UTC()
		t.PendingSteers, t.PendingQueue = s.collectPendingInputs()
		if b, err := json.Marshal(t); err == nil {
			_ = atomicfile.WriteFile(transcriptPath(s.root, s.sessionID), b, 0o600)
		}
		return
	}
	if st != nil && !s.turnRunning.Load() && len(st.messages) > 0 {
		_ = s.persistTranscriptLocked(st)
	}
}

// loadTranscript reads a saved history back.
func loadTranscript(root, id string) ([]wire.Message, error) {
	t, err := loadTranscriptSnapshot(root, id)
	return t.Messages, err
}

func loadTranscriptSnapshot(root, id string) (transcript, error) {
	b, err := os.ReadFile(transcriptPath(root, id))
	if err != nil {
		return transcript{}, err
	}
	var t transcript
	if err := json.Unmarshal(b, &t); err != nil {
		return transcript{}, fmt.Errorf("corrupt transcript for %s: %w", id, err)
	}
	if len(t.Messages) == 0 {
		return transcript{}, fmt.Errorf("session %s has an empty transcript", id)
	}
	if t.Version != 0 && (t.Version != transcriptVersion || t.SessionID != id) {
		return transcript{}, fmt.Errorf("invalid snapshot version or session identity for %s", id)
	}
	if t.Version == 0 {
		t.Apply, t.Execution, t.Suspension = nil, nil, nil // legacy messages cannot confer approval
		t.ApplyOutcome = ""
		t.PendingSteers, t.PendingQueue = nil, nil
		return t, nil
	}
	if t.Apply != nil && (strings.TrimSpace(t.Apply.Contract) == "" || t.Apply.Revision < 0) {
		return transcript{}, fmt.Errorf("invalid approved revision for %s", id)
	}
	if t.Apply == nil && (t.Execution != nil || t.ApplyOutcome != "") {
		return transcript{}, fmt.Errorf("execution state without approval for %s", id)
	}
	switch t.ApplyOutcome {
	case "", "complete", "failed", "blocked", "cancelled":
	default:
		return transcript{}, fmt.Errorf("invalid apply outcome for %s", id)
	}
	return t, nil
}

// ResolveSession maps a user reference to a resumable session id: ""/"latest"
// → the most recently saved transcript; otherwise an exact id or unique prefix
// ("sess_" optional). Only sessions WITH a saved transcript qualify — older
// sessions predating transcript persistence are recall-only.
func ResolveSession(root, ref string) (string, error) {
	entries, err := os.ReadDir(filepath.Join(statedir.For(root), "sessions"))
	if err != nil {
		return "", fmt.Errorf("no saved sessions for this project yet")
	}
	type cand struct {
		id  string
		mod time.Time
	}
	var cands []cand
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		fi, err := os.Stat(transcriptPath(root, e.Name()))
		if err != nil {
			continue
		}
		cands = append(cands, cand{e.Name(), fi.ModTime()})
	}
	if len(cands) == 0 {
		return "", fmt.Errorf("no resumable sessions yet — transcripts are saved from now on, so the next session will be")
	}
	sort.Slice(cands, func(i, j int) bool { return cands[i].mod.After(cands[j].mod) })
	ref = strings.TrimSpace(ref)
	if ref == "" || ref == "latest" {
		return cands[0].id, ValidateResume(root, cands[0].id)
	}
	var matches []string
	for _, c := range cands {
		if c.id == ref {
			return c.id, ValidateResume(root, c.id)
		}
		if strings.HasPrefix(c.id, ref) || strings.HasPrefix(c.id, "sess_"+ref) {
			matches = append(matches, c.id)
		}
	}
	switch len(matches) {
	case 1:
		return matches[0], ValidateResume(root, matches[0])
	case 0:
		return "", fmt.Errorf("no resumable session matches %q", ref)
	default:
		return "", fmt.Errorf("%q is ambiguous: %s", ref, strings.Join(matches, ", "))
	}
}

// ResumableSessions lists resumable session ids, newest first (for pickers).
func ResumableSessions(root string) []string {
	entries, err := os.ReadDir(filepath.Join(statedir.For(root), "sessions"))
	if err != nil {
		return nil
	}
	type cand struct {
		id  string
		mod time.Time
	}
	var cands []cand
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		if fi, err := os.Stat(transcriptPath(root, e.Name())); err == nil {
			cands = append(cands, cand{e.Name(), fi.ModTime()})
		}
	}
	sort.Slice(cands, func(i, j int) bool { return cands[i].mod.After(cands[j].mod) })
	ids := make([]string, len(cands))
	for i, c := range cands {
		ids[i] = c.id
	}
	return ids
}

// SetResume asks the NEXT StartChat to re-enter session id with its saved
// history instead of minting a fresh session. Set it from the cmd layer (or a
// slash command) before the front-end starts the chat; StartChat consumes it.
func (s *Session) SetResume(id string) { s.resumeID = id }

// ForkSession copies srcID's saved transcript (and its checkpoints) to a fresh
// session id and returns it — the original session is untouched. Fork-from-disk is
// safe because the transcript persists at every turn boundary and callers refuse to
// fork mid-turn, so disk equals the live history. The episodic log
// (events.jsonl/transcript.md) is DELIBERATELY not copied: session search, recall,
// and the focus reducer scan every session dir, and a duplicated history would
// double-count what happened — the original keeps the episodic truth, and the fork
// starts logging its own from here. Checkpoints ride along (best-effort) so /rewind
// still reaches pre-fork turns in the fork.
func ForkSession(root, srcID string) (string, error) {
	msgs, err := loadTranscript(root, srcID) // validates existence + non-empty
	if err != nil {
		return "", err
	}
	newID := newSessionID()
	p := transcriptPath(root, newID)
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		return "", err
	}
	b, err := json.Marshal(transcript{SessionID: newID, SavedAt: time.Now().UTC(), Messages: msgs})
	if err != nil {
		return "", err
	}
	if err := atomicfile.WriteFile(p, b, 0o600); err != nil {
		return "", err
	}
	src := filepath.Join(statedir.For(root), "checkpoints", srcID)
	if fi, err := os.Stat(src); err == nil && fi.IsDir() {
		_ = os.CopyFS(filepath.Join(statedir.For(root), "checkpoints", newID), os.DirFS(src))
	}
	return newID, nil
}
