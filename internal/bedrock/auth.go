package bedrock

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/credentials/processcreds"
	"github.com/aws/aws-sdk-go-v2/service/sts"
)

// EnvBearerToken is the Bedrock API key variable the AWS SDKs honor.
const EnvBearerToken = "AWS_BEARER_TOKEN_BEDROCK"

// AuthMethod names how a connection's credentials are obtained.
type AuthMethod string

const (
	AuthLogin       AuthMethod = "aws login"
	AuthLoginBridge AuthMethod = "aws login (via AWS CLI credential bridge)"
	AuthSSO         AuthMethod = "IAM Identity Center (SSO)"
	AuthProcess     AuthMethod = "credential_process"
	AuthAssumeRole  AuthMethod = "assume role"
	AuthWebIdentity AuthMethod = "web identity"
	AuthStaticKeys  AuthMethod = "access keys (profile)"
	AuthEnvKeys     AuthMethod = "access keys (environment)"
	AuthWorkload    AuthMethod = "container/instance role"
	AuthBearer      AuthMethod = "Bedrock API key (bearer token)"
	AuthChain       AuthMethod = "default credential chain"
)

// Identity is who the credentials authenticate as (STS GetCallerIdentity).
type Identity struct {
	Account string `json:"account"`
	ARN     string `json:"arn"`
	UserID  string `json:"user_id,omitempty"`
}

// Root reports whether the identity is the account root user.
func (i Identity) Root() bool { return strings.HasSuffix(i.ARN, ":root") }

// Stable is the identity's principal with the per-session parts removed, so
// renewed temporary credentials compare equal: an assumed-role ARN
// (".../assumed-role/Role/session-name") reduces to the role, because the
// session name changes on every renewal (the SDK's default is a timestamp)
// while the role does not. Users, federated users and root are already
// stable.
func (i Identity) Stable() string {
	arn := i.ARN
	if j := strings.Index(arn, ":assumed-role/"); j >= 0 {
		rest := strings.SplitN(arn[j+len(":assumed-role/"):], "/", 2)
		return i.Account + ":assumed-role/" + rest[0]
	}
	return i.Account + ":" + arn
}

// Session is an authenticated connection: the AWS config every Bedrock client
// is built from, plus the facts bindings and the UI show.
type Session struct {
	Conn      Connection
	Config    aws.Config
	Method    AuthMethod
	Region    string
	Identity  Identity  // empty with a bearer token (STS cannot see it)
	Expires   time.Time // zero when the credentials do not expire
	Bearer    string    // Bedrock API key, when that is the auth mode
	SourceTag string    // the SDK provider that served credentials ("LoginProvider", …)

	keyHash  string // sha256 prefix of the access key id the identity was first verified for
	cachedID bool   // identity came from the key-keyed identity cache (no STS call)

	kmu   sync.Mutex
	known map[string]bool // access key ids verified to belong to Identity's principal
}

// verifyKey reports whether c belongs to the principal this session verified.
// A key id seen before is accepted from memory. A new one — temporary
// credentials legitimately rotate — is checked once with STS and accepted only
// if it resolves to the SAME account and principal (assumed-role session
// names ignored); a different account or principal is refused.
func (s *Session) verifyKey(ctx context.Context, c aws.Credentials) error {
	h := keyHash(c.AccessKeyID)
	s.kmu.Lock()
	if s.known[h] {
		s.kmu.Unlock()
		return nil
	}
	s.kmu.Unlock()
	cfg := s.Config.Copy()
	cfg.Credentials = credentials.NewStaticCredentialsProvider(c.AccessKeyID, c.SecretAccessKey, c.SessionToken)
	id, err := stsIdentity(ctx, cfg)
	if err != nil {
		return err
	}
	if id.Stable() != s.Identity.Stable() {
		return fmt.Errorf("credentials now resolve to a different AWS principal than the one verified for this connection")
	}
	s.kmu.Lock()
	if s.known == nil {
		s.known = map[string]bool{}
	}
	if len(s.known) > 64 {
		s.known = map[string]bool{}
	}
	s.known[h] = true
	s.kmu.Unlock()
	return nil
}

// KeyChanged reports whether the credentials the SDK would sign with now no
// longer belong to the principal this session verified: a different account
// or principal (a profile switched by another login), or credentials that
// cannot be retrieved or verified. A legitimate renewal of the same
// principal's temporary credentials is NOT a change. Cheap: the SDK serves
// cached credentials from memory, and a new key id costs one STS call once.
// A failure counts as changed so the caller re-opens and surfaces the remedy.
func (s *Session) KeyChanged(ctx context.Context) bool {
	if s == nil || s.Bearer != "" || s.keyHash == "" || s.Config.Credentials == nil {
		return false
	}
	c, err := s.Config.Credentials.Retrieve(ctx) // pinned: verifies a rotated key
	_ = c
	return err != nil
}

// IdentityCached reports whether the identity was reused from the identity
// cache for an unchanged access key (no STS round trip at open).
func (s *Session) IdentityCached() bool { return s != nil && s.cachedID }

// keyHash fingerprints an access key id. An access key id — long-term AKIA or
// temporary ASIA — belongs to exactly one principal for its whole life, so
// "same key id" means "same identity"; a changed key is always re-verified
// with STS. The id itself is not a secret, but only the hash is stored.
func keyHash(akid string) string {
	if akid == "" {
		return ""
	}
	sum := sha256.Sum256([]byte("memcode-bedrock-akid:" + akid))
	return hex.EncodeToString(sum[:12])
}

// CredentialID identifies WHICH credential serves the connection without
// carrying credential material: account + principal for SigV4 (rotating
// temporary credentials keep the same identity), a key fingerprint for a
// bearer token.
func (s *Session) CredentialID() string {
	if s.Bearer != "" {
		sum := sha256.Sum256([]byte(s.Bearer))
		return "bedrock-key:" + hex.EncodeToString(sum[:8])
	}
	return "aws:" + s.Identity.Stable()
}

// AccountLabel is the account identity as shown and as bound ("" unknown).
func (s *Session) AccountLabel() string { return s.Identity.Account }

// CredentialError is an authentication failure with the remedy for the
// connection's auth method.
type CredentialError struct {
	Kind    string // "expired" | "missing" | "invalid"
	Method  AuthMethod
	Profile string
	Hint    string // the command or action that fixes it
	Err     error
}

func (e *CredentialError) Error() string {
	msg := "AWS credentials " + e.Kind
	if e.Profile != "" {
		msg += " for profile " + e.Profile
	}
	if e.Hint != "" {
		msg += " — " + e.Hint
	}
	if e.Err != nil {
		msg += " (" + Redact(e.Err.Error()) + ")"
	}
	return msg
}

func (e *CredentialError) Unwrap() error { return e.Err }

// ProfileInfo describes one AWS profile found in the shared config files.
type ProfileInfo struct {
	Name   string
	Region string
	Method AuthMethod
}

// ListProfiles returns the profiles in ~/.aws/config and ~/.aws/credentials
// (or AWS_CONFIG_FILE / AWS_SHARED_CREDENTIALS_FILE), sorted, with their
// region and auth method. Read-only.
func ListProfiles(ctx context.Context) []ProfileInfo {
	names := map[string]bool{}
	scan := func(path string, prefixed bool) {
		f, err := os.Open(path)
		if err != nil {
			return
		}
		defer f.Close()
		sc := bufio.NewScanner(f)
		for sc.Scan() {
			line := strings.TrimSpace(sc.Text())
			if !strings.HasPrefix(line, "[") || !strings.HasSuffix(line, "]") {
				continue
			}
			sec := strings.TrimSpace(line[1 : len(line)-1])
			switch {
			case sec == "default":
				names["default"] = true
			case prefixed && strings.HasPrefix(sec, "profile "):
				names[strings.TrimSpace(strings.TrimPrefix(sec, "profile "))] = true
			case !prefixed:
				names[sec] = true
			}
		}
	}
	scan(config.DefaultSharedConfigFilename(), true)
	scan(config.DefaultSharedCredentialsFilename(), false)
	if p := os.Getenv("AWS_CONFIG_FILE"); p != "" {
		scan(p, true)
	}
	if p := os.Getenv("AWS_SHARED_CREDENTIALS_FILE"); p != "" {
		scan(p, false)
	}
	var out []ProfileInfo
	for n := range names {
		sc, err := config.LoadSharedConfigProfile(ctx, n, sharedFiles)
		pi := ProfileInfo{Name: n, Method: AuthChain}
		if err == nil {
			pi.Region = sc.Region
			pi.Method = profileMethod(sc)
		}
		out = append(out, pi)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

func profileMethod(sc config.SharedConfig) AuthMethod {
	switch {
	case sc.RoleARN != "" && sc.WebIdentityTokenFile != "":
		return AuthWebIdentity
	case sc.RoleARN != "":
		return AuthAssumeRole
	case sc.LoginSession != "":
		return AuthLogin
	case sc.SSOSessionName != "" || sc.SSOStartURL != "" || sc.SSOSession != nil:
		return AuthSSO
	case sc.CredentialProcess != "":
		return AuthProcess
	case sc.Credentials.HasKeys():
		return AuthStaticKeys
	}
	return AuthChain
}

// detectMethod names the mechanism the default chain will use for conn,
// mirroring the SDK's precedence (env keys outrank the profile only when no
// profile is named explicitly).
func detectMethod(ctx context.Context, conn Connection) (AuthMethod, config.SharedConfig) {
	if conn.Auth == AuthKindBearer {
		return AuthBearer, config.SharedConfig{}
	}
	if conn.Profile == "" && os.Getenv("AWS_ACCESS_KEY_ID") != "" {
		return AuthEnvKeys, config.SharedConfig{}
	}
	if conn.Profile == "" && os.Getenv("AWS_WEB_IDENTITY_TOKEN_FILE") != "" {
		return AuthWebIdentity, config.SharedConfig{}
	}
	name := conn.Profile
	if name == "" {
		name = "default"
	}
	sc, err := config.LoadSharedConfigProfile(ctx, name, sharedFiles)
	if err != nil {
		if conn.Profile == "" {
			if os.Getenv("AWS_CONTAINER_CREDENTIALS_FULL_URI") != "" || os.Getenv("AWS_CONTAINER_CREDENTIALS_RELATIVE_URI") != "" {
				return AuthWorkload, sc
			}
			return AuthChain, sc
		}
		return AuthChain, sc
	}
	return profileMethod(sc), sc
}

// sharedFiles points profile inspection at the same files the SDK's default
// chain reads, honoring AWS_CONFIG_FILE / AWS_SHARED_CREDENTIALS_FILE.
func sharedFiles(o *config.LoadSharedConfigOptions) {
	if p := os.Getenv("AWS_CONFIG_FILE"); p != "" {
		o.ConfigFiles = []string{p}
	}
	if p := os.Getenv("AWS_SHARED_CREDENTIALS_FILE"); p != "" {
		o.CredentialsFiles = []string{p}
	}
}

// LoginHint is the action that renews credentials for a method and profile.
func LoginHint(m AuthMethod, profile string) string {
	pf := ""
	if profile != "" {
		pf = " --profile " + profile
	}
	switch m {
	case AuthLogin, AuthLoginBridge:
		return "run `aws login" + pf + "`"
	case AuthSSO:
		return "run `aws sso login" + pf + "`"
	case AuthProcess:
		return "re-authenticate the tool behind this profile's credential_process"
	case AuthAssumeRole:
		return "renew the source profile's credentials, then retry"
	case AuthEnvKeys:
		return "export fresh AWS_ACCESS_KEY_ID / AWS_SECRET_ACCESS_KEY / AWS_SESSION_TOKEN"
	case AuthBearer:
		return "generate a new Bedrock API key and update " + EnvBearerToken
	case AuthStaticKeys:
		return "rotate this profile's access keys (`aws configure" + pf + "`)"
	}
	return "configure AWS credentials (`aws login" + pf + "`, `aws sso login" + pf + "` or `aws configure" + pf + "`)"
}

// Open authenticates a connection: loads the AWS config for the profile and
// region, retrieves credentials (proving they work), and resolves the caller
// identity. For `aws login` profiles the SDK's native login provider is used;
// if it cannot serve the profile, the documented credential_process bridge
// (`aws configure export-credentials --format process`) is run in-process —
// no AWS configuration file is modified.
func Open(ctx context.Context, conn Connection) (*Session, error) {
	method, sc := detectMethod(ctx, conn)
	opts := []func(*config.LoadOptions) error{}
	if conn.Profile != "" {
		opts = append(opts, config.WithSharedConfigProfile(conn.Profile))
	}
	if conn.Region != "" {
		opts = append(opts, config.WithRegion(conn.Region))
	}
	cfg, err := config.LoadDefaultConfig(ctx, opts...)
	if err != nil {
		return nil, &CredentialError{Kind: "invalid", Method: method, Profile: conn.Profile, Hint: LoginHint(method, conn.Profile), Err: err}
	}
	region := cfg.Region
	if region != "" {
		if err := CheckRegion(region); err != nil {
			return nil, err
		}
	}
	if region == "" {
		return nil, fmt.Errorf("no AWS region for connection %q — set AWS_REGION, add `region` to the profile, or pick one in /bedrock", conn.Name)
	}
	s := &Session{Conn: conn, Config: cfg, Method: method, Region: region}
	s.Conn.Region = region

	if method == AuthBearer {
		s.Bearer = strings.TrimSpace(os.Getenv(EnvBearerToken))
		if s.Bearer == "" {
			return nil, &CredentialError{Kind: "missing", Method: method, Hint: LoginHint(method, ""), Err: fmt.Errorf("%s is not set", EnvBearerToken)}
		}
		return s, nil
	}
	// Not a bearer connection: an ambient API key must never take over.
	s.Config.BearerAuthTokenProvider = nil
	s.Config.AuthSchemePreference = nil

	creds, err := cfg.Credentials.Retrieve(ctx)
	if err != nil && method == AuthLogin && !isExpired(err) && awsCLIAvailable() {
		// Native login provider could not serve this profile: bridge through
		// the AWS CLI's documented credential_process export.
		bridged := cfg.Copy()
		bridged.Credentials = aws.NewCredentialsCache(processcreds.NewProviderCommand(bridgeBuilder(conn.Profile)))
		if c2, err2 := bridged.Credentials.Retrieve(ctx); err2 == nil {
			cfg, creds, err, method = bridged, c2, nil, AuthLoginBridge
			s.Config, s.Method = cfg, method
		}
	}
	if err != nil {
		kind := "invalid"
		if isExpired(err) {
			kind = "expired"
		} else if isMissing(err) {
			kind = "missing"
		}
		return nil, &CredentialError{Kind: kind, Method: method, Profile: conn.Profile, Hint: LoginHint(method, conn.Profile), Err: err}
	}
	if creds.CanExpire {
		s.Expires = creds.Expires
		if !creds.Expires.IsZero() && time.Now().After(creds.Expires) {
			return nil, &CredentialError{Kind: "expired", Method: method, Profile: conn.Profile, Hint: LoginHint(method, conn.Profile),
				Err: fmt.Errorf("the credential provider returned credentials that expired at %s", creds.Expires.Format(time.RFC3339))}
		}
	}
	s.SourceTag = creds.Source
	s.keyHash = keyHash(creds.AccessKeyID)
	_ = sc
	pin := func() {
		s.known = map[string]bool{s.keyHash: true}
		s.Config.Credentials = pinnedCreds{inner: s.Config.Credentials, s: s}
	}

	if id, ok := cachedIdentity(conn, region, s.keyHash); ok {
		s.Identity, s.cachedID = id, true
		pin()
		return s, nil
	}
	id, err := stsIdentity(ctx, cfg)
	if err != nil {
		kind := "invalid"
		if isExpired(err) {
			kind = "expired"
		}
		return nil, &CredentialError{Kind: kind, Method: method, Profile: conn.Profile, Hint: LoginHint(method, conn.Profile), Err: err}
	}
	s.Identity = id
	saveIdentity(conn, region, s.keyHash, id)
	pin()
	return s, nil
}

// stsIdentity is a test seam over STS GetCallerIdentity.
var stsIdentity = func(ctx context.Context, cfg aws.Config) (Identity, error) {
	id, err := sts.NewFromConfig(cfg).GetCallerIdentity(ctx, &sts.GetCallerIdentityInput{})
	if err != nil {
		return Identity{}, err
	}
	return Identity{Account: aws.ToString(id.Account), ARN: aws.ToString(id.Arn), UserID: aws.ToString(id.UserId)}, nil
}

// Refresh re-validates credentials (after the user ran a login command),
// keeping the connection.
func (s *Session) Refresh(ctx context.Context) (*Session, error) { return Open(ctx, s.Conn) }

// isExpired matches the expiry signals of every credential provider: STS
// ExpiredToken, SSO/login token expiry, process credentials past expiration.
func isExpired(err error) bool {
	if err == nil {
		return false
	}
	m := strings.ToLower(err.Error())
	for _, s := range []string{"expiredtoken", "token has expired", "token is expired", "session has expired",
		"has expired", "expired or is invalid", "requestexpired", "invalidgrantexception", "reauthenticate", "refresh failed"} {
		if strings.Contains(m, s) {
			return true
		}
	}
	return false
}

func isMissing(err error) bool {
	var nf *config.SharedConfigProfileNotExistError
	if errors.As(err, &nf) {
		return true
	}
	m := strings.ToLower(err.Error())
	return strings.Contains(m, "no valid credential sources") || strings.Contains(m, "failed to refresh cached credentials, no ec2 imds") ||
		strings.Contains(m, "not found") && strings.Contains(m, "credential")
}

func awsCLIAvailable() bool {
	_, err := exec.LookPath("aws")
	return err == nil
}

// profileRE bounds what may be passed to the AWS CLI as a profile name.
var profileRE = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9._@:/+=,\- ]{0,127}$`)

// bridgeArgs is the AWS CLI argument vector that exports a profile's
// credentials. It is executed directly (never through sh or cmd.exe), so a
// profile name cannot inject shell syntax on any platform; the name is passed
// as one `--profile=NAME` element, so it cannot be read as another option.
func bridgeArgs(profile string) ([]string, error) {
	args := []string{"configure", "export-credentials", "--format", "process"}
	if profile == "" {
		return args, nil
	}
	if !profileRE.MatchString(profile) {
		return nil, fmt.Errorf("profile name %q has characters that cannot be passed to the AWS CLI", profile)
	}
	return append(args, "--profile="+profile), nil
}

// bridgeBuilder builds the `aws configure export-credentials` command. Unlike
// the SDK's default builder it attaches neither the terminal's stdin nor
// stderr (this runs under a full-screen UI and needs no prompt) and bounds the
// run time.
func bridgeBuilder(profile string) processcreds.NewCommandBuilder {
	return processcreds.NewCommandBuilderFunc(func(ctx context.Context) (*exec.Cmd, error) {
		args, err := bridgeArgs(profile)
		if err != nil {
			return nil, err
		}
		cmd := exec.CommandContext(ctx, "aws", args...)
		cmd.Env = os.Environ()
		return cmd, nil
	})
}
