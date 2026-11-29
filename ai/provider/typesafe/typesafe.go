// Package typesafe is the TypeSafe provider: its System One decision models
// (Jev) at api.typesafe.ai, through package systemone. TypeSafe serves no
// chat models.
package typesafe

import (
	"cmp"
	"os"

	"github.com/xlanstar/harness/ai/api/systemone"
	"github.com/xlanstar/harness/ai/internal/httpclient"
)

// Provider is the provider name reported on results.
const Provider = "typesafe"

// BaseURL is TypeSafe's API.
const BaseURL = "https://api.typesafe.ai/v1"

// New returns decision model id (e.g. "jev-latest") served by TypeSafe.
//
// An empty apiKey defaults to TYPESAFE_API_KEY, read once, here. Images go
// as TypeSafe's experimental assets; models without image input (e.g.
// "jev-1.14.0") reject them, so set the model's ImageInput to
// systemone.ImageInputNone for those. Pricing is left to the caller. The
// HTTPClient fails a response that has not started within ten minutes: a
// result is sent only once it is ready.
func New(apiKey, id string) *systemone.Model {
	return &systemone.Model{
		Provider: Provider, BaseURL: BaseURL, APIKey: cmp.Or(apiKey, os.Getenv("TYPESAFE_API_KEY")), ID: id,
		ImageInput: systemone.ImageInputAssets, HTTPClient: httpclient.New(httpclient.ResultTimeout),
	}
}
