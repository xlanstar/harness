package openaicodex

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/xlanstar/harness/ai"
	"github.com/xlanstar/harness/ai/catalog"
	"github.com/xlanstar/harness/ai/oauth"
)

const sampleStream = "event: response.completed\n" +
	`data: {"type":"response.completed","response":{"status":"completed","model":"gpt-6-astra",` +
	`"output":[],"usage":{"input_tokens":10,"output_tokens":2}}}` + "\n\n"

// jwt returns an unsigned access token for account, expiring at exp.
func jwt(t *testing.T, account string, exp time.Time) string {
	t.Helper()
	payload := map[string]any{"exp": exp.Unix(), "https://api.openai.com/auth": map[string]any{"chatgpt_account_id": account}}
	b, err := json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}
	return "eyJhbGciOiJub25lIn0." + base64.RawURLEncoding.EncodeToString(b) + ".sig"
}

type request struct {
	path   string
	header http.Header
	body   map[string]any
}

// serve answers every request with sampleStream and records the last one.
func serve(t *testing.T, got *request) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		*got = request{path: r.URL.Path, header: r.Header.Clone()}
		_ = json.Unmarshal(b, &got.body)
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, sampleStream)
	}))
	t.Cleanup(srv.Close)
	return srv
}

func TestNew(t *testing.T) {
	t.Setenv("OPENAI_CODEX_TOKEN", "env-token")
	m := New(nil, "gpt-6-astra")
	if m.Tokens != oauth.StaticToken("env-token") {
		t.Errorf("Tokens = %#v, want OPENAI_CODEX_TOKEN", m.Tokens)
	}
	info, ok := catalog.Lookup(Provider, ai.ModelTypeChat, "gpt-6-astra")
	if !ok {
		t.Fatal("the catalog does not know gpt-6-astra")
	}
	got := m.Info()
	if got.Provider != Provider || got.ContextWindow != info.ContextWindow || got.MaxOutput != info.MaxOutput ||
		got.Pricing.Input != info.Pricing.Input || !got.Thinking {
		t.Errorf("Info() = %+v, want the catalog's %+v", got, info)
	}

	t.Setenv("OPENAI_CODEX_TOKEN", "")
	if _, ok := New(nil, "x").Tokens.(*oauth.Source); !ok {
		t.Error("New(nil) without OPENAI_CODEX_TOKEN does not use Codex CLI's sign-in")
	}
	if tokens := oauth.StaticToken("k"); New(tokens, "x").Tokens != tokens {
		t.Error("New does not keep the token source given")
	}
}

func TestModel_Stream(t *testing.T) {
	var got request
	srv := serve(t, &got)
	token := jwt(t, "acct-1", time.Now().Add(time.Hour))
	m := New(oauth.StaticToken(token), "gpt-6-astra")
	m.BaseURL = srv.URL + "/backend-api/codex"
	req := ai.ChatRequest{
		Messages:    []ai.Message{ai.SystemText("Be brief."), ai.UserText("hi")},
		Thinking:    ai.ThinkingOff,
		Temperature: new(0.3),
		TopP:        new(0.9),
		CacheKey:    "conversation",
	}

	msg, err := ai.Collect(m.Stream(t.Context(), req))
	if err != nil {
		t.Fatal(err)
	}

	if msg.Provider != Provider || msg.StopReason != ai.StopEnd {
		t.Errorf("message from %s, stop %s", msg.Provider, msg.StopReason)
	}
	if got.path != "/backend-api/codex/responses" {
		t.Errorf("path = %s", got.path)
	}
	for name, want := range map[string]string{
		"Authorization": "Bearer " + token, "Chatgpt-Account-Id": "acct-1",
		"Openai-Beta": "responses=experimental", "Originator": originator,
	} {
		if v := got.header.Get(name); v != want {
			t.Errorf("header %s = %q, want %q", name, v, want)
		}
	}
	for _, field := range []string{"temperature", "top_p", "prompt_cache_retention"} {
		if _, ok := got.body[field]; ok {
			t.Errorf("body has %s, which the backend rejects", field)
		}
	}
	if got.body["prompt_cache_key"] != "conversation" || got.body["store"] != false {
		t.Errorf("body = %v", got.body)
	}
}

type tokenFunc func(context.Context) (string, error)

func (f tokenFunc) Token(ctx context.Context) (string, error) { return f(ctx) }

func TestModel_Stream_signInFailure(t *testing.T) {
	var sent atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { sent.Add(1) }))
	defer srv.Close()
	errExpired := errors.New("sign-in expired")
	var fetched atomic.Int32
	for _, tc := range []struct {
		name    string
		tokens  oauth.TokenSource
		req     ai.ChatRequest
		wantErr string
	}{
		{
			name: "token error", tokens: tokenFunc(func(context.Context) (string, error) { return "", errExpired }),
			wantErr: "sign-in expired",
		},
		{name: "not a jwt", tokens: oauth.StaticToken("opaque"), wantErr: "not a jwt"},
		{name: "no account", tokens: oauth.StaticToken(jwt(t, "", time.Now().Add(time.Hour))), wantErr: "no chatgpt account"},
		{name: "no token source", wantErr: "no token source"},
		{
			name: "invalid request",
			tokens: tokenFunc(func(context.Context) (string, error) {
				fetched.Add(1)
				return "", errExpired
			}),
			req:     ai.ChatRequest{ToolChoice: ai.ToolChoice{Mode: ai.ToolChoiceNamed, Name: "missing"}},
			wantErr: "missing",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := &Model{Tokens: tc.tokens, ID: "gpt-6-astra", BaseURL: srv.URL}
			req := tc.req
			if req.Messages == nil {
				req.Messages = []ai.Message{ai.UserText("x")}
			}
			_, err := ai.Collect(m.Stream(t.Context(), req))
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Errorf("err = %v, want it to contain %q", err, tc.wantErr)
			}
		})
	}
	if sent.Load() != 0 || fetched.Load() != 0 {
		t.Errorf("sent %d requests and fetched %d tokens for an invalid request, want none", sent.Load(), fetched.Load())
	}
	m := &Model{Tokens: tokenFunc(func(context.Context) (string, error) { return "", errExpired })}
	if _, err := ai.Collect(m.Stream(t.Context(), ai.ChatRequest{})); !errors.Is(err, errExpired) {
		t.Errorf("err = %v, want the token source's error wrapped", err)
	}
}
