// Package bedrock is memcode's Amazon Bedrock integration: AWS authentication
// (every credential mechanism the AWS SDK chain understands, including the
// `aws login` provider), model discovery across the bedrock-runtime and
// bedrock-mantle endpoints, access-state tracking that keeps "discovered"
// distinct from "invokable", a capability registry that picks the
// highest-fidelity transport per model, and pricing from the AWS Price List.
//
// Bedrock is a CREDENTIAL SOURCE, never a separate model ecosystem: a model
// Bedrock serves that memcode's catalog already knows is the same canonical
// model with one more serving source; models the catalog does not know are
// registered dynamically under their vendor. Execution binding, payer
// enforcement and the outbound guard live in internal/provider; this package
// supplies the facts they bind to (account, region, endpoint, invocation id).
//
// Nothing here writes AWS configuration or stores AWS secrets. Persisted state
// is the connection list (profile NAME, region, routing preference) plus
// discovery/access/pricing caches keyed by account, region and identity.
package bedrock

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/memcode-ai/memcode/internal/atomicfile"
	"github.com/memcode-ai/memcode/internal/statedir"
)

// Environment knobs. These are memcode's own namespace; AWS_PROFILE and
// AWS_REGION are the standard AWS variables, read as-is.
const (
	// EnvUseBedrock: "1" attaches the environment-described connection
	// (AWS_PROFILE / AWS_REGION) for this process; "0" detaches every Bedrock
	// connection for this process, persisted ones included.
	EnvUseBedrock = "MEMCODE_USE_BEDROCK"
	// EnvRouting overrides the routing preference for this process.
	EnvRouting = "MEMCODE_BEDROCK_ROUTING"
)

// AuthKindBearer is Connection.Auth for a Bedrock API key connection.
const AuthKindBearer = "bearer"

// SourcePrefix prefixes every Bedrock credential-source name
// ("bedrock:dev"). The suffix is the connection name.
const SourcePrefix = "bedrock:"

// Routing is how inference requests may be routed across AWS Regions.
// Global and geo are cross-Region inference profiles; in-region is the plain
// foundation-model id; application restricts to application inference
// profiles. Global is a PREFERENCE (it falls back to narrower routing when a
// model has no global profile); geo, in-region and application are
// RESTRICTIONS that are never widened.
type Routing string

const (
	RoutingGlobal      Routing = "global"
	RoutingGeo         Routing = "geo"
	RoutingInRegion    Routing = "in-region"
	RoutingApplication Routing = "application"
)

// ParseRouting accepts the user-facing spellings; ok=false for anything else.
func ParseRouting(s string) (Routing, bool) {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "", "global":
		return RoutingGlobal, true
	case "geo", "geographic", "cross-region", "us", "eu", "apac", "jp", "au", "ca", "in":
		return RoutingGeo, true
	case "in-region", "inregion", "region", "regional", "none":
		return RoutingInRegion, true
	case "application", "app":
		return RoutingApplication, true
	}
	return "", false
}

// Connection is one configured Bedrock account/region pairing. It carries no
// credential material: Profile names an AWS profile the user already set up.
type Connection struct {
	Name    string  `json:"name"`              // source suffix; unique
	Profile string  `json:"profile,omitempty"` // "" = the default AWS credential chain
	Region  string  `json:"region"`
	Routing Routing `json:"routing,omitempty"` // "" = global

	// Auth is the explicit credential method. "" uses the AWS profile / default
	// credential chain and NEVER a Bedrock API key, even when
	// AWS_BEARER_TOKEN_BEDROCK is set; "bearer" uses the token from that
	// variable (the token itself is never stored).
	Auth string `json:"auth,omitempty"`

	// Targets pins a specific invocation id per canonical model (an
	// application inference profile ARN, or a specific geo profile). A pin is
	// an explicit routing choice and is never overridden.
	Targets map[string]string `json:"targets,omitempty"`

	// Limits overrides the context window / max output per canonical model id
	// (what LimitsFor reports as source "override"). For a model AWS documents
	// no limits for, this is how the user replaces the conservative
	// assumption; it also wins over documented values.
	Limits map[string]Limit `json:"limits,omitempty"`

	// FromEnv marks the process-only connection described by MEMCODE_USE_BEDROCK.
	FromEnv bool `json:"-"`
}

// Limit is a per-model limit override; 0 in a field = not overridden.
type Limit struct {
	Window    int `json:"window,omitempty"`
	MaxOutput int `json:"max_output,omitempty"`
}

// SourceName is the credential-source name bindings carry.
func (c Connection) SourceName() string { return SourcePrefix + c.Name }

// EffectiveRouting resolves the routing preference ("" → global).
func (c Connection) EffectiveRouting() Routing {
	if c.Routing == "" {
		return RoutingGlobal
	}
	return c.Routing
}

// ProfileLabel is the profile as shown to the user.
func (c Connection) ProfileLabel() string {
	if c.Auth == AuthKindBearer {
		return "Bedrock API key"
	}
	if c.Profile == "" {
		return "(default chain)"
	}
	return c.Profile
}

// IsSource reports whether a credential-source name is a Bedrock connection.
func IsSource(name string) bool { return strings.HasPrefix(name, SourcePrefix) }

// ConnectionName extracts the connection name from a source name.
func ConnectionName(source string) string { return strings.TrimPrefix(source, SourcePrefix) }

// Dir is the user-global Bedrock state directory.
func Dir() string { return filepath.Join(statedir.Home(), "bedrock") }

func connectionsPath() string { return filepath.Join(Dir(), "connections.json") }

type connectionsFile struct {
	Connections []Connection `json:"connections"`
}

// LoadPersisted reads the connections /bedrock saved. A missing file is an
// empty list; a corrupt file is an error (never silently treated as empty,
// which would detach a source the user configured).
func LoadPersisted() ([]Connection, error) {
	data, err := os.ReadFile(connectionsPath())
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if len(data) > MaxCacheFile {
		return nil, fmt.Errorf("%s is too large (%d bytes)", connectionsPath(), len(data))
	}
	var f connectionsFile
	if err := json.Unmarshal(data, &f); err != nil {
		return nil, fmt.Errorf("reading %s: %w", connectionsPath(), err)
	}
	// The file is user configuration but also untrusted input: a malformed
	// entry (bad region, name, auth kind) is skipped, never used to build a host.
	out := f.Connections[:0]
	for _, c := range f.Connections {
		if validName(c.Name) != nil || (c.Region != "" && !ValidRegion(c.Region)) || (c.Auth != "" && c.Auth != AuthKindBearer) || len(c.Profile) > 128 {
			continue
		}
		out = append(out, c)
	}
	return out, nil
}

// SavePersisted atomically replaces the saved connection list.
func SavePersisted(conns []Connection) error {
	sort.SliceStable(conns, func(i, j int) bool { return conns[i].Name < conns[j].Name })
	data, err := json.MarshalIndent(connectionsFile{Connections: conns}, "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(Dir(), 0o700); err != nil {
		return err
	}
	return atomicfile.WriteFile(connectionsPath(), append(data, '\n'), 0o600)
}

// Upsert adds or replaces a persisted connection by name.
func Upsert(c Connection) error {
	if err := validName(c.Name); err != nil {
		return err
	}
	if c.Region != "" {
		if err := CheckRegion(c.Region); err != nil {
			return err
		}
	}
	conns, err := LoadPersisted()
	if err != nil {
		return err
	}
	replaced := false
	for i := range conns {
		if conns[i].Name == c.Name {
			conns[i], replaced = c, true
		}
	}
	if !replaced {
		conns = append(conns, c)
	}
	return SavePersisted(conns)
}

// SetLimit stores (or, with a zero Limit, clears) the limit override for one
// canonical model id on the persisted connection name. CLI/TUI-agnostic: the
// caller parses user input and validates the model id against discovery.
func SetLimit(name, modelID string, l Limit) error {
	modelID = strings.TrimSpace(modelID)
	if modelID == "" {
		return errors.New("model id is empty")
	}
	if l.Window < 0 || l.MaxOutput < 0 {
		return errors.New("limits must be positive token counts")
	}
	if l.Window > 0 && l.MaxOutput > l.Window {
		return fmt.Errorf("max output %d exceeds the window %d", l.MaxOutput, l.Window)
	}
	conns, err := LoadPersisted()
	if err != nil {
		return err
	}
	for i := range conns {
		if conns[i].Name != name {
			continue
		}
		if l == (Limit{}) {
			delete(conns[i].Limits, modelID)
			if len(conns[i].Limits) == 0 {
				conns[i].Limits = nil
			}
		} else {
			if conns[i].Limits == nil {
				conns[i].Limits = map[string]Limit{}
			}
			conns[i].Limits[modelID] = l
		}
		return SavePersisted(conns)
	}
	return fmt.Errorf("no saved Bedrock connection named %q", name)
}

// Remove deletes a persisted connection; ok=false when none had that name.
func Remove(name string) (bool, error) {
	conns, err := LoadPersisted()
	if err != nil {
		return false, err
	}
	out := conns[:0]
	var gone *Connection
	for _, c := range conns {
		if c.Name == name {
			cc := c // a copy: out reuses conns' backing array
			gone = &cc
			continue
		}
		out = append(out, c)
	}
	if gone == nil {
		return false, nil
	}
	forgetIdentity(*gone) // a disconnected connection keeps no cached identity
	return true, SavePersisted(out)
}

func validName(n string) error {
	if n == "" {
		return errors.New("connection name is empty")
	}
	for _, r := range n {
		if !(r == '-' || r == '_' || r == '.' || r == '@' || (r >= '0' && r <= '9') || (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z')) {
			return fmt.Errorf("connection name %q may only contain letters, digits, '-', '_', '.', '@'", n)
		}
	}
	return nil
}

// DefaultName derives a connection name from a profile and region: the
// profile name, or "<profile>@<region>" when taken names already use it.
func DefaultName(profile, region string, taken []Connection) string {
	base := profile
	if base == "" {
		base = "default"
	}
	clash := func(name string) bool {
		for _, c := range taken {
			if c.Name == name && (c.Profile != profile || c.Region != region) {
				return true
			}
		}
		return false
	}
	for i, name := 0, base; ; i++ {
		switch {
		case i == 1:
			name = base + "@" + region
		case i > 1:
			name = fmt.Sprintf("%s@%s-%d", base, region, i)
		}
		if !clash(name) {
			return name
		}
	}
}

// envConnection is the process-only connection MEMCODE_USE_BEDROCK=1 describes.
func envConnection() (Connection, bool) {
	if !envEnabled() {
		return Connection{}, false
	}
	profile := strings.TrimSpace(os.Getenv("AWS_PROFILE"))
	region := strings.TrimSpace(os.Getenv("AWS_REGION"))
	if region == "" {
		region = strings.TrimSpace(os.Getenv("AWS_DEFAULT_REGION"))
	}
	c := Connection{Name: profile, Profile: profile, Region: region, FromEnv: true}
	if c.Name == "" {
		c.Name = "default"
	}
	// An API key is used only when nothing else was named: an explicit
	// AWS_PROFILE or exported access keys always take precedence over it.
	if profile == "" && os.Getenv("AWS_ACCESS_KEY_ID") == "" && strings.TrimSpace(os.Getenv(EnvBearerToken)) != "" {
		c.Auth, c.Name = AuthKindBearer, "bedrock-key"
	}
	return c, true
}

// EnvRequested reports whether MEMCODE_USE_BEDROCK explicitly asks for Bedrock
// in this process (as opposed to a connection that is merely configured).
func EnvRequested() bool { return envEnabled() }

func envEnabled() bool {
	switch strings.ToLower(strings.TrimSpace(os.Getenv(EnvUseBedrock))) {
	case "1", "true", "yes", "on":
		return true
	}
	return false
}

func envDisabled() bool {
	switch strings.ToLower(strings.TrimSpace(os.Getenv(EnvUseBedrock))) {
	case "0", "false", "no", "off":
		return true
	}
	return false
}

// Active returns the connections attached in this process: persisted ones,
// with an environment-described connection layered on top (it replaces a
// persisted connection of the same name for this process only), and the
// MEMCODE_BEDROCK_ROUTING override applied. MEMCODE_USE_BEDROCK=0 detaches
// everything. A persisted region fills in when the environment names none.
func Active() ([]Connection, error) {
	if envDisabled() {
		return nil, nil
	}
	conns, err := LoadPersisted()
	if err != nil {
		return nil, err
	}
	if ec, ok := envConnection(); ok {
		replaced := false
		for i := range conns {
			if conns[i].Name == ec.Name {
				if ec.Region == "" {
					ec.Region = conns[i].Region
				}
				if ec.Targets == nil {
					ec.Targets = conns[i].Targets
				}
				if ec.Limits == nil {
					ec.Limits = conns[i].Limits
				}
				if ec.Routing == "" {
					ec.Routing = conns[i].Routing
				}
				conns[i], replaced = ec, true
			}
		}
		if !replaced {
			conns = append(conns, ec)
		}
	}
	if r := strings.TrimSpace(os.Getenv(EnvRouting)); r != "" {
		rt, ok := ParseRouting(r)
		if !ok {
			return conns, fmt.Errorf("%s=%q is not one of global, geo, in-region, application", EnvRouting, r)
		}
		for i := range conns {
			conns[i].Routing = rt
		}
	}
	return conns, nil
}

// ProfileLabelOrDefault is the profile name, "default" for the default chain.
func (c Connection) ProfileLabelOrDefault() string {
	if c.Profile == "" {
		return "default"
	}
	return c.Profile
}
