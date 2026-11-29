# Agents and Tools

This document covers margo's agent layer: how a run flows from the UI to gilda's agent loop, how to add a tool, and how to add a runner. The loop is [gilda](https://github.com/shakfu/gilda)'s `agent` package: it sends the conversation, runs the tools the model calls, and repeats until the model answers without a call. margo supplies the runners, the tool and runner registries, the permission gate, and the event bridge to the UI.

"Agent" here means the control loop: the code that picks tools, invokes them, and decides when the run ends. For how agents relate to personas, tools, workspaces and chats, see [`docs/concepts.md`](../concepts.md). For the persona and agent record types, see [`personas_and_agents.md`](personas_and_agents.md).

## Architecture overview

```
Svelte (stream.ts, MessageList.svelte)
   |  StreamAgent(id, provider, ..., toolNames, autoApprove, attachments, runnerType)
   v
app.go  App.StreamAgent ---- emits margo:stream:<id>:{chunk,done,error}
   |
   v
core.Session.StreamAgent     (pkg/margo/core/session.go)
   |  buildTools(names)        builtinTools + MCP tools (core/tools.go)
   |  permissions.gate(...)    PermissionBroker (core/permission.go)
   |  toMargoRequest(...)      history, attachments, options
   v
agent.RunByType(runnerType, model, req, tools, gate, emit)   (pkg/margo/agent/runner.go)
   |
   v
Runner.Run: newRun -> one or more gilda agents -> finish
   |          |                    |                |
   |          +- trim to budget    +- Approve: gate +- StepDone with summed usage,
   |          +- Model.Loop:       +- forward:         or StepError
   |             llm.Provider +       gilda event ->
   |             llm.Request          StepEvent
   v
StepEvent -> core.Event -> Wails payload -> stream.ts -> store/chats.ts
```

Four layers:

1. **Provider layer (`pkg/margo/providers`, gilda's `llm`).** gilda's adapters own the wire formats. `providers.Client` translates margo's types to `llm`'s. Its `Loop` method returns the `llm.Provider` and a `margo.Request` translated to an `llm.Request`, which is what a runner needs.

2. **Agent layer (`pkg/margo/agent`).** A `Runner` builds gilda agents from the translated request and maps their events to `StepEvent`s.

3. **Session layer (`pkg/margo/core`).** `Session.StreamAgent` resolves tool names, builds the permission gate, registers the run for cancellation, calls `agent.RunByType`, and converts `StepEvent` to `core.Event`. The desktop app, `margo-tui` and `margo-cli` all use it.

4. **Desktop surface (`app.go`, `frontend/`).** `App.StreamAgent` emits each `core.Event` on `margo:stream:<id>:chunk`. `frontend/src/lib/stream.ts` dispatches on `payload.kind`.

## Runners

A runner is one control-loop strategy. All three implement `agent.Runner` and share `newRun`, `agent`, `forward` and `finish` (`loop.go`).

| Type | Slash command | File | Shape | Tools |
| ---- | ------------- | ---- | ----- | ----- |
| `react` (default) | `/agent <task>` | `react_runner.go` | one gilda agent | all enabled |
| `plan` | `/agent-plan <task>` | `plan_runner.go` | planner, executor, replanner; at most 10 steps | executor only |
| `workflow` | `/agent-workflow <task>` | `workflow_runner.go` | drafter, critic, refiner in sequence | drafter only |

`RunByType` resolves the type through `runnerRegistry`. An empty type means `react`. An unknown type returns an error before any work starts.

`newRun` does the setup every runner needs:

- trims the history to the model's context window (`RewriteMargoForBudget`)
- translates the request through `Model.Loop` and checks it with `llm.Request.Check`
- refuses a conversation that does not end with a user message: that message is the prompt, with the turn's attachments as its parts, and the messages before it are the history
- stores the emitter in the context, so tools can call `PublishStep`

`run.agent(system, tools)` builds a gilda agent with the request's model, output cap (none when the request sets none), effort and sampling settings, the permission gate as `Approve`, and a 20 round-trip cap. `finish` emits one `StepDone`, or `StepError` for a failure other than a cancel.

**Plan.** The planner and replanner each run one round-trip with no tools, and are told the executor's tools. The planner replies with numbered steps (`parseSteps`); a reply without any falls back to one step, the request itself. The executor keeps its history across steps, and may do more than its step in one turn; that saves round-trips, since the replanner then drops the steps already done. The executor is told to reuse results already in its history rather than call a tool again with the same input. The replanner sees each step's report and its tool calls and results, since a report like "fetched the page" says nothing of what the page says. A replanner reply that starts with "NEXT STEPS" continues with the numbered steps after it; any other reply is the run's final answer, and the only text of the reply. The plans and the executor's step reports show as thinking, since the final answer restates them; the planner's and replanner's other text is not shown. A run that ends without an answer, at the step cap or with an empty plan, replies with the last step's report.

The plan is text rather than a tool call. Offered a single plan tool, Claude Haiku 4.5 sometimes answered the request itself or called the executor's tools by name, which failed the run. Eino forced the call with `tool_choice`, which Anthropic's newest models (Opus 5.5, Sonnet 5.5, Fable) reject.

**Workflow.** The draft and critique show as thinking, under "Draft:" and "Critique:"; the refiner's version is the reply's only text, since it restates them. The drafter's tool calls still show as cards. Each stage gets the conversation history and the user's prompt; the critic's and refiner's prompts end with the earlier stages' output as text: the drafter's tool calls and results, the draft, and the critique. A stage's reasoning payload is tied to the system prompt it was produced under, so later stages do not replay the drafter's transcript.

## Adding a tool

A tool is a gilda `tool.Tool`: a `Spec` with the name, description and JSON Schema the model sees, a `Label`, and `Run`. Build one from a `tool.Def`.

### 1. Define the tool

Put it in `pkg/margo/agent/tools_<name>.go`. `textTool` decodes the model's arguments into a struct and returns the function's string as the result. Write the schema with `object` and `prop`.

```go
// pkg/margo/agent/tools_readfile.go

func ReadFileTool() tool.Tool {
    type args struct {
        Path string `json:"path"`
    }
    return textTool(tool.Def{
        Name:        "read_file",
        Description: "Read a UTF-8 text file and return its contents. Use when the user asks about a specific file.",
        Schema:      object(map[string]any{"path": prop("string", "Absolute path to read")}, "path"),
    }, func(ctx context.Context, in args) (string, error) {
        b, err := os.ReadFile(in.Path)
        if err != nil {
            return "", err
        }
        return string(b), nil
    })
}
```

Tool names must match `^[a-zA-Z0-9_-]{1,64}$`, which is what Anthropic and OpenAI accept; `tool.New` refuses any other name. For a result the model should see as a failure without the call erroring, such as partial output, build the `tool.Def` with your own `Run` and return `tool.Result{Output: ..., Failed: true}`.

### 2. Register it

Add a constructor to `builtinTools` in `pkg/margo/core/tools.go`. The constructor takes the `*Session`, so a tool can read run-time state such as the active workspace's indexer. Stateless tools ignore it.

```go
// pkg/margo/core/tools.go, inside builtinTools
"read_file": func(*Session) tool.Tool { return agent.ReadFileTool() },
```

Tools that depend on an external binary register conditionally. `quarto_render` registers only when `agent.QuartoAvailable()` is true at start-up.

`Session.Tools` and `Session.ToolsMetadata` read the registry, so the frontend's tool picker shows the new name without further changes.

### 3. Set its permission policy

Decide both questions in `pkg/margo/agent/permission.go`:

- **Is it read-only?** A tool with no side effects outside the run goes in `ReadOnlyTools` and never prompts. Anything that touches the filesystem, network, shell or persistent state stays out.
- **Can one approval cover the next call?** If the risk is in the arguments rather than the tool's identity, add it to `NoAlwaysApproveTools`. The UI then offers no "Always", and a stored grant is ignored. `quarto_render` is listed because it writes, and can run, model-authored documents.

Do not add a write-capable tool to `ReadOnlyTools` to reduce prompts. The prompt is the trust boundary. "Always" already removes repeat prompts where that is safe.

margo's gate decides from `ReadOnlyTools` alone. The `ReadOnly`, `Paths` and `Hosts` fields of `tool.Def` describe the tool to gilda's own permission modes, which margo does not use; set them truthfully anyway.

### 4. Execution semantics

- **Context.** Honour `ctx`. On cancel, the run stops waiting for the tool at once, but the tool's goroutine keeps running until the tool itself checks `ctx` (`abortable` in `loop.go`).
- **Errors.** Return an error when the call fails. gilda sends it to the model as the call's result, so the model can retry or answer without the tool, and the UI shows the result in red (`Error: ...`). A denial returns a fixed message that asks the model not to retry.
- **Output cap.** One result reaches the model whole up to 512 KB (`toolOutputCap` in `loop.go`). Past that gilda keeps the first fifth and the last four fifths.
- **Side effects.** Tools run with full process privileges. Validate paths and URLs; the model chooses them.

### 5. Output while the tool runs, and structured side events

- **Output as it arrives.** Publish each chunk with `agent.PublishStep(ctx, StepEvent{Kind: StepToolStream, Name: ..., Text: chunk})` and return the whole text from `Run`. Add the name to `StreamingTools` so the tool picker marks it. `web_fetch` does this. The UI appends chunks to the open call (`appendStepStream` in `store/chats.ts`), and the `StepToolResult` that follows carries the whole output.
- **Structured events.** A tool can publish any `StepEvent` to send the UI more than its text result. `search_knowledge` publishes `StepRetrieve` with `RetrievalHit`s, which render as cards. The model still receives only the text result.

### 6. MCP tools

Tools from MCP servers are not in `builtinTools`. `buildTools` resolves names of the form `mcp:<server>:<tool>` against the MCP servers in scope for the request's workspace (`AgentRequest.WorkspaceID`) and wraps them with `mcp.AsTool`. The provider sees `mcp__<server>__<tool>` (`mcp.WireName`), since a colon is not allowed in a tool name. The tool's `DisplayName` returns the `mcp:` name, and the run maps calls back to it, so permission prompts, grants and step cards use the `mcp:` name. MCP tools are never read-only, so every call prompts until the user chooses "Always".

## Adding a runner

A new runner is a new arrangement of gilda agents. Use the existing pieces.

```go
// pkg/margo/agent/review_runner.go

type ReviewRunner struct{}

func (ReviewRunner) Run(ctx context.Context, m Model, req margo.Request, tools []tool.Tool, gate PermissionGate, emit func(StepEvent)) error {
    r, err := newRun(ctx, m, req, gate, emit)
    if err != nil {
        return err
    }
    a := r.agent(joinPrompts(r.req.System, reviewPrompt), tools)
    a.History = r.history()
    _, err = a.RunMessage(r.ctx, r.prompt(), r.forward)
    return r.finish(err)
}
```

Then:

1. Add a `RunnerType` constant and an entry in `runnerRegistry` (`runner.go`), or call `RegisterRunner` from `init()`.
2. Add `/agent-<type>` to `SLASH_COMMANDS` in `frontend/src/lib/slash.ts` for autocomplete. The parser already routes any `/agent-<type>`.

Rules:

- Always start with `newRun`. It trims the history, translates the request and installs the emitter in the context.
- Build every agent with `run.agent`. It wires the permission gate, the cancel wrapper and the model's settings; an agent built directly skips the permission prompt.
- Pass every agent's events through `r.forward` or `r.capture`, and use `r.ctx`. Both meter usage; an agent whose events go elsewhere is not billed.
- Always finish with `r.finish`. It emits `StepDone` with the summed usage and handles cancellation.
- Pass `nil` tools for a stage that must not call tools.
- If a run is only the ReAct loop with a different prompt or tool set, do not add a runner. Have the caller pass a different request and tools.

## Step-event protocol

`agent.StepEvent` (`stream.go`) is the contract between runners and front-ends.

| Kind | Meaning | UI rendering |
| ---- | ------- | ------------ |
| `text` | Assistant text delta, from any model call in the run. | Appended to the assistant bubble. |
| `thinking` | Reasoning delta, for providers that report it. | Appended to the collapsible thinking block. |
| `tool_call` | The model called `Name` with `Arguments`. | New step card: `-> name(args)`. |
| `tool_stream` | A chunk a tool published while running. | Appended to the open card. |
| `tool_retrieve` | Structured hits published by a tool. | Hit cards on the open step. |
| `tool_result` | The tool's text result; `IsError` marks a failed or denied call. | Appended to the matching card; red when `IsError`. |
| `permission` | The gate is waiting on the user; carries `PermissionID`. | Card with Approve / Always / Deny. |
| `error` | The run failed; no further events. | Error banner. |
| `done` | The run finished; carries `Usage`. | Closes the bubble; fills the usage footer. |

`permission` comes from the session's gate, not from the run. The gate emits it directly on the session's event channel.

### Ordering

gilda streams each model call's text and reasoning as they arrive, then runs the call's tools in order, emitting each call before its result. A preamble ("Let me check the time.") therefore appears before the tool call it introduces.

### Adding a step kind

1. Add the constant to `StepKind` in `pkg/margo/agent/stream.go` and emit it.
2. Add an `EventKind` in `pkg/margo/core/types.go` and a case in the `StepEvent` switch in `Session.StreamAgent` (`core/session.go`).
3. Extend `AgentStepEvent` in `app.go` if the kind carries new fields.
4. Handle it in `routeChunk` in `frontend/src/lib/stream.ts`, add a helper in `store/chats.ts` if needed, and extend `StepKind` in `store/types.ts`.
5. Render it in `MessageList.svelte`.

`stream.ts` treats an unknown kind as text and appends `payload.text`. A newer backend therefore does not break an older frontend.

## Reasoning payloads

gilda keeps each response's provider payload (`llm.Message.Native`: Anthropic's signed thinking blocks, OpenAI's encrypted reasoning, OpenRouter's `reasoning_details`) in the agent's history, so it is replayed on the next round-trip of the same run. Prior chat turns carry their payloads in from the frontend. An agent run does not return a payload for its final answer: the frontend stores only that answer, not the tool calls before it, and replaying a payload without them would count as an edited history.

## Usage and cost

Every gilda `Response` event passes through `forward` or `capture`, which add its usage to the run's `usageTotal`. `finish` puts the total on `StepDone`. The planner's and replanner's calls are counted the same way.

The run's cost is the sum of each call's provider-billed cost (OpenRouter's `usage.cost`), set only when every call reported one. Otherwise it is nil, and the frontend estimates the turn from tokens and catalog rates. Coverage: `TestAgentUsageSumsModelCalls`, `TestAgentUsageCostUnknownIfAnyCallUnreported`, `TestPlanExecuteRunsThePlan`.

## Cancellation

`Session.StreamAgent` registers the run's context under its id; `Session.Cancel(id)` cancels it.

- **Model calls.** gilda passes `ctx` to the provider, which aborts the HTTP request.
- **Tools.** `abortable` runs each call in a goroutine and returns `ctx.Err()` when the context ends. At most one goroutine leaks per abandoned call, until the tool checks `ctx`. gilda answers every call the cancel skipped, so the history stays valid.
- **Permission prompts.** The gate selects on `ctx.Done()`, so a pending prompt unblocks on cancel.
- **Reporting.** `finish` returns the context error without emitting `StepError`. Pressing stop is not a failure.

Coverage: `TestReactCancelMidTool` runs a tool that sleeps for 5 seconds and ignores `ctx`. It asserts that the run returns `context.Canceled` within 2 seconds.

## Context-window management

- **Before the run.** `newRun` trims the history with `RewriteMargoForBudget` (`budget.go`), as `toMargoRequest` does for plain chat. Coverage: `TestReactRunnerAppliesBudget`, `TestWorkflowRunnerAppliesBudget`.
- **During the run.** gilda gets the model's window as `Context`. Past 70% it replaces old tool results with stubs, keeping the latest four whole; within 5% of the window it refuses the request with `ErrContextFull`.

The trim estimates tokens as `len(content)/4` plus a small per-tool-call overhead. There is no real tokenizer, which keeps the binary CGo-free. It drops the oldest turns until the estimate fits under 75% of the budget. A turn is a user or assistant message plus the tool messages that follow it, so a tool result never loses its tool call. The system prompt and the final turn are always kept.

`BudgetForModel` reads the context window through `margo.LookupModel`: the live provider catalog first, then the embedded `models.json`. Unknown models get 128,000 tokens.

Attached images reach a model the catalog marks as image-free as a note instead. A model the catalog does not list gets them, as in plain chat.

## Tool permission prompts

1. `run.approve` is each gilda agent's `Approve`. It skips tools in `ReadOnlyTools`. For any other tool it calls the gate with the tool's display name; `(false, nil)` returns a denial, which gilda sends to the model as the call's result.
2. `Session.StreamAgent` builds the gate from its `PermissionBroker` (`core/permission.go`). The gate mints an id, emits a `permission` event and blocks on the decision channel or `ctx.Done()`.
3. The frontend shows Approve / Always / Deny and calls `App.RespondPermission`, which calls `PermissionBroker.Respond`.
4. **Always** approves the tool for the rest of the run. The frontend also adds it to `Settings.autoApproveTools` and sends that list with every later run. Both steps drop tools for which `AllowsAlwaysApprove` is false, including grants stored before a tool joined `NoAlwaysApproveTools`.

Coverage: `permission_test.go` (approve and deny paths, read-only bypass, display names, cancellation while pending, failures returned to the model) and `TestStreamAgentDropsIneligibleAutoApprovals` in `core/session_test.go`.

## Provider parity

gilda's adapters implement tool calling for every provider: `llm/anthropic` (Messages API), `llm/openai` (Responses API) and `llm/openrouter`. Each translates `llm.ToolSpec`, `llm.ToolCall` and `llm.ToolResult` to its wire format; Anthropic, for example, batches every result for one assistant turn into one user message. Runners see only `llm` types, so they need no provider-specific code.

## Tool choice

`margo.Request.ToolChoice` maps to each provider's native field in plain chat:

| Value | Meaning |
| ----- | ------- |
| `""` | Provider default (usually `auto`). |
| `"auto"` | The model decides. |
| `"none"` | The model may not call tools. |
| `"required"` | The model must call a tool. Anthropic's equivalent is `any`. |
| any other | The model must call the named tool. |

Nothing above the provider layer sets it, and agent runs do not send it: gilda's `agent.Config` has no field for it. To expose it in plain chat, add a field to `core.Options` and `ChatOptions` in `app.go`, copy it into the request in `toMargoRequest`, and add a control in the settings panel.

## Anti-patterns

- **Don't put provider quirks in the runners.** They belong in gilda's adapters or in `providers`. The runners must stay generic.
- **Don't accept tool implementations from the frontend.** The binding takes tool names; `buildTools` resolves them in Go. The trust boundary stays in Go.
- **Don't bypass the session.** A `cmd/` binary may call `agent.RunByType` directly. Anything in the desktop app goes through `Session.StreamAgent`, so tool resolution, permissions and cancellation behave the same everywhere.
- **Don't describe tool use in the system prompt.** The `Tools` slice controls what the model can call. To steer when it calls a tool, improve the tool's description.
