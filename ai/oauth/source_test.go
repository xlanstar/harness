package oauth_test

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/xlanstar/harness/ai/oauth"
)

// memStore is a Store in memory.
type memStore struct {
	mu      sync.Mutex
	tokens  oauth.Tokens
	saves   int
	saveErr error
}

func (s *memStore) Load(context.Context) (oauth.Tokens, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.tokens.Access == "" && s.tokens.Refresh == "" {
		return oauth.Tokens{}, fmt.Errorf("empty store: %w", oauth.ErrSignInRequired)
	}
	return s.tokens, nil
}

func (s *memStore) Save(_ context.Context, t oauth.Tokens) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.saveErr != nil {
		return s.saveErr
	}
	s.tokens = t
	s.saves++
	return nil
}

func (s *memStore) set(t oauth.Tokens) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.tokens = t
}

// refresher answers refreshes with refresh, counting them.
type refresher struct {
	n       atomic.Int32
	refresh func(ctx context.Context, refreshToken string) (oauth.Tokens, error)
}

func (r *refresher) Refresh(ctx context.Context, refreshToken string) (oauth.Tokens, error) {
	r.n.Add(1)
	// A slow refresh lets concurrent callers pile up behind it.
	time.Sleep(10 * time.Millisecond)
	return r.refresh(ctx, refreshToken)
}

func expired() oauth.Tokens {
	return oauth.Tokens{Access: "old", Refresh: "r1", ID: "id", Scopes: []string{"s"}, Expiry: time.Now().Add(-time.Hour)}
}

func renewed(context.Context, string) (oauth.Tokens, error) {
	return oauth.Tokens{Access: "new", Refresh: "r2", Expiry: time.Now().Add(time.Hour)}, nil
}

func TestSource_Token(t *testing.T) {
	store := &memStore{tokens: oauth.Tokens{Access: "a", Expiry: time.Now().Add(time.Hour)}}
	r := &refresher{refresh: renewed}
	s := oauth.NewSource(store, r, "")
	if got, err := s.Token(t.Context()); got != "a" || err != nil {
		t.Fatalf("Token() = %q, %v, want the store's token", got, err)
	}
	store.set(oauth.Tokens{})
	if got, err := s.Token(t.Context()); got != "a" || err != nil {
		t.Errorf("Token() = %q, %v, want the token kept in memory", got, err)
	}
	if n := r.n.Load(); n != 0 {
		t.Errorf("%d refreshes of a fresh token", n)
	}
}

func TestSource_Token_refresh(t *testing.T) {
	store := &memStore{tokens: expired()}
	r := &refresher{refresh: renewed}
	s := oauth.NewSource(store, r, "")

	var wg sync.WaitGroup
	tokens := make([]string, 8)
	errs := make([]error, len(tokens))
	for i := range tokens {
		wg.Go(func() { tokens[i], errs[i] = s.Token(t.Context()) })
	}
	wg.Wait()

	for i := range tokens {
		if errs[i] != nil || tokens[i] != "new" {
			t.Errorf("Token() = %q, %v, want the refreshed token", tokens[i], errs[i])
		}
	}
	if n := r.n.Load(); n != 1 {
		t.Errorf("%d refreshes, want one for all callers", n)
	}
	if got := store.tokens; store.saves != 1 || got.Access != "new" || got.Refresh != "r2" || got.ID != "id" ||
		strings.Join(got.Scopes, " ") != "s" {
		t.Errorf("saved %d times: %+v, want the new tokens with the sign-in's ID token and scopes", store.saves, got)
	}
}

// The caller's cancellation does not abort a refresh: the server may spend
// the refresh token, and only the reply holds the new one.
func TestSource_Token_refreshOutlivesCaller(t *testing.T) {
	store := &memStore{tokens: expired()}
	r := &refresher{refresh: func(ctx context.Context, rt string) (oauth.Tokens, error) {
		if err := ctx.Err(); err != nil {
			return oauth.Tokens{}, err
		}
		return renewed(ctx, rt)
	}}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if got, err := oauth.NewSource(store, r, "").Token(ctx); got != "new" || err != nil {
		t.Errorf("Token() = %q, %v, want the refreshed token", got, err)
	}
}

func TestSource_Token_refreshFailure(t *testing.T) {
	for _, tc := range []struct {
		name             string
		err              error
		isSignInRequired bool
	}{
		{name: "rejected", err: fmt.Errorf("refresh: 401: %w", oauth.ErrSignInRequired), isSignInRequired: true},
		{name: "outage", err: errors.New("refresh: 503")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := &memStore{tokens: expired()}
			r := &refresher{refresh: func(context.Context, string) (oauth.Tokens, error) { return oauth.Tokens{}, tc.err }}
			_, err := oauth.NewSource(store, r, "sign in with `x login`").Token(t.Context())
			if !errors.Is(err, tc.err) || strings.Contains(err.Error(), "x login") != tc.isSignInRequired {
				t.Errorf("err = %v, want %v, saying how to sign in only when it is required", err, tc.err)
			}
			if store.saves != 0 || store.tokens.Refresh != "r1" {
				t.Errorf("the store changed after a failed refresh: %+v", store.tokens)
			}
		})
	}
}

// Another program sharing the store refreshed first, spending the refresh
// token that was loaded: its tokens are taken.
func TestSource_Token_refreshedElsewhere(t *testing.T) {
	store := &memStore{tokens: expired()}
	r := &refresher{refresh: func(context.Context, string) (oauth.Tokens, error) {
		store.set(oauth.Tokens{Access: "theirs", Refresh: "r2", Expiry: time.Now().Add(time.Hour)})
		return oauth.Tokens{}, fmt.Errorf("invalid_grant: %w", oauth.ErrSignInRequired)
	}}
	if got, err := oauth.NewSource(store, r, "").Token(t.Context()); got != "theirs" || err != nil {
		t.Errorf("Token() = %q, %v, want the other program's token", got, err)
	}
}

func TestSource_Token_noSignIn(t *testing.T) {
	_, err := oauth.NewSource(&memStore{}, &refresher{refresh: renewed}, "sign in with `x login`").Token(t.Context())
	if !errors.Is(err, oauth.ErrSignInRequired) || !strings.Contains(err.Error(), "x login") {
		t.Errorf("err = %v, want it to say how to sign in", err)
	}
}

// A refreshed token that cannot be saved is still used: the refresh token
// loaded is spent.
func TestSource_Token_saveFailure(t *testing.T) {
	store := &memStore{tokens: expired(), saveErr: errors.New("disk full")}
	r := &refresher{refresh: renewed}
	s := oauth.NewSource(store, r, "")
	if _, err := s.Token(t.Context()); err == nil || !strings.Contains(err.Error(), "disk full") {
		t.Fatalf("err = %v, want the save's", err)
	}
	if got, err := s.Token(t.Context()); got != "new" || err != nil || r.n.Load() != 1 {
		t.Errorf("Token() = %q, %v after %d refreshes, want the refreshed token kept", got, err, r.n.Load())
	}
}
