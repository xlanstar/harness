// Package otelsession traces a session with OpenTelemetry: every model
// call and tool call is a span, and run events are span events.
//
// Spans follow the OpenTelemetry semantic conventions for generative AI
// (v1.41, still in development): model calls are "chat {model}" spans (see
// ai/otelmodel), tool calls "execute_tool {tool}" spans, and Tracing.Run
// wraps a run in an "invoke_agent" span. Spans nest through the context:
// tool and model spans are children of the span in Run's context, and a
// nested call (agent.ExecuteTool) or a sub-agent's call is a child of the
// call that made it. Tracing.Conversation ties the spans of one
// conversation together, and the model spans of calls an extension makes
// through session.AuxModel name their purpose.
//
//	tracing := otelsession.Tracing{Agent: "coder", Conversation: id} // the global TracerProvider
//	sess, err := session.Open(ctx, store, head,
//		tracing, // before the middleware its spans cover
//		compact.Compactor{Compact: compact.Model(m)},
//		assistant,
//	)
//	for ev, err := range tracing.Run(ctx, sess) {
//		...
//	}
//
// The package depends on the OpenTelemetry API only; the application
// chooses the SDK and exporter. Prompts, completions, tool arguments and
// results are not recorded unless Tracing.RecordContent is set.
//
// This is production telemetry. extension/analyzer is the local
// diagnostic that keeps whole requests to explain the context and the
// prompt cache; the two are independent.
package otelsession

import (
	"context"
	"errors"
	"iter"
	"unicode/utf8"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"

	"github.com/xlanstar/harness/agent"
	"github.com/xlanstar/harness/ai"
	"github.com/xlanstar/harness/ai/otelmodel"
	"github.com/xlanstar/harness/session"
)

// Name is the extension name.
const Name = "otelsession"

// scope is the instrumentation scope of the tool and run spans.
const scope = "github.com/xlanstar/harness/extension/otelsession"

// Attribute keys and values of semantic conventions v1.41 (gen_ai.*), and
// the keys this package adds (agent.*).
const (
	keyOperationName  = "gen_ai.operation.name"
	keyAgentName      = "gen_ai.agent.name"
	keyConversationID = "gen_ai.conversation.id"
	keyToolName       = "gen_ai.tool.name"
	keyToolCallID     = "gen_ai.tool.call.id"
	keyToolArguments  = "gen_ai.tool.call.arguments"
	keyToolResult     = "gen_ai.tool.call.result"
	keyErrorType      = "error.type"

	keyRunCause      = "agent.run.cause"
	keyDoneReason    = "agent.done.reason"
	keyStepID        = "agent.step.id"
	keyPendingCalls  = "agent.pending_calls"
	keySuspendReason = "agent.suspend.reason"
	keyCallPurpose   = "agent.call.purpose"

	operationTool  = "execute_tool"
	operationAgent = "invoke_agent"

	errorTool           = "tool_error"
	errorOutcomeUnknown = "outcome_unknown" // agent.IsAmbiguous

	eventAborted   = "aborted"
	eventSuspended = "suspended"
)

//nolint:gosec // G101: attribute keys naming token counts, not credentials
const (
	keyInputTokens  = "gen_ai.usage.input_tokens"
	keyOutputTokens = "gen_ai.usage.output_tokens"
)

// Tracing is the extension that traces the session. The zero value traces
// to the global TracerProvider without content.
//
// Register it before the extensions whose middleware its spans should
// cover, usually all of them. Middleware registered first is outermost, so
// its spans then cover what that middleware does: a budget that fails a
// model call, a timeout that makes a tool's outcome unknown, a call
// extension/uncertain skips. Model spans show the request before the
// transient changes of inner middleware; extension/analyzer, registered
// after every model middleware, shows the request as sent.
//
// Model spans cover one model call of the kernel or of session.AuxModel:
// retries and fallbacks inside the model (ai/retry, ai/fallback) are part
// of it. A call of session.AuxModel has agent.call.purpose, its
// agent.StepInfo.Purpose, so that a compaction summary is not taken for
// the agent's call. Tool spans cover the execution only (WrapTool):
// validation and gates come before, and a blocked call has no span. A call
// recovery records as ambiguous without running it has none either. An
// error result is an error status, with error.type outcome_unknown when
// agent.IsAmbiguous; an error result of a call the run cancelled gets an
// "aborted" event instead, as a cancelled model call does, unless it is
// ambiguous.
//
// Run events go to the span in the context of the run, whether Run made it
// or the application did: run_start, compacted and done, with what the
// event says (agent.* attributes; a suspended run's done lists the pending
// calls). Observers run inside the kernel's event delivery, so they do
// nothing but add span events. A failed automatic compaction is not an
// event; to see it, record it from compact.Compactor.OnFailure, for
// example with trace.SpanFromContext(ctx).RecordError(err).
type Tracing struct {
	// TracerProvider creates the spans. Nil means otel.GetTracerProvider();
	// the global provider forwards to the one set later with
	// otel.SetTracerProvider.
	TracerProvider trace.TracerProvider
	// Agent is the gen_ai.agent.name of Run's span, and part of its name.
	// Optional.
	Agent string
	// Conversation is the gen_ai.conversation.id of Run's span and of model
	// spans, for example the ID the application keeps the conversation
	// under. Optional. Tool spans do not have it: the conventions do not
	// list it for them, and they are children of the run's span.
	Conversation string
	// RecordContent records the content of model calls (see
	// otelmodel.Config.RecordContent) and the arguments and result of tool
	// calls (gen_ai.tool.call.arguments, gen_ai.tool.call.result; an error
	// result is the status description instead). Off by default: content
	// may hold personal data and secrets.
	RecordContent bool
	// MaxContentBytes bounds each recorded content attribute. Default:
	// otelmodel.DefaultMaxContentBytes.
	MaxContentBytes int
}

var _ session.Extension = Tracing{}

// Name implements the optional extension name.
func (Tracing) Name() string { return Name }

// Install implements session.Extension.
func (t Tracing) Install(b *session.Builder) error {
	b.WrapModel(t.modelMiddleware)
	b.WrapTool(t.toolMiddleware)
	b.Observe(observe)
	return nil
}

// Model returns m with its calls traced like the session's, without the
// conversation and purpose. A call that went through the model middleware
// of a Tracing, such as compact.Model's, gets that middleware's span only.
//
// Deprecated: Call models on the session's behalf through
// session.AuxModel, whose calls the model middleware traces with their
// conversation and purpose; wrap models called outside a session with
// otelmodel.Wrap.
func (t Tracing) Model(m ai.ChatModel) ai.ChatModel {
	return tracedOnceModel{model: m, traced: otelmodel.Wrap(m, t.modelConfig())}
}

// tracedKey marks the context of a model call that the model middleware
// of a Tracing traces. Any Tracing's counts, not only one with the same
// config: a call needs one chat span, the middleware's has the
// conversation and purpose besides, and Tracing values have no identity
// (comparing their TracerProviders could panic).
type tracedKey struct{}

// tracedOnceModel traces the calls that no Tracing's model middleware
// traces, so that each call has one chat span.
type tracedOnceModel struct {
	model  ai.ChatModel
	traced ai.ChatModel
}

func (m tracedOnceModel) Info() ai.ModelInfo { return m.model.Info() }

func (m tracedOnceModel) Stream(ctx context.Context, req ai.ChatRequest) iter.Seq2[ai.Chunk, error] {
	if ctx.Value(tracedKey{}) != nil {
		return m.model.Stream(ctx, req)
	}
	return m.traced.Stream(ctx, req)
}

func (t Tracing) modelConfig() otelmodel.Config {
	return otelmodel.Config{
		TracerProvider:  t.TracerProvider,
		RecordContent:   t.RecordContent,
		MaxContentBytes: t.MaxContentBytes,
	}
}

func (t Tracing) tracer() trace.Tracer {
	tp := t.TracerProvider
	if tp == nil {
		tp = otel.GetTracerProvider()
	}
	return tp.Tracer(scope)
}

func (t Tracing) maxContentBytes() int {
	if t.MaxContentBytes > 0 {
		return t.MaxContentBytes
	}
	return otelmodel.DefaultMaxContentBytes
}

func (t Tracing) modelMiddleware(next agent.ModelFunc) agent.ModelFunc {
	return func(ctx context.Context, req ai.ChatRequest) iter.Seq2[ai.Chunk, error] {
		info, _ := session.ModelInfoFrom(ctx)
		rest := funcModel{info: info, stream: next, attrs: t.modelAttributes(ctx)}
		ctx = context.WithValue(ctx, tracedKey{}, true)
		return otelmodel.Wrap(rest, t.modelConfig()).Stream(ctx, req)
	}
}

// modelAttributes are the attributes this package adds to the model span
// of the call in ctx.
func (t Tracing) modelAttributes(ctx context.Context) []attribute.KeyValue {
	var attrs []attribute.KeyValue
	if t.Conversation != "" {
		attrs = append(attrs, attribute.String(keyConversationID, t.Conversation))
	}
	if purpose := agent.StepFrom(ctx).Purpose; purpose != "" {
		attrs = append(attrs, attribute.String(keyCallPurpose, purpose))
	}
	return attrs
}

// funcModel is the rest of the model middleware chain as an ai.ChatModel.
// It sets attrs on the span otelmodel started, found in the context of
// its call, which keeps the session's notions out of the ai module.
type funcModel struct {
	info   ai.ModelInfo
	stream agent.ModelFunc
	attrs  []attribute.KeyValue
}

func (m funcModel) Info() ai.ModelInfo { return m.info }

func (m funcModel) Stream(ctx context.Context, req ai.ChatRequest) iter.Seq2[ai.Chunk, error] {
	if len(m.attrs) > 0 {
		trace.SpanFromContext(ctx).SetAttributes(m.attrs...)
	}
	return m.stream(ctx, req)
}

func (t Tracing) toolMiddleware(next agent.ToolFunc) agent.ToolFunc {
	return func(ctx context.Context, call agent.Call) agent.Result {
		ctx, span := t.tracer().Start(ctx, operationTool+" "+call.Name,
			trace.WithSpanKind(trace.SpanKindInternal),
			trace.WithAttributes(
				attribute.String(keyOperationName, operationTool),
				attribute.String(keyToolName, call.Name),
				attribute.String(keyToolCallID, call.ID),
			))
		defer span.End()
		shouldRecordContent := t.RecordContent && span.IsRecording()
		if shouldRecordContent {
			span.SetAttributes(attribute.String(keyToolArguments, truncate(string(call.Args), t.maxContentBytes())))
		}
		r := next(ctx, call)
		t.endTool(ctx, span, r, shouldRecordContent)
		return r
	}
}

// endTool records how a tool call ended (see Tracing).
func (t Tracing) endTool(ctx context.Context, span trace.Span, r agent.Result, shouldRecordContent bool) {
	if r.Suspend != nil {
		span.AddEvent(eventSuspended, trace.WithAttributes(attribute.String(keySuspendReason, r.Suspend.Reason)))
		return
	}
	var text string
	if shouldRecordContent {
		text = truncate(r.Text(), t.maxContentBytes())
	}
	switch {
	case agent.IsAmbiguous(r):
		span.SetAttributes(attribute.String(keyErrorType, errorOutcomeUnknown))
		span.SetStatus(codes.Error, text)
	case r.IsError && errors.Is(ctx.Err(), context.Canceled):
		span.AddEvent(eventAborted)
	case r.IsError:
		span.SetAttributes(attribute.String(keyErrorType, errorTool))
		span.SetStatus(codes.Error, text)
	case shouldRecordContent:
		span.SetAttributes(attribute.String(keyToolResult, text))
	}
}

// observe adds run events to the span of the run's context.
func observe(ctx context.Context, ev agent.Event) {
	span := trace.SpanFromContext(ctx)
	if !span.IsRecording() {
		return
	}
	var attrs []attribute.KeyValue
	switch ev.Kind {
	case agent.RunStart:
		attrs = append(attrs, attribute.String(keyRunCause, ev.Reason))
	case agent.Compacted:
		attrs = append(attrs, attribute.String(keyStepID, ev.StepID))
	case agent.Done:
		attrs = append(attrs, attribute.String(keyDoneReason, ev.Reason))
		if len(ev.Pending) > 0 {
			attrs = append(attrs, attribute.StringSlice(keyPendingCalls, ev.Pending))
		}
	default:
		return
	}
	span.AddEvent(string(ev.Kind), trace.WithAttributes(attrs...))
}

// Run runs sess inside an invoke_agent span ("invoke_agent {Agent}"), the
// parent of the run's model and tool spans and the span of its events. The
// span holds the usage of the run (what State.Usage grew by: model calls,
// tools, compaction and custom steps, such as billed failed summaries) and
// fails with the error that ended the run: the model error of Done.Err, or
// the error Run yields. Stopping the loop early aborts the run, as with
// sess.Run.
//
// Applications that want other attributes on the span start their own and
// call sess.Run under it: the extension records the same spans and events.
func (t Tracing) Run(ctx context.Context, sess *session.Session) iter.Seq2[agent.Event, error] {
	return func(yield func(agent.Event, error) bool) {
		name := operationAgent
		attrs := []attribute.KeyValue{attribute.String(keyOperationName, operationAgent)}
		if t.Agent != "" {
			name += " " + t.Agent
			attrs = append(attrs, attribute.String(keyAgentName, t.Agent))
		}
		if t.Conversation != "" {
			attrs = append(attrs, attribute.String(keyConversationID, t.Conversation))
		}
		ctx, span := t.tracer().Start(ctx, name, trace.WithSpanKind(trace.SpanKindInternal), trace.WithAttributes(attrs...))
		before := sess.State().Usage
		var runErr error
		defer func() { endRun(span, before, sess.State().Usage, runErr) }()
		for ev, err := range sess.Run(ctx) {
			switch {
			case err != nil:
				runErr = err
			case ev.Kind == agent.Done && ev.Err != nil:
				runErr = ev.Err
			}
			if !yield(ev, err) {
				return
			}
		}
	}
}

// endRun records on the run's span what the run used, after minus before,
// and the error it ended with, then ends the span.
func endRun(span trace.Span, before, after ai.Usage, runErr error) {
	span.SetAttributes(
		attribute.Int(keyInputTokens, inputTokens(after)-inputTokens(before)),
		attribute.Int(keyOutputTokens, after.Output-before.Output),
	)
	if runErr != nil {
		span.SetAttributes(attribute.String(keyErrorType, otelmodel.ErrorType(runErr)))
		span.SetStatus(codes.Error, runErr.Error())
	}
	span.End()
}

// inputTokens counts cached input too, as the conventions ask.
func inputTokens(u ai.Usage) int { return u.Input + u.CacheRead + u.CacheWrite }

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
