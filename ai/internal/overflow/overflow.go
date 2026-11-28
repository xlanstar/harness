// Package overflow recognizes context overflow errors across providers, by
// the messages they send (pi's overflow patterns), and marks them with
// ai.ErrContextOverflow so the kernel can compact and retry.
package overflow

import (
	"fmt"
	"net/http"
	"regexp"

	"github.com/futurenestit/harness/ai"
)

// patterns match the context overflow messages of the providers the
// adapters reach directly or through OpenAI-compatible servers.
var patterns = regexp.MustCompile(`(?i)` + `prompt (?:is )?too long` + // Anthropic
	`|request_too_large` + // Anthropic, request bytes
	`|input is too long` + // Amazon Bedrock
	`|exceed context limit` + // Anthropic: input plus max_tokens
	`|exceeds the context window` + // OpenAI
	`|input token count.*exceeds the maximum` + // Gemini
	`|context[_ ]length[_ ]exceeded|context window exceeded` + // OpenAI code, LiteLLM
	`|maximum context length` + // OpenAI-compatible servers, OpenRouter
	`|exceeds (?:the )?maximum allowed input length` + // OpenRouter
	`|model_context_window_exceeded` +
	`|exceeds the available context size|greater than the context length|context size` + // llama.cpp, LM Studio
	`|too many (?:input )?tokens|token limit exceeded`) // Bedrock, generic

// notOverflow matches errors that share words with the patterns but are not
// overflows, such as Bedrock's "Too many tokens, please wait" throttling.
var notOverflow = regexp.MustCompile(`(?i)throttl|rate limit|too many requests|please wait`)

// Is reports whether an API error with HTTP status (0 if unknown) and
// message reports a request that does not fit the model's context window.
func Is(status int, msg string) bool {
	if status == http.StatusRequestEntityTooLarge {
		return true
	}
	return patterns.MatchString(msg) && !notOverflow.MatchString(msg)
}

// Wrap returns err marked with ai.ErrContextOverflow when status and msg
// report an overflow (see Is), and err unchanged otherwise.
func Wrap(err error, status int, msg string) error {
	if Is(status, msg) {
		return fmt.Errorf("%w: %w", ai.ErrContextOverflow, err)
	}
	return err
}
