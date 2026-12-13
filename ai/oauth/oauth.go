// Package oauth signs models in with OAuth access tokens instead of API
// keys, as subscriptions (Claude, ChatGPT) are used: requests count against
// the subscription's usage limits rather than API billing.
//
// A provider describes its OAuth client with a Config. Login signs a user
// in with it (an authorization code with PKCE), a Store keeps the sign-in,
// and a Source returns its access token to models before each request,
// refreshing it as it nears expiry. Models take any TokenSource;
// StaticToken is a token the program holds.
package oauth

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/xlanstar/harness/ai/internal/httpclient"
	"github.com/xlanstar/harness/ai/internal/transient"
)

// ErrSignInRequired marks errors only a new sign-in fixes: there is none,
// or the authorization server rejected it.
var ErrSignInRequired = errors.New("sign-in required")

// refreshMargin is how long before it expires a token is refreshed: a
// token that expires while a request waits to be sent fails it.
const refreshMargin = 5 * time.Minute

// maxTokenResponse bounds what is read of the token endpoint's reply.
const maxTokenResponse = 1 << 20

// Tokens are the tokens of a sign-in.
type Tokens struct {
	// Access signs requests in.
	Access string
	// Refresh renews Access; it may work only once.
	Refresh string
	// ID is the OpenID Connect ID token, issued when Scopes ask for one.
	ID string
	// Expiry is when Access expires. The zero time is a token that does
	// not say, used until the server rejects it.
	Expiry time.Time
	Scopes []string
}

// isFresh reports whether t.Access can be sent without a refresh.
func (t Tokens) isFresh() bool {
	return t.Access != "" && (t.Expiry.IsZero() || time.Until(t.Expiry) >= refreshMargin)
}

// TokenSource returns the access token a request is signed in with. Models
// call it before each request, possibly from several goroutines at once.
type TokenSource interface {
	Token(ctx context.Context) (string, error)
}

// StaticToken is a TokenSource of a fixed access token. It is not
// refreshed: requests fail once it expires.
type StaticToken string

// Token implements TokenSource.
func (t StaticToken) Token(context.Context) (string, error) {
	if t == "" {
		return "", errors.New("the access token is empty")
	}
	return string(t), nil
}

// Config is the OAuth client a provider signs users in with, and how its
// authorization server departs from RFC 6749.
type Config struct {
	ClientID string
	// AuthURL is the authorization endpoint the user signs in at.
	AuthURL string
	// TokenURL exchanges codes and refresh tokens for tokens.
	TokenURL string
	// RedirectURL is where the user is sent back with the code. Login
	// listens on it when it is a loopback http URL; on any other, the user
	// pastes the code (LoginOptions.ReadCode).
	RedirectURL string
	Scopes      []string
	// AuthParams are extra parameters of the authorization URL.
	AuthParams map[string]string
	// SendsJSON sends token requests as a JSON object rather than a form.
	SendsJSON bool
	// SendsStateWithCode sends the authorization's state with the code.
	SendsStateWithCode bool
	// AcceptsAnyLoopbackPort reports that the server takes a redirect to any
	// loopback port, so Login moves to a free one when RedirectURL's is
	// taken. Servers that match the port exactly fail the sign-in instead.
	AcceptsAnyLoopbackPort bool
	// HTTPClient sends token requests; nil is one that fails a response
	// that has not started within two minutes.
	HTTPClient *http.Client
}

// AuthCodeURL returns the URL the user signs in at, for an authorization
// code with PKCE (S256).
func (c Config) AuthCodeURL(state, challenge string) string {
	q := url.Values{
		"response_type":         {"code"},
		"client_id":             {c.ClientID},
		"redirect_uri":          {c.RedirectURL},
		"state":                 {state},
		"code_challenge":        {challenge},
		"code_challenge_method": {"S256"},
	}
	if len(c.Scopes) > 0 {
		q.Set("scope", strings.Join(c.Scopes, " "))
	}
	for _, k := range slices.Sorted(maps.Keys(c.AuthParams)) {
		q.Set(k, c.AuthParams[k])
	}
	sep := "?"
	if strings.Contains(c.AuthURL, "?") {
		sep = "&"
	}
	return c.AuthURL + sep + q.Encode()
}

// Exchange returns the tokens of an authorization code, with the verifier
// whose challenge the authorization URL carried.
func (c Config) Exchange(ctx context.Context, code, state, verifier string) (Tokens, error) {
	params := map[string]string{
		"grant_type":    "authorization_code",
		"client_id":     c.ClientID,
		"code":          code,
		"redirect_uri":  c.RedirectURL,
		"code_verifier": verifier,
	}
	if c.SendsStateWithCode {
		params["state"] = state
	}
	return c.requestTokens(ctx, "exchange the authorization code", params)
}

// Refresh returns new tokens for a refresh token. A refresh the server
// rejects (400, 401) is marked ErrSignInRequired; failures the same request
// may not meet again (network, 5xx, 429) are marked ai.ErrTransient. The
// server may leave out the refresh token, which then stays the same.
func (c Config) Refresh(ctx context.Context, refreshToken string) (Tokens, error) {
	if refreshToken == "" {
		return Tokens{}, fmt.Errorf("the sign-in expired and has no refresh token: %w", ErrSignInRequired)
	}
	params := map[string]string{"grant_type": "refresh_token", "refresh_token": refreshToken, "client_id": c.ClientID}
	t, err := c.requestTokens(ctx, "refresh the sign-in", params)
	if err == nil && t.Refresh == "" {
		t.Refresh = refreshToken
	}
	return t, err
}

// tokenReply is the token endpoint's reply (RFC 6749 section 5.1).
type tokenReply struct {
	Access    string `json:"access_token"`
	Refresh   string `json:"refresh_token"`
	ID        string `json:"id_token"`
	ExpiresIn int64  `json:"expires_in"`
	Scope     string `json:"scope"`
}

func (c Config) requestTokens(ctx context.Context, op string, params map[string]string) (Tokens, error) {
	req, err := c.tokenRequest(ctx, params)
	if err != nil {
		return Tokens{}, err
	}
	client := c.HTTPClient
	if client == nil {
		client = httpclient.New(httpclient.ResponseHeaderTimeout)
	}
	sent := time.Now()
	resp, err := client.Do(req)
	if err != nil {
		return Tokens{}, transient.Wrap(fmt.Errorf("%s: %w", op, err), 0, err.Error())
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxTokenResponse))
	if err != nil {
		return Tokens{}, transient.Wrap(fmt.Errorf("%s: %w", op, err), 0, err.Error())
	}
	if resp.StatusCode != http.StatusOK {
		msg := strings.TrimSpace(string(body))
		err := fmt.Errorf("%s: %s: %s", op, resp.Status, msg)
		if resp.StatusCode == http.StatusBadRequest || resp.StatusCode == http.StatusUnauthorized {
			err = fmt.Errorf("%w: %w", err, ErrSignInRequired)
		}
		return Tokens{}, transient.Wrap(err, resp.StatusCode, msg)
	}
	var r tokenReply
	if err := json.Unmarshal(body, &r); err != nil || r.Access == "" {
		return Tokens{}, fmt.Errorf("%s: the reply holds no access token", op)
	}
	t := Tokens{Access: r.Access, Refresh: r.Refresh, ID: r.ID, Scopes: strings.Fields(r.Scope)}
	if r.ExpiresIn > 0 {
		// From when the request was sent: the token may have been issued
		// any time after.
		t.Expiry = sent.Add(time.Duration(r.ExpiresIn) * time.Second)
	}
	return t, nil
}

func (c Config) tokenRequest(ctx context.Context, params map[string]string) (*http.Request, error) {
	var (
		body        string
		contentType string
	)
	if c.SendsJSON {
		b, err := json.Marshal(params)
		if err != nil {
			return nil, err
		}
		body, contentType = string(b), "application/json"
	} else {
		form := url.Values{}
		for k, v := range params {
			form.Set(k, v)
		}
		body, contentType = form.Encode(), "application/x-www-form-urlencoded"
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.TokenURL, strings.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", contentType)
	req.Header.Set("Accept", "application/json")
	return req, nil
}
