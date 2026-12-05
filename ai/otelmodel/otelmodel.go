// Package otelmodel traces model calls with OpenTelemetry.
//
// Wrap returns a model whose every Stream call is a span named after the
// OpenTelemetry semantic conventions for generative AI ("chat {model}", kind
// client), with the request model, the provider, the model and provider
// that answered, the finish reason, the token usage, the time to the first
// chunk and, on failure, the error and the HTTP status of its ai.APIError. The attribute keys follow semantic
// conventions v1.41, which are still in development; they are defined here
// rather than taken from a semconv package, so that a change of the
// conventions is a change of this package only. A call its caller cancels
// or stops reading gets an "aborted" event instead of an error status: an
// abort is the user's choice, and counting it as an error would hide real
// failures.
//
//	m = otelmodel.Wrap(m, otelmodel.Config{}) // the global TracerProvider
//
// WrapClassifier, WrapImage and WrapEmbedding trace the other model kinds
// the same way: one client span per call, "classify {model}",
// "generate_content {model}" and "embeddings {model}", with the request
// model, the provider, the model and provider that answered, the token
// usage and, on failure, the error. They have no finish reason and no time
// to the first chunk: their result comes whole.
//
// The package depends on the OpenTelemetry API only: the application
// chooses the SDK and the exporter, and without them the global provider
// is a no-op.
//
// Prompts and completions of chat calls are not recorded unless
// Config.RecordContent is set (see Config); those of other calls never are.
//
// A session's model calls are traced by extension/otelsession, which uses
// this package from its model middleware. Wrap is for models called outside
// the session, such as the compactor's, and for services that use ai on
// its own. Do not also wrap a session's model, or its calls are traced
// twice.
package otelmodel

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"iter"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"

	"github.com/xlanstar/harness/ai"
)

// scope is the instrumentation scope of the spans.
const scope = "github.com/xlanstar/harness/ai/otelmodel"

// DefaultMaxContentBytes is the default Config.MaxContentBytes.
const DefaultMaxContentBytes = 32 << 10

// Attribute keys and values of semantic conventions v1.41 (gen_ai.*), and
// the keys this package adds.
const (
	keyOperationName    = "gen_ai.operation.name"
	keyProviderName     = "gen_ai.provider.name"
	keyRequestModel     = "gen_ai.request.model"
	keyResponseModel    = "gen_ai.response.model"
	keyFinishReasons    = "gen_ai.response.finish_reasons"
	keyTimeToFirstChunk = "gen_ai.response.time_to_first_chunk"
	keyInputMessages    = "gen_ai.input.messages"
	keyOutputMessages   = "gen_ai.output.messages"
	keyRequestTemp      = "gen_ai.request.temperature"
	keyRequestTopP      = "gen_ai.request.top_p"
	keyRequestStop      = "gen_ai.request.stop_sequences"
	keyOutputType       = "gen_ai.output.type"
	keyErrorType        = "error.type"
	// keyHTTPStatusCode is the conventions' HTTP attribute, for the status
	// of a failed call's ai.APIError.
	keyHTTPStatusCode = "http.response.status_code"

	// keyCostUSD has no convention: the cost the provider reported or the
	// adapter computed from ai.ModelInfo.Pricing.
	keyCostUSD = "llm.usage.cost_usd"

	operationChat = "chat"
	// outputTypeJSON is the output type of a request with an OutputSchema.
	outputTypeJSON = "json"
	// operationGenerateContent is the conventions' operation for
	// multimodal output, such as images.
	operationGenerateContent = "generate_content"
	// operationClassify is this package's own: the conventions have no
	// operation for classification.
	operationClassify   = "classify"
	operationEmbeddings = "embeddings"
	// eventAborted marks a call cancelled by its caller, which is not an
	// error of the model.
	eventAborted = "aborted"
)

//nolint:gosec // G101: attribute keys naming token counts, not credentials
const (
	keyRequestMaxTokens   = "gen_ai.request.max_tokens"
	keyInputTokens        = "gen_ai.usage.input_tokens"
	keyOutputTokens       = "gen_ai.usage.output_tokens"
	keyCacheReadTokens    = "gen_ai.usage.cache_read.input_tokens"
	keyCacheCreatedTokens = "gen_ai.usage.cache_creation.input_tokens"
	keyReasoningTokens    = "gen_ai.usage.reasoning.output_tokens"
)

// Config says where spans go and what they hold. The zero value is ready
// to use.
type Config struct {
	// TracerProvider creates the spans. Nil means otel.GetTracerProvider(),
	// read when the model is wrapped; the global provider forwards to the
	// one set later with otel.SetTracerProvider.
	TracerProvider trace.TracerProvider
	// RecordContent records the request's messages (gen_ai.input.messages)
	// and the reply (gen_ai.output.messages) as JSON, in the form of the
	// conventions. They may hold personal data and secrets, so they are
	// off by default. Image and document data and thinking signatures are
	// never recorded.
	//
	// It applies to chat calls only: a classifier's state and images, an
	// image prompt and texts to embed can be large and private, and the
	// conventions define message content for chat only.
	RecordContent bool
	// MaxContentBytes bounds what RecordContent records: each text, tool
	// argument and tool result is cut to it, and only the newest messages
	// that fit in it are kept, at least the last one. Default:
	// DefaultMaxContentBytes.
	MaxContentBytes int
}

func (c Config) maxContentBytes() int {
	if c.MaxContentBytes > 0 {
		return c.MaxContentBytes
	}
	return DefaultMaxContentBytes
}

// Wrap returns m with each call traced under c. Info is m's.
func Wrap(m ai.ChatModel, c Config) ai.ChatModel {
	return &model{next: m, config: c, tracer: c.tracer()}
}

func (c Config) tracer() trace.Tracer {
	tp := c.TracerProvider
	if tp == nil {
		tp = otel.GetTracerProvider()
	}
	return tp.Tracer(scope)
}

type model struct {
	next   ai.ChatModel
	config Config
	tracer trace.Tracer
}

func (m *model) Info() ai.ModelInfo { return m.next.Info() }

func (m *model) Stream(ctx context.Context, req ai.ChatRequest) iter.Seq2[ai.Chunk, error] {
	return func(yield func(ai.Chunk, error) bool) {
		info := m.next.Info()
		requested := req.Model
		if requested == "" {
			requested = info.ID
		}
		attrs := []attribute.KeyValue{
			attribute.String(keyOperationName, operationChat),
			attribute.String(keyProviderName, providerName(info.Provider)),
			attribute.String(keyRequestModel, requested),
		}
		attrs = append(attrs, requestAttributes(req)...)
		ctx, span := m.tracer.Start(ctx, spanName(operationChat, requested),
			trace.WithSpanKind(trace.SpanKindClient), trace.WithAttributes(attrs...))
		c := call{span: span, start: time.Now(), limit: m.config.maxContentBytes()}
		if m.config.RecordContent && span.IsRecording() {
			c.acc = &ai.Accumulator{}
			span.SetAttributes(attribute.String(keyInputMessages, encodeMessages(req.Messages, inputMessage, c.limit)))
		}
		defer func() { c.end(ctx) }()
		for chunk, err := range m.next.Stream(ctx, req) {
			c.observe(chunk, err)
			if !yield(chunk, err) {
				c.isStopped = true
				return
			}
		}
	}
}

func spanName(operation, model string) string {
	if model == "" {
		return operation
	}
	return operation + " " + model
}

// call is the state of one traced call.
type call struct {
	span      trace.Span
	start     time.Time
	limit     int
	acc       *ai.Accumulator // nil unless content is recorded
	hasChunk  bool
	isFinal   bool
	isStopped bool // the caller stopped reading
	err       error
}

func (c *call) observe(chunk ai.Chunk, err error) {
	if err != nil {
		if c.err == nil {
			c.err = err
		}
		return
	}
	if !c.hasChunk {
		c.hasChunk = true
		c.span.SetAttributes(attribute.Float64(keyTimeToFirstChunk, time.Since(c.start).Seconds()))
	}
	if c.acc != nil {
		c.acc.Add(chunk)
	}
	if chunk.Provider != "" {
		c.span.SetAttributes(attribute.String(keyProviderName, providerName(chunk.Provider)))
	}
	if chunk.Model != "" {
		c.span.SetAttributes(attribute.String(keyResponseModel, chunk.Model))
	}
	if chunk.IsFinal() {
		c.isFinal = true
		c.span.SetAttributes(attribute.StringSlice(keyFinishReasons, []string{string(chunk.StopReason)}))
		if chunk.Usage != nil {
			c.span.SetAttributes(usageAttributes(*chunk.Usage)...)
		}
	}
}

// end records how the call ended and ends the span.
func (c *call) end(ctx context.Context) {
	defer c.span.End()
	if c.acc != nil && c.hasChunk {
		out := []ai.Message{c.acc.Message()}
		c.span.SetAttributes(attribute.String(keyOutputMessages, encodeMessages(out, outputMessage, c.limit)))
	}
	switch {
	case c.err == nil && c.isFinal:
	case errors.Is(ctx.Err(), context.Canceled):
		c.span.AddEvent(eventAborted)
	case c.err != nil:
		fail(c.span, c.err)
	case c.isStopped:
		c.span.AddEvent(eventAborted)
	default:
		fail(c.span, ai.ErrIncomplete)
	}
}

// WrapClassifier returns m with each Classify call traced under c. Info is
// m's.
func WrapClassifier(m ai.ClassifierModel, c Config) ai.ClassifierModel {
	return &classifierModel{next: m, tracer: c.tracer()}
}

type classifierModel struct {
	next   ai.ClassifierModel
	tracer trace.Tracer
}

func (m *classifierModel) Info() ai.ModelInfo { return m.next.Info() }

func (m *classifierModel) Classify(ctx context.Context, req ai.ClassifierRequest) (ai.ClassifierResult, error) {
	start := spanStart{operation: operationClassify, info: m.next.Info(), model: req.Model}
	return traceWhole(ctx, m.tracer, start, func(ctx context.Context) (ai.ClassifierResult, answerer, error) {
		res, err := m.next.Classify(ctx, req)
		return res, answerer{usage: res.Usage, provider: res.Provider, model: res.Model}, err
	})
}

// WrapImage returns m with each Generate call traced under c. Info is m's.
func WrapImage(m ai.ImageModel, c Config) ai.ImageModel {
	return &imageModel{next: m, tracer: c.tracer()}
}

type imageModel struct {
	next   ai.ImageModel
	tracer trace.Tracer
}

func (m *imageModel) Info() ai.ModelInfo { return m.next.Info() }

func (m *imageModel) Generate(ctx context.Context, req ai.ImageRequest) (ai.ImageResult, error) {
	start := spanStart{operation: operationGenerateContent, info: m.next.Info(), model: req.Model}
	return traceWhole(ctx, m.tracer, start, func(ctx context.Context) (ai.ImageResult, answerer, error) {
		res, err := m.next.Generate(ctx, req)
		return res, answerer{usage: res.Usage, provider: res.Provider, model: res.Model}, err
	})
}

// WrapEmbedding returns m with each Embed call traced under c. Info is m's.
func WrapEmbedding(m ai.EmbeddingModel, c Config) ai.EmbeddingModel {
	return &embeddingModel{next: m, tracer: c.tracer()}
}

type embeddingModel struct {
	next   ai.EmbeddingModel
	tracer trace.Tracer
}

func (m *embeddingModel) Info() ai.ModelInfo { return m.next.Info() }

func (m *embeddingModel) Embed(ctx context.Context, req ai.EmbeddingRequest) (ai.EmbeddingResult, error) {
	start := spanStart{operation: operationEmbeddings, info: m.next.Info(), model: req.Model}
	return traceWhole(ctx, m.tracer, start, func(ctx context.Context) (ai.EmbeddingResult, answerer, error) {
		res, err := m.next.Embed(ctx, req)
		return res, answerer{usage: res.Usage, provider: res.Provider, model: res.Model}, err
	})
}

// spanStart is what the span of a call knows before the call.
type spanStart struct {
	operation string
	info      ai.ModelInfo
	model     string // requested; empty means info.ID
}

// answerer is who answered a call, and at what cost.
type answerer struct {
	usage           ai.Usage
	provider, model string
}

// traceWhole traces a call whose result comes whole, not streamed.
func traceWhole[R any](
	ctx context.Context,
	tracer trace.Tracer,
	start spanStart,
	call func(context.Context) (R, answerer, error),
) (R, error) {
	requested := cmp.Or(start.model, start.info.ID)
	ctx, span := tracer.Start(ctx, spanName(start.operation, requested),
		trace.WithSpanKind(trace.SpanKindClient), trace.WithAttributes(
			attribute.String(keyOperationName, start.operation),
			attribute.String(keyProviderName, providerName(start.info.Provider)),
			attribute.String(keyRequestModel, requested),
		))
	defer span.End()
	res, by, err := call(ctx)
	// Read even on failure: a billed call that failed still reports its
	// usage.
	if by.provider != "" {
		span.SetAttributes(attribute.String(keyProviderName, providerName(by.provider)))
	}
	if by.model != "" {
		span.SetAttributes(attribute.String(keyResponseModel, by.model))
	}
	if by.usage != (ai.Usage{}) {
		span.SetAttributes(usageAttributes(by.usage)...)
	}
	switch {
	case err == nil:
	case errors.Is(ctx.Err(), context.Canceled):
		span.AddEvent(eventAborted)
	default:
		fail(span, err)
	}
	return res, err
}

// requestAttributes returns the settings req asked for; the adapter may
// drop sampling the model rejects.
func requestAttributes(req ai.ChatRequest) []attribute.KeyValue {
	var attrs []attribute.KeyValue
	if req.MaxTokens > 0 {
		attrs = append(attrs, attribute.Int(keyRequestMaxTokens, req.MaxTokens))
	}
	if req.Temperature != nil {
		attrs = append(attrs, attribute.Float64(keyRequestTemp, *req.Temperature))
	}
	if req.TopP != nil {
		attrs = append(attrs, attribute.Float64(keyRequestTopP, *req.TopP))
	}
	if len(req.Stop) > 0 {
		attrs = append(attrs, attribute.StringSlice(keyRequestStop, req.Stop))
	}
	if req.OutputSchema != nil {
		attrs = append(attrs, attribute.String(keyOutputType, outputTypeJSON))
	}
	return attrs
}

// usageAttributes returns the token usage. Input tokens include the cached
// ones, as the conventions ask; ai.Usage.Input does not. Output tokens
// include the reasoning ones, as both do.
func usageAttributes(u ai.Usage) []attribute.KeyValue {
	attrs := []attribute.KeyValue{
		attribute.Int(keyInputTokens, u.Input+u.CacheRead+u.CacheWrite),
		attribute.Int(keyOutputTokens, u.Output),
	}
	if u.CacheRead > 0 {
		attrs = append(attrs, attribute.Int(keyCacheReadTokens, u.CacheRead))
	}
	if u.CacheWrite > 0 {
		attrs = append(attrs, attribute.Int(keyCacheCreatedTokens, u.CacheWrite))
	}
	if u.Reasoning > 0 {
		attrs = append(attrs, attribute.Int(keyReasoningTokens, u.Reasoning))
	}
	if u.CostUSD > 0 {
		attrs = append(attrs, attribute.Float64(keyCostUSD, u.CostUSD))
	}
	return attrs
}

func fail(span trace.Span, err error) {
	span.SetAttributes(attribute.String(keyErrorType, ErrorType(err)))
	if apiErr, ok := errors.AsType[*ai.APIError](err); ok && apiErr.Status != 0 {
		span.SetAttributes(attribute.Int(keyHTTPStatusCode, apiErr.Status))
	}
	span.SetStatus(codes.Error, err.Error())
}

// ErrorType returns the error.type recorded for err: a low-cardinality
// name for the ai errors a policy acts on (context_overflow, refused,
// transient, incomplete), timeout and canceled for an ended context, and
// "_OTHER", the conventions' fallback, for the rest. Other spans of the
// same calls (an agent's run) can use it to agree with the model spans.
func ErrorType(err error) string {
	switch {
	case errors.Is(err, ai.ErrContextOverflow):
		return "context_overflow"
	// Before transient, as in proxy.CodeOf: retrying a refusal gets the
	// same refusal.
	case errors.Is(err, ai.ErrRefused):
		return "refused"
	case errors.Is(err, ai.ErrTransient):
		return "transient"
	case errors.Is(err, ai.ErrIncomplete):
		return "incomplete"
	case errors.Is(err, context.DeadlineExceeded):
		return "timeout"
	case errors.Is(err, context.Canceled):
		return "canceled"
	}
	return "_OTHER"
}

// providerName returns the gen_ai.provider.name of an ai provider name:
// the conventions' name where it differs from the one of ai/provider, the
// name itself otherwise.
func providerName(provider string) string {
	switch provider {
	case "bedrock":
		return "aws.bedrock"
	case "azure":
		return "azure.ai.openai"
	case "google":
		return "gcp.gemini"
	}
	return provider
}

// message and part are the conventions' JSON form of messages
// (gen-ai-input-messages.json, gen-ai-output-messages.json).
type message struct {
	Role         string `json:"role"`
	Parts        []part `json:"parts"`
	FinishReason string `json:"finish_reason,omitempty"`
}

type part struct {
	Type      string `json:"type"`
	Content   string `json:"content,omitempty"`
	ID        string `json:"id,omitempty"`
	Name      string `json:"name,omitempty"`
	Arguments any    `json:"arguments,omitempty"`
	Response  string `json:"response,omitempty"`
	Modality  string `json:"modality,omitempty"`
	MIMEType  string `json:"mime_type,omitempty"`
	URI       string `json:"uri,omitempty"`
}

func inputMessage(m ai.Message, limit int) message {
	if m.Role == ai.RoleTool {
		return message{Role: string(m.Role), Parts: []part{{
			Type: "tool_call_response", ID: m.ToolCallID, Response: truncate(m.Text(), limit),
		}}}
	}
	return message{Role: string(m.Role), Parts: parts(m.Content, limit)}
}

func outputMessage(m ai.Message, limit int) message {
	return message{Role: string(ai.RoleAssistant), Parts: parts(m.Content, limit), FinishReason: string(m.StopReason)}
}

func parts(ps []ai.Part, limit int) []part {
	out := make([]part, 0, len(ps))
	for _, p := range ps {
		switch {
		case p.Type == ai.PartText:
			out = append(out, part{Type: "text", Content: truncate(p.Text, limit)})
		case p.Type == ai.PartThinking && !p.Redacted: // redacted thinking is opaque data
			out = append(out, part{Type: "reasoning", Content: truncate(p.Text, limit)})
		case p.Type == ai.PartToolCall && p.ToolCall != nil:
			out = append(out, part{
				Type:      "tool_call",
				ID:        p.ToolCall.ID,
				Name:      p.ToolCall.Name,
				Arguments: arguments(p.ToolCall.Args, limit),
			})
		case p.Type == ai.PartImage && p.URL != "":
			out = append(out, part{Type: "uri", Modality: "image", MIMEType: p.MediaType, URI: truncate(p.URL, limit)})
		case p.Type == ai.PartImage:
			out = append(out, part{Type: "image", MIMEType: p.MediaType}) // the data is left out
		case p.Type == ai.PartDocument && p.URL != "":
			out = append(out, part{
				Type:     "uri",
				Modality: "document",
				MIMEType: p.MediaType,
				Name:     p.Name,
				URI:      truncate(p.URL, limit),
			})
		case p.Type == ai.PartDocument:
			out = append(out, part{Type: "document", MIMEType: p.MediaType, Name: p.Name}) // the data is left out
		}
	}
	return out
}

// arguments returns args as JSON, or cut to limit as a string.
func arguments(args json.RawMessage, limit int) any {
	if len(args) <= limit && json.Valid(args) {
		return args
	}
	return truncate(string(args), limit)
}

// encodeMessages encodes, as converted by convert, the newest messages
// whose JSON fits in limit bytes, and at least the last one. Messages are
// converted newest first and only until the limit is reached: a long
// history's older messages are dropped anyway, and converting them all
// would make every recorded call cost the whole history.
func encodeMessages(msgs []ai.Message, convert func(ai.Message, int) message, limit int) string {
	var encoded [][]byte
	size := len("[]")
	for _, m := range slices.Backward(msgs) {
		b, err := json.Marshal(convert(m, limit))
		if err != nil {
			continue
		}
		if len(encoded) > 0 && size+len(b)+1 > limit {
			break
		}
		encoded = append(encoded, b)
		size += len(b) + 1
	}
	var out strings.Builder
	out.Grow(size)
	out.WriteByte('[')
	for i, b := range slices.Backward(encoded) {
		if i < len(encoded)-1 {
			out.WriteByte(',')
		}
		out.Write(b)
	}
	out.WriteByte(']')
	return out.String()
}

// truncate cuts s to at most limit bytes, at a rune boundary, marking the
// cut with "…".
func truncate(s string, limit int) string {
	if len(s) <= limit {
		return s
	}
	cut := limit
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut] + "…"
}
