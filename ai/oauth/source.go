package oauth

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"
)

// refreshTimeout bounds a refresh, which the caller cannot cancel.
const refreshTimeout = 30 * time.Second

// Store keeps a sign-in, possibly shared with other programs (the CLI that
// wrote it). It is called by one goroutine of a Source at a time.
type Store interface {
	// Load returns the sign-in kept, whose access token may have expired.
	// An error for a store that holds none is marked ErrSignInRequired.
	Load(ctx context.Context) (Tokens, error)
	// Save replaces the sign-in with t, keeping what it does not use. It
	// must never leave a sign-in half written: it may hold the only valid
	// refresh token.
	Save(ctx context.Context, t Tokens) error
}

// Refresher renews tokens; Config is one.
type Refresher interface {
	Refresh(ctx context.Context, refreshToken string) (Tokens, error)
}

// Source is the TokenSource of the sign-in a Store keeps.
//
// The store is read when the token in memory nears expiry. When the
// store's does too, Source refreshes it and saves the new tokens: a
// refresh token may work only once, so the other programs sharing the
// store must sign in with the new one. Refreshes are serialized, so
// concurrent requests wait for a single one, and a refresh that fails
// because another program refreshed first takes that program's tokens.
type Source struct {
	store     Store
	refresher Refresher
	signIn    string

	// mu is held across the store's I/O and the refresh: requests that
	// need a token wait for the one refresh rather than spend the refresh
	// token twice.
	mu     sync.Mutex
	tokens Tokens
}

// NewSource returns the sign-in store keeps, renewed by refresher. signIn
// tells the user how to sign in, e.g. "sign in with `codex login`"; it ends
// the errors marked ErrSignInRequired.
func NewSource(store Store, refresher Refresher, signIn string) *Source {
	return &Source{store: store, refresher: refresher, signIn: signIn}
}

// Token implements TokenSource. A refresh, once started, outlives the
// caller's cancellation: the server may have spent the refresh token, and
// only the reply holds the new one.
func (s *Source) Token(ctx context.Context) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.tokens.isFresh() {
		return s.tokens.Access, nil
	}
	stored, err := s.store.Load(ctx)
	if err != nil {
		return "", s.withSignIn(err)
	}
	if stored.isFresh() {
		s.tokens = stored
		return stored.Access, nil
	}
	refreshCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), refreshTimeout)
	defer cancel()
	refreshed, err := s.refresher.Refresh(refreshCtx, stored.Refresh)
	if err != nil {
		if theirs, loadErr := s.store.Load(ctx); loadErr == nil && theirs.isFresh() {
			s.tokens = theirs
			return theirs.Access, nil
		}
		return "", s.withSignIn(err)
	}
	// A refresh renews the access token, not who signed in.
	if refreshed.ID == "" {
		refreshed.ID = stored.ID
	}
	if len(refreshed.Scopes) == 0 {
		refreshed.Scopes = stored.Scopes
	}
	// Kept even if it cannot be saved: the refresh token loaded is spent,
	// and this program can go on with the new one.
	s.tokens = refreshed
	if err := s.store.Save(refreshCtx, refreshed); err != nil {
		return "", fmt.Errorf("refreshed the sign-in but could not save it: %w", err)
	}
	return refreshed.Access, nil
}

func (s *Source) withSignIn(err error) error {
	if s.signIn == "" || !errors.Is(err, ErrSignInRequired) {
		return err
	}
	return fmt.Errorf("%w; %s", err, s.signIn)
}
