// Command permreport measures memcode's permission gate against real work: it
// pulls every bash and monitor call (command, cwd, outside_sandbox,
// background, session mode) out of recorded session transcripts, the prompts
// that were actually shown (approval events), and the classifier/judge calls
// recorded in usage.jsonl, then REPLAYS the calls through the current gate
// (runtime's TestPermReplay: the real gateShell with a counting fake judge and
// approver) and writes one JSON report.
//
//	go run ./tools/permreport [-home ~/.memcode] [-since 720h] [-out /tmp/perm-baseline.json]
//
// The replay is deterministic: the fake judge always answers "ask" and the
// fake approver always approves with "don't ask again", so a repeated prompt
// for an equivalent command is a remembered rule that failed to match.
// -native also replays the outside_sandbox runs that only read memcode's own
// state as sandboxed (the shield now allows that), estimating the effect of
// agents no longer needing to leave the sandbox for it.
// Reading ~/.memcode/projects needs to run outside memcode's sandbox (the
// shield hides other projects' transcripts); the replay itself writes only
// under a temporary MEMCODE_HOME.
package main

import (
	"bufio"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/memcode-ai/memcode/internal/agent/permissions"
	"github.com/memcode-ai/memcode/internal/statedir"
)

// Call is one recorded shell call, the replay's input (one JSON line each).
type Call struct {
	Project        string    `json:"project"`
	Root           string    `json:"root"`
	Session        string    `json:"session"`
	Time           time.Time `json:"ts"`
	Mode           string    `json:"mode"`
	Tool           string    `json:"tool"`
	Command        string    `json:"command"`
	Cwd            string    `json:"cwd,omitempty"`
	OutsideSandbox bool      `json:"outside_sandbox,omitempty"`
	Background     bool      `json:"background,omitempty"`
}

// Recorded is what actually happened, from the transcripts and usage trail.
type Recorded struct {
	Sessions        int            `json:"sessions"`
	Calls           int            `json:"calls"`
	CallsByMode     map[string]int `json:"calls_by_mode"`
	OutsideSandbox  int            `json:"outside_sandbox_calls"`
	Prompts         int            `json:"prompts"`
	PromptDecisions map[string]int `json:"prompt_decisions"`
	PromptRisk      map[string]int `json:"prompt_risk"` // the prompted command's deterministic class
	// The usage trail does not tell the authorization judge from the risk
	// classifier (both are purpose "classify" before llm.Authorize existed).
	ClassifyCalls     int            `json:"classify_calls"`
	ClassifyTokens    int            `json:"classify_tokens"`
	ClassifyLatencyMS int64          `json:"classify_latency_ms"`
	ByPurpose         map[string]int `json:"requests_by_purpose"`
}

// Report is the whole output.
type Report struct {
	Generated time.Time       `json:"generated"`
	Home      string          `json:"home"`
	Since     string          `json:"since"`
	Recorded  Recorded        `json:"recorded"`
	Replay    json.RawMessage `json:"replay,omitempty"`
	ReplayErr string          `json:"replay_error,omitempty"`
}

func main() {
	home := flag.String("home", statedir.Home(), "memcode state home (~/.memcode)")
	since := flag.Duration("since", 30*24*time.Hour, "only sessions with events newer than this")
	out := flag.String("out", "/tmp/perm-baseline.json", "report path")
	corpus := flag.String("corpus", "/tmp/perm-corpus.jsonl", "where to write the extracted calls")
	replay := flag.Bool("replay", true, "replay the calls through the current gate (runs go test)")
	native := flag.Bool("native", false, "replay own-state-reading outside_sandbox runs as sandboxed")
	flag.Parse()

	calls, rec, err := extract(*home, time.Now().Add(-*since))
	if err != nil {
		fatal(err)
	}
	if err := writeCorpus(*corpus, calls); err != nil {
		fatal(err)
	}
	rep := Report{Generated: time.Now().UTC(), Home: *home, Since: since.String(), Recorded: rec}
	if *replay {
		raw, err := runReplay(*corpus, *native)
		if err != nil {
			rep.ReplayErr = err.Error()
		}
		rep.Replay = raw
	}
	b, _ := json.MarshalIndent(rep, "", "  ")
	if err := os.WriteFile(*out, append(b, '\n'), 0o644); err != nil {
		fatal(err)
	}
	fmt.Printf("%d sessions, %d shell calls, %d recorded prompts, %d classify calls → %s\n",
		rec.Sessions, rec.Calls, rec.Prompts, rec.ClassifyCalls, *out)
	if rep.ReplayErr != "" {
		fmt.Fprintln(os.Stderr, "replay failed:", rep.ReplayErr)
		os.Exit(1)
	}
}

func fatal(err error) {
	fmt.Fprintln(os.Stderr, "permreport:", err)
	os.Exit(1)
}

// extract walks home/projects/*/sessions/*/{events,usage}.jsonl.
func extract(home string, cutoff time.Time) ([]Call, Recorded, error) {
	rec := Recorded{CallsByMode: map[string]int{}, PromptDecisions: map[string]int{}, PromptRisk: map[string]int{}, ByPurpose: map[string]int{}}
	projects, err := os.ReadDir(filepath.Join(home, "projects"))
	if err != nil {
		return nil, rec, err
	}
	var calls []Call
	for _, p := range projects {
		if !p.IsDir() {
			continue
		}
		pdir := filepath.Join(home, "projects", p.Name())
		root := decodeRoot(p.Name())
		sessions, _ := os.ReadDir(filepath.Join(pdir, "sessions"))
		for _, sd := range sessions {
			sdir := filepath.Join(pdir, "sessions", sd.Name())
			n, err := readEvents(filepath.Join(sdir, "events.jsonl"), cutoff, Call{Project: p.Name(), Root: root, Session: sd.Name()}, &calls, &rec)
			if err != nil || n == 0 {
				continue
			}
			rec.Sessions++
			readUsage(filepath.Join(sdir, "usage.jsonl"), cutoff, &rec)
		}
	}
	sort.SliceStable(calls, func(i, j int) bool { return calls[i].Time.Before(calls[j].Time) })
	return calls, rec, nil
}

// readEvents appends the session's shell calls; it returns the number of
// events newer than cutoff.
func readEvents(path string, cutoff time.Time, base Call, calls *[]Call, rec *Recorded) (int, error) {
	f, err := os.Open(path)
	if err != nil {
		return 0, err
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 1<<20), 64<<20)
	mode := "ask"
	n := 0
	for sc.Scan() {
		var ev struct {
			TS       time.Time `json:"ts"`
			Kind     string    `json:"kind"`
			Mode     string    `json:"mode"`
			Tool     string    `json:"tool"`
			Input    string    `json:"input"`
			Text     string    `json:"text"`
			Decision string    `json:"decision"`
		}
		if json.Unmarshal(sc.Bytes(), &ev) != nil || ev.TS.Before(cutoff) {
			continue
		}
		n++
		switch ev.Kind {
		case "session_started":
			if ev.Mode != "" {
				mode = ev.Mode
			}
		case "tool_call":
			if ev.Tool != "bash" && ev.Tool != "monitor" {
				continue
			}
			var in struct {
				Command        string `json:"command"`
				Cwd            string `json:"cwd"`
				OutsideSandbox bool   `json:"outside_sandbox"`
				Background     bool   `json:"background"`
			}
			if json.Unmarshal([]byte(ev.Input), &in) != nil || strings.TrimSpace(in.Command) == "" {
				continue
			}
			c := base
			c.Time, c.Mode, c.Tool = ev.TS, mode, ev.Tool
			c.Command, c.Cwd, c.OutsideSandbox, c.Background = in.Command, in.Cwd, in.OutsideSandbox, in.Background
			*calls = append(*calls, c)
			rec.Calls++
			rec.CallsByMode[mode]++
			if in.OutsideSandbox {
				rec.OutsideSandbox++
			}
		case "approval":
			rec.Prompts++
			rec.PromptDecisions[ev.Decision]++
			risk, cat := permissions.ClassifyBash(ev.Text)
			k := risk.String()
			if cat {
				k = "catastrophic"
			}
			rec.PromptRisk[k]++
		}
	}
	return n, sc.Err()
}

func readUsage(path string, cutoff time.Time, rec *Recorded) {
	f, err := os.Open(path)
	if err != nil {
		return
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 1<<20), 16<<20)
	for sc.Scan() {
		var u struct {
			TS        time.Time `json:"ts"`
			Purpose   string    `json:"purpose"`
			Input     int       `json:"input"`
			CacheRead int       `json:"cache_read"`
			CacheWr   int       `json:"cache_write"`
			Output    int       `json:"output"`
			LatencyMS int64     `json:"latency_ms"`
		}
		if json.Unmarshal(sc.Bytes(), &u) != nil || u.TS.Before(cutoff) {
			continue
		}
		rec.ByPurpose[u.Purpose]++
		if u.Purpose == "classify" || u.Purpose == "authorize" {
			rec.ClassifyCalls++
			rec.ClassifyTokens += u.Input + u.CacheRead + u.CacheWr + u.Output
			rec.ClassifyLatencyMS += u.LatencyMS
		}
	}
}

// decodeRoot recovers a project's working tree from its state-dir key
// ("/" → "-"). The encoding is lossy ("memcode-ai"), so each dash is resolved
// against the filesystem; an unresolvable key falls back to all slashes.
func decodeRoot(key string) string {
	parts := strings.Split(strings.TrimPrefix(key, "-"), "-")
	var walk func(prefix string, i int) string
	walk = func(prefix string, i int) string {
		if i == len(parts) {
			if st, err := os.Stat(prefix); err == nil && st.IsDir() {
				return prefix
			}
			return ""
		}
		for j := i + 1; j <= len(parts); j++ {
			seg := strings.Join(parts[i:j], "-")
			next := prefix + "/" + seg
			if st, err := os.Stat(next); err == nil && st.IsDir() {
				if r := walk(next, j); r != "" {
					return r
				}
			}
		}
		return ""
	}
	if r := walk("", 0); r != "" {
		return r
	}
	return "/" + strings.Join(parts, "/")
}

func writeCorpus(path string, calls []Call) error {
	f, err := os.Create(path)
	if err != nil {
		return err
	}
	defer f.Close()
	enc := json.NewEncoder(f)
	for _, c := range calls {
		if err := enc.Encode(c); err != nil {
			return err
		}
	}
	return nil
}

// runReplay drives runtime's TestPermReplay over the corpus and returns the
// report it wrote.
func runReplay(corpus string, native bool) (json.RawMessage, error) {
	report := filepath.Join(os.TempDir(), fmt.Sprintf("perm-replay-%d.json", os.Getpid()))
	defer os.Remove(report)
	cmd := exec.Command("go", "test", "-count=1", "-run", "^TestPermReplay$", "./internal/agent/runtime/")
	cmd.Env = append(os.Environ(), "MEMCODE_PERM_CORPUS="+corpus, "MEMCODE_PERM_REPORT="+report)
	if native {
		cmd.Env = append(cmd.Env, "MEMCODE_PERM_NATIVE=1")
	}
	if out, err := cmd.CombinedOutput(); err != nil {
		return nil, fmt.Errorf("%v\n%s", err, out)
	}
	b, err := os.ReadFile(report)
	return json.RawMessage(b), err
}
