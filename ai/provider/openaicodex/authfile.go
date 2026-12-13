package openaicodex

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/xlanstar/harness/ai/internal/credfile"
	"github.com/xlanstar/harness/ai/oauth"
)

// signInHint tells the user how to sign in again.
const signInHint = "sign in with `codex login`"

// OAuthConfig returns the OAuth client of a ChatGPT sign-in: Codex CLI's,
// which pi shares. Its redirect is the port Codex CLI's sign-in uses,
// which the server matches exactly, so Login fails while `codex login`
// runs unless LoginOptions.ReadCode reads the code instead.
func OAuthConfig() oauth.Config {
	//nolint:gosec // G101: a public client ID and endpoints, not credentials
	return oauth.Config{
		ClientID:    "app_EMoamEEZ73f0CkXaXp7hrann",
		AuthURL:     "https://auth.openai.com/oauth/authorize",
		TokenURL:    "https://auth.openai.com/oauth/token",
		RedirectURL: "http://localhost:1455/auth/callback",
		Scopes:      []string{"openid", "profile", "email", "offline_access"},
		AuthParams: map[string]string{
			"id_token_add_organizations": "true",
			"codex_cli_simplified_flow":  "true",
			"originator":                 originator,
		},
	}
}

// NewTokenSource returns the TokenSource of the sign-in kept at path in
// Codex CLI's format (AuthFile), refreshed as it nears expiry; an empty
// path is Codex CLI's own. Nothing is read until a token is needed.
func NewTokenSource(path string) *oauth.Source {
	return newTokenSource(path, OAuthConfig())
}

func newTokenSource(path string, c oauth.Config) *oauth.Source {
	return oauth.NewSource(NewAuthFile(path), c, signInHint)
}

// AuthFile is an oauth.Store of the ChatGPT sign-in Codex CLI keeps in
// auth.json (`codex login`), unless it is configured to use the system
// keyring. Codex CLI and the other programs sharing the file see the
// tokens it saves, and it keeps the fields harness does not use.
type AuthFile struct{ path string }

// NewAuthFile returns the sign-in kept at path; an empty path is Codex
// CLI's: auth.json in CODEX_HOME, by default ~/.codex.
func NewAuthFile(path string) *AuthFile { return &AuthFile{path: path} }

// Load implements oauth.Store.
func (f *AuthFile) Load(context.Context) (oauth.Tokens, error) {
	path, err := f.filePath()
	if err != nil {
		return oauth.Tokens{}, err
	}
	doc, err := credfile.Read(path)
	if err != nil {
		return oauth.Tokens{}, err
	}
	tokens, err := tokensOf(doc, path)
	if err != nil {
		return oauth.Tokens{}, err
	}
	var t oauth.Tokens
	_ = json.Unmarshal(tokens["access_token"], &t.Access)
	_ = json.Unmarshal(tokens["refresh_token"], &t.Refresh)
	_ = json.Unmarshal(tokens["id_token"], &t.ID)
	if t.Access == "" && t.Refresh == "" {
		return oauth.Tokens{}, fmt.Errorf("no chatgpt sign-in at %s: %w", path, oauth.ErrSignInRequired)
	}
	t.Expiry = expiry(t.Access)
	return t, nil
}

// Save implements oauth.Store.
func (f *AuthFile) Save(_ context.Context, t oauth.Tokens) error {
	path, err := f.filePath()
	if err != nil {
		return err
	}
	doc, err := credfile.Read(path)
	if err != nil {
		return err
	}
	if doc == nil {
		doc = map[string]json.RawMessage{"OPENAI_API_KEY": json.RawMessage("null")}
	}
	tokens, err := tokensOf(doc, path)
	if err != nil {
		return err
	}
	set := func(key, value string) {
		if value != "" {
			credfile.Set(tokens, key, value)
		}
	}
	set("access_token", t.Access)
	set("refresh_token", t.Refresh)
	set("id_token", t.ID)
	if c, err := parseClaims(t.Access); err == nil {
		set("account_id", c.Auth.AccountID)
	}
	credfile.Set(doc, "tokens", tokens)
	credfile.Set(doc, "auth_mode", "chatgpt")
	credfile.Set(doc, "last_refresh", time.Now().UTC().Format(time.RFC3339Nano))
	return credfile.Write(path, doc)
}

// tokensOf returns the "tokens" object of an auth.json, empty when it has
// none (a missing file, or an API key sign-in).
func tokensOf(doc map[string]json.RawMessage, path string) (map[string]json.RawMessage, error) {
	tokens := map[string]json.RawMessage{}
	if raw, ok := doc["tokens"]; ok && string(raw) != "null" {
		if err := json.Unmarshal(raw, &tokens); err != nil {
			return nil, fmt.Errorf("%s: tokens: %w", path, err)
		}
	}
	return tokens, nil
}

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
