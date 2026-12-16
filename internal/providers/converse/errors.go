package converse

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

func init() {
	// Teach the shared retry kernel / classifier Bedrock's error shape.
	provcore.RegisterErrorInfo(ClassifyError)
	provcore.RegisterErrorBody(errorBody)
}

// codeStatus maps Bedrock runtime exception codes onto HTTP-ish statuses the
// shared retry kernel understands (429/5xx retry; 4xx don't).
var codeStatus = map[string]int{
	"AccessDeniedException":         http.StatusForbidden,
	"UnrecognizedClientException":   http.StatusForbidden,
	"ExpiredTokenException":         http.StatusForbidden,
	"ThrottlingException":           http.StatusTooManyRequests,
	"ServiceQuotaExceededException": http.StatusTooManyRequests, // "resubmit your request later"
	"ValidationException":           http.StatusBadRequest,
	"ResourceNotFoundException":     http.StatusNotFound,
	"ConflictException":             http.StatusConflict,
	"ModelTimeoutException":         http.StatusRequestTimeout, // classifies as timeout; not retried inline
	"ModelNotReadyException":        http.StatusServiceUnavailable,
	"ServiceUnavailableException":   http.StatusServiceUnavailable,
	"InternalServerException":       http.StatusInternalServerError,
	"ModelErrorException":           http.StatusBadGateway, // the model failed processing: upstream error
	"ModelStreamErrorException":     http.StatusBadGateway,
}

// ClassifyError maps an AWS error (smithy APIError code, else the HTTP
// response status) to an HTTP-ish status for the shared retry kernel, plus
// the response header when one is available. ok is false for non-AWS errors.
// Its signature is provcore.ErrorInfoExtractor, so it is registered directly.
func ClassifyError(err error) (status int, header http.Header, ok bool) {
	if err == nil {
		return 0, nil, false
	}
	var re *awshttp.ResponseError
	if errors.As(err, &re) && re.Response != nil && re.Response.Response != nil {
		header = re.Response.Header
		status = re.Response.StatusCode
	}
	var ae smithy.APIError
	if errors.As(err, &ae) {
		if s, known := codeStatus[ae.ErrorCode()]; known {
			return s, header, true
		}
		if status == 0 {
			status = http.StatusBadRequest
			if ae.ErrorFault() == smithy.FaultServer {
				status = http.StatusInternalServerError
			}
		}
		return status, header, true
	}
	if status != 0 {
		return status, header, true
	}
	return 0, nil, false
}

// errorBody renders a Bedrock error as the JSON envelope provcore.Classify
// parses ({"error":{"code","message"}}).
func errorBody(err error) (string, bool) {
	var ae smithy.APIError
	if !errors.As(err, &ae) {
		return "", false
	}
	b, merr := json.Marshal(map[string]any{"error": map[string]string{
		"code": ae.ErrorCode(), "message": ae.ErrorMessage(),
	}})
	if merr != nil {
		return "", false
	}
	return string(b), true
}

// apiError keeps a readable "<backend> <Code>: <message> (request id …)"
// message while unwrapping to the original AWS error (smithy APIError /
// awshttp.ResponseError), so errors.As and the retry kernel see it.
type apiError struct {
	msg string
	err error
}

func (e *apiError) Error() string { return e.msg }
func (e *apiError) Unwrap() error { return e.err }

// overflowError is a context-window overflow that also unwraps to the
// original AWS error.
type overflowError struct {
	*provcore.ContextOverflowError
	err error
}

func (e *overflowError) Unwrap() []error { return []error{e.ContextOverflowError, e.err} }

// isOverflow extends provcore's phrasing list with Bedrock's own.
func isOverflow(msg string) bool {
	m := strings.ToLower(msg)
	return provcore.IsOverflowMessage(msg) ||
		strings.Contains(m, "input is too long") ||
		strings.Contains(m, "too many input tokens") ||
		strings.Contains(m, "context window") ||
		strings.Contains(m, "input length exceeds")
}

func (a *Adapter) wrapErr(err error) error {
	var ae smithy.APIError
	if !errors.As(err, &ae) {
		var re *awshttp.ResponseError
		if errors.As(err, &re) {
			return &apiError{msg: fmt.Sprintf("%s: %v", a.backend(), err), err: err}
		}
		return fmt.Errorf("%s: %w", a.backend(), err)
	}
	if ae.ErrorCode() == "ValidationException" && isOverflow(ae.ErrorMessage()) {
		return &overflowError{
			ContextOverflowError: &provcore.ContextOverflowError{Backend: a.backend(), Message: ae.ErrorMessage()},
			err:                  err,
		}
	}
	msg := fmt.Sprintf("%s %s: %s", a.backend(), ae.ErrorCode(), ae.ErrorMessage())
	var re *awshttp.ResponseError
	if errors.As(err, &re) && re.RequestID != "" {
		msg += " (request id " + re.RequestID + ")"
	}
	return &apiError{msg: msg, err: err}
}
