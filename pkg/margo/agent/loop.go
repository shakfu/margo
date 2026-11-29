package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	loop "github.com/shakfu/gilda/agent"
	"github.com/shakfu/gilda/llm"
	"github.com/shakfu/gilda/tool"

	"github.com/shakfu/margo/pkg/margo"
)

// Model is what an agent run needs from a provider client: the llm.Provider behind it, and a
// margo.Request translated for that provider. providers.Client implements it.
type Model interface {
	Name() string
	Loop(req margo.Request) (llm.Provider, llm.Request)
}

// maxTurns caps provider round-trips per agent prompt, as Eino's ChatModelAgent did.
const maxTurns = 20

// toolOutputCap bounds one tool result sent to the model, in bytes. gilda's 32 KB default would
// cut web_fetch's 256 KB pages to an eighth; this keeps them whole and still bounds a runaway
// MCP tool.
const toolOutputCap = 512 << 10

// run holds what every runner shares: the translated request, the emitter, the permission
// gate and the usage summed over every model call.
type run struct {
	ctx   context.Context
	emit  func(StepEvent)
	p     llm.Provider
	req   llm.Request
	gate  PermissionGate
	meter usageTotal
	// display maps a tool's wire name to the name the UI and permission grants use, for a
	// tool whose two differ (MCP tools).
	display    map[string]string
	started    time.Time
	firstToken time.Time
	// prose tracks, for the reply's text and for thinking, whether the model has written any
	// and whether a tool call has come since; see paragraph.
	prose [2]struct{ wrote, toolSince bool }
}

// newRun translates req for m. The conversation must end with a user message, which each
// runner sends as its prompt; the messages before it are the history.
func newRun(ctx context.Context, m Model, req margo.Request, gate PermissionGate, emit func(StepEvent)) (*run, error) {
	if m == nil {
		return nil, errors.New("agent: no model client")
	}
	if emit == nil {
		emit = func(StepEvent) {}
	}
	// Trim the history to the model's window once; within the run gilda elides old tool
	// results and refuses a request that would overflow.
	req.Messages = RewriteMargoForBudget(req.Messages, req.System, BudgetForModel(req.Model))
	p, lreq := m.Loop(req)
	if err := lreq.Check(); err != nil {
		return nil, err
	}
	if n := len(lreq.Messages); n == 0 || lreq.Messages[n-1].Role != llm.User {
		return nil, errors.New("agent: the conversation must end with a user message")
	}
	r := &run{p: p, req: lreq, gate: gate, emit: emit, started: time.Now()}
	// Tools that publish their own events (web_fetch output, search_knowledge hits) reach
	// the emitter through the context.
	r.ctx = WithStepEmitter(ctx, r.send)
	return r, nil
}

// paragraph returns model text of kind StepText or StepThinking, starting a new paragraph
// when the model wrote text of that kind before the latest tool call. The text after a call
// is a new turn; without the break the two ran together ("fetch the page first.Based on the
// page"). Headings a runner sends itself do not count as the model's text.
func (r *run) paragraph(kind StepKind, text string) string {
	p := &r.prose[0]
	if kind == StepThinking {
		p = &r.prose[1]
	}
	if p.toolSince && text != "" {
		text, p.toolSince = "\n\n"+text, false
	}
	p.wrote = p.wrote || text != ""
	return text
}

func (r *run) send(ev StepEvent) {
	if ev.Kind == StepText && r.firstToken.IsZero() {
		r.firstToken = time.Now()
	}
	r.emit(ev)
}

// history is the conversation before the prompt, copied so a stage cannot change another's.
func (r *run) history() []llm.Message {
	return slices.Clone(r.req.Messages[:len(r.req.Messages)-1])
}

// prompt is the final user message.
func (r *run) prompt() llm.Message {
	m := r.req.Messages[len(r.req.Messages)-1]
	m.Parts = slices.Clone(m.Parts)
	return m
}

// displayNamer is implemented by a tool whose UI name differs from its wire name.
type displayNamer interface{ DisplayName() string }

// name is the UI name of the tool the model calls wire.
func (r *run) name(wire string) string {
	if d, ok := r.display[wire]; ok {
		return d
	}
	return wire
}

// agent builds a gilda agent for one stage. Its tool calls go through the permission gate.
func (r *run) agent(system string, tools []tool.Tool) *loop.Agent {
	for _, t := range tools {
		if d, ok := t.(displayNamer); ok {
			if r.display == nil {
				r.display = map[string]string{}
			}
			r.display[t.Spec().Name] = d.DisplayName()
		}
	}
	// An attachment the catalog says the model cannot read is replaced by a note; an unlisted
	// model gets it, as plain chat does, and the provider decides.
	info, known := margo.LookupModel(r.req.Model)
	// No cap set means the provider's default, as plain chat sends; gilda would send 32000.
	maxTokens := r.req.MaxTokens
	if maxTokens == 0 {
		maxTokens = -1
	}
	wrapped := make([]tool.Tool, len(tools))
	for i, t := range tools {
		wrapped[i] = abortable{t}
	}
	return loop.New(loop.Config{
		Provider:    r.p,
		Model:       r.req.Model,
		System:      system,
		Tools:       wrapped,
		MaxTokens:   maxTokens,
		OutputCap:   toolOutputCap,
		Effort:      r.req.Effort,
		Temperature: r.req.Temperature,
		TopP:        r.req.TopP,
		Stop:        r.req.Stop,
		MaxTurns:    maxTurns,
		Context:     int64(BudgetForModel(r.req.Model)),
		Images:      !known || info.Multimodal,
		Approve:     r.approve,
	})
}

// abortable returns from Run when ctx is cancelled, even if the tool ignores it, so a cancel
// stops the run at once. The tool's goroutine runs on until the tool returns.
type abortable struct{ tool.Tool }

func (a abortable) Run(ctx context.Context, args json.RawMessage) (tool.Result, error) {
	if err := ctx.Err(); err != nil {
		return tool.Result{}, err
	}
	type result struct {
		out tool.Result
		err error
	}
	done := make(chan result, 1)
	go func() {
		out, err := a.Tool.Run(ctx, args)
		done <- result{out, err}
	}()
	select {
	case r := <-done:
		return r.out, r.err
	case <-ctx.Done():
		return tool.Result{}, ctx.Err()
	}
}

// errDenied is the result the model receives for a call the user refused. It asks the model
// not to retry, so the user is not asked again for the same tool within one request.
var errDenied = permissionDenied{}

type permissionDenied struct{}

func (permissionDenied) Error() string {
	return "the user denied permission to run this tool. Do not call it again for this request; continue without it."
}

func (permissionDenied) Is(target error) bool { return target == ErrPermissionDenied }

// approve asks the gate before a call to a tool not in ReadOnlyTools. A nil gate runs every call.
func (r *run) approve(ctx context.Context, _ tool.Tool, call llm.ToolCall, _ string) (bool, error) {
	name := r.name(call.Name)
	if r.gate == nil || ReadOnlyTools[name] {
		return true, nil
	}
	ok, err := r.gate(ctx, name, call.Arguments)
	switch {
	case err != nil:
		return false, err
	case !ok:
		return false, errDenied
	}
	return true, nil
}

// forward maps a gilda event to the step events the front-end renders.
func (r *run) forward(e loop.Event) {
	switch e := e.(type) {
	case loop.Text:
		r.send(StepEvent{Kind: StepText, Text: r.paragraph(StepText, e.Text)})
	case loop.Reasoning:
		r.send(StepEvent{Kind: StepThinking, Text: r.paragraph(StepThinking, e.Text)})
	case loop.ToolCall:
		for i := range r.prose {
			r.prose[i].toolSince = r.prose[i].wrote
		}
		r.send(StepEvent{Kind: StepToolCall, Name: r.name(e.Call.Name), Arguments: e.Call.Arguments})
	case loop.ToolResult:
		ev := StepEvent{Kind: StepToolResult, Name: r.name(e.Call.Name), Result: e.Result.Output, IsError: e.Result.Failed}
		if e.Err != nil {
			ev.Result, ev.IsError = "Error: "+e.Err.Error(), true
		}
		r.send(ev)
	case loop.Response:
		r.meter.add(usageOf(e.Usage))
	}
}

// asThinking is forward with the model's text shown as thinking, for a stage whose output
// the run's answer restates.
func (r *run) asThinking(e loop.Event) {
	if t, ok := e.(loop.Text); ok {
		r.send(StepEvent{Kind: StepThinking, Text: r.paragraph(StepThinking, t.Text)})
		return
	}
	r.forward(e)
}

// capture is forward with the model's text kept in b instead of shown, for a stage whose
// text is not for the user.
func (r *run) capture(b *strings.Builder) func(loop.Event) {
	return func(e loop.Event) {
		if t, ok := e.(loop.Text); ok {
			b.WriteString(t.Text)
			return
		}
		r.forward(e)
	}
}

// finish closes the run: StepDone with the usage and timings, or StepError. A cancel returns
// its error without StepError, since the user stopped the run.
func (r *run) finish(err error) error {
	if err != nil {
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return err
		}
		if errors.Is(err, loop.ErrMaxTurns) {
			// gilda's text names its CLI's --max-turns flag, which margo has no equivalent of.
			err = fmt.Errorf("%w after %d tool round-trips without a final answer; send a follow-up to continue", loop.ErrMaxTurns, maxTurns)
		}
		r.emit(StepEvent{Kind: StepError, Text: err.Error()})
		return err
	}
	u := r.meter.usage()
	u.TotalMs = time.Since(r.started).Milliseconds()
	if !r.firstToken.IsZero() {
		u.FirstTokenMs = r.firstToken.Sub(r.started).Milliseconds()
	}
	r.emit(StepEvent{Kind: StepDone, Usage: &u})
	return nil
}

// withText returns m with text appended as a final part.
func withText(m llm.Message, text string) llm.Message {
	m.Parts = append(slices.Clone(m.Parts), llm.Part{Kind: llm.PartText, Text: text})
	return m
}

// joinPrompts joins the non-empty system prompts.
func joinPrompts(ps ...string) string {
	var out []string
	for _, p := range ps {
		if strings.TrimSpace(p) != "" {
			out = append(out, p)
		}
	}
	return strings.Join(out, "\n\n")
}

func usageOf(u llm.Usage) margo.Usage {
	return margo.Usage{
		InputTokens:      int(u.Input),
		OutputTokens:     int(u.Output),
		CacheReadTokens:  int(u.CacheRead),
		CacheWriteTokens: int(u.CacheWrite),
		Cost:             u.Cost,
	}
}

// usageTotal sums usage over every model call in a run. The cost is known only when every
// call reported one, so a partial sum never passes for the bill.
type usageTotal struct {
	mu            sync.Mutex
	in, out       int
	cacheRead     int
	cacheWrite    int
	cost          float64
	calls, costed int
}

func (t *usageTotal) add(u margo.Usage) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.in += u.InputTokens
	t.out += u.OutputTokens
	t.cacheRead += u.CacheReadTokens
	t.cacheWrite += u.CacheWriteTokens
	t.calls++
	if u.Cost != nil {
		t.cost += *u.Cost
		t.costed++
	}
}

func (t *usageTotal) usage() margo.Usage {
	t.mu.Lock()
	defer t.mu.Unlock()
	u := margo.Usage{InputTokens: t.in, OutputTokens: t.out, CacheReadTokens: t.cacheRead, CacheWriteTokens: t.cacheWrite}
	if t.calls > 0 && t.costed == t.calls {
		c := t.cost
		u.Cost = &c
	}
	return u
}
