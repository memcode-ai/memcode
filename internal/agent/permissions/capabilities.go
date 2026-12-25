package permissions

import (
	"sort"
	"strings"

	"mvdan.cc/sh/v3/syntax"
)

// capabilities.go — WHAT a command reaches, next to how risky it is. The OS
// sandbox (internal/sandbox) contains a command's filesystem writes; it does
// not contain a git push, a deploy, a cloud API call, a container daemon, a
// signal to another process or a POST. Auto mode lets a command whose effects
// are all local run under containment with no judge call (runtime
// gateCommand); anything tagged with an external capability still goes to the
// judge or the user. The tags come from the same parser, the same wrapper
// unwrapping and the same head rules as ClassifyBash — they label WHY a head
// rule escalates; they are not a second allowlist.

// Capability is one kind of effect a command can have.
type Capability string

const (
	CapExecLocal   Capability = "execLocal"   // reads, writes and runs things on this machine: contained by the sandbox
	CapNetwork     Capability = "network"     // sends data out (POST/upload, remote shell, piped remote code)
	CapVCSRemote   Capability = "vcsRemote"   // changes a git remote / forge (push, gh pr merge)
	CapDeploy      Capability = "deploy"      // ships to a hosting platform
	CapCloud       Capability = "cloud"       // mutates cloud infrastructure
	CapPrivilege   Capability = "privilege"   // escapes the sandbox's reach: sudo, a container daemon, signals, services, launching apps
	CapPkgPublish  Capability = "pkgPublish"  // publishes a package
	CapDatabase    Capability = "database"    // writes a database server
	CapCredentials Capability = "credentials" // reads a stored secret (Keychain)
	CapUnknown     Capability = "unknown"     // can't be determined statically
)

// Verdict is the whole static judgement of a command.
type Verdict struct {
	Risk         Risk
	Catastrophic bool
	Caps         []Capability // sorted, de-duplicated
}

// LocalOnly reports whether every effect is local execution — the commands a
// working sandbox contains.
func (v Verdict) LocalOnly() bool {
	for _, c := range v.Caps {
		if c != CapExecLocal {
			return false
		}
	}
	return true
}

// External lists the capabilities the sandbox doesn't contain.
func (v Verdict) External() []Capability {
	var out []Capability
	for _, c := range v.Caps {
		if c != CapExecLocal {
			out = append(out, c)
		}
	}
	return out
}

// capReasons say, in the user's terms, why a capability needs a decision.
var capReasons = map[Capability]string{
	CapNetwork:     "sends data over the network",
	CapVCSRemote:   "pushes to a git remote",
	CapDeploy:      "deploys",
	CapCloud:       "changes cloud resources",
	CapPrivilege:   "acts outside the sandbox (privileges, a daemon, other processes or apps)",
	CapPkgPublish:  "publishes a package",
	CapDatabase:    "writes to a database server",
	CapCredentials: "reads a stored secret",
	CapUnknown:     "runs a command that can't be inspected statically",
}

// Reason is a short user-facing explanation of the external capabilities.
func (v Verdict) Reason() string {
	var parts []string
	for _, c := range v.External() {
		if r := capReasons[c]; r != "" {
			parts = append(parts, r)
		}
	}
	return strings.Join(parts, "; ")
}

// Analyze classifies command and tags its capabilities.
func Analyze(command string) Verdict {
	r, cat := ClassifyBash(command)
	caps := map[Capability]bool{}
	capsCommand(command, 0, caps)
	v := Verdict{Risk: r, Catastrophic: cat}
	for c := range caps {
		v.Caps = append(v.Caps, c)
	}
	sort.Slice(v.Caps, func(i, j int) bool { return v.Caps[i] < v.Caps[j] })
	return v
}

func capsCommand(command string, depth int, caps map[Capability]bool) {
	if strings.Contains(strings.ToLower(command), ":(){") {
		caps[CapPrivilege] = true // fork bomb: exhausts the machine, not a file
		return
	}
	f, err := parse(command)
	if err != nil {
		caps[CapUnknown] = true
		return
	}
	data := taintedData(f)
	syntax.Walk(f, func(n syntax.Node) bool {
		switch x := n.(type) {
		case *syntax.BinaryCmd:
			if x.Op == syntax.Pipe && (isBareShellStmt(x.Y) || isPipedInterpreterStmt(x.Y)) && fetchesRemote(x.X) {
				caps[CapNetwork] = true // runs code fetched from the network
			}
		case *syntax.CallExpr:
			if len(x.Args) == 0 {
				return true
			}
			capsArgv(wordsToArgv(x.Args), depth, caps)
			if netExfilShape(x, data) {
				caps[CapNetwork] = true
			}
		}
		return true
	})
}

// fetchesRemote reports whether a pipeline stage downloads (curl/wget).
func fetchesRemote(st *syntax.Stmt) bool {
	found := false
	syntax.Walk(st, func(n syntax.Node) bool {
		if ce, ok := n.(*syntax.CallExpr); ok && len(ce.Args) > 0 && netHeads[baseHead(wordText(ce.Args[0]))] {
			found = true
		}
		return !found
	})
	return found
}

func baseHead(h string) string {
	h = strings.ReplaceAll(h, "\\", "")
	if i := strings.LastIndexByte(h, '/'); i >= 0 {
		h = h[i+1:]
	}
	return h
}

// systemHeads act on the machine beyond the filesystem: processes, services,
// schedulers, mounts, firewalls, disks, GUI apps.
var systemHeads = set("kill", "pkill", "killall", "systemctl", "service", "launchctl", "crontab",
	"iptables", "ufw", "mount", "umount", "shutdown", "reboot", "halt", "poweroff", "chown",
	"dd", "mkfs", "shred", "wipefs", "fdisk", "parted", "diskutil", "open", "osascript", "xdg-open",
	"defaults", "scutil", "networksetup", "pmset")

// deployHeads are hosting CLIs whose writes ship code.
var deployHeads = set("vercel", "flyctl", "fly", "heroku", "netlify", "firebase", "wrangler", "railway", "render")

func capsArgv(argv []string, depth int, caps map[Capability]bool) {
	if len(argv) == 0 {
		return
	}
	head := baseHead(argv[0])
	if strings.Contains(head, "_VAR_") || strings.Contains(head, "_SUB_") {
		caps[CapUnknown] = true
		return
	}
	args := argv[1:]
	switch head {
	case "sudo", "doas":
		caps[CapPrivilege] = true
	case "ssh":
		caps[CapNetwork] = true // a remote shell runs outside this machine
		return
	}
	if (head == "gcloud" || head == "az") && hasArg(args, "ssh") {
		caps[CapCloud] = true
		return
	}
	if localRuntimes[head] || head == "kubectl" || head == "k" || head == "oc" {
		if hasArg(args, "exec") {
			if localRuntimes[head] {
				caps[CapPrivilege] = true
			} else {
				caps[CapCloud] = true
			}
			return
		}
	}
	if head == "command" && len(args) > 0 && (args[0] == "-v" || args[0] == "-V") {
		caps[CapExecLocal] = true // a lookup
		return
	}
	if depth < 4 {
		if inner, ok := innerCommand(head, args, argv); ok {
			if strings.TrimSpace(inner) == "" {
				caps[CapUnknown] = true
				return
			}
			capsCommand(inner, depth+1, caps)
			return
		}
	}
	switch {
	case head == "scp" || head == "rsync" || head == "sftp":
		for _, a := range args {
			if !strings.HasPrefix(a, "-") && strings.Contains(a, ":") {
				caps[CapNetwork] = true
				return
			}
		}
	case netHeads[head]:
		if r, _ := classifyNet(head, args); r >= Dangerous {
			caps[CapNetwork] = true
			return
		}
	case head == "security" && keychainSecretRead(args):
		caps[CapCredentials] = true
		return
	case head == "git":
		if gitSubcommand(args) == "push" {
			caps[CapVCSRemote] = true
			return
		}
	case head == "terraform" || head == "tofu" || cloudCLIs[head]:
		cargs := args
		if head == "gh" || head == "glab" {
			cargs = forgeVerbArgs(args)
		}
		if r, _ := classifyCloud(head, cargs); r >= Dangerous || (head != "docker" && head != "podman" && hasAnyFlag(args, "-destroy", "--destroy")) {
			switch {
			case head == "gh" || head == "glab":
				caps[CapVCSRemote] = true
			case deployHeads[head]:
				caps[CapDeploy] = true
			case localRuntimes[head]:
				caps[CapPrivilege] = true // the container daemon runs outside the sandbox
			default:
				caps[CapCloud] = true
			}
			return
		}
	case deployHeads[head]:
		caps[CapDeploy] = true
		return
	case sqlClients[head]:
		if head != "sqlite3" && head != "duckdb" {
			if r, _ := classifySQL(argv); r >= Dangerous {
				caps[CapDatabase] = true
				return
			}
		}
	case writeHeads[head]:
		if firstNonFlag(args) == "publish" {
			caps[CapPkgPublish] = true
			return
		}
	case (head == "twine" && hasArg(args, "upload")) || (head == "gem" && hasArg(args, "push")):
		caps[CapPkgPublish] = true
		return
	case systemHeads[head]:
		caps[CapPrivilege] = true
		return
	}
	caps[CapExecLocal] = true
}
