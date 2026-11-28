// Package cache names the prompt cache retention the adapters accept.
package cache

// Retention is how long a provider keeps the prompt cache the adapter asks
// for. Each adapter maps it to what its API supports and ignores what it
// does not.
type Retention string

// Retentions.
const (
	// Short is the provider's default (five minutes on Anthropic and
	// Bedrock, in memory on OpenAI).
	Short Retention = ""
	// None sends no cache breakpoints.
	None Retention = "none"
	// Long asks for the longest retention: one hour on Anthropic and
	// Claude on Bedrock, 24 hours on OpenAI. Anthropic bills cache writes
	// at twice the input price instead of 1.25 times.
	Long Retention = "long"
)
