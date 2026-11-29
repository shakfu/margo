package agent

import (
	"context"
	"strings"
	"testing"

	"github.com/shakfu/gilda/llm/mock"
	"github.com/shakfu/gilda/tool"
)

// The drafter gets the tools; the critic sees the draft; the refiner sees both.
func TestWorkflowRunsThreeStages(t *testing.T) {
	m, p := newModel(
		mock.Step{Calls: []mock.Call{callOf("echo", `{"value":"fact"}`)}},
		mock.Step{Text: "the draft"},
		mock.Step{Text: "the critique"},
		mock.Step{Text: "the final"},
	)
	var rec recorder
	if err := (WorkflowRunner{}).Run(context.Background(), m, ask("write a haiku"), []tool.Tool{echoTool()}, nil, rec.emit); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if len(p.Requests) != 4 {
		t.Fatalf("%d requests, want 4", len(p.Requests))
	}
	if len(p.Requests[0].Tools) != 1 || len(p.Requests[2].Tools) != 0 || len(p.Requests[3].Tools) != 0 {
		t.Error("only the drafter should get tools")
	}
	// Later stages see the drafter's tool evidence, as Eino's sequential agent passed it.
	critic := partsText(p.Requests[2].Messages[0])
	for _, want := range []string{"write a haiku", "the draft", `echo with {"value":"fact"}`, "echo returned:\nfact"} {
		if !strings.Contains(critic, want) {
			t.Errorf("critic prompt %q lacks %q", critic, want)
		}
	}
	if !strings.Contains(systemOf(p, 2), "**critic**") {
		t.Error("request 2 is not the critic's")
	}
	refiner := partsText(p.Requests[3].Messages[0])
	for _, want := range []string{"the draft", "the critique", "echo returned"} {
		if !strings.Contains(refiner, want) {
			t.Errorf("refiner prompt %q lacks %q", refiner, want)
		}
	}
	// Only the refiner's version is the reply; the draft and critique are thinking.
	if got := rec.text(); got != "the final" {
		t.Errorf("text %q, want only the refiner's version", got)
	}
	var thinking strings.Builder
	for _, ev := range rec.of(StepThinking) {
		thinking.WriteString(ev.Text)
	}
	if got := thinking.String(); got != "Draft:\nthe draft\n\nCritique:\nthe critique" {
		t.Errorf("thinking %q", got)
	}
	// The drafter's tool call still shows as a card.
	if calls := rec.of(StepToolCall); len(calls) != 1 || calls[0].Name != "echo" {
		t.Errorf("tool calls %+v", calls)
	}
	if len(rec.of(StepDone)) != 1 {
		t.Error("no StepDone")
	}
}

// A cancel before the run starts returns its error without a request.
func TestWorkflowCancelled(t *testing.T) {
	m, p := newModel(mock.Step{Text: "x"})
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := (WorkflowRunner{}).Run(ctx, m, ask("go"), nil, nil, nil); err == nil {
		t.Fatal("no error")
	}
	if len(p.Requests) > 1 {
		t.Errorf("%d requests after cancel", len(p.Requests))
	}
}
