// Package llmproxy gives a session the chat models of an LLM proxy
// (ai/proxy): a service that holds the provider keys, so that the agent
// holds none.
//
// The proxy's catalog, or a list the application's control plane froze for
// the session, is read before Open (it is I/O); the extension registers one
// model per chat entry:
//
//	client := &proxy.Client{URL: url, Token: token}
//	models, err := client.Models(ctx)
//	if err != nil { ... }
//	sess, err := session.Open(ctx, store, head,
//		llmproxy.Models{Client: client, Models: models, Scope: conversationID},
//		...
//	)
//
// Each chat model is registered under its ID, the logical model the proxy
// serves; the first is the default, and session.SetModel switches between
// them. The catalog may also list classifier, image and embedding models
// (ai.ModelInfo.Type), which a session cannot answer with: they are not
// registered, and Models.ClassifierModel, Models.ImageModel and
// Models.EmbeddingModel give them, with the same keys, to the extensions
// and tools that call them.
//
// Only the logical model is sent: the proxy picks the provider, fails over
// and retries, so do not wrap the models in ai/retry. The provider and
// model that answered, and the usage, come back on the last chunk (or in
// the classifier, image or embedding result).
//
// # Idempotency
//
// A model call is sent with an idempotency key: Scope, then the step the
// call follows (agent.StepFrom), which the kernel keeps stable across
// recovery. When the agent crashes after the proxy answered but before the
// answer was recorded, the recovered call carries the same key, and a proxy
// that records its answers replays it instead of charging for it again.
//
// A classifier, image or embedding call made by a tool is keyed by the
// tool call's
// step (agent.StepFrom): a tool that makes more than one such call must
// set each model's Key to tell them apart, or the proxy answers the second
// from the record of the first when their requests are alike, and refuses
// it (proxy.CodeInProgress) while the first runs.
//
// Step IDs are content addressed, so two conversations that start alike
// share them: Scope (a conversation ID, for example) keeps their keys
// apart. Without Scope no key is sent. Calls outside a session's model
// call, such as the compactor's summaries, carry no step and go without a
// key.
//
// # Errors
//
// The proxy's errors are *proxy.Error, read with errors.As, inside an
// *ai.APIError with the reply's status and the wait the provider asked
// for; a context overflow is ai.ErrContextOverflow, so that the kernel
// compacts and retries, and a transient failure is ai.ErrTransient: one
// the proxy reports so, a gateway's 429 or 5xx, or a dropped connection
// (see ai/proxy).
package llmproxy

import (
	"context"
	"errors"

	"github.com/futurenestit/harness/agent"
	"github.com/futurenestit/harness/ai"
	"github.com/futurenestit/harness/ai/proxy"
	"github.com/futurenestit/harness/session"
)

// Name is the extension name.
const Name = "llmproxy"

// Models is the extension that registers the models of a proxy.
type Models struct {
	Client *proxy.Client
	// Models are the logical models the session may use. The chat ones are
	// each registered under their ID, the first being the default; the
	// others are skipped. Their infos are what the kernel sizes requests
	// and compaction by.
	Models []ai.ModelInfo
	// Scope keeps the idempotency keys of the conversation apart from
	// others' (see the package doc). Empty: no keys.
	Scope string
	// Key, if set, replaces the default key, Key(ctx, Scope), for a scope
	// known only at the time of the call.
	Key func(ctx context.Context) string
}

// Name implements the optional extension name.
func (Models) Name() string { return Name }

// Install implements session.Extension.
func (m Models) Install(b *session.Builder) error {
	if m.Client == nil {
		return errors.New("llmproxy: no Client")
	}
	if len(m.Models) == 0 {
		return errors.New("llmproxy: no Models")
	}
	hasChat := false
	for _, info := range m.Models {
		if info.Type != ai.ModelTypeChat {
			continue
		}
		b.AddModel(info.ID, m.Model(info))
		hasChat = true
	}
	if !hasChat {
		return errors.New("llmproxy: no chat Models")
	}
	return nil
}

// Model returns the proxy's model info.ID with the keys of the session's
// models, for a model the session does not call itself, such as the
// compactor's (compact.Model).
func (m Models) Model(info ai.ModelInfo) *proxy.Model {
	model := m.Client.Model(info)
	model.Key = m.keyFunc()
	return model
}

// ClassifierModel returns the proxy's classifier model info.ID with the
// keys of the session's models (see the package doc).
func (m Models) ClassifierModel(info ai.ModelInfo) *proxy.ClassifierModel {
	model := m.Client.ClassifierModel(info)
	model.Key = m.keyFunc()
	return model
}

// ImageModel returns the proxy's image model info.ID with the keys of the
// session's models, as ClassifierModel.
func (m Models) ImageModel(info ai.ModelInfo) *proxy.ImageModel {
	model := m.Client.ImageModel(info)
	model.Key = m.keyFunc()
	return model
}

// EmbeddingModel returns the proxy's embedding model info.ID with the keys
// of the session's models, as ClassifierModel.
func (m Models) EmbeddingModel(info ai.ModelInfo) *proxy.EmbeddingModel {
	model := m.Client.EmbeddingModel(info)
	model.Key = m.keyFunc()
	return model
}

func (m Models) keyFunc() func(ctx context.Context) string {
	if m.Key != nil {
		return m.Key
	}
	return func(ctx context.Context) string { return Key(ctx, m.Scope) }
}

// Key returns the idempotency key of the model call made with ctx: scope,
// then the step the call follows. It is empty without a scope or a step.
func Key(ctx context.Context, scope string) string {
	step := agent.StepFrom(ctx).StepID
	if scope == "" || step == "" {
		return ""
	}
	return scope + "/" + step
}
