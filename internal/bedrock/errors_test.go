package bedrock

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"

	awshttp "github.com/aws/aws-sdk-go-v2/aws/transport/http"
	"github.com/aws/smithy-go"
	smithyhttp "github.com/aws/smithy-go/transport/http"
)

// awsErr builds the error chain the AWS SDK returns for a failed call:
// OperationError → awshttp.ResponseError (request id, status) → GenericAPIError.
func awsErr(status int, code, msg, requestID string) error {
	api := &smithy.GenericAPIError{Code: code, Message: msg}
	re := &awshttp.ResponseError{
		ResponseError: &smithyhttp.ResponseError{Response: &smithyhttp.Response{Response: &http.Response{StatusCode: status, Header: http.Header{}}}, Err: api},
		RequestID:     requestID,
	}
	return &smithy.OperationError{ServiceID: "Bedrock Runtime", OperationName: "InvokeModelWithResponseStream", Err: re}
}

func classOf(t *testing.T, err error, c ErrContext) *Error {
	t.Helper()
	out := Classify(err, c)
	var be *Error
	if !errors.As(out, &be) {
		t.Fatalf("Classify(%v) = %T, want *Error", err, out)
	}
	return be
}

func TestClassify(t *testing.T) {
	ctx := ErrContext{Model: "Claude Opus 5.5", Region: region1, Method: AuthSSO, Profile: "dev", Route: "bedrock-runtime/messages"}
	cases := []struct {
		name      string
		status    int
		code, msg string
		zero      bool
		want      ErrClass
		hint      string // substring the hint must contain
	}{
		{"expired", 403, "ExpiredTokenException", "The security token included in the request is expired", false, ErrCredentialsExpired, "aws sso login --profile dev"},
		{"invalid signature", 403, "InvalidSignatureException", "The request signature we calculated does not match the signature you provided.", false, ErrCredentialsInvalid, "aws sso login"},
		{"unrecognized client", 403, "UnrecognizedClientException", "The security token included in the request is invalid.", false, ErrCredentialsInvalid, ""},
		{"iam", 403, "AccessDeniedException", "User: arn:aws:sts::111111111111:assumed-role/dev/me is not authorized to perform: bedrock:InvokeModel on resource: arn:aws:bedrock:us-east-1::foundation-model/anthropic.claude-opus-5-5 because no identity-based policy allows the bedrock:InvokeModel action", false, ErrIAM, "bedrock:InvokeModel"},
		{"marketplace", 403, "AccessDeniedException", "Model access is denied due to IAM user or service role is not authorized to perform the required AWS Marketplace actions (aws-marketplace:ViewSubscriptions, aws-marketplace:Subscribe) to enable access to this model.", false, ErrAgreement, "never accepts agreements"},
		{"use case form", 404, "ResourceNotFoundException", "Model use case details have not been submitted for this account. Fill out the Anthropic use case details form before using the model.", false, ErrUseCaseForm, "use-case form"},
		{"account restricted", 403, "AccessDeniedException", "Your account is not authorized to invoke this API operation.", false, ErrAccountRestricted, "account-level"},
		{"identity verification", 403, "AccessDeniedException", "Access to this model requires additional identity verification of your account.", false, ErrIdentityVerify, "verification"},
		{"throttling zero quota", 429, "ThrottlingException", "Too many tokens, please wait before trying again.", true, ErrZeroQuota, "Service Quotas"},
		{"throttling", 429, "ThrottlingException", "Too many tokens, please wait before trying again.", false, ErrRateLimit, "rate limited"},
		{"on-demand unsupported", 400, "ValidationException", "Invocation of model ID anthropic.claude-opus-5-5 with on-demand throughput isn’t supported. Retry your request with the ID or ARN of an inference profile that contains this model.", false, ErrRouting, "inference profile"},
		{"mantle capacity", 503, "", "Exceeded on-demand capacity. Ensure your workload does not double faster than once per 30 minutes.", false, ErrCapacity, "/bedrock pin"},
		{"service unavailable", 503, "ServiceUnavailableException", "The server had an error while processing your request.", false, ErrCapacity, "transient"},
		{"bare access denied", 403, "AccessDeniedException", "You don't have access to the model with the specified model ID.", false, ErrAccessDenied, "request id"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			cc := ctx
			cc.ZeroQuota = c.zero
			src := awsErr(c.status, c.code, c.msg, "req-"+strings.ReplaceAll(c.name, " ", "-"))
			e := classOf(t, src, cc)
			if e.Class != c.want {
				t.Fatalf("class = %s, want %s (hint %q)", e.Class, c.want, e.Hint)
			}
			if c.hint != "" && !strings.Contains(e.Hint, c.hint) {
				t.Errorf("hint %q lacks %q", e.Hint, c.hint)
			}
			if e.Code != c.code || e.Message != c.msg || e.Status != c.status {
				t.Errorf("AWS fields not preserved: %+v", e)
			}
			if want := "(request id req-" + strings.ReplaceAll(c.name, " ", "-") + ")"; !strings.Contains(e.Error(), want) {
				t.Errorf("Error() = %q lacks %q", e.Error(), want)
			}
			// The original chain stays reachable.
			var api smithy.APIError
			var re *awshttp.ResponseError
			if !errors.As(e, &api) || api.ErrorCode() != c.code || !errors.As(e, &re) || errors.Unwrap(e) != src {
				t.Error("original error not reachable through Unwrap/errors.As")
			}
			if c.want == ErrAccessDenied && strings.Contains(strings.ToLower(e.Hint), "enable model access") {
				t.Errorf("unhelpful-403 hint must not say 'enable model access': %q", e.Hint)
			}
			// Re-classifying an already-classified error is the identity.
			if again := Classify(e, cc); again != error(e) {
				t.Error("already-classified error was re-wrapped")
			}
		})
	}
}

func TestClassifyStates(t *testing.T) {
	for cls, want := range map[ErrClass]AccessState{
		ErrAgreement: StateAgreementRequired, ErrUseCaseForm: StateAgreementRequired,
		ErrIAM: StateRestricted, ErrAccountRestricted: StateRestricted, ErrIdentityVerify: StateRestricted, ErrAccessDenied: StateRestricted,
		ErrZeroQuota: StateZeroQuota, ErrRateLimit: "", ErrCredentialsExpired: "", ErrRouting: "",
	} {
		if got := cls.State(); got != want {
			t.Errorf("%s.State() = %q, want %q", cls, got, want)
		}
	}
}

func TestClassifyPassThrough(t *testing.T) {
	if Classify(nil, ErrContext{}) != nil {
		t.Fatal("nil must stay nil")
	}
	for _, err := range []error{context.Canceled, fmt.Errorf("dial: %w", context.DeadlineExceeded), errors.New("connection reset by peer")} {
		if got := Classify(err, ErrContext{}); got != err {
			t.Errorf("non-AWS error %v was rewrapped as %v", err, got)
		}
	}
	if !errors.Is(Classify(context.Canceled, ErrContext{}), context.Canceled) {
		t.Fatal("context.Canceled lost")
	}
}

func TestClassifyCredentialError(t *testing.T) {
	ce := &CredentialError{Kind: "expired", Method: AuthLogin, Profile: "dev", Hint: LoginHint(AuthLogin, "dev"), Err: errors.New("token has expired")}
	e := classOf(t, fmt.Errorf("opening: %w", ce), ErrContext{})
	if e.Class != ErrCredentialsExpired || e.Hint != "run `aws login --profile dev`" {
		t.Fatalf("got %+v", e)
	}
	var back *CredentialError
	if !errors.As(e, &back) || back != ce {
		t.Fatal("CredentialError not reachable")
	}
	ce.Kind = "missing"
	if e := classOf(t, ce, ErrContext{}); e.Class != ErrCredentialsInvalid {
		t.Fatalf("missing creds = %s", e.Class)
	}
}
