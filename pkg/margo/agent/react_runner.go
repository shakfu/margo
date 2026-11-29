package agent

import (
	"context"

	"github.com/shakfu/gilda/tool"

	"github.com/shakfu/margo/pkg/margo"
)

// ReactRunner runs the tool loop: gilda's agent sends the conversation, runs the tools the
// model asks for, and repeats until the model answers without a call. The provider's
// reasoning payload stays in the loop's history between round-trips, so a model that
// thinks before calling tools keeps its reasoning across them.
//
// Registered under RunnerReact ("react"). A zero-value ReactRunner is ready to use.
type ReactRunner struct{}

func (ReactRunner) Run(ctx context.Context, m Model, req margo.Request, tools []tool.Tool, gate PermissionGate, emit func(StepEvent)) error {
	r, err := newRun(ctx, m, req, gate, emit)
	if err != nil {
		return err
	}
	a := r.agent(r.req.System, tools)
	a.History = r.history()
	_, err = a.RunMessage(r.ctx, r.prompt(), r.forward)
	return r.finish(err)
}
