package session_test

import (
	"encoding/json"
	"testing"

	"github.com/xlanstar/harness/ai"
	. "github.com/xlanstar/harness/ai/aitest"
	"github.com/xlanstar/harness/session"
	"github.com/xlanstar/harness/session/memstore"
)

// newStep builds a step with body encoded as the kernel encodes it.
func newStep(t *testing.T, id, parentID string, kind session.StepKind, body any) session.Step {
	t.Helper()
	data, err := json.Marshal(body)
	if err != nil {
		t.Fatal(err)
	}
	return session.Step{ID: id, ParentID: parentID, Kind: kind, Body: data}
}

func messageStep(t *testing.T, id, parentID string, msg ai.Message) session.Step {
	t.Helper()
	return newStep(t, id, parentID, session.KindMessage, session.MessageBody{Msg: msg})
}

func settledStep(t *testing.T, id, parentID string, body session.SettledBody) session.Step {
	t.Helper()
	return newStep(t, id, parentID, session.KindSettled, body)
}

func TestStepMessage(t *testing.T) {
	tests := []struct {
		name       string
		step       session.Step
		expected   string // text of the message
		expectedOK bool
	}{
		{name: "message", step: messageStep(t, "m", "", ai.UserText("hi")), expected: "hi", expectedOK: true},
		{name: "another kind", step: settledStep(t, "s", "", session.SettledBody{Reason: "stop"})},
		{
			name: "body does not decode",
			step: session.Step{ID: "x", Kind: session.KindMessage, Body: json.RawMessage(`[1]`)},
		},
		{name: "no body", step: session.Step{ID: "x", Kind: session.KindMessage}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			body, ok := tt.step.Message()
			if ok != tt.expectedOK || body.Msg.Text() != tt.expected {
				t.Fatalf("Message() = %q, %v; want %q, %v", body.Msg.Text(), ok, tt.expected, tt.expectedOK)
			}
		})
	}
}

func TestStepSettled(t *testing.T) {
	failed := session.SettledBody{Reason: session.ReasonError, Error: "boom"}
	tests := []struct {
		name       string
		step       session.Step
		expected   session.SettledBody
		expectedOK bool
	}{
		{name: "settled", step: settledStep(t, "s", "", failed), expected: failed, expectedOK: true},
		{name: "another kind", step: messageStep(t, "m", "", ai.UserText("hi"))},
		{
			name: "body does not decode",
			step: session.Step{ID: "x", Kind: session.KindSettled, Body: json.RawMessage(`"stop"`)},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			body, ok := tt.step.Settled()
			if ok != tt.expectedOK || body != tt.expected {
				t.Fatalf("Settled() = %+v, %v; want %+v, %v", body, ok, tt.expected, tt.expectedOK)
			}
		})
	}
}

func TestDecodeBody(t *testing.T) {
	st := memstore.New()
	sess := open(t, st, model(Script(Reply("ok"))))
	do(t, sess, send("1", "<b> & </b>"))
	path, err := st.Path(t.Context(), session.Latest)
	if err != nil {
		t.Fatal(err)
	}
	body, err := session.DecodeBody[session.MessageBody](path[0].Body)
	if err != nil || body.Msg.Text() != "<b> & </b>" || body.SendID != "1" {
		t.Fatalf("DecodeBody = %+v, %v; want the message sent", body, err)
	}
	if _, err := session.DecodeBody[session.SettledBody]([]byte(`"stop"`)); err == nil {
		t.Fatal("DecodeBody of a body that does not decode: no error")
	}
}

// TestStepBodyEncoding pins the encoding of bodies: the step ID is a hash
// over these bytes, so a change gives recorded content new IDs.
func TestStepBodyEncoding(t *testing.T) {
	st := memstore.New()
	sess := open(t, st, model(Script()))
	do(t, sess, send("1", "<b> & </b>"))
	path, err := st.Path(t.Context(), session.Latest)
	if err != nil {
		t.Fatal(err)
	}
	const expectedBody = `{"msg":{"role":"user","content":[{"type":"text","text":"\u003cb\u003e \u0026 \u003c/b\u003e"}]},"sendId":"1"}`
	const expectedID = "01ac6db32ac424c852dc8949"
	if got := string(path[0].Body); got != expectedBody {
		t.Fatalf("body = %s\nwant %s", got, expectedBody)
	}
	if got := path[0].ID; got != expectedID {
		t.Fatalf("ID = %s, want %s", got, expectedID)
	}
}

// TestCustomBodyEncoding: a zero Usage is left out, so custom steps written
// without one keep the bytes, and the IDs, they had before Usage was added.
func TestCustomBodyEncoding(t *testing.T) {
	tests := []struct {
		name         string
		cmd          session.AppendCustom
		expectedBody string
	}{
		{
			name:         "zero usage",
			cmd:          session.AppendCustom{Type: "note", Data: json.RawMessage(`{"n":1}`)},
			expectedBody: `{"type":"note","data":{"n":1}}`,
		},
		{
			name:         "usage",
			cmd:          session.AppendCustom{Type: "note", Usage: ai.Usage{Input: 5, CostUSD: 0.01}},
			expectedBody: `{"type":"note","usage":{"input":5,"costUSD":0.01}}`,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			st := memstore.New()
			do(t, open(t, st, model(Script())), tt.cmd)
			path, err := st.Path(t.Context(), session.Latest)
			if err != nil {
				t.Fatal(err)
			}
			if got := string(path[len(path)-1].Body); got != tt.expectedBody {
				t.Fatalf("body = %s\nwant %s", got, tt.expectedBody)
			}
		})
	}
}
