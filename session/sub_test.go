package session_test

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/futurenestit/harness/agent"
	"github.com/futurenestit/harness/ai"
	. "github.com/futurenestit/harness/ai/aitest"
	"github.com/futurenestit/harness/session"
	"github.com/futurenestit/harness/session/memstore"
	. "github.com/futurenestit/harness/session/sessiontest"
)

type delegate struct {
	exts func() []session.Extension
}

func (d delegate) Spec() agent.ToolSpec {
	return agent.ToolSpec{Name: "delegate", Replay: agent.ReplaySafe}
}

func (d delegate) Call(ctx context.Context, args json.RawMessage) agent.Result {
	var in struct{ Task string }
	_ = json.Unmarshal(args, &in)
	sub, err := session.Sub(ctx, d.exts()...)
	if err != nil {
		return agent.ErrorResult(err.Error())
	}
	callID := agent.StepFrom(ctx).CallID
	if err := sub.Do(ctx, session.Send{ID: callID + "/task", Msg: ai.UserText(in.Task)}); err != nil {
		return agent.ErrorResult(err.Error())
	}
	var answer string
	for ev, err := range sub.Run(ctx) {
		if err != nil {
			return agent.ErrorResult(err.Error())
		}
		if ev.Kind == agent.Done {
			answer = ev.Text
		}
	}
	u := sub.State().Usage
	return agent.Result{Content: agent.Text(answer), Usage: &u}
}

func TestSubAgent(t *testing.T) {
	childModel := Script(Calls("", Call("k1", "danger", `{}`)), Reply("child done"))
	childModel.Usage = ai.Usage{Output: 2}
	var dangerRan bool
	danger := Tool{ToolSpec: agent.ToolSpec{Name: "danger"}, Fn: func(context.Context, json.RawMessage) agent.Result {
		dangerRan = true
		return agent.TextResult("boom")
	}}
	noDanger := ext(func(b *session.Builder) error {
		b.ToolGate(func(ctx context.Context, call agent.Call) agent.Verdict {
			if call.Name == "danger" {
				return agent.Block("not here")
			}
			return agent.Allow()
		})
		return nil
	})
	d := delegate{exts: func() []session.Extension { return []session.Extension{model(childModel), tools(danger)} }}
	parentModel := Script(Calls("", Call("p1", "delegate", `{"Task":"do it"}`)), Reply("parent done"))
	st := memstore.New()
	sess := open(t, st, model(parentModel), tools(d), noDanger)
	do(t, sess, send("u", "go"))
	if e := last(drain(t, sess)); e.Text != "parent done" {
		t.Fatalf("last = %+v", e)
	}
	if dangerRan {
		t.Fatal("parent gate not applied to the sub-agent")
	}
	if got := sess.State().Messages[3].Text(); got != "child done" {
		t.Fatalf("delegate result = %q", got)
	}
	child := st.Child("p1").(*memstore.Store)
	if child.Len() == 0 {
		t.Fatal("child store empty")
	}
	cs := open(t, child, model(childModel))
	if r := cs.State().Messages[3]; !strings.Contains(r.Text(), "not here") {
		t.Fatalf("child tool result = %q", r.Text())
	}
	if u := sess.State().Usage.Output; u != 4 {
		t.Fatalf("usage including the sub-agent = %d", u)
	}
	if _, err := session.Sub(context.Background()); err == nil {
		t.Fatal("Sub outside a tool call succeeded")
	}
}
