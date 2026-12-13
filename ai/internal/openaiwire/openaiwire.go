// Package openaiwire holds what the OpenAI APIs (Responses, Chat Completions
// and Images) share on the wire: building an isolated SDK connection,
// errors, images, tool arguments, schemas and request settings.
package openaiwire

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strings"

	sdk "github.com/openai/openai-go/v3"
	"github.com/openai/openai-go/v3/option"
	"github.com/openai/openai-go/v3/packages/param"
	"github.com/openai/openai-go/v3/packages/ssestream"
	"github.com/openai/openai-go/v3/shared"

	"github.com/xlanstar/harness/ai"
	"github.com/xlanstar/harness/ai/internal/overflow"
	"github.com/xlanstar/harness/ai/internal/transient"
)

// Conn is how a model reaches its server.
type Conn struct {
	API                       string // pi's name of the API, for errors
	Provider, APIKey, BaseURL string
	HTTPClient                *http.Client
	MaxRetries                *int // nil keeps the SDK's default
	Options                   []option.RequestOption
}

// RequestOptions returns the SDK options of c, for a service built without
// the SDK's environment defaults: nothing is read from the environment, so
// a provider never receives another's key. It fails when the provider or
// base URL is missing.
func (c Conn) RequestOptions() ([]option.RequestOption, error) {
	switch {
	case c.Provider == "":
		return nil, fmt.Errorf("%s: the provider name is not set", c.API)
	case c.BaseURL == "":
		return nil, fmt.Errorf("%s: BaseURL is not set", c.Provider)
	}
	opts := []option.RequestOption{option.WithBaseURL(c.BaseURL)}
	if c.APIKey != "" {
		opts = append(opts, option.WithAPIKey(c.APIKey))
	}
	if c.HTTPClient != nil {
		opts = append(opts, option.WithHTTPClient(c.HTTPClient))
	}
	if c.MaxRetries != nil {
		opts = append(opts, option.WithMaxRetries(max(*c.MaxRetries, 0)))
	}
	return append(opts, c.Options...), nil
}

// WrapError wraps a request or stream error, marking context overflows and
// transient failures. An error reply is an ai.APIError.
func WrapError(provider string, err error) error {
	sdkErr, ok := errors.AsType[*sdk.Error](err)
	if !ok {
		msg := err.Error()
		if streamErr, ok := errors.AsType[*ssestream.StreamError](err); ok {
			msg = string(streamErr.Event.Data)
		}
		wrapped := fmt.Errorf("%s: %w", provider, err)
		return transient.Wrap(overflow.Wrap(wrapped, 0, msg), 0, msg)
	}
	status, msg := sdkErr.StatusCode, sdkErr.Message
	if msg == "" {
		msg = strings.TrimSpace(sdkErr.RawJSON())
	}
	if msg == "" {
		msg = errorDetail(sdkErr.Response)
	}
	apiErr := &ai.APIError{
		Provider: provider, Status: status, Code: sdkErr.Code, Message: msg,
		Err: fmt.Errorf("%d %s: %s: %w", status, http.StatusText(status), msg, err),
	}
	if sdkErr.Response != nil {
		apiErr.RetryAfter = transient.RetryAfter(sdkErr.Response.Header)
	}
	msg = sdkErr.Code + " " + msg // codes such as context_length_exceeded are matched too
	return transient.Wrap(overflow.Wrap(apiErr, status, msg), status, msg)
}

// maxErrorBody bounds what errorDetail reads of an error reply.
const maxErrorBody = 64 << 10

// errorDetail returns the "detail" of an error reply without an "error"
// object, as the ChatGPT backend answers (`{"detail":"Unsupported
// parameter: temperature"}`): the SDK finds no message in it. The SDK has
// buffered the body; it is put back for whoever dumps the response.
func errorDetail(resp *http.Response) string {
	if resp == nil || resp.Body == nil {
		return ""
	}
	b, _ := io.ReadAll(io.LimitReader(resp.Body, maxErrorBody))
	resp.Body = io.NopCloser(io.MultiReader(bytes.NewReader(b), resp.Body))
	var body struct {
		Detail string `json:"detail"`
	}
	_ = json.Unmarshal(b, &body)
	return strings.TrimSpace(body.Detail)
}

// MediaURL returns the URL of an image or document part, a data URL for
// inline data.
func MediaURL(p ai.Part) string {
	if p.URL != "" {
		return p.URL
	}
	return "data:" + p.MediaType + ";base64," + base64.StdEncoding.EncodeToString(p.Data)
}

// ObjectArgs returns the arguments of a call if they are a JSON object, and
// "{}" otherwise.
func ObjectArgs(raw json.RawMessage) string {
	opensObject := len(raw) > 0 && raw[0] == '{'
	if !opensObject || !json.Valid(raw) {
		return "{}"
	}
	return string(raw)
}

// FunctionParameters decodes a JSON Schema for the SDK; invalid or empty
// schemas become an empty object schema. The APIs require a top-level
// "type":"object", which schemas from other sources (MCP) may omit.
func FunctionParameters(schema json.RawMessage) shared.FunctionParameters {
	var p shared.FunctionParameters
	if json.Unmarshal(schema, &p) != nil || p == nil {
		p = shared.FunctionParameters{}
	}
	p["type"] = "object"
	return p
}

// idUnsafeChar matches the characters tool call IDs may not hold.
var idUnsafeChar = regexp.MustCompile(`[^a-zA-Z0-9_-]`)

// SanitizeID replaces the characters tool call IDs may not hold with "_".
func SanitizeID(s string) string {
	// Every request maps each call ID of its history, and they are mostly
	// safe already: checking first spares the regexp and its copy.
	if !strings.ContainsFunc(s, isIDUnsafe) {
		return s
	}
	return idUnsafeChar.ReplaceAllString(s, "_")
}

// isIDUnsafe reports whether idUnsafeChar matches r.
func isIDUnsafe(r rune) bool {
	isSafe := r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '_' || r == '-'
	return !isSafe
}

// maxCacheKeyLength is the longest prompt_cache_key OpenAI accepts.
const maxCacheKeyLength = 64

// CacheKey returns the prompt_cache_key for a request's CacheKey, cut to
// the length OpenAI accepts (as pi does) rather than failing a request
// whose key only helps routing.
func CacheKey(key string) param.Opt[string] {
	if key == "" {
		return param.Opt[string]{}
	}
	runes := []rune(key)
	return param.NewOpt(string(runes[:min(len(runes), maxCacheKeyLength)]))
}

// Float returns the SDK option of an optional setting.
func Float(v *float64) param.Opt[float64] {
	if v == nil {
		return param.Opt[float64]{}
	}
	return param.NewOpt(*v)
}

// SchemaObject decodes the schema of an OutputSchema, which Validate
// checked is a JSON object, for SDK fields that take a map.
func SchemaObject(s ai.OutputSchema) map[string]any {
	var schema map[string]any
	_ = json.Unmarshal(s.Schema, &schema)
	return schema
}
