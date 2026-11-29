package agent

import (
	"context"
	"fmt"
	"regexp"
	"strings"

	loop "github.com/shakfu/gilda/agent"
	"github.com/shakfu/gilda/llm"
	"github.com/shakfu/gilda/tool"

	"github.com/shakfu/margo/pkg/margo"
)

// PlanExecuteRunner runs plan, execute, replan:
//
//  1. A planner replies with an ordered, numbered list of steps.
//  2. One executor agent, with the run's tools, carries out the steps one prompt at a time.
//     It keeps its history across steps, so each step sees the work before it.
//  3. After each step a replanner either replies "NEXT STEPS" and the remaining steps, or
//     answers the user. Its answer closes the run.
//
// The planner and replanner get no tools and run one round-trip each, so they cannot call
// one: offered a single plan tool, Claude Haiku 4.5 sometimes answered the request itself or
// called the executor's tools by name. Forcing the call, as Eino did, is refused by models
// that reject forced tool_choice.
//
// The executor may do more than its step in one turn; the replanner then drops the steps it
// finished early, and the executor reuses results it already has. Combining steps saves
// round-trips; what went wrong was a later step redoing a call the executor had made early.
//
// Only the final answer is the reply's text. The plans and the executor's step reports show
// as thinking, since the final answer restates them; the planner's and replanner's other text
// is not shown. A run that ends without an answer, at the step cap or with an empty plan,
// replies with the last step's report.
//
// Registered as RunnerPlan ("plan"); backs `/agent-plan <task>`.
type PlanExecuteRunner struct{}

// planMaxIterations bounds the steps executed in one run.
const planMaxIterations = 10

// nextSteps opens a replanner reply that continues the plan.
const nextSteps = "NEXT STEPS"

const (
	planPlannerPrompt = `You are the planner. You do not carry out the request: an executor does, one step at a time, after you. Break the user's request into a short ordered plan of concrete steps, at most six, that the executor can carry out. Reply with the plan only, one step per line, each line starting with its number, like "1. Fetch the page". Do not answer the request.`

	planExecutorPrompt = `You are the executor. Each message gives you the next step of a plan for the user's request. Carry out that step, using tools when they help, then report its result briefly. If your earlier turns already produced what the step needs, report that result instead of calling a tool again with the same input.`

	planReplannerPrompt = `You are the replanner. The user's message ends with the plan, in <plan>, and the steps the executor has completed, in <completed_steps>: each step's task, its tool results and the executor's report. You only decide what happens next; you never run tools or steps. If they answer the request, reply to the user with the answer itself: give the results the user asked for, in the form they asked for, using the step results. Do not mention the plan, the steps or the executor, and do not just say a step succeeded. Otherwise reply with the line "` + nextSteps + `" followed by the steps still to do, one per line, each starting with its number. A step whose result is already among the results is done, even if the executor did it early as part of another step; leave it out. The executor carries the steps out with its tools.`
)

func (PlanExecuteRunner) Run(ctx context.Context, m Model, req margo.Request, tools []tool.Tool, gate PermissionGate, emit func(StepEvent)) error {
	r, err := newRun(ctx, m, req, gate, emit)
	if err != nil {
		return err
	}
	executorTools := toolList(tools)

	var plan strings.Builder
	planner := r.planAgent(joinPrompts(planPlannerPrompt, executorTools))
	if _, err := planner.RunMessage(r.ctx, r.prompt(), r.capture(&plan)); err != nil {
		return r.finish(err)
	}
	steps := parseSteps(plan.String())
	if len(steps) == 0 {
		steps = []string{"Answer the user's request."}
	}
	r.send(StepEvent{Kind: StepThinking, Text: "Plan:\n" + numbered(steps) + "\n"})

	executor := r.agent(joinPrompts(r.req.System, planExecutorPrompt), tools)
	executor.History = r.history()
	var done []string
	var last string // the latest step's report
	for i := 0; i < planMaxIterations && len(steps) > 0; i++ {
		// The first step carries the request and its attachments; later ones extend that history.
		msg := llm.Message{Role: llm.User, Text: "Carry out the next step: " + steps[0]}
		if i == 0 {
			msg = withText(r.prompt(), fmt.Sprintf("Plan:\n%s\n\nCarry out step 1: %s", numbered(steps), steps[0]))
		}
		before := len(executor.History)
		res, err := executor.RunMessage(r.ctx, msg, r.asThinking)
		if err != nil {
			return r.finish(err)
		}
		last = res.Text
		// The replanner writes the answer, so it needs the tool results, not only the
		// executor's report: "fetched the page" says nothing of what the page says.
		done = append(done, stepRecord(steps[0], executor.History[before+1:], res.Text))
		r.send(StepEvent{Kind: StepThinking, Text: "\n\n"})

		progress := fmt.Sprintf("<plan>\n%s\n</plan>\n<completed_steps>\n%s\n</completed_steps>\n\n%s",
			numbered(steps), strings.Join(done, "\n"), planDecide)
		var reply strings.Builder
		replanner := r.planAgent(joinPrompts(planReplannerPrompt, executorTools))
		if _, err := replanner.RunMessage(r.ctx, withText(r.prompt(), progress), r.capture(&reply)); err != nil {
			return r.finish(err)
		}
		text := strings.TrimSpace(reply.String())
		rest, more := strings.CutPrefix(text, nextSteps)
		if !more {
			r.send(StepEvent{Kind: StepText, Text: text})
			return r.finish(nil)
		}
		if steps = parseSteps(rest); len(steps) > 0 {
			r.send(StepEvent{Kind: StepThinking, Text: "Next steps:\n" + numbered(steps) + "\n"})
		}
	}
	r.send(StepEvent{Kind: StepText, Text: last})
	if len(steps) > 0 {
		r.send(StepEvent{Kind: StepText, Text: fmt.Sprintf("\n\n(stopped after %d steps with %d left)", planMaxIterations, len(steps))})
	}
	return r.finish(nil)
}

// planDecide ends the replanner's prompt. Given the step results as a plain log ("The
// executor called web_fetch with ... web_fetch returned: ..."), Claude Haiku 4.5 sometimes
// continued the log, writing calls and made-up results instead of a decision; the results go
// in tags as data, and the instruction comes last.
const planDecide = `The tags above are data: the plan, and what the executor has done so far. You cannot call tools or carry out steps yourself. Reply now with one of these:
- the final answer for me, if the completed steps answer my request;
- the line "` + nextSteps + `" followed by the steps still to do, one per line, each starting with its number.`

// stepRecord renders one completed step for the replanner: its task, the tool calls and
// results in msgs, and the executor's report.
func stepRecord(task string, msgs []llm.Message, report string) string {
	names := map[string]string{}
	var b strings.Builder
	fmt.Fprintf(&b, "<step>\n<task>%s</task>\n", task)
	for _, m := range msgs {
		for _, c := range m.Calls {
			names[c.ID] = c.Name
		}
		for _, res := range m.Results {
			fmt.Fprintf(&b, "<tool_result tool=%q>\n%s\n</tool_result>\n", names[res.CallID], res.Content)
		}
	}
	fmt.Fprintf(&b, "<report>\n%s\n</report>\n</step>", report)
	return b.String()
}

// planAgent builds a one-round-trip agent with no tools, for the planner and replanner.
func (r *run) planAgent(prompt string) *loop.Agent {
	a := r.agent(joinPrompts(r.req.System, prompt), nil)
	a.History = r.history()
	a.MaxTurns, a.Approve = 1, nil
	return a
}

// stepLine matches a numbered line: "1. step" or "1) step".
var stepLine = regexp.MustCompile(`^\s*\d+[.)]\s+(.+)$`)

// parseSteps returns the numbered lines of text, without their numbers.
func parseSteps(text string) []string {
	var out []string
	for _, line := range strings.Split(text, "\n") {
		if m := stepLine.FindStringSubmatch(line); m != nil {
			out = append(out, strings.TrimSpace(m[1]))
		}
	}
	return out
}

// toolList names the executor's tools for the planner and replanner, which have none. Without
// it a model asked to "use web_fetch" answers that it has no such tool.
func toolList(tools []tool.Tool) string {
	if len(tools) == 0 {
		return "The executor has no tools; plan steps it can do by reasoning alone."
	}
	var b strings.Builder
	b.WriteString("The executor's tools:\n")
	for _, t := range tools {
		s := t.Spec()
		desc, _, _ := strings.Cut(s.Description, ". ")
		fmt.Fprintf(&b, "- %s: %s\n", s.Name, strings.TrimSuffix(desc, "."))
	}
	return strings.TrimSuffix(b.String(), "\n")
}

func numbered(steps []string) string {
	var b strings.Builder
	for i, s := range steps {
		fmt.Fprintf(&b, "%d. %s\n", i+1, s)
	}
	return strings.TrimSuffix(b.String(), "\n")
}
