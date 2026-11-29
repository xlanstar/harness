package session

import (
	"context"
	"iter"
	"slices"

	"github.com/xlanstar/harness/ai"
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

// treeSteps yields the steps that form the tree, in write order, and
// whether each is a root.
func treeSteps(steps []Step) iter.Seq2[Step, bool] {
	return func(yield func(Step, bool) bool) {
		seen := make(map[string]bool, len(steps))
		for _, step := range steps {
			if seen[step.ID] {
				continue
			}
			isRoot := step.ParentID == "" || !seen[step.ParentID]
			seen[step.ID] = true
			if !yield(step, isRoot) {
				return
			}
		}
	}
}

// Leaves returns the steps that have no children: the ends of the branches,
// in depth-first order with children in write order.
//
// steps are in write order, as Tree.Steps returns them. As in a store, a
// repeated ID is ignored; a step whose parent does not come before it counts
// as a root. LatestLeaf and MessageTree read steps the same way.
func Leaves(steps []Step) []Step {
	var roots []Step
	children := map[string][]Step{}
	for step, isRoot := range treeSteps(steps) {
		if isRoot {
			roots = append(roots, step)
		} else {
			children[step.ParentID] = append(children[step.ParentID], step)
		}
	}
	var leaves []Step
	stack := slices.Clone(roots)
	slices.Reverse(stack)
	for len(stack) > 0 {
		step := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		stepChildren := children[step.ID]
		if len(stepChildren) == 0 {
			leaves = append(leaves, step)
			continue
		}
		for _, child := range slices.Backward(stepChildren) {
			stack = append(stack, child)
		}
	}
	return leaves
}

// LatestLeaf returns the leaf written last among id and its descendants:
// Checkout it to go to the end of the branch through id written last. It is
// id itself when id has no children. An empty id is the root: the result is
// the last step written, the head Store.Path reads for "". An id not in
// steps is returned unchanged, so that Checkout reports it instead of
// moving to the root ("" would).
func LatestLeaf(steps []Step, id string) string {
	latest := id
	inBranch := map[string]bool{}
	for step, isRoot := range treeSteps(steps) {
		isDescendant := !isRoot && inBranch[step.ParentID]
		if step.ID == id || (id == "" && isRoot) || isDescendant {
			inBranch[step.ID] = true
			latest = step.ID
		}
	}
	return latest
}

// MessageNode is a message step in the tree of messages.
type MessageNode struct {
	ID       string
	ParentID string // the nearest message step above it; "" at the root
	Msg      ai.Message
	// Versions are the IDs of the message steps with the same ParentID and
	// Msg.Role, in write order, including ID. Those nodes share the slice.
	Versions []string
}

// MessageTree returns the message steps of steps as a tree of messages, in
// write order. Steps of other kinds are skipped when finding ParentID, so a
// regenerated reply or an edited user message is a version of the one it
// replaces even when different steps (Loadout, Config, Settled, Custom…) sit
// between them and the message before. Every message step is included,
// tool results too: a UI that hides them filters by Msg.Role.
//
// For a chat UI: show a branch with Session.Path; switch to version v with
// Checkout(LatestLeaf(steps, v)); edit a user message with
// Checkout(Turn.ParentID) and a Send; regenerate a reply with a Checkout of
// the step before it (the Step's ParentID) and a Run.
func MessageTree(steps []Step) []MessageNode {
	type versionKey struct {
		parentID string
		role     ai.Role
	}
	nearestMessage := make(map[string]string, len(steps)) // step ID → nearest message step at or above it
	versions := map[versionKey][]string{}
	var nodes []MessageNode
	var keys []versionKey // of nodes[i]
	for step, isRoot := range treeSteps(steps) {
		var above string
		if !isRoot {
			above = nearestMessage[step.ParentID]
		}
		body, isMessage := step.Message()
		if !isMessage {
			nearestMessage[step.ID] = above
			continue
		}
		nearestMessage[step.ID] = step.ID
		key := versionKey{parentID: above, role: body.Msg.Role}
		versions[key] = append(versions[key], step.ID)
		nodes = append(nodes, MessageNode{ID: step.ID, ParentID: above, Msg: body.Msg})
		keys = append(keys, key)
	}
	for key, ids := range versions {
		versions[key] = slices.Clip(ids) // shared: an append to one node's Versions must not show in another's
	}
	for i := range nodes {
		nodes[i].Versions = versions[keys[i]]
	}
	return nodes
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
		body, isMessage := step.Message()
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
