// Package analyzer records every model call and shows what was in its
// context: what the request is made of, how it differs from the previous
// one (which tells whether the prompt cache could be used), the reported
// usage, cost and latency.
//
// A Recorder keeps the calls; Analyzer is the extension that feeds it,
// with the agent's calls and those extensions make through
// session.AuxModel, such as the compactor's. A call is compared with the
// previous call of its conversation (Analyzer.Scope) and kind (its label).
// Since providers cache by content prefix across conversations, the
// Recorder also looks among all kept calls for the prefix the provider may
// still have cached, and compares it with the reported cache read.
// Recorder.Handler serves a web page with the analysis. The recorded
// requests hold the whole conversation: serve the page on a trusted
// address only; Serve listens on loopback only. Against DNS rebinding, the
// Handler answers only requests for a loopback host name, unless
// Recorder.AllowedHosts names others (for an app that serves it behind its
// own authentication). Recorder.OpenLog keeps the calls in a file across
// runs.
//
//	rec := &analyzer.Recorder{}
//	closeLog, err := rec.OpenLog("analyzer.jsonl")
//	...
//	defer closeLog()
//	sess, err := session.Open(ctx, store, "",
//		assistant,
//		compact.Compactor{Compact: compact.Model(m)},
//		analyzer.Analyzer{Recorder: rec, Scope: conversationID}, // last
//	)
//	...
//	serveCtx, stop := context.WithCancel(ctx)
//	url, wait, err := analyzer.Serve(serveCtx, "localhost:9000", rec.Handler())
//	...
//	defer func() { stop(); _ = wait() }()
package analyzer

import (
	"cmp"
	"context"
	"errors"
	"iter"
	"time"

	"github.com/xlanstar/harness/agent"
	"github.com/xlanstar/harness/ai"
	"github.com/xlanstar/harness/session"
)

// DefaultLabel labels the calls recorded by an Analyzer without a Label.
const DefaultLabel = "agent"

// Analyzer is a WrapModel extension that records every model call of the
// session in Recorder. Register it after every extension with model
// middleware (such as extension/limit and extension/otelsession):
// middleware registered first is outermost, so only the innermost sees the
// request as it is sent, after the transient changes of the others. It has
// no other hook, so its position constrains nothing else.
type Analyzer struct {
	Recorder *Recorder
	// Scope identifies the conversation, as llmproxy.Models.Scope does: a
	// call is compared with the previous call of its scope and label only.
	// Step IDs are content addressed, so two conversations that start alike
	// cannot be told apart without it. Give each session that a Recorder
	// serves its own Scope.
	Scope string
	// Label groups the agent's calls. Empty means DefaultLabel. An
	// auxiliary call is labeled by its purpose (agent.StepInfo.Purpose)
	// instead.
	Label string
	// Models gives, by the session's model ref, the context window of an
	// agent's call whose model reports none; otherwise the window comes
	// from the session's effective model (session.ModelInfoFrom).
	//
	// Deprecated: Set ContextWindow in the info of the session's models.
	Models map[string]ai.ModelInfo
}

// Name implements the optional extension name.
func (Analyzer) Name() string { return "analyzer" }

// Install implements session.Extension.
func (a Analyzer) Install(b *session.Builder) error {
	if a.Recorder == nil {
		return errors.New("analyzer: no recorder")
	}
	b.WrapModel(a.Middleware())
	return nil
}

// Middleware returns the recording middleware that Install registers.
func (a Analyzer) Middleware() agent.ModelMiddleware {
	label := a.Label
	if label == "" {
		label = DefaultLabel
	}
	return func(next agent.ModelFunc) agent.ModelFunc {
		return func(ctx context.Context, req ai.ChatRequest) iter.Seq2[ai.Chunk, error] {
			ctx = context.WithValue(ctx, recordedByKey{a.Recorder}, true)
			info, _ := session.ModelInfoFrom(ctx)
			// An auxiliary call is compared with the previous call of its
			// purpose, not with the agent's. The session's model and
			// instructions are not its own.
			if purpose := agent.StepFrom(ctx).Purpose; purpose != "" {
				src := callSource{scope: a.Scope, label: purpose, info: info}
				return a.Recorder.observe(ctx, src, req, next)
			}
			st := session.StateFrom(ctx)
			info.ContextWindow = cmp.Or(info.ContextWindow, a.Models[st.Model].ContextWindow)
			src := callSource{
				scope:    a.Scope,
				label:    label,
				modelRef: st.Model,
				info:     info,
				sections: st.Loadout().Sections,
			}
			return a.Recorder.observe(ctx, src, req, next)
		}
	}
}

// Wrap returns m recording its calls under label, with an empty scope, for
// models called outside the session's model middleware. A call that went
// through the middleware of an Analyzer with the same Recorder, such as
// compact.Model's, is recorded by that Analyzer only.
//
// Deprecated: Call the model through session.AuxModel, which an Analyzer
// records with its Scope, labeled by the purpose.
func (r *Recorder) Wrap(label string, m ai.ChatModel) ai.ChatModel {
	return wrapped{r: r, label: label, m: m}
}

type wrapped struct {
	r     *Recorder
	label string
	m     ai.ChatModel
}

func (w wrapped) Info() ai.ModelInfo { return w.m.Info() }

func (w wrapped) Stream(ctx context.Context, req ai.ChatRequest) iter.Seq2[ai.Chunk, error] {
	if ctx.Value(recordedByKey{w.r}) != nil {
		return w.m.Stream(ctx, req)
	}
	// No model ref or sections: the session's model and instructions are
	// not this model's.
	src := callSource{label: w.label, info: w.m.Info()}
	return w.r.observe(ctx, src, req, w.m.Stream)
}

// recordedByKey marks the context of a call that the Analyzer middleware
// of recorder already records, so that Wrap does not record it again.
type recordedByKey struct{ recorder *Recorder }

// callSource describes where a recorded call comes from.
type callSource struct {
	scope    string
	label    string
	modelRef string
	info     ai.ModelInfo
	// sections are the session's instructions the request carries; nil for
	// auxiliary calls and calls outside the session.
	sections []session.Section
}

// observe records the call when the stream ends, is stopped by the caller,
// or fails.
func (r *Recorder) observe(
	ctx context.Context,
	src callSource,
	req ai.ChatRequest,
	next func(context.Context, ai.ChatRequest) iter.Seq2[ai.Chunk, error],
) iter.Seq2[ai.Chunk, error] {
	return func(yield func(ai.Chunk, error) bool) {
		rec := Record{
			Scope:         src.scope,
			Label:         src.label,
			Step:          agent.StepFrom(ctx).StepID,
			ModelRef:      src.modelRef,
			Model:         req.Model,
			ContextWindow: src.info.ContextWindow,
			Thinking:      req.Thinking,
			MaxTokens:     req.MaxTokens,
			ToolChoice:    req.ToolChoice,
			CacheKey:      req.CacheKey,
			Start:         time.Now(),
		}
		var acc ai.Accumulator
		gotChunk := false
		defer func() {
			rec.DurationMS = time.Since(rec.Start).Milliseconds()
			resp := acc.Message()
			rec.Provider, rec.AnsweredBy, rec.StopReason, rec.Usage = resp.Provider, resp.Model, resp.StopReason, resp.Usage
			if !acc.IsComplete() && rec.Error == "" {
				rec.Aborted = true
			}
			var response *ai.Message
			if len(resp.Content) > 0 {
				response = &resp
			}
			r.add(rec, req.Messages, req.Tools, src.sections, response)
		}()
		for c, err := range next(ctx, req) {
			switch {
			case err != nil && rec.Error == "":
				rec.Error = err.Error()
			case err == nil:
				if !gotChunk {
					gotChunk = true
					rec.FirstChunkMS = time.Since(rec.Start).Milliseconds()
				}
				acc.Add(c)
			}
			if !yield(c, err) {
				return
			}
		}
	}
}
