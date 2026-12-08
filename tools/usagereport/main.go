// Command usagereport analyzes how a memcode session spent its inference: how
// many requests per user turn, how big they were, how much came from cache,
// what was re-read or re-run, what sub-agents cost and whether the parent
// re-read what they had already read, and how wall time split between model
// and tools.
//
//	go run ./tools/usagereport -root . [-session sess_x ...] [-json]
//	go run ./tools/usagereport -dir ~/.memcode/projects/<key>/sessions/sess_x
//
// Sources, per session directory: usage.jsonl (per-request records — exact,
// written since per-request telemetry landed), messages.json (the live
// transcript; compaction rewrites it, so it covers the latest segment only),
// and events.jsonl (timestamps). With -root it also reads state.db for the
// per-turn gather_summary events. Sessions without usage.jsonl get request
// sizes RECONSTRUCTED from the transcript (bytes/4 of each request's prefix
// plus a fixed doctrine+tools overhead) and every such figure is labelled so.
package main

import (
	"bufio"
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/memcode-ai/memcode/internal/agent/permissions"
	"github.com/memcode-ai/memcode/internal/llm"
	"github.com/memcode-ai/memcode/internal/statedir"
	"github.com/memcode-ai/memcode/internal/store"
	"github.com/memcode-ai/memcode/internal/wire"
)

// fixedOverheadTokens approximates the doctrine + tool schemas every main
// request carries (TestContextSizes measured ~5.2K stable doctrine + ~6.7K
// tool schemas + volatile on 2026-12-07). Used only for reconstruction.
const fixedOverheadTokens = 13000

// Report is one session's analysis.
type Report struct {
	Session      string         `json:"session"`
	Source       string         `json:"source"` // "usage.jsonl" (exact) | "reconstructed"
	UserTurns    int            `json:"user_turns"`
	Requests     int            `json:"requests"`
	MainRequests int            `json:"main_requests"`
	ReqPerTurn   float64        `json:"requests_per_turn"`
	AvgInput     int            `json:"avg_input_tokens"`
	PeakInput    int            `json:"peak_input_tokens"`
	CumInput     int            `json:"cumulative_input_tokens"`
	CacheRead    int            `json:"cache_read_tokens"`
	CacheWrite   int            `json:"cache_write_tokens"`
	Uncached     int            `json:"uncached_input_tokens"`
	Output       int            `json:"output_tokens"`
	Reasoning    int            `json:"reasoning_tokens"`
	Retries      int            `json:"retried_attempts"`
	ByPurpose    map[string]int `json:"requests_by_purpose,omitempty"`
	SideOverhead int            `json:"classifier_judge_input_tokens"` // classify + authorize + predict + reflect input
	// The shell authorization judge (purpose authorize; before it had its own
	// purpose, classify records whose mode is authorize).
	JudgeCalls     int            `json:"judge_calls"`
	JudgeTokens    int            `json:"judge_tokens"`
	JudgeLatencyMS int64          `json:"judge_latency_ms"`
	Prompts        int            `json:"prompts"`
	PromptCauses   map[string]int `json:"prompts_by_cause,omitempty"` // what made each prompted command need the user
	InferenceMS    int64          `json:"inference_ms,omitempty"`
	WallMS         int64          `json:"wall_ms,omitempty"`
	ToolCalls      map[string]int `json:"tool_calls,omitempty"`
	DupReads       int            `json:"duplicate_reads"` // re-reads of an unchanged file (transcript)
	DupReadTop     []string       `json:"duplicate_read_top,omitempty"`
	GatherRepeats  int            `json:"gather_summary_repeats"` // from state.db gather_summary
	TestReruns     int            `json:"test_reruns_without_edit"`
	RepeatedFails  int            `json:"repeated_identical_failures"`
	ExploreCalls   int            `json:"explore_calls"`
	ExploreInput   int            `json:"explore_input_tokens,omitempty"`
	ParentReReads  int            `json:"parent_rereads_after_explore"`
	// Composition is the saved transcript's bytes by kind: what a long session
	// is actually made of (tool output vs prose vs reasoning state).
	Composition map[string]int `json:"composition_bytes,omitempty"`
	Notes       []string       `json:"notes,omitempty"`
}

func main() {
	root := flag.String("root", "", "repo root: analyze its sessions (with state.db)")
	dir := flag.String("dir", "", "one session directory")
	asJSON := flag.Bool("json", false, "print JSON")
	limit := flag.Int("n", 10, "with -root and no -session: the N most recent sessions")
	var sessions multi
	flag.Var(&sessions, "session", "session id (repeatable)")
	flag.Parse()

	var dirs []string
	var evs []store.Event
	switch {
	case *dir != "":
		dirs = []string{*dir}
	case *root != "":
		base := filepath.Join(statedir.For(*root), "sessions")
		if len(sessions) > 0 {
			for _, s := range sessions {
				dirs = append(dirs, filepath.Join(base, s))
			}
		} else {
			dirs = recentDirs(base, *limit)
		}
		if st, err := store.Open(context.Background(), filepath.Join(statedir.For(*root), "state.db")); err == nil {
			evs, _ = st.ListEvents(context.Background(), store.EventFilter{Kinds: []string{"gather_summary"}})
			st.Close()
		}
	default:
		fmt.Fprintln(os.Stderr, "usagereport: pass -root or -dir")
		os.Exit(2)
	}
	var reps []Report
	for _, d := range dirs {
		r, err := Analyze(d, evs)
		if err != nil {
			fmt.Fprintf(os.Stderr, "usagereport: %s: %v\n", d, err)
			continue
		}
		reps = append(reps, r)
	}
	if *asJSON {
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		_ = enc.Encode(reps)
		return
	}
	for _, r := range reps {
		Render(os.Stdout, r)
	}
}

type multi []string

func (m *multi) String() string     { return strings.Join(*m, ",") }
func (m *multi) Set(v string) error { *m = append(*m, v); return nil }

func recentDirs(base string, n int) []string {
	ents, err := os.ReadDir(base)
	if err != nil {
		return nil
	}
	type d struct {
		path string
		mod  time.Time
	}
	var ds []d
	for _, e := range ents {
		if !e.IsDir() {
			continue
		}
		p := filepath.Join(base, e.Name())
		fi, err := os.Stat(filepath.Join(p, "messages.json"))
		if err != nil {
			continue
		}
		ds = append(ds, d{p, fi.ModTime()})
	}
	sort.Slice(ds, func(i, j int) bool { return ds[i].mod.After(ds[j].mod) })
	var out []string
	for i := 0; i < len(ds) && i < n; i++ {
		out = append(out, ds[i].path)
	}
	return out
}

// Analyze builds one session's report from its directory (and, optionally,
// the state.db gather_summary events, filtered to this session).
func Analyze(dir string, gather []store.Event) (Report, error) {
	r := Report{Session: filepath.Base(dir), ByPurpose: map[string]int{}, ToolCalls: map[string]int{}}
	msgs, terr := loadMessages(filepath.Join(dir, "messages.json"))
	recs, uerr := loadUsage(filepath.Join(dir, "usage.jsonl"))
	if terr != nil && uerr != nil {
		return r, fmt.Errorf("no messages.json or usage.jsonl")
	}
	analyzeTranscript(&r, msgs)
	r.Composition = composition(msgs)
	if len(recs) > 0 {
		r.Source = "usage.jsonl"
		analyzeUsage(&r, recs)
	} else {
		r.Source = "reconstructed"
		reconstruct(&r, msgs)
		r.Notes = append(r.Notes, "no usage.jsonl: request sizes reconstructed from messages.json (bytes/4 + fixed overhead); cache split unknown")
	}
	if terr == nil {
		r.Notes = append(r.Notes, "messages.json is the post-compaction transcript: tool and read counts cover its latest segment")
	}
	r.WallMS = wallMS(filepath.Join(dir, "events.jsonl"))
	r.Prompts, r.PromptCauses = promptCauses(filepath.Join(dir, "events.jsonl"))
	for _, ev := range gather {
		var p struct {
			SessionID string         `json:"session_id"`
			Repeats   map[string]int `json:"repeats"`
		}
		if json.Unmarshal(ev.Payload, &p) != nil || p.SessionID != r.Session {
			continue
		}
		for _, n := range p.Repeats {
			r.GatherRepeats += n - 1
		}
	}
	if r.UserTurns > 0 {
		r.ReqPerTurn = float64(r.Requests) / float64(r.UserTurns)
	}
	return r, nil
}

func loadMessages(path string) ([]wire.Message, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var t struct {
		Messages []wire.Message `json:"messages"`
	}
	if err := json.Unmarshal(b, &t); err != nil {
		return nil, err
	}
	return t.Messages, nil
}

func loadUsage(path string) ([]llm.UsageRecord, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	var out []llm.UsageRecord
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 64<<10), 1<<20)
	for sc.Scan() {
		var r llm.UsageRecord
		if json.Unmarshal(sc.Bytes(), &r) == nil && r.Purpose != "" {
			out = append(out, r)
		}
	}
	return out, sc.Err()
}

func wallMS(path string) int64 {
	f, err := os.Open(path)
	if err != nil {
		return 0
	}
	defer f.Close()
	var first, last time.Time
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 64<<10), 8<<20)
	for sc.Scan() {
		var rec struct {
			TS time.Time `json:"ts"`
		}
		if json.Unmarshal(sc.Bytes(), &rec) != nil || rec.TS.IsZero() {
			continue
		}
		if first.IsZero() {
			first = rec.TS
		}
		last = rec.TS
	}
	return last.Sub(first).Milliseconds()
}

// promptCauses counts the approval prompts in events.jsonl by what made the
// prompted command need the user: an external effect (push, deploy, …), a
// catastrophic command, or its risk class.
func promptCauses(path string) (int, map[string]int) {
	f, err := os.Open(path)
	if err != nil {
		return 0, nil
	}
	defer f.Close()
	causes := map[string]int{}
	n := 0
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 64<<10), 8<<20)
	for sc.Scan() {
		var ev struct {
			Kind string `json:"kind"`
			Text string `json:"text"`
		}
		if json.Unmarshal(sc.Bytes(), &ev) != nil || ev.Kind != "approval" {
			continue
		}
		n++
		v := permissions.Analyze(ev.Text)
		switch ext := v.External(); {
		case v.Catastrophic:
			causes["catastrophic"]++
		case len(ext) > 0:
			causes[string(ext[0])]++
		default:
			causes[v.Risk.String()]++
		}
	}
	if len(causes) == 0 {
		causes = nil
	}
	return n, causes
}

// analyzeUsage fills the exact figures from per-request records.
func analyzeUsage(r *Report, recs []llm.UsageRecord) {
	var mainTotal, mainN int
	for _, u := range recs {
		r.Requests++
		r.ByPurpose[u.Purpose]++
		in := u.TotalInput()
		r.CumInput += in
		r.CacheRead += u.CacheRead
		r.CacheWrite += u.CacheWrite
		r.Uncached += u.Input
		r.Output += u.Output
		r.Reasoning += u.Reasoning
		r.InferenceMS += u.LatencyMS
		if u.Status == "retried" {
			r.Retries++
		}
		if u.Purpose == string(llm.Authorize) || (u.Purpose == string(llm.Classify) && u.Mode == "authorize") {
			r.JudgeCalls++
			r.JudgeTokens += in + u.Output
			r.JudgeLatencyMS += u.LatencyMS
		}
		switch u.Purpose {
		case string(llm.Classify), string(llm.Authorize), string(llm.Predict), string(llm.Reflect):
			r.SideOverhead += in
		case string(llm.Explore):
			r.ExploreInput += in
		}
		if u.ParentAgent == "" && u.Purpose == string(llm.MainLoop) {
			mainN++
			mainTotal += in
			if in > r.PeakInput {
				r.PeakInput = in
			}
		}
	}
	r.MainRequests = mainN
	if mainN > 0 {
		r.AvgInput = mainTotal / mainN
	}
}

// reconstruct estimates each main request's input from the transcript: every
// assistant message is one request whose input was everything before it.
func reconstruct(r *Report, msgs []wire.Message) {
	var prefix, n, total int
	for _, m := range msgs {
		if m.Role == "assistant" {
			in := fixedOverheadTokens + prefix/4
			n++
			total += in
			if in > r.PeakInput {
				r.PeakInput = in
			}
		}
		prefix += msgBytes(m)
	}
	r.Requests, r.MainRequests = n, n
	r.CumInput = total
	r.ByPurpose[string(llm.MainLoop)] = n
	if n > 0 {
		r.AvgInput = total / n
	}
}

func msgBytes(m wire.Message) int {
	n := 0
	for _, b := range m.Blocks {
		n += len(b.Text) + len(b.Input) + len(b.Content) + len(b.Thinking) + len(b.Signature) + len(b.Data)
		for _, c := range b.ContentBlocks {
			n += len(c.Text) + len(c.Data)
		}
	}
	return n
}

var testCmd = regexp.MustCompile(`\b(go test|npm (run )?test|pnpm test|yarn test|pytest|cargo test|vitest|jest|make test|test-host\.sh)\b`)

var editTools = map[string]bool{"edit_file": true, "apply_patch": true, "write_file": true}

var readTools = map[string]bool{"read_file": true}

var exploreTools = map[string]bool{"explore": true, "agent": true}

// pathRe finds repo-relative file paths in free text (an explore report).
var pathRe = regexp.MustCompile(`[A-Za-z0-9_./-]+\.(go|ts|tsx|js|py|md|json|yaml|yml|sh|rs|java|rb)\b`)

// analyzeTranscript counts tool use patterns from the transcript.
func analyzeTranscript(r *Report, msgs []wire.Message) {
	type key struct{ tool, input string }
	readCount := map[string]int{}
	results := map[string]wire.Block{} // tool_use_id -> result
	for _, m := range msgs {
		for _, b := range m.Blocks {
			if b.Type == "tool_result" {
				results[b.ToolUseID] = b
			}
		}
	}
	editedSinceTest := true
	var lastFail key
	failStreak := 0
	explored := map[string]bool{} // paths named in explore reports
	for _, m := range msgs {
		if m.Role == "user" {
			for _, b := range m.Blocks {
				if b.Type == "text" && !strings.HasPrefix(strings.TrimSpace(b.Text), "[") {
					r.UserTurns++
					break
				}
			}
		}
		for _, b := range m.Blocks {
			if b.Type != "tool_use" {
				continue
			}
			r.ToolCalls[b.Name]++
			var in map[string]any
			_ = json.Unmarshal(b.Input, &in)
			path, _ := in["path"].(string)
			switch {
			case readTools[b.Name] && path != "":
				k := path + fmt.Sprint(in["start_line"], in["end_line"])
				readCount[k]++
				if readCount[k] > 1 {
					r.DupReads++
				}
				if explored[path] {
					r.ParentReReads++
					delete(explored, path) // count each explored file once
				}
			case editTools[b.Name]:
				editedSinceTest = true
				changed := []string{path}
				if es, ok := in["edits"].([]any); ok {
					for _, e := range es {
						if em, ok := e.(map[string]any); ok {
							if p, _ := em["path"].(string); p != "" {
								changed = append(changed, p)
							}
						}
					}
				}
				for _, c := range changed {
					if c == "" {
						continue
					}
					for k := range readCount {
						if strings.HasPrefix(k, c) {
							delete(readCount, k) // a changed file's re-read is legitimate
						}
					}
				}
			case exploreTools[b.Name]:
				r.ExploreCalls++
				if res, ok := results[b.ID]; ok {
					for _, p := range pathRe.FindAllString(res.Content+blocksText(res.ContentBlocks), -1) {
						explored[p] = true
					}
				}
			}
			cmd, _ := in["command"].(string)
			if b.Name == "run_tests" || (b.Name == "bash" && testCmd.MatchString(cmd)) {
				if !editedSinceTest {
					r.TestReruns++
				}
				editedSinceTest = false
			}
			if res, ok := results[b.ID]; ok && res.IsError {
				k := key{b.Name, string(b.Input)}
				if k == lastFail {
					failStreak++
					r.RepeatedFails++
				} else {
					lastFail, failStreak = k, 0
				}
			} else {
				lastFail = key{}
			}
		}
	}
	type kv struct {
		k string
		n int
	}
	var top []kv
	for k, n := range readCount {
		if n > 1 {
			top = append(top, kv{k, n})
		}
	}
	sort.Slice(top, func(i, j int) bool { return top[i].n > top[j].n })
	for i := 0; i < len(top) && i < 5; i++ {
		r.DupReadTop = append(r.DupReadTop, fmt.Sprintf("%s ×%d", top[i].k, top[i].n))
	}
}

func blocksText(bs []wire.Block) string {
	var sb strings.Builder
	for _, b := range bs {
		sb.WriteString(b.Text)
		sb.WriteByte('\n')
	}
	return sb.String()
}

// composition splits a transcript into bytes per kind. Thinking text and its
// signature/encrypted state are separate: the signature is opaque vendor state
// that rides back to the provider but is not text the model re-reads.
func composition(msgs []wire.Message) map[string]int {
	out := map[string]int{}
	for _, m := range msgs {
		for _, b := range m.Blocks {
			switch b.Type {
			case "text":
				out[m.Role+"_text"] += len(b.Text)
			case "tool_use":
				out["tool_calls"] += len(b.Name) + len(b.Input)
			case "tool_result":
				n := len(b.Content)
				for _, c := range b.ContentBlocks {
					n += len(c.Text) + len(c.Data)
				}
				if strings.HasPrefix(b.Content, "[offloaded") {
					out["tool_results_offloaded_pointers"] += n
				} else {
					out["tool_results_inline"] += n
				}
			case "thinking":
				out["thinking_text"] += len(b.Thinking)
				out["reasoning_state_opaque"] += len(b.Signature)
			case "redacted_thinking":
				out["reasoning_state_opaque"] += len(b.Data)
			default:
				out["other"] += len(b.Text) + len(b.Data)
			}
		}
	}
	return out
}

// Render prints a human-readable report.
func Render(w io.Writer, r Report) {
	fmt.Fprintf(w, "── %s (%s)\n", r.Session, r.Source)
	fmt.Fprintf(w, "  user turns %d · requests %d (main %d, %.1f/turn)\n", r.UserTurns, r.Requests, r.MainRequests, r.ReqPerTurn)
	fmt.Fprintf(w, "  main input: avg %d · peak %d · cumulative (all requests) %d tokens\n", r.AvgInput, r.PeakInput, r.CumInput)
	if r.Source == "usage.jsonl" {
		hit := 0.0
		if r.CumInput > 0 {
			hit = float64(r.CacheRead) * 100 / float64(r.CumInput)
		}
		fmt.Fprintf(w, "  cache: read %d (%.1f%%) · write %d · uncached %d · output %d (reasoning %d)\n",
			r.CacheRead, hit, r.CacheWrite, r.Uncached, r.Output, r.Reasoning)
		fmt.Fprintf(w, "  retried attempts %d · classifier/judge input %d · explore input %d\n", r.Retries, r.SideOverhead, r.ExploreInput)
		fmt.Fprintf(w, "  authorization judge: %d calls · %d tokens · %s\n", r.JudgeCalls, r.JudgeTokens, time.Duration(r.JudgeLatencyMS)*time.Millisecond)
		if r.WallMS > 0 {
			fmt.Fprintf(w, "  time: inference %s of %s wall (%.0f%%; the rest is tools, approvals and idle)\n",
				time.Duration(r.InferenceMS)*time.Millisecond, time.Duration(r.WallMS)*time.Millisecond,
				float64(r.InferenceMS)*100/float64(r.WallMS))
		}
		var ps []string
		for p, n := range r.ByPurpose {
			ps = append(ps, fmt.Sprintf("%s %d", p, n))
		}
		sort.Strings(ps)
		fmt.Fprintf(w, "  by purpose: %s\n", strings.Join(ps, " · "))
	}
	if r.Prompts > 0 {
		var cs []string
		for c, n := range r.PromptCauses {
			cs = append(cs, fmt.Sprintf("%s %d", c, n))
		}
		sort.Strings(cs)
		fmt.Fprintf(w, "  permission prompts %d: %s\n", r.Prompts, strings.Join(cs, " · "))
	}
	fmt.Fprintf(w, "  duplicate reads %d (gather_summary repeats %d) · test re-runs without an edit %d · repeated identical failures %d\n",
		r.DupReads, r.GatherRepeats, r.TestReruns, r.RepeatedFails)
	if len(r.DupReadTop) > 0 {
		fmt.Fprintf(w, "    most re-read: %s\n", strings.Join(r.DupReadTop, ", "))
	}
	fmt.Fprintf(w, "  explore/agent calls %d · files the parent re-read after a report named them %d\n", r.ExploreCalls, r.ParentReReads)
	var ts []string
	for t, n := range r.ToolCalls {
		ts = append(ts, fmt.Sprintf("%s %d", t, n))
	}
	sort.Strings(ts)
	if len(ts) > 0 {
		fmt.Fprintf(w, "  tools: %s\n", strings.Join(ts, " · "))
	}
	if len(r.Composition) > 0 {
		tot := 0
		for _, n := range r.Composition {
			tot += n
		}
		keys := make([]string, 0, len(r.Composition))
		for k := range r.Composition {
			keys = append(keys, k)
		}
		sort.Slice(keys, func(i, j int) bool { return r.Composition[keys[i]] > r.Composition[keys[j]] })
		var parts []string
		for _, k := range keys {
			parts = append(parts, fmt.Sprintf("%s %.0f%%", k, float64(r.Composition[k])*100/float64(max(tot, 1))))
		}
		fmt.Fprintf(w, "  transcript %d KB: %s\n", tot/1024, strings.Join(parts, " · "))
	}
	for _, n := range r.Notes {
		fmt.Fprintf(w, "  note: %s\n", n)
	}
}
