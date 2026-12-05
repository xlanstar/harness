package codemode

import (
	"encoding/json"
	"maps"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/xlanstar/harness/agent"
)

// maxTypeChars is the longest rendered argument type; longer ones become
// unknown so that one huge schema cannot flood the description.
const maxTypeChars = 16_000

// maxRefExpansions bounds local $ref expansions per schema.
const maxRefExpansions = 32

var identifierPattern = regexp.MustCompile(`^[A-Za-z_$][A-Za-z0-9_$]*$`)

// Identifier is the name scripts call a tool by: every character that is not
// valid in a JavaScript identifier becomes "_", so "my-tool" is
// tools.my_tool. Scripts may also use tools["my-tool"].
func Identifier(name string) string {
	var b strings.Builder
	for i, r := range name {
		isIdentifierStart := r == '_' || r == '$' || ('a' <= r && r <= 'z') || ('A' <= r && r <= 'Z')
		switch {
		case isIdentifierStart:
			b.WriteRune(r)
		case '0' <= r && r <= '9':
			if i == 0 {
				b.WriteByte('_')
			}
			b.WriteRune(r)
		default:
			b.WriteByte('_')
		}
	}
	if b.Len() == 0 {
		return "_"
	}
	return b.String()
}

// Declaration renders a tool as a member of the tools object, with its
// description as a doc comment:
//
//	/** Search the docs. */
//	search(args: { query: string; limit?: number; }): Promise<unknown>;
func Declaration(spec agent.ToolSpec) string {
	signature := Identifier(spec.Name) + "(args: " + TypeScriptType(spec.Schema) + "): Promise<unknown>;"
	return docComment(spec.Description, "") + signature
}

// Declarations renders tools as the TypeScript declaration of the tools
// object.
func Declarations(specs []agent.ToolSpec) string {
	var b strings.Builder
	b.WriteString("declare const tools: {\n")
	for _, s := range specs {
		for line := range strings.Lines(Declaration(s)) {
			b.WriteString("  ")
			b.WriteString(strings.TrimRight(line, "\n"))
			b.WriteString("\n")
		}
	}
	b.WriteString("};")
	return b.String()
}

// TypeScriptType converts a JSON Schema to a TypeScript type expression.
// Properties are sorted by name; a property with a description goes on its
// own line with a // comment. Local references (#/$defs/…) are resolved;
// recursive and remote ones become unknown, as does anything longer than
// 16000 characters.
func TypeScriptType(schema json.RawMessage) string {
	if len(schema) == 0 {
		return "unknown"
	}
	var root any
	if err := json.Unmarshal(schema, &root); err != nil {
		return "unknown"
	}
	r := &renderer{root: root, resolving: map[string]bool{}}
	t := r.typeOf(root, "")
	if len(t) > maxTypeChars {
		return "unknown"
	}
	return t
}

type renderer struct {
	root       any
	resolving  map[string]bool
	expansions int
}

// resolve follows a local JSON Pointer; remote references are not resolved.
func (r *renderer) resolve(ref string) (any, bool) {
	if ref != "#" && !strings.HasPrefix(ref, "#/") {
		return nil, false
	}
	cur := r.root
	for _, seg := range strings.Split(strings.TrimPrefix(ref, "#"), "/")[1:] {
		seg = strings.ReplaceAll(strings.ReplaceAll(seg, "~1", "/"), "~0", "~")
		m, ok := cur.(map[string]any)
		if !ok {
			return nil, false
		}
		if cur, ok = m[seg]; !ok {
			return nil, false
		}
	}
	return cur, true
}

func (r *renderer) typeOf(schema any, indent string) string {
	switch s := schema.(type) {
	case bool:
		if s {
			return "unknown"
		}
		return "never"
	case map[string]any:
		return r.schemaType(s, indent)
	}
	return "unknown"
}

func (r *renderer) schemaType(s map[string]any, indent string) string {
	if ref, ok := s["$ref"].(string); ok {
		if r.resolving[ref] || r.expansions >= maxRefExpansions {
			return "unknown"
		}
		target, ok := r.resolve(ref)
		if !ok {
			return "unknown"
		}
		r.expansions++
		r.resolving[ref] = true
		defer delete(r.resolving, ref)
		return r.typeOf(target, indent)
	}
	if c, ok := s["const"]; ok {
		return jsonLiteral(c)
	}
	if e, ok := s["enum"].([]any); ok {
		var types []string
		for _, v := range e {
			types = append(types, jsonLiteral(v))
		}
		return union(types)
	}
	for _, k := range []string{"anyOf", "oneOf"} {
		if vs, ok := s[k].([]any); ok {
			var types []string
			for _, v := range vs {
				types = append(types, r.typeOf(v, indent))
			}
			return union(types)
		}
	}
	if vs, ok := s["allOf"].([]any); ok {
		return r.intersection(vs, indent)
	}
	return r.typedSchema(s, indent)
}

// intersection renders allOf, leaving out the members that say nothing.
func (r *renderer) intersection(schemas []any, indent string) string {
	var parts []string
	for _, v := range schemas {
		if t := r.typeOf(v, indent); t != "unknown" {
			if strings.Contains(t, " | ") {
				t = "(" + t + ")"
			}
			parts = append(parts, t)
		}
	}
	if len(parts) == 0 {
		return "unknown"
	}
	return strings.Join(parts, " & ")
}

// typedSchema renders a schema by its type keyword, or by the keywords that
// imply one when it has none.
func (r *renderer) typedSchema(s map[string]any, indent string) string {
	switch t := s["type"].(type) {
	case []any:
		var types []string
		for _, v := range t {
			c := maps.Clone(s)
			c["type"] = v
			types = append(types, r.schemaType(c, indent))
		}
		return union(types)
	case string:
		switch t {
		case "string":
			return "string"
		case "number", "integer":
			return "number"
		case "boolean":
			return "boolean"
		case "null":
			return "null"
		case "array":
			return r.arrayType(s, indent)
		case "object":
			return r.objectType(s, indent)
		}
		return "unknown"
	case nil:
		if hasAny(s, "properties", "additionalProperties", "required") {
			return r.objectType(s, indent)
		}
		if hasAny(s, "items", "prefixItems") {
			return r.arrayType(s, indent)
		}
	}
	return "unknown"
}

func (r *renderer) arrayType(s map[string]any, indent string) string {
	tuple, _ := s["prefixItems"].([]any)
	if items, ok := s["items"]; ok {
		list, isTuple := items.([]any)
		if !isTuple {
			return "Array<" + r.typeOf(items, indent) + ">"
		}
		tuple = list
	}
	if len(tuple) == 0 {
		return "unknown[]"
	}
	types := make([]string, len(tuple))
	for i, it := range tuple {
		types[i] = r.typeOf(it, indent)
	}
	return "[" + strings.Join(types, ", ") + "]"
}

func (r *renderer) objectType(s map[string]any, indent string) string {
	props, _ := s["properties"].(map[string]any)
	if len(props) == 0 {
		if ap, ok := s["additionalProperties"]; ok && ap != false {
			return "Record<string, " + r.typeOf(ap, indent) + ">"
		}
		return "Record<string, unknown>"
	}
	required := map[string]bool{}
	if req, ok := s["required"].([]any); ok {
		for _, v := range req {
			if name, ok := v.(string); ok {
				required[name] = true
			}
		}
	}
	names := slices.Sorted(maps.Keys(props))
	isMultiline := slices.ContainsFunc(names, func(n string) bool { return descriptionOf(props[n]) != "" })
	inner := indent + "  "
	memberIndent := indent
	if isMultiline {
		memberIndent = inner
	}
	member := func(n string) string {
		key := n
		if !identifierPattern.MatchString(n) {
			key = strconv.Quote(n)
		}
		if !required[n] {
			key += "?"
		}
		return key + ": " + r.typeOf(props[n], memberIndent) + ";"
	}
	if !isMultiline {
		parts := make([]string, len(names))
		for i, n := range names {
			parts[i] = member(n)
		}
		return "{ " + strings.Join(parts, " ") + " }"
	}
	var b strings.Builder
	b.WriteString("{\n")
	for _, n := range names {
		if d := descriptionOf(props[n]); d != "" {
			for line := range strings.Lines(d) {
				b.WriteString(inner)
				b.WriteString("// ")
				b.WriteString(strings.TrimRight(line, "\r\n"))
				b.WriteString("\n")
			}
		}
		b.WriteString(inner)
		b.WriteString(member(n))
		b.WriteString("\n")
	}
	b.WriteString(indent)
	b.WriteString("}")
	return b.String()
}

func hasAny(m map[string]any, keys ...string) bool {
	for _, k := range keys {
		if _, ok := m[k]; ok {
			return true
		}
	}
	return false
}

func descriptionOf(schema any) string {
	m, _ := schema.(map[string]any)
	d, _ := m["description"].(string)
	return strings.TrimSpace(d)
}

func jsonLiteral(v any) string {
	b, err := json.Marshal(v)
	if err != nil {
		return "unknown"
	}
	return string(b)
}

func union(types []string) string {
	var out []string
	for _, t := range types {
		if t == "unknown" {
			return "unknown"
		}
		if !slices.Contains(out, t) {
			out = append(out, t)
		}
	}
	if len(out) == 0 {
		return "never"
	}
	return strings.Join(out, " | ")
}

func docComment(text, indent string) string {
	text = strings.TrimSpace(strings.ReplaceAll(text, "*/", `*\/`))
	if text == "" {
		return ""
	}
	lines := strings.Split(text, "\n")
	if len(lines) == 1 {
		return indent + "/** " + lines[0] + " */\n"
	}
	var b strings.Builder
	b.WriteString(indent)
	b.WriteString("/**\n")
	for _, l := range lines {
		l = strings.TrimRight(l, "\r")
		b.WriteString(indent)
		if l == "" {
			b.WriteString(" *\n")
			continue
		}
		b.WriteString(" * ")
		b.WriteString(l)
		b.WriteString("\n")
	}
	b.WriteString(indent)
	b.WriteString(" */\n")
	return b.String()
}
