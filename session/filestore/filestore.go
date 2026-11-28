// Package filestore is a durable session.Store backed by append-only JSON
// Lines files: one file per namespace, one step per line, fsync per Append.
package filestore

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"sync"

	"github.com/futurenestit/harness/session"
)

const fileName = "steps.jsonl"

// Store is safe for concurrent use within one process. Use one process per
// directory.
type Store struct {
	dir string

	mu sync.Mutex
	// loadErr is set on a child store that failed to load. Child cannot
	// return an error, so every later call reports it instead.
	loadErr    error
	file       *os.File
	steps      map[string]session.Step
	order      []string
	byParent   map[string][]string // parent ID ("" for roots) → child IDs in write order
	namespaces map[string]*Store
}

// Open opens the store in dir, creating it if needed. Steps of a write torn
// by a crash are dropped.
func Open(dir string) (*Store, error) {
	s := &Store{dir: dir, namespaces: map[string]*Store{}}
	if err := s.load(); err != nil {
		return nil, errors.Join(err, s.Close())
	}
	return s, nil
}

func (s *Store) load() error {
	if err := os.MkdirAll(s.dir, 0o750); err != nil {
		return err
	}
	file, err := os.OpenFile(filepath.Join(s.dir, fileName), os.O_RDWR|os.O_CREATE|os.O_APPEND, 0o600)
	if err != nil {
		return err
	}
	s.file = file
	s.steps = map[string]session.Step{}
	s.byParent = map[string][]string{}
	hasUnterminatedLine, err := s.readSteps(bufio.NewReader(file))
	if err != nil || !hasUnterminatedLine {
		return err
	}
	// End the last line, or the next Append joins it and is lost on the next
	// load.
	if _, err := file.WriteString("\n"); err != nil {
		return err
	}
	return file.Sync()
}

// readSteps adds the steps read from r and reports whether its last line
// lacks a newline.
func (s *Store) readSteps(r *bufio.Reader) (bool, error) {
	for {
		line, err := r.ReadBytes('\n')
		if err != nil && !errors.Is(err, io.EOF) {
			return false, err
		}
		var step session.Step
		// A line that does not parse is a write torn by a crash.
		if len(line) > 0 && json.Unmarshal(line, &step) == nil {
			if _, isDuplicate := s.steps[step.ID]; !isDuplicate {
				s.add(step)
			}
		}
		if err != nil {
			return len(line) > 0, nil
		}
	}
}

// Dir returns the directory of the store.
func (s *Store) Dir() string { return s.dir }

// Close closes the files of the store and its child namespaces. Append
// fails after Close; errors closing child namespaces are ignored.
func (s *Store) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, child := range s.namespaces {
		_ = child.Close()
	}
	if s.file == nil {
		return nil
	}
	err := s.file.Close()
	s.file = nil
	return err
}

// Path implements session.Store.
func (s *Store) Path(_ context.Context, head string) ([]session.Step, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.loadErr != nil {
		return nil, s.loadErr
	}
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
			return nil, fmt.Errorf("filestore: unknown step %q", id)
		}
		path = append(path, step)
		id = step.ParentID
	}
	slices.Reverse(path)
	return path, nil
}

// Append implements session.Store. It is idempotent by ID and durable when
// it returns.
func (s *Store) Append(_ context.Context, step session.Step) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.loadErr != nil {
		return s.loadErr
	}
	if s.file == nil {
		return errors.New("filestore: closed")
	}
	if _, exists := s.steps[step.ID]; exists {
		return nil
	}
	if step.ParentID != "" {
		if _, exists := s.steps[step.ParentID]; !exists {
			return fmt.Errorf("filestore: unknown parent %q", step.ParentID)
		}
	}
	line, err := json.Marshal(step)
	if err != nil {
		return err
	}
	if _, err := s.file.Write(append(line, '\n')); err != nil {
		return err
	}
	if err := s.file.Sync(); err != nil {
		return err
	}
	s.add(step)
	return nil
}

func (s *Store) add(step session.Step) {
	s.steps[step.ID] = step
	s.order = append(s.order, step.ID)
	s.byParent[step.ParentID] = append(s.byParent[step.ParentID], step.ID)
}

// Children implements session.Tree.
func (s *Store) Children(_ context.Context, id string) ([]session.Step, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.loadErr != nil {
		return nil, s.loadErr
	}
	if _, ok := s.steps[id]; id != "" && !ok {
		return nil, fmt.Errorf("filestore: unknown step %q", id)
	}
	ids := s.byParent[id]
	children := make([]session.Step, len(ids))
	for i, childID := range ids {
		children[i] = s.steps[childID]
	}
	return children, nil
}

// Child implements session.Store.
func (s *Store) Child(namespace string) session.Store {
	s.mu.Lock()
	defer s.mu.Unlock()
	if child, ok := s.namespaces[namespace]; ok {
		return child
	}
	child := &Store{
		dir:        filepath.Join(s.dir, "children", url.PathEscape(namespace)),
		namespaces: map[string]*Store{},
	}
	if err := child.load(); err != nil {
		child.loadErr = fmt.Errorf("filestore: child %q: %w", namespace, err)
	}
	s.namespaces[namespace] = child
	return child
}
