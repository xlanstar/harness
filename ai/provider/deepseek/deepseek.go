// Package deepseek is the DeepSeek provider: its models over Chat
// Completions (package openaicompletions), as pi serves them.
//
// Reasoning is replayed in reasoning_content, which DeepSeek requires on
// every earlier assistant message of a request with tools, and the cache
// reads come from prompt_cache_hit_tokens.
package deepseek

import (
	"cmp"
	"os"

	"github.com/xlanstar/harness/ai"
	"github.com/xlanstar/harness/ai/api/openaicompletions"
	"github.com/xlanstar/harness/ai/catalog"
	"github.com/xlanstar/harness/ai/internal/effort"
	"github.com/xlanstar/harness/ai/internal/httpclient"
)

// Provider is the provider name reported on messages.
const Provider = "deepseek"

// BaseURL is DeepSeek's OpenAI-format API.
const BaseURL = "https://api.deepseek.com"

// compat is how DeepSeek departs from the standard Chat Completions API
// (https://api-docs.deepseek.com/api/create-chat-completion): the output
// limit is max_tokens, response_format has no json_schema, and thinking
// mode rejects forced tool calls.
var compat = openaicompletions.Compat{
	LegacyMaxTokens:          true,
	EmptyReasoningContent:    true,
	NoThinkingWhenToolForced: true,
	NoJSONSchema:             true,
}

// New returns model id (e.g. "deepseek-flash") served by DeepSeek. An empty
// apiKey defaults to DEEPSEEK_API_KEY, read once, here. The context window,
// output limit, prices and image input of a model the catalog knows come
// from it (package catalog); other ids are taken to think, as every current
// DeepSeek model does. The HTTPClient fails a response that has not started
// within two minutes.
func New(apiKey, id string) *openaicompletions.Model {
	m := &openaicompletions.Model{
		Provider: Provider, BaseURL: BaseURL, APIKey: cmp.Or(apiKey, os.Getenv("DEEPSEEK_API_KEY")), ID: id,
		Reasoning: true, Efforts: efforts(), Compat: compat,
		HTTPClient: httpclient.New(httpclient.ResponseHeaderTimeout),
	}
	if info, ok := catalog.Lookup(Provider, ai.ModelTypeChat, id); ok {
		m.ContextWindow, m.MaxOutput, m.Pricing = info.ContextWindow, info.MaxOutput, info.Pricing
		m.Reasoning, m.TextOnly = info.Thinking, !info.Images
	}
	return m
}

// efforts maps the thinking levels onto the efforts DeepSeek takes: low,
// high and max, with "none" for off. DeepSeek maps medium up to high
// itself; asking for low instead keeps the rule of every adapter, never to
// spend more than asked (effort.Clamp). A new map each time: the model's
// owner may change it.
func efforts() map[ai.Thinking]string {
	out := map[ai.Thinking]string{ai.ThinkingOff: "none"}
	for _, t := range []ai.Thinking{
		ai.ThinkingMinimal, ai.ThinkingLow, ai.ThinkingMedium, ai.ThinkingHigh, ai.ThinkingXHigh, ai.ThinkingMax,
	} {
		out[t] = string(effort.Clamp(t, ai.ThinkingLow, ai.ThinkingHigh, ai.ThinkingMax))
	}
	return out
}
