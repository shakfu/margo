package agent

import (
	"context"
	"strings"
	"testing"

	"github.com/shakfu/gilda/llm"
	"github.com/shakfu/gilda/llm/mock"
	"github.com/shakfu/gilda/tool"
)

// systemOf is the system prompt of request i.
func systemOf(p *mock.Provider, i int) string { return p.Requests[i].System }

// The planner's plan is executed step by step, the replanner sees each result, and its
// plain answer closes the run. Every model call is billed.
func TestPlanExecuteRunsThePlan(t *testing.T) {
	u := llm.Usage{Input: 100, Output: 10, Cost: llm.Float(0.001)}
	m, p := newModel(
		mock.Step{Text: "Here is the plan:\n1. echo a\n2) echo b", Usage: u},
		mock.Step{Calls: []mock.Call{callOf("echo", `{"value":"a"}`)}, Usage: u},
		mock.Step{Text: "did a", Usage: u},
		mock.Step{Text: "NEXT STEPS\n1. echo b", Usage: u},
		mock.Step{Text: "did b", Usage: u},
		mock.Step{Text: "Both done.", Usage: u},
	)
	var rec recorder
	if err := (PlanExecuteRunner{}).Run(context.Background(), m, ask("echo a then b"), []tool.Tool{echoTool()}, nil, rec.emit); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if len(p.Requests) != 6 {
		t.Fatalf("%d requests, want 6", len(p.Requests))
	}
	roles := []string{"planner", "executor", "executor", "replanner", "executor", "replanner"}
	for i, role := range roles {
		if !strings.Contains(systemOf(p, i), "You are the "+role) {
			t.Errorf("request %d is not the %s's", i, role)
		}
	}
	// The planner and replanner get no tools, but are told the executor's.
	for _, i := range []int{0, 3, 5} {
		if len(p.Requests[i].Tools) != 0 || !strings.Contains(systemOf(p, i), "- echo: Echoes its input back") {
			t.Errorf("request %d: tools %+v, system %q", i, p.Requests[i].Tools, systemOf(p, i))
		}
	}
	if tools := p.Requests[1].Tools; len(tools) != 1 || tools[0].Name != "echo" {
		t.Errorf("executor tools %+v", tools)
	}
	// The second step extends the executor's history; the replanner sees both results.
	if got := len(p.Requests[4].Messages); got != 5 {
		t.Errorf("second step sent %d messages, want 5", got)
	}
	if txt := partsText(p.Requests[4].Messages[4]); !strings.Contains(txt, "echo b") {
		t.Errorf("second step prompt %q", txt)
	}
	last := p.Requests[5].Messages[len(p.Requests[5].Messages)-1]
	// The replanner sees each step's tool results as well as the executor's reports.
	if txt := partsText(last); !strings.Contains(txt, "<report>\ndid a\n</report>") || !strings.Contains(txt, "did b") || !strings.Contains(txt, "<tool_result tool=\"echo\">\na\n</tool_result>") {
		t.Errorf("replanner prompt %q lacks the step results", txt)
	}
	// Only the final answer is the reply; the plans and step reports are thinking.
	if got := rec.text(); got != "Both done." {
		t.Errorf("text %q, want only the final answer", got)
	}
	var thinking strings.Builder
	for _, ev := range rec.of(StepThinking) {
		thinking.WriteString(ev.Text)
	}
	for _, want := range []string{"1. echo a\n2. echo b", "Next steps:\n1. echo b", "did a", "did b"} {
		if !strings.Contains(thinking.String(), want) {
			t.Errorf("thinking %q lacks %q", thinking.String(), want)
		}
	}
	if strings.Contains(thinking.String(), "Here is the plan") || strings.Contains(thinking.String(), nextSteps) {
		t.Errorf("planner or replanner protocol text was shown: %q", thinking.String())
	}
	done := rec.of(StepDone)
	if len(done) != 1 || done[0].Usage.InputTokens != 600 || done[0].Usage.Cost == nil || *done[0].Usage.Cost < 0.006-1e-12 {
		t.Errorf("done %+v", done)
	}
}

// A planner that replies without a numbered plan gets one step: the request itself.
func TestPlanExecuteWithoutAPlan(t *testing.T) {
	m, p := newModel(
		mock.Step{Text: "no plan needed"},
		mock.Step{Text: "hello"},
		mock.Step{Text: "Hello!"},
	)
	var rec recorder
	if err := (PlanExecuteRunner{}).Run(context.Background(), m, ask("say hi"), nil, nil, rec.emit); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if len(p.Requests) != 3 {
		t.Fatalf("%d requests, want 3", len(p.Requests))
	}
	if txt := partsText(p.Requests[1].Messages[0]); !strings.Contains(txt, "Answer the user's request.") {
		t.Errorf("executor prompt %q", txt)
	}
	if strings.Contains(rec.text(), "no plan needed") {
		t.Errorf("the planner's text reached the user: %q", rec.text())
	}
}

// The executor stops after planMaxIterations steps and says so.
func TestPlanExecuteStopsAtTheCap(t *testing.T) {
	steps := []mock.Step{{Text: "1. again"}}
	for range planMaxIterations {
		steps = append(steps, mock.Step{Text: "did it"}, mock.Step{Text: nextSteps + "\n1. again"})
	}
	m, _ := newModel(steps...)
	var rec recorder
	if err := (PlanExecuteRunner{}).Run(context.Background(), m, ask("loop"), nil, nil, rec.emit); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if got := rec.text(); got != "did it\n\n(stopped after 10 steps with 1 left)" {
		t.Errorf("text %q, want the last report and the stop note", got)
	}
}

// A replanner that continues with no steps ends the run; the last report is the reply.
func TestPlanExecuteEmptyNextSteps(t *testing.T) {
	m, _ := newModel(mock.Step{Text: "1. greet"}, mock.Step{Text: "Hello!"}, mock.Step{Text: nextSteps})
	var rec recorder
	if err := (PlanExecuteRunner{}).Run(context.Background(), m, ask("say hi"), nil, nil, rec.emit); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if got := rec.text(); got != "Hello!" {
		t.Errorf("text %q", got)
	}
}

func TestParseSteps(t *testing.T) {
	got := parseSteps("Plan:\n1. fetch the page\n  2) read it \nnot a step\n10. done")
	want := []string{"fetch the page", "read it", "done"}
	if strings.Join(got, "|") != strings.Join(want, "|") {
		t.Errorf("parseSteps = %q, want %q", got, want)
	}
}

func partsText(m llm.Message) string {
	b := m.Text
	for _, p := range m.Parts {
		b += p.Text
	}
	return b
}
