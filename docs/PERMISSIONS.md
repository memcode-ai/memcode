# Permissions

How memcode decides whether an agent shell command runs, asks, or is refused.
Code: `internal/agent/runtime` (`gateShell`, `gateCommand`, `writegrant.go`,
`authgrant.go`, `permdecision.go`), `internal/agent/permissions` (classification,
capabilities, remembered rules) and `internal/sandbox` (containment).

## The idea

The OS sandbox defines "contained": a contained command can write only the
workspace, temp and caches, and can't read memcode's credentials or other
projects' state. Work that the sandbox already contains doesn't need a judgement
from a model or the user. What the sandbox can't contain (a push, a deploy, a cloud
write, a POST, a container daemon, sudo) still goes to the authorization judge or
the user, with a specific reason.

## Containment (every bash and monitor call)

| | Workspace (normal sessions) | ReadOnly (Read Only, explorers) | Analytical (plan/research) |
|---|---|---|---|
| Writable | root + git common dir of every repo under it (linked worktrees, nested repos), `/tmp`, `$TMPDIR` (canonical; the command's `TMPDIR` points there), toolchain-reported stores, `allow_write` grants | tmp + toolchain stores | the session scratchpad only |
| Write-protected inside | `.git/hooks`, `.git/config`, the root's shell startup files (liftable only by an explicit grant of that path, per command or session) | — | — |
| Network | on | on for Safe commands; **off** for a contained Medium command | off |

Toolchain stores are found by marker file, never a hardcoded home-directory
list: `go.mod` → `go env GOMODCACHE GOCACHE`; `package.json` → `npm config get
cache` (+ `pnpm store path` with `pnpm-lock.yaml`); `Cargo.toml` →
`$CARGO_HOME/registry` and `$CARGO_HOME/git` only (not `credentials.toml`,
`config.toml` or `bin/`); `pyproject.toml` / `requirements*.txt` → `pip cache
dir`. Each is asked once per process (2s timeout). A store that would open a
whole home dir or `/`, or that is, contains or sits inside a credential or
code-running config tree (`~/.ssh`, `~/.aws`, `~/.config`, `~/.docker`,
`~/.kube`, `~/.memcode`, `~/.local/bin`, `~/go/bin`, `~/Library/LaunchAgents`,
…), is ignored. The user cache dirs (`~/Library/Caches`, `~/.cache`) are **not**
blanket-writable: they hold tokens (`~/.cache/huggingface/token`) and app
updater payloads. A tool that writes elsewhere gets the blocked-write hint.

Writable caches are still a persistence surface: an agent can alter files in
the Go module or build cache, or npm's `_npx` installs, that a later
**unsandboxed** build or `npx` reuses without re-verifying them. Before this
change every write was allowed; containment narrows it to these stores.

The shield (all modes): memcode's credentials (`~/.config/memcode`, Claude Code's
and Codex's login files) and other projects' state are unreadable; all of
`~/.memcode` is write-denied except site sources and skills. **This project's
own** transcripts, `state.db` and usage trail are readable, so inspecting them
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
  running it outside the sandbox". The digest pins that one file only, not the
  modules, sourced scripts or binaries it runs.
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

**Network is not contained.** Workspace commands have unrestricted network,
and they can read everything except what the shield hides (memcode's
credentials, Claude Code's and Codex's login files, other projects' memcode
state). So `~/.ssh`, `~/.aws`, cloud CLI tokens and the like are readable by a
contained command. In Auto, a command that is auto-allowed as contained is one
that *static analysis* finds local: curl/wget uploads, `-d @file`,
secret-bearing variables, piped remote code, `ssh`, `scp`/`rsync` to a host are
caught and judged. A program that opens its own socket (a Python or Node
script, a compiled binary) is not. That isn't a new exposure: Auto already ran
Medium commands like these unsandboxed. But "contained" means *filesystem
writes*, not data egress. Read Only and Plan cut the network for non-Safe
commands.

Future network policy (evaluated, not built): (1) read-deny the common
credential dirs for contained commands, and run commands that need them (git
over ssh, cloud CLIs, already judged as external) with them; cheap, it removes
most of what is worth exfiltrating; (2) an egress proxy with a domain
allowlist (Claude Code's model: package registries and git hosts pre-allowed,
other domains judged or asked); proxy-ignoring tools then fail closed; (3) no
network for contained auto-allowed commands, with `allow_network` as a
capability; simplest, but `go mod download` and `npm install` would need the
registries allowlisted. Recommended order: (1), then (2).

Other gaps:
- Containment can break tools that write outside the workspace and toolchain
  stores (Xcode DerivedData, `~/Library/Caches/<tool>`, `~/.gitconfig`, global
  installs, `gh auth`); the blocked-write hint and `allow_write` cover them.
- Writable toolchain caches can be poisoned for later unsandboxed use (above).
