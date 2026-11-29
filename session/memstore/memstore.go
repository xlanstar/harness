// Package memstore is an in-memory session.Store for tests, tools and
// short-lived processes.
package memstore

import (
	"context"
	"fmt"
	"slices"
	"sync"

	"github.com/xlanstar/harness/session"
)

// Store keeps steps in memory. It is safe for concurrent use.
type Store struct {
	mu         sync.Mutex
	steps      map[string]session.Step
	order      []string
	namespaces map[string]*Store
}

// New returns an empty store.
func New() *Store {
	return &Store{
		steps:      map[string]session.Step{},
		namespaces: map[string]*Store{},
	}
}

// Path implements session.Store.
func (s *Store) Path(_ context.Context, head string) ([]session.Step, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if head == "" {
		if len(s.order) == 0 {
			return nil, nil
		}
		head = s.order[len(s.order)-1]
	}
	var path []session.Step
	for id := head; id != ""; {
		step, ok := s.steps[id]
		if !ok {
			return nil, fmt.Errorf("memstore: step %q: %w", id, session.ErrUnknownStep)
		}
		path = append(path, step)
		id = step.ParentID
	}
	slices.Reverse(path)
	return path, nil
}

// Append implements session.Store. It is idempotent by ID.
func (s *Store) Append(_ context.Context, step session.Step) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, exists := s.steps[step.ID]; exists {
		return nil
	}
	if step.ParentID != "" {
		if _, exists := s.steps[step.ParentID]; !exists {
			return fmt.Errorf("memstore: parent %q: %w", step.ParentID, session.ErrUnknownStep)
		}
	}
	s.steps[step.ID] = step
	s.order = append(s.order, step.ID)
	return nil
}

// Child implements session.Store.
func (s *Store) Child(namespace string) session.Store {
	s.mu.Lock()
	defer s.mu.Unlock()
	child, ok := s.namespaces[namespace]
	if !ok {
		child = New()
		s.namespaces[namespace] = child
	}
	return child
}

// Steps implements session.Tree. It never fails.
func (s *Store) Steps(_ context.Context) ([]session.Step, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	steps := make([]session.Step, len(s.order))
	for i, id := range s.order {
		steps[i] = s.steps[id]
	}
	return steps, nil
}

// Len returns the number of steps.
func (s *Store) Len() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.order)
}
