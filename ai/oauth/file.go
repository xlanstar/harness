package oauth

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"strings"
	"time"

	"github.com/xlanstar/harness/ai/internal/credfile"
)

// File is a Store of a sign-in in a JSON file of its own, for providers
// whose CLI keeps none to share:
//
//	{"access_token": …, "refresh_token": …, "id_token": …, "expires_at": RFC 3339, "scope": …}
//
// Other fields in the file are kept.
type File struct{ path string }

// NewFile returns the sign-in kept at path. Nothing is read until a token
// is needed.
func NewFile(path string) *File { return &File{path: path} }

type fileTokens struct {
	Access    string    `json:"access_token"`
	Refresh   string    `json:"refresh_token,omitempty"`
	ID        string    `json:"id_token,omitempty"`
	ExpiresAt time.Time `json:"expires_at,omitzero"`
	Scope     string    `json:"scope,omitempty"`
}

// Load implements Store.
func (f *File) Load(context.Context) (Tokens, error) {
	doc, err := credfile.Read(f.path)
	if err != nil {
		return Tokens{}, err
	}
	b, _ := json.Marshal(doc)
	var t fileTokens
	if err := json.Unmarshal(b, &t); err != nil {
		return Tokens{}, fmt.Errorf("%s: %w", f.path, err)
	}
	if t.Access == "" && t.Refresh == "" {
		return Tokens{}, fmt.Errorf("no sign-in at %s: %w", f.path, ErrSignInRequired)
	}
	return Tokens{Access: t.Access, Refresh: t.Refresh, ID: t.ID, Expiry: t.ExpiresAt, Scopes: strings.Fields(t.Scope)}, nil
}

// Save implements Store.
func (f *File) Save(_ context.Context, t Tokens) error {
	doc, err := credfile.Read(f.path)
	if err != nil {
		return err
	}
	if doc == nil {
		doc = map[string]json.RawMessage{}
	}
	//nolint:gosec // G117: the file is where the sign-in is kept
	b, err := json.Marshal(fileTokens{
		Access: t.Access, Refresh: t.Refresh, ID: t.ID, ExpiresAt: t.Expiry, Scope: strings.Join(t.Scopes, " "),
	})
	if err != nil {
		return err
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(b, &fields); err != nil {
		return err
	}
	for _, k := range []string{"refresh_token", "id_token", "expires_at", "scope"} {
		delete(doc, k) // fields t leaves empty must not keep the old sign-in's
	}
	maps.Copy(doc, fields)
	return credfile.Write(f.path, doc)
}
