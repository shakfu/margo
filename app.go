package main

import (
	"context"
	_ "embed"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	goruntime "runtime"
	"strings"
	"time"

	"github.com/wailsapp/wails/v2/pkg/runtime"

	"github.com/shakfu/margo/internal/config"
	"github.com/shakfu/margo/internal/pathsafe"
	"github.com/shakfu/margo/pkg/margo"
	"github.com/shakfu/margo/pkg/margo/agent"
	"github.com/shakfu/margo/pkg/margo/core"
	"github.com/shakfu/margo/pkg/margo/mcp"
)

// App is the Wails-bound struct. Exported methods are callable from the
// frontend via the auto-generated bindings in
// frontend/wailsjs/go/main/App.{js,d.ts}.
//
// App is intentionally thin: it holds a *core.Session and translates
// between the Wails wire format (JSON via auto-generated bindings) and
// the core's UI-agnostic API (Go channels of core.Event values).
// All business logic — provider routing, agent runners, workspace
// management, attachment storage, permission brokering — lives in
// pkg/margo/core.
type App struct {
	ctx     context.Context
	cfg     *config.Config
	session *core.Session

	// startupWorkspaceDir is set by main() from the -workspace CLI flag.
	// Read once on the frontend's first paint via StartupWorkspaceDir.
	startupWorkspaceDir string
}

func NewApp() *App {
	cfg, _ := config.Load()

	// MCP config is best-effort: a missing or malformed file leaves the
	// app running with an empty manager so the user can still chat. The
	// failure mode is surfaced in the MCP tab once the frontend learns
	// to read it; logging captures the parse error in the meantime.
	var mcpCfg mcp.Config
	if path, err := mcp.DefaultConfigPath(); err == nil {
		mcpCfg, _ = mcp.LoadConfig(path)
	}

	return &App{
		cfg: cfg,
		session: core.NewSession(core.Config{
			AnthropicAPIKey:  cfg.AnthropicAPIKey,
			OpenAIAPIKey:     cfg.OpenAIAPIKey,
			OpenRouterAPIKey: cfg.OpenRouterAPIKey,
			MCPConfig:        mcpCfg,
			// MCPLogger left nil → manager uses a discarding logger.
			// A file-backed logger is a follow-up; for now stderr is
			// fine when launched from a terminal.
		}),
	}
}

func (a *App) startup(ctx context.Context) {
	a.ctx = ctx
	// Warm the model catalogs off the UI thread. A provider that is
	// slow, down, or rate-limited leaves the cached (or embedded)
	// catalog in place, so nothing here can block or break startup.
	go func() {
		for provider, err := range a.session.RefreshStaleModels(ctx) {
			runtime.LogWarningf(ctx, "model catalog refresh failed for %s: %v", provider, err)
		}
		runtime.EventsEmit(ctx, "margo:models:refreshed")
	}()
}

// shutdown is the Wails OnShutdown hook. Wired in main.go so MCP
// subprocesses get a clean SIGTERM (via stdin close) before the
// process exits. Without this, killed Wails sessions leave orphaned
// child processes around — easy to miss in dev, painful in prod.
func (a *App) shutdown(ctx context.Context) {
	a.session.Shutdown()
}

// Providers returns the list of providers that have an API key configured.
func (a *App) Providers() []string { return a.session.Providers() }

// Models returns the list of model identifiers we expose for a provider.
func (a *App) Models(provider string) []string { return a.session.Models(provider) }

// ModelsCatalog returns the full per-provider model catalog (id,
// contextTokens, multimodal). Exposed so the frontend can retire its
// hand-mirrored CONTEXT_WINDOWS / MULTIMODAL_MODELS lists in store.ts
// and read the same source of truth as Go.
func (a *App) ModelsCatalog() margo.Catalog { return a.session.Catalog() }

// RefreshModels re-fetches one provider's model catalog and returns the
// refreshed id list. The frontend calls this from the Models tab's
// refresh control. An error leaves the previous catalog in place.
func (a *App) RefreshModels(provider string) ([]string, error) {
	if err := a.session.RefreshModels(a.ctx, provider); err != nil {
		return nil, err
	}
	return a.session.Models(provider), nil
}

// ChatMessage mirrors core.Message for JSON binding to the frontend.
type ChatMessage struct {
	Role    string               `json:"role"`
	Content string               `json:"content"`
	Native  *margo.NativePayload `json:"native,omitempty"`
}

// AttachmentInput carries an inline image/document attachment from the
// frontend. Data is base64-encoded so it survives the Wails JSON IPC.
// Decoded at the Wails boundary into core.Attachment (raw bytes).
type AttachmentInput struct {
	Name     string `json:"name"`
	MimeType string `json:"mimeType"`
	Data     string `json:"data"`
}

// StoredAttachment is the JSON-tagged Wails view of core.StoredAttachment.
type StoredAttachment = core.StoredAttachment

// ChatOptions mirrors core.Options for JSON binding to the frontend.
type ChatOptions struct {
	Model         string   `json:"model"`
	MaxTokens     int      `json:"maxTokens"`
	Temperature   *float64 `json:"temperature"`
	TopP          *float64 `json:"topP"`
	StopSequences []string `json:"stopSequences"`
	ThinkEnabled  bool     `json:"thinkEnabled"`
	ThinkBudget   int      `json:"thinkBudget"`
}

// StreamChunkEvent is the payload for `margo:stream:<id>:chunk` (chat path).
type StreamChunkEvent struct {
	Kind string `json:"kind"` // "text" | "thinking"
	Text string `json:"text"`
}

// StreamUsage mirrors core.Usage for JSON binding.
type StreamUsage struct {
	InputTokens      int   `json:"inputTokens"`
	OutputTokens     int   `json:"outputTokens"`
	CacheReadTokens  int   `json:"cacheReadTokens,omitempty"`
	CacheWriteTokens int   `json:"cacheWriteTokens,omitempty"`
	FirstTokenMs     int64 `json:"firstTokenMs"`
	TotalMs          int64 `json:"totalMs"`
	// Cost is the provider-billed USD amount; omitted when not reported.
	Cost *float64 `json:"cost,omitempty"`
}

// StreamDoneEvent is the payload for `margo:stream:<id>:done`.
type StreamDoneEvent struct {
	Usage  *StreamUsage         `json:"usage"`
	Native *margo.NativePayload `json:"native,omitempty"`
}

// ChatResponse is the non-streaming completion result.
type ChatResponse struct {
	Text     string               `json:"text"`
	Thinking string               `json:"thinking"`
	Model    string               `json:"model"`
	Usage    StreamUsage          `json:"usage"`
	Native   *margo.NativePayload `json:"native,omitempty"`
}

// ToolMetadata is the JSON-tagged Wails view of core.ToolMetadata.
type ToolMetadata = core.ToolMetadata

// IndexResult is the JSON-tagged Wails view of core.IndexResult.
type IndexResult = core.IndexResult

// KnowledgeSource is the JSON-tagged Wails view of core.KnowledgeSource.
type KnowledgeSource = core.KnowledgeSource

// AgentStepEvent is the payload for `margo:stream:<id>:chunk` (agent path).
type AgentStepEvent struct {
	Kind         string         `json:"kind"`
	Text         string         `json:"text,omitempty"`
	Name         string         `json:"name,omitempty"`
	Arguments    string         `json:"arguments,omitempty"`
	Result       string         `json:"result,omitempty"`
	IsError      bool           `json:"isError,omitempty"`
	PermissionID string         `json:"permissionId,omitempty"`
	Chunk        string         `json:"chunk,omitempty"`
	Hits         []RetrievalHit `json:"hits,omitempty"`
}

// RetrievalHit is the JSON-tagged Wails view of core.RetrievalHit.
type RetrievalHit = core.RetrievalHit

// inputsToCoreAttachments decodes base64 payloads at the Wails boundary
// so core sees raw bytes. Bad entries (empty data, undecodable) are
// silently dropped to match prior behavior.
func inputsToCoreAttachments(in []AttachmentInput) []core.Attachment {
	if len(in) == 0 {
		return nil
	}
	out := make([]core.Attachment, 0, len(in))
	for _, a := range in {
		if a.MimeType == "" {
			continue
		}
		raw, err := base64.StdEncoding.DecodeString(a.Data)
		if err != nil || len(raw) == 0 {
			continue
		}
		out = append(out, core.Attachment{Name: a.Name, MimeType: a.MimeType, Data: raw})
	}
	return out
}

func toCoreMessages(in []ChatMessage) []core.Message {
	out := make([]core.Message, len(in))
	for i, m := range in {
		out[i] = core.Message{Role: m.Role, Content: m.Content, Native: m.Native}
	}
	return out
}

func toCoreOptions(o ChatOptions) core.Options {
	return core.Options{
		Model:         o.Model,
		MaxTokens:     o.MaxTokens,
		Temperature:   o.Temperature,
		TopP:          o.TopP,
		StopSequences: o.StopSequences,
		ThinkEnabled:  o.ThinkEnabled,
		ThinkBudget:   o.ThinkBudget,
	}
}

func toStreamUsage(u *core.Usage) *StreamUsage {
	if u == nil {
		return nil
	}
	return &StreamUsage{
		InputTokens:      u.InputTokens,
		OutputTokens:     u.OutputTokens,
		CacheReadTokens:  u.CacheReadTokens,
		CacheWriteTokens: u.CacheWriteTokens,
		FirstTokenMs:     u.FirstTokenMs,
		TotalMs:          u.TotalMs,
		Cost:             u.Cost,
	}
}

// Chat performs a non-streaming multi-turn completion.
func (a *App) Chat(provider, system string, messages []ChatMessage, opts ChatOptions, attachments []AttachmentInput) (ChatResponse, error) {
	resp, err := a.session.Chat(a.ctx, core.ChatRequest{
		Provider:    provider,
		System:      system,
		Messages:    toCoreMessages(messages),
		Options:     toCoreOptions(opts),
		Attachments: inputsToCoreAttachments(attachments),
	})
	if err != nil {
		return ChatResponse{}, err
	}
	return ChatResponse{
		Text:     resp.Text,
		Thinking: resp.Thinking,
		Model:    resp.Model,
		Usage:    *toStreamUsage(&resp.Usage),
		Native:   resp.Native,
	}, nil
}

// StreamChat starts a streaming completion. Events emitted:
//
//	margo:stream:<id>:chunk  payload = StreamChunkEvent {kind, text}
//	margo:stream:<id>:error  payload = string
//	margo:stream:<id>:done   payload = StreamDoneEvent {usage}
//
// Cancel an in-flight stream with CancelStream(id).
func (a *App) StreamChat(id, provider, system string, messages []ChatMessage, opts ChatOptions, attachments []AttachmentInput) error {
	ch, err := a.session.Stream(a.ctx, id, core.ChatRequest{
		Provider:    provider,
		System:      system,
		Messages:    toCoreMessages(messages),
		Options:     toCoreOptions(opts),
		Attachments: inputsToCoreAttachments(attachments),
	})
	if err != nil {
		return err
	}
	base := "margo:stream:" + id
	go func() {
		for ev := range ch {
			switch ev.Kind {
			case core.EventText:
				runtime.EventsEmit(a.ctx, base+":chunk", StreamChunkEvent{Kind: "text", Text: ev.Text})
			case core.EventThinking:
				runtime.EventsEmit(a.ctx, base+":chunk", StreamChunkEvent{Kind: "thinking", Text: ev.Text})
			case core.EventDone:
				runtime.EventsEmit(a.ctx, base+":done", StreamDoneEvent{Usage: toStreamUsage(ev.Usage), Native: ev.Native})
			case core.EventError:
				runtime.EventsEmit(a.ctx, base+":error", ev.Text)
			}
		}
	}()
	return nil
}

// Tools returns the names of the agent tools available in a workspace.
func (a *App) Tools(workspaceID string) []string { return a.session.Tools(workspaceID) }

// ToolsMetadata returns one ToolMetadata per tool available in a workspace, sorted by name.
func (a *App) ToolsMetadata(workspaceID string) []ToolMetadata {
	return a.session.ToolsMetadata(a.ctx, workspaceID)
}

// openableRoots lists the directories OpenPath will hand to the OS.
// Both are places margo itself writes: rendered artifacts and stored
// attachments. Every legitimate file:// link the app produces points
// inside one of them.
func (a *App) openableRoots() []string {
	roots := []string{}
	if dir, err := agent.DefaultOutputDir(); err == nil {
		roots = append(roots, dir)
	}
	if dir, err := a.session.Attachments().Root(); err == nil {
		roots = append(roots, dir)
	}
	return roots
}

// OpenPath asks the host OS to open the given local path in its default
// application. Used for file:// links emitted by tools — Wails'
// BrowserOpenURL rejects non-http(s)/mailto schemes.
//
// The path is confined to margo's own output and attachment directories.
// Rendered markdown can carry a model-authored file:// link, and handing
// an arbitrary path to `open` executes whatever the OS associates with
// it; a click should not be able to reach outside what margo wrote.
func (a *App) OpenPath(path string) error {
	if path == "" {
		return fmt.Errorf("empty path")
	}
	abs, err := pathsafe.ContainedInAny(a.openableRoots(), path)
	if err != nil {
		return fmt.Errorf("refusing to open %s: outside margo's output and attachment directories", path)
	}
	var cmd *exec.Cmd
	switch goruntime.GOOS {
	case "darwin":
		cmd = exec.Command("open", abs)
	case "windows":
		// The empty string is the window title `start` expects before
		// the target, so a path is never parsed as one.
		cmd = exec.Command("cmd", "/c", "start", "", abs)
	default:
		cmd = exec.Command("xdg-open", abs)
	}
	return cmd.Start()
}

// wailsJSON is the project config, embedded so the version the About
// dialog reports cannot drift from the one the build stamps on the
// bundle. It was a hand-copied constant; two places to bump at release
// is one too many.
//
//go:embed wails.json
var wailsJSON []byte

// appVersion is wails.json's info.productVersion, read once at start.
var appVersion = readProductVersion(wailsJSON)

// readProductVersion pulls info.productVersion out of a wails.json
// payload. Returns "unknown" rather than failing: a malformed config is
// a build-time problem, and an About dialog is no place to discover it.
func readProductVersion(raw []byte) string {
	var cfg struct {
		Info struct {
			ProductVersion string `json:"productVersion"`
		} `json:"info"`
	}
	if err := json.Unmarshal(raw, &cfg); err != nil || cfg.Info.ProductVersion == "" {
		return "unknown"
	}
	return cfg.Info.ProductVersion
}

// showAbout is the menu callback for Margo › About Margo. Wails' own
// About is an informational NSAlert, so this matches it.
func (a *App) showAbout() {
	if a.ctx == nil {
		return
	}
	_, _ = runtime.MessageDialog(a.ctx, runtime.MessageDialogOptions{
		Type:    runtime.InfoDialog,
		Title:   "Margo " + appVersion,
		Message: "A Go AI framework with a Wails desktop front-end.\n\nhttps://github.com/shakfu/margo",
	})
}

// hide is the menu callback for Margo › Hide Margo (Cmd+H).
func (a *App) hide() {
	if a.ctx == nil {
		return
	}
	runtime.Hide(a.ctx)
}

// quit is the menu callback for Margo › Quit Margo (Cmd+Q). A custom
// app menu supplies no Quit of its own, so it is wired explicitly
// rather than relying on the implicit one.
func (a *App) quit() {
	if a.ctx == nil {
		return
	}
	runtime.Quit(a.ctx)
}

// openSettings is the menu callback for Margo › Settings…
func (a *App) openSettings() {
	if a.ctx == nil {
		return
	}
	runtime.EventsEmit(a.ctx, "margo:menu:settings")
}

// StartupWorkspaceDir returns the workspace directory the frontend should
// attach to on first paint (populated from the -workspace CLI flag).
func (a *App) StartupWorkspaceDir() string { return a.startupWorkspaceDir }

// PickWorkspaceDir opens the OS native directory picker.
func (a *App) PickWorkspaceDir() (string, error) {
	return runtime.OpenDirectoryDialog(a.ctx, runtime.OpenDialogOptions{
		Title: "Choose workspace directory",
	})
}

// MCPConfigPath returns the mcp.json path margo loads at startup, or "" if
// the user config directory cannot be resolved.
func (a *App) MCPConfigPath() string {
	path, err := mcp.DefaultConfigPath()
	if err != nil {
		return ""
	}
	return path
}

// OutputDir returns the absolute path to margo's stable output directory.
func (a *App) OutputDir() string {
	dir, err := agent.DefaultOutputDir()
	if err != nil {
		return ""
	}
	return dir
}

// SetActiveWorkspace records which workspace the frontend has in focus.
func (a *App) SetActiveWorkspace(id string) { a.session.Workspaces().SetActive(id) }

// IndexPath indexes a file or directory into the workspace's collection.
func (a *App) IndexPath(workspaceID, path string) (IndexResult, error) {
	return a.session.Workspaces().IndexPath(a.ctx, workspaceID, path)
}

// KnowledgeSources lists what's currently indexed.
func (a *App) KnowledgeSources(workspaceID string) []KnowledgeSource {
	return a.session.Workspaces().Sources(workspaceID)
}

// DeleteKnowledgeSource drops every chunk that belongs to a source path.
func (a *App) DeleteKnowledgeSource(workspaceID, path string) error {
	return a.session.Workspaces().DeleteSource(a.ctx, workspaceID, path)
}

// PickKnowledgePath opens the OS native picker for a file or directory.
func (a *App) PickKnowledgePath(dirOnly bool) (string, error) {
	if dirOnly {
		return runtime.OpenDirectoryDialog(a.ctx, runtime.OpenDialogOptions{
			Title: "Choose a folder to index",
		})
	}
	return runtime.OpenFileDialog(a.ctx, runtime.OpenDialogOptions{
		Title: "Choose a file to index",
	})
}

// SaveAttachment writes a base64-encoded blob to disk under a per-chat dir.
// Base64 decoding happens at the Wails boundary; core stores raw bytes.
func (a *App) SaveAttachment(chatID, name, mimeType, data string) (StoredAttachment, error) {
	raw, err := base64.StdEncoding.DecodeString(data)
	if err != nil {
		return StoredAttachment{}, fmt.Errorf("decode: %w", err)
	}
	return a.session.Attachments().Save(chatID, name, mimeType, raw)
}

// LoadAttachment reads a stored blob back as a base64 string for re-feeding
// into AttachmentInput.
func (a *App) LoadAttachment(path string) (string, error) {
	raw, err := a.session.Attachments().Load(path)
	if err != nil {
		return "", err
	}
	return base64.StdEncoding.EncodeToString(raw), nil
}

// DeleteChatAttachments removes every blob stored for the given chat.
func (a *App) DeleteChatAttachments(chatID string) error {
	return a.session.Attachments().DeleteChat(chatID)
}

// StreamAgent runs a tool-using agent against the named tools.
//
// runnerType is the slash-command runner identifier ("react", "plan",
// "workflow"). Empty string defaults to ReAct.
func (a *App) StreamAgent(id, provider, system string, messages []ChatMessage, opts ChatOptions, toolNames []string, autoApprove []string, attachments []AttachmentInput, runnerType, workspaceID string) error {
	ch, err := a.session.StreamAgent(a.ctx, id, core.AgentRequest{
		ChatRequest: core.ChatRequest{
			Provider:    provider,
			System:      system,
			Messages:    toCoreMessages(messages),
			Options:     toCoreOptions(opts),
			Attachments: inputsToCoreAttachments(attachments),
		},
		ToolNames:   toolNames,
		AutoApprove: autoApprove,
		RunnerType:  runnerType,
		WorkspaceID: workspaceID,
	})
	if err != nil {
		return err
	}
	base := "margo:stream:" + id
	go func() {
		for ev := range ch {
			switch ev.Kind {
			case core.EventText:
				runtime.EventsEmit(a.ctx, base+":chunk", AgentStepEvent{Kind: "text", Text: ev.Text})
			case core.EventThinking:
				runtime.EventsEmit(a.ctx, base+":chunk", AgentStepEvent{Kind: "thinking", Text: ev.Text})
			case core.EventToolCall:
				runtime.EventsEmit(a.ctx, base+":chunk", AgentStepEvent{Kind: "tool_call", Name: ev.Name, Arguments: ev.Arguments})
			case core.EventToolStream:
				runtime.EventsEmit(a.ctx, base+":chunk", AgentStepEvent{Kind: "tool_stream", Name: ev.Name, Chunk: ev.Chunk})
			case core.EventToolRetrieve:
				runtime.EventsEmit(a.ctx, base+":chunk", AgentStepEvent{Kind: "tool_retrieve", Name: ev.Name, Hits: ev.Hits})
			case core.EventToolResult:
				runtime.EventsEmit(a.ctx, base+":chunk", AgentStepEvent{Kind: "tool_result", Name: ev.Name, Result: ev.Result, IsError: ev.IsError})
			case core.EventPermission:
				runtime.EventsEmit(a.ctx, base+":chunk", AgentStepEvent{Kind: "permission", Name: ev.Name, Arguments: ev.Arguments, PermissionID: ev.PermissionID})
			case core.EventDone:
				runtime.EventsEmit(a.ctx, base+":done", StreamDoneEvent{Usage: toStreamUsage(ev.Usage), Native: ev.Native})
			case core.EventError:
				runtime.EventsEmit(a.ctx, base+":error", ev.Text)
			}
		}
	}()
	return nil
}

// RespondPermission delivers the user's decision on a pending prompt.
func (a *App) RespondPermission(id string, approved bool, always bool) error {
	return a.session.Permissions().Respond(id, core.PermissionDecision{Approved: approved, Always: always})
}

// CancelStream cancels an in-flight stream. No-op if the id is unknown.
func (a *App) CancelStream(id string) { a.session.Cancel(id) }

// MCPServerInfo is the JSON-friendly view of one managed MCP server.
// Mirrors mcp.Server's getters; kept here so the wire shape is owned
// at the Wails boundary and the underlying mcp.Server stays free of
// JSON tags (the TUI consumes it directly without re-serializing).
type MCPServerInfo struct {
	Name       string   `json:"name"`
	Command    string   `json:"command"`
	Args       []string `json:"args,omitempty"`
	Status     string   `json:"status"`
	Error      string   `json:"error,omitempty"`
	Tools      []string `json:"tools,omitempty"`
	StderrTail []string `json:"stderrTail,omitempty"`
	// Workspaces is the server's scope; empty means global.
	Workspaces []string `json:"workspaces,omitempty"`
}

// MCPServers returns one info row per managed server, sorted by name.
// Frontends poll this to render the MCP tab; status transitions are
// the only thing that changes during a session (eager start means new
// servers are rare). A push channel is a follow-up.
func (a *App) MCPServers() []MCPServerInfo {
	servers := a.session.MCP().Servers()
	out := make([]MCPServerInfo, 0, len(servers))
	for _, s := range servers {
		status, statusErr := s.Status()
		toolNames := []string{}
		for _, t := range s.Tools() {
			toolNames = append(toolNames, t.Name)
		}
		row := MCPServerInfo{
			Name:       s.Name(),
			Status:     string(status),
			Tools:      toolNames,
			StderrTail: s.StderrTail(),
			Workspaces: s.Spec().Workspaces,
		}
		if statusErr != nil {
			row.Error = statusErr.Error()
		}
		out = append(out, row)
	}
	return out
}

// AddMCPServer registers + starts a new MCP server at runtime. The
// frontend's MCP tab calls this when the user adds a row. Persistence
// (writing the new spec back to mcp.json) is the frontend's
// responsibility for MVP — keeps a single round-trip per change and
// avoids racing the manager's internal state.
func (a *App) AddMCPServer(name string, spec mcp.ServerSpec) error {
	if name == "" {
		return fmt.Errorf("server name is required")
	}
	a.session.MCP().AddServer(a.ctx, name, spec)
	return nil
}

// RemoveMCPServer stops and unregisters a server. Idempotent: removing
// a non-existent name is a no-op.
func (a *App) RemoveMCPServer(name string) error {
	return a.session.MCP().RemoveServer(name, 3*time.Second)
}

// ExportChatMarkdown renders the chat to markdown via
// core.RenderChatMarkdown, opens the OS save dialog with a sensible
// default filename, and writes the file. Returns the chosen path, or
// "" if the user cancels. Returns an error if the user picked a path
// but the write failed.
//
// The chat shape (ChatExport) is the same on Wails as it is in
// core.RenderChatMarkdown: the Wails-generated TypeScript binding
// gives the frontend a strongly-typed shape to fill in from its
// localStorage Chat. Renderer-side concerns (formatting, truncation
// of tool payloads) live in core; this method only handles the
// transport edge: dialog + disk write.
func (a *App) ExportChatMarkdown(chat core.ChatExport) (string, error) {
	md := core.RenderChatMarkdown(chat)
	defaultName := defaultExportFilename(chat.Title)
	path, err := runtime.SaveFileDialog(a.ctx, runtime.SaveDialogOptions{
		Title:           "Export chat as markdown",
		DefaultFilename: defaultName,
		Filters: []runtime.FileFilter{
			{DisplayName: "Markdown (*.md)", Pattern: "*.md"},
		},
	})
	if err != nil {
		return "", fmt.Errorf("save dialog: %w", err)
	}
	if path == "" {
		// User cancelled — not an error. The frontend treats "" as
		// "no-op, no toast."
		return "", nil
	}
	// Ensure a .md extension if the user didn't type one — the OS
	// dialog on macOS will silently strip extensions in some modes.
	if filepath.Ext(path) == "" {
		path += ".md"
	}
	if err := os.WriteFile(path, []byte(md), 0o644); err != nil {
		return "", fmt.Errorf("write %s: %w", path, err)
	}
	return path, nil
}

// defaultExportFilename slugifies the chat title into a filesystem-safe
// default for the save dialog. Falls back to "chat.md" for untitled
// chats. Kept deliberately simple — the OS save dialog lets the user
// edit anyway.
func defaultExportFilename(title string) string {
	title = strings.TrimSpace(title)
	if title == "" {
		return "chat.md"
	}
	var b strings.Builder
	for _, r := range title {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9':
			b.WriteRune(r)
		case r == ' ' || r == '-' || r == '_':
			b.WriteRune('-')
		}
	}
	out := strings.Trim(b.String(), "-")
	if out == "" {
		return "chat.md"
	}
	if len(out) > 60 {
		out = out[:60]
	}
	return out + ".md"
}
