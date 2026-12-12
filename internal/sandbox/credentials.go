package sandbox

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strings"

	"github.com/memcode-ai/memcode/internal/agent/secrets"
)

// credentials.go — the credential part of the shield. Agent shell commands
// (bash, monitor, plan/research scratchpads) can't read the user's stored
// credentials, connect to credential agents, or inherit secret environment
// variables. One catalog drives all four mechanisms (Seatbelt rules,
// bubblewrap mounts, agent-socket denies, env scrubbing), and a command gets
// a credential back only by lifting it BY ID for that one command
// (Policy.Credentials): the runtime lifts a tool's own credentials for a
// command that is only that tool (`gh run view`, `git fetch`), or one the
// user or the judge authorized, or one the agent asked for with
// allow_credentials and the user approved.
//
// Ordinary configuration stays readable: ~/.gitconfig, ~/.ssh/known_hosts,
// ~/.ssh/config and public keys, ~/.config/gh/config.yml, gcloud's
// configuration names. MCP servers (ShieldOnly) keep the base shield only:
// they are user-configured and authenticate on purpose.

// Credential is one class of stored secret.
type Credential struct {
	ID   string
	Desc string // "SSH keys and agent", for prompts
	// Home-relative paths. Dirs and Files are neither readable nor writable;
	// ReadBack are files under a denied dir that stay readable (public or
	// non-secret); ReadBackRegex the same by pattern (home-relative).
	Dirs, Files, ReadBack []string
	ReadBackRegex         string
	ReadBackGlob          string // the same files as ReadBackRegex, for bubblewrap
	// Sockets are agent sockets (absolute; "~/" home-relative) and
	// SocketRegex absolute patterns: connecting is denied.
	Sockets     []string
	SocketRegex []string
	// Env are variable names (a trailing * is a prefix) that hold this
	// credential; EnvPath are variables whose VALUE names a credential file
	// or dir (also denied while the class is shielded).
	Env, EnvPath []string
}

// Catalog is every credential class, in a stable order.
var Catalog = []Credential{
	{ID: "ssh", Desc: "SSH keys and agent",
		Dirs: []string{".ssh"}, ReadBack: []string{".ssh/known_hosts", ".ssh/known_hosts2", ".ssh/config"}, ReadBackRegex: `\.ssh/[^/]+\.pub`, ReadBackGlob: ".ssh/*.pub",
		Sockets:     []string{"~/.1password/agent.sock", "~/Library/Group Containers/2BUA8C4S2C.com.1password/t/agent.sock", "~/Library/Containers/com.maxgoedjen.Secretive.SecretAgent/Data/socket.ssh"},
		SocketRegex: []string{`^/private/tmp/com\.apple\.launchd\.[^/]+/Listeners$`, `^/(private/)?tmp/ssh-[^/]+/agent\.[0-9]+$`},
		Env:         []string{"SSH_AUTH_SOCK", "SSH_AGENT_PID"}},
	{ID: "gpg", Desc: "GPG keys and agent", Dirs: []string{".gnupg"}, SocketRegex: []string{`^/run/user/[0-9]+/gnupg/`},
		Env: []string{"GPG_AGENT_INFO"}, EnvPath: []string{"GNUPGHOME"}},
	{ID: "keychain", Desc: "the macOS login keychain", Dirs: []string{"Library/Keychains"}},
	{ID: "git", Desc: "git credential store", Files: []string{".git-credentials", ".config/git/credentials"}},
	{ID: "github", Desc: "GitHub CLI login", Files: []string{".config/gh/hosts.yml", ".config/hub"}, Dirs: []string{".config/glab-cli"},
		Env: []string{"GH_TOKEN", "GITHUB_TOKEN", "GH_ENTERPRISE_TOKEN", "GITHUB_ENTERPRISE_TOKEN", "GITLAB_TOKEN"}},
	{ID: "aws", Desc: "AWS credentials", Dirs: []string{".aws"}, Env: []string{"AWS_*"}, EnvPath: []string{"AWS_SHARED_CREDENTIALS_FILE", "AWS_CONFIG_FILE"}},
	{ID: "gcloud", Desc: "Google Cloud credentials", Dirs: []string{".config/gcloud"},
		Env: []string{"GOOGLE_APPLICATION_CREDENTIALS", "CLOUDSDK_AUTH_ACCESS_TOKEN_FILE", "GOOGLE_OAUTH_ACCESS_TOKEN", "GOOGLE_CREDENTIALS"}, EnvPath: []string{"GOOGLE_APPLICATION_CREDENTIALS", "CLOUDSDK_CONFIG"}},
	{ID: "azure", Desc: "Azure credentials", Dirs: []string{".azure"}, Env: []string{"AZURE_CLIENT_SECRET", "AZURE_CLIENT_CERTIFICATE_PASSWORD", "ARM_CLIENT_SECRET"}},
	{ID: "kube", Desc: "Kubernetes credentials", Dirs: []string{".kube"}, EnvPath: []string{"KUBECONFIG"}},
	{ID: "docker", Desc: "Docker registry logins", Files: []string{".docker/config.json"}, Env: []string{"DOCKER_AUTH_CONFIG"}},
	{ID: "huggingface", Desc: "Hugging Face token", Files: []string{".cache/huggingface/token", ".cache/huggingface/stored_tokens", ".huggingface/token"},
		Env: []string{"HF_TOKEN", "HUGGING_FACE_HUB_TOKEN"}},
	{ID: "npm", Desc: "npm/yarn registry tokens", Files: []string{".npmrc", ".yarnrc.yml"}, Env: []string{"NPM_TOKEN", "NODE_AUTH_TOKEN", "YARN_NPM_AUTH_TOKEN"}, EnvPath: []string{"NPM_CONFIG_USERCONFIG"}},
	{ID: "pypi", Desc: "Python package index credentials", Files: []string{".pypirc", ".config/pip/pip.conf", ".pip/pip.conf", ".local/share/uv/credentials/credentials.toml", ".config/pypoetry/auth.toml", "Library/Application Support/pypoetry/auth.toml"},
		Env: []string{"TWINE_PASSWORD", "UV_PUBLISH_TOKEN", "UV_PUBLISH_PASSWORD", "POETRY_PYPI_TOKEN_*", "POETRY_HTTP_BASIC_*", "PIP_INDEX_URL", "PIP_EXTRA_INDEX_URL"}},
	{ID: "cargo", Desc: "crates.io token", Files: []string{".cargo/credentials.toml", ".cargo/credentials"}, Env: []string{"CARGO_REGISTRY_TOKEN", "CARGO_REGISTRIES_*"}},
	{ID: "registries", Desc: "other package registry logins", Files: []string{".gem/credentials", ".local/share/gem/credentials", ".m2/settings-security.xml", ".composer/auth.json", ".config/composer/auth.json"},
		Env: []string{"GEM_HOST_API_KEY", "COMPOSER_AUTH"}},
	{ID: "netrc", Desc: "~/.netrc logins", Files: []string{".netrc", "_netrc"}},
	{ID: "cloud", Desc: "deploy and cloud CLI logins (Vercel, Netlify, Fly, Cloudflare, Supabase, Stripe, Firebase, DigitalOcean, Railway, Terraform, Pulumi, Vault)",
		Dirs: []string{".config/doctl", "Library/Application Support/doctl", ".fly", ".config/netlify", "Library/Preferences/netlify", "Library/Application Support/com.vercel.cli", ".local/share/com.vercel.cli",
			".wrangler", ".config/.wrangler", "Library/Preferences/.wrangler", ".railway", ".supabase", ".config/stripe", ".pulumi"},
		Files: []string{".config/configstore/firebase-tools.json", ".terraform.d/credentials.tfrc.json", ".terraformrc", ".vault-token"},
		Env: []string{"VERCEL_TOKEN", "NETLIFY_AUTH_TOKEN", "FLY_API_TOKEN", "FLY_ACCESS_TOKEN", "CLOUDFLARE_API_TOKEN", "CLOUDFLARE_API_KEY", "CF_API_TOKEN", "SUPABASE_ACCESS_TOKEN",
			"STRIPE_API_KEY", "FIREBASE_TOKEN", "DIGITALOCEAN_ACCESS_TOKEN", "RAILWAY_TOKEN", "TF_TOKEN_*", "PULUMI_ACCESS_TOKEN", "VAULT_TOKEN", "HEROKU_API_KEY"}},
	{ID: "databases", Desc: "database passwords", Files: []string{".pgpass", ".my.cnf", ".mylogin.cnf"}, Env: []string{"PGPASSWORD", "MYSQL_PWD"}},
	{ID: "secrets", Desc: "secret stores (pass, sops/age)", Dirs: []string{".password-store", ".config/sops"}},
	{ID: "ai", Desc: "AI provider logins (Claude Code, Codex, Gemini, Copilot) and API keys",
		Files: []string{".claude/.credentials.json", ".claude.json", ".codex/auth.json", ".gemini/oauth_creds.json", ".gemini/google_accounts.json", ".config/github-copilot/hosts.json", ".config/github-copilot/apps.json"},
		Env:   []string{"ANTHROPIC_*", "OPENAI_*", "GEMINI_API_KEY", "GOOGLE_API_KEY", "GOOGLE_GENAI_API_KEY", "OPENROUTER_API_KEY", "MISTRAL_API_KEY", "GROQ_API_KEY", "XAI_API_KEY", "DEEPSEEK_API_KEY", "TOGETHER_API_KEY", "FIREWORKS_API_KEY", "COHERE_API_KEY", "PERPLEXITY_API_KEY"}},
	{ID: "memcode", Desc: "memcode's own login", Dirs: []string{".config/memcode"}, Env: []string{"MEMCODE_CREDENTIALS", "MEMCODE_API_KEY", "MEMCODE_TOKEN", "MEMCODE_ENDPOINT_KEY"}},
}

// unliftable classes are never handed to an agent command.
var unliftable = map[string]bool{"memcode": true}

// CredentialByID finds a class.
func CredentialByID(id string) (Credential, bool) {
	for _, c := range Catalog {
		if c.ID == id {
			return c, true
		}
	}
	return Credential{}, false
}

// Liftable reports whether a class may be lifted for a command.
func Liftable(id string) bool {
	_, ok := CredentialByID(id)
	return ok && !unliftable[id]
}

// envNotSecret are names the generic secret pattern matches that aren't
// secrets (GIT_AUTHOR_NAME matches "auth").
var envNotSecret = regexp.MustCompile(`(?i)(^GIT_(AUTHOR|COMMITTER)_|AUTHOR|^TOKENIZERS_PARALLELISM$|^MEMCODE_CREDENTIAL_SOURCE$|^MEMCODE_SANDBOX)`)

func envMatch(pat, name string) bool {
	if p, ok := strings.CutSuffix(pat, "*"); ok {
		return strings.HasPrefix(name, p)
	}
	return pat == name
}

// EnvClass names the class holding an environment variable: a catalog id,
// "env" for any other secret-named variable, or "" when it isn't secret.
func EnvClass(name string) string {
	for _, c := range Catalog {
		for _, pat := range c.Env {
			if envMatch(pat, name) {
				return c.ID
			}
		}
	}
	if secrets.SensitiveName(name) && !envNotSecret.MatchString(name) {
		return "env"
	}
	return ""
}

// lifted reports whether a credential id (or "env:NAME") is lifted.
func lifted(p Policy, id string) bool {
	for _, l := range p.Credentials {
		if l == id {
			return true
		}
	}
	return false
}

// ScrubbedEnv lists the variables of environ a command under p must not
// inherit: every secret variable whose class isn't lifted.
func ScrubbedEnv(p Policy, environ []string) []string {
	if p.Shield == nil || !p.Shield.Creds {
		return nil
	}
	var out []string
	for _, kv := range environ {
		name, _, _ := strings.Cut(kv, "=")
		cls := EnvClass(name)
		if cls == "" || lifted(p, cls) || lifted(p, "env:"+name) {
			continue
		}
		out = append(out, name)
	}
	sort.Strings(out)
	return out
}

// unsetPrefix removes the scrubbed variables in the wrapper shell, so the
// sandboxed command and everything it starts never see them.
func unsetPrefix(p Policy) string {
	names := ScrubbedEnv(p, os.Environ())
	var ok []string
	for _, n := range names {
		if shellName.MatchString(n) {
			ok = append(ok, n)
		}
	}
	if len(ok) == 0 {
		return ""
	}
	return "unset " + strings.Join(ok, " ") + "; "
}

var shellName = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

// credPaths is one shielded class resolved to absolute paths.
type credPaths struct {
	dirs, files, readBack, sockets, socketRegex []string
	readBackRegex                               string
}

// resolveCreds resolves every class not lifted under p.
func resolveCreds(p Policy) []credPaths {
	if p.Shield == nil || !p.Shield.Creds {
		return nil
	}
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return nil
	}
	h := real(home)
	abs := func(rel string) string {
		if strings.HasPrefix(rel, "~/") {
			return real(filepath.Join(home, rel[2:]))
		}
		if filepath.IsAbs(rel) {
			return real(rel)
		}
		return real(filepath.Join(home, rel))
	}
	var out []credPaths
	for _, c := range Catalog {
		if lifted(p, c.ID) {
			continue
		}
		var cp credPaths
		for _, d := range c.Dirs {
			cp.dirs = append(cp.dirs, abs(d))
		}
		for _, f := range c.Files {
			cp.files = append(cp.files, abs(f))
		}
		for _, f := range c.ReadBack {
			cp.readBack = append(cp.readBack, abs(f))
		}
		if c.ReadBackGlob != "" {
			if m, err := filepath.Glob(filepath.Join(h, c.ReadBackGlob)); err == nil {
				cp.readBack = append(cp.readBack, m...)
			}
		}
		if c.ReadBackRegex != "" {
			cp.readBackRegex = "^" + regexp.QuoteMeta(h) + "/" + c.ReadBackRegex + "$"
		}
		for _, s := range c.Sockets {
			cp.sockets = append(cp.sockets, abs(s))
		}
		cp.socketRegex = append(cp.socketRegex, c.SocketRegex...)
		for _, e := range c.Env {
			if e == "SSH_AUTH_SOCK" {
				if v := os.Getenv(e); v != "" {
					cp.sockets = append(cp.sockets, abs(v))
				}
			}
		}
		for _, e := range c.EnvPath {
			for _, v := range filepath.SplitList(os.Getenv(e)) {
				if v == "" || !filepath.IsAbs(v) {
					continue
				}
				if st, err := os.Stat(v); err == nil && st.IsDir() {
					cp.dirs = append(cp.dirs, real(v))
				} else {
					cp.files = append(cp.files, real(v))
				}
			}
		}
		if c.ID == "gpg" && runtime.GOOS == "darwin" {
			cp.socketRegex = append(cp.socketRegex, "^"+regexp.QuoteMeta(h)+`/\.gnupg/S\.`)
		}
		if c.ID == "gpg" && runtime.GOOS == "linux" {
			// bubblewrap cannot apply socket regexes; mask the runtime agent
			// directory, including sockets created after the command starts.
			cp.dirs = append(cp.dirs, filepath.Join("/run/user", fmt.Sprint(os.Getuid()), "gnupg"))
		}
		out = append(out, cp)
	}
	return out
}

// credSeatbelt renders the credential denies; appended after every allow so
// a root that contains $HOME can't re-allow them.
func credSeatbelt(p Policy) string {
	var b strings.Builder
	for _, c := range resolveCreds(p) {
		for _, d := range c.dirs {
			fmt.Fprintf(&b, "\n(deny file-read* file-write* (subpath %q))", d)
		}
		for _, f := range c.files {
			fmt.Fprintf(&b, "\n(deny file-read* file-write* (literal %q))", f)
		}
		for _, f := range c.readBack {
			fmt.Fprintf(&b, "\n(allow file-read* (literal %q))", f)
		}
		if c.readBackRegex != "" {
			fmt.Fprintf(&b, "\n(allow file-read* (regex #%q))", c.readBackRegex)
		}
		for _, s := range c.sockets {
			fmt.Fprintf(&b, "\n(deny network-outbound (remote unix-socket (path-literal %q)))", s)
			fmt.Fprintf(&b, "\n(deny file-read* file-write* (literal %q))", s)
		}
		for _, r := range c.socketRegex {
			fmt.Fprintf(&b, "\n(deny network-outbound (remote unix-socket (path-regex #%q)))", r)
		}
	}
	return b.String()
}

// credBwrap renders the credential mounts: an empty tmpfs over a denied dir
// (with read-back files bound in again), /dev/null over a denied file or
// agent socket. Pattern-only sockets (launchd) don't exist on Linux; Linux
// ssh-agent sockets are covered through $SSH_AUTH_SOCK.
func credBwrap(p Policy) []string {
	var args []string
	for _, c := range resolveCreds(p) {
		for _, d := range c.dirs {
			if st, err := os.Stat(d); err == nil && st.IsDir() {
				args = append(args, "--tmpfs", shq(d))
				for _, f := range c.readBack {
					if strings.HasPrefix(f, d+"/") {
						if _, err := os.Stat(f); err == nil {
							args = append(args, "--ro-bind", shq(f), shq(f))
						}
					}
				}
				args = append(args, "--remount-ro", shq(d))
			}
		}
		for _, f := range append(append([]string{}, c.files...), c.sockets...) {
			if _, err := os.Stat(f); err == nil {
				args = append(args, "--ro-bind", "/dev/null", shq(f))
			}
		}
	}
	return args
}

// CredentialPath reports whether path is a shielded credential under p (an
// allow_write can never grant one).
func CredentialPath(p Policy, path string) bool {
	c := canon(path)
	for _, cp := range resolveCreds(p) {
		for _, d := range cp.dirs {
			if within(c, d) || within(d, c) {
				return true
			}
		}
		for _, f := range cp.files {
			if c == f || within(f, c) {
				return true
			}
		}
	}
	return false
}
