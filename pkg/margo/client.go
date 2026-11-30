package margo

import (
	"context"
	"encoding/json"
)

// Role identifies the speaker of a Message.
type Role string

const (
	RoleSystem    Role = "system"
	RoleUser      Role = "user"
	RoleAssistant Role = "assistant"
	RoleTool      Role = "tool"
)

// ToolDef declares a tool the model may call. Parameters is a JSON Schema
// object describing the tool's argument shape; nil means the tool takes no
// arguments. Providers convert this into their native tool format.
type ToolDef struct {
	Name        string
	Description string
	Parameters  map[string]any
}

// ToolCall is a single tool invocation the model wants performed.
//
// On an assistant Message, ToolCalls carries one or more of these. To respond,
// the caller adds a Message with Role=RoleTool and ToolCallID set to the call's
// ID; Content is the tool's textual output.
type ToolCall struct {
	ID        string
	Name      string
	Arguments string // JSON-encoded
}

// PartKind classifies a structured content Part. Today only "text" and
// "image" are supported; "document" is reserved for §7.5.
type PartKind string

const (
	PartText     PartKind = "text"
	PartImage    PartKind = "image"
	PartDocument PartKind = "document"
)

// Part is a single piece of structured message content. When a Message
// has Parts populated, providers convert each entry to its native
// multipart shape (Anthropic content blocks, OpenAI content parts).
//
// Field semantics by Kind:
//   - PartText:     Text holds the part's text. MimeType / Data ignored.
//   - PartImage:    MimeType is e.g. "image/png" / "image/jpeg"; Data is
//     the raw image bytes. Providers base64-encode as needed.
//   - PartDocument: MimeType is the document type (e.g. "application/pdf",
//     "text/markdown"); Data is the raw bytes. Anthropic
//     accepts PDFs natively; other providers extract text
//     on the Go side and inline it as a text part.
//
// Name is the original filename, surfaced in the extracted-text wrapper
// (`<file name="...">`) so the model can distinguish multiple docs.
// Optional; primarily used by PartDocument.
type Part struct {
	Kind     PartKind
	Text     string
	MimeType string
	Data     []byte
	Name     string
}

// Message is one turn in a conversation. System prompts go in Request.System,
// not here, because providers (e.g. Anthropic) handle them as a separate field.
//
// Content vs Parts: when Parts is non-empty, providers prefer it and
// ignore Content (the multipart payload is authoritative). The string
// Content remains the convenience path for the common text-only case;
// providers fall back to it when Parts is nil.
//
// Tool fields:
//   - On an assistant message, ToolCalls lists tool invocations the model wants.
//   - On a tool message, ToolCallID identifies which prior call this responds to;
//     Content carries the tool's result text.
type Message struct {
	Role       Role
	Content    string
	Parts      []Part
	ToolCalls  []ToolCall
	ToolCallID string
	// Native is the provider's own record of an assistant message, replayed to the model
	// that produced it so its reasoning carries over.
	Native *NativePayload
}

// NativePayload is a provider's encoded assistant message: Anthropic thinking blocks with
// signatures, OpenAI encrypted reasoning, or OpenRouter reasoning_details. Data is opaque
// outside the provider that wrote it, and a front-end stores it as given.
type NativePayload struct {
	Provider string          `json:"provider"`
	Model    string          `json:"model"`
	Data     json.RawMessage `json:"data" ts_type:"unknown"`
}

// Thinking configures extended-thinking / reasoning where the provider
// supports it (Anthropic Claude 3.7+ and 4.x today). When Enabled is false the
// field is ignored. BudgetTokens is the maximum tokens the model may spend on
// internal reasoning before producing the final answer.
type Thinking struct {
	Enabled      bool
	BudgetTokens int
}

type Request struct {
	Model         string
	System        string
	Messages      []Message
	MaxTokens     int
	Temperature   *float64
	TopP          *float64
	StopSequences []string
	Thinking      *Thinking

	// Tools available to the model. When non-empty, the assistant may emit
	// ToolCalls in its response instead of (or alongside) Content.
	Tools []ToolDef

	// ToolChoice constrains tool selection: "" (default — provider's default,
	// usually "auto"), "auto", "none", "required", or a specific tool name.
	// Provider support varies; see provider docs.
	ToolChoice string
}

// Usage carries token counts and timing for a completion. Counts are populated
// when the provider reports them; FirstTokenMs/TotalMs are populated by the
// streaming path only (zero for non-stream Complete calls).
type Usage struct {
	// InputTokens counts every prompt token. The cache counts are the
	// parts of it read from, or written to, the provider's prompt cache.
	InputTokens      int
	OutputTokens     int
	CacheReadTokens  int
	CacheWriteTokens int
	FirstTokenMs     int64
	TotalMs          int64

	// Cost is the USD amount the provider billed, when it reports one
	// (OpenRouter does). Nil means unreported; callers estimate from
	// token counts and catalog rates instead.
	Cost *float64
}

type Response struct {
	Text      string
	Thinking  string
	Model     string
	ToolCalls []ToolCall
	Usage     Usage
	// Native is nil when the provider kept no payload, or could not encode it.
	Native *NativePayload
}

// ChunkKind classifies the payload of a streaming Chunk.
type ChunkKind string

const (
	ChunkText     ChunkKind = "text"
	ChunkThinking ChunkKind = "thinking"
	ChunkToolCall ChunkKind = "tool_call"
)

// Chunk is one streamed delta. The stream is closed when the channel closes;
// callers should also check Err on each chunk for mid-stream errors. The final
// chunk before the stream closes may carry Usage with no Text.
//
// When Kind == ChunkToolCall, ToolCall is populated with the (fully assembled)
// tool invocation and Text is empty. Providers accumulate streaming tool-call
// deltas internally and emit one ChunkToolCall per completed tool call before
// the final Usage chunk.
type Chunk struct {
	Kind     ChunkKind
	Text     string
	ToolCall *ToolCall
	Usage    *Usage
	// Native rides on the final Usage chunk; see Response.Native.
	Native *NativePayload
	Err    error
}

// Client is the provider-agnostic interface. Implementations live under
// pkg/margo/providers.
type Client interface {
	Name() string
	Complete(ctx context.Context, req Request) (Response, error)
	Stream(ctx context.Context, req Request) (<-chan Chunk, error)
}

// ModelLister is implemented by providers that can enumerate their own
// models at runtime. It is deliberately separate from Client: listing is
// optional, and a provider that cannot do it should not be forced to
// return a stub. Callers type-assert.
//
// Implementations return what the endpoint actually knows. Fields the
// provider does not report are left zero — OpenAI's /v1/models, for
// instance, returns identifiers and nothing else — and the caller fills
// them from the embedded catalog. See Catalog.MergeLive.
type ModelLister interface {
	ListModels(ctx context.Context) ([]Model, error)
}
