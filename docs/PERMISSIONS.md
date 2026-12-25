# Permissions

How memcode decides whether an agent shell command runs, asks, or is refused.
Code: `internal/agent/runtime` (`gateShell`, `gateCommand`, `writegrant.go`,
`authgrant.go`, `permdecision.go`), `internal/agent/permissions` (classification,
capabilities, remembered rules) and `internal/sandbox` (containment).

## The idea

The OS sandbox defines "contained": a contained command can write only the
workspace, temp and a few verified toolchain stores, can't read stored
credentials or inherit secret environment variables, and can't read memcode's
state for other projects. Work the sandbox already contains doesn't need a
judgement from a model or the user. What the sandbox can't contain (a push, a
deploy, a cloud write, a POST, a container daemon, sudo) still goes to the
authorization judge or the user, with a specific reason. **The sandbox does not
contain the network** (see "Known gaps"): "contained" is about the filesystem
and credentials, not about data leaving the machine.

## Containment (every bash and monitor call)

| | Workspace (normal sessions) | ReadOnly (Read Only, explorers) | Analytical (plan/research) |
|---|---|---|---|
| Writable | root + git common dir of every repo under it (linked worktrees, nested repos), `/tmp`, `$TMPDIR` (canonical; the command's `TMPDIR` points there), memcode's private sandbox cache, toolchain-reported stores, `allow_write` grants | tmp + private cache + toolchain stores | the session scratchpad only |
| Write-protected inside | each git dir's hooks, `config`, `config.worktree` and `commondir` (submodules and worktrees included), linked checkouts' `.git` files, the root's shell startup files (liftable only by an explicit grant of that path, per command or session). Git dirs and the folders above them can't be moved or removed. On Linux, a protected file that doesn't exist yet can't be covered | — | — |
| Stored credentials, agent sockets, secret env vars | hidden unless explicitly granted (below) | hidden, never lifted | hidden, never lifted |
| Network | on | on for Safe commands; **off** for a contained Medium command | off |

`run_tests` and one-shot `diagnostics` use the same OS sandbox and full
credential shield, without Bash credential or write grants. In Read Only
sessions they also deny network access. They report an error rather than run
unwrapped if shielding is disabled, unavailable, or cannot be applied. This
policy does not change resident language-server diagnostics or navigation.

### Caches

Toolchain stores are found by marker file, never a hardcoded home-directory
list. Only stores whose contents the toolchain verifies are shared with the
user's own builds:

| store | shared and writable? | why |
|---|---|---|
| Go module cache (`go env GOMODCACHE`) | yes | modules are checked against `go.sum`/sumdb when downloaded and extracted read-only (0444); `go mod verify` detects tampering |
| npm cache (`npm config get cache`), pnpm store | yes | content-addressed, sha512 integrity checked on every read |
| cargo `$CARGO_HOME/registry`, `$CARGO_HOME/git` | yes (only these; not `credentials.toml`, `config.toml`, `bin/`) | `.crate` checksums are verified on download; extracted sources are **not** re-verified (residual risk) |
| Go build cache | **no**: sandboxed commands get `GOCACHE=<user cache>/memcode-sandbox/go-build` | compiled objects are reused without verification; a shared one could plant code in the user's next unsandboxed build |
| pip cache | **no**: `PIP_CACHE_DIR=<user cache>/memcode-sandbox/pip` | built wheels are reused without hash checks unless `--require-hashes` |

The private cache costs one cold Go build per machine, then it is warm for every
memcode session (this repo, `go build ./...`: 251 s cold, measured while
staticcheck ran alongside, then 10 s warm). Each toolchain is asked once per process (2s
timeout). A store that would open a whole home dir or `/`, or that is, contains
or sits inside a credential or code-running config tree (`~/.ssh`, `~/.aws`,
`~/.config`, `~/.docker`, `~/.kube`, `~/.memcode`, `~/.local/bin`, `~/go/bin`,
`~/Library/LaunchAgents`, …), is ignored. The user cache dirs
(`~/Library/Caches`, `~/.cache`) are **not** blanket-writable: they hold tokens
and app updater payloads. A tool that writes elsewhere gets the blocked-write
hint.

Remaining risk: a sandboxed command can still alter extracted cargo sources, and
`npx`/`npm exec` installs under the npm cache's `_npx` dir, which a later
unsandboxed `npx` may reuse. Before containment every file was writable; now
these are the shared surfaces left.

### Credentials

One catalog (`internal/sandbox/credentials.go`) drives every mechanism: Seatbelt
rules / bubblewrap mounts for files, Seatbelt Unix-socket connection rules or
Linux mounts for agent sockets, and
removal of secret variables from the command's environment (in the wrapper
shell, so the command and all its children start without them).

| class | hidden | stays readable |
|---|---|---|
| `ssh` | `~/.ssh`, `$SSH_AUTH_SOCK`, the macOS launchd agent socket, 1Password/Secretive agent sockets | `known_hosts`, `config`, `*.pub` |
| `gpg` | `~/.gnupg`, `$GNUPGHOME`, and the standard Linux runtime agent directory when present at sandbox startup | — |
| `keychain` | `~/Library/Keychains` (macOS login keychain; HTTPS trust still works) | — |
| `git` | `~/.git-credentials`, `~/.config/git/credentials` | `~/.gitconfig` |
| `github` | `~/.config/gh/hosts.yml`, hub/glab logins, `GH_TOKEN`, `GITHUB_TOKEN` | `~/.config/gh/config.yml` |
| `aws` | `~/.aws`, `AWS_*`, `$AWS_SHARED_CREDENTIALS_FILE` | — |
| `gcloud` | `~/.config/gcloud`, `$GOOGLE_APPLICATION_CREDENTIALS` | — |
| `azure` | `~/.azure`, `AZURE_CLIENT_SECRET` | — |
| `kube` | `~/.kube`, `$KUBECONFIG` | — |
| `docker` | `~/.docker/config.json` | the rest of `~/.docker` (contexts, daemon socket) |
| `huggingface` | `~/.cache/huggingface/token`, `HF_TOKEN` | the model cache |
| `npm`, `pypi`, `cargo`, `registries` | `~/.npmrc`, `~/.yarnrc.yml`, `~/.pypirc`, `pip.conf`, uv/poetry auth, `~/.cargo/credentials*`, gem/composer auth, `~/.m2/settings-security.xml`, their token variables | a project's own `.npmrc`, `pip.conf` in the repo |
| `netrc`, `databases`, `secrets` | `~/.netrc`, `~/.pgpass`, `~/.my.cnf`, `pass`, sops/age keys | — |
| `cloud` | Vercel, Netlify, Fly, Cloudflare, Supabase, Stripe, Firebase, DigitalOcean, Railway, Terraform, Pulumi and Vault logins and tokens | — |
| `ai` | Claude Code, Codex, Gemini and Copilot login files, `~/.claude.json`, provider API key variables | — |
| `memcode` | `~/.config/memcode`, `MEMCODE_CREDENTIALS` | never lifted |
| `env` | any other variable whose name marks a secret (`*_TOKEN`, `*_KEY`, `*SECRET*`, `DATABASE_URL`, …) | `GIT_AUTHOR_*`, `GIT_COMMITTER_*` |

Paths are resolved by the kernel, so symlinks and `..` traversal don't get
around them. memcode itself (its providers, the gateway) runs outside the
sandbox and keeps its credentials. On Linux, socket directories that already
exist when the wrapper is generated are masked as a whole, including later
socket creation. If the GPG runtime directory does not yet exist, this mount
policy cannot hide a directory created on the host later.

**Approving a command does not approve credential access.** Command approval,
remembered rules and Allow All do not lift the shield. Shell classification is
used only to suggest which credential a failed command might need. Nothing is
retried automatically.

For an authenticated step the agent requests `allow_credentials`, naming a
class (`["npm"]`) or a variable (`["env:OPENAI_API_KEY"]`). This is a separate
approval for the command and its children. The user can grant access for one
command or for the session; cancellation clears session grants for future
commands. Grants also expire when the session ends and are never saved as
command rules. In Auto, an active authorization can cover an
explicit request through the judge. Memcode's own credentials cannot be granted.

Test runners, one-shot diagnostics, and resident language servers require
working credential shielding and do not inherit shell grants. Resident
language servers run read-only, without network access. MCP servers and
header helpers are user-configured and may authenticate on purpose: in a
workspace with sandboxing available, they get the base shield, not the full
credential catalog. Agent-authored Python scripts using the MCP bridge use
the full credential catalog.

### The shield

All modes: other projects' memcode state is unreadable; all of `~/.memcode`
is write-denied except site sources and skills. **This project's own**
transcripts, `state.db` and usage trail are readable, so inspecting them
doesn't need `outside_sandbox`.

`MEMCODE_SANDBOX=0` turns all of it off. Nested inside another sandbox, commands
are refused unless an `outside_sandbox` run is approved. With no backend, commands
run unwrapped and nothing counts as contained.

## The gate, in order

1. **Deny rules** (`denyCommands`): a ceiling nothing below can reverse.
2. **Remembered rules** (the permissions file).
3. **Recoverable in-repo `rm`**: treated like an edit.
4. **Contained = allowed (Auto)**: a command that will run wrapped, isn't
   catastrophic, and whose every effect is local (`execLocal`) runs with no judge
   call and no prompt (note: `sandboxed`).
5. **Mode**: Ask prompts for Medium and up; Auto runs Medium unless it has an
   external capability; allow-all runs everything but catastrophic.
6. **Authorization judge** (Auto: Dangerous or external; Ask: removes a prompt
   only with evidence). An `allow` must cite a standing grant or quote the user;
   one that cites nothing is treated as `ask`.
7. **Prompt**, with a reason from the layer that escalated.

Catastrophic commands (force push, `rm -rf` outside the repo, dropping a remote
database, publishing) always prompt unless a *trusted* rule covers them.

**Capabilities** (`permissions.Analyze`, from the same parse and head rules as
the risk class): `execLocal`, `network`, `vcsRemote`, `deploy`, `cloud`,
`privilege`, `pkgPublish`, `database`, `credentials`, `unknown`.

**Read Only** with a working sandbox decides Medium commands deterministically:
local-only ones run under ReadOnly containment with the network cut; others are
refused. The LLM risk check is used only on hosts with no backend. **Plan** runs
in the analytical sandbox: read-only inspection and scratchpad experiments, no
project writes, no network.

## File tools, formatters and saved scripts

`edit_file` and `apply_patch` never write inside a git directory. Formatters run
in the sandbox without network; where there is no sandbox, `prettier` (which
loads the repository's config and plugins) is skipped. A saved script's body
goes through the same gate as a `bash` command.

## Asking for more: `allow_write`

Protected paths: `git push -u`, `git remote add`, `git config`,
`--set-upstream-to` and `--track` need to write the repo's `.git/config`, which
the sandbox protects (a config can set `core.fsmonitor`, `core.hooksPath` or
aliases that later git commands run, unsandboxed). The failure gets a hint
naming the exact file; `allow_write: ["/abs/repo/.git/config"]` asks with that
reason and offers **this command or this session only**, never "don't ask
again". Granting a parent directory never lifts the protection, and granting
the config doesn't open the hooks.


When a command needs one more writable directory, the agent passes
`allow_write: ["~/.gradle"]` and the command **stays sandboxed**. The user sees
"Allow writes to /Users/x/.gradle (stays sandboxed)" with once / this session /
don't ask again (saved as `write:/abs/path`). In Auto, an active standing grant
can cover it through the judge; otherwise it prompts. The whole home directory,
`/` and `~/.memcode` can't be granted.

A contained command that fails because the sandbox blocked a write gets one line
appended to its result: "the sandbox blocked a write to `<path>`; rerun with
`allow_write: ["<dir>"]`". It is never retried automatically.

`outside_sandbox` remains for real needs: a tool that starts its own sandbox
(nested Seatbelt), credentials, or another project's state.

## Remembered rules ("don't ask again")

The permissions file (`~/.memcode/projects/<project>/permissions`) holds one rule
per line:

```
go *                               any go command
/private/tmp/bench/ab.sh *         a path-invoked script, canonical (symlinks resolved)
git archive *                      multi-verb tools key on the subcommand
rm *	trusted                     may also cover catastrophic rm
write:/Users/x/.gradle             a persistent write grant
```

- A command is covered when **every** part that isn't Safe is covered (`a && b
  | c`, subshells, `$(…)`, env prefixes, a leading `cd` are understood). A part
  whose command name is computed (`$(…)`, `$VAR`) is never covered.
- "Don't ask again" saves a rule for every uncovered part, re-matches the
  approved command, and only then confirms: "✓ won't ask again for
  `/private/tmp/bench/ab.sh` (any arguments, this repo, saved)". The card shows
  the same text before you choose.
- **Outside-sandbox approvals are never saved.** "Don't ask again" on an
  `outside_sandbox` run lasts for the session (and covers the same command inside
  the sandbox, which is less power); saved rules never cover an outside run, so
  a `go *` rule can't pre-approve running the suite unconfined, and a new session
  asks again. Reason: an outside run executes code the agent can reach. The
  suite compiles the repo; a script imports, sources or execs files the agent
  can edit. No rule can pin all of that, so authority to run unconfined
  shouldn't outlive the session that granted it.
- Within the session, an approval of a file the agent can rewrite (under a
  writable root, or the script handed to `sh`/`python3`/`node`) is bound to its
  digest: a replaced file re-prompts with "`ab.sh` changed since you approved
  running it outside the sandbox". A matching digest means only that this one
  file's bytes are unchanged. It says nothing about the modules it imports, the
  scripts it sources, the binaries it runs, its inputs or its environment, so it
  is not evidence that the run behaves as it did when approved. That's why the
  approval is limited to the session.
- Outside-sandbox runs get no credential shield, no env scrubbing and no write
  containment: that is what "outside" means, and why each one is a separate,
  explicit decision. Ending the session (or a cancel, for standing grants)
  revokes them.
- For repeated unconfined workloads (the host test suite, benches that start
  memcode and can't nest Seatbelt): in Auto, a standing authorization ("I
  authorize running the host test suite outside the sandbox") lets the judge
  allow each run with no prompt; in Ask, "don't ask again" covers the rest of the
  session. A file rule with `@sha256:` written by hand is still parsed but no
  longer consulted for outside runs.
- Old bare-name rules (`ab.sh *`) keep working for bare invocations.

## Grants

The authorization judge sees the user's current request and **standing grants**:
the user's own words, verified verbatim, plus the plan the user approved
(registered at `/execute`, so apply can run what the plan covers). Workers see
the session's request and grants, never their own task text as "the user", and
a cancel anywhere revokes the grants for every agent.

## SQL

SQL passed to a client (`-c`/`-e`, or positional for `sqlite3`/`duckdb`) is
scanned statement by statement with string literals removed (comments are kept:
MySQL runs `/*! */`).

| SQL | file DB / explicitly local server | server not explicitly local |
|---|---|---|
| `select`, `explain`, `show`, `pragma x`, `.tables`, `.schema` | Safe | Safe |
| writes | Medium | Dangerous |
| `drop`, `truncate`, `delete`/`update` without `where`, `.load`, `.shell` | Dangerous | catastrophic |

A `psql`/`mysql` with no `-h` counts as not explicitly local (it may reach a
remote database through `PGHOST`). A Safe single `sqlite3` call runs with
`-readonly`. This is a keyword scan; anything unrecognized stays Medium.

## Diagnostics

Every decision emits a `permission_decision` note: layer (`deny`, `rule`,
`recoverable`, `sandboxed`, `judge`, `mode`, `prompt`), the matched rule or
grant, why no rule matched, whether the judge ran, risk, capabilities and the
command head only (never arguments). `/context --detail` shows the session's
prompts, judge calls and allows by layer. The judge is metered as purpose
`authorize`; `tools/usagereport` reports its calls, tokens and latency and the
prompts by cause; `tools/permreport` replays recorded sessions through the gate.

## Known gaps

**Network is not contained.** Workspace commands have unrestricted network.
With the credential shield they can no longer read stored credentials or secret
variables, but they can read and send anything else the sandbox lets them read:
the workspace, other files in your home directory outside the catalog,
command output. In Auto, a contained command is auto-allowed only when static
analysis finds every effect local: curl/wget uploads, `-d @file`,
secret-bearing variables, piped remote code, `ssh`, `scp`/`rsync` to a host are
caught and judged. A program that opens its own socket (a Python or Node
script, a compiled binary, a test) is not. So unrestricted network means this
is **not** complete execution containment: an auto-allowed command can still
send workspace data out. Read Only and Plan cut the network for non-Safe
commands.

Future network capability (designed, not built): treat network as a capability
like writes and credentials. (1) Contained auto-allowed commands get no
network by default; (2) an egress proxy gives them the destinations the
workload needs: package registries, the module proxy and the repo's git hosts
pre-allowed, derived from the same toolchain markers; (3) anything else is an
`allow_network: ["host"]` request decided like `allow_write` (judge with a
standing grant in Auto, otherwise a prompt). Tools that ignore the proxy fail
closed. This needs a local proxy process and per-tool proxy configuration; it
is the next permissions change, not part of this release.

Other gaps:
- Containment can break tools that write outside the workspace and toolchain
  stores (Xcode DerivedData, `~/Library/Caches/<tool>`, `~/.gitconfig`, global
  installs, `gh auth`); the blocked-write hint and `allow_write` cover them.
- Shared cargo sources and npm `_npx` installs can be altered for later
  unsandboxed use (see Caches).
- Credential classes are a catalog: a tool storing secrets somewhere new isn't
  covered until it is added. Secret env vars are found by name; a secret in a
  variable with an ordinary name (`FOO=sk-…`) is inherited.
- `~/.gradle/gradle.properties` and `~/.m2/settings.xml` often hold publishing
  credentials but also build settings every build reads, so they stay readable.
- Without a sandbox backend (Linux without bubblewrap) commands run unwrapped:
  no containment, credential shield or env scrubbing.
