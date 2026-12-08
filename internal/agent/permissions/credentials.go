package permissions

import (
	"sort"
	"strings"

	"mvdan.cc/sh/v3/syntax"
)

// credentials.go — which stored credentials a command's own tools need
// (sandbox.Catalog ids), and whether the command is "credential-clean":
// nothing in it but those tools and harmless companions, so lifting their
// credentials can't hand them to other code. A clean command gets its tools'
// credentials whatever authorized it; any other command gets them only by an
// explicit authorization (the user or the judge approving it, or an
// allow_credentials grant).

// credTools maps a head to the credential classes it authenticates with.
var credTools = map[string][]string{
	"git": {"ssh", "gpg", "git", "github", "keychain", "netrc"}, "ssh": {"ssh"}, "scp": {"ssh"}, "sftp": {"ssh"},
	"gh": {"github", "keychain"}, "glab": {"github"}, "hub": {"github"},
	"aws": {"aws"}, "sam": {"aws"}, "eksctl": {"aws", "kube"},
	"gcloud": {"gcloud"}, "gsutil": {"gcloud"}, "bq": {"gcloud"},
	"az":      {"azure"},
	"kubectl": {"kube", "gcloud", "aws", "azure"}, "k": {"kube", "gcloud", "aws", "azure"}, "oc": {"kube"}, "helm": {"kube", "gcloud", "aws", "azure"}, "k9s": {"kube"},
	"docker": {"docker", "keychain"}, "podman": {"docker"},
	"npm": {"npm"}, "npx": {"npm"}, "pnpm": {"npm"}, "yarn": {"npm"}, "bun": {"npm"},
	"pip": {"pypi", "netrc"}, "pip3": {"pypi", "netrc"}, "twine": {"pypi"}, "uv": {"pypi"}, "poetry": {"pypi"},
	"cargo": {"cargo"}, "gem": {"registries"}, "bundle": {"registries"}, "composer": {"registries"}, "mvn": {"registries"},
	"huggingface-cli": {"huggingface"}, "hf": {"huggingface"},
	"vercel": {"cloud"}, "netlify": {"cloud"}, "fly": {"cloud"}, "flyctl": {"cloud"}, "wrangler": {"cloud"}, "supabase": {"cloud", "keychain"},
	"stripe": {"cloud"}, "firebase": {"cloud"}, "doctl": {"cloud"}, "railway": {"cloud"}, "vault": {"cloud"}, "heroku": {"netrc", "cloud"},
	"terraform": {"cloud", "aws", "gcloud", "azure", "kube"}, "tofu": {"cloud", "aws", "gcloud", "azure", "kube"}, "pulumi": {"cloud", "aws", "gcloud", "azure", "kube"},
	"psql": {"databases"}, "mysql": {"databases"}, "pg_dump": {"databases"},
}

// codeRunningTools execute workspace code as part of their job (build
// scripts, lifecycle hooks, programs): never clean, except an invocation the
// classifier calls Safe (npm view, pip list, cargo --version).
var codeRunningTools = map[string]bool{"npm": true, "npx": true, "pnpm": true, "yarn": true, "bun": true, "pip": true, "pip3": true,
	"uv": true, "poetry": true, "cargo": true, "gem": true, "bundle": true, "composer": true, "mvn": true, "twine": true,
	"terraform": true, "tofu": true, "pulumi": true, "sam": true}

// stdinFilters may sit in a pipeline after a credential tool: they read only
// stdin, with at most maxArgs operands (a pattern or jq filter), never a file.
var stdinFilters = map[string]int{"head": 0, "tail": 0, "grep": 1, "egrep": 1, "fgrep": 1, "jq": 1, "sort": 0, "uniq": 0,
	"wc": 0, "cut": 0, "tr": 2, "column": 0, "cat": 0, "less": 0, "more": 0}

// companions may appear as their own statement: they read nothing.
var companions = map[string]bool{"cd": true, "echo": true, "printf": true, "true": true, "false": true, ":": true, "sleep": true}

// harmlessAssign are env prefixes a clean command may carry.
func harmlessAssign(name string) bool {
	switch {
	case strings.HasSuffix(name, "PAGER"), name == "NO_COLOR", name == "TERM", name == "LANG", strings.HasPrefix(name, "LC_"),
		strings.HasPrefix(name, "CLICOLOR"), name == "COLUMNS", name == "FORCE_COLOR":
		return true
	}
	return false
}

// CredentialPlan returns the credential classes the command's tools use and
// whether the command is clean (only those tools, invoked without anything
// that runs other code, plus stdin filters and companions).
func CredentialPlan(command string) (ids []string, clean bool) {
	f, err := parse(command)
	if err != nil {
		return nil, false
	}
	need := map[string]bool{}
	clean = true
	tools := 0
	syntax.Walk(f, func(n syntax.Node) bool {
		switch x := n.(type) {
		case *syntax.CmdSubst, *syntax.ProcSubst, *syntax.FuncDecl, *syntax.ArithmExp:
			clean = false
		case *syntax.Stmt:
			for _, rd := range x.Redirs {
				if rd.Op == syntax.RdrIn || rd.Op == syntax.RdrInOut || rd.Op == syntax.DplIn {
					clean = false // reads a file into the command
				}
			}
		case *syntax.CallExpr:
			for _, a := range x.Assigns {
				if a.Name == nil || !harmlessAssign(a.Name.Value) {
					clean = false
				}
			}
			if len(x.Args) == 0 {
				return true
			}
			argv := wordsToArgv(x.Args)
			head := baseHead(argv[0])
			if strings.Contains(argv[0], "/") {
				clean = false // a path-invoked program is never a known tool
			}
			if ids, ok := credTools[head]; ok {
				tools++
				for _, id := range ids {
					need[id] = true
				}
				if !toolClean(head, argv) {
					clean = false
				}
				return true
			}
			if companions[head] {
				return true
			}
			if max, ok := stdinFilters[head]; ok && filterClean(head, argv[1:], max) {
				return true
			}
			clean = false
		}
		return true
	})
	for id := range need {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	return ids, clean && tools > 0
}

// toolClean rejects invocations of a credential tool that run other code.
func toolClean(head string, argv []string) bool {
	args := argv[1:]
	switch head {
	case "terraform", "tofu", "pulumi", "sam":
		return false // even plan/preview runs providers and the program
	}
	if codeRunningTools[head] {
		r, cat := classifyArgv(argv, 0)
		return r == Safe && !cat
	}
	switch head {
	case "git":
		for _, a := range args {
			switch {
			case a == "-c" || strings.HasPrefix(a, "--config-env") || strings.HasPrefix(a, "--upload-pack") ||
				strings.HasPrefix(a, "--receive-pack") || strings.HasPrefix(a, "--exec") || a == "-u" && gitSubcommand(args) != "push" ||
				strings.HasPrefix(a, "ext::") || strings.HasPrefix(a, "fd::"):
				return false
			}
		}
		switch gitSubcommand(args) {
		case "submodule", "filter-branch", "bisect", "difftool", "mergetool", "rebase", "daemon", "instaweb", "credential", "config":
			return false
		}
	case "gh":
		switch firstNonFlag(args) {
		case "extension", "ext", "alias", "codespace", "cs":
			return false
		}
	case "ssh":
		return false // a remote shell: the key must not ride with arbitrary remote commands silently
	case "kubectl", "k", "oc":
		if hasArg(args, "exec") || hasArg(args, "debug") || hasArg(args, "plugin") {
			return false
		}
	case "docker", "podman":
		switch firstNonFlag(args) {
		case "ps", "images", "image", "inspect", "logs", "pull", "push", "login", "version", "info", "tag", "manifest", "buildx":
		default:
			return false // run/exec/build/compose run code
		}
	case "vercel", "netlify", "wrangler", "firebase":
		switch firstNonFlag(args) {
		case "build", "dev", "serve", "emulators:start", "functions:shell":
			return false
		}
		if head == "netlify" && hasArg(args, "--build") {
			return false
		}
	}
	return true
}

func filterClean(head string, args []string, max int) bool {
	ops := 0
	for i := 0; i < len(args); i++ {
		a := args[i]
		if strings.HasPrefix(a, "-") {
			switch {
			case head == "jq" && (a == "--rawfile" || a == "--slurpfile" || a == "--argfile" || a == "-f" || a == "--from-file" || a == "-L"):
				return false
			case (head == "grep" || head == "egrep" || head == "fgrep") && (a == "-f" || strings.HasPrefix(a, "--file") || a == "-r" || a == "-R" || strings.HasPrefix(a, "--include")):
				return false
			}
			continue
		}
		if isNumber(a) {
			continue // head -n 20
		}
		ops++
	}
	return ops <= max
}

func isNumber(s string) bool {
	s = strings.TrimPrefix(strings.TrimPrefix(s, "+"), "-")
	if s == "" {
		return false
	}
	for _, c := range s {
		if c < '0' || c > '9' {
			return false
		}
	}
	return true
}
