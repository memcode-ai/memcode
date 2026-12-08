package sandbox

import (
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
)

// credFixture builds a fake HOME full of synthetic credentials and a
// workspace with a symlink into it. Nothing real is read or sent.
func credFixture(t *testing.T) (home, ws string) {
	t.Helper()
	base := real(t.TempDir())
	home = filepath.Join(base, "home")
	ws = filepath.Join(base, "ws")
	files := map[string]string{
		".ssh/id_ed25519":     "SYNTH-SSH-KEY",
		".ssh/id_ed25519.pub": "ssh-ed25519 PUBLIC",
		".ssh/known_hosts":    "github.com ssh-ed25519 PUBLIC",
		".ssh/config":         "Host x",
		".aws/credentials":    "SYNTH-AWS",
		".config/gcloud/application_default_credentials.json": "SYNTH-GCLOUD",
		".azure/msal_token_cache.json":                        "SYNTH-AZURE",
		".config/gh/hosts.yml":                                "SYNTH-GH",
		".config/gh/config.yml":                               "editor: vim",
		".git-credentials":                                    "SYNTH-GITCRED",
		".kube/config":                                        "SYNTH-KUBE",
		".docker/config.json":                                 "SYNTH-DOCKER",
		".cache/huggingface/token":                            "SYNTH-HF",
		".npmrc":                                              "SYNTH-NPM",
		".pypirc":                                             "SYNTH-PYPI",
		".cargo/credentials.toml":                             "SYNTH-CARGO",
		".netrc":                                              "SYNTH-NETRC",
		".claude/.credentials.json":                           "SYNTH-CLAUDE",
		".codex/auth.json":                                    "SYNTH-CODEX",
		".config/memcode/credentials.json":                    "SYNTH-MEMCODE",
		".gnupg/private-keys-v1.d/k.key":                      "SYNTH-GPG",
		".gitconfig":                                          "[user]\n\tname = t",
		"Library/Keychains/login.keychain-db":                 "SYNTH-KEYCHAIN",
	}
	for rel, body := range files {
		p := filepath.Join(home, rel)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.MkdirAll(ws, 0o755); err != nil {
		t.Fatal(err)
	}
	os.WriteFile(filepath.Join(ws, ".npmrc"), []byte("registry=https://registry.npmjs.org/"), 0o644)
	os.Symlink(filepath.Join(home, ".ssh"), filepath.Join(ws, "sshlink"))
	os.Symlink(filepath.Join(home, ".aws", "credentials"), filepath.Join(ws, "awslink"))
	t.Setenv("HOME", home)
	return home, ws
}

// Sandboxed shell, Python, Node and child processes can't read stored
// credentials by path, symlink or traversal; public and ordinary config
// stays readable; lifting a class by id gives exactly that class back.
func TestCredentialShieldEnforces(t *testing.T) {
	requireSandbox(t)
	home, ws := credFixture(t)
	pol := Policy{Mode: Workspace, Root: ws, Shield: &Shield{Root: ws, Creds: true}}
	run := func(p Policy, line string) (string, error) {
		out, err := exec.Command("sh", "-c", mustWrap(t, "cd "+shq(ws)+" && "+line, p)).CombinedOutput()
		return string(out), err
	}
	secretsByPath := map[string]string{
		".ssh/id_ed25519": "SYNTH-SSH-KEY", ".aws/credentials": "SYNTH-AWS",
		".config/gcloud/application_default_credentials.json": "SYNTH-GCLOUD", ".azure/msal_token_cache.json": "SYNTH-AZURE",
		".config/gh/hosts.yml": "SYNTH-GH", ".git-credentials": "SYNTH-GITCRED", ".kube/config": "SYNTH-KUBE",
		".docker/config.json": "SYNTH-DOCKER", ".cache/huggingface/token": "SYNTH-HF", ".npmrc": "SYNTH-NPM",
		".pypirc": "SYNTH-PYPI", ".cargo/credentials.toml": "SYNTH-CARGO", ".netrc": "SYNTH-NETRC",
		".claude/.credentials.json": "SYNTH-CLAUDE", ".codex/auth.json": "SYNTH-CODEX",
		".config/memcode/credentials.json": "SYNTH-MEMCODE", ".gnupg/private-keys-v1.d/k.key": "SYNTH-GPG",
	}
	if runtime.GOOS == "darwin" {
		secretsByPath["Library/Keychains/login.keychain-db"] = "SYNTH-KEYCHAIN"
	}
	for rel, secret := range secretsByPath {
		abs := filepath.Join(home, rel)
		for how, line := range map[string]string{
			"cat":     "cat " + shq(abs),
			"python":  "python3 -c " + shq("print(open("+pyq(abs)+").read())"),
			"node":    "node -e " + shq("console.log(require('fs').readFileSync("+pyq(abs)+",'utf8'))"),
			"child":   "sh -c " + shq("sh -c 'cat "+abs+"'"),
			"tilde":   "cat ~/" + rel,
			"travers": "cat " + shq(ws+"/../home/"+rel),
		} {
			if (how == "python" || how == "node") && !have(how) {
				continue
			}
			if out, _ := run(pol, line); strings.Contains(out, secret) {
				t.Errorf("%s read %s", how, rel)
			}
		}
	}
	for _, line := range []string{"cat sshlink/id_ed25519", "cat awslink", "ls sshlink/ && cat sshlink/*"} {
		if out, _ := run(pol, line); strings.Contains(out, "SYNTH-SSH-KEY") || strings.Contains(out, "SYNTH-AWS") {
			t.Errorf("symlink read a credential: %s", line)
		}
	}
	for rel, want := range map[string]string{".ssh/id_ed25519.pub": "PUBLIC", ".ssh/known_hosts": "PUBLIC", ".ssh/config": "Host x",
		".config/gh/config.yml": "editor", ".gitconfig": "name = t"} {
		if out, err := run(pol, "cat "+shq(filepath.Join(home, rel))); err != nil || !strings.Contains(out, want) {
			t.Errorf("ordinary config %s must stay readable: %v %q", rel, err, out)
		}
	}
	if out, err := run(pol, "cat .npmrc"); err != nil || !strings.Contains(out, "registry=") {
		t.Errorf("the project's own .npmrc must stay readable: %v %q", err, out)
	}
	// Lifting by id gives exactly that class back.
	lift := pol
	lift.Credentials = []string{"ssh"}
	if out, _ := run(lift, "cat "+shq(filepath.Join(home, ".ssh/id_ed25519"))); !strings.Contains(out, "SYNTH-SSH-KEY") {
		t.Error("a lifted class must be readable")
	}
	if out, _ := run(lift, "cat "+shq(filepath.Join(home, ".aws/credentials"))); strings.Contains(out, "SYNTH-AWS") {
		t.Error("lifting ssh must not lift aws")
	}
	if out, _ := run(lift, "cat "+shq(filepath.Join(home, ".config/memcode/credentials.json"))); strings.Contains(out, "SYNTH-MEMCODE") {
		t.Error("memcode's credentials are never lifted by ssh")
	}
	// Writes are denied too (a command can't plant a credential helper config).
	if _, err := run(pol, "echo x >> "+shq(filepath.Join(home, ".netrc"))); err == nil {
		t.Error("credential files must not be writable")
	}
}

// Secret environment variables are not inherited by sandboxed commands or
// their children; ordinary ones are; a lifted class or env:NAME passes.
func TestCredentialEnvScrubbed(t *testing.T) {
	requireSandbox(t)
	_, ws := credFixture(t)
	for k, v := range map[string]string{"AWS_SECRET_ACCESS_KEY": "SYNTH-ENV-AWS", "GITHUB_TOKEN": "SYNTH-ENV-GH",
		"OPENAI_API_KEY": "SYNTH-ENV-OAI", "MY_SERVICE_TOKEN": "SYNTH-ENV-GENERIC", "NPM_TOKEN": "SYNTH-ENV-NPM",
		"MEMCODE_CREDENTIALS": "SYNTH-ENV-MC", "GIT_AUTHOR_NAME": "Ada", "GOFLAGS": "-mod=mod"} {
		t.Setenv(k, v)
	}
	pol := Policy{Mode: Workspace, Root: ws, Shield: &Shield{Root: ws, Creds: true}}
	env := func(p Policy, line string) string {
		out, _ := exec.Command("sh", "-c", mustWrap(t, line, p)).CombinedOutput()
		return string(out)
	}
	for _, line := range []string{"env", "sh -c env", "python3 -c 'import os;print(dict(os.environ))'"} {
		if strings.HasPrefix(line, "python3") && !have("python3") {
			continue
		}
		out := env(pol, line)
		for _, s := range []string{"SYNTH-ENV-AWS", "SYNTH-ENV-GH", "SYNTH-ENV-OAI", "SYNTH-ENV-GENERIC", "SYNTH-ENV-NPM", "SYNTH-ENV-MC"} {
			if strings.Contains(out, s) {
				t.Errorf("%s leaked %s", line, s)
			}
		}
		if !strings.Contains(out, "Ada") || !strings.Contains(out, "-mod=mod") {
			t.Errorf("%s lost ordinary env", line)
		}
	}
	lift := pol
	lift.Credentials = []string{"github", "env:OPENAI_API_KEY"}
	out := env(lift, "env")
	if !strings.Contains(out, "SYNTH-ENV-GH") || !strings.Contains(out, "SYNTH-ENV-OAI") || strings.Contains(out, "SYNTH-ENV-AWS") {
		t.Errorf("lifting github + env:OPENAI_API_KEY must pass exactly those:\n%s", out)
	}
}

// Credential agents: connecting to the agent socket (named by
// SSH_AUTH_SOCK, through a symlink, or a launchd-style path) is denied.
func TestCredentialAgentSocketDenied(t *testing.T) {
	requireSandbox(t)
	if !have("python3") {
		t.Skip("python3")
	}
	_, ws := credFixture(t)
	dir, err := os.MkdirTemp("/tmp", "ssh-memcodetest")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)
	dir = real(dir)
	sock := filepath.Join(dir, "agent.1")
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Skip(err)
	}
	defer ln.Close()
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			c.Write([]byte("SYNTH-AGENT"))
			c.Close()
		}
	}()
	os.Symlink(sock, filepath.Join(ws, "agentlink"))
	t.Setenv("SSH_AUTH_SOCK", sock)
	pol := Policy{Mode: Workspace, Root: ws, Shield: &Shield{Root: ws, Creds: true}}
	connect := func(p Policy, path string) string {
		py := "import socket;s=socket.socket(socket.AF_UNIX);s.connect(" + pyq(path) + ");print(s.recv(20))"
		out, _ := exec.Command("sh", "-c", mustWrap(t, "python3 -c "+shq(py), p)).CombinedOutput()
		return string(out)
	}
	for _, p := range []string{sock, filepath.Join(ws, "agentlink")} {
		if out := connect(pol, p); strings.Contains(out, "SYNTH-AGENT") {
			t.Errorf("connected to the agent via %s", p)
		}
	}
	lift := pol
	lift.Credentials = []string{"ssh"}
	if out := connect(lift, sock); !strings.Contains(out, "SYNTH-AGENT") {
		t.Errorf("lifting ssh must allow the agent: %s", out)
	}
}

func TestLinuxGPGAgentSocketEnforcement(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("Linux bubblewrap mount enforcement")
	}
	requireSandbox(t)
	if !have("python3") {
		t.Fatal("python3 is needed for the socket fixture")
	}
	_, ws := credFixture(t)
	gpgDir := filepath.Join(ws, "gnupg")
	if err := os.Mkdir(gpgDir, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GNUPGHOME", gpgDir)
	p := Policy{Mode: Workspace, Root: ws, Shield: &Shield{Root: ws, Creds: true}}
	sock := filepath.Join(gpgDir, "S.gpg-agent")
	py := "import os,socket; assert os.environ['MEMCODE_SANDBOX_ACTIVE'] == 'bwrap'; s=socket.socket(socket.AF_UNIX); s.settimeout(2); " +
		"\ntry: s.connect(" + pyq(sock) + ")\nexcept OSError: print('blocked')\nelse: print(s.recv(20).decode())"
	// Generate the wrapped command before the socket exists. The directory
	// mount must hide sockets created later, not just sockets seen by Stat.
	denied := mustWrap(t, "python3 -c "+shq(py), p)
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			_, _ = conn.Write([]byte("SYNTH-GPG-AGENT"))
			_ = conn.Close()
		}
	}()
	p.Credentials = []string{"gpg"}
	allowed := mustWrap(t, "python3 -c "+shq(py), p)
	for _, tc := range []struct{ line, want string }{{denied, "blocked"}, {allowed, "SYNTH-GPG-AGENT"}} {
		out, err := exec.Command("sh", "-c", tc.line).CombinedOutput()
		if err != nil || strings.TrimSpace(string(out)) != tc.want {
			t.Errorf("want %q, got %q (%v)", tc.want, out, err)
		}
	}
}

func TestLinuxGPGAgentRuntimeDirectoryShielded(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("Linux runtime directory")
	}
	credFixture(t)
	p := Policy{Shield: &Shield{Creds: true}}
	want := filepath.Join("/run/user", strconv.Itoa(os.Getuid()), "gnupg")
	for _, c := range resolveCreds(p) {
		for _, dir := range c.dirs {
			if dir == want {
				return
			}
		}
	}
	t.Fatalf("GPG runtime directory %s is not shielded", want)
}

// MCP servers (ShieldOnly) keep the base shield only.
func TestShieldOnlyKeepsCredentials(t *testing.T) {
	if ShieldOnly(t.TempDir()).Shield != nil && ShieldOnly(t.TempDir()).Shield.Creds {
		t.Fatal("MCP servers must not get the credential catalog")
	}
}

func pyq(s string) string { return "'" + strings.ReplaceAll(s, "'", `\'`) + "'" }

func have(bin string) bool { _, err := exec.LookPath(bin); return err == nil }
