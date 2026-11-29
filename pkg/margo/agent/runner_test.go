package agent

import (
	"context"
	"strings"
	"sync"
	"testing"

	"github.com/shakfu/gilda/llm"
	"github.com/shakfu/gilda/llm/mock"
	"github.com/shakfu/gilda/tool"

	"github.com/shakfu/margo/pkg/margo"
)

func TestLookupRunnerKnown(t *testing.T) {
	r, err := LookupRunner(RunnerReact)
	if err != nil {
		t.Fatalf("LookupRunner(%q): %v", RunnerReact, err)
	}
	if _, ok := r.(ReactRunner); !ok {
		t.Errorf("expected ReactRunner, got %T", r)
	}
}

// TestLookupRunnerPlan guards the §9.5 plan-execute registration.
// /agent-plan in the slash parser routes runnerType="plan", which
// has to resolve to PlanExecuteRunner.
func TestLookupRunnerPlan(t *testing.T) {
	r, err := LookupRunner(RunnerPlan)
	if err != nil {
		t.Fatalf("LookupRunner(%q): %v", RunnerPlan, err)
	}
	if _, ok := r.(PlanExecuteRunner); !ok {
		t.Errorf("expected PlanExecuteRunner, got %T", r)
	}
}

// TestLookupRunnerWorkflow guards the §9.6 sequential-workflow
// registration. /agent-workflow routes runnerType="workflow".
func TestLookupRunnerWorkflow(t *testing.T) {
	r, err := LookupRunner(RunnerWorkflow)
	if err != nil {
		t.Fatalf("LookupRunner(%q): %v", RunnerWorkflow, err)
	}
	if _, ok := r.(WorkflowRunner); !ok {
		t.Errorf("expected WorkflowRunner, got %T", r)
	}
}

func TestLookupRunnerEmptyDefaultsToReact(t *testing.T) {
	// Empty name resolves to the default runner per the slash grammar
	// ("/agent <task>" with no type suffix means ReAct). Critical
	// because the front-end will sometimes get an unset string
	// before the slash parser fills it in.
	r, err := LookupRunner("")
	if err != nil {
		t.Fatalf("LookupRunner(\"\"): %v", err)
	}
	if _, ok := r.(ReactRunner); !ok {
		t.Errorf("empty name should resolve to ReactRunner, got %T", r)
	}
}

func TestLookupRunnerUnknown(t *testing.T) {
	_, err := LookupRunner("nope")
	if err == nil {
		t.Fatalf("LookupRunner(unknown) should error")
	}
	if !strings.Contains(err.Error(), "nope") {
		t.Errorf("error should name the bad type: %v", err)
	}
}

func TestAvailableRunnersIncludesReact(t *testing.T) {
	names := AvailableRunners()
	found := false
	for _, n := range names {
		if n == RunnerReact {
			found = true
			break
		}
	}
	if !found {
		t.Errorf("AvailableRunners() should include %q, got %v", RunnerReact, names)
	}
}

// fakeRunner records that it was invoked. Used to confirm the registry
// resolves names to the right factory.
type fakeRunner struct {
	mu     sync.Mutex
	called bool
}

func (f *fakeRunner) Run(context.Context, Model, margo.Request, []tool.Tool, PermissionGate, func(StepEvent)) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.called = true
	return nil
}

func TestRegisterRunnerAndDispatch(t *testing.T) {
	f := &fakeRunner{}
	RegisterRunner("fake", func() Runner { return f })

	if err := RunByType(context.Background(), "fake", nil, margo.Request{}, nil, nil, nil); err != nil {
		t.Fatalf("RunByType: %v", err)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if !f.called {
		t.Errorf("fake runner should have been invoked by the registry")
	}
}

func TestRegisterRunnerRejectsEmptyName(t *testing.T) {
	defer func() {
		if recover() == nil {
			t.Errorf("RegisterRunner(\"\") should panic")
		}
	}()
	RegisterRunner("", func() Runner { return ReactRunner{} })
}

func TestRegisterRunnerRejectsNilFactory(t *testing.T) {
	defer func() {
		if recover() == nil {
			t.Errorf("RegisterRunner with nil factory should panic")
		}
	}()
	RegisterRunner("nilfactory", nil)
}

// RunByType("react") runs the tool loop end to end.
func TestRunByTypeReactSmoke(t *testing.T) {
	m, _ := newModel(mock.Step{Calls: []mock.Call{callOf("echo", `{"value":"hi"}`)}}, mock.Step{Text: "done"})
	var rec recorder
	if err := RunByType(context.Background(), RunnerReact, m, ask("echo hi"), []tool.Tool{echoTool()}, nil, rec.emit); err != nil {
		t.Fatalf("RunByType: %v", err)
	}
	if want := []StepKind{StepToolCall, StepToolResult, StepText, StepDone}; !inOrder(kindsOf(rec.all()), want) {
		t.Errorf("events %v, want subsequence %v", kindsOf(rec.all()), want)
	}
}

var _ Runner = ReactRunner{}

// A nil emit is replaced by a no-op.
func TestRunByTypeNilEmitTolerated(t *testing.T) {
	m, _ := newModel(mock.Step{Text: "ok"})
	if err := RunByType(context.Background(), RunnerReact, m, ask("ping"), nil, nil, nil); err != nil {
		t.Errorf("RunByType with nil emit: %v", err)
	}
}

// runUsage drives a two-call run (tool call, then answer) where each call reports the
// given usage, and returns StepDone's usage.
func runUsage(t *testing.T, first, second llm.Usage) *margo.Usage {
	t.Helper()
	m, _ := newModel(
		mock.Step{Calls: []mock.Call{callOf("echo", `{"value":"hi"}`)}, Usage: first},
		mock.Step{Text: "done", Usage: second},
	)
	var rec recorder
	if err := (ReactRunner{}).Run(context.Background(), m, ask("echo hi"), []tool.Tool{echoTool()}, nil, rec.emit); err != nil {
		t.Fatalf("Run: %v", err)
	}
	done := rec.of(StepDone)
	if len(done) != 1 || done[0].Usage == nil {
		t.Fatal("StepDone carried no usage")
	}
	return done[0].Usage
}

// An agent run is billed for every model call, not just the last one.
func TestAgentUsageSumsModelCalls(t *testing.T) {
	got := runUsage(t,
		llm.Usage{Input: 100, Output: 10, CacheWrite: 90, Cost: llm.Float(0.001)},
		llm.Usage{Input: 130, Output: 20, CacheRead: 90, Cost: llm.Float(0.002)},
	)
	if got.InputTokens != 230 || got.OutputTokens != 30 {
		t.Errorf("tokens = %d in / %d out, want 230 / 30", got.InputTokens, got.OutputTokens)
	}
	if got.CacheReadTokens != 90 || got.CacheWriteTokens != 90 {
		t.Errorf("cache tokens = %d read / %d write, want 90 / 90", got.CacheReadTokens, got.CacheWriteTokens)
	}
	if got.Cost == nil || *got.Cost < 0.003-1e-12 || *got.Cost > 0.003+1e-12 {
		t.Errorf("cost = %v, want 0.003", got.Cost)
	}
}

// A partial sum would present an under-count as the bill, so the cost is left unset.
func TestAgentUsageCostUnknownIfAnyCallUnreported(t *testing.T) {
	got := runUsage(t, llm.Usage{Input: 100, Output: 10, Cost: llm.Float(0.001)}, llm.Usage{Input: 130, Output: 20})
	if got.InputTokens != 230 || got.OutputTokens != 30 {
		t.Errorf("tokens = %d in / %d out, want 230 / 30", got.InputTokens, got.OutputTokens)
	}
	if got.Cost != nil {
		t.Errorf("cost = %v, want nil", *got.Cost)
	}
}

// Reasoning reaches the UI as StepThinking, before that call's tool call.
func TestAgentEmitsThinking(t *testing.T) {
	m, _ := newModel(mock.Step{Reasoning: "need the echo", Calls: []mock.Call{callOf("echo", `{"value":"hi"}`)}}, mock.Step{Text: "done"})
	var rec recorder
	if err := (ReactRunner{}).Run(context.Background(), m, ask("go"), []tool.Tool{echoTool()}, nil, rec.emit); err != nil {
		t.Fatalf("Run: %v", err)
	}
	var thinking strings.Builder
	for _, ev := range rec.of(StepThinking) {
		thinking.WriteString(ev.Text)
	}
	if thinking.String() != "need the echo" {
		t.Errorf("thinking = %q", thinking.String())
	}
	if !inOrder(kindsOf(rec.all()), []StepKind{StepThinking, StepToolCall}) {
		t.Errorf("want thinking before the tool call, got %v", kindsOf(rec.all()))
	}
}
