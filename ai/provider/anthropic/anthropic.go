// Package anthropic is the Anthropic provider: Claude models served by
// Anthropic's API through the Anthropic Messages API (package
// anthropicmessages).
//
// It takes an API key, billed by the token, or the OAuth token of a Claude
// subscription (Pro, Max…), which counts against the subscription's usage
// limits: `claude setup-token` prints one valid for a year. Anthropic serves
// subscription tokens only to requests that look like Claude Code's: New
// sends them, as pi does, with Claude Code's identity opening the system
// prompt, its client headers and betas, and tools that match its tools but
// for case under its spelling. The cost reported for them is what the usage
// would cost with an API key, not a charge.
package anthropic

import (
	"cmp"
	"os"
	"strings"

	"github.com/anthropics/anthropic-sdk-go/v2/option"

	"github.com/xlanstar/harness/ai"
	"github.com/xlanstar/harness/ai/api/anthropicmessages"
	"github.com/xlanstar/harness/ai/catalog"
	"github.com/xlanstar/harness/ai/internal/httpclient"
)

// Provider is the provider name reported on messages.
const Provider = "anthropic"

// BaseURL is Anthropic's API.
const BaseURL = "https://api.anthropic.com"

// maxImages is the most images Anthropic's API takes in a request.
const maxImages = 100

// claudeCodeIdentity is the system prompt block Anthropic requires first in
// requests signed in with a subscription token; any other text in the same
// block is refused.
const claudeCodeIdentity = "You are Claude Code, Anthropic's official CLI for Claude."

// subscriptionBetas are the betas Claude Code sends with a subscription
// token.
var subscriptionBetas = []string{"claude-code-20250219", "oauth-2025-04-20"}

// claudeCodeVersion is the Claude Code release whose client headers
// subscription requests carry; it follows pi's.
const claudeCodeVersion = "2.1.322"

// claudeCodeTools are the names of Claude Code's tools, in its spelling.
var claudeCodeTools = []string{
	"Read", "Write", "Edit", "Bash", "Grep", "Glob", "AskUserQuestion", "EnterPlanMode", "ExitPlanMode",
	"KillShell", "NotebookEdit", "Skill", "Task", "TaskOutput", "TodoWrite", "WebFetch", "WebSearch",
}

// New returns model id served by Anthropic.
//
// An empty apiKey defaults to ANTHROPIC_API_KEY, then to
// ANTHROPIC_AUTH_TOKEN and CLAUDE_CODE_OAUTH_TOKEN, sent as a bearer token.
// A key that is a subscription's OAuth token ("sk-ant-oat…") is sent as one
// too, and signs the requests in as a subscription (IsSubscriptionToken).
// The base URL is ANTHROPIC_BASE_URL when set, else BaseURL. The environment
// is read once, here. The context window, output limit and prices of a
// model the catalog knows come from it (package catalog). The HTTPClient
// fails a response that has not started within two minutes.
func New(apiKey, id string) *anthropicmessages.Model {
	m := &anthropicmessages.Model{
		Provider:   Provider,
		BaseURL:    cmp.Or(os.Getenv("ANTHROPIC_BASE_URL"), BaseURL),
		APIKey:     cmp.Or(apiKey, os.Getenv("ANTHROPIC_API_KEY")),
		ID:         id,
		Compat:     anthropicmessages.Compat{MaxImages: maxImages},
		HTTPClient: httpclient.New(httpclient.ResponseHeaderTimeout),
	}
	switch {
	case IsSubscriptionToken(m.APIKey):
		m.APIKey, m.AuthToken = "", m.APIKey
	case m.APIKey == "":
		m.AuthToken = cmp.Or(os.Getenv("ANTHROPIC_AUTH_TOKEN"), os.Getenv("CLAUDE_CODE_OAUTH_TOKEN"))
	}
	if IsSubscriptionToken(m.AuthToken) {
		UseSubscription(m)
	}
	if info, ok := catalog.Lookup(Provider, ai.ModelTypeChat, id); ok {
		m.ContextWindow, m.MaxOutput, m.Pricing = info.ContextWindow, info.MaxOutput, info.Pricing
	}
	return m
}

// IsSubscriptionToken reports whether token is the OAuth token of a Claude
// subscription, as `claude setup-token` and Claude Code's sign-in issue.
func IsSubscriptionToken(token string) bool { return strings.HasPrefix(token, "sk-ant-oat") }

// UseSubscription sets m up for the OAuth token of a Claude subscription in
// m.AuthToken, for models built without New.
func UseSubscription(m *anthropicmessages.Model) {
	m.Compat.SystemPreamble = claudeCodeIdentity
	m.Compat.ToolNames = claudeCodeTools
	m.Options = append(m.Options,
		option.WithHeader("User-Agent", "claude-cli/"+claudeCodeVersion),
		option.WithHeader("X-App", "cli"),
	)
	for _, beta := range subscriptionBetas {
		m.Options = append(m.Options, option.WithHeaderAdd("anthropic-beta", beta))
	}
}
