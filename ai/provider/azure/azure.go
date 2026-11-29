// Package azure is the Azure OpenAI provider: deployments of an Azure
// OpenAI (Foundry) resource, served by its OpenAI-compatible v1 API.
//
// OpenAI models use the Responses API (New, package openairesponses; pi's
// "azure-openai-responses"); other models deployed on the resource, such as
// DeepSeek, use Chat Completions (NewCompletions, package
// openaicompletions). The deployment name is the model ID sent with each
// request.
package azure

import (
	"net/url"
	"os"
	"strings"

	"github.com/openai/openai-go/v3/option"

	"github.com/xlanstar/harness/ai/api/openaicompletions"
	"github.com/xlanstar/harness/ai/api/openairesponses"
	"github.com/xlanstar/harness/ai/internal/gpt"
	"github.com/xlanstar/harness/ai/internal/httpclient"
)

// Provider is the provider name reported on messages.
const Provider = "azure"

// New returns deployment, an OpenAI model, served by the Responses API.
//
// endpoint is the resource's endpoint ("https://NAME.openai.azure.com",
// with or without "/openai/v1") or its name. An empty apiKey defaults to
// AZURE_OPENAI_API_KEY, an empty endpoint to AZURE_OPENAI_BASE_URL, then to
// AZURE_OPENAI_RESOURCE_NAME. AZURE_OPENAI_API_VERSION, when set, is sent as
// the api-version query parameter, which the v1 API does not need.
//
// Without an endpoint the model fails each request with an error. The
// environment is read once, here. The HTTPClient fails a response that has
// not started within two minutes.
func New(apiKey, endpoint, deployment string) *openairesponses.Model {
	return &openairesponses.Model{
		Provider: Provider, BaseURL: BaseURL(endpoint), ID: deployment,
		Reasoning: gpt.IsReasoning(deployment), Options: requestOptions(apiKey),
		HTTPClient: httpclient.New(httpclient.ResponseHeaderTimeout),
	}
}

// NewCompletions returns deployment served by the Chat Completions API, for
// models other than OpenAI's. Arguments are as for New.
//
// Its Compat is the zero value: unlike OpenAI's, Azure's endpoint drops a
// developer message once reasoning_effort is set, so system messages keep
// the system role.
func NewCompletions(apiKey, endpoint, deployment string) *openaicompletions.Model {
	return &openaicompletions.Model{
		Provider: Provider, BaseURL: BaseURL(endpoint), ID: deployment,
		Reasoning: gpt.IsReasoning(deployment), Options: requestOptions(apiKey),
		HTTPClient: httpclient.New(httpclient.ResponseHeaderTimeout),
	}
}

// requestOptions authenticates with the api-key header, which Azure takes
// instead of a bearer token, and sets the API version.
func requestOptions(apiKey string) []option.RequestOption {
	if apiKey == "" {
		apiKey = os.Getenv("AZURE_OPENAI_API_KEY")
	}
	var opts []option.RequestOption
	if apiKey != "" {
		opts = append(opts, option.WithHeader("api-key", apiKey))
	}
	if v := os.Getenv("AZURE_OPENAI_API_VERSION"); v != "" {
		opts = append(opts, option.WithQuery("api-version", v))
	}
	return opts
}

// BaseURL returns the v1 API base URL of endpoint, a resource endpoint or
// name; empty defaults to AZURE_OPENAI_BASE_URL, then to
// AZURE_OPENAI_RESOURCE_NAME. Azure hosts without a path get
// "/openai/v1"; other URLs (proxies) are kept. It returns "" when there is
// no endpoint.
func BaseURL(endpoint string) string {
	endpoint = strings.TrimSpace(endpoint)
	if endpoint == "" {
		endpoint = strings.TrimSpace(os.Getenv("AZURE_OPENAI_BASE_URL"))
	}
	if endpoint == "" {
		endpoint = strings.TrimSpace(os.Getenv("AZURE_OPENAI_RESOURCE_NAME"))
	}
	if endpoint == "" {
		return ""
	}
	if !strings.Contains(endpoint, "://") {
		return "https://" + endpoint + ".openai.azure.com/openai/v1"
	}
	u, err := url.Parse(strings.TrimRight(endpoint, "/"))
	if err != nil {
		return endpoint
	}
	if isAzureHost(u.Hostname()) {
		switch strings.TrimRight(u.Path, "/") {
		case "", "/openai", "/openai/v1/responses", "/openai/v1/chat/completions":
			u.Path, u.RawQuery = "/openai/v1", ""
		}
	}
	return u.String()
}

// isAzureHost reports whether host is an Azure OpenAI or Foundry resource.
func isAzureHost(host string) bool {
	return strings.HasSuffix(host, ".openai.azure.com") ||
		strings.HasSuffix(host, ".cognitiveservices.azure.com") ||
		strings.HasSuffix(host, ".ai.azure.com")
}
