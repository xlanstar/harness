package llmproxy_test

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/xlanstar/harness/agent"
	"github.com/xlanstar/harness/ai"
	. "github.com/xlanstar/harness/ai/aitest"
	"github.com/xlanstar/harness/ai/proxy"
	"github.com/xlanstar/harness/extension/llmproxy"
	"github.com/xlanstar/harness/session"
	"github.com/xlanstar/harness/session/memstore"
	. "github.com/xlanstar/harness/session/sessiontest"
)

// echo installs the scripted conversations' tool.
var echo = tools{Echo("echo")}

type tools []agent.Tool

func (ts tools) Install(b *session.Builder) error {
	for _, t := range ts {
		b.AddTool(t)
	}
	return nil
}

var (
	large  = ai.ModelInfo{ID: "large", ContextWindow: 200_000, Tools: true}
	small  = ai.ModelInfo{ID: "small", ContextWindow: 32_000, Tools: true}
	judge  = ai.ModelInfo{ID: "judge", Type: ai.ModelTypeClassifier}
	artist = ai.ModelInfo{ID: "artist", Type: ai.ModelTypeImage}
	reader = ai.ModelInfo{ID: "reader", Type: ai.ModelTypeEmbedding}
)

// receivedCall is what the fake proxy saw of one call.
type receivedCall struct {
	model, key string
}

// fakeProxy answers stream calls with a scripted model, as a proxy relays
// its provider's chunks, answers classifier, image and embedding calls with
// an empty result, and records each call.
type fakeProxy struct {
	model *Model

	mu    sync.Mutex
	calls []receivedCall
}

func (p *fakeProxy) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(r.Body)
	var head struct {
		Model string `json:"model"`
	}
	if err == nil {
		err = json.Unmarshal(body, &head)
	}
	if err != nil {
		proxy.WriteError(w, http.StatusBadRequest, proxy.CodeBadRequest, err.Error())
		return
	}
	p.mu.Lock()
	p.calls = append(p.calls, receivedCall{model: head.Model, key: r.Header.Get(proxy.IdempotencyKeyHeader)})
	p.mu.Unlock()
	switch r.URL.Path {
	case proxy.ClassifyPath:
		_ = proxy.WriteResult(w, ai.ClassifierResult{})
	case proxy.ImagesPath:
		_ = proxy.WriteResult(w, ai.ImageResult{})
	case proxy.EmbeddingsPath:
		_ = proxy.WriteResult(w, ai.EmbeddingResult{})
	default:
		var req ai.ChatRequest
		if err := json.Unmarshal(body, &req); err != nil {
			proxy.WriteError(w, http.StatusBadRequest, proxy.CodeBadRequest, err.Error())
			return
		}
		p.stream(w, r, req)
	}
}

func (p *fakeProxy) stream(w http.ResponseWriter, r *http.Request, req ai.ChatRequest) {
	out := proxy.NewStreamWriter(w)
	for ch, err := range p.model.Stream(r.Context(), req) {
		if err != nil {
			_ = out.SendError(proxy.CodeOf(err), err.Error())
			return
		}
		if out.Send(ch) != nil {
			return
		}
	}
}

func (p *fakeProxy) received() []receivedCall {
	p.mu.Lock()
	defer p.mu.Unlock()
	return slices.Clone(p.calls)
}

func start(t *testing.T, responses ...Response) (*fakeProxy, *proxy.Client) {
	t.Helper()
	p := &fakeProxy{model: Script(responses...)}
	srv := httptest.NewServer(p)
	t.Cleanup(srv.Close)
	return p, &proxy.Client{URL: srv.URL, Token: "t", HTTPClient: srv.Client()}
}

func open(t *testing.T, store session.Store, exts ...session.Extension) *session.Session {
	t.Helper()
	sess, err := session.Open(t.Context(), store, "", exts...)
	if err != nil {
		t.Fatal(err)
	}
	return sess
}

func send(t *testing.T, sess *session.Session, id, text string) {
	t.Helper()
	if err := sess.Do(t.Context(), session.Send{ID: id, Msg: ai.UserText(text)}); err != nil {
		t.Fatal(err)
	}
	if _, err := Drain(t.Context(), sess); err != nil {
		t.Fatal(err)
	}
}

func TestModels_Install(t *testing.T) {
	t.Parallel()
	p, client := start(t, Reply("one"), Reply("two"))
	sess := open(t, memstore.New(), llmproxy.Models{Client: client, Models: []ai.ModelInfo{large, small}})

	if info, _ := sess.ModelInfo(); info != large {
		t.Errorf("default model = %+v, want the first, %+v", info, large)
	}
	send(t, sess, "u1", "hello")
	if err := sess.Do(t.Context(), session.SetModel{Ref: small.ID}); err != nil {
		t.Fatal(err)
	}
	send(t, sess, "u2", "again")

	if got := sess.State().LastAnswer(); got != "two" {
		t.Errorf("answer = %q, want %q", got, "two")
	}
	var models []string
	for _, c := range p.received() {
		models = append(models, c.model)
	}
	if want := []string{large.ID, small.ID}; !slices.Equal(models, want) {
		t.Errorf("models sent = %v, want the logical models %v", models, want)
	}
}

// TestModels_Install_mixedCatalog checks that only chat models are
// registered: a session cannot answer with the others.
func TestModels_Install_mixedCatalog(t *testing.T) {
	t.Parallel()
	_, client := start(t)
	catalog := []ai.ModelInfo{judge, large, artist, reader, small}
	sess := open(t, memstore.New(), llmproxy.Models{Client: client, Models: catalog})

	if info, _ := sess.ModelInfo(); info != large {
		t.Errorf("default model = %+v, want the first chat model, %+v", info, large)
	}
	if err := sess.Do(t.Context(), session.SetModel{Ref: small.ID}); err != nil {
		t.Errorf("SetModel(%s) = %v", small.ID, err)
	}
	for _, info := range []ai.ModelInfo{judge, artist, reader} {
		if err := sess.Do(t.Context(), session.SetModel{Ref: info.ID}); err == nil {
			t.Errorf("SetModel(%s) succeeded, want the %s model unregistered", info.ID, info.Type)
		}
	}
}

func TestModels_Install_errors(t *testing.T) {
	t.Parallel()
	_, client := start(t)
	tests := []struct {
		name     string
		ext      llmproxy.Models
		contains string
	}{
		{
			name:     "no client",
			ext:      llmproxy.Models{Models: []ai.ModelInfo{large}},
			contains: "no Client",
		},
		{
			name:     "no models",
			ext:      llmproxy.Models{Client: client},
			contains: "no Models",
		},
		{
			name:     "no chat models",
			ext:      llmproxy.Models{Client: client, Models: []ai.ModelInfo{judge, artist}},
			contains: "no chat Models",
		},
		{
			name:     "duplicate model",
			ext:      llmproxy.Models{Client: client, Models: []ai.ModelInfo{large, large}},
			contains: "duplicate model",
		},
		{
			name:     "model without id",
			ext:      llmproxy.Models{Client: client, Models: []ai.ModelInfo{{}}},
			contains: "empty ref",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			_, err := session.Open(t.Context(), memstore.New(), "", tt.ext)
			if err == nil || !strings.Contains(err.Error(), tt.contains) {
				t.Errorf("Open() error = %v, want it to contain %q", err, tt.contains)
			}
		})
	}
}

// TestModels_keys checks that each model call is keyed by the scope and the
// step it follows.
func TestModels_keys(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		ext  func(client *proxy.Client) llmproxy.Models
		// expectedKey returns the key of a call that follows step.
		expectedKey func(step string) string
	}{
		{
			name: "scope",
			ext: func(c *proxy.Client) llmproxy.Models {
				return llmproxy.Models{Client: c, Models: []ai.ModelInfo{large}, Scope: "conv-1"}
			},
			expectedKey: func(step string) string { return "conv-1/" + step },
		},
		{
			name: "no scope",
			ext: func(c *proxy.Client) llmproxy.Models {
				return llmproxy.Models{Client: c, Models: []ai.ModelInfo{large}}
			},
			expectedKey: func(string) string { return "" },
		},
		{
			name: "key func",
			ext: func(c *proxy.Client) llmproxy.Models {
				key := func(ctx context.Context) string { return llmproxy.Key(ctx, "late-"+session.StateFrom(ctx).Model) }
				return llmproxy.Models{Client: c, Models: []ai.ModelInfo{large}, Scope: "ignored", Key: key}
			},
			expectedKey: func(step string) string { return "late-large/" + step },
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			p, client := start(t, Calls("", Call("c1", "echo", `{"text":"x"}`)), Reply("done"))
			sess := open(t, memstore.New(), tt.ext(client), echo)
			send(t, sess, "u", "hello")

			path, err := sess.Path(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			// A call follows the head when it is made: the last step before
			// the assistant message it answers with.
			var expected []string
			for i, st := range path {
				if i > 0 && isAssistant(t, st) {
					expected = append(expected, tt.expectedKey(path[i-1].ID))
				}
			}
			var keys []string
			for _, c := range p.received() {
				keys = append(keys, c.key)
			}
			if len(expected) != 2 || !slices.Equal(keys, expected) {
				t.Errorf("keys = %q, want %q", keys, expected)
			}
		})
	}
}

func isAssistant(t *testing.T, st session.Step) bool {
	t.Helper()
	if st.Kind != session.KindMessage {
		return false
	}
	var body session.MessageBody
	if err := json.Unmarshal(st.Body, &body); err != nil {
		t.Fatal(err)
	}
	return body.Msg.Role == ai.RoleAssistant
}

func TestModels_Model(t *testing.T) {
	t.Parallel()
	p, client := start(t, Reply("summary"), Reply("summary"))
	m := llmproxy.Models{Client: client, Models: []ai.ModelInfo{large}, Scope: "conv-1"}.Model(small)

	if m.Info() != small {
		t.Errorf("Info() = %+v, want %+v", m.Info(), small)
	}
	req := ai.ChatRequest{Messages: []ai.Message{ai.UserText("summarize")}}
	text, _, err := ai.Complete(t.Context(), m, req)
	if err != nil || text != "summary" {
		t.Fatalf("Complete() = %q, %v", text, err)
	}
	auxiliary := agent.WithStep(t.Context(), agent.StepInfo{StepID: "s1", Purpose: "compact"})
	if _, _, err := ai.Complete(auxiliary, m, req); err != nil {
		t.Fatal(err)
	}
	// Outside a session's model call there is no step to key the call by;
	// an auxiliary call is keyed apart from the agent's call on its step.
	want := []receivedCall{{model: small.ID}, {model: small.ID, key: "conv-1/compact/s1"}}
	if got := p.received(); !slices.Equal(got, want) {
		t.Errorf("calls = %+v, want %+v", got, want)
	}
}

// TestModels_otherKinds checks that the classifier, image and embedding
// models are keyed as the session's own models.
func TestModels_otherKinds(t *testing.T) {
	t.Parallel()
	inCall := agent.WithStep(t.Context(), agent.StepInfo{StepID: "s1"})
	tests := []struct {
		name     string
		ext      llmproxy.Models
		expected string
	}{
		{name: "scope", ext: llmproxy.Models{Scope: "conv-1"}, expected: "conv-1/s1"},
		{name: "no scope", ext: llmproxy.Models{}, expected: ""},
		{
			name:     "key func",
			ext:      llmproxy.Models{Scope: "ignored", Key: func(context.Context) string { return "custom" }},
			expected: "custom",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			p, client := start(t)
			tt.ext.Client = client
			classifier := tt.ext.ClassifierModel(judge)
			if classifier.Info() != judge {
				t.Errorf("ClassifierModel().Info() = %+v, want %+v", classifier.Info(), judge)
			}
			_, err := classifier.Classify(inCall, ai.ClassifierRequest{Questions: map[string]ai.ClassifierQuestion{
				"done": ai.BoolQuestion{Instructions: "is it done", True: "yes", False: "no"},
			}})
			if err != nil {
				t.Fatal(err)
			}
			image := tt.ext.ImageModel(artist)
			if image.Info() != artist {
				t.Errorf("ImageModel().Info() = %+v, want %+v", image.Info(), artist)
			}
			if _, err := image.Generate(inCall, ai.ImageRequest{Input: []ai.Part{ai.TextPart("a cat")}}); err != nil {
				t.Fatal(err)
			}
			embedding := tt.ext.EmbeddingModel(reader)
			if embedding.Info() != reader {
				t.Errorf("EmbeddingModel().Info() = %+v, want %+v", embedding.Info(), reader)
			}
			if _, err := embedding.Embed(inCall, ai.EmbeddingRequest{Input: []string{"a cat"}}); err != nil {
				t.Fatal(err)
			}
			want := []receivedCall{
				{model: judge.ID, key: tt.expected}, {model: artist.ID, key: tt.expected}, {model: reader.ID, key: tt.expected},
			}
			if got := p.received(); !slices.Equal(got, want) {
				t.Errorf("calls = %+v, want %+v", got, want)
			}
		})
	}
}

func TestModels_errors(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name     string
		response Response
		sentinel error
		code     string
	}{
		{
			name:     "context overflow",
			response: Fail(ai.ErrContextOverflow),
			sentinel: ai.ErrContextOverflow,
			code:     proxy.CodeContextOverflow,
		},
		{
			name:     "transient",
			response: Fail(ai.ErrTransient),
			sentinel: ai.ErrTransient,
			code:     proxy.CodeTransient,
		},
		{
			name:     "other",
			response: Fail(errors.New("bad key")),
			sentinel: nil,
			code:     proxy.CodeUpstream,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			_, client := start(t, tt.response)
			m := llmproxy.Models{Client: client, Models: []ai.ModelInfo{large}}.Model(large)
			_, err := ai.Collect(m.Stream(t.Context(), ai.ChatRequest{}))
			var perr *proxy.Error
			if !errors.As(err, &perr) || perr.Code != tt.code {
				t.Fatalf("err = %v, want a proxy error %q", err, tt.code)
			}
			if tt.sentinel != nil && !errors.Is(err, tt.sentinel) {
				t.Errorf("err = %v, want %v", err, tt.sentinel)
			}
		})
	}
}

func TestKey(t *testing.T) {
	t.Parallel()
	inCall := agent.WithStep(t.Context(), agent.StepInfo{StepID: "s1"})
	tests := []struct {
		name     string
		ctx      context.Context
		scope    string
		expected string
	}{
		{name: "scope and step", ctx: inCall, scope: "conv", expected: "conv/s1"},
		{
			name:     "purpose",
			ctx:      agent.WithStep(t.Context(), agent.StepInfo{StepID: "s1", Purpose: "compact"}),
			scope:    "conv",
			expected: "conv/compact/s1",
		},
		{name: "no scope", ctx: inCall, scope: "", expected: ""},
		{name: "no step", ctx: t.Context(), scope: "conv", expected: ""},
		{
			name:     "purpose without step",
			ctx:      agent.WithStep(t.Context(), agent.StepInfo{Purpose: "compact"}),
			scope:    "conv",
			expected: "",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if got := llmproxy.Key(tt.ctx, tt.scope); got != tt.expected {
				t.Errorf("Key() = %q, want %q", got, tt.expected)
			}
		})
	}
}

var toolTurn = []Response{Calls("", Call("c1", "echo", `{"text":"x"}`)), Reply("done")}

func TestRecoveryEquivalence(t *testing.T) {
	t.Parallel()
	_, client := start(t, toolTurn...)
	CheckRecovery(t, Scenario{
		Extensions: func() []session.Extension {
			return []session.Extension{
				llmproxy.Models{Client: client, Models: []ai.ModelInfo{large}, Scope: "conv-1"},
				echo,
			}
		},
		Inputs: []session.Command{session.Send{ID: "u", Msg: ai.UserText("hello")}},
	})
}

// TestKeysSurviveRecovery checks what the keys are for: a call recovered
// after a crash carries the key it had in an uninterrupted run, so that the
// proxy can answer it again instead of charging twice.
func TestKeysSurviveRecovery(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	run := func(t *testing.T, store session.Store) ([]string, error) {
		t.Helper()
		p, client := start(t, toolTurn...)
		sess, err := session.Open(ctx, store, "",
			llmproxy.Models{Client: client, Models: []ai.ModelInfo{large}, Scope: "conv-1"}, echo)
		if err != nil {
			return nil, err
		}
		if err := sess.Do(ctx, session.Send{ID: "u", Msg: ai.UserText("hello")}); err != nil && !errors.Is(err, ErrCrash) {
			return nil, err
		}
		_, err = Drain(ctx, sess)
		var keys []string
		for _, c := range p.received() {
			keys = append(keys, c.key)
		}
		return keys, err
	}
	baseline := memstore.New()
	want, err := run(t, baseline)
	if err != nil {
		t.Fatal(err)
	}
	for crashAfter := 1; crashAfter < baseline.Len(); crashAfter++ {
		store := memstore.New()
		before, err := run(t, &CrashStore{Store: store, Limit: crashAfter})
		if !errors.Is(err, ErrCrash) {
			t.Fatalf("crash after %d appends: err = %v, want a crash", crashAfter, err)
		}
		after, err := run(t, store)
		if err != nil {
			t.Fatalf("recovery after %d appends: %v", crashAfter, err)
		}
		for _, key := range slices.Concat(before, after) {
			if !slices.Contains(want, key) {
				t.Errorf("crash after %d appends: key %q is not one of the uninterrupted run's %q", crashAfter, key, want)
			}
		}
	}
}
