// Package bedrockconverse implements the Amazon Bedrock Converse API (pi's
// "bedrock-converse-stream") as an ai.ChatModel on the official AWS SDK.
// Converse serves every Bedrock chat model behind one request shape, and is
// the only API for some of them (Nova, Llama, Cohere, older Mistral).
//
// The provider name is an input (package bedrock fills it in). Unlike the
// other APIs, endpoint and credentials default to the AWS configuration
// (region, credential chain, AWS_BEARER_TOKEN_BEDROCK), as the API is AWS's
// own.
//
// Converse cannot forbid tool calls: ai.ToolChoiceNone sends no tools when
// the history has no tool calls, and otherwise the tools with the automatic
// choice, as the API requires them to replay the calls. The model may then
// call a tool anyway; callers that forbid it block the call (a ToolGate).
package bedrockconverse

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"iter"
	"net/http"
	"regexp"
	"strings"
	"sync"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/aws/retry"
	"github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/service/bedrockruntime"
	"github.com/aws/smithy-go/auth/bearer"

	"github.com/xlanstar/harness/ai"
	"github.com/xlanstar/harness/ai/api/cache"
	"github.com/xlanstar/harness/ai/internal/claude"
)

// Model is a model served by the Bedrock Converse API. It is safe for
// concurrent use; the client is built on first use from the fields below,
// so later changes to them have no effect.
type Model struct {
	// ID is a model or inference profile ID, e.g. "us.amazon.nova-pro-v1:0"
	// or "global.anthropic.claude-sonnet-4-6", or an inference profile ARN.
	ID string
	// Region defaults to the region of an ARN ID, then to the AWS
	// configuration (AWS_REGION, profile).
	Region string
	// APIKey is a Bedrock API key sent as a bearer token. Default: what the
	// SDK resolves, AWS_BEARER_TOKEN_BEDROCK, then the AWS credential chain
	// (SigV4).
	APIKey string
	// BaseURL overrides the regional endpoint (VPC endpoint, proxy).
	BaseURL string
	// Provider is the reported provider name (required). Thinking
	// signatures are only replayed to the same provider name.
	Provider      string
	ContextWindow int // default 128k; when set, maxTokens is kept within it
	MaxOutput     int // default maxTokens (default: the model's maximum)
	// TextOnly replaces images with a note, for models without vision.
	TextOnly   bool
	Compat     Compat
	Pricing    ai.Pricing
	HTTPClient *http.Client
	// Config is the AWS configuration. Default: config.LoadDefaultConfig.
	// Its retry settings do not apply (see Options).
	Config *aws.Config
	// Options are extra client options, applied after the fields above. The
	// SDK's own retries are off, as package retry repeats calls; setting
	// Retryer or RetryMaxAttempts here turns them on, and the two multiply.
	Options []func(*bedrockruntime.Options)
	// AdditionalFields are model-specific request fields
	// (additionalModelRequestFields), applied over the adapter's own.
	AdditionalFields map[string]any
	// Cache is the prompt cache retention (default cache.Short). Cache
	// points are sent to the model families that take them (Claude, Nova);
	// cache.Long sets a one hour TTL on Claude.
	Cache cache.Retention

	mu           sync.Mutex
	cachedClient *bedrockruntime.Client
}

// Compat describes how a model departs from the Converse API's common
// ground. The zero value has no limits.
type Compat struct {
	// MaxImages is the most images a request may carry; older ones are
	// replaced with a note. 0 is no limit.
	MaxImages int
}

const defaultContextWindow = 128_000

// Info implements ai.ChatModel.
func (m *Model) Info() ai.ModelInfo {
	return ai.ModelInfo{
		Provider: m.Provider, ID: m.ID,
		ContextWindow: cmp.Or(m.ContextWindow, defaultContextWindow), MaxOutput: m.MaxOutput,
		Thinking: claude.IsModel(m.ID) && claude.HasThinking(m.ID) || isNova2(m.ID) || isGPT(m.ID),
		Images:   !m.TextOnly, Documents: hasDocuments(m.ID), Tools: true, Pricing: m.Pricing,
	}
}

// hasDocuments reports whether model id reads documents. Converse turns
// documents into what each model reads, so every model takes them but
// Claude before 3.5, which Bedrock still passes PDFs to as they are.
func hasDocuments(id string) bool { return !claude.IsModel(id) || claude.HasDocuments(id) }

// isNova2 reports an Amazon Nova 2 model, which takes a reasoning effort.
func isNova2(id string) bool { return strings.Contains(id, "amazon.nova-2") }

// isGPT reports an OpenAI model (gpt-oss, GPT-5 and later).
func isGPT(id string) bool { return strings.Contains(id, "openai.gpt-") }

func supportsCachePoints(id string) bool {
	return claude.IsModel(id) || strings.Contains(id, "amazon.nova")
}

var arnRegion = regexp.MustCompile(`^arn:aws(?:-[a-z0-9-]+)?:bedrock:([a-z0-9-]+):`)

// client returns the Bedrock Runtime client, built on first use.
func (m *Model) client(ctx context.Context) (*bedrockruntime.Client, error) {
	if m.Provider == "" {
		return nil, errors.New("bedrock-converse-stream: the provider name is not set")
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.cachedClient != nil {
		return m.cachedClient, nil
	}
	cfg, err := m.awsConfig(ctx)
	if err != nil {
		return nil, err
	}
	opts := []func(*bedrockruntime.Options){func(o *bedrockruntime.Options) {
		if m.BaseURL != "" {
			o.BaseEndpoint = aws.String(m.BaseURL)
		}
		if m.HTTPClient != nil {
			o.HTTPClient = m.HTTPClient
		}
		// The limit is in the retryer, not in RetryMaxAttempts, which would
		// also cap a Retryer that Options set.
		o.Retryer, o.RetryMaxAttempts = retry.AddWithMaxAttempts(o.Retryer, 1), 0
		if m.APIKey != "" {
			o.BearerAuthTokenProvider = bearer.StaticTokenProvider{Token: bearer.Token{Value: m.APIKey}}
			o.AuthSchemePreference = []string{"httpBearerAuth"}
		}
	}}
	m.cachedClient = bedrockruntime.NewFromConfig(cfg, append(opts, m.Options...)...)
	return m.cachedClient, nil
}

// awsConfig returns a copy of m.Config, or the default configuration, in
// the model's region.
func (m *Model) awsConfig(ctx context.Context) (aws.Config, error) {
	var cfg aws.Config
	if m.Config != nil {
		cfg = m.Config.Copy()
	} else {
		var err error
		if cfg, err = config.LoadDefaultConfig(ctx); err != nil {
			return aws.Config{}, fmt.Errorf("%s: load aws config: %w", m.Provider, err)
		}
	}
	switch arn := arnRegion.FindStringSubmatch(m.ID); {
	case m.Region != "":
		cfg.Region = m.Region
	case arn != nil:
		// The profile lives in its region, whatever AWS_REGION says.
		cfg.Region = arn[1]
	}
	return cfg, nil
}

// Stream implements ai.ChatModel.
func (m *Model) Stream(ctx context.Context, req ai.ChatRequest) iter.Seq2[ai.Chunk, error] {
	return func(yield func(ai.Chunk, error) bool) {
		if err := req.Validate(); err != nil {
			yield(ai.Chunk{}, err)
			return
		}
		client, err := m.client(ctx)
		if err != nil {
			yield(ai.Chunk{}, err)
			return
		}
		out, err := client.ConverseStream(ctx, m.convert(req))
		if err != nil {
			yield(ai.Chunk{}, m.wrapError(err))
			return
		}
		stream := out.GetStream()
		defer func() { _ = stream.Close() }()
		m.readStream(stream, yield)
	}
}
