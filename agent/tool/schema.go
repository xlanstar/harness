package tool

import (
	"bytes"
	"encoding"
	"encoding/json"
	"fmt"
	"reflect"
	"strings"
	"time"
)

// node is the subset of JSON Schema that inference produces. Every keyword
// it uses is understood by agent.ValidateArgs. Field order fixes the output
// bytes.
type node struct {
	Type                 string      `json:"type,omitempty"`
	Format               string      `json:"format,omitempty"`
	Description          string      `json:"description,omitempty"`
	Minimum              *int        `json:"minimum,omitempty"`
	Properties           *properties `json:"properties,omitempty"` // non-nil for structs, even without fields
	Required             []string    `json:"required,omitempty"`
	Items                *node       `json:"items,omitempty"`
	AdditionalProperties any         `json:"additionalProperties,omitempty"` // false or *node
}

type property struct {
	name string
	node *node
}

// properties keeps struct field order in the encoded object.
type properties []property

func (ps properties) MarshalJSON() ([]byte, error) {
	var b bytes.Buffer
	b.WriteByte('{')
	for i, p := range ps {
		if i > 0 {
			b.WriteByte(',')
		}
		k, err := json.Marshal(p.name)
		if err != nil {
			return nil, err
		}
		v, err := json.Marshal(p.node)
		if err != nil {
			return nil, err
		}
		b.Write(k)
		b.WriteByte(':')
		b.Write(v)
	}
	b.WriteByte('}')
	return b.Bytes(), nil
}

var (
	rawMessageType      = reflect.TypeFor[json.RawMessage]()
	timeType            = reflect.TypeFor[time.Time]()
	jsonUnmarshalerType = reflect.TypeFor[json.Unmarshaler]()
	textUnmarshalerType = reflect.TypeFor[encoding.TextUnmarshaler]()
)

// inputSchema infers the schema of tool arguments decoded into T.
func inputSchema[T any]() (json.RawMessage, error) {
	t := reflect.TypeFor[T]()
	for t.Kind() == reflect.Pointer {
		t = t.Elem()
	}
	var n *node
	switch {
	case t == rawMessageType || t.Kind() == reflect.Interface:
		n = &node{Type: "object"}
	case t.Kind() == reflect.Struct || t.Kind() == reflect.Map:
		var err error
		if n, err = (&generator{visiting: map[reflect.Type]bool{}}).node(t); err != nil {
			return nil, err
		}
		if n.Type != "object" {
			return nil, fmt.Errorf("input type %v does not encode as a JSON object", t)
		}
	default:
		return nil, fmt.Errorf("input must be a struct, a map, json.RawMessage or an interface, not %v", t)
	}
	return json.Marshal(n)
}

type generator struct {
	visiting map[reflect.Type]bool // struct types on the current path, to reject recursion
}

func (g *generator) node(t reflect.Type) (*node, error) {
	switch {
	case t == rawMessageType:
		return &node{}, nil
	case t == timeType:
		return &node{Type: "string", Format: "date-time"}, nil
	case implements(t, jsonUnmarshalerType):
		return &node{}, nil // custom decoding: unknown shape
	case implements(t, textUnmarshalerType):
		return &node{Type: "string"}, nil
	}
	switch t.Kind() {
	case reflect.Bool:
		return &node{Type: "boolean"}, nil
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		return &node{Type: "integer"}, nil
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64, reflect.Uintptr:
		var zero int
		return &node{Type: "integer", Minimum: &zero}, nil
	case reflect.Float32, reflect.Float64:
		return &node{Type: "number"}, nil
	case reflect.String:
		return &node{Type: "string"}, nil
	case reflect.Interface:
		return &node{}, nil
	case reflect.Pointer:
		return g.node(t.Elem())
	case reflect.Slice, reflect.Array:
		if isByteSlice(t) {
			return &node{Type: "string"}, nil // base64, as encoding/json does
		}
		items, err := g.node(t.Elem())
		if err != nil {
			return nil, err
		}
		return &node{Type: "array", Items: items}, nil
	case reflect.Map:
		if !isMapKey(t.Key()) {
			return nil, fmt.Errorf("unsupported map key type %v", t.Key())
		}
		values, err := g.node(t.Elem())
		if err != nil {
			return nil, err
		}
		return &node{Type: "object", AdditionalProperties: values}, nil
	case reflect.Struct:
		return g.object(t)
	default:
		return nil, fmt.Errorf("unsupported type %v", t)
	}
}

// isByteSlice reports whether encoding/json encodes t as a base64 string.
func isByteSlice(t reflect.Type) bool {
	if t.Kind() != reflect.Slice || t.Elem().Kind() != reflect.Uint8 {
		return false
	}
	return !implements(t.Elem(), jsonUnmarshalerType) && !implements(t.Elem(), textUnmarshalerType)
}

// isMapKey reports whether encoding/json can decode object keys into k.
func isMapKey(k reflect.Type) bool {
	isInteger := k.Kind() >= reflect.Int && k.Kind() <= reflect.Uintptr
	return k.Kind() == reflect.String || implements(k, textUnmarshalerType) || isInteger
}

func (g *generator) object(t reflect.Type) (*node, error) {
	n := &node{Type: "object", Properties: &properties{}, AdditionalProperties: false}
	if err := g.addStruct(t, n, map[string]bool{}); err != nil {
		return nil, err
	}
	return n, nil
}

// addStruct adds the fields of struct t to n, rejecting recursion through
// t; seen catches names that embedded structs collide on.
func (g *generator) addStruct(t reflect.Type, n *node, seen map[string]bool) error {
	if g.visiting[t] {
		return fmt.Errorf("recursive type %v", t)
	}
	g.visiting[t] = true
	defer delete(g.visiting, t)
	return g.addFields(t, n, seen)
}

func (g *generator) addFields(t reflect.Type, n *node, seen map[string]bool) error {
	for f := range t.Fields() {
		tag := f.Tag.Get("json")
		if tag == "-" {
			continue
		}
		name, opts, _ := strings.Cut(tag, ",")
		if embedded, ok := inlinedStruct(f, name); ok {
			if err := g.addStruct(embedded, n, seen); err != nil {
				return err
			}
			continue
		}
		if !f.IsExported() {
			continue
		}
		if name == "" {
			name = f.Name
		}
		if hasOption(opts, "string") {
			return fmt.Errorf("field %s.%s: the json \",string\" option is not supported", t, f.Name)
		}
		if seen[name] {
			return fmt.Errorf("field %s.%s: duplicate JSON name %q", t, f.Name, name)
		}
		seen[name] = true
		child, err := g.node(f.Type)
		if err != nil {
			return fmt.Errorf("field %s.%s: %w", t, f.Name, err)
		}
		child.Description = f.Tag.Get("jsonschema")
		*n.Properties = append(*n.Properties, property{name: name, node: child})
		if !hasOption(opts, "omitempty") && !hasOption(opts, "omitzero") {
			n.Required = append(n.Required, name)
		}
	}
	return nil
}

// inlinedStruct returns the struct type of an untagged embedded field, which
// encoding/json inlines into the outer object.
func inlinedStruct(f reflect.StructField, jsonName string) (reflect.Type, bool) {
	if !f.Anonymous || jsonName != "" {
		return nil, false
	}
	t := f.Type
	if t.Kind() == reflect.Pointer {
		t = t.Elem()
	}
	return t, t.Kind() == reflect.Struct
}

func hasOption(opts, want string) bool {
	for opt := range strings.SplitSeq(opts, ",") {
		if opt == want {
			return true
		}
	}
	return false
}

func implements(t, iface reflect.Type) bool {
	return t.Implements(iface) || (t.Kind() != reflect.Pointer && reflect.PointerTo(t).Implements(iface))
}
