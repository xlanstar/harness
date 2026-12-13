package openaicodex

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/xlanstar/harness/ai/internal/httpclient"
	"github.com/xlanstar/harness/ai/internal/transient"
)

// ClientID and TokenURL are the OAuth client of a ChatGPT sign-in (Codex
// CLI's, which pi shares) and where it refreshes tokens, for programs that
// keep their own sign-ins.
const (
	ClientID = "app_EMoamEEZ73f0CkXaXp7hrann"
	TokenURL = "https://auth.openai.com/oauth/token" //nolint:gosec // G101: an endpoint, not a credential
)

// refreshMargin is how long before it expires a token is refreshed: a
// token that expires while a request waits to be sent fails it.
const refreshMargin = 5 * time.Minute

// maxTokenResponse bounds what is read of the token endpoint's reply.
const maxTokenResponse = 1 << 20

// AuthFile is a TokenSource for the ChatGPT sign-in Codex CLI keeps in
// auth.json (`codex login`). Codex CLI stores it there unless configured
// to use the system keyring.
//
// The file is read when the token in memory nears expiry. When the file's
// token does too, AuthFile refreshes it and writes the new tokens back:
// a refresh token works once, so Codex CLI and the other programs sharing
// the file must sign in with the new one. Refreshes are serialized, so
// concurrent requests wait for a single one; a refresh that fails because
// another program refreshed first takes that program's tokens.
type AuthFile struct {
	path       string
	tokenURL   string
	httpClient *http.Client

	mu     sync.Mutex
	access string
	expiry time.Time
}

// NewAuthFile returns the sign-in kept at path; an empty path is Codex
// CLI's: auth.json in CODEX_HOME, by default ~/.codex. Nothing is read
// until a token is needed.
func NewAuthFile(path string) *AuthFile {
	return &AuthFile{path: path, tokenURL: TokenURL, httpClient: httpclient.New(httpclient.ResponseHeaderTimeout)}
}

// Token implements TokenSource.
func (f *AuthFile) Token(ctx context.Context) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.access != "" && !expiresSoon(f.expiry) {
		return f.access, nil
	}
	path, err := f.filePath()
	if err != nil {
		return "", err
	}
	s, err := readAuthFile(path)
	if err != nil {
		return "", err
	}
	if s.access != "" && !expiresSoon(expiry(s.access)) {
		f.keep(s.access)
		return s.access, nil
	}
	refreshed, err := f.refresh(ctx, s.refresh)
	if err != nil {
		if s, readErr := readAuthFile(path); readErr == nil && s.access != "" && !expiresSoon(expiry(s.access)) {
			f.keep(s.access)
			return s.access, nil
		}
		return "", err
	}
	// Kept even if the file cannot be written: the refresh token read is
	// spent, and this program can go on with the new one.
	f.keep(refreshed.Access)
	if err := s.update(refreshed).write(path); err != nil {
		return "", fmt.Errorf("refreshed the chatgpt sign-in but could not save it: %w", err)
	}
	return refreshed.Access, nil
}

func (f *AuthFile) keep(access string) { f.access, f.expiry = access, expiry(access) }

func (f *AuthFile) filePath() (string, error) {
	if f.path != "" {
		return f.path, nil
	}
	if home := os.Getenv("CODEX_HOME"); home != "" {
		return filepath.Join(home, "auth.json"), nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("find codex's auth.json: %w", err)
	}
	return filepath.Join(home, ".codex", "auth.json"), nil
}

// expiresSoon reports whether a token expiring at t needs a refresh; the
// zero time is a token that does not say, used until the server rejects
// it.
func expiresSoon(t time.Time) bool {
	return !t.IsZero() && time.Until(t) < refreshMargin
}

// authState is an auth.json, kept whole so that a write keeps the fields
// harness does not use.
type authState struct {
	doc             map[string]json.RawMessage
	tokens          map[string]json.RawMessage
	access, refresh string
}

func readAuthFile(path string) (authState, error) {
	b, err := os.ReadFile(path) //nolint:gosec // G304: the path the program or CODEX_HOME chose
	if errors.Is(err, fs.ErrNotExist) {
		return authState{}, fmt.Errorf("no chatgpt sign-in at %s, sign in with `codex login`: %w", path, err)
	}
	if err != nil {
		return authState{}, err
	}
	s := authState{tokens: map[string]json.RawMessage{}}
	if err := json.Unmarshal(b, &s.doc); err != nil {
		return authState{}, fmt.Errorf("%s: %w", path, err)
	}
	if raw, ok := s.doc["tokens"]; ok && string(raw) != "null" {
		if err := json.Unmarshal(raw, &s.tokens); err != nil {
			return authState{}, fmt.Errorf("%s: tokens: %w", path, err)
		}
	}
	_ = json.Unmarshal(s.tokens["access_token"], &s.access)
	_ = json.Unmarshal(s.tokens["refresh_token"], &s.refresh)
	if s.access == "" && s.refresh == "" {
		return authState{}, fmt.Errorf("%s holds no chatgpt sign-in, sign in with `codex login`", path)
	}
	return s, nil
}

// update returns s with the tokens of a refresh.
func (s authState) update(t refreshedTokens) authState {
	set := func(key, value string) {
		if value != "" {
			s.tokens[key], _ = json.Marshal(value)
		}
	}
	set("access_token", t.Access)
	set("refresh_token", t.Refresh)
	set("id_token", t.ID)
	s.doc["tokens"], _ = json.Marshal(s.tokens)
	s.doc["last_refresh"], _ = json.Marshal(time.Now().UTC().Format(time.RFC3339Nano))
	return s
}

// write replaces the file at path with s, never leaving it half written:
// it holds the only valid refresh token.
func (s authState) write(path string) error {
	b, err := json.MarshalIndent(s.doc, "", "  ")
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), ".auth-*.json")
	if err != nil {
		return err
	}
	defer func() { _ = os.Remove(tmp.Name()) }()
	_, err = tmp.Write(b)
	if err == nil {
		err = tmp.Sync()
	}
	if closeErr := tmp.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path)
}

// refreshedTokens are the tokens of a refresh; the token endpoint may
// leave out the refresh and ID tokens.
type refreshedTokens struct {
	Access  string `json:"access_token"`
	Refresh string `json:"refresh_token"`
	ID      string `json:"id_token"`
}

// refresh exchanges a refresh token for new tokens. Failures the same
// request may not meet again (network, 5xx, 429) are marked
// ai.ErrTransient.
func (f *AuthFile) refresh(ctx context.Context, refreshToken string) (refreshedTokens, error) {
	if refreshToken == "" {
		return refreshedTokens{}, errors.New("the chatgpt sign-in expired and has no refresh token, sign in with `codex login`")
	}
	form := url.Values{"grant_type": {"refresh_token"}, "refresh_token": {refreshToken}, "client_id": {ClientID}}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, f.tokenURL, strings.NewReader(form.Encode()))
	if err != nil {
		return refreshedTokens{}, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := f.httpClient.Do(req)
	if err != nil {
		wrapped := fmt.Errorf("refresh the chatgpt sign-in: %w", err)
		return refreshedTokens{}, transient.Wrap(wrapped, 0, err.Error())
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxTokenResponse))
	if err != nil {
		wrapped := fmt.Errorf("refresh the chatgpt sign-in: %w", err)
		return refreshedTokens{}, transient.Wrap(wrapped, 0, err.Error())
	}
	if resp.StatusCode != http.StatusOK {
		msg := strings.TrimSpace(string(body))
		err := fmt.Errorf("refresh the chatgpt sign-in: %s: %s", resp.Status, msg)
		if resp.StatusCode == http.StatusBadRequest || resp.StatusCode == http.StatusUnauthorized {
			err = fmt.Errorf("%w; sign in again with `codex login`", err)
		}
		return refreshedTokens{}, transient.Wrap(err, resp.StatusCode, msg)
	}
	var t refreshedTokens
	if err := json.Unmarshal(body, &t); err != nil || t.Access == "" {
		return refreshedTokens{}, errors.New("refresh the chatgpt sign-in: the reply holds no access token")
	}
	return t, nil
}
