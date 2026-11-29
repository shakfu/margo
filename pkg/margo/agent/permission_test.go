package agent

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/shakfu/gilda/llm/mock"
	"github.com/shakfu/gilda/tool"
)

// The gate is asked before a tool not in ReadOnlyTools, and its decision decides whether
// the tool runs. A denial goes back to the model, so neither case aborts the run.
func TestPermissionGateApprovesAndDenies(t *testing.T) {
	for _, approve := range []bool{true, false} {
		var ran, asked atomic.Int32
		doer := fnTool("writes_state", func(context.Context) (string, error) { ran.Add(1); return "ok", nil })
		gate := func(_ context.Context, name, _ string) (bool, error) {
			asked.Add(1)
			if name != "writes_state" {
				t.Errorf("gate asked about %q", name)
			}
			return approve, nil
		}
		m, _ := newModel(mock.Step{Calls: []mock.Call{callOf("writes_state", `{}`)}}, mock.Step{Text: "done"})
		if err := (ReactRunner{}).Run(context.Background(), m, ask("go"), []tool.Tool{doer}, gate, nil); err != nil {
			t.Fatalf("approve %v: run aborted: %v", approve, err)
		}
		want := int32(0)
		if approve {
			want = 1
		}
		if asked.Load() != 1 || ran.Load() != want {
			t.Errorf("approve %v: asked %d, ran %d", approve, asked.Load(), ran.Load())
		}
	}
}

// A tool in ReadOnlyTools never reaches the gate.
func TestPermissionGateSkipsReadOnlyTools(t *testing.T) {
	if !ReadOnlyTools["current_time"] {
		t.Fatal("test assumes current_time is read-only")
	}
	var asked atomic.Int32
	gate := func(context.Context, string, string) (bool, error) { asked.Add(1); return false, nil }
	m, _ := newModel(mock.Step{Calls: []mock.Call{callOf("current_time", `{}`)}}, mock.Step{Text: "done"})
	if err := (ReactRunner{}).Run(context.Background(), m, ask("what time?"), []tool.Tool{CurrentTimeTool()}, gate, nil); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if asked.Load() != 0 {
		t.Errorf("read-only tool reached the gate %d times", asked.Load())
	}
}

// The gate sees a tool's display name, which is what the UI and permission grants use.
func TestPermissionGateSeesTheDisplayName(t *testing.T) {
	var asked string
	gate := func(_ context.Context, name, _ string) (bool, error) { asked = name; return true, nil }
	named := displayed{fnTool("mcp__fs__read", func(context.Context) (string, error) { return "ok", nil }), "mcp:fs:read"}
	m, _ := newModel(mock.Step{Calls: []mock.Call{callOf("mcp__fs__read", `{}`)}}, mock.Step{Text: "done"})
	var rec recorder
	if err := (ReactRunner{}).Run(context.Background(), m, ask("go"), []tool.Tool{named}, gate, rec.emit); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if asked != "mcp:fs:read" {
		t.Errorf("gate asked about %q", asked)
	}
	for _, ev := range append(rec.of(StepToolCall), rec.of(StepToolResult)...) {
		if ev.Name != "mcp:fs:read" {
			t.Errorf("%s named %q", ev.Kind, ev.Name)
		}
	}
}

type displayed struct {
	tool.Tool
	name string
}

func (d displayed) DisplayName() string { return d.name }

// A gate blocked on the user returns when the run is cancelled.
func TestPermissionGateRespectsContextCancellation(t *testing.T) {
	doer := fnTool("writes_state", func(context.Context) (string, error) { return "ok", nil })
	m, _ := newModel(mock.Step{Calls: []mock.Call{callOf("writes_state", `{}`)}})
	ctx, cancel := context.WithCancel(context.Background())
	entered := make(chan struct{})
	gate := func(gctx context.Context, _, _ string) (bool, error) {
		close(entered)
		<-gctx.Done()
		return false, gctx.Err()
	}
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		_ = (ReactRunner{}).Run(ctx, m, ask("go"), []tool.Tool{doer}, gate, nil)
	}()
	<-entered
	cancel()
	wg.Wait()
}

// A denied or failing call reaches the model as an error result, the run goes on to the
// model's next turn, and the UI's result is flagged.
func TestToolFailureReturnsToModel(t *testing.T) {
	writes := fnTool("writes", func(context.Context) (string, error) { return "wrote", nil })
	fails := fnTool("fails", func(context.Context) (string, error) { return "", errors.New("disk on fire") })
	broken := failing{fnTool("breaks", func(context.Context) (string, error) { return "", nil })}
	deny := func(context.Context, string, string) (bool, error) { return false, nil }

	cases := []struct {
		name string
		tool tool.Tool
		gate PermissionGate
		want string
	}{
		{"denied", writes, deny, "denied permission"},
		{"tool error", fails, nil, "disk on fire"},
		{"failed after partial output", broken, nil, "pipe broke"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			m, p := newModel(mock.Step{Calls: []mock.Call{callOf(tc.tool.Spec().Name, `{}`)}}, mock.Step{Text: "I could not do that."})
			var rec recorder
			if err := (ReactRunner{}).Run(context.Background(), m, ask("go"), []tool.Tool{tc.tool}, tc.gate, rec.emit); err != nil {
				t.Fatalf("run aborted: %v", err)
			}
			if len(rec.of(StepDone)) != 1 {
				t.Error("no StepDone")
			}
			r := rec.of(StepToolResult)
			if len(r) != 1 || !r[0].IsError || !strings.Contains(r[0].Result, tc.want) {
				t.Errorf("tool result %+v, want IsError with %q", r, tc.want)
			}
			if len(p.Requests) != 2 {
				t.Fatalf("%d requests, want 2", len(p.Requests))
			}
			if rs := toolResults(p, 1); len(rs) != 1 || !strings.Contains(rs[0].Content, tc.want) {
				t.Errorf("second request's results %+v", rs)
			}
		})
	}
}

// failing reports partial output and a failure, as web_fetch does when a body breaks off.
type failing struct{ tool.Tool }

func (failing) Run(context.Context, json.RawMessage) (tool.Result, error) {
	return tool.Result{Output: "ab\n\nError: pipe broke", Failed: true}, nil
}

// A normal result is not flagged.
func TestToolSuccessIsNotFlagged(t *testing.T) {
	writes := fnTool("writes", func(context.Context) (string, error) { return "wrote", nil })
	m, _ := newModel(mock.Step{Calls: []mock.Call{callOf("writes", `{}`)}}, mock.Step{Text: "done"})
	var rec recorder
	if err := (ReactRunner{}).Run(context.Background(), m, ask("go"), []tool.Tool{writes}, nil, rec.emit); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if r := rec.of(StepToolResult); len(r) != 1 || r[0].IsError || r[0].Result != "wrote" {
		t.Errorf("tool result %+v", r)
	}
}
