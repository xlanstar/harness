package openaicodex

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/xlanstar/harness/ai"
	"github.com/xlanstar/harness/ai/oauth"
)

// authJSON is a Codex CLI auth.json with the tokens, and fields harness
// does not use.
func authJSON(access, refresh string) []byte {
	doc := map[string]any{
		"auth_mode": "chatgpt", "OPENAI_API_KEY": nil,
		"tokens": map[string]any{"id_token": "old-id", "access_token": access, "refresh_token": refresh, "account_id": "a"},
	}
	b, _ := json.Marshal(doc)
	return b
}

// writeAuth writes authJSON in dir, with refresh token r1, and returns its
// path.
func writeAuth(t *testing.T, dir, access string) string {
	t.Helper()
	path := filepath.Join(dir, "auth.json")
	if err := os.WriteFile(path, authJSON(access, "r1"), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func readAuth(t *testing.T, path string) map[string]any {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var doc map[string]any
	if err := json.Unmarshal(b, &doc); err != nil {
		t.Fatal(err)
	}
	return doc
}

// tokenServer is a token endpoint that answers refreshes with reply and
// status, and counts them.
type tokenServer struct {
	*httptest.Server
	refreshes atomic.Int32
	mu        sync.Mutex
	form      url.Values // of the last refresh
}

func (s *tokenServer) lastForm() url.Values {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.form
}

func newTokenServer(t *testing.T, status int, reply string) *tokenServer {
	t.Helper()
	s := &tokenServer{}
	s.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.refreshes.Add(1)
		_ = r.ParseForm()
		s.mu.Lock()
		s.form = r.PostForm
		s.mu.Unlock()
		// A slow reply lets concurrent callers pile up behind the refresh.
		time.Sleep(10 * time.Millisecond)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = io.WriteString(w, reply)
	}))
	t.Cleanup(s.Close)
	return s
}

// tokenSource returns NewTokenSource(path), refreshed at tokenURL.
func tokenSource(path, tokenURL string) *oauth.Source {
	c := OAuthConfig()
	c.TokenURL = tokenURL
	return newTokenSource(path, c)
}

func TestNewTokenSource(t *testing.T) {
	srv := newTokenServer(t, http.StatusOK, `{}`)
	valid := jwt(t, "a", time.Now().Add(time.Hour))
	path := writeAuth(t, t.TempDir(), valid)
	f := tokenSource(path, srv.URL)

	got, err := f.Token(t.Context())
	if err != nil || got != valid {
		t.Fatalf("Token() = %q, %v, want the file's token", got, err)
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if got, err := f.Token(t.Context()); err != nil || got != valid {
		t.Errorf("Token() = %q, %v, want the token kept in memory", got, err)
	}
	if n := srv.refreshes.Load(); n != 0 {
		t.Errorf("%d refreshes of a valid token", n)
	}
}

func TestNewTokenSource_refresh(t *testing.T) {
	fresh := jwt(t, "a", time.Now().Add(240*time.Hour))
	srv := newTokenServer(t, http.StatusOK, `{"access_token":"`+fresh+`","refresh_token":"r2","id_token":"new-id","expires_in":864000}`)
	path := writeAuth(t, t.TempDir(), jwt(t, "a", time.Now().Add(time.Minute)))
	f := tokenSource(path, srv.URL)

	var wg sync.WaitGroup
	tokens := make([]string, 8)
	errs := make([]error, len(tokens))
	for i := range tokens {
		wg.Go(func() { tokens[i], errs[i] = f.Token(t.Context()) })
	}
	wg.Wait()

	for i := range tokens {
		if errs[i] != nil || tokens[i] != fresh {
			t.Errorf("Token() = %q, %v, want the refreshed token", tokens[i], errs[i])
		}
	}
	if n := srv.refreshes.Load(); n != 1 {
		t.Errorf("%d refreshes, want one for all callers", n)
	}
	if form := srv.lastForm(); form.Get("grant_type") != "refresh_token" || form.Get("refresh_token") != "r1" ||
		form.Get("client_id") != OAuthConfig().ClientID {
		t.Errorf("refresh form = %v", form)
	}
	doc := readAuth(t, path)
	saved, _ := doc["tokens"].(map[string]any)
	if saved["access_token"] != fresh || saved["refresh_token"] != "r2" || saved["id_token"] != "new-id" ||
		saved["account_id"] != "a" || doc["auth_mode"] != "chatgpt" {
		t.Errorf("auth.json = %v, want the new tokens and the other fields kept", doc)
	}
	if _, err := time.Parse(time.RFC3339Nano, doc["last_refresh"].(string)); err != nil {
		t.Errorf("last_refresh: %v", err)
	}
	if info, err := os.Stat(path); err != nil || runtime.GOOS != "windows" && info.Mode().Perm() != 0o600 {
		t.Errorf("auth.json mode = %v, %v, want 0600", info.Mode(), err)
	}
	if entries, _ := os.ReadDir(filepath.Dir(path)); len(entries) != 1 {
		t.Errorf("the directory holds %d files, want only auth.json", len(entries))
	}
}

func TestNewTokenSource_refreshFailure(t *testing.T) {
	expired := jwt(t, "a", time.Now().Add(-time.Hour))
	for _, tc := range []struct {
		name          string
		status        int
		reply         string
		wantTransient bool
	}{
		{
			name:   "revoked sign-in",
			status: http.StatusUnauthorized,
			reply:  `{"error":{"code":"refresh_token_reused","message":"already used"}}`,
		},
		{name: "outage", status: http.StatusServiceUnavailable, reply: `upstream unavailable`, wantTransient: true},
		{name: "no access token", status: http.StatusOK, reply: `{"refresh_token":"r2"}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := newTokenServer(t, tc.status, tc.reply)
			path := writeAuth(t, t.TempDir(), expired)
			_, err := tokenSource(path, srv.URL).Token(t.Context())
			if err == nil || errors.Is(err, ai.ErrTransient) != tc.wantTransient {
				t.Errorf("err = %v, want transient %v", err, tc.wantTransient)
			}
			if tc.status == http.StatusUnauthorized && !strings.Contains(err.Error(), "codex login") {
				t.Errorf("err = %v, want it to say how to sign in again", err)
			}
			if saved, _ := readAuth(t, path)["tokens"].(map[string]any); saved["refresh_token"] != "r1" {
				t.Errorf("auth.json changed after a failed refresh: %v", saved)
			}
		})
	}
}

// Another program sharing the file refreshed first, spending the refresh
// token that was read: its tokens are taken.
func TestNewTokenSource_refreshedElsewhere(t *testing.T) {
	dir := t.TempDir()
	path := writeAuth(t, dir, jwt(t, "a", time.Now().Add(-time.Hour)))
	theirs := jwt(t, "a", time.Now().Add(240*time.Hour))
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if err := os.WriteFile(path, authJSON(theirs, "r2"), 0o600); err != nil {
			t.Error(err)
		}
		http.Error(w, `{"error":"invalid_grant"}`, http.StatusBadRequest)
	}))
	defer srv.Close()
	f := tokenSource(path, srv.URL)

	if got, err := f.Token(t.Context()); err != nil || got != theirs {
		t.Errorf("Token() = %q, %v, want the other program's token", got, err)
	}
}

func TestNewTokenSource_noSignIn(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("CODEX_HOME", dir)
	srv := newTokenServer(t, http.StatusOK, `{}`)
	for name, content := range map[string]string{
		"missing file": "",
		"api key mode": `{"auth_mode":"apikey","OPENAI_API_KEY":"sk-x","tokens":null}`,
	} {
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(dir, "auth.json")
			_ = os.Remove(path)
			if content != "" {
				if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			_, err := tokenSource("", srv.URL).Token(t.Context())
			if err == nil || !strings.Contains(err.Error(), path) || !strings.Contains(err.Error(), "codex login") {
				t.Errorf("err = %v, want it to name %s and how to sign in", err, path)
			}
		})
	}
}

// A sign-in saved where Codex CLI keeps none (oauth.Login's) is one Codex
// CLI reads, and replaces an API key sign-in; Load reads it back.
func TestAuthFile_Save(t *testing.T) {
	access := jwt(t, "acct", time.Now().Add(time.Hour))
	for name, content := range map[string]string{
		"new file":     "",
		"api key mode": `{"auth_mode":"apikey","OPENAI_API_KEY":"sk-x","tokens":null}`,
	} {
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "codex", "auth.json")
			if content != "" {
				if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			f := NewAuthFile(path)
			if err := f.Save(t.Context(), oauth.Tokens{Access: access, Refresh: "r", ID: "id"}); err != nil {
				t.Fatal(err)
			}
			doc := readAuth(t, path)
			saved, _ := doc["tokens"].(map[string]any)
			if saved["access_token"] != access || saved["refresh_token"] != "r" || saved["id_token"] != "id" ||
				saved["account_id"] != "acct" || doc["auth_mode"] != "chatgpt" {
				t.Errorf("auth.json = %v", doc)
			}
			if _, ok := doc["OPENAI_API_KEY"]; !ok {
				t.Errorf("auth.json = %v, want OPENAI_API_KEY kept or null", doc)
			}
			got, err := f.Load(t.Context())
			if err != nil || got.Access != access || got.Refresh != "r" || got.ID != "id" ||
				got.Expiry.Unix() != expiry(access).Unix() {
				t.Errorf("Load() = %+v, %v", got, err)
			}
		})
	}
}
