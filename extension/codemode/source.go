package codemode

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
)

// optionsPrefix starts the optional options line of a script.
const optionsPrefix = "// @options:"

// ScriptOptions are the per-script settings of the options line:
//
//	// @options: {"max_output_tokens": 2000, "timeout_ms": 30000}
type ScriptOptions struct {
	MaxOutputTokens int `json:"max_output_tokens,omitempty"`
	TimeoutMS       int `json:"timeout_ms,omitempty"`
}

// ParseScript splits a script into its options and its code. The options
// line, if any, must be the first line; it is replaced by an empty line so
// that line numbers in errors still match the input.
func ParseScript(src string) (ScriptOptions, string, error) {
	var opts ScriptOptions
	if strings.TrimSpace(src) == "" {
		return opts, "", errors.New("empty script")
	}
	first, rest, _ := strings.Cut(src, "\n")
	if line, ok := strings.CutPrefix(strings.TrimSpace(first), optionsPrefix); ok {
		dec := json.NewDecoder(strings.NewReader(line))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&opts); err != nil {
			return opts, "", fmt.Errorf("invalid options line: %w", err)
		}
		if dec.More() {
			return opts, "", errors.New("invalid options line: trailing data after the JSON object")
		}
		if opts.MaxOutputTokens < 0 || opts.TimeoutMS < 0 {
			return opts, "", errors.New("invalid options line: values must not be negative")
		}
		if strings.TrimSpace(rest) == "" {
			return opts, "", errors.New("options line without code")
		}
		src = "\n" + rest
	}
	for i, line := range strings.Split(src, "\n") {
		if i > 0 && strings.HasPrefix(strings.TrimSpace(line), optionsPrefix) {
			return opts, "", fmt.Errorf("line %d: the options line must be the first line", i+1)
		}
	}
	return opts, src, nil
}
