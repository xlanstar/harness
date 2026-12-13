package oauth_test

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"net"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"github.com/xlanstar/harness/ai/oauth"
)

const tokenReply = `{"access_token":"a","refresh_token":"r","expires_in":3600}`

// browser returns an OpenURL that records the authorization URL and, unless
// redirect is nil, follows the redirect with the query redirect returns.
func browser(t *testing.T, authURL *url.Values, redirect func(q url.Values) url.Values) func(string) error {
	t.Helper()
	return func(raw string) error {
		u, err := url.Parse(raw)
		if err != nil {
			return err
		}
		*authURL = u.Query()
		if redirect == nil {
			return nil
		}
		// A request with another state, as any local program can send, is
		// refused without ending the sign-in.
		forged := redirectURL(u.Query(), url.Values{"code": {"evil"}, "state": {"forged"}})
		if resp, err := http.Get(forged); err != nil || resp.StatusCode != http.StatusBadRequest { //nolint:noctx // a test's browser
			t.Errorf("forged redirect = %v, %v, want 400", resp, err)
		} else {
			_ = resp.Body.Close()
		}
		go func() {
			resp, err := http.Get(redirectURL(u.Query(), redirect(u.Query()))) //nolint:noctx // a test's browser
			if err == nil {
				_ = resp.Body.Close()
			}
		}()
		return nil
	}
}

func redirectURL(auth, q url.Values) string {
	return auth.Get("redirect_uri") + "?" + q.Encode()
}

func approve(q url.Values) url.Values { return url.Values{"code": {"c"}, "state": {q.Get("state")}} }

func checkExchange(t *testing.T, srv *tokenServer, auth url.Values, code string) {
	t.Helper()
	params, _ := srv.last()
	sum := sha256.Sum256([]byte(params["code_verifier"]))
	if params["code"] != code || params["redirect_uri"] != auth.Get("redirect_uri") ||
		base64.RawURLEncoding.EncodeToString(sum[:]) != auth.Get("code_challenge") {
		t.Errorf("exchange = %v, want code %q, the redirect and the verifier of %v", params, code, auth)
	}
}

func TestLogin(t *testing.T) {
	srv := newTokenServer(t, http.StatusOK, tokenReply)
	c := oauth.Config{ClientID: "cid", AuthURL: "https://auth.example/authorize", TokenURL: srv.URL, RedirectURL: "http://127.0.0.1:0/cb"}
	var auth url.Values
	got, err := oauth.Login(t.Context(), c, oauth.LoginOptions{OpenURL: browser(t, &auth, approve)})
	if err != nil || got.Access != "a" || got.Refresh != "r" {
		t.Fatalf("Login() = %+v, %v", got, err)
	}
	if auth.Get("code_challenge_method") != "S256" || len(auth.Get("state")) < 43 {
		t.Errorf("authorization url = %v", auth)
	}
	checkExchange(t, srv, auth, "c")
}

func TestLogin_redirectError(t *testing.T) {
	srv := newTokenServer(t, http.StatusOK, tokenReply)
	c := oauth.Config{AuthURL: "https://auth.example/authorize", TokenURL: srv.URL, RedirectURL: "http://localhost:0/cb"}
	var auth url.Values
	deny := func(q url.Values) url.Values {
		return url.Values{"error": {"access_denied"}, "state": {q.Get("state")}}
	}
	if _, err := oauth.Login(t.Context(), c, oauth.LoginOptions{OpenURL: browser(t, &auth, deny)}); err == nil ||
		!strings.Contains(err.Error(), "access_denied") {
		t.Errorf("err = %v, want the redirect's", err)
	}
}

func TestLogin_portTaken(t *testing.T) {
	var lc net.ListenConfig
	ln, err := lc.Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ln.Close() }()
	taken := "http://localhost:" + strings.TrimPrefix(ln.Addr().String(), "127.0.0.1:") + "/cb"
	srv := newTokenServer(t, http.StatusOK, tokenReply)

	t.Run("any port accepted", func(t *testing.T) {
		c := oauth.Config{AuthURL: "https://auth.example/a", TokenURL: srv.URL, RedirectURL: taken, AcceptsAnyLoopbackPort: true}
		var auth url.Values
		if _, err := oauth.Login(t.Context(), c, oauth.LoginOptions{OpenURL: browser(t, &auth, approve)}); err != nil {
			t.Fatal(err)
		}
		if r := auth.Get("redirect_uri"); r == taken || !strings.HasPrefix(r, "http://localhost:") {
			t.Errorf("redirect = %s, want another localhost port", r)
		}
	})
	t.Run("exact port", func(t *testing.T) {
		c := oauth.Config{AuthURL: "https://auth.example/a", TokenURL: srv.URL, RedirectURL: taken}
		var auth url.Values
		if _, err := oauth.Login(t.Context(), c, oauth.LoginOptions{OpenURL: browser(t, &auth, nil)}); err == nil ||
			!strings.Contains(err.Error(), "ReadCode") {
			t.Errorf("err = %v, want it to need ReadCode", err)
		}
	})
}

func TestLogin_readCode(t *testing.T) {
	const redirect = "https://auth.example/code"
	for _, tc := range []struct {
		name          string
		paste         func(state string) string
		expectedError string
	}{
		{name: "code and state", paste: func(state string) string { return "pasted#" + state }},
		{name: "redirect url", paste: func(state string) string { return redirect + "?code=pasted&state=" + state }},
		{name: "bare code", paste: func(string) string { return " pasted\n" }},
		{name: "another sign-in", paste: func(string) string { return "pasted#other" }, expectedError: "another sign-in"},
		{name: "nothing", paste: func(string) string { return "" }, expectedError: "no code"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := newTokenServer(t, http.StatusOK, tokenReply)
			c := oauth.Config{AuthURL: "https://auth.example/a", TokenURL: srv.URL, RedirectURL: redirect}
			var auth url.Values
			opts := oauth.LoginOptions{
				OpenURL:  browser(t, &auth, nil),
				ReadCode: func(context.Context) (string, error) { return tc.paste(auth.Get("state")), nil },
			}
			_, err := oauth.Login(t.Context(), c, opts)
			if tc.expectedError != "" {
				if err == nil || !strings.Contains(err.Error(), tc.expectedError) {
					t.Errorf("err = %v, want %q", err, tc.expectedError)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			checkExchange(t, srv, auth, "pasted")
		})
	}
}

// The redirect ends the sign-in while the user could still paste a code:
// ReadCode's context is canceled.
func TestLogin_redirectBeforeReadCode(t *testing.T) {
	srv := newTokenServer(t, http.StatusOK, tokenReply)
	c := oauth.Config{AuthURL: "https://auth.example/a", TokenURL: srv.URL, RedirectURL: "http://127.0.0.1:0/cb"}
	var auth url.Values
	isCanceled := make(chan bool, 1)
	opts := oauth.LoginOptions{
		OpenURL: browser(t, &auth, approve),
		ReadCode: func(ctx context.Context) (string, error) {
			<-ctx.Done()
			isCanceled <- true
			return "", ctx.Err()
		},
	}
	if _, err := oauth.Login(t.Context(), c, opts); err != nil {
		t.Fatal(err)
	}
	if !<-isCanceled {
		t.Error("ReadCode was not canceled")
	}
}

func TestLogin_canceled(t *testing.T) {
	c := oauth.Config{AuthURL: "https://auth.example/a", TokenURL: "http://127.0.0.1:1", RedirectURL: "http://127.0.0.1:0/cb"}
	ctx, cancel := context.WithCancel(t.Context())
	var auth url.Values
	open := browser(t, &auth, nil)
	opts := oauth.LoginOptions{OpenURL: func(u string) error { cancel(); return open(u) }}
	if _, err := oauth.Login(ctx, c, opts); !errors.Is(err, context.Canceled) {
		t.Errorf("err = %v, want the cancellation", err)
	}
}

func TestLogin_noOpenURL(t *testing.T) {
	if _, err := oauth.Login(t.Context(), oauth.Config{}, oauth.LoginOptions{}); err == nil ||
		!strings.Contains(err.Error(), "OpenURL") {
		t.Errorf("err = %v", err)
	}
}
