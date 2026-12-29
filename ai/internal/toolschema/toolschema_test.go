package toolschema

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestObject(t *testing.T) {
	tests := []struct {
		name, schema, want string
	}{
		{name: "object", schema: `{"type":"object","required":["a"]}`, want: `{"type":"object","required":["a"]}`},
		{name: "spaced object", schema: ` {"type":"object"} `, want: ` {"type":"object"} `},
		{name: "escaped type", schema: `{"type":"\u006fbject"}`, want: `{"type":"\u006fbject"}`},
		{name: "exponent", schema: `{"type":"object","maximum":1e300}`, want: `{"type":"object","maximum":1e300}`},
		{name: "number beyond float64", schema: `{"type":"object","maximum":1e400}`, want: `{"type":"object"}`},
		{
			name:   "integer beyond float64",
			schema: `{"type":"object","maximum":` + strings.Repeat("9", 400) + `}`,
			want:   `{"type":"object"}`,
		},
		{name: "later type", schema: `{"type":"object","type":"string"}`, want: `{"type":"object"}`},
		{name: "other case", schema: `{"TYPE":"object"}`, want: `{"TYPE":"object","type":"object"}`},
		{
			name:   "untyped",
			schema: `{"properties":{"a":{"type":"string"}}}`,
			want:   `{"properties":{"a":{"type":"string"}},"type":"object"}`,
		},
		{name: "null", schema: `null`, want: `{"type":"object"}`},
		{name: "array", schema: `[{"type":"object"}]`, want: `{"type":"object"}`},
		{name: "truncated", schema: `{"type":"object"`, want: `{"type":"object"}`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := Object(json.RawMessage(tt.schema)); string(got) != tt.want {
				t.Errorf("Object(%s) = %s, want %s", tt.schema, got, tt.want)
			}
		})
	}
}
