package bedrock

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"net/http"
	"time"

	v4 "github.com/aws/aws-sdk-go-v2/aws/signer/v4"
)

// signingTransport authenticates every request for a Bedrock endpoint: SigV4
// with the session's (auto-refreshing) credentials, or the Bedrock API key as
// a bearer token. Any Authorization header an SDK set (the OpenAI SDK always
// sends one) is replaced — memcode never sends a placeholder key upstream.
type signingTransport struct {
	base    http.RoundTripper
	s       *Session
	service string
	signer  *v4.Signer
}

// NewSigningTransport wraps base (nil = http.DefaultTransport) with Bedrock
// authentication for service ("bedrock" for bedrock-runtime,
// "bedrock-mantle" for mantle). Wrap the outbound Guard with it so every
// signed request is still verified against its execution binding.
func NewSigningTransport(s *Session, service string, base http.RoundTripper) http.RoundTripper {
	if base == nil {
		base = http.DefaultTransport
	}
	return &signingTransport{base: base, s: s, service: service, signer: v4.NewSigner()}
}

func (t *signingTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if !hostAllowed(req.URL) {
		return nil, fmt.Errorf("refusing to sign a request to %q: not a Bedrock endpoint", req.URL.Hostname())
	}
	r := req.Clone(req.Context())
	r.Header.Del("Authorization")
	r.Header.Del("X-Api-Key")
	// A request pre-signed by an SDK layer is re-signed here with this
	// session's own (pinned) credentials; drop its stale signature headers.
	for _, h := range []string{"X-Amz-Date", "X-Amz-Security-Token", "X-Amz-Content-Sha256"} {
		r.Header.Del(h)
	}
	if t.s.Bearer != "" {
		r.Header.Set("Authorization", "Bearer "+t.s.Bearer)
		return t.base.RoundTrip(r)
	}
	var body []byte
	if r.Body != nil && r.Body != http.NoBody {
		b, err := io.ReadAll(r.Body)
		_ = r.Body.Close()
		if err != nil {
			return nil, err
		}
		body = b
		r.Body = io.NopCloser(bytes.NewReader(body))
		r.GetBody = func() (io.ReadCloser, error) { return io.NopCloser(bytes.NewReader(body)), nil }
		r.ContentLength = int64(len(body))
	}
	creds, err := t.s.Config.Credentials.Retrieve(r.Context())
	if err != nil {
		return nil, &CredentialError{Kind: kindOf(err), Method: t.s.Method, Profile: t.s.Conn.Profile, Hint: LoginHint(t.s.Method, t.s.Conn.Profile), Err: err}
	}
	sum := sha256.Sum256(body)
	if err := t.signer.SignHTTP(r.Context(), creds, r, hex.EncodeToString(sum[:]), t.service, t.s.Region, time.Now()); err != nil {
		return nil, fmt.Errorf("signing Bedrock request: %w", err)
	}
	return t.base.RoundTrip(r)
}

func kindOf(err error) string {
	switch {
	case isExpired(err):
		return "expired"
	case isMissing(err):
		return "missing"
	}
	return "invalid"
}
