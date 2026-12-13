package oauth_test

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/xlanstar/harness/ai/oauth"
)

func TestFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "dir", "signin.json")
	f := oauth.NewFile(path)
	if _, err := f.Load(t.Context()); !errors.Is(err, oauth.ErrSignInRequired) {
		t.Fatalf("Load() of a missing file: %v, want ErrSignInRequired", err)
	}

	expiry := time.Date(2030, 1, 2, 3, 4, 5, 0, time.UTC)
	full := oauth.Tokens{Access: "a", Refresh: "r", ID: "i", Expiry: expiry, Scopes: []string{"x", "y"}}
	if err := f.Save(t.Context(), full); err != nil {
		t.Fatal(err)
	}
	if got, err := f.Load(t.Context()); err != nil || got.Access != "a" || got.Refresh != "r" || got.ID != "i" ||
		!got.Expiry.Equal(expiry) || len(got.Scopes) != 2 {
		t.Fatalf("Load() = %+v, %v, want what was saved", got, err)
	}
	if info, err := os.Stat(path); err != nil || runtime.GOOS != "windows" && info.Mode().Perm() != 0o600 {
		t.Errorf("mode = %v, %v, want 0600", info.Mode(), err)
	}

	// Fields of the file's own are kept; those of the old sign-in are not.
	b, _ := os.ReadFile(path)
	var doc map[string]any
	_ = json.Unmarshal(b, &doc)
	doc["note"] = "mine"
	b, _ = json.Marshal(doc)
	if err := os.WriteFile(path, b, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := f.Save(t.Context(), oauth.Tokens{Access: "a2"}); err != nil {
		t.Fatal(err)
	}
	b, _ = os.ReadFile(path)
	doc = nil
	_ = json.Unmarshal(b, &doc)
	if doc["note"] != "mine" || doc["access_token"] != "a2" || len(doc) != 2 {
		t.Errorf("file = %v, want the note and the new access token only", doc)
	}
}
