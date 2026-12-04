package usage

import "testing"

func TestCost(t *testing.T) {
	for _, tc := range []struct {
		raw  string
		want float64
	}{
		{raw: `{"cost":0.0042}`, want: 0.0042}, // without is_byok
		{raw: `{"cost":0.001,"is_byok":false}`, want: 0.001},
		{raw: `{"cost":0.001,"is_byok":true,"cost_details":{"upstream_inference_cost":0.02}}`, want: 0.021},
		{
			raw: `{"cost":0.001,"is_byok":true,"cost_details":{"upstream_inference_cost":null,` +
				`"upstream_inference_prompt_cost":0.01,"upstream_inference_completions_cost":0.02}}`,
			want: 0.031,
		},
	} {
		if got, ok := Cost(tc.raw); !ok || got != tc.want {
			t.Errorf("Cost(%s) = %v, %v; want %v", tc.raw, got, ok, tc.want)
		}
	}
	for _, raw := range []string{"", `{}`, `{"cost":null}`, `{"cost":-1}`, `{"cost":0.001,"is_byok":true}`} {
		if _, ok := Cost(raw); ok {
			t.Errorf("Cost(%s) reports a cost", raw)
		}
	}
}
