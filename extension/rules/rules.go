// Package rules gathers rules from the application and from other extensions
// into one instruction section.
//
// An extension contributes rules by implementing Provider; it does not need
// to import this package. The composition root wires them together, usually
// with Collect:
//
//	exts := []session.Extension{approval{}, assistant{}}
//	exts = append(exts, rules.Collect([]string{"Answer in English."}, exts...))
//	sess, err := session.Open(ctx, store, head, exts...)
//
// To change the rules during a session, send a SetSection with the full new
// text:
//
//	sess.Do(ctx, session.SetSection{Name: rules.Section, Text: rules.Render(items)})
package rules

import (
	"strings"

	"github.com/futurenestit/harness/session"
)

// Section is the name of the instruction section the rules are written to.
const Section = "rules"

// Provider is implemented by extensions that contribute rules.
type Provider interface {
	Rules() []string
}

// Rules is an extension that adds one section holding its own rules followed
// by the rules of each provider, in order. Blank and repeated rules are
// dropped. No section is added when there are no rules.
type Rules struct {
	Items []string   // the application's own rules
	From  []Provider // rules contributed by other extensions
}

// Collect returns Rules with items and every extension in exts that
// implements Provider, in order.
func Collect(items []string, exts ...session.Extension) Rules {
	r := Rules{Items: items}
	for _, e := range exts {
		if p, ok := e.(Provider); ok {
			r.From = append(r.From, p)
		}
	}
	return r
}

// Name implements the optional extension name.
func (Rules) Name() string { return "rules" }

// Install implements session.Extension.
func (r Rules) Install(b *session.Builder) error {
	if text := Render(r.List()); text != "" {
		b.AddSection(Section, text)
	}
	return nil
}

// List returns the effective rules: Items, then each provider's rules,
// trimmed, without blanks or repeats.
func (r Rules) List() []string {
	var out []string
	seen := map[string]bool{}
	add := func(items []string) {
		for _, s := range items {
			s = strings.TrimSpace(s)
			if s == "" || seen[s] {
				continue
			}
			seen[s] = true
			out = append(out, s)
		}
	}
	add(r.Items)
	for _, p := range r.From {
		if p != nil {
			add(p.Rules())
		}
	}
	return out
}

// Render formats rules as the section text. It returns "" for no rules,
// which removes the section when sent with SetSection.
func Render(items []string) string {
	var sb strings.Builder
	for _, s := range items {
		s = strings.TrimSpace(s)
		if s == "" {
			continue
		}
		if sb.Len() == 0 {
			sb.WriteString("<rules>\n")
		}
		sb.WriteString("- ")
		sb.WriteString(strings.ReplaceAll(s, "\n", "\n  "))
		sb.WriteByte('\n')
	}
	if sb.Len() == 0 {
		return ""
	}
	sb.WriteString("</rules>")
	return sb.String()
}
