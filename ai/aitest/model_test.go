package aitest_test

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"testing/synctest"

	"github.com/xlanstar/harness/ai"
	"github.com/xlanstar/harness/ai/aitest"
)

func TestCalls(t *testing.T) {
	m := aitest.Script(aitest.Calls("checking", aitest.Call("c1", "search", map[string]string{"q": "go"})))

	msg, err := ai.Collect(m.Stream(t.Context(), ai.ChatRequest{}))
	if err != nil {
		t.Fatal(err)
	}
	calls := msg.ToolCalls()
	if msg.Text() != "checking" || msg.StopReason != ai.StopToolUse || len(calls) != 1 {
		t.Fatalf("msg = %+v", msg)
	}
	if calls[0].ID != "c1" || calls[0].Name != "search" || string(calls[0].Args) != `{"q":"go"}` {
		t.Errorf("call = %+v", calls[0])
	}
}

func TestCall(t *testing.T) {
	tests := []struct {
		name     string
		args     any
		expected string
	}{
		{name: "raw message", args: json.RawMessage(`{"a":1}`), expected: `{"a":1}`},
		{name: "string", args: `{"b":2}`, expected: `{"b":2}`},
		{name: "value", args: struct {
			C int `json:"c"`
		}{C: 3}, expected: `{"c":3}`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := aitest.Call("id", "name", tt.args); string(got.Args) != tt.expected {
				t.Errorf("Args = %s, want %s", got.Args, tt.expected)
			}
		})
	}
}

func TestFailAfter(t *testing.T) {
	boom := errors.New("boom")
	m := aitest.Script(aitest.FailAfter(ai.AssistantText("partial"), boom))

	msg, err := ai.Collect(m.Stream(t.Context(), ai.ChatRequest{}))

	if !errors.Is(err, boom) || msg.Text() != "partial" || msg.StopReason != "" {
		t.Errorf("msg, err = %+v, %v", msg, err)
	}
}

// consume reads m's reply to req in a goroutine, passing on each chunk,
// then the error that ended the stream (nil when it finished).
func consume(ctx context.Context, m *aitest.Model, req ai.ChatRequest) (<-chan ai.Chunk, <-chan error) {
	chunks, done := make(chan ai.Chunk), make(chan error, 1)
	go func() {
		for c, err := range m.Stream(ctx, req) {
			if err != nil {
				done <- err
				return
			}
			chunks <- c
		}
		done <- nil
	}()
	return chunks, done
}

// checkHeld fails the test if the stream goes on before it is released.
func checkHeld(t *testing.T, chunks <-chan ai.Chunk, done <-chan error) {
	t.Helper()
	synctest.Wait()
	select {
	case c := <-chunks:
		t.Fatalf("chunk %+v while held", c)
	case err := <-done:
		t.Fatalf("stream ended with %v while held", err)
	default:
	}
}

// finish accumulates the rest of the stream.
func finish(acc *ai.Accumulator, chunks <-chan ai.Chunk, done <-chan error) (ai.Message, error) {
	for {
		select {
		case c := <-chunks:
			acc.Add(c)
		case err := <-done:
			return acc.Message(), err
		}
	}
}

// The tests run in synctest bubbles, which also fail on a goroutine left
// blocked.
func TestHang(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		chunks, done := consume(ctx, aitest.Script(aitest.Hang()), ai.ChatRequest{})
		checkHeld(t, chunks, done)

		cancel()

		if err := <-done; !errors.Is(err, context.Canceled) {
			t.Fatalf("err = %v, want context.Canceled", err)
		}
	})
}

func TestGate(t *testing.T) {
	boom := errors.New("boom")
	closeChan := func(c chan struct{}) { close(c) }
	tests := []struct {
		name    string
		reply   aitest.Response
		release func(chan struct{})
		wantErr error
	}{
		{name: "released by close", reply: aitest.Reply("hello"), release: closeChan},
		{name: "released by send", reply: aitest.Reply("hello"), release: func(c chan struct{}) { c <- struct{}{} }},
		{name: "reply fails", reply: aitest.FailAfter(ai.AssistantText("hello"), boom), release: closeChan, wantErr: boom},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				release := make(chan struct{})
				// The gated reply is the second position's.
				m := aitest.Script(aitest.Reply("first"), aitest.Gate(release, tt.reply))
				req := ai.ChatRequest{Messages: []ai.Message{ai.UserText("q"), ai.AssistantText("first"), ai.UserText("again")}}
				chunks, done := consume(t.Context(), m, req)

				var acc ai.Accumulator
				acc.Add(<-chunks)
				if partial := acc.Message(); partial.Text() != "he" {
					t.Fatalf("partial = %+v, want the first delta", partial)
				}
				checkHeld(t, chunks, done)

				tt.release(release)

				msg, err := finish(&acc, chunks, done)
				if !errors.Is(err, tt.wantErr) || msg.Text() != "hello" {
					t.Fatalf("msg, err = %+v, %v; want hello, %v", msg, err, tt.wantErr)
				}
				if tt.wantErr == nil && (msg.StopReason != ai.StopEnd || msg.Provider != "fake" || msg.Model != "fake-1") {
					t.Fatalf("msg = %+v, want a finished reply", msg)
				}
			})
		})
	}
}

func TestGate_cancelled(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		release := make(chan struct{})
		chunks, done := consume(ctx, aitest.Script(aitest.Gate(release, aitest.Reply("hello"))), ai.ChatRequest{})
		<-chunks
		checkHeld(t, chunks, done)

		cancel()

		if err := <-done; !errors.Is(err, context.Canceled) {
			t.Fatalf("err = %v, want context.Canceled", err)
		}
	})
}

func TestModel_Stream(t *testing.T) {
	m := aitest.Script(aitest.Reply("first"), aitest.Reply("second"))
	m.Usage = ai.Usage{Input: 3, Output: 1}

	// The reply is picked by the assistant messages in the request: the
	// same position gets the same reply, however many calls came before.
	for range 2 {
		msg, err := ai.Collect(m.Stream(t.Context(), ai.ChatRequest{Messages: []ai.Message{ai.UserText("q")}}))
		if err != nil {
			t.Fatal(err)
		}
		if msg.Text() != "first" || msg.StopReason != ai.StopEnd ||
			msg.Provider != "fake" || msg.Model != "fake-1" || msg.Usage.Output != 1 {
			t.Fatalf("msg = %+v", msg)
		}
	}
	history := []ai.Message{ai.UserText("q"), ai.AssistantText("first"), ai.UserText("again")}
	if text, _, err := ai.Complete(t.Context(), m, ai.ChatRequest{Messages: history}); err != nil || text != "second" {
		t.Fatalf("second position = %q, %v", text, err)
	}
	if got := len(m.Requests()); got != 3 {
		t.Errorf("%d requests recorded, want 3", got)
	}
}

func TestModel_Stream_byCall(t *testing.T) {
	m := aitest.Script(aitest.Reply("first"), aitest.Reply("second"))
	m.ByCall = true
	req := ai.ChatRequest{Messages: []ai.Message{ai.UserText("q")}}

	var texts []string
	for range 2 {
		text, _, err := ai.Complete(t.Context(), m, req)
		if err != nil {
			t.Fatal(err)
		}
		texts = append(texts, text)
	}

	if texts[0] != "first" || texts[1] != "second" {
		t.Errorf("replies = %q", texts)
	}
}

func TestModel_Stream_errors(t *testing.T) {
	boom := errors.New("boom")
	tests := []struct {
		name string
		m    *aitest.Model
		req  ai.ChatRequest
		want error // nil: any error
	}{
		{name: "scripted failure", m: aitest.Script(aitest.Fail(boom)), want: boom},
		{name: "no script left", m: aitest.Script()},
		{
			name: "invalid request",
			m:    aitest.Script(aitest.Reply("unused")),
			req:  ai.ChatRequest{ToolChoice: ai.ToolChoice{Mode: ai.ToolChoiceRequired}},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := ai.Collect(tt.m.Stream(t.Context(), tt.req))
			if err == nil || tt.want != nil && !errors.Is(err, tt.want) {
				t.Errorf("err = %v, want %v", err, tt.want)
			}
			if got := len(tt.m.Requests()); got != 1 {
				t.Errorf("%d requests recorded, want 1", got)
			}
		})
	}
}

func TestStreamMessage(t *testing.T) {
	msg := ai.Message{
		Role: ai.RoleAssistant, StopReason: ai.StopToolUse, Provider: "p", Model: "m",
		Content: []ai.Part{
			{Type: ai.PartThinking, Text: "hmm", Signature: "sig"},
			ai.TextPart("hello"),
			{Type: ai.PartToolCall, ToolCall: &ai.ToolCall{ID: "c1", Name: "t", Args: json.RawMessage(`{"x":1}`)}},
			{Type: ai.PartImage, MediaType: "image/png", Data: []byte("png")},
		},
	}

	var chunks int
	got, err := ai.Collect(func(yield func(ai.Chunk, error) bool) {
		for c, err := range aitest.StreamMessage(t.Context(), msg) {
			chunks++
			if !yield(c, err) {
				return
			}
		}
	})
	if err != nil {
		t.Fatal(err)
	}
	// Text and arguments come in two deltas each, to exercise accumulation.
	if chunks != 8 {
		t.Errorf("%d chunks, want 8", chunks)
	}
	gotJSON, _ := json.Marshal(got)
	wantJSON, _ := json.Marshal(msg)
	if string(gotJSON) != string(wantJSON) {
		t.Errorf("message =\n%s\nwant\n%s", gotJSON, wantJSON)
	}
}

func TestStreamMessage_cancelled(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	_, err := ai.Collect(aitest.StreamMessage(ctx, ai.AssistantText("hi")))

	if !errors.Is(err, context.Canceled) {
		t.Errorf("err = %v, want context.Canceled", err)
	}
}
