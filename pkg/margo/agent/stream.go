package agent

import (
	"context"

	"github.com/shakfu/margo/pkg/margo"
)

// StepKind classifies a streaming agent event.
type StepKind string

const (
	StepText       StepKind = "text"
	StepThinking   StepKind = "thinking"
	StepToolCall   StepKind = "tool_call"
	StepToolStream StepKind = "tool_stream"
	StepToolResult StepKind = "tool_result"
	StepRetrieve   StepKind = "tool_retrieve"
	StepPermission StepKind = "permission"
	StepError      StepKind = "error"
	StepDone       StepKind = "done"
)

// StreamingTools names the built-in tools that publish their output as
// StepToolStream events while they run.
var StreamingTools = map[string]bool{"web_fetch": true}

// RetrievalHit is one match surfaced by a knowledge-retrieval tool (e.g.
// search_knowledge) for structured display in the UI. The tool also returns
// its formatted text result through the standard tool_result path so the
// model still sees the chunks; RetrievalHit is for the human reader.
type RetrievalHit struct {
	Path    string  `json:"path"`
	Doc     string  `json:"doc,omitempty"`
	Score   float32 `json:"score"`
	Snippet string  `json:"snippet,omitempty"`
}

// StepEvent is one unit of agent progress, surfaced for UI rendering.
//
// Field semantics by Kind:
//   - StepText:       Text holds the streamed content delta of the agent's
//     final answer.
//   - StepThinking:   Text holds a reasoning delta from a model call, for
//     providers that report reasoning.
//   - StepToolCall:   Name is the tool's identifier, Arguments is the raw
//     JSON the model produced for the call.
//   - StepToolStream: Name is the tool's identifier, Text holds an incremental
//     chunk of the tool's output, published by a tool that shows its
//     output as it arrives (web_fetch); followed by a StepToolResult
//     carrying the whole output.
//   - StepToolResult: Name is the tool's identifier, Result is the textual
//     output, IsError flags execution failures.
//   - StepRetrieve:   Name is the retrieval tool's identifier, Hits is the
//     structured list of matches. Emitted in addition to
//     the eventual StepToolResult so the UI can render
//     hits as cards rather than parsing a text blob.
//   - StepError:      Text carries the error message; the run will not emit
//     further events.
//   - StepDone:       The run has finished successfully; Usage is set.
type StepEvent struct {
	Kind         StepKind
	Text         string
	Name         string
	Arguments    string
	Result       string
	IsError      bool
	PermissionID string
	Usage        *margo.Usage
	// Hits is set for StepRetrieve events: the structured list of
	// matches a retrieval tool surfaced. The matching StepToolResult
	// (with the same Name) carries the textual rendering for the model.
	Hits []RetrievalHit
}

// stepEmitterKey is the context key under which a run stashes the
// emit callback so tools running mid-loop can publish auxiliary step events
// (e.g. retrieval hits) without going through the regular text-return path.
type stepEmitterKey struct{}

// WithStepEmitter returns a child context that carries the given emit
// callback. Tools call PublishStep with that context to surface structured
// events (RetrievalHit, future enrichments) to the UI in addition to their
// text return value.
func WithStepEmitter(ctx context.Context, emit func(StepEvent)) context.Context {
	if emit == nil {
		return ctx
	}
	return context.WithValue(ctx, stepEmitterKey{}, emit)
}

// PublishStep emits a step event through whatever emitter the surrounding
// run installed. No-op if the context has no emitter (e.g.
// when a tool is invoked outside an agent run from a test). Safe to call
// from any goroutine spawned by a tool.
func PublishStep(ctx context.Context, ev StepEvent) {
	emit, _ := ctx.Value(stepEmitterKey{}).(func(StepEvent))
	if emit == nil {
		return
	}
	emit(ev)
}
