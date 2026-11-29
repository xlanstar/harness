// Package bedrock is the Amazon Bedrock provider: every Bedrock chat model,
// served through the Bedrock Converse API (package bedrockconverse).
//
// The region and credentials come from the AWS configuration, which the
// AWS SDK resolves when the first request is made (AWS_REGION, AWS_PROFILE,
// AWS_BEARER_TOKEN_BEDROCK, an IAM role…).
package bedrock

import (
	"github.com/xlanstar/harness/ai"
	"github.com/xlanstar/harness/ai/api/bedrockconverse"
	"github.com/xlanstar/harness/ai/catalog"
	"github.com/xlanstar/harness/ai/internal/httpclient"
)

// Provider is the provider name reported on messages.
const Provider = "bedrock"

// maxImages is the most images the Converse API takes in a request.
const maxImages = 20

// New returns model id served by Bedrock in region; an empty region
// defaults to the region of an inference profile ARN id, then to the AWS
// configuration. The context window, output limit, prices and image input
// of a model the catalog knows come from it (package catalog). The
// HTTPClient fails a response that has not started within two minutes.
func New(region, id string) *bedrockconverse.Model {
	m := &bedrockconverse.Model{
		Provider: Provider, Region: region, ID: id, Compat: bedrockconverse.Compat{MaxImages: maxImages},
		HTTPClient: httpclient.New(httpclient.ResponseHeaderTimeout),
	}
	if info, ok := catalog.Lookup(Provider, ai.ModelTypeChat, id); ok {
		m.ContextWindow, m.MaxOutput, m.Pricing, m.TextOnly = info.ContextWindow, info.MaxOutput, info.Pricing, !info.Images
	}
	return m
}
