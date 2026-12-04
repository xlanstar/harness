package session

import (
	"context"
	"errors"

	"github.com/xlanstar/harness/agent"
)

// Sub opens a sub-agent session from inside a tool call. Its Store is
// Child(CallID) of the parent's Store, so it has its own Path and resumes
// where it stopped after a crash. The parent's gates and tool middleware
// are applied outermost, and nothing else of the parent: its model
// middleware and observers (budgets on model calls, masking, tracing,
// extension/analyzer) apply to the sub-agent only when exts installs them.
func Sub(ctx context.Context, exts ...Extension) (*Session, error) {
	scope, _ := ctx.Value(parentScopeKey{}).(*parentScope)
	callID := agent.StepFrom(ctx).CallID
	if scope == nil || callID == "" {
		return nil, errors.New("session: Sub must be called from a tool call")
	}
	withParent := append([]Extension{parentPolicy{scope: scope}}, exts...)
	return Open(ctx, scope.store.Child(callID), "", withParent...)
}

// parentPolicy installs the parent's gates and tool middleware into a
// sub-agent, outermost.
type parentPolicy struct{ scope *parentScope }

func (parentPolicy) Name() string { return "parent" }

func (p parentPolicy) Install(b *Builder) error {
	for _, gate := range p.scope.gates {
		b.addGate("parent/"+gate.Name, gate.Fn)
	}
	for _, mw := range p.scope.toolMiddleware {
		b.WrapTool(mw)
	}
	return nil
}
