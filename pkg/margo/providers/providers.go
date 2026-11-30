// Package providers implements margo.Client over gilda's llm providers, which own the wire
// formats, retries and prompt caching. This package translates margo's types to llm's.
package providers

import (
	"context"
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/OpenRouterTeam/go-sdk/models/components"
	"github.com/shakfu/gilda/llm"
	"github.com/shakfu/gilda/llm/anthropic"
	"github.com/shakfu/gilda/llm/openai"
	"github.com/shakfu/gilda/llm/openrouter"

	"github.com/shakfu/margo/pkg/margo"
)

// anthropicMaxTokens is sent when a request sets no cap: Anthropic requires one.
const anthropicMaxTokens = 1024

// identityHeaders are what OpenRouter attributes traffic with.
var identityHeaders = map[string]string{
	"HTTP-Referer": "https://github.com/shakfu/margo",
	"X-Title":      "margo",
}

// Client is a margo.Client and margo.ModelLister backed by an llm.Provider.
type Client struct {
	p llm.Provider
	// codec encodes the provider's Native payloads for margo.NativePayload; nil keeps none.
	codec llm.NativeCodec
	// list replaces p.Models when set, for a provider whose own list carries prices.
	list func(context.Context) ([]margo.Model, error)
	// prices, when set, lists OpenRouter's models, whose prices ListPrices reports
	// for a provider whose own list has none.
	prices func(context.Context) ([]components.Model, error)
}

func openRouterModels(ctx context.Context) ([]components.Model, error) {
	return openrouter.List(ctx, nil)
}

// New wraps any llm.Provider, such as gilda's llm/mock in tests. codec may be nil.
func New(p llm.Provider, codec llm.NativeCodec) *Client { return &Client{p: p, codec: codec} }

func Anthropic(key string) *Client {
	c := New(anthropic.New("anthropic", key, ""), anthropic.Codec)
	c.prices = openRouterModels
	return c
}

func OpenAI(key string) *Client {
	c := New(openai.New("openai", key, ""), openai.Codec)
	c.prices = openRouterModels
	return c
}

func OpenRouter(key string) *Client {
	c := New(openrouter.New("openrouter", key, "", openrouter.Headers(identityHeaders)), openrouter.Codec)
	c.list = listOpenRouter
	return c
}

// encode returns n as margo.NativePayload, or nil when there is none or it cannot be encoded: the
// turn then replays as text, losing only its reasoning.
func (c *Client) encode(n *llm.Native) *margo.NativePayload {
	if n == nil || c.codec == nil {
		return nil
	}
	data, err := c.codec.Encode(n.Data)
	if err != nil {
		return nil
	}
	return &margo.NativePayload{Provider: n.Provider, Model: n.Model, Data: data}
}

// decode is encode's inverse. A payload from another provider, or one that fails to decode,
// such as a front-end's stored copy gone corrupt, yields nil.
func (c *Client) decode(n *margo.NativePayload) *llm.Native {
	if n == nil || c.codec == nil || n.Provider != c.Name() {
		return nil
	}
	data, err := c.codec.Decode(n.Data)
	if err != nil {
		return nil
	}
	return &llm.Native{Provider: n.Provider, Model: n.Model, Data: data}
}

func (c *Client) Name() string { return c.p.Name() }

// Loop returns the provider and req translated for it, for gilda's agent loop.
func (c *Client) Loop(req margo.Request) (llm.Provider, llm.Request) { return c.p, c.request(req) }

// Stream sends req and returns its deltas, then one ChunkToolCall per call, then a usage
// chunk. A request llm cannot send fails here rather than on the channel.
func (c *Client) Stream(ctx context.Context, req margo.Request) (<-chan margo.Chunk, error) {
	lreq := c.request(req)
	if err := lreq.Check(); err != nil {
		return nil, fmt.Errorf("%s: %w", c.Name(), err)
	}
	out := make(chan margo.Chunk)
	go func() {
		defer close(out)
		send := func(ch margo.Chunk) bool {
			select {
			case out <- ch:
				return true
			case <-ctx.Done():
				return false
			}
		}
		start := time.Now()
		var first int64
		resp, err := c.p.Stream(ctx, lreq, func(e llm.Event) {
			kind := map[llm.EventKind]margo.ChunkKind{llm.TextDelta: margo.ChunkText, llm.ReasoningDelta: margo.ChunkThinking}[e.Kind]
			if kind == "" || e.Text == "" {
				return
			}
			if first == 0 {
				first = max(time.Since(start).Milliseconds(), 1)
			}
			send(margo.Chunk{Kind: kind, Text: e.Text})
		})
		if err != nil {
			send(margo.Chunk{Err: fmt.Errorf("%s: %w", c.Name(), err)})
			return
		}
		for _, call := range resp.Message.Calls {
			tc := margo.ToolCall{ID: call.ID, Name: call.Name, Arguments: call.Arguments}
			if !send(margo.Chunk{Kind: margo.ChunkToolCall, ToolCall: &tc}) {
				return
			}
		}
		u := usage(resp.Usage)
		u.FirstTokenMs, u.TotalMs = first, time.Since(start).Milliseconds()
		send(margo.Chunk{Usage: &u, Native: c.encode(resp.Message.Native)})
	}()
	return out, nil
}

// Complete collects Stream into one response.
func (c *Client) Complete(ctx context.Context, req margo.Request) (margo.Response, error) {
	ch, err := c.Stream(ctx, req)
	if err != nil {
		return margo.Response{}, err
	}
	resp := margo.Response{Model: c.request(req).Model}
	var text, thinking strings.Builder
	for chunk := range ch {
		switch {
		case chunk.Err != nil:
			return margo.Response{}, chunk.Err
		case chunk.Usage != nil:
			resp.Usage = *chunk.Usage
			resp.Usage.FirstTokenMs, resp.Usage.TotalMs = 0, 0
			resp.Native = chunk.Native
		case chunk.Kind == margo.ChunkText:
			text.WriteString(chunk.Text)
		case chunk.Kind == margo.ChunkThinking:
			thinking.WriteString(chunk.Text)
		case chunk.Kind == margo.ChunkToolCall:
			resp.ToolCalls = append(resp.ToolCalls, *chunk.ToolCall)
		}
	}
	if err := ctx.Err(); err != nil {
		return margo.Response{}, err
	}
	resp.Text, resp.Thinking = text.String(), thinking.String()
	return resp, nil
}

func (c *Client) ListModels(ctx context.Context) ([]margo.Model, error) {
	if c.list != nil {
		return c.list(ctx)
	}
	models, err := c.p.Models(ctx)
	if err != nil {
		return nil, fmt.Errorf("%s: list models: %w", c.Name(), err)
	}
	out := make([]margo.Model, 0, len(models))
	for _, m := range models {
		out = append(out, margo.Model{ID: m.ID, ContextTokens: int(m.Context), Multimodal: m.Images})
	}
	return out, nil
}

// ListPrices reports OpenRouter's prices for this provider's models, under the
// provider's own name for them: anthropic/claude-opus-4.7 becomes claude-opus-4.7.
// Variants such as :batch are left out. A provider without a price source reports none.
func (c *Client) ListPrices(ctx context.Context) ([]margo.Model, error) {
	if c.prices == nil {
		return nil, nil
	}
	models, err := c.prices(ctx)
	if err != nil {
		return nil, fmt.Errorf("%s: list prices: %w", c.Name(), err)
	}
	prefix := c.Name() + "/"
	var out []margo.Model
	for _, m := range fromOpenRouter(models) {
		id, ok := strings.CutPrefix(m.ID, prefix)
		if !ok || strings.Contains(id, ":") {
			continue
		}
		m.ID, m.PriceSource = id, "openrouter"
		out = append(out, m)
	}
	return out, nil
}

// listOpenRouter reads OpenRouter's public list, which carries prices llm.Model does not.
func listOpenRouter(ctx context.Context) ([]margo.Model, error) {
	models, err := openRouterModels(ctx)
	if err != nil {
		return nil, fmt.Errorf("openrouter: list models: %w", err)
	}
	return fromOpenRouter(models), nil
}

func fromOpenRouter(models []components.Model) []margo.Model {
	pricedAt := time.Now().UTC().Format("2006-01-02")
	out := make([]margo.Model, 0, len(models))
	for _, m := range models {
		if m.ID == "" {
			continue
		}
		model := margo.Model{
			ID:                    m.ID,
			Multimodal:            slices.Contains(m.Architecture.InputModalities, components.InputModalityImage),
			CostPerMTokIn:         perMTok(m.Pricing.Prompt),
			CostPerMTokOut:        perMTok(m.Pricing.Completion),
			CostPerMTokCacheRead:  perMTokPtr(m.Pricing.InputCacheRead),
			CostPerMTokCacheWrite: perMTokPtr(m.Pricing.InputCacheWrite),
			PricedAt:              pricedAt,
		}
		if m.ContextLength != nil {
			model.ContextTokens = int(*m.ContextLength)
		}
		out = append(out, model)
	}
	return out
}

func perMTokPtr(s *string) *float64 {
	if s == nil {
		return nil
	}
	return perMTok(*s)
}

// perMTok converts OpenRouter's per-token price string to USD per million tokens.
func perMTok(s string) *float64 {
	v, err := strconv.ParseFloat(strings.TrimSpace(s), 64)
	if err != nil {
		return nil
	}
	// Round off the float error of the scaling: 0.000002 * 1e6 is not exactly 2.
	v = math.Round(v*1e12) / 1e6
	return &v
}

func usage(u llm.Usage) margo.Usage {
	return margo.Usage{
		InputTokens:      int(u.Input),
		OutputTokens:     int(u.Output),
		CacheReadTokens:  int(u.CacheRead),
		CacheWriteTokens: int(u.CacheWrite),
		Cost:             u.Cost,
	}
}

// request translates req. An empty model is the catalog's first for this provider.
func (c *Client) request(req margo.Request) llm.Request {
	name := c.Name()
	out := llm.Request{
		Model:       req.Model,
		System:      req.System,
		MaxTokens:   int64(req.MaxTokens),
		Temperature: req.Temperature,
		TopP:        req.TopP,
		Stop:        req.StopSequences,
		ToolChoice:  req.ToolChoice,
	}
	if out.Model == "" {
		if models := margo.DefaultCatalog[name]; len(models) > 0 {
			out.Model = models[0].ID
		}
	}
	if out.MaxTokens == 0 && name == "anthropic" {
		out.MaxTokens = anthropicMaxTokens
	}
	if req.Thinking != nil && req.Thinking.Enabled {
		out.Effort = effortFor(req.Thinking.BudgetTokens)
	}
	for _, t := range req.Tools {
		schema := t.Parameters
		if schema == nil {
			schema = map[string]any{"type": "object", "properties": map[string]any{}}
		}
		out.Tools = append(out.Tools, llm.ToolSpec{Name: t.Name, Description: t.Description, Schema: schema})
	}
	var system []string
	if req.System != "" {
		system = append(system, req.System)
	}
	for i := 0; i < len(req.Messages); i++ {
		m := req.Messages[i]
		switch m.Role {
		case margo.RoleSystem:
			system = append(system, m.Content)
		case margo.RoleAssistant:
			a := llm.Message{Role: llm.Assistant, Text: m.Content, Native: c.decode(m.Native)}
			for _, tc := range m.ToolCalls {
				a.Calls = append(a.Calls, llm.ToolCall{ID: tc.ID, Name: tc.Name, Arguments: tc.Arguments})
			}
			out.Messages = append(out.Messages, a)
		case margo.RoleTool:
			// llm keeps every result for one assistant message in one Tool message.
			t := llm.Message{Role: llm.Tool}
			for ; i < len(req.Messages) && req.Messages[i].Role == margo.RoleTool; i++ {
				t.Results = append(t.Results, llm.ToolResult{CallID: req.Messages[i].ToolCallID, Content: req.Messages[i].Content})
			}
			i--
			out.Messages = append(out.Messages, t)
		default:
			out.Messages = append(out.Messages, userMessage(name, m))
		}
	}
	out.System = strings.Join(system, "\n\n")
	return out
}

// userMessage keeps margo's order: parts first, then Content when no part carries text.
// Anthropic reads PDFs natively; other documents, and PDFs elsewhere, go as extracted text.
func userMessage(provider string, m margo.Message) llm.Message {
	if len(m.Parts) == 0 {
		return llm.Message{Role: llm.User, Text: m.Content}
	}
	out := llm.Message{Role: llm.User}
	hasText := false
	addText := func(s string) {
		out.Parts = append(out.Parts, llm.Part{Kind: llm.PartText, Text: s})
		hasText = true
	}
	for _, p := range m.Parts {
		switch p.Kind {
		case margo.PartText:
			if p.Text != "" {
				addText(p.Text)
			}
		case margo.PartImage:
			if len(p.Data) > 0 && p.MimeType != "" {
				out.Parts = append(out.Parts, llm.Part{Kind: llm.PartImage, MediaType: p.MimeType, Data: p.Data})
			}
		case margo.PartDocument:
			if provider == "anthropic" && p.MimeType == "application/pdf" && len(p.Data) > 0 {
				out.Parts = append(out.Parts, llm.Part{Kind: llm.PartDocument, MediaType: p.MimeType, Data: p.Data, Name: p.Name})
				continue
			}
			text, err := margo.ExtractTextFromDocument(p, p.Name)
			if err != nil {
				// A marker lets the model say the attachment was unreadable.
				text = fmt.Sprintf("<file name=%q>\n[could not extract: %s]\n</file>", p.Name, err)
			}
			addText(text)
		}
	}
	if !hasText && m.Content != "" {
		addText(m.Content)
	}
	return out
}

// effortFor maps margo's thinking budget to llm's effort levels.
func effortFor(budget int) string {
	switch {
	case budget < 4096:
		return "low"
	case budget < 16384:
		return "medium"
	}
	return "high"
}
