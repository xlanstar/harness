// Package usage reads the usage reports that several APIs share.
package usage

import (
	"encoding/json"
	"math"
)

// costUsage is the usage accounting that some servers add to the usage
// object (OpenRouter, on both its Chat Completions and Anthropic Messages
// endpoints): the cost actually charged.
type costUsage struct {
	Cost        *float64 `json:"cost"`
	IsBYOK      bool     `json:"is_byok"`
	CostDetails *struct {
		Upstream            *float64 `json:"upstream_inference_cost"`
		UpstreamPrompt      *float64 `json:"upstream_inference_prompt_cost"`
		UpstreamCompletions *float64 `json:"upstream_inference_completions_cost"`
	} `json:"cost_details"`
}

// Cost returns the cost in USD that a raw usage object reports, and whether
// it reports one. With the user's own provider key (BYOK, is_byok) the
// router's fee and the upstream cost are billed separately; both count.
func Cost(raw string) (float64, bool) {
	var u costUsage
	if raw == "" || json.Unmarshal([]byte(raw), &u) != nil {
		return 0, false
	}
	if !isValidCost(u.Cost) {
		return 0, false
	}
	if !u.IsBYOK {
		return *u.Cost, true
	}
	d := u.CostDetails
	switch {
	case d == nil:
		return 0, false
	case isValidCost(d.Upstream):
		return *u.Cost + *d.Upstream, true
	case isValidCost(d.UpstreamPrompt) && isValidCost(d.UpstreamCompletions):
		return *u.Cost + *d.UpstreamPrompt + *d.UpstreamCompletions, true
	}
	return 0, false
}

// isValidCost reports whether v is a reported cost: present, finite and not
// negative.
func isValidCost(v *float64) bool {
	return v != nil && *v >= 0 && !math.IsInf(*v, 0) && !math.IsNaN(*v)
}
