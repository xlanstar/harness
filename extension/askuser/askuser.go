// Package askuser lets the model ask the user a question and wait for the
// answer.
//
// Tool adds the ask_user tool, which suspends its call with the question.
// The pause is a step on the Path, so the program can quit while a
// question waits and ask it when it starts again. The application answers
// as it answers approvals (package approval), with Answer, which asks a
// function of its own:
//
//	sess, err := session.Open(ctx, store, head, assistant, askuser.Tool{})
//	for {
//		done := run(ctx, sess) // the Done event that ends the run
//		if done.Reason != session.ReasonSuspended || len(askuser.Waiting(sess.State())) == 0 {
//			break // the turn ended, or only calls of other extensions wait
//		}
//		if err := askuser.Answer(ctx, sess, prompt); err != nil {
//			return err // the questions stay waiting; they are asked again later
//		}
//	}
//
// When answers arrive elsewhere, Questions lists what to show, and
// RespondTo makes the Command for an answer to one call:
//
//	// An HTTP handler:
//	cmd, err := askuser.RespondTo(sess.State(), req.CallID, askuser.Reply{Answer: req.Answer})
//	if err != nil {
//		return err // errors.Is(err, askuser.ErrNotWaiting): no such question
//	}
//	err = sess.Do(ctx, cmd)
//
// The tool checks every answer when the call resumes, wherever it came
// from. An answer it refuses (blank, or not one of the options of a
// question that accepts nothing else) is not passed to the model: the call
// suspends again with the same question and Question.Rejected set, so the
// user is asked again.
package askuser

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/xlanstar/harness/agent"
	"github.com/xlanstar/harness/agent/tool"
	"github.com/xlanstar/harness/session"
)

// ToolName is the name of the tool.
const ToolName = "ask_user"

// ErrNotWaiting is returned by RespondTo for a call that is not a question
// waiting for an answer.
var ErrNotWaiting = errors.New("askuser: call is not waiting for an answer")

// Question is a question of the model: the tool's arguments, and the Detail
// of its suspended call.
type Question struct {
	Text string `json:"question"`
	// Options are answers to choose from.
	Options []string `json:"options,omitempty"`
	// OptionsOnly accepts only one of the Options as the answer. A UI
	// should then offer no free text. It has no effect without Options.
	OptionsOnly bool `json:"options_only,omitempty"`
	// Rejected is the previous answer to this call, refused by Match. It
	// is set by the tool, never by the model.
	Rejected string `json:"rejected,omitempty"`
}

// Match returns the answer the tool accepts for text, and whether it
// accepts one. An option matches regardless of case and surrounding
// space, and is returned as written in Options; another non-blank text is
// returned trimmed unless OptionsOnly restricts the answer to the options.
func (q Question) Match(text string) (string, bool) {
	text = strings.TrimSpace(text)
	if text == "" {
		return "", false
	}
	for _, option := range q.Options {
		if strings.EqualFold(strings.TrimSpace(option), text) {
			return option, true
		}
	}
	if q.OptionsOnly && len(q.Options) > 0 {
		return "", false
	}
	return text, true
}

// Reply answers a question. It is the Resume payload.
type Reply struct {
	Answer string `json:"answer,omitempty"`
	// Declined means the user chose not to answer; the model is told so
	// and goes on without the answer.
	Declined bool `json:"declined,omitempty"`
}

// Tool is the extension that adds the ask_user tool.
//
// The tool is annotated ReadOnly: asking changes nothing outside the
// conversation, so permission extensions such as approval do not put a
// second question in front of it. It is ReplaySafe: after a crash before
// the pause is recorded, the call simply asks again.
type Tool struct{}

var _ session.Extension = Tool{}

// Name implements the optional extension name.
func (Tool) Name() string { return "askuser" }

var argsSchema = json.RawMessage(`{"type":"object","properties":{` +
	`"question":{"type":"string","minLength":1,"description":"One clear, self-contained question"},` +
	`"options":{"type":"array","items":{"type":"string","minLength":1},` +
	`"description":"Answers to choose from, when the answer is one of a few choices"},` +
	`"options_only":{"type":"boolean","description":"Accept only one of the options as the answer"}},` +
	`"required":["question"],"additionalProperties":false}`)

// Install implements session.Extension.
func (Tool) Install(b *session.Builder) error {
	b.AddTool(tool.MustNew(agent.ToolSpec{
		Name: ToolName,
		Description: "Ask the user a question and wait for the answer. Use it only when you cannot go on well without " +
			"the user's decision or information you cannot find yourself; do not ask to confirm routine steps.",
		Schema:      argsSchema,
		Annotations: agent.Annotations{ReadOnly: true},
		Replay:      agent.ReplaySafe,
	}, ask))
	return nil
}

// answered is the Detail of the result: the question and its reply.
type answered struct {
	Question
	Reply
}

func ask(ctx context.Context, q Question) (agent.Result, error) {
	payload, isResumed := agent.ResumeFrom(ctx)
	if !isResumed {
		return suspend(q), nil
	}
	var r Reply
	if err := json.Unmarshal(payload, &r); err != nil {
		return agent.ErrorResult("invalid reply to the question"), nil
	}
	if r.Declined {
		return agent.Result{
			Content: agent.Text("The user declined to answer."),
			Detail:  agent.JSON(answered{Question: q, Declined: true}),
		}, nil
	}
	answer, ok := q.Match(r.Answer)
	if !ok {
		q.Rejected = r.Answer
		return suspend(q), nil
	}
	return agent.Result{
		Content: agent.Text("The user answered: " + answer),
		Detail:  agent.JSON(answered{Question: q, Answer: answer}),
	}, nil
}

func suspend(q Question) agent.Result {
	return agent.Result{Suspend: &agent.Suspend{Reason: "question for the user", Detail: agent.JSON(q)}}
}

// Waiting returns the calls of the tool waiting for an answer.
func Waiting(st session.State) []session.PendingCall {
	var out []session.PendingCall
	for _, p := range st.Pending {
		isAskUserCall := p.Name == ToolName && p.Layer == agent.LayerTool
		if isAskUserCall && !p.Resumed {
			out = append(out, p)
		}
	}
	return out
}

// QuestionOf returns the question of a waiting call.
func QuestionOf(call session.PendingCall) Question {
	var q Question
	if json.Unmarshal(call.Detail, &q) != nil {
		_ = json.Unmarshal(call.Args, &q) // validated against the schema before the call ran
	}
	return q
}

// Asked is a question waiting for an answer, and the call that asks it.
type Asked struct {
	CallID string `json:"call_id"`
	Question
}

// Questions returns the questions waiting for an answer, in the order of
// Waiting.
func Questions(st session.State) []Asked {
	var out []Asked
	for _, call := range Waiting(st) {
		out = append(out, Asked{CallID: call.CallID, Question: QuestionOf(call)})
	}
	return out
}

// Respond returns the Command answering call with r.
func Respond(call session.PendingCall, r Reply) session.Command {
	return resume(call.CallID, r)
}

// RespondTo returns the Command answering the question of call callID with
// r. It fails, wrapping ErrNotWaiting, unless callID is a call of the tool
// waiting for an answer (see Waiting): an answer that arrives with a call
// ID, from an HTTP request for example, cannot resume a call another
// extension suspended, such as one waiting for approval.
func RespondTo(st session.State, callID string, r Reply) (session.Command, error) {
	isCall := func(call session.PendingCall) bool { return call.CallID == callID }
	if !slices.ContainsFunc(Waiting(st), isCall) {
		return nil, fmt.Errorf("%w: %q", ErrNotWaiting, callID)
	}
	return resume(callID, r), nil
}

func resume(callID string, r Reply) session.Command {
	return session.Resume{CallID: callID, Payload: agent.JSON(r)}
}

// AskFunc asks the user one question. It may use Question.Match to check
// the answer before returning it.
type AskFunc func(ctx context.Context, q Question) (Reply, error)

// Answer answers every waiting question with ask, in order. The next Run
// passes the answers to the model, or asks again the ones the tool refused.
// An error from ask or from the session stops Answer; the questions not
// answered keep waiting.
func Answer(ctx context.Context, sess *session.Session, ask AskFunc) error {
	for _, asked := range Questions(sess.State()) {
		r, err := ask(ctx, asked.Question)
		if err != nil {
			return err
		}
		if err := sess.Do(ctx, resume(asked.CallID, r)); err != nil {
			return err
		}
	}
	return nil
}
