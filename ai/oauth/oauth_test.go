package oauth_test

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/xlanstar/harness/ai"
	"github.com/xlanstar/harness/ai/oauth"
)

// tokenServer is a token endpoint that answers with status and reply and
// records the last request's parameters, from a form or a JSON object.
type tokenServer struct {
	*httptest.Server
	mu          sync.Mutex
	params      map[string]string
	contentType string
}

func newTokenServer(t *testing.T, status int, reply string) *tokenServer {
	t.Helper()
	s := &tokenServer{}
	s.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		params := map[string]string{}
		if r.Header.Get("Content-Type") == "application/json" {
			b, _ := io.ReadAll(r.Body)
			_ = json.Unmarshal(b, &params)
		} else {
			_ = r.ParseForm()
			for k := range r.PostForm {
				params[k] = r.PostForm.Get(k)
			}
		}
		s.mu.Lock()
		s.params, s.contentType = params, r.Header.Get("Content-Type")
		s.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = io.WriteString(w, reply)
	}))
	t.Cleanup(s.Close)
	return s
}

func (s *tokenServer) last() (map[string]string, string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.params, s.contentType
}

func TestConfig_AuthCodeURL(t *testing.T) {
	c := oauth.Config{
		ClientID: "cid", AuthURL: "https://auth.example/authorize", RedirectURL: "http://localhost:1/cb",
		Scopes: []string{"a", "b"}, AuthParams: map[string]string{"code": "true"},
	}
	u, err := url.Parse(c.AuthCodeURL("st", "ch"))
	if err != nil {
		t.Fatal(err)
	}
	expected := url.Values{
		"response_type": {"code"}, "client_id": {"cid"}, "redirect_uri": {"http://localhost:1/cb"}, "state": {"st"},
		"code_challenge": {"ch"}, "code_challenge_method": {"S256"}, "scope": {"a b"}, "code": {"true"},
	}
	if got := u.Query(); u.Host != "auth.example" || got.Encode() != expected.Encode() {
		t.Errorf("AuthCodeURL = %s, want the query %v", u, expected)
	}
}

func TestConfig_Exchange(t *testing.T) {
	for _, tc := range []struct {
		name                string
		isJSON, hasState    bool
		expectedContentType string
	}{
		{name: "form", expectedContentType: "application/x-www-form-urlencoded"},
		{name: "json with state", isJSON: true, hasState: true, expectedContentType: "application/json"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := newTokenServer(t, http.StatusOK, `{"access_token":"a","refresh_token":"r","id_token":"i","expires_in":3600,"scope":"x y"}`)
			c := oauth.Config{
				ClientID: "cid", TokenURL: srv.URL, RedirectURL: "http://localhost:1/cb",
				SendsJSON: tc.isJSON, SendsStateWithCode: tc.hasState,
			}
			before := time.Now()
			got, err := c.Exchange(t.Context(), "code", "st", "ver")
			if err != nil {
				t.Fatal(err)
			}
			if got.Access != "a" || got.Refresh != "r" || got.ID != "i" || strings.Join(got.Scopes, " ") != "x y" ||
				got.Expiry.Before(before.Add(time.Hour)) || got.Expiry.After(time.Now().Add(time.Hour)) {
				t.Errorf("Exchange() = %+v", got)
			}
			params, contentType := srv.last()
			expected := map[string]string{
				"grant_type": "authorization_code", "client_id": "cid", "code": "code",
				"redirect_uri": "http://localhost:1/cb", "code_verifier": "ver",
			}
			if tc.hasState {
				expected["state"] = "st"
			}
			if contentType != tc.expectedContentType || !equalMaps(params, expected) {
				t.Errorf("request = %s %v, want %s %v", contentType, params, tc.expectedContentType, expected)
			}
		})
	}
}

func TestConfig_Refresh(t *testing.T) {
	for _, tc := range []struct {
		name                          string
		refreshToken                  string
		status                        int
		reply                         string
		expected                      oauth.Tokens
		isSignInRequired, isTransient bool
	}{
		{
			name: "refresh token kept", refreshToken: "r1", status: http.StatusOK, reply: `{"access_token":"a2"}`,
			expected: oauth.Tokens{Access: "a2", Refresh: "r1"},
		},
		{
			name: "refresh token rotated", refreshToken: "r1", status: http.StatusOK,
			reply: `{"access_token":"a2","refresh_token":"r2"}`, expected: oauth.Tokens{Access: "a2", Refresh: "r2"},
		},
		{
			name: "rejected", refreshToken: "r1", status: http.StatusBadRequest, reply: `{"error":"invalid_grant"}`,
			isSignInRequired: true,
		},
		{name: "outage", refreshToken: "r1", status: http.StatusServiceUnavailable, reply: `down`, isTransient: true},
		{name: "no access token", refreshToken: "r1", status: http.StatusOK, reply: `{"refresh_token":"r2"}`},
		{name: "no refresh token", isSignInRequired: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := newTokenServer(t, tc.status, tc.reply)
			got, err := oauth.Config{ClientID: "cid", TokenURL: srv.URL}.Refresh(t.Context(), tc.refreshToken)
			isError := tc.isSignInRequired || tc.isTransient || tc.expected.Access == ""
			if (err != nil) != isError || errors.Is(err, oauth.ErrSignInRequired) != tc.isSignInRequired ||
				errors.Is(err, ai.ErrTransient) != tc.isTransient {
				t.Fatalf("Refresh() error = %v, want sign-in required %v, transient %v", err, tc.isSignInRequired, tc.isTransient)
			}
			if got.Access != tc.expected.Access || got.Refresh != tc.expected.Refresh {
				t.Errorf("Refresh() = %+v, want %+v", got, tc.expected)
			}
			if params, _ := srv.last(); tc.refreshToken != "" &&
				(params["grant_type"] != "refresh_token" || params["refresh_token"] != tc.refreshToken || params["client_id"] != "cid") {
				t.Errorf("request = %v", params)
			}
		})
	}
}

func TestStaticToken(t *testing.T) {
	if got, err := oauth.StaticToken("t").Token(t.Context()); got != "t" || err != nil {
		t.Errorf("Token() = %q, %v", got, err)
	}
	if _, err := oauth.StaticToken("").Token(t.Context()); err == nil {
		t.Error("an empty token returned no error")
	}
}

func equalMaps(a, b map[string]string) bool {
	if len(a) != len(b) {
		return false
	}
	for k, v := range a {
		if bv, ok := b[k]; !ok || bv != v {
			return false
		}
	}
	return true
}
