package anthropic

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/xlanstar/harness/ai"
	"github.com/xlanstar/harness/ai/oauth"
)

// claudeCredentials is a Claude Code .credentials.json with a sign-in, and
// fields harness does not use.
const claudeCredentials = `{"claudeAiOauth":{"accessToken":"sk-ant-oat01-a","refreshToken":"sk-ant-ort01-r",` +
	`"expiresAt":1893456000000,"scopes":["user:inference"],"subscriptionType":"max"},"mcpOAuth":{"x":1}}`

func TestCredentialsFile(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("CLAUDE_CONFIG_DIR", dir)
	path := filepath.Join(dir, ".credentials.json")
	f := NewCredentialsFile("")
	if _, err := f.Load(t.Context()); !errors.Is(err, oauth.ErrSignInRequired) || !strings.Contains(err.Error(), path) {
		t.Fatalf("Load() of a missing file: %v, want ErrSignInRequired naming %s", err, path)
	}
	if err := os.WriteFile(path, []byte(claudeCredentials), 0o600); err != nil {
		t.Fatal(err)
	}
	got, err := f.Load(t.Context())
	if err != nil || got.Access != "sk-ant-oat01-a" || got.Refresh != "sk-ant-ort01-r" ||
		!got.Expiry.Equal(time.UnixMilli(1893456000000)) || len(got.Scopes) != 1 {
		t.Fatalf("Load() = %+v, %v", got, err)
	}

	expiry := time.UnixMilli(1900000000000)
	if err := f.Save(t.Context(), oauth.Tokens{Access: "sk-ant-oat01-b", Refresh: "sk-ant-ort01-s", Expiry: expiry}); err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(path)
	var doc struct {
		ClaudeAIOAuth map[string]any `json:"claudeAiOauth"`
		MCPOAuth      map[string]any `json:"mcpOAuth"`
	}
	if err := json.Unmarshal(b, &doc); err != nil {
		t.Fatal(err)
	}
	saved := doc.ClaudeAIOAuth
	if saved["accessToken"] != "sk-ant-oat01-b" || saved["refreshToken"] != "sk-ant-ort01-s" ||
		saved["expiresAt"] != float64(expiry.UnixMilli()) || saved["subscriptionType"] != "max" ||
		saved["scopes"] == nil || doc.MCPOAuth == nil {
		t.Errorf("file = %s, want the new tokens and the other fields kept", b)
	}
}

// A subscription signed in by a TokenSource sends its token as Claude Code
// would; a token it fails to return fails the request before it is sent.
func TestNewSubscription(t *testing.T) {
	var auth, beta string
	var requests int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests++
		auth, beta = r.Header.Get("Authorization"), strings.Join(r.Header.Values("anthropic-beta"), ",")
		_, _ = io.ReadAll(r.Body)
		w.Header().Set("content-type", "text/event-stream")
		_, _ = io.WriteString(w, sampleStream)
	}))
	defer srv.Close()
	env(t, "ANTHROPIC_API_KEY", "leaked")
	req := ai.ChatRequest{Messages: []ai.Message{ai.UserText("x")}}

	m := NewSubscription(oauth.StaticToken("sk-ant-oat01-t"), "claude-x")
	m.BaseURL = srv.URL
	if _, err := ai.Collect(m.Stream(t.Context(), req)); err != nil {
		t.Fatal(err)
	}
	if auth != "Bearer sk-ant-oat01-t" || beta != strings.Join(subscriptionBetas, ",") || m.APIKey != "" {
		t.Errorf("auth %q, beta %q, key %q; want the token source's, as Claude Code sends it", auth, beta, m.APIKey)
	}

	requests = 0
	m = NewSubscription(oauth.StaticToken(""), "claude-x")
	m.BaseURL = srv.URL
	if _, err := ai.Collect(m.Stream(t.Context(), req)); err == nil || requests != 0 {
		t.Errorf("err = %v after %d requests, want the token's error before any", err, requests)
	}
	if _, ok := NewSubscription(nil, "claude-x").Tokens.(*oauth.Source); !ok {
		t.Error("a nil TokenSource is not Claude Code's sign-in")
	}
}

func TestNewTokenSource_refresh(t *testing.T) {
	var body map[string]string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(b, &body)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"access_token":"sk-ant-oat01-new","refresh_token":"sk-ant-ort01-new","expires_in":28800}`)
	}))
	defer srv.Close()
	path := filepath.Join(t.TempDir(), ".credentials.json")
	expired := strings.Replace(claudeCredentials, "1893456000000", "1000", 1)
	if err := os.WriteFile(path, []byte(expired), 0o600); err != nil {
		t.Fatal(err)
	}
	c := OAuthConfig()
	c.TokenURL = srv.URL
	got, err := newTokenSource(path, c).Token(t.Context())
	if err != nil || got != "sk-ant-oat01-new" {
		t.Fatalf("Token() = %q, %v", got, err)
	}
	if body["grant_type"] != "refresh_token" || body["refresh_token"] != "sk-ant-ort01-r" || body["client_id"] != c.ClientID {
		t.Errorf("refresh = %v, want Claude Code's client and the file's refresh token", body)
	}
	if saved, err := NewCredentialsFile(path).Load(t.Context()); err != nil || saved.Refresh != "sk-ant-ort01-new" {
		t.Errorf("saved %+v, %v, want the new refresh token", saved, err)
	}
}
