package session

import (
	"context"
	"encoding/json"
	"slices"

	"github.com/futurenestit/harness/ai"
)

// Checkout moves the session to the step id: the next step is written
// after it, starting a branch if it already has children. An empty id is
// the root: the next step starts a new tree, as a step whose ParentID is
// empty. Nothing is written, so a store reopened at "" (the last step
// written) is back on the branch written last.
//
// The state is projected again from the new Path, as by Open; the
// extensions are not installed again. It is allowed only while idle.
func (s *Session) Checkout(ctx context.Context, id string) error {
	s.idleMu.Lock()
	defer s.idleMu.Unlock()
	s.mu.Lock()
	isRunning := s.activeRun != nil
	s.mu.Unlock()
	if isRunning {
		return ErrRunning
	}
	var path []Step
	if id != "" {
		var err error
		if path, err = s.store.Path(ctx, id); err != nil {
			return &StoreError{err}
		}
	}
	projector := projectPath(path, s.config.defaults)
	s.mu.Lock()
	s.projector, s.cachedState, s.nextCause = projector, nil, CauseRecover
	s.mu.Unlock()
	return nil
}

// Path returns the steps from the root to the session's head; nil at the
// root.
func (s *Session) Path(ctx context.Context) ([]Step, error) {
	s.mu.Lock()
	head := s.projector.head
	s.mu.Unlock()
	if head == "" {
		return nil, nil
	}
	path, err := s.store.Path(ctx, head)
	if err != nil {
		return nil, &StoreError{err}
	}
	return path, nil
}

// Leaves returns the steps that have no children: the ends of the branches,
// in depth-first order with children in write order.
func Leaves(ctx context.Context, t Tree) ([]Step, error) {
	roots, err := t.Children(ctx, "")
	if err != nil {
		return nil, err
	}
	var leaves []Step
	stack := slices.Clone(roots)
	slices.Reverse(stack)
	for len(stack) > 0 {
		step := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		children, err := t.Children(ctx, step.ID)
		if err != nil {
			return nil, err
		}
		if len(children) == 0 {
			leaves = append(leaves, step)
			continue
		}
		for _, child := range slices.Backward(children) {
			stack = append(stack, child)
		}
	}
	return leaves, nil
}

// Turn is a user message on a Path and what followed it up to the next one.
type Turn struct {
	ID       string // the user message step
	ParentID string // the step before it: Checkout here to ask it differently
	EndID    string // the last step before the next user message: Checkout here to continue after the answer
	Text     string
	Answer   string // the last assistant text of the turn
}

// Turns lists the user messages of a path, in order.
func Turns(path []Step) []Turn {
	var turns []Turn
	for _, step := range path {
		var body MessageBody
		isMessage := step.Kind == KindMessage && json.Unmarshal(step.Body, &body) == nil
		if isMessage && body.Msg.Role == ai.RoleUser {
			turns = append(turns, Turn{ID: step.ID, ParentID: step.ParentID, EndID: step.ID, Text: body.Msg.Text()})
			continue
		}
		if len(turns) == 0 {
			continue
		}
		last := &turns[len(turns)-1]
		last.EndID = step.ID
		if isMessage && body.Msg.Role == ai.RoleAssistant && body.Msg.Text() != "" {
			last.Answer = body.Msg.Text()
		}
	}
	return turns
}
