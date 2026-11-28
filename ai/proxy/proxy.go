// Package proxy is the protocol of an LLM proxy: a service that holds the
// provider keys and serves logical models (chat, classifier, image and
// embedding) to clients that hold none.
//
// The protocol carries this module's own types as JSON, so nothing is lost
// in translation: thinking signatures, tool calls, typed classifier
// answers, image bytes, the provider and model that actually answered,
// usage, ai.ErrContextOverflow, ai.ErrTransient and ai.ErrRefused.
//
//	GET  ModelsPath    the models the client may use, of every kind, as a
//	                   Catalog; ai.ModelInfo.Type tells the kind
//	POST StreamPath    an ai.ChatRequest whose Model is a logical model; the
//	                   reply is NDJSON, one Frame per line: chunks, then
//	                   either the final chunk or an error
//	POST ClassifyPath  an ai.ClassifierRequest whose Model is a logical
//	                   model; the reply is the ai.ClassifierResult
//	POST ImagesPath    an ai.ImageRequest whose Model is a logical model;
//	                   the reply is the ai.ImageResult
//	POST EmbeddingsPath
//	                   an ai.EmbeddingRequest whose Model is a logical
//	                   model; the reply is the ai.EmbeddingResult
//
// All are authorized with a bearer token. A failure before the reply
// starts, and any failure of a classifier, image or embedding call, is an
// HTTP error status with a Frame carrying the Error. Such a call that
// failed after it was billed carries its usage, and the provider and model
// that answered, in the Error; the client returns them in the result,
// together with the Error.
//
// The proxy's Error decides whether a failure is transient, by its code
// and whatever the status. A reply without one comes from a gateway in
// front of the proxy and is classified by its status and body as a
// provider's failure would be; so are an unreachable proxy and a
// connection dropped mid-reply. The caller's cancellation never is. A
// stream frame longer than Client.MaxFrameBytes fails the call.
//
// The client returns an error reply or frame as an ai.APIError wrapping
// the Error, if any: a retry policy reads the wait the provider asked for
// (Error.RetryAfter, which ErrorOf fills on the proxy side) or that a
// gateway's Retry-After header asks for, as it would a provider's.
//
// A call may carry an IdempotencyKeyHeader. A proxy that records answered
// calls answers a call with a key it has seen, and the same request, again
// from its record, without calling the provider or counting the tokens
// twice: so a client that crashed after the proxy answered but before it
// recorded the answer is not charged twice.
//
// Client, Model, ClassifierModel, ImageModel and EmbeddingModel are the
// client side; the
// proxy side builds its replies with WriteError, WriteFailure,
// StreamWriter and WriteResult. Authentication, routing, quotas and
// metering are the proxy's own (see examples/llmproxy).
package proxy

import (
	"encoding/json"
	"errors"
	"math"
	"time"

	"github.com/futurenestit/harness/ai"
)

// Paths of the protocol, relative to the proxy's base URL.
const (
	ModelsPath     = "/v1/models"
	StreamPath     = "/v1/stream"
	ClassifyPath   = "/v1/classify"
	ImagesPath     = "/v1/images"
	EmbeddingsPath = "/v1/embeddings"
)

// IdempotencyKeyHeader carries a call's idempotency key.
const IdempotencyKeyHeader = "Idempotency-Key"

// MaxKeyBytes is the longest idempotency key a proxy must accept.
const MaxKeyBytes = 256

// Frame is one line of a stream reply, and the body of an error reply of
// any call.
type Frame struct {
	Chunk *ai.Chunk `json:"chunk,omitempty"`
	Error *Error    `json:"error,omitempty"`
}

// Catalog is the body of a ModelsPath reply.
type Catalog struct {
	Models []ai.ModelInfo `json:"models"`
}

// Codes of the Errors this package defines. A proxy may send others;
// clients read them with errors.As.
const (
	CodeBadRequest      = "bad_request"
	CodeUnauthorized    = "unauthorized"
	CodeUnknownModel    = "unknown_model"
	CodeInProgress      = "in_progress" // a call with the same idempotency key is running
	CodeQuotaExceeded   = "quota_exceeded"
	CodeContextOverflow = "context_overflow"
	CodeTransient       = "transient_error"
	CodeRefused         = "refused"
	CodeUpstream        = "upstream_error"
)

// Error is a failure the proxy reports.
type Error struct {
	Code    string `json:"code"`
	Message string `json:"message"`
	// Usage is what a classifier, image or embedding call that failed was
	// billed; nil when it was not billed or the proxy does not know.
	Usage *ai.Usage `json:"usage,omitempty"`
	// Provider and Model are those that answered the billed call.
	Provider string `json:"provider,omitempty"`
	Model    string `json:"model,omitempty"`
	// RetryAfter is how long the client should wait before it sends the
	// call again, as the provider asked (ai.APIError); 0 when nobody
	// asked. It travels as retry_after_ms, rounded up.
	RetryAfter time.Duration `json:"-"`
}

// errorFields is Error without its methods, for its JSON methods.
type errorFields Error

// errorJSON is Error on the wire.
type errorJSON struct {
	errorFields
	RetryAfterMS int64 `json:"retry_after_ms,omitempty"`
}

// MarshalJSON writes RetryAfter in whole milliseconds, rounded up so that a
// client never waits less than asked.
func (e Error) MarshalJSON() ([]byte, error) {
	ms := int64(e.RetryAfter / time.Millisecond)
	if e.RetryAfter%time.Millisecond > 0 {
		ms++
	}
	return json.Marshal(errorJSON{errorFields: errorFields(e), RetryAfterMS: max(ms, 0)})
}

// UnmarshalJSON reads what MarshalJSON writes, and frames written before
// retry_after_ms.
func (e *Error) UnmarshalJSON(data []byte) error {
	var w errorJSON
	if err := json.Unmarshal(data, &w); err != nil {
		return err
	}
	*e = Error(w.errorFields)
	switch {
	case w.RetryAfterMS > int64(math.MaxInt64/time.Millisecond):
		e.RetryAfter = math.MaxInt64 // an excessive wait, not none
	case w.RetryAfterMS > 0:
		e.RetryAfter = time.Duration(w.RetryAfterMS) * time.Millisecond
	}
	return nil
}

func (e *Error) Error() string { return "llm proxy: " + e.Code + ": " + e.Message }

// Unwrap makes errors.Is(err, ai.ErrContextOverflow) hold on the client
// side, so that the kernel compacts and retries, errors.Is(err,
// ai.ErrTransient) for a retry policy, and errors.Is(err, ai.ErrRefused).
func (e *Error) Unwrap() error {
	switch e.Code {
	case CodeContextOverflow:
		return ai.ErrContextOverflow
	case CodeTransient:
		return ai.ErrTransient
	case CodeRefused:
		return ai.ErrRefused
	}
	return nil
}

// ErrorOf returns the Error that reports err, a failure of the model behind
// the proxy, to the client: CodeOf's code, err's message, and the wait the
// provider asked for in err's ai.APIError.
func ErrorOf(err error) *Error {
	e := &Error{Code: CodeOf(err), Message: err.Error()}
	if apiErr, ok := errors.AsType[*ai.APIError](err); ok {
		e.RetryAfter = apiErr.RetryAfter
	}
	return e
}

// apiError is the ai.APIError of e, received with HTTP status (0 in a
// stream), so that a client reads e's code and wait as it would a
// provider's.
func (e *Error) apiError(status int) *ai.APIError {
	return &ai.APIError{Status: status, Code: e.Code, Message: e.Message, RetryAfter: e.RetryAfter, Err: e}
}

// CodeOf returns the code that reports err, a failure of the model behind
// the proxy, to the client: the one that the client's Error unwraps back to
// the same sentinel.
func CodeOf(err error) string {
	switch {
	case errors.Is(err, ai.ErrContextOverflow):
		return CodeContextOverflow
	// Before transient: retrying a refusal gets the same refusal.
	case errors.Is(err, ai.ErrRefused):
		return CodeRefused
	case errors.Is(err, ai.ErrTransient):
		return CodeTransient
	}
	return CodeUpstream
}
