// Package catalog holds the limits, capabilities and prices of known
// models, for the provider constructors to fill in ai.ModelInfo.
//
// The data is static and generated from pi's model catalog (models.dev
// with pi's corrections) by internal/update; nothing is fetched at run
// time. A model the catalog does not know is not found, and its values
// stay unknown (zero) or the adapter's defaults. Prices change: a caller
// that knows better sets the model's fields after construction.
package catalog

import "github.com/xlanstar/harness/ai"

//go:generate go run ./internal/update

// Lookup returns the ModelInfo of model id of type typ served by provider
// (a provider package's Provider name, e.g. "anthropic", "bedrock"), and
// whether the catalog knows it. The type is part of the key because a name
// may serve two kinds: OpenAI's gpt-6-luna is a chat and a classifier
// model, priced differently.
//
// The result is a copy: changing it does not change the catalog.
func Lookup(provider string, typ ai.ModelType, id string) (ai.ModelInfo, bool) {
	for _, m := range models {
		isRequested := m.Provider == provider && m.Type == typ && m.ID == id
		if isRequested {
			if m.Pricing.LongContext != nil {
				longContext := *m.Pricing.LongContext
				m.Pricing.LongContext = &longContext
			}
			return m, true
		}
	}
	return ai.ModelInfo{}, false
}
