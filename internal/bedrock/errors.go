package bedrock

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"

	awshttp "github.com/aws/aws-sdk-go-v2/aws/transport/http"
	"github.com/aws/smithy-go"

	"github.com/memcode-ai/memcode/internal/providers/provcore"
)

// ErrClass is the cause of a Bedrock failure, as far as AWS's response lets
// it be identified. Different 403s have different fixes; one generic "enable
// model access" message is wrong for most of them.
type ErrClass string

const (
	ErrCredentialsExpired  ErrClass = "credentials-expired"
	ErrCredentialsInvalid  ErrClass = "credentials-invalid"
	ErrWrongAccount        ErrClass = "wrong-account"
	ErrIAM                 ErrClass = "iam-denied"
	ErrAgreement           ErrClass = "agreement-required"
	ErrUseCaseForm         ErrClass = "use-case-required"
	ErrAccountRestricted   ErrClass = "account-restricted"
	ErrIdentityVerify      ErrClass = "identity-verification"
	ErrZeroQuota           ErrClass = "zero-quota"
	ErrRateLimit           ErrClass = "rate-limit"
	ErrCapacity            ErrClass = "capacity" // transient: AWS is out of on-demand capacity on this route
	ErrUnsupportedCapacity ErrClass = "unsupported-capability"
	ErrRouting             ErrClass = "routing-incompatible"
	ErrNotFound            ErrClass = "model-not-found"
	ErrAccessDenied        ErrClass = "access-denied" // a 403 whose cause AWS did not state
	ErrOther               ErrClass = "other"
)

// State maps a failure class onto the model's access state ("" = no change).
func (c ErrClass) State() AccessState {
	switch c {
	case ErrAgreement, ErrUseCaseForm:
		return StateAgreementRequired
	case ErrAccountRestricted, ErrIdentityVerify, ErrIAM, ErrAccessDenied:
		return StateRestricted
	case ErrZeroQuota:
		return StateZeroQuota
	}
	return ""
}

// Error is a classified Bedrock failure. AWS's own code, message and request
// id are preserved verbatim; Hint is memcode's remedy for the class.
type Error struct {
	Class     ErrClass
	Status    int
	Code      string // AWS error code (AccessDeniedException, …)
	Message   string // AWS's message, verbatim
	RequestID string
	Hint      string
	Err       error
}

// NoRetry reports that repeating the identical request cannot succeed until
// the user acts (credentials, agreement, IAM, quota, unsupported request).
// Throttling, capacity and unclassified failures may clear on their own.
func (e *Error) NoRetry() bool {
	switch e.Class {
	case ErrRateLimit, ErrCapacity, ErrOther, "":
		return false
	}
	return true
}

// NoRetry: a credential failure needs a login, not another attempt.
func (e *CredentialError) NoRetry() bool { return true }

func (e *Error) Error() string {
	var b strings.Builder
	b.WriteString("Bedrock ")
	if e.Code != "" {
		b.WriteString(e.Code)
	} else if e.Status != 0 {
		fmt.Fprintf(&b, "HTTP %d", e.Status)
	} else {
		b.WriteString("error")
	}
	if e.Message != "" {
		b.WriteString(": " + e.Message)
	}
	if e.RequestID != "" {
		b.WriteString(" (request id " + e.RequestID + ")")
	}
	if e.Hint != "" {
		b.WriteString(" — " + e.Hint)
	}
	return b.String()
}

func (e *Error) Unwrap() error { return e.Err }

// ErrContext is what the classifier knows about the failing call.
type ErrContext struct {
	Model     string // display name
	Region    string
	Account   string // account the binding expects
	Method    AuthMethod
	Profile   string
	ZeroQuota bool   // the access book shows a 0 applied quota for this route
	Route     string // "bedrock-runtime/messages", …
}

// Classify turns any Bedrock transport error (Converse/smithy, Anthropic or
// OpenAI SDK errors carrying a Bedrock body, credential errors) into a
// classified *Error. nil stays nil; an already-classified error is returned.
func Classify(err error, c ErrContext) error {
	if err == nil {
		return nil
	}
	var be *Error
	if errors.As(err, &be) {
		return err
	}
	var ce *CredentialError
	if errors.As(err, &ce) {
		cls := ErrCredentialsInvalid
		if ce.Kind == "expired" {
			cls = ErrCredentialsExpired
		}
		return &Error{Class: cls, Message: ce.Error(), Hint: ce.Hint, Err: err}
	}
	e := &Error{Err: err}
	var ae smithy.APIError
	if errors.As(err, &ae) {
		e.Code, e.Message = ae.ErrorCode(), ae.ErrorMessage()
	}
	defer func() { e.Message = Redact(e.Message) }()
	var re *awshttp.ResponseError
	if errors.As(err, &re) {
		e.RequestID = re.ServiceRequestID()
		e.Status = re.HTTPStatusCode()
	}
	if status, hdr, ok := provcore.APIErrorInfo(err); ok {
		if e.Status == 0 {
			e.Status = status
		}
		if hdr != nil {
			if e.RequestID == "" {
				e.RequestID = firstHeader(hdr, "x-amzn-requestid", "x-amzn-request-id", "x-request-id")
			}
			if e.Code == "" {
				e.Code = strings.SplitN(hdr.Get("x-amzn-errortype"), ":", 2)[0]
			}
		}
	}
	if e.Message == "" {
		e.Message = bodyMessage(provcore.ErrorBody(err))
	}
	if e.Message == "" && e.Code == "" && e.Status == 0 {
		return err // not an AWS response (network, context cancel): leave as is
	}
	classify(e, c)
	return e
}

func firstHeader(h http.Header, keys ...string) string {
	for _, k := range keys {
		if v := h.Get(k); v != "" {
			return v
		}
	}
	return ""
}

func bodyMessage(body string) string {
	body = strings.TrimSpace(body)
	if body == "" {
		return ""
	}
	var j struct {
		Message  string `json:"message"`
		MessageU string `json:"Message"`
		Error    any    `json:"error"`
	}
	if json.Unmarshal([]byte(body), &j) == nil {
		switch {
		case j.Message != "":
			return j.Message
		case j.MessageU != "":
			return j.MessageU
		}
		if m, ok := j.Error.(map[string]any); ok {
			if s, ok := m["message"].(string); ok {
				return s
			}
		}
	}
	if len(body) > 600 {
		body = body[:600] + "…"
	}
	return body
}

func classify(e *Error, c ErrContext) {
	msg := strings.ToLower(e.Message)
	code := strings.ToLower(e.Code)
	login := LoginHint(c.Method, c.Profile)
	name := c.Model
	if name == "" {
		name = "this model"
	}
	switch {
	case strings.Contains(code, "expiredtoken") || strings.Contains(msg, "security token included in the request is expired") || strings.Contains(msg, "token has expired"):
		e.Class, e.Hint = ErrCredentialsExpired, "credentials expired: "+login
	case strings.Contains(code, "unrecognizedclient") || strings.Contains(code, "invalidsignature") || strings.Contains(msg, "security token included in the request is invalid") || strings.Contains(msg, "invalid api key") || (e.Status == 401):
		e.Class, e.Hint = ErrCredentialsInvalid, "credentials were rejected: "+login
	case strings.Contains(msg, "model use case details have not been submitted") || strings.Contains(msg, "use case"):
		e.Class, e.Hint = ErrUseCaseForm, "this model's provider requires a one-time use-case form for the account; submit it in the Bedrock console (Model catalog → "+name+"), then run /bedrock test"
	case strings.Contains(msg, "aws-marketplace") || strings.Contains(msg, "subscription") || strings.Contains(msg, "agreement") || strings.Contains(msg, "offer"):
		e.Class, e.Hint = ErrAgreement, "the model's commercial agreement is not in place for this account; review and accept the offer for "+name+" in the Bedrock console (memcode never accepts agreements for you). If you did, the identity also needs aws-marketplace:ViewSubscriptions/Subscribe"
	case strings.Contains(msg, "verif") && (strings.Contains(msg, "identity") || strings.Contains(msg, "account")):
		e.Class, e.Hint = ErrIdentityVerify, "AWS requires additional account/identity verification before this account can run "+name+"; complete it in the AWS console or with AWS Support"
	case strings.Contains(msg, "not authorized to perform") || strings.Contains(msg, "no identity-based policy allows") || strings.Contains(msg, "explicit deny"):
		e.Class, e.Hint = ErrIAM, "the IAM identity lacks permission; grant bedrock:InvokeModel and bedrock:InvokeModelWithResponseStream on the model and inference profile ARNs (profiles need the foundation-model ARNs in every routed region)"
	case strings.Contains(msg, "your account is not authorized") || strings.Contains(msg, "account is not authorized") || strings.Contains(msg, "operation not allowed") || strings.Contains(msg, "account") && strings.Contains(msg, "restrict"):
		e.Class, e.Hint = ErrAccountRestricted, "AWS restricts this account from "+name+" (an account-level limit, not IAM or model access); check AWS Health / Support for the account"
	case code == "throttlingexception" || e.Status == http.StatusTooManyRequests || code == "servicequotaexceededexception":
		if c.ZeroQuota || strings.Contains(msg, "quota") && strings.Contains(msg, " 0") {
			e.Class, e.Hint = ErrZeroQuota, "the applied quota for "+name+" on this route is 0; request an increase in Service Quotas (memcode never requests one) or pick another routing with /bedrock"
		} else {
			e.Class, e.Hint = ErrRateLimit, "rate limited by Bedrock; retried with backoff — global routing usually has more headroom"
		}
	case strings.Contains(msg, "exceeded on-demand capacity") || strings.Contains(msg, "capacity") && e.Status == http.StatusServiceUnavailable || code == "serviceunavailableexception" || code == "modelnotreadyexception" || e.Status == http.StatusServiceUnavailable:
		e.Class, e.Hint = ErrCapacity, "Bedrock is temporarily out of on-demand capacity for "+name+" on "+c.Route+" (transient — not an access or quota problem). Retry shortly, or pin another target with /bedrock pin <model>; memcode never switches route on its own"
	case strings.Contains(msg, "on-demand throughput isn") || strings.Contains(msg, "inference profile"):
		e.Class, e.Hint = ErrRouting, name+" must be invoked through an inference profile in "+c.Region+"; choose geo or global routing in /bedrock"
	case strings.Contains(msg, "model identifier is invalid") || strings.Contains(msg, "isn't supported on this route") || strings.Contains(msg, "not supported in this region") || code == "resourcenotfoundexception":
		e.Class, e.Hint = ErrRouting, name+" is not served at this endpoint/region ("+c.Route+", "+c.Region+"); run /bedrock refresh"
	case strings.Contains(msg, "doesn't support") || strings.Contains(msg, "does not support") || strings.Contains(msg, "not supported"):
		e.Class, e.Hint = ErrUnsupportedCapacity, name+" rejected a capability memcode used ("+e.Message+"); it is recorded and the model is marked accordingly"
	case code == "accessdeniedexception" || e.Status == http.StatusForbidden:
		e.Class, e.Hint = ErrAccessDenied, "AWS denied inference without naming a cause. Discovery and agreement metadata can look fine while inference is still refused (zero applied quota, pending identity verification, account restrictions). Check `/bedrock status` for quotas, then the request id with AWS Support"
	default:
		e.Class = ErrOther
	}
}
