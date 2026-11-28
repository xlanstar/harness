package rules_test

import (
	"context"
	"strings"
	"testing"

	"github.com/futurenestit/harness/ai"
	. "github.com/futurenestit/harness/ai/aitest"
	"github.com/futurenestit/harness/extension/rules"
	"github.com/futurenestit/harness/session"
	"github.com/futurenestit/harness/session/memstore"
	. "github.com/futurenestit/harness/session/sessiontest"
)

type ext func(b *session.Builder) error

func (f ext) Install(b *session.Builder) error { return f(b) }

// provider is an extension that also contributes rules.
type provider struct{ rules []string }

func (provider) Install(*session.Builder) error { return nil }
func (p provider) Rules() []string              { return p.rules }

func TestRender(t *testing.T) {
	got := rules.Render([]string{"one", " ", "two\nlines"})
	want := "<rules>\n- one\n- two\n  lines\n</rules>"
	if got != want {
		t.Fatalf("Render = %q, want %q", got, want)
	}
	if got := rules.Render([]string{"", "  "}); got != "" {
		t.Fatalf("Render(blank) = %q", got)
	}
}

func TestCollect(t *testing.T) {
	a := provider{rules: []string{"from a", "shared"}}
	b := provider{rules: []string{"shared", " from b "}}
	plain := ext(func(*session.Builder) error { return nil })
	r := rules.Collect([]string{"app", ""}, a, plain, b)
	if len(r.From) != 2 {
		t.Fatalf("From = %d providers, want 2", len(r.From))
	}
	got := strings.Join(r.List(), "|")
	if want := "app|from a|shared|from b"; got != want {
		t.Fatalf("List = %q, want %q", got, want)
	}
}

func open(t *testing.T, m *Model, exts ...session.Extension) *session.Session {
	t.Helper()
	base := ext(func(b *session.Builder) error {
		b.AddModel("m", m)
		b.AddSection("persona", "You are a test agent.")
		return nil
	})
	sess, err := session.Open(t.Context(), memstore.New(), "", append([]session.Extension{base}, exts...)...)
	if err != nil {
		t.Fatal(err)
	}
	return sess
}

func send(t *testing.T, sess *session.Session, id, text string) {
	t.Helper()
	ctx := context.Background()
	if err := sess.Do(ctx, session.Send{ID: id, Msg: ai.UserText(text)}); err != nil {
		t.Fatal(err)
	}
	if _, err := Drain(ctx, sess); err != nil {
		t.Fatal(err)
	}
}

func TestInstallAddsSection(t *testing.T) {
	m := Script(Reply("ok"))
	p := provider{rules: []string{"Never delete files."}}
	exts := []session.Extension{p}
	sess := open(t, m, append(exts, rules.Collect([]string{"Be brief."}, exts...))...)
	send(t, sess, "u1", "hi")

	reqs := m.Requests()
	if len(reqs) != 1 {
		t.Fatalf("requests = %d", len(reqs))
	}
	sys := reqs[0].Messages[0]
	want := "You are a test agent.\n\n<rules>\n- Be brief.\n- Never delete files.\n</rules>"
	if sys.Role != ai.RoleSystem || sys.Text() != want {
		t.Fatalf("system = %s %q, want %q", sys.Role, sys.Text(), want)
	}
}

func TestNoRulesNoSection(t *testing.T) {
	m := Script(Reply("ok"))
	sess := open(t, m, rules.Rules{})
	send(t, sess, "u1", "hi")
	for _, s := range sess.State().Sections {
		if s.Name == rules.Section {
			t.Fatalf("unexpected section %+v", s)
		}
	}
}

func TestSetSectionUpdatesRules(t *testing.T) {
	m := Script(Reply("ok"), Reply("ok"))
	sess := open(t, m, rules.Rules{Items: []string{"Be brief."}})
	send(t, sess, "u1", "hi")

	text := rules.Render([]string{"Be thorough."})
	if err := sess.Do(context.Background(), session.SetSection{Name: rules.Section, Text: text}); err != nil {
		t.Fatal(err)
	}
	send(t, sess, "u2", "again")

	reqs := m.Requests()
	if len(reqs) != 2 {
		t.Fatalf("requests = %d", len(reqs))
	}
	// The prefix is unchanged; the new rules are appended at the end.
	if first, second := reqs[0].Messages[0].Text(), reqs[1].Messages[0].Text(); first != second {
		t.Fatalf("prefix changed:\n%q\n%q", first, second)
	}
	msgs := reqs[1].Messages
	var found bool
	for _, msg := range msgs[1:] {
		if msg.Role == ai.RoleSystem && msg.Text() == text {
			found = true
		}
	}
	if !found {
		t.Fatalf("updated rules not in context: %+v", msgs)
	}
}
