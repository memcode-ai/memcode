package bedrock

import (
	"context"
	"fmt"
	"net/url"
	"regexp"
	"strings"

	"github.com/aws/aws-sdk-go-v2/aws"
)

// regionRE accepts AWS region codes (us-east-1, eu-central-2, us-gov-west-1,
// ap-southeast-4). Anything else is refused before it can be spliced into an
// endpoint host.
var regionRE = regexp.MustCompile(`^[a-z]{2}(-[a-z]+)+-[0-9]{1,2}$`)

// ValidRegion reports whether s is a well-formed AWS region code.
func ValidRegion(s string) bool { return len(s) <= 32 && regionRE.MatchString(s) }

// CheckRegion returns an error for a malformed region.
func CheckRegion(s string) error {
	if !ValidRegion(s) {
		return fmt.Errorf("invalid AWS region %q", s)
	}
	return nil
}

// hostAllowed reports whether u is an HTTPS Bedrock endpoint host: only
// bedrock-runtime/bedrock-mantle names under the AWS domains are signed for.
func hostAllowed(u *url.URL) bool {
	if u == nil || u.Scheme != "https" || u.User != nil {
		return false
	}
	h := strings.ToLower(u.Hostname())
	if u.Port() != "" && u.Port() != "443" {
		return false
	}
	for _, p := range []string{"bedrock-runtime.", "bedrock-mantle.", "bedrock-runtime-fips."} {
		if strings.HasPrefix(h, p) {
			rest := strings.TrimPrefix(h, p)
			if i := strings.IndexByte(rest, '.'); i > 0 && ValidRegion(rest[:i]) {
				sfx := rest[i:]
				return sfx == ".amazonaws.com" || sfx == ".api.aws" || sfx == ".amazonaws.com.cn"
			}
		}
	}
	return false
}

var (
	redactPatterns = []*regexp.Regexp{
		regexp.MustCompile(`(?i)x-amz-security-token["']?\s*[:=]\s*[^\s&"',;]+`),
		regexp.MustCompile(`(?i)x-amz-(signature|credential)["']?\s*[:=]\s*[^\s&"',;]+`),
		regexp.MustCompile(`(?i)authorization["']?\s*[:=]\s*[^\r\n]+`),
		regexp.MustCompile(`(?i)bearer\s+[A-Za-z0-9._~+/=\-]{8,}`),
		regexp.MustCompile(`(?i)credential=[A-Z0-9]{16,}[^\s,]*`),
		regexp.MustCompile(`\b(AKIA|ASIA)[A-Z0-9]{12,}\b`),
		regexp.MustCompile(`(?i)"?(secretaccesskey|sessiontoken|secret_access_key|session_token)"?\s*[:=]\s*"?[^\s",}]+`),
	}
	processParse = regexp.MustCompile(`(?s)parse failed of process output:.*`)
)

const maxMessage = 1000

// Redact removes credential material from text bound for display, logs or
// persisted records: signature/token headers, bearer values, access key ids,
// credential_process output, plus any exact secrets given. It also caps the
// length so an upstream body cannot flood a record.
func Redact(s string, secrets ...string) string {
	s = processParse.ReplaceAllString(s, "credential process produced invalid output")
	for _, re := range redactPatterns {
		s = re.ReplaceAllString(s, "[redacted]")
	}
	for _, sec := range secrets {
		if len(sec) >= 8 {
			s = strings.ReplaceAll(s, sec, "[redacted]")
		}
	}
	if len(s) > maxMessage {
		s = s[:maxMessage] + "…"
	}
	return s
}

// pinnedCreds serves credentials only while they belong to the principal the
// session verified (renewals of the same principal pass; see verifyKey), so a
// profile switched by an external login mid-request is never signed as, or
// billed to, another account or principal.
type pinnedCreds struct {
	inner aws.CredentialsProvider
	s     *Session
}

func (p pinnedCreds) Retrieve(ctx context.Context) (aws.Credentials, error) {
	c, err := p.inner.Retrieve(ctx)
	if err != nil {
		return c, err
	}
	if err := p.s.verifyKey(ctx, c); err != nil {
		return aws.Credentials{}, &CredentialError{Kind: "invalid", Method: p.s.Method, Profile: p.s.Conn.Profile,
			Hint: LoginHint(p.s.Method, p.s.Conn.Profile), Err: err}
	}
	return c, nil
}
