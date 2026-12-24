package oauth

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"html"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// LoginOptions are how Login reaches the user.
type LoginOptions struct {
	// OpenURL shows the user the URL to sign in at (required): it opens a
	// browser, prints the URL, or both.
	OpenURL func(url string) error
	// ReadCode, when set, returns what the user pastes after signing in
	// where the redirect cannot reach Login (a browser on another machine,
	// or a RedirectURL that is not loopback): the code, "code#state", or
	// the URL the browser was sent to. Its context is canceled once the
	// redirect arrives, and it should return then.
	ReadCode func(ctx context.Context) (string, error)
}

// authResult is the outcome of the user's sign-in at the authorization
// server.
type authResult struct {
	code string
	err  error
}

// Login signs a user in with c, an authorization code with PKCE, and
// returns the sign-in's tokens for a Store to keep.
//
// When c.RedirectURL is a loopback http URL, Login serves it for the
// redirect; when it cannot (the port is taken and the server matches it
// exactly), or the URL is not loopback, the code comes from
// opts.ReadCode, which is then required. With both, the first wins.
func Login(ctx context.Context, c Config, opts LoginOptions) (Tokens, error) {
	if opts.OpenURL == nil {
		return Tokens{}, errors.New("oauth: LoginOptions.OpenURL is not set")
	}
	verifier, err := randomString()
	if err != nil {
		return Tokens{}, err
	}
	state, err := randomString()
	if err != nil {
		return Tokens{}, err
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	// Sends never block: a callback served twice or a ReadCode that returns
	// after the redirect must not leak its goroutine.
	results := make(chan authResult, 1)
	redirect, stop, listenErr := serveRedirect(ctx, c, state, results)
	defer stop()
	if listenErr != nil && opts.ReadCode == nil {
		return Tokens{}, fmt.Errorf("oauth: %w, and LoginOptions.ReadCode is not set", listenErr)
	}
	c.RedirectURL = redirect
	if err := opts.OpenURL(c.AuthCodeURL(state, challenge(verifier))); err != nil {
		return Tokens{}, err
	}
	if opts.ReadCode != nil {
		go func() {
			input, err := opts.ReadCode(ctx)
			r := pastedResult(input, state)
			if err != nil {
				r = authResult{err: err}
			}
			trySend(results, r)
		}()
	}
	var r authResult
	select {
	case r = <-results:
	case <-ctx.Done():
		return Tokens{}, ctx.Err()
	}
	if r.err != nil {
		return Tokens{}, r.err
	}
	return c.Exchange(ctx, r.code, state, verifier)
}

func trySend(results chan<- authResult, r authResult) {
	select {
	case results <- r:
	default:
	}
}

// serveRedirect serves c.RedirectURL when it is a loopback http URL, and
// returns the redirect URL to sign in with, which may have moved to a free
// port, and the function that stops serving it. It reports why it serves
// none.
func serveRedirect(ctx context.Context, c Config, state string, results chan<- authResult) (redirect string, stop func(), err error) {
	stop = func() { /* for the error returns, which serve nothing */ }
	u, err := url.Parse(c.RedirectURL)
	if err != nil {
		return c.RedirectURL, stop, fmt.Errorf("the redirect url: %w", err)
	}
	if u.Scheme != "http" || !isLoopback(u.Hostname()) {
		return c.RedirectURL, stop, fmt.Errorf("the redirect url %s is not loopback http", c.RedirectURL)
	}
	host := u.Hostname()
	if host == "localhost" {
		host = "127.0.0.1"
	}
	var lc net.ListenConfig
	ln, err := lc.Listen(ctx, "tcp", net.JoinHostPort(host, portOrDefault(u.Port())))
	if err != nil && c.AcceptsAnyLoopbackPort {
		ln, err = lc.Listen(ctx, "tcp", net.JoinHostPort(host, "0"))
	}
	if err != nil {
		return c.RedirectURL, stop, fmt.Errorf("serve the redirect url: %w", err)
	}
	u.Host = net.JoinHostPort(u.Hostname(), strconv.Itoa(ln.Addr().(*net.TCPAddr).Port))
	path := u.Path
	if path == "" {
		path = "/"
	}
	srv := &http.Server{
		Handler:           redirectHandler(path, state, results),
		ReadHeaderTimeout: 10 * time.Second,
	}
	go func() { _ = srv.Serve(ln) }()
	return u.String(), func() { _ = srv.Close() }, nil
}

func portOrDefault(port string) string {
	if port == "" {
		return "80"
	}
	return port
}

func isLoopback(host string) bool {
	if host == "localhost" {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// redirectHandler takes the redirect of a sign-in whose state is state. A
// request with another state is refused without ending the sign-in: any
// local program can send one.
func redirectHandler(path, state string, results chan<- authResult) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != path {
			http.NotFound(w, r)
			return
		}
		q := r.URL.Query()
		if q.Get("state") != state {
			http.Error(w, "The sign-in does not match: start it again.", http.StatusBadRequest)
			return
		}
		var result authResult
		switch {
		case q.Get("error") != "":
			result.err = fmt.Errorf("oauth: the sign-in failed: %s %s", q.Get("error"), q.Get("error_description"))
		case q.Get("code") == "":
			result.err = errors.New("oauth: the redirect holds no code")
		default:
			result.code = q.Get("code")
		}
		trySend(results, result)
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		if result.err != nil {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = fmt.Fprintf(w, "<p>%s</p>", html.EscapeString(result.err.Error()))
			return
		}
		_, _ = fmt.Fprint(w, "<p>Signed in. You can close this tab.</p>")
	})
}

// pastedResult reads the code of what the user pasted: a URL with the code
// and state, "code#state", a query string, or the bare code.
func pastedResult(input, state string) authResult {
	input = strings.TrimSpace(input)
	var code, gotState string
	if u, err := url.Parse(input); err == nil && u.Scheme != "" {
		code, gotState = u.Query().Get("code"), u.Query().Get("state")
	} else if c, s, ok := strings.Cut(input, "#"); ok {
		code, gotState = c, s
	} else if q, err := url.ParseQuery(input); err == nil && q.Has("code") {
		code, gotState = q.Get("code"), q.Get("state")
	} else {
		code = input
	}
	switch {
	case gotState != "" && gotState != state:
		return authResult{err: errors.New("oauth: the pasted code is from another sign-in")}
	case code == "":
		return authResult{err: errors.New("oauth: no code was pasted")}
	}
	return authResult{code: code}
}

// randomString returns 256 random bits, base64url encoded: a PKCE verifier
// (43 characters, RFC 7636) or a state.
func randomString() (string, error) {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(b), nil
}

func challenge(verifier string) string {
	sum := sha256.Sum256([]byte(verifier))
	return base64.RawURLEncoding.EncodeToString(sum[:])
}
