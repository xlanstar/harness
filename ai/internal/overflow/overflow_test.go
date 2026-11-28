package overflow

import (
	"errors"
	"testing"

	"github.com/futurenestit/harness/ai"
)

func TestIs(t *testing.T) {
	for msg, want := range map[string]bool{
		"prompt is too long: 213462 tokens > 200000 maximum":                                           true,
		"input length and `max_tokens` exceed context limit: 188240 + 21333 > 200000":                  true,
		"Input is too long for requested model.":                                                       true,
		"Your input exceeds the context window of this model.":                                         true,
		"context_length_exceeded":                                                                      true,
		"The input token count (1196265) exceeds the maximum number of tokens allowed (1048575).":      true,
		"This endpoint's maximum context length is 131072 tokens. However, you requested about 150000": true,
		"the request exceeds the available context size, try increasing it":                            true,
		"ThrottlingException: Too many tokens, please wait before trying again.":                       false,
		"Rate limit reached for requests":                                                              false,
		"invalid api key":                                                                              false,
	} {
		if got := Is(0, msg); got != want {
			t.Errorf("Is(%q) = %v, want %v", msg, got, want)
		}
	}
	if !Is(413, "Request Entity Too Large") {
		t.Error("413 is an overflow")
	}
}

func TestWrap(t *testing.T) {
	cause := errors.New("p: prompt is too long")
	err := Wrap(cause, 0, cause.Error())
	if !errors.Is(err, ai.ErrContextOverflow) || !errors.Is(err, cause) ||
		err.Error() != "ai: context overflow: p: prompt is too long" {
		t.Errorf("Wrap(overflow) = %v", err)
	}
	if err := Wrap(cause, 0, "rate limit"); err != cause { //nolint:errorlint // Wrap must return err itself
		t.Errorf("Wrap(other) = %v, want the error unchanged", err)
	}
}
