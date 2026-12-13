package anthropic

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/xlanstar/harness/ai/api/anthropicmessages"
	"github.com/xlanstar/harness/ai/internal/credfile"
	"github.com/xlanstar/harness/ai/oauth"
)

// signInHint tells the user how to sign in again.
const signInHint = "sign in with Claude Code (/login), or with oauth.Login and anthropic.OAuthConfig"

// CopyCodeRedirectURL is a redirect for signing in without a browser on
// this machine: the page shows a code to paste (oauth.LoginOptions.ReadCode)
// instead of sending it to Login.
const CopyCodeRedirectURL = "https://platform.claude.com/oauth/code/callback"

// OAuthConfig returns the OAuth client of a Claude subscription's sign-in
// (Pro, Max…): Claude Code's, which pi shares.
func OAuthConfig() oauth.Config {
	//nolint:gosec // G101: a public client ID and endpoints, not credentials
	return oauth.Config{
		ClientID:    "9d1c250a-e61b-44d9-88ed-5944d1962f5e",
		AuthURL:     "https://claude.ai/oauth/authorize",
		TokenURL:    "https://platform.claude.com/v1/oauth/token",
		RedirectURL: "http://localhost:53692/callback",
		Scopes: []string{
			"org:create_api_key", "user:profile", "user:inference", "user:sessions:claude_code",
			"user:mcp_servers", "user:file_upload",
		},
		AuthParams:             map[string]string{"code": "true"},
		SendsJSON:              true,
		SendsStateWithCode:     true,
		AcceptsAnyLoopbackPort: true,
	}
}

// NewTokenSource returns the TokenSource of the sign-in kept at path in
// Claude Code's format (CredentialsFile), refreshed as it nears expiry; an
// empty path is Claude Code's own. Nothing is read until a token is needed.
func NewTokenSource(path string) *oauth.Source {
	return newTokenSource(path, OAuthConfig())
}

func newTokenSource(path string, c oauth.Config) *oauth.Source {
	return oauth.NewSource(NewCredentialsFile(path), c, signInHint)
}

// NewSubscription returns model id served to the Claude subscription tokens
// signs in to, sent as Claude Code sends it (UseSubscription). A nil tokens
// is Claude Code's sign-in (NewTokenSource("")). The base URL is BaseURL;
// nothing is read from the environment. The catalog and the HTTPClient are
// as New's.
func NewSubscription(tokens oauth.TokenSource, id string) *anthropicmessages.Model {
	if tokens == nil {
		tokens = NewTokenSource("")
	}
	m := newModel(BaseURL, id)
	m.Tokens = tokens
	UseSubscription(m)
	return m
}

// CredentialsFile is an oauth.Store of the Claude subscription sign-in
// Claude Code keeps in .credentials.json. On macOS Claude Code keeps it in
// the Keychain instead, so the file holds only sign-ins others save there
// (oauth.Login). Claude Code and the other programs sharing the file see
// the tokens it saves, and it keeps the fields harness does not use.
type CredentialsFile struct{ path string }

// NewCredentialsFile returns the sign-in kept at path; an empty path is
// Claude Code's: .credentials.json in CLAUDE_CONFIG_DIR, by default
// ~/.claude.
func NewCredentialsFile(path string) *CredentialsFile { return &CredentialsFile{path: path} }

// claudeAIOAuth is the sign-in in Claude Code's file.
type claudeAIOAuth struct {
	AccessToken  string   `json:"accessToken"`
	RefreshToken string   `json:"refreshToken"`
	ExpiresAt    int64    `json:"expiresAt"` // Unix milliseconds
	Scopes       []string `json:"scopes"`
}

// credentialsKey is where the file keeps the sign-in.
const credentialsKey = "claudeAiOauth"

// Load implements oauth.Store.
func (f *CredentialsFile) Load(context.Context) (oauth.Tokens, error) {
	path, err := f.filePath()
	if err != nil {
		return oauth.Tokens{}, err
	}
	doc, err := credfile.Read(path)
	if err != nil {
		return oauth.Tokens{}, err
	}
	var c claudeAIOAuth
	if raw, ok := doc[credentialsKey]; ok {
		if err := json.Unmarshal(raw, &c); err != nil {
			return oauth.Tokens{}, fmt.Errorf("%s: %s: %w", path, credentialsKey, err)
		}
	}
	if c.AccessToken == "" && c.RefreshToken == "" {
		return oauth.Tokens{}, fmt.Errorf("no claude sign-in at %s: %w", path, oauth.ErrSignInRequired)
	}
	t := oauth.Tokens{Access: c.AccessToken, Refresh: c.RefreshToken, Scopes: c.Scopes}
	if c.ExpiresAt > 0 {
		t.Expiry = time.UnixMilli(c.ExpiresAt)
	}
	return t, nil
}

// Save implements oauth.Store.
func (f *CredentialsFile) Save(_ context.Context, t oauth.Tokens) error {
	path, err := f.filePath()
	if err != nil {
		return err
	}
	doc, err := credfile.Read(path)
	if err != nil {
		return err
	}
	if doc == nil {
		doc = map[string]json.RawMessage{}
	}
	saved := map[string]json.RawMessage{}
	if raw, ok := doc[credentialsKey]; ok && string(raw) != "null" {
		if err := json.Unmarshal(raw, &saved); err != nil {
			return fmt.Errorf("%s: %s: %w", path, credentialsKey, err)
		}
	}
	credfile.Set(saved, "accessToken", t.Access)
	credfile.Set(saved, "refreshToken", t.Refresh)
	delete(saved, "expiresAt")
	if !t.Expiry.IsZero() {
		credfile.Set(saved, "expiresAt", t.Expiry.UnixMilli())
	}
	if len(t.Scopes) > 0 {
		credfile.Set(saved, "scopes", t.Scopes)
	}
	credfile.Set(doc, credentialsKey, saved)
	return credfile.Write(path, doc)
}

func (f *CredentialsFile) filePath() (string, error) {
	if f.path != "" {
		return f.path, nil
	}
	if dir := os.Getenv("CLAUDE_CONFIG_DIR"); dir != "" {
		return filepath.Join(dir, ".credentials.json"), nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("find claude code's .credentials.json: %w", err)
	}
	return filepath.Join(home, ".claude", ".credentials.json"), nil
}
