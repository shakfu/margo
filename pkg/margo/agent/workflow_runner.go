package agent

import (
	"context"
	"fmt"
	"strings"

	loop "github.com/shakfu/gilda/agent"
	"github.com/shakfu/gilda/llm"
	"github.com/shakfu/gilda/tool"

	"github.com/shakfu/margo/pkg/margo"
)

// WorkflowRunner runs a fixed three-stage pipeline: drafter, critic, refiner. Each stage is
// its own gilda agent with its own system prompt. Only the drafter gets tools.
//
// A later stage gets the earlier stages' output as text in its prompt, not as their
// transcript: the drafter's tool calls and results, its draft, and the critique. The draft
// and critique show as thinking; the refiner's version is the reply's text. A stage's
// reasoning payload is tied to the system prompt it was produced under, and replaying it
// under another invalidates it.
//
// Registered as RunnerWorkflow ("workflow"); backs `/agent-workflow <task>`.
type WorkflowRunner struct{}

const (
	workflowDrafterPrompt = `You are the **drafter** in a three-stage writing pipeline. Produce a thorough initial response to the user's request — focus on substance and completeness rather than polish. The next stages will critique and refine your draft, so leave room for that work: don't apologise for being unfinished, just write directly. If tools are available and relevant, use them to ground the draft in real information.`

	workflowCriticPrompt = `You are the **critic** in a three-stage writing pipeline. The user's message ends with the drafter's initial response, under "Draft:". Review it for: clarity, accuracy, completeness, structure, and tone. Output a concise bulleted critique (3-7 points), starting with the first bullet: no title or heading, since the critique is already labelled. Do not rewrite the draft. Do not call tools — your job is judgement, not research. If the draft is genuinely strong, say so plainly rather than inventing nitpicks.`

	workflowRefinerPrompt = `You are the **refiner** in a three-stage writing pipeline. The user's message contains: (1) the original request, (2) the drafter's initial response, under "Draft:", (3) the critic's review, under "Critique:". Produce the **final** polished response that incorporates the critic's feedback. Output only the polished result — no preamble explaining what you changed.`
)

func (WorkflowRunner) Run(ctx context.Context, m Model, req margo.Request, tools []tool.Tool, gate PermissionGate, emit func(StepEvent)) error {
	r, err := newRun(ctx, m, req, gate, emit)
	if err != nil {
		return err
	}
	stage := func(prompt string, tools []tool.Tool, extra string, on func(loop.Event)) (*loop.Agent, string, error) {
		a := r.agent(joinPrompts(r.req.System, prompt), tools)
		a.History = r.history()
		msg := r.prompt()
		if extra != "" {
			msg = withText(msg, extra)
		}
		res, err := a.RunMessage(r.ctx, msg, on)
		return a, res.Text, err
	}
	// The draft and critique show as thinking: the refiner's version, the reply, restates them.
	r.send(StepEvent{Kind: StepThinking, Text: "Draft:\n"})
	drafter, draft, err := stage(workflowDrafterPrompt, tools, "", r.asThinking)
	if err != nil {
		return r.finish(err)
	}
	// The turns the drafter added after the prompt: its tool calls and their results.
	draft = toolLog("drafter", drafter.History[len(r.req.Messages):]) + "Draft:\n\n" + draft
	r.send(StepEvent{Kind: StepThinking, Text: "\n\nCritique:\n"})
	_, critique, err := stage(workflowCriticPrompt, nil, draft, r.asThinking)
	if err != nil {
		return r.finish(err)
	}
	_, _, err = stage(workflowRefinerPrompt, nil, draft+"\n\nCritique:\n\n"+critique, r.forward)
	return r.finish(err)
}

// toolLog renders the tool calls and results in msgs, made by who, as text for a later stage,
// or "" when there are none.
func toolLog(who string, msgs []llm.Message) string {
	names := map[string]string{}
	var b strings.Builder
	for _, m := range msgs {
		for _, c := range m.Calls {
			names[c.ID] = c.Name
			fmt.Fprintf(&b, "The %s called %s with %s.\n", who, c.Name, c.Arguments)
		}
		for _, res := range m.Results {
			fmt.Fprintf(&b, "%s returned:\n%s\n\n", names[res.CallID], res.Content)
		}
	}
	if b.Len() == 0 {
		return ""
	}
	return "Tool calls the " + who + " made:\n\n" + b.String() + "\n"
}
