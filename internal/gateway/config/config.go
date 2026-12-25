// Package config is the gateway's self-hosted configuration, split the way
// memcode already splits everything (and the way Hermes does): secrets — the bot
// tokens — live in the global .env (written by `memcode gateway setup`, never
// hand-set), and NON-secret settings live here in gateway.yaml. Both sit in the
// global memcode config dir (per machine, not per project). This file names the
// secret env keys and models the YAML so one place owns the whole shape.
package config

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	yaml "go.yaml.in/yaml/v4"

	"github.com/memcode-ai/memcode/internal/atomicfile"
	"github.com/memcode-ai/memcode/internal/statedir"
)

// Secret env keys. These live in the global .env (provider.GlobalEnvPath), NOT
// in gateway.yaml — a bot token is a secret, and secrets belong in .env. The
// names are each platform's OWN conventional variable (no memcode prefix), so a
// user can paste the value straight from the platform's docs and so a config
// imported from another gateway (Hermes, OpenClaw) drops in unchanged. Only
// memcode's own infra (MEMCODE_API_TOKEN, …) carries the project prefix.
const (
	EnvTelegramToken  = "TELEGRAM_BOT_TOKEN"
	EnvDiscordToken   = "DISCORD_BOT_TOKEN"
	EnvSlackAppToken  = "SLACK_APP_TOKEN"
	EnvSlackBotToken  = "SLACK_BOT_TOKEN"
	EnvGitHubSecret   = "GITHUB_WEBHOOK_SECRET"
	EnvWhatsAppToken  = "WHATSAPP_ACCESS_TOKEN"
	EnvWhatsAppVerify = "WHATSAPP_VERIFY_TOKEN"
	EnvWhatsAppSecret = "WHATSAPP_APP_SECRET" // Meta app secret — signs inbound POSTs
	// Email: a DEDICATED mailbox the agent answers (app password for Gmail/
	// Outlook), never your personal inbox. Hosts may carry :port (defaults
	// 993 IMAP-SSL / 587 SMTP-STARTTLS).
	EnvEmailAddress  = "EMAIL_ADDRESS"
	EnvEmailPassword = "EMAIL_PASSWORD"
	EnvEmailIMAPHost = "EMAIL_IMAP_HOST"
	EnvEmailSMTPHost = "EMAIL_SMTP_HOST"
	// Signal: a signal-cli daemon in native HTTP mode owns the account (linked
	// device via `signal-cli link`; use a dedicated number). The URL points at
	// that daemon; the number is our own account (loop prevention).
	EnvSignalNumber = "SIGNAL_NUMBER"
	EnvSignalCLIURL = "SIGNAL_CLI_URL" // optional; default http://127.0.0.1:8080
	// Matrix: any homeserver, access-token login. Plain rooms only (no E2EE).
	EnvMatrixHomeserver = "MATRIX_HOMESERVER"
	EnvMatrixToken      = "MATRIX_ACCESS_TOKEN"
	// Mattermost: self-hosted server URL + a bot (or personal) access token.
	EnvMattermostURL   = "MATTERMOST_URL"
	EnvMattermostToken = "MATTERMOST_TOKEN"
	// SMS via Twilio. The webhook URL (signature input) is non-secret config:
	// channels.sms.webhook_url in gateway.yaml.
	EnvTwilioAccountSID = "TWILIO_ACCOUNT_SID"
	EnvTwilioAuthToken  = "TWILIO_AUTH_TOKEN"
	EnvTwilioFromNumber = "TWILIO_FROM_NUMBER"
	// Microsoft Teams (Bot Framework / Azure bot registration).
	EnvTeamsAppID       = "TEAMS_APP_ID"
	EnvTeamsAppPassword = "TEAMS_APP_PASSWORD"
	EnvTeamsTenantID    = "TEAMS_TENANT_ID"
	// Google Chat: path to the app's service-account JSON key. The verification
	// audience (project number) is non-secret: channels.googlechat.audience.
	EnvGoogleChatSAKey = "GOOGLE_CHAT_SA_KEY"
)

// Settings is the NON-secret gateway configuration (gateway.yaml). A channel's
// presence is decided by its secret in .env (see EnabledChannels); the per-channel
// blocks under Channels carry the non-secret knobs and the access list. The shape
// mirrors what Hermes and OpenClaw use (a channels.<name> object), so a config can
// be imported from either with a direct field mapping.
type Settings struct {
	// AllowAll disables the per-channel allow-list entirely — anyone who can reach
	// a channel may drive the agent. Defaults false: the gateway is default-deny,
	// so an unconfigured channel answers no one until you add yourself.
	AllowAll  bool               `yaml:"allow_all,omitempty"`
	Webhook   Webhook            `yaml:"webhook,omitempty"`
	Channels  map[string]Channel `yaml:"channels,omitempty"`
	Schedules []Schedule         `yaml:"schedules,omitempty"`
	// Projects is the registry of working directories the gateway may execute
	// against (added with `memcode project add`). A remote message may select
	// among these; it can never manufacture an arbitrary filesystem root.
	Projects map[string]Project `yaml:"projects,omitempty"`
	// DefaultProject is the project id the gateway executes against when a task
	// carries no explicit project (all of them, until conversations land).
	DefaultProject string `yaml:"default_project,omitempty"`
	// Agents is the registry of durable agents (internally Agent) — an
	// assistant identity with its own home (memory/skills/instructions), distinct
	// from any project. A channel binds to one by name (Channel.Agent).
	Agents map[string]Agent `yaml:"agents,omitempty"`
	// AuthorizedRuntimes records which execution backends the user has allowed
	// autonomous tasks to use, and how far each permission reaches. A credential
	// discovered on the machine grants nothing until it appears here: the user
	// signed into that other tool, not into a scheduler that spends their quota
	// while they sleep. Shaped as runtimes.Grant; kept here because gateway.yaml
	// is the machine's configuration and this is machine-scoped permission.
	AuthorizedRuntimes []RuntimeGrant `yaml:"authorized_runtimes,omitempty"`
	// Voice configures speech-to-text for inbound voice notes and text-to-speech
	// for voice replies. Both are OFF until configured: nothing picks a
	// provider or model from whichever key happens to be exported.
	Voice Voice `yaml:"voice,omitempty"`
}

// Voice is the explicit speech configuration.
type Voice struct {
	Transcribe SpeechModel `yaml:"transcribe,omitempty"`
	Speak      SpeechModel `yaml:"speak,omitempty"`
}

// SpeechModel names exactly one provider and model (and, for speech, the
// voice). The provider's credential is its standard key (OPENAI_API_KEY /
// GEMINI_API_KEY); a missing key or a failing model is an error, never a
// switch to another provider or model.
type SpeechModel struct {
	Provider string `yaml:"provider,omitempty"` // "openai" | "gemini" (transcribe only)
	Model    string `yaml:"model,omitempty"`    // e.g. "gpt-4o-mini-transcribe", "gemini-2.5-flash", "gpt-4o-mini-tts"
	Voice    string `yaml:"voice,omitempty"`    // speech only, e.g. "alloy"
}

// Configured reports whether both a provider and a model are named.
func (m SpeechModel) Configured() bool {
	return strings.TrimSpace(m.Provider) != "" && strings.TrimSpace(m.Model) != ""
}

// RuntimeGrant mirrors runtimes.Grant on disk. Duplicated rather than imported
// so the config package stays free of a dependency on the runtime registry.
type RuntimeGrant struct {
	ID        string `yaml:"id"`
	Runtime   string `yaml:"runtime"`
	Scope     string `yaml:"scope"`
	Task      string `yaml:"task,omitempty"`
	Run       string `yaml:"run,omitempty"`
	GrantedAt string `yaml:"granted_at"`
	Revoked   bool   `yaml:"revoked,omitempty"`
}

// Agent is a durable agent identity: a home directory (~/.memcode/agents/<id>)
// holding its own memory.md, MEMCODE.md, and skills, plus a coarse type. It is NOT
// a project and NOT the `memcode run` CLI command — the agent's context is
// composed and handed to the coding engine as generic supplemental context.
type Agent struct {
	// LegacyKind captures a removed `kind:` field so an old config fails LOUDLY
	// instead of silently. `kind: personal` used to mean "this agent runs on its
	// own"; autonomy is now an explicit setting. YAML ignores unknown fields, so
	// without this the agent would quietly load as an ordinary one — still
	// configured, apparently fine, and never waking again. Validate rejects it
	// with the one-line fix. Never read this for behavior.
	LegacyKind string `yaml:"kind,omitempty"`
	// Objective is the durable outcome this agent works toward — the thing it
	// is still pursuing between conversations. Empty for an ordinary
	// conversational agent.
	//
	// Objective and Autonomous are deliberately ORTHOGONAL, because they answer
	// different questions and conflating them was the original design mistake:
	//   - Objective  — what am I trying to accomplish?
	//   - Autonomous — may I act on it without being prompted?
	// An agent may hold an objective you only ever work on together (wakes on
	// demand, never on its own), and an agent may run unattended on a schedule
	// with no standing objective at all (see Autonomous).
	Objective string `yaml:"objective,omitempty"`
	// Autonomous marks this agent as permitted to run with nobody watching. It
	// gates GOVERNANCE, not capability: an unattended run requires an approved
	// delegation policy, journals its consequential actions, and suspends
	// durably on a question instead of prompting a human who isn't there.
	//
	// This is what a plain cron-fired agent has always been missing — it runs
	// unattended today with none of those protections — so the flag applies to
	// any run of the agent, with or without an Objective.
	Autonomous bool `yaml:"autonomous,omitempty"`
	// Browser selects the backend for this agent's browser tools: "ephemeral"
	// (default) launches a fresh, logged-out profile; "existing_chrome"
	// attaches to the user's own already-running, already-signed-in Chrome
	// through the gateway-owned broker. An agent acting on the user's behalf
	// across their real accounts needs the latter; see internal/browser/broker.
	Browser string `yaml:"browser,omitempty"`
	// Paused stops future unattended wakes without deleting anything. On-demand
	// runs still work.
	Paused bool `yaml:"paused,omitempty"`
	// Model pins the model that drives this agent (a catalog label, e.g.
	// "sonnet"). Empty = the user's selected model (/model); with no selection
	// an unattended run refuses — nothing picks a model for it. Wherever the
	// agent answers — any channel, any schedule — this is the model that serves it.
	Model string `yaml:"model,omitempty"`
	// Source names the credential source that serves Model ("claude-sub",
	// "codex", "ownkey:openai", "gateway", …). Empty = the one source that can
	// serve it; several is an error, never a preference order.
	Source string `yaml:"source,omitempty"`
	// Reasoning pins the agent's thinking effort: "off", "medium", or "high".
	// Empty = per-turn automatic (the engine judges each turn's depth).
	Reasoning string `yaml:"reasoning,omitempty"`
	// Toolsets restricts the agent to these toolsets/tools (empty = all);
	// DisabledToolsets removes toolsets/tools, and deny wins. Names are
	// documented at memcode.ai/docs/agents/tools. The risk gate on dangerous
	// commands applies regardless — policy shapes the toolbox, it never
	// loosens safety.
	Toolsets         []string `yaml:"toolsets,omitempty"`
	DisabledToolsets []string `yaml:"disabled_toolsets,omitempty"`
}

// Project is a registered working directory. Path is the configured location;
// the AUTHORITY is its canonicalized form (see ResolveProject), resolved at use
// time so a symlink swap can't redirect execution. Registration (is this path
// runnable at all?) is deliberately distinct from authorization (may THIS
// surface run against it?): by default every allow-listed gateway principal may
// execute against every enabled project, and channels.<name>.projects narrows
// that to a per-channel set (see ProjectAllowed) — the right grain for a shared
// group channel. A finer per-principal policy is a later primitive.
type Project struct {
	Path    string `yaml:"path"`
	Enabled bool   `yaml:"enabled"`
}

// ResolveProject resolves a registered project id to its canonical filesystem
// root, enforcing the registration boundary: only a registered + enabled project
// resolves, and the returned root — not the raw config string — is the authority
// a task executes against.
func (s Settings) ResolveProject(id string) (string, error) {
	p, ok := s.Projects[id]
	if !ok {
		return "", fmt.Errorf("unknown project %q — register it with `memcode project add`", id)
	}
	if !p.Enabled {
		return "", fmt.Errorf("project %q is disabled", id)
	}
	root, err := CanonicalRoot(p.Path)
	if err != nil {
		return "", fmt.Errorf("project %q: %w", id, err)
	}
	return root, nil
}

// CanonicalRoot expands a leading ~ and resolves path to an absolute,
// symlink-free directory. The resolved directory is the execution authority — a
// task's root must equal it, so registration alone can't be tricked by a symlink
// into executing elsewhere.
func CanonicalRoot(path string) (string, error) {
	if path == "" {
		return "", fmt.Errorf("empty path")
	}
	if path == "~" || strings.HasPrefix(path, "~/") {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", err
		}
		path = filepath.Join(home, strings.TrimPrefix(path, "~"))
	}
	abs, err := filepath.Abs(path)
	if err != nil {
		return "", err
	}
	resolved, err := filepath.EvalSymlinks(abs)
	if err != nil {
		return "", fmt.Errorf("resolving %s: %w", abs, err)
	}
	info, err := os.Stat(resolved)
	if err != nil {
		return "", err
	}
	if !info.IsDir() {
		return "", fmt.Errorf("%s is not a directory", resolved)
	}
	return resolved, nil
}

// Schedule is a time-triggered task: the gateway runs Task on the given cadence
// and posts the result to DeliverTo ("<channel>:<conversation>", e.g.
// "telegram:123456"). Set exactly one of Every (a Go duration like "24h" or
// "30m"), Cron (a 5-field cron expression like "0 9 * * 1-5"), or At (an
// RFC3339 timestamp for a one-shot run; the gateway removes the entry after it
// fires). Disabled pauses a schedule without deleting it. This is what turns
// the gateway from purely reactive into autonomous.
type Schedule struct {
	Name  string `yaml:"name"`
	Every string `yaml:"every,omitempty"`
	Cron  string `yaml:"cron,omitempty"`
	At    string `yaml:"at,omitempty"`
	// TZ evaluates Cron in a named zone ("America/Los_Angeles"); empty = local.
	TZ        string `yaml:"tz,omitempty"`
	Task      string `yaml:"task"`
	DeliverTo string `yaml:"deliver_to"`
	// Agent runs this task as a specific agent — which also decides the model
	// when that agent pins one. Empty = the conversation's current agent.
	Agent    string `yaml:"agent,omitempty"`
	Disabled bool   `yaml:"disabled,omitempty"`
}

// Webhook is the inbound HTTP listener shared by GitHub/WhatsApp. Defaults to
// ":8787" when a webhook-using channel is enabled but no address is set.
type Webhook struct {
	Addr string `yaml:"addr,omitempty"`
}

// Channel is a channel's non-secret configuration.
type Channel struct {
	// AllowFrom is the set of stable user ids permitted to drive the agent through
	// this channel; "*" allows anyone on the channel. Empty means no one is
	// allowed (unless the global AllowAll is set). Use stable ids, not @handles —
	// authorization is on ids. Secrets never live here; bot tokens are in the .env.
	AllowFrom []string `yaml:"allow_from,omitempty"`
	// RespondToAll makes the bot act on every message in a group/channel it can
	// see. Default false: in a group the bot only acts when it is mentioned, so it
	// doesn't spawn a paid agent job for ordinary chatter. Direct messages always
	// trigger regardless of this setting.
	RespondToAll bool `yaml:"respond_to_all,omitempty"`
	// Tier is DELETED. It routed a channel's agent runs to a stronger model
	// tier ("strong" | "frontier"), with empty meaning automatic routing. Channel
	// runs use the pinned model like every other turn; a per-channel MODEL is the
	// honest replacement if this is ever wanted back, not a tier.
	// Agent binds this channel to an agent by id (see Settings.Agents). Empty
	// means the gateway's plain default (no agent context layered on).
	Agent string `yaml:"agent,omitempty"`
	// Projects narrows which registered projects this channel may execute
	// against (/project and the default). Empty means every enabled project —
	// fine for a solo operator, too coarse for a shared group channel: list the
	// project ids a channel is for, and /project can't point it anywhere else.
	Projects []string `yaml:"projects,omitempty"`
	// ReplyTo (GitHub) routes an autonomous result to a chat conversation, e.g.
	// "telegram:123456".
	ReplyTo string `yaml:"reply_to,omitempty"`
	// PhoneNumberID (WhatsApp) is the non-secret Cloud API sender id.
	PhoneNumberID string `yaml:"phone_number_id,omitempty"`
	// Active (WhatsApp) gates the adapter: it stays inert (built but not mounted)
	// until the Meta business is verified and the operator flips this to true —
	// verification is an external account state the gateway can't detect.
	Active bool `yaml:"active,omitempty"`
	// Poll (email) is the mailbox poll cadence as a Go duration ("15s", "1m").
	// Empty uses the adapter default.
	Poll string `yaml:"poll,omitempty"`
	// AuthServID (email) is the authserv-id your mailbox provider writes in
	// Authentication-Results. Empty derives it from the IMAP host; set it when
	// mail from allowed senders is refused and the log names your provider.
	AuthServID string `yaml:"auth_serv_id,omitempty"`
	// WebhookURL (sms) is the EXACT public URL Twilio posts to — the signature
	// input, which a proxied server can't reliably reconstruct. Without it the
	// SMS webhook rejects everything (fail closed).
	WebhookURL string `yaml:"webhook_url,omitempty"`
	// Audience (googlechat) is the app's project number — the JWT audience
	// inbound Chat events are verified against.
	Audience string `yaml:"audience,omitempty"`
	// Pairing controls whether an unknown DIRECT sender is answered with a
	// one-time pairing code. Unset uses the channel-kind default: on for the
	// chat channels (a DM to a bot is an intentional approach), OFF for email —
	// a watched mailbox can be a personal inbox, and auto-replying codes to
	// every stranger's mail from it would be an auto-responder nobody asked
	// for. Set true/false to override either way.
	Pairing *bool `yaml:"pairing,omitempty"`
	// VoiceReplies controls synthesized speech replies on channels that can
	// carry voice notes (Telegram, WhatsApp, Signal, Discord, Matrix):
	// "off" (default — voice output costs money and speaks replies aloud, so
	// it is a deliberate opt-in), "in_kind" (a voice note in gets a voice
	// reply out), or "always". The full text reply is always sent too.
	VoiceReplies string `yaml:"voice_replies,omitempty"`
}

// Get returns the settings for a channel (a zero Channel if unset), so callers
// don't repeat nil-map/missing-key handling.
func (s Settings) Get(name string) Channel {
	return s.Channels[name]
}

// PairingEnabled reports whether an unknown direct sender on channel gets a
// pairing code. An explicit channels.<name>.pairing wins; the default is on
// for every channel except email (see Channel.Pairing).
func (s Settings) PairingEnabled(channel string) bool {
	if p := s.Get(channel).Pairing; p != nil {
		return *p
	}
	return channel != "email"
}

// Allowed reports whether principal may drive the agent through channel. It is
// default-deny: only the global AllowAll, an explicit "*", or an exact principal
// match grants access.
func (s Settings) Allowed(channel, principal string) bool {
	if s.AllowAll {
		return true
	}
	for _, p := range s.Channels[channel].AllowFrom {
		if p == "*" || p == principal {
			return true
		}
	}
	return false
}

// ProjectAllowed reports whether channel may execute against project id. An
// empty channels.<name>.projects list allows every registered project (the
// registry itself is still the boundary — see ResolveProject); a non-empty list
// is exhaustive for that channel.
func (s Settings) ProjectAllowed(channel, project string) bool {
	allowed := s.Channels[channel].Projects
	if len(allowed) == 0 {
		return true
	}
	for _, id := range allowed {
		if id == project {
			return true
		}
	}
	return false
}

// Dir returns the global memcode config directory: $XDG_CONFIG_HOME/memcode or
// ~/.config/memcode. Per machine, not per project — the home for gateway.yaml,
// the global .env, and the gateway's OWN operational state (durable inbox,
// singleton lock, event log). A gateway therefore never writes its operational
// state into a repo's .memcode.
func Dir() (string, error) {
	dir := os.Getenv("XDG_CONFIG_HOME")
	if dir == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", fmt.Errorf("no home directory: %w", err)
		}
		dir = filepath.Join(home, ".config")
	}
	return filepath.Join(dir, "memcode"), nil
}

// Path returns the gateway settings file inside Dir():
// $XDG_CONFIG_HOME/memcode/gateway.yaml or ~/.config/memcode/gateway.yaml.
func Path() (string, error) {
	dir, err := Dir()
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, "gateway.yaml"), nil
}

// ContextPath is where the gateway writes a job's composed supplemental context,
// keyed by session id. Global and gateway-owned (never under a repo's .memcode);
// the spawned agent child self-discovers it by session id — so no jobs.Spawn
// signature change is needed to carry per-task context.
func ContextPath(session string) (string, error) {
	dir, err := Dir()
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, "context", session+".json"), nil
}

// MediaDir is the gateway's media spool: downloaded inbound attachments and
// synthesized voice replies, content-addressed (<sha256>.<ext>). Gateway-owned
// and global like the rest of the operational state; pruned with the inbox.
// The spool is the TRUST BOUNDARY for job media: jobs receive spool IDs, never
// paths, and resolve them only inside this directory.
func MediaDir() (string, error) {
	dir, err := Dir()
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, "media"), nil
}

// AgentHome is an agent's state directory: ~/.memcode/agents/<id>, holding its
// own memory.md, MEMCODE.md, and skills. Distinct from the project (the cwd) and
// from user-global ~/.memcode (shared by all agents).
func AgentHome(id string) (string, error) {
	return filepath.Join(statedir.Home(), "agents", id), nil
}

// Load reads gateway.yaml, returning zero Settings if the file does not exist.
func Load() (Settings, error) {
	p, err := Path()
	if err != nil {
		return Settings{}, err
	}
	b, err := os.ReadFile(p)
	if errors.Is(err, os.ErrNotExist) {
		return Settings{}, nil
	}
	if err != nil {
		return Settings{}, err
	}
	var s Settings
	if err := yaml.Unmarshal(b, &s); err != nil {
		return Settings{}, fmt.Errorf("parsing %s: %w", p, err)
	}
	if err := s.Validate(); err != nil {
		return Settings{}, fmt.Errorf("validating %s: %w", p, err)
	}
	return s, nil
}

// LoadFor parses gateway.yaml and validates only the sections a command
// depends on.
//
// Parsing is identical and just as strict — a malformed file still fails, and a
// removed field is still captured rather than ignored. What narrows is which
// SEMANTIC errors are fatal to this caller. `task runtime authorize` needs the
// authorization list to make sense; it does not need someone's agent stanza to
// be migrated first.
func LoadFor(sections ...Section) (Settings, error) {
	p, err := Path()
	if err != nil {
		return Settings{}, err
	}
	b, err := os.ReadFile(p)
	if errors.Is(err, os.ErrNotExist) {
		return Settings{}, nil
	}
	if err != nil {
		return Settings{}, err
	}
	var s Settings
	if err := yaml.Unmarshal(b, &s); err != nil {
		return Settings{}, fmt.Errorf("parsing %s: %w", p, err)
	}
	if err := s.ValidateSections(sections...); err != nil {
		return Settings{}, fmt.Errorf("validating %s: %w", p, err)
	}
	return s, nil
}

// Section names one dependency surface of gateway.yaml.
//
// Validation is scoped by section because a single file holding every
// subsystem's configuration should not mean every subsystem's mistakes block
// every command. Authorizing a runtime has nothing to do with agent
// definitions, and a stale agent stanza making that impossible is coupling by
// accident rather than by design.
//
// PARSING stays strict and global: a removed field is still rejected loudly
// wherever it is read, and nothing here silently accepts or rewrites one. Only
// the SEMANTIC checks narrow to what a command actually depends on.
type Section string

const (
	SectionAgents      Section = "agents"
	SectionChannels    Section = "channels"
	SectionSchedules   Section = "schedules"
	SectionProjects    Section = "projects"
	SectionRuntimeAuth Section = "authorized_runtimes"
)

// AllSections is every dependency surface, for callers that genuinely need the
// whole file to be coherent — the gateway daemon, chiefly, which runs all of it.
func AllSections() []Section {
	return []Section{SectionAgents, SectionChannels, SectionSchedules, SectionProjects, SectionRuntimeAuth}
}

// Validate checks every section. Equivalent to ValidateSections(AllSections()...).
func (s Settings) Validate() error { return s.ValidateSections(AllSections()...) }

// ValidateSections checks only the named sections.
func (s Settings) ValidateSections(sections ...Section) error {
	for _, sec := range sections {
		var err error
		switch sec {
		case SectionAgents:
			err = s.validateAgents()
		case SectionRuntimeAuth:
			err = s.validateRuntimeAuth()
		}
		if err != nil {
			return err
		}
	}
	return nil
}

func (s Settings) validateAgents() error {
	for id, agent := range s.Agents {
		if agent.LegacyKind != "" {
			return fmt.Errorf(`agent %q uses the removed `+"`kind: %s`"+` setting.

`+"`kind: %s`"+` bundled two separate things, and they are now set independently:

  autonomous: true      may this agent act with nobody watching
  objective: "..."      the standing goal it works toward, if it has one

To migrate, in %s:

  - if this agent should still run unattended, replace the `+"`kind:`"+` line with
    `+"`autonomous: true`"+`, and add an `+"`objective:`"+` if it is pursuing something
  - if it should only run when you ask, just delete the `+"`kind:`"+` line

Its home under ~/.memcode/agents/%s — memory, skills, instructions — is
untouched either way`, id, agent.LegacyKind, agent.LegacyKind, pathOrDefault(), id)
		}
		if agent.Browser != "" && agent.Browser != BrowserEphemeral && agent.Browser != BrowserExistingChrome {
			return fmt.Errorf("agent %q has unknown browser %q (want %s or %s)", id, agent.Browser, BrowserEphemeral, BrowserExistingChrome)
		}
	}
	return nil
}

// validateRuntimeAuth checks grants STRUCTURALLY — a grant must say what it
// authorizes and how far it reaches. Whether the named runtime exists is the
// runtime registry's question, deliberately not asked here: config should not
// depend on the registry, and a grant for a runtime this build no longer knows
// should be inert rather than fatal.
func (s Settings) validateRuntimeAuth() error {
	for i, g := range s.AuthorizedRuntimes {
		where := fmt.Sprintf("authorized_runtimes[%d]", i)
		if strings.TrimSpace(g.Runtime) == "" {
			return fmt.Errorf("%s names no runtime", where)
		}
		switch g.Scope {
		case "all":
		case "task":
			if strings.TrimSpace(g.Task) == "" {
				return fmt.Errorf("%s is task-scoped but names no task", where)
			}
		case "run":
			if strings.TrimSpace(g.Run) == "" {
				return fmt.Errorf("%s is run-scoped but names no run", where)
			}
		default:
			return fmt.Errorf("%s has unknown scope %q (use all, task or run)", where, g.Scope)
		}
	}
	return nil
}

// pathOrDefault names the config file for an error message, best-effort.
func pathOrDefault() string {
	if p, err := Path(); err == nil {
		return p
	}
	return "gateway.yaml"
}

// Browser backends for Agent.Browser.
const (
	// BrowserEphemeral is a fresh, logged-out Chrome profile per run — the
	// default, and the right choice for anonymous browsing.
	BrowserEphemeral = "ephemeral"
	// BrowserExistingChrome attaches to the user's own running Chrome via the
	// gateway-owned broker, inheriting their live sessions. Required for any
	// task that acts inside accounts the user is signed into.
	BrowserExistingChrome = "existing_chrome"
)

// Unattended reports whether a run of this agent must be governed as
// unattended: policy-gated, action-journaled, and suspending durably rather
// than prompting. True whenever the agent is marked Autonomous — independent
// of whether it carries an Objective.
func (a Agent) Unattended() bool { return a.Autonomous }

// Save writes gateway.yaml atomically. 0600 — it holds no secrets, but the
// allow-list of user ids is sensitive on a shared host, so keep it owner-only.
func Save(s Settings) error { return SaveFor(s, AllSections()...) }

// SaveFor writes gateway.yaml, validating only the named sections.
//
// Untouched sections round-trip VERBATIM, including a legacy field the caller
// never looked at: LegacyKind marshals back out as `kind:`, so writing a runtime
// authorization preserves a stale agent stanza exactly rather than dropping it
// or quietly migrating it. Narrow validation must not become silent data loss.
func SaveFor(s Settings, sections ...Section) error {
	if err := s.ValidateSections(sections...); err != nil {
		return err
	}
	p, err := Path()
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		return err
	}
	b, err := yaml.Marshal(s)
	if err != nil {
		return err
	}
	return atomicfile.WriteFile(p, b, 0o600)
}

// EnabledChannels lists channels whose required secret(s) are present in the
// environment. The global .env must be loaded first (provider.LoadDotEnv).
func EnabledChannels() []string {
	var names []string
	if os.Getenv(EnvTelegramToken) != "" {
		names = append(names, "telegram")
	}
	if os.Getenv(EnvDiscordToken) != "" {
		names = append(names, "discord")
	}
	if os.Getenv(EnvSlackAppToken) != "" && os.Getenv(EnvSlackBotToken) != "" {
		names = append(names, "slack")
	}
	if os.Getenv(EnvGitHubSecret) != "" {
		names = append(names, "github")
	}
	if os.Getenv(EnvWhatsAppToken) != "" {
		names = append(names, "whatsapp")
	}
	if os.Getenv(EnvEmailAddress) != "" && os.Getenv(EnvEmailPassword) != "" &&
		os.Getenv(EnvEmailIMAPHost) != "" && os.Getenv(EnvEmailSMTPHost) != "" {
		names = append(names, "email")
	}
	if os.Getenv(EnvSignalNumber) != "" {
		names = append(names, "signal")
	}
	if os.Getenv(EnvMatrixHomeserver) != "" && os.Getenv(EnvMatrixToken) != "" {
		names = append(names, "matrix")
	}
	if os.Getenv(EnvMattermostURL) != "" && os.Getenv(EnvMattermostToken) != "" {
		names = append(names, "mattermost")
	}
	if os.Getenv(EnvTwilioAccountSID) != "" && os.Getenv(EnvTwilioAuthToken) != "" && os.Getenv(EnvTwilioFromNumber) != "" {
		names = append(names, "sms")
	}
	if os.Getenv(EnvTeamsAppID) != "" && os.Getenv(EnvTeamsAppPassword) != "" && os.Getenv(EnvTeamsTenantID) != "" {
		names = append(names, "msteams")
	}
	if os.Getenv(EnvGoogleChatSAKey) != "" {
		names = append(names, "googlechat")
	}
	return names
}
