package permissions

import (
	"crypto/sha256"
	"encoding/hex"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"mvdan.cc/sh/v3/syntax"
)

// compound.go — remembered rules over the parsed command, not its raw text.
//
// A rule is keyed on a CANONICAL executable: a path-invoked one resolved
// against the directory it runs in, symlinks followed
// ("/private/tmp/bench/ab.sh *"); a PATH-invoked one by its bare name
// ("go *"). A command is covered when EVERY part that isn't Safe is covered by
// some rule — so a compound can't smuggle an unapproved command behind an
// approved one, and an approved command isn't re-asked because it follows a
// `cd` or sits in a pipe. Catastrophic parts need a trusted rule; a part whose
// head is computed ($(…), $VAR) is never covered.
//
// Outside the sandbox, a rule for an executable the agent can rewrite (it
// sits under a sandbox-writable root — or it's the script handed to an
// interpreter) only covers the bytes that were approved: the rule carries
// @sha256:<digest> and a different file re-prompts. Inside the sandbox the
// digest is ignored: editing a script never re-prompts there.

// MatchOptions is the context a command is matched in.
type MatchOptions struct {
	RuleCwd string // compared with a rule's Cwd scope ("" rules match any)
	// Dir is the absolute directory the command runs in; path-invoked
	// executables and interpreter scripts resolve against it (and against
	// any leading `cd`).
	Dir     string
	Outside bool // runs outside the OS sandbox
	// AgentWritable reports whether the agent's sandboxed commands can write
	// path. nil = nothing is (no digest binding).
	AgentWritable func(path string) bool
	Now           time.Time
}

// MatchResult says whether the command is covered and, when not, why.
type MatchResult struct {
	OK     bool
	Rule   Approval // the rule that covered the riskiest part
	Head   string   // first uncovered part's executable
	Reason string   // e.g. "ab.sh changed since you approved running it outside the sandbox"
}

// part is one simple command of a compound, canonicalized.
type part struct {
	argv    []string
	exe     string // canonical executable: abs path, or bare name
	subject string // the file whose bytes an outside-sandbox approval binds (exe or script); "" = none
	text    string // exe + args (script canonical), unquoted
	raw     string // source text of the call
	risk    Risk
	cat     bool
	opaque  bool // head computed at run time
	off     int
}

var interpreters = set("sh", "bash", "zsh", "dash", "ksh", "python", "python2", "python3",
	"pypy", "pypy3", "node", "nodejs", "ruby", "perl", "php", "deno", "bun")

// parts splits command into canonical simple commands, tracking literal `cd`.
func parts(command, dir string) ([]part, bool) {
	f, err := parse(command)
	if err != nil {
		return nil, false
	}
	var out []part
	syntax.Walk(f, func(n syntax.Node) bool {
		st, ok := n.(*syntax.Stmt)
		if !ok {
			return true
		}
		ce, ok := st.Cmd.(*syntax.CallExpr)
		if !ok || len(ce.Args) == 0 {
			return true
		}
		argv := wordsToArgv(ce.Args)
		head := strings.ReplaceAll(argv[0], "\\", "")
		if head == "cd" && len(argv) == 2 && !strings.Contains(argv[1], "_VAR_") && !strings.Contains(argv[1], "_SUB_") && dir != "" {
			d := argv[1]
			if strings.HasPrefix(d, "~/") {
				if h, err := os.UserHomeDir(); err == nil {
					d = filepath.Join(h, d[2:])
				}
			}
			if !filepath.IsAbs(d) {
				d = filepath.Join(dir, d)
			}
			dir = filepath.Clean(d)
		}
		p := part{argv: argv, off: int(ce.Args[0].Pos().Offset())}
		end := int(ce.Args[len(ce.Args)-1].End().Offset())
		if p.off >= 0 && end <= len(command) && end >= p.off {
			p.raw = strings.TrimSpace(command[p.off:end])
		}
		p.risk, p.cat = classifyArgv(argv, 0)
		p.risk = max(p.risk, settingRisk(ce.Assigns))
		for _, rd := range st.Redirs {
			if isFileWriteRedir(rd) && p.risk < Medium {
				p.risk = Medium
			}
		}
		p.opaque = strings.Contains(head, "_VAR_") || strings.Contains(head, "_SUB_")
		p.exe = canonicalExe(head, dir)
		canon := append([]string{p.exe}, argv[1:]...)
		if strings.Contains(head, "/") {
			p.subject = p.exe
		} else if lp, err := exec.LookPath(head); err == nil {
			p.subject = resolve(lp, "")
		}
		if interpreters[baseHead(head)] {
			if i, script := scriptArg(argv[1:], dir); script != "" {
				p.subject = script
				canon[i+1] = script
			}
		}
		p.text = strings.Join(canon, " ")
		out = append(out, p)
		return true
	})
	return out, true
}

// canonicalExe resolves a path-invoked head against dir (symlinks followed);
// a bare head stays bare.
func canonicalExe(head, dir string) string {
	if !strings.Contains(head, "/") {
		return head
	}
	return resolve(head, dir)
}

// resolve makes p absolute against dir and follows symlinks when it exists.
func resolve(p, dir string) string {
	if strings.HasPrefix(p, "~/") {
		if h, err := os.UserHomeDir(); err == nil {
			p = filepath.Join(h, p[2:])
		}
	}
	if !filepath.IsAbs(p) {
		if dir == "" {
			return p // nothing to resolve against: keep it as written
		}
		p = filepath.Join(dir, p)
	}
	p = filepath.Clean(p)
	if r, err := filepath.EvalSymlinks(p); err == nil {
		return r
	}
	return p
}

// scriptArg finds the script file an interpreter runs (its first non-flag
// operand that is an existing file), canonical. -c/-e programs have none.
func scriptArg(args []string, dir string) (int, string) {
	for i, a := range args {
		switch a {
		case "-c", "-e", "-E", "--eval", "-p", "--print", "-m":
			return -1, ""
		}
		if strings.HasPrefix(a, "-") {
			continue
		}
		c := resolve(a, dir)
		if st, err := os.Stat(c); err == nil && st.Mode().IsRegular() {
			return i, c
		}
		return -1, ""
	}
	return -1, ""
}

// FileDigest is the sha256 of a file's bytes, hex.
func FileDigest(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// MatchCompound reports whether the approvals cover every non-Safe part of
// command (every part, when none is above Safe).
func MatchCompound(approvals []Approval, command string, opt MatchOptions) MatchResult {
	if opt.Now.IsZero() {
		opt.Now = time.Now()
	}
	ps, ok := parts(strings.TrimSpace(command), opt.Dir)
	if !ok || len(ps) == 0 {
		// Unparseable: only an exact or glob rule on the whole text covers it.
		for _, a := range approvals {
			if usable(a, opt, false) && globMatch(a.Pattern, strings.TrimSpace(command)) {
				return MatchResult{OK: true, Rule: a}
			}
		}
		return MatchResult{Head: CommandHead(command)}
	}
	need := ps[:0:0]
	for _, p := range ps {
		if p.risk > Safe || p.cat || p.opaque {
			need = append(need, p)
		}
	}
	if len(need) == 0 {
		// Nothing above Safe: nothing here needs a rule, so any covered part
		// is enough (the caller asked because it rated the whole higher).
		for _, p := range ps {
			if rule, ok, _ := coverPart(approvals, p, opt, 0); ok {
				return MatchResult{OK: true, Rule: rule}
			}
		}
		return MatchResult{Head: baseHead(ps[0].exe)}
	}
	var res MatchResult
	best := Risk(-1)
	for _, p := range need {
		rule, ok, why := coverPart(approvals, p, opt, 0)
		if !ok {
			return MatchResult{Head: baseHead(p.exe), Reason: why}
		}
		if p.risk > best || (p.cat && !res.Rule.Trusted) {
			best, res.Rule = p.risk, rule
		}
	}
	res.OK = true
	return res
}

// usable filters a rule by expiry, cwd scope and kind.
func usable(a Approval, opt MatchOptions, catastrophic bool) bool {
	if a.ExpiresAt != nil && opt.Now.After(*a.ExpiresAt) {
		return false
	}
	if a.Cwd != "" && a.Cwd != opt.RuleCwd {
		return false
	}
	if catastrophic && !a.Trusted {
		return false
	}
	return !strings.HasPrefix(a.Pattern, "write:")
}

// coverPart finds a rule covering one part, or unwraps a wrapper
// (timeout/nohup/xargs/…) and requires its inner command to be covered.
func coverPart(approvals []Approval, p part, opt MatchOptions, depth int) (Approval, bool, string) {
	if p.opaque {
		return Approval{}, false, ""
	}
	why := ""
	for _, a := range approvals {
		if !usable(a, opt, p.cat) {
			continue
		}
		if !ruleMatches(a.Pattern, p.text) && (p.raw == "" || !ruleMatches(a.Pattern, p.raw)) &&
			strings.TrimSpace(a.Pattern) != partKey(p)+" *" {
			continue
		}
		if opt.Outside && p.subject != "" && opt.AgentWritable != nil && opt.AgentWritable(p.subject) {
			// The agent can rewrite this file: only the approved bytes are covered.
			if a.Digest == "" || ruleSubject(a.Pattern) != p.subject {
				continue
			}
			if d, err := FileDigest(p.subject); err != nil || d != a.Digest {
				why = filepath.Base(p.subject) + " changed since you approved running it outside the sandbox"
				continue
			}
		}
		return a, true, ""
	}
	if depth < 3 {
		head := baseHead(p.argv[0])
		if inner, ok := innerCommand(head, p.argv[1:], p.argv); ok && strings.TrimSpace(inner) != "" {
			r := MatchCompound(approvals, inner, MatchOptions{RuleCwd: opt.RuleCwd, Dir: opt.Dir, Outside: opt.Outside, AgentWritable: opt.AgentWritable, Now: opt.Now})
			if r.OK {
				return r.Rule, true, ""
			}
			if r.Reason != "" {
				why = r.Reason
			}
		}
	}
	return Approval{}, false, why
}

// ruleMatches is globMatch where "<exe> *" also covers <exe> with no
// arguments (the card promised "any arguments", and none is one of them).
func ruleMatches(pattern, text string) bool {
	if globMatch(pattern, text) {
		return true
	}
	if exe, ok := strings.CutSuffix(strings.TrimSpace(pattern), " *"); ok && text == exe {
		return true
	}
	return false
}

// ruleSubject is the file a digest-bound rule names: its first absolute path.
func ruleSubject(pattern string) string {
	for _, f := range strings.Fields(pattern) {
		if filepath.IsAbs(f) {
			return f
		}
	}
	return ""
}

// RulesFor derives the "don't ask again" rules for a command: one per part
// that needs a rule (every non-Safe part, the same set MatchCompound checks)
// and isn't already covered by approvals — so the saved rules cover the whole
// command that was approved, not just its riskiest part. Each is "<canonical
// exe> *"; for an outside-sandbox run of a file the agent can rewrite, keyed
// on that file and bound to its digest ("<interpreter> <script> *" for a
// script). A catastrophic part's rule is trusted. subjects name what the rules
// cover, for the confirmation line. A part with a computed head gets no rule.
func RulesFor(command string, approvals []Approval, opt MatchOptions) (rules []Approval, subjects []string) {
	command = strings.TrimSpace(command)
	ps, ok := parts(command, opt.Dir)
	if !ok || len(ps) == 0 {
		return []Approval{{Pattern: command}}, []string{command}
	}
	need := ps[:0:0]
	for _, p := range ps {
		if p.risk > Safe || p.cat {
			need = append(need, p)
		}
	}
	if len(need) == 0 {
		f, _ := parse(command)
		need = ps[:1]
		if _, off, found := riskAnchor(f); found {
			for _, q := range ps {
				if q.off == off {
					need = []part{q}
					break
				}
			}
		}
	}
	seen := map[string]bool{}
	for _, p := range need {
		if p.opaque {
			continue
		}
		if _, ok, _ := coverPart(approvals, p, opt, 0); ok {
			continue
		}
		rule, subject := ruleForPart(p, opt)
		rule.Trusted = p.cat
		if seen[rule.Pattern] {
			continue
		}
		seen[rule.Pattern] = true
		rules = append(rules, rule)
		subjects = append(subjects, subject)
	}
	return rules, subjects
}

// subcommandTools have verbs with very different reach (git archive vs git
// push, npm test vs npm publish): their remembered rules key on the
// subcommand, so approving one verb never pre-approves another.
var subcommandTools = set("git", "gh", "glab", "docker", "podman", "kubectl", "helm", "gcloud", "aws", "az",
	"vercel", "fly", "flyctl", "heroku", "supabase", "netlify", "wrangler", "terraform", "tofu", "pulumi",
	"npm", "pnpm", "yarn", "bun", "cargo", "pip", "pip3", "gem", "twine", "brew", "systemctl", "launchctl")

// partKey is what a part's rule is keyed on: the canonical executable, plus
// the subcommand for a multi-verb tool.
func partKey(p part) string {
	if subcommandTools[baseHead(p.exe)] {
		sub := firstNonFlag(p.argv[1:])
		if baseHead(p.exe) == "git" {
			sub = gitSubcommand(p.argv[1:]) // skips -C <dir> / -c k=v
		}
		if sub != "" && !strings.ContainsAny(sub, "/=_") {
			return p.exe + " " + sub
		}
	}
	return p.exe
}

func ruleForPart(p part, opt MatchOptions) (Approval, string) {
	key := partKey(p)
	rule := Approval{Pattern: key + " *"}
	subject := key
	if opt.Outside && p.subject != "" && opt.AgentWritable != nil && opt.AgentWritable(p.subject) {
		if d, err := FileDigest(p.subject); err == nil {
			rule.Digest = d
			if p.subject != p.exe {
				rule.Pattern = p.exe + " " + p.subject + " *"
				subject = p.exe + " " + p.subject
			}
		}
	}
	return rule, subject
}

// RuleFor is the single rule for the part that drove the prompt (the
// highest-risk one): what a one-binary card label names.
func RuleFor(command string, opt MatchOptions) (rule Approval, subject string) {
	command = strings.TrimSpace(command)
	ps, ok := parts(command, opt.Dir)
	if !ok || len(ps) == 0 {
		return Approval{Pattern: command}, command
	}
	f, _ := parse(command)
	_, off, found := riskAnchor(f)
	p := ps[0]
	if found {
		for _, q := range ps {
			if q.off == off {
				p = q
				break
			}
		}
	}
	return ruleForPart(p, opt)
}
