package agent

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/shakfu/gilda/llm"
	"github.com/shakfu/gilda/llm/mock"
	"github.com/shakfu/gilda/tool"

	"github.com/shakfu/margo/pkg/margo"
	"github.com/shakfu/margo/pkg/margo/providers"
)

// newModel is a providers.Client over gilda's scripted mock provider, so a run goes through
// the same translation a real provider's does. The mock's Requests record what was sent.
func newModel(steps ...mock.Step) (*providers.Client, *mock.Provider) {
	p := mock.New(steps...)
	return providers.New(p, nil), p
}

// ask is a request whose conversation is one user message.
func ask(text string) margo.Request {
	return margo.Request{Model: "test", Messages: []margo.Message{{Role: margo.RoleUser, Content: text}}}
}

func callOf(name, args string) mock.Call {
	return mock.Call{Name: name, Arguments: json.RawMessage(args)}
}

// recorder collects step events; tools may publish from their own goroutines.
type recorder struct {
	mu     sync.Mutex
	events []StepEvent
}

func (r *recorder) emit(ev StepEvent) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.events = append(r.events, ev)
}

func (r *recorder) all() []StepEvent {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]StepEvent(nil), r.events...)
}

func (r *recorder) of(kind StepKind) []StepEvent {
	var out []StepEvent
	for _, ev := range r.all() {
		if ev.Kind == kind {
			out = append(out, ev)
		}
	}
	return out
}

func (r *recorder) text() string {
	var b strings.Builder
	for _, ev := range r.of(StepText) {
		b.WriteString(ev.Text)
	}
	return b.String()
}

func kindsOf(evs []StepEvent) []StepKind {
	out := make([]StepKind, len(evs))
	for i, e := range evs {
		out[i] = e.Kind
	}
	return out
}

// inOrder reports whether want is a subsequence of got.
func inOrder(got, want []StepKind) bool {
	i := 0
	for _, k := range got {
		if i < len(want) && k == want[i] {
			i++
		}
	}
	return i == len(want)
}

func echoTool() tool.Tool {
	type args struct {
		Value string `json:"value"`
	}
	return textTool(tool.Def{Name: "echo", Description: "Echoes its input back.", Schema: object(map[string]any{"value": prop("string", "")})},
		func(_ context.Context, in args) (string, error) { return in.Value, nil })
}

// fnTool is a no-argument tool that runs fn.
func fnTool(name string, fn func(ctx context.Context) (string, error)) tool.Tool {
	return textTool(tool.Def{Name: name, Description: name},
		func(ctx context.Context, _ struct{}) (string, error) { return fn(ctx) })
}

// toolResults returns the tool results of request i.
func toolResults(p *mock.Provider, i int) []llm.ToolResult {
	var out []llm.ToolResult
	for _, m := range p.Requests[i].Messages {
		out = append(out, m.Results...)
	}
	return out
}

// A turn's text arrives before its tool call, and the final answer once.
func TestReactTextToolsAndAnswerInOrder(t *testing.T) {
	m, p := newModel(
		mock.Step{Text: "Let me echo that.", Calls: []mock.Call{callOf("echo", `{"value":"hi"}`)}},
		mock.Step{Text: "Done: hi"},
	)
	var rec recorder
	if err := (ReactRunner{}).Run(context.Background(), m, ask("echo hi"), []tool.Tool{echoTool()}, nil, rec.emit); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if want := []StepKind{StepText, StepToolCall, StepToolResult, StepText, StepDone}; !inOrder(kindsOf(rec.all()), want) {
		t.Fatalf("events %v, want subsequence %v", kindsOf(rec.all()), want)
	}
	// The text after the tool call is a new turn, so it starts a new paragraph.
	if got := rec.text(); got != "Let me echo that.\n\nDone: hi" {
		t.Errorf("text = %q", got)
	}
	if r := rec.of(StepToolResult); len(r) != 1 || r[0].Result != "hi" || r[0].IsError {
		t.Errorf("tool result %+v", r)
	}
	if rs := toolResults(p, 1); len(rs) != 1 || rs[0].Content != "hi" {
		t.Errorf("second request's results %+v", rs)
	}
}

// The provider's reasoning payload from a tool-calling turn is replayed on the next
// round-trip. Eino's messages had no field for it, so it was lost between tool calls.
func TestReactKeepsReasoningAcrossToolCalls(t *testing.T) {
	signed := &llm.Native{Provider: "p", Model: "test", Data: "signed thinking"}
	p := &nativeProvider{Provider: mock.New(
		mock.Step{Reasoning: "need the echo", Calls: []mock.Call{callOf("echo", `{"value":"hi"}`)}},
		mock.Step{Text: "done"},
	), native: signed}
	if err := (ReactRunner{}).Run(context.Background(), providers.New(p, nil), ask("go"), []tool.Tool{echoTool()}, nil, nil); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if got := p.Requests[1].Messages[1]; got.Role != llm.Assistant || got.Native != signed {
		t.Fatalf("second request's assistant turn %+v, want the first turn's payload", got)
	}
}

// nativeProvider attaches native to every response, as a provider with signed reasoning does.
type nativeProvider struct {
	*mock.Provider
	native *llm.Native
}

func (p *nativeProvider) Stream(ctx context.Context, req llm.Request, emit func(llm.Event)) (llm.Response, error) {
	resp, err := p.Provider.Stream(ctx, req, emit)
	resp.Message.Native = p.native
	return resp, err
}

// A cancel while a tool ignores its context still returns at once.
func TestReactCancelMidTool(t *testing.T) {
	started := make(chan struct{})
	slow := fnTool("slow", func(context.Context) (string, error) {
		close(started)
		time.Sleep(5 * time.Second)
		return "never", nil
	})
	m, _ := newModel(mock.Step{Calls: []mock.Call{callOf("slow", `{}`)}})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() { <-started; cancel() }()

	done := make(chan error, 1)
	go func() { done <- (ReactRunner{}).Run(ctx, m, ask("go slow"), []tool.Tool{slow}, nil, nil) }()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("err = %v, want context.Canceled", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("run did not return within 2s of cancel")
	}
}

// A tool's published chunks arrive as StepToolStream events between its call and its result.
func TestReactPublishedToolOutput(t *testing.T) {
	chunks := []string{"alpha ", "beta ", "gamma"}
	streamer := fnTool("chunked_echo", func(ctx context.Context) (string, error) {
		for _, c := range chunks {
			PublishStep(ctx, StepEvent{Kind: StepToolStream, Name: "chunked_echo", Text: c})
		}
		return strings.Join(chunks, ""), nil
	})
	m, _ := newModel(mock.Step{Calls: []mock.Call{callOf("chunked_echo", `{}`)}}, mock.Step{Text: "ok"})
	var rec recorder
	if err := (ReactRunner{}).Run(context.Background(), m, ask("stream"), []tool.Tool{streamer}, nil, rec.emit); err != nil {
		t.Fatalf("Run: %v", err)
	}
	want := []StepKind{StepToolCall, StepToolStream, StepToolStream, StepToolStream, StepToolResult}
	if !inOrder(kindsOf(rec.all()), want) {
		t.Fatalf("events %v, want subsequence %v", kindsOf(rec.all()), want)
	}
	if r := rec.of(StepToolResult); len(r) != 1 || r[0].Result != "alpha beta gamma" {
		t.Errorf("tool result %+v", r)
	}
}

// Attachments on the final user message reach the model as parts.
func TestReactSendsAttachments(t *testing.T) {
	m, p := newModel(mock.Step{Text: "a cat"})
	req := ask("what is this?")
	req.Messages[0].Parts = []margo.Part{{Kind: margo.PartImage, MimeType: "image/png", Data: []byte("PNG")}}
	if err := (ReactRunner{}).Run(context.Background(), m, req, nil, nil, nil); err != nil {
		t.Fatalf("Run: %v", err)
	}
	sent := p.Requests[0].Messages[0]
	var image bool
	for _, part := range sent.Parts {
		image = image || part.Kind == llm.PartImage
	}
	if sent.Role != llm.User || !image {
		t.Errorf("sent %+v, want the image part", sent)
	}
}

// A conversation that does not end with a user message is refused before any request.
func TestReactRefusesAConversationWithoutAPrompt(t *testing.T) {
	m, p := newModel()
	req := margo.Request{Model: "test", Messages: []margo.Message{{Role: margo.RoleAssistant, Content: "hi"}}}
	if err := (ReactRunner{}).Run(context.Background(), m, req, nil, nil, nil); err == nil {
		t.Fatal("no error")
	}
	if len(p.Requests) != 0 {
		t.Errorf("%d requests sent", len(p.Requests))
	}
}

// A provider error ends the run with StepError and the error.
func TestReactReportsAProviderError(t *testing.T) {
	m, _ := newModel(mock.Step{Error: "overloaded"})
	var rec recorder
	err := (ReactRunner{}).Run(context.Background(), m, ask("go"), nil, nil, rec.emit)
	if err == nil || !strings.Contains(err.Error(), "overloaded") {
		t.Fatalf("err = %v", err)
	}
	if e := rec.of(StepError); len(e) != 1 || len(rec.of(StepDone)) != 0 {
		t.Errorf("events %v", kindsOf(rec.all()))
	}
}

// A large tool result reaches the model whole: gilda's 32 KB default would have cut a
// 256 KB web_fetch page to an eighth.
func TestReactSendsLargeToolResultsWhole(t *testing.T) {
	page := strings.Repeat("x", 300<<10)
	big := fnTool("big", func(context.Context) (string, error) { return page, nil })
	m, p := newModel(mock.Step{Calls: []mock.Call{callOf("big", `{}`)}}, mock.Step{Text: "ok"})
	if err := (ReactRunner{}).Run(context.Background(), m, ask("go"), []tool.Tool{big}, nil, nil); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if rs := toolResults(p, 1); len(rs) != 1 || len(rs[0].Content) != len(page) {
		t.Errorf("result reached the model at %d bytes, want %d", len(rs[0].Content), len(page))
	}
}

// With no output cap set, the request leaves the provider's default, as plain chat does; a
// set cap is sent.
func TestReactOutputCap(t *testing.T) {
	for _, tc := range []struct{ set, want int64 }{{0, 0}, {500, 500}} {
		m, p := newModel(mock.Step{Text: "ok"})
		req := ask("go")
		req.MaxTokens = int(tc.set)
		if err := (ReactRunner{}).Run(context.Background(), m, req, nil, nil, nil); err != nil {
			t.Fatalf("Run: %v", err)
		}
		if got := p.Requests[0].MaxTokens; got != tc.want {
			t.Errorf("MaxTokens %d sent %d, want %d", tc.set, got, tc.want)
		}
	}
}

// A run that hits the round-trip cap reports it without gilda's CLI flag advice.
func TestReactReportsTheTurnCap(t *testing.T) {
	var steps []mock.Step
	for range maxTurns {
		steps = append(steps, mock.Step{Calls: []mock.Call{callOf("echo", `{"value":"x"}`)}})
	}
	m, _ := newModel(steps...)
	err := (ReactRunner{}).Run(context.Background(), m, ask("loop"), []tool.Tool{echoTool()}, nil, nil)
	if err == nil || !strings.Contains(err.Error(), "20 tool round-trips") || strings.Contains(err.Error(), "--max-turns") {
		t.Errorf("err = %v", err)
	}
}

// Text and reasoning written after a tool call start a new paragraph, but only when the
// model wrote that kind before the call: the first text of a kind gets no leading break.
func TestTextAfterAToolCallStartsAParagraph(t *testing.T) {
	m, _ := newModel(
		mock.Step{Reasoning: "need the echo", Calls: []mock.Call{callOf("echo", `{"value":"hi"}`)}},
		mock.Step{Reasoning: "got it", Text: "Done."},
	)
	var rec recorder
	if err := (ReactRunner{}).Run(context.Background(), m, ask("go"), []tool.Tool{echoTool()}, nil, rec.emit); err != nil {
		t.Fatalf("Run: %v", err)
	}
	var thinking strings.Builder
	for _, ev := range rec.of(StepThinking) {
		thinking.WriteString(ev.Text)
	}
	if got := thinking.String(); got != "need the echo\n\ngot it" {
		t.Errorf("thinking %q", got)
	}
	if got := rec.text(); got != "Done." {
		t.Errorf("text %q, want no leading break", got)
	}
}

// The same holds for a stage whose text shows as thinking, such as the workflow's drafter.
func TestDrafterTextAfterAToolCallStartsAParagraph(t *testing.T) {
	m, _ := newModel(
		mock.Step{Text: "I will fetch it.", Calls: []mock.Call{callOf("echo", `{"value":"fact"}`)}},
		mock.Step{Text: "the draft"},
		mock.Step{Text: "the critique"},
		mock.Step{Text: "the final"},
	)
	var rec recorder
	if err := (WorkflowRunner{}).Run(context.Background(), m, ask("write"), []tool.Tool{echoTool()}, nil, rec.emit); err != nil {
		t.Fatalf("Run: %v", err)
	}
	var thinking strings.Builder
	for _, ev := range rec.of(StepThinking) {
		thinking.WriteString(ev.Text)
	}
	if got := thinking.String(); !strings.HasPrefix(got, "Draft:\nI will fetch it.\n\nthe draft") {
		t.Errorf("thinking %q", got)
	}
}
