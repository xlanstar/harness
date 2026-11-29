package session_test

import (
	"encoding/json"
	"testing"

	"github.com/xlanstar/harness/ai"
	"github.com/xlanstar/harness/session"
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
		{name: "body does not decode", step: session.Step{ID: "x", Kind: session.KindMessage, Body: json.RawMessage(`[1]`)}},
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
		{name: "body does not decode", step: session.Step{ID: "x", Kind: session.KindSettled, Body: json.RawMessage(`"stop"`)}},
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
