package agent

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math"
	"regexp"
	"slices"
	"strings"
	"unicode/utf8"
)

// ValidateArgs checks that args is valid JSON and conforms to schema.
// Empty args count as {}; an empty schema accepts any JSON value.
//
// It implements the subset of JSON Schema used for tool parameters: type,
// properties, required, additionalProperties, items, enum, const, numeric
// and length bounds, pattern, anyOf, oneOf, allOf and not. Unknown keywords
// are ignored.
func ValidateArgs(schema, args json.RawMessage) error {
	s := decodeSchema(schema)
	return s.validateArgs(args)
}

// argsSchema is a decoded schema. Decoding the schema and compiling its
// patterns take most of the time of a validation, so the Executor keeps it
// for the calls that follow.
type argsSchema struct {
	root any   // nil accepts any JSON value
	err  error // the schema is not valid JSON
	// patterns holds compiled patterns by source, nil for an invalid one;
	// a pattern missing from it is compiled each time it is used.
	patterns map[string]*regexp.Regexp
}

func decodeSchema(schema json.RawMessage) argsSchema {
	if len(bytes.TrimSpace(schema)) == 0 {
		return argsSchema{}
	}
	root, err := decodeJSON(schema)
	return argsSchema{root: root, err: err}
}

// compilePatterns compiles every pattern up front, so that a schema kept for
// many calls, which may validate concurrently, is never written again.
func (a *argsSchema) compilePatterns() {
	a.patterns = map[string]*regexp.Regexp{}
	var walk func(v any)
	walk = func(v any) {
		switch x := v.(type) {
		case map[string]any:
			if pattern, ok := x["pattern"].(string); ok {
				a.patterns[pattern], _ = regexp.Compile(pattern)
			}
			for _, sub := range x {
				walk(sub)
			}
		case []any:
			for _, sub := range x {
				walk(sub)
			}
		}
	}
	walk(a.root)
}

func (a *argsSchema) validateArgs(args json.RawMessage) error {
	if len(bytes.TrimSpace(args)) == 0 {
		args = json.RawMessage("{}")
	}
	if a.root == nil && a.err == nil && json.Valid(args) {
		// Validity alone decides an empty schema, and json.Valid does not
		// allocate. Anything it rejects still goes through decodeJSON, which
		// owns the error text and accepts a few inputs json.Valid does not
		// ("{}}").
		return nil
	}
	value, err := decodeJSON(args)
	if err != nil {
		return fmt.Errorf("arguments are not valid json: %w", err)
	}
	if a.err != nil {
		return fmt.Errorf("invalid schema: %w", a.err)
	}
	return a.validate(a.root, value, "$")
}

// decodeJSON keeps numbers as json.Number so integers are told apart from
// floats exactly.
func decodeJSON(b []byte) (any, error) {
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		return nil, err
	}
	if dec.More() {
		return nil, errors.New("trailing data")
	}
	return v, nil
}

// validate checks v against schema; path locates v in error messages.
func (a *argsSchema) validate(schema, v any, path string) error {
	switch s := schema.(type) {
	case bool:
		if !s {
			return fmt.Errorf("%s: not allowed", path)
		}
		return nil
	case map[string]any:
		return a.validateKeywords(s, v, path)
	default:
		return nil
	}
}

func typeOf(v any) string {
	switch x := v.(type) {
	case nil:
		return "null"
	case bool:
		return "boolean"
	case json.Number:
		if isInteger(x) {
			return "integer"
		}
		return "number"
	case string:
		return "string"
	case []any:
		return "array"
	case map[string]any:
		return "object"
	}
	return "unknown"
}

func isInteger(n json.Number) bool {
	if _, err := n.Int64(); err == nil {
		return true
	}
	f, err := n.Float64()
	return err == nil && f == math.Trunc(f) && !math.IsInf(f, 0)
}

func typeMatches(want, got string) bool {
	return want == got || (want == "number" && got == "integer")
}

func asNumber(v any) (float64, bool) {
	switch x := v.(type) {
	case json.Number:
		f, err := x.Float64()
		return f, err == nil
	case float64:
		return x, true
	}
	return 0, false
}

// jsonEqual compares numbers by value, so 2 equals 2.0. Strings and
// booleans, the usual enum values, skip encoding: decoded JSON strings are
// valid UTF-8, whose encoding is the same only for the same string.
func jsonEqual(a, b any) bool {
	if na, ok := asNumber(a); ok {
		if nb, ok := asNumber(b); ok {
			return na == nb
		}
	}
	switch x := a.(type) {
	case string:
		if y, ok := b.(string); ok {
			return x == y
		}
	case bool:
		if y, ok := b.(bool); ok {
			return x == y
		}
	}
	ab, _ := json.Marshal(a)
	bb, _ := json.Marshal(b)
	return bytes.Equal(ab, bb)
}

func (a *argsSchema) validateKeywords(s map[string]any, v any, path string) error {
	if err := validateType(s, v, path); err != nil {
		return err
	}
	if enum, ok := s["enum"].([]any); ok && !slices.ContainsFunc(enum, func(x any) bool { return jsonEqual(x, v) }) {
		return fmt.Errorf("%s: value is not one of the allowed values", path)
	}
	if c, ok := s["const"]; ok && !jsonEqual(c, v) {
		return fmt.Errorf("%s: value must be %v", path, c)
	}

	var err error
	switch x := v.(type) {
	case map[string]any:
		err = a.validateProperties(s, x, path)
	case []any:
		err = a.validateArray(s, x, path)
	case string:
		err = a.validateString(s, x, path)
	case json.Number:
		err = validateNumber(s, x, path)
	}
	if err != nil {
		return err
	}
	return a.validateCombinators(s, v, path)
}

func validateType(s map[string]any, v any, path string) error {
	var types []string
	switch t := s["type"].(type) {
	case string:
		types = []string{t}
	case []any:
		for _, x := range t {
			if name, ok := x.(string); ok {
				types = append(types, name)
			}
		}
	}
	if len(types) == 0 {
		return nil
	}
	got := typeOf(v)
	if !slices.ContainsFunc(types, func(want string) bool { return typeMatches(want, got) }) {
		return fmt.Errorf("%s: expected %s, got %s", path, strings.Join(types, " or "), got)
	}
	return nil
}

func (a *argsSchema) validateArray(s map[string]any, arr []any, path string) error {
	if n, ok := asNumber(s["minItems"]); ok && float64(len(arr)) < n {
		return fmt.Errorf("%s: expected at least %v items", path, n)
	}
	if n, ok := asNumber(s["maxItems"]); ok && float64(len(arr)) > n {
		return fmt.Errorf("%s: expected at most %v items", path, n)
	}
	items, ok := s["items"]
	if !ok {
		return nil
	}
	for i, item := range arr {
		if err := a.validate(items, item, fmt.Sprintf("%s[%d]", path, i)); err != nil {
			return err
		}
	}
	return nil
}

func (a *argsSchema) validateString(s map[string]any, str, path string) error {
	length := float64(utf8.RuneCountInString(str))
	if n, ok := asNumber(s["minLength"]); ok && length < n {
		return fmt.Errorf("%s: shorter than %v characters", path, n)
	}
	if n, ok := asNumber(s["maxLength"]); ok && length > n {
		return fmt.Errorf("%s: longer than %v characters", path, n)
	}
	if pattern, ok := s["pattern"].(string); ok {
		re, isCompiled := a.patterns[pattern]
		if !isCompiled {
			re, _ = regexp.Compile(pattern)
		}
		// An invalid pattern (nil) is ignored like an unknown keyword.
		if re != nil && !re.MatchString(str) {
			return fmt.Errorf("%s: does not match pattern %q", path, pattern)
		}
	}
	return nil
}

func validateNumber(s map[string]any, num json.Number, path string) error {
	f, _ := num.Float64()
	if n, ok := asNumber(s["minimum"]); ok && f < n {
		return fmt.Errorf("%s: must be >= %v", path, n)
	}
	if n, ok := asNumber(s["maximum"]); ok && f > n {
		return fmt.Errorf("%s: must be <= %v", path, n)
	}
	if n, ok := asNumber(s["exclusiveMinimum"]); ok && f <= n {
		return fmt.Errorf("%s: must be > %v", path, n)
	}
	if n, ok := asNumber(s["exclusiveMaximum"]); ok && f >= n {
		return fmt.Errorf("%s: must be < %v", path, n)
	}
	return nil
}

func (a *argsSchema) validateCombinators(s map[string]any, v any, path string) error {
	if allOf, ok := s["allOf"].([]any); ok {
		for _, sub := range allOf {
			if err := a.validate(sub, v, path); err != nil {
				return err
			}
		}
	}
	if anyOf, ok := s["anyOf"].([]any); ok {
		if err := a.validateAnyOf(anyOf, v, path); err != nil {
			return err
		}
	}
	if oneOf, ok := s["oneOf"].([]any); ok {
		var matches int
		for _, sub := range oneOf {
			if a.validate(sub, v, path) == nil {
				matches++
			}
		}
		if matches != 1 {
			return fmt.Errorf("%s: must match exactly one schema, matched %d", path, matches)
		}
	}
	if not, ok := s["not"]; ok && a.validate(not, v, path) == nil {
		return fmt.Errorf("%s: matches a disallowed schema", path)
	}
	return nil
}

// validateAnyOf reports the first mismatch when v matches none of schemas.
func (a *argsSchema) validateAnyOf(schemas []any, v any, path string) error {
	var firstErr error
	for _, sub := range schemas {
		err := a.validate(sub, v, path)
		if err == nil {
			return nil
		}
		if firstErr == nil {
			firstErr = err
		}
	}
	return fmt.Errorf("%s: does not match any allowed schema (%w)", path, firstErr)
}

// validateProperties checks properties in sorted order so the reported
// error does not depend on map iteration.
func (a *argsSchema) validateProperties(s map[string]any, obj map[string]any, path string) error {
	if required, ok := s["required"].([]any); ok {
		for _, r := range required {
			name, _ := r.(string)
			if _, ok := obj[name]; !ok {
				return fmt.Errorf("%s: missing required property %q", path, name)
			}
		}
	}
	props, _ := s["properties"].(map[string]any)
	keys := slices.AppendSeq(make([]string, 0, len(obj)), maps.Keys(obj))
	slices.Sort(keys)
	for _, key := range keys {
		subPath := path + "." + key
		if propSchema, ok := props[key]; ok {
			if err := a.validate(propSchema, obj[key], subPath); err != nil {
				return err
			}
			continue
		}
		additional, ok := s["additionalProperties"]
		if !ok {
			continue
		}
		if allowed, ok := additional.(bool); ok && !allowed {
			return fmt.Errorf("%s: unexpected property %q", path, key)
		}
		if err := a.validate(additional, obj[key], subPath); err != nil {
			return err
		}
	}
	return nil
}
