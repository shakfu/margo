package providers

import (
	"context"
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	"github.com/OpenRouterTeam/go-sdk/models/components"
	"github.com/shakfu/gilda/llm"
	"github.com/shakfu/gilda/llm/anthropic"
	"github.com/shakfu/gilda/llm/llmtest"
	"github.com/shakfu/gilda/llm/mock"

	"github.com/shakfu/margo/pkg/margo"
)

func collect(t *testing.T, ch <-chan margo.Chunk) []margo.Chunk {
	t.Helper()
	var out []margo.Chunk
	for c := range ch {
		out = append(out, c)
	}
	return out
}

func TestStreamSendsDeltasThenCallsThenUsage(t *testing.T) {
	p := mock.New(mock.Step{
		Reasoning: "plan", Text: "hello world",
		Calls: []mock.Call{{Name: "current_time", Arguments: json.RawMessage(`{"tz":"UTC"}`)}},
		Usage: llm.Usage{Input: 10, Output: 3, CacheRead: 6, CacheWrite: 2, Cost: llm.Float(0.01)},
	})
	ch, err := New(p, nil).Stream(context.Background(), margo.Request{Model: "m", Messages: []margo.Message{{Role: margo.RoleUser, Content: "hi"}}})
	if err != nil {
		t.Fatal(err)
	}
	chunks := collect(t, ch)
	var kinds []margo.ChunkKind
	var text strings.Builder
	for _, c := range chunks[:len(chunks)-1] {
		kinds = append(kinds, c.Kind)
		if c.Kind == margo.ChunkText {
			text.WriteString(c.Text)
		}
	}
	if kinds[0] != margo.ChunkThinking || chunks[0].Text != "plan" || text.String() != "hello world" {
		t.Fatalf("chunks %+v", chunks)
	}
	call := chunks[len(chunks)-2]
	if call.Kind != margo.ChunkToolCall || call.ToolCall.Name != "current_time" || call.ToolCall.Arguments != `{"tz":"UTC"}` || call.ToolCall.ID == "" {
		t.Fatalf("call chunk %+v", call)
	}
	u := chunks[len(chunks)-1].Usage
	if u == nil || u.InputTokens != 10 || u.OutputTokens != 3 || u.CacheReadTokens != 6 || u.CacheWriteTokens != 2 ||
		u.Cost == nil || *u.Cost != 0.01 || u.FirstTokenMs == 0 {
		t.Fatalf("usage %+v", u)
	}
}

func TestStreamReportsAProviderErrorOnTheChannel(t *testing.T) {
	ch, err := New(mock.New(mock.Step{Error: "boom"}), nil).Stream(context.Background(), margo.Request{Model: "m"})
	if err != nil {
		t.Fatal(err)
	}
	chunks := collect(t, ch)
	if len(chunks) != 1 || chunks[0].Err == nil || !strings.Contains(chunks[0].Err.Error(), "boom") {
		t.Fatalf("chunks %+v", chunks)
	}
}

// A request llm cannot send fails before any network call.
func TestStreamRefusesAnInvalidRequest(t *testing.T) {
	p := mock.New()
	_, err := New(p, nil).Stream(context.Background(), margo.Request{Model: "m", ToolChoice: "missing"})
	if err == nil || len(p.Requests) != 0 {
		t.Fatalf("err %v after %d requests", err, len(p.Requests))
	}
}

func TestCompleteCollectsTheStream(t *testing.T) {
	p := mock.New(mock.Step{Reasoning: "r", Text: "a b", Calls: []mock.Call{{Name: "x"}}, Usage: llm.Usage{Input: 1, Output: 2}})
	resp, err := New(p, nil).Complete(context.Background(), margo.Request{Model: "m"})
	if err != nil {
		t.Fatal(err)
	}
	if resp.Text != "a b" || resp.Thinking != "r" || resp.Model != "m" || len(resp.ToolCalls) != 1 ||
		resp.Usage.InputTokens != 1 || resp.Usage.OutputTokens != 2 || resp.Usage.TotalMs != 0 {
		t.Fatalf("response %+v", resp)
	}
	if _, err := New(mock.New(mock.Step{Error: "boom"}), nil).Complete(context.Background(), margo.Request{Model: "m"}); err == nil {
		t.Fatal("error lost")
	}
}

func TestRequestTranslation(t *testing.T) {
	p := mock.New(mock.Step{})
	req := margo.Request{
		Model: "m", System: "be terse", MaxTokens: 50,
		Temperature: llm.Float(0.2), StopSequences: []string{"END"}, ToolChoice: "auto",
		Thinking: &margo.Thinking{Enabled: true, BudgetTokens: 8000},
		Tools:    []margo.ToolDef{{Name: "now", Description: "time"}},
		Messages: []margo.Message{
			{Role: margo.RoleSystem, Content: "extra rule"},
			{Role: margo.RoleUser, Content: "hi"},
			{Role: margo.RoleAssistant, Content: "calling", ToolCalls: []margo.ToolCall{{ID: "a", Name: "now", Arguments: "{}"}, {ID: "b", Name: "now", Arguments: "{}"}}},
			{Role: margo.RoleTool, ToolCallID: "a", Content: "1"},
			{Role: margo.RoleTool, ToolCallID: "b", Content: "2"},
			{Role: margo.RoleUser, Content: "thanks"},
		},
	}
	if _, err := New(p, nil).Complete(context.Background(), req); err != nil {
		t.Fatal(err)
	}
	got := p.Requests[0]
	want := llm.Request{
		Model: "m", System: "be terse\n\nextra rule", MaxTokens: 50, Effort: "medium",
		Temperature: llm.Float(0.2), Stop: []string{"END"}, ToolChoice: "auto",
		Tools: []llm.ToolSpec{{Name: "now", Description: "time", Schema: map[string]any{"type": "object", "properties": map[string]any{}}}},
		Messages: []llm.Message{
			{Role: llm.User, Text: "hi"},
			{Role: llm.Assistant, Text: "calling", Calls: []llm.ToolCall{{ID: "a", Name: "now", Arguments: "{}"}, {ID: "b", Name: "now", Arguments: "{}"}}},
			// Consecutive tool messages become one, as llm requires.
			{Role: llm.Tool, Results: []llm.ToolResult{{CallID: "a", Content: "1"}, {CallID: "b", Content: "2"}}},
			{Role: llm.User, Text: "thanks"},
		},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("request\n got %+v\nwant %+v", got, want)
	}
}

func TestEffortFor(t *testing.T) {
	for budget, want := range map[int]string{1024: "low", 4096: "medium", 16383: "medium", 16384: "high"} {
		if got := effortFor(budget); got != want {
			t.Errorf("effortFor(%d) = %s, want %s", budget, got, want)
		}
	}
}

// Parts keep margo's order, Content follows when no part carries text, and documents other
// than Anthropic's PDFs go as extracted text.
func TestUserPartsTranslation(t *testing.T) {
	m := margo.Message{Role: margo.RoleUser, Content: "describe", Parts: []margo.Part{
		{Kind: margo.PartImage, MimeType: "image/png", Data: []byte("PNG")},
		{Kind: margo.PartDocument, MimeType: "text/markdown", Data: []byte("# notes"), Name: "notes.md"},
		{Kind: margo.PartDocument, MimeType: "application/pdf", Data: []byte("PDF"), Name: "a.pdf"},
		{Kind: margo.PartText},
	}}
	other := userMessage("openai", m)
	// The empty text part is dropped; the documents became text, so Content is not added.
	if len(other.Parts) != 3 || other.Parts[0].Kind != llm.PartImage ||
		other.Parts[1].Kind != llm.PartText || !strings.Contains(other.Parts[1].Text, "# notes") ||
		other.Parts[2].Kind != llm.PartText || !strings.Contains(other.Parts[2].Text, "a.pdf") {
		t.Fatalf("openai parts %+v", other.Parts)
	}
	ant := userMessage("anthropic", m)
	if ant.Parts[2].Kind != llm.PartDocument || ant.Parts[2].Name != "a.pdf" {
		t.Fatalf("anthropic parts %+v", ant.Parts)
	}
	img := userMessage("openai", margo.Message{Role: margo.RoleUser, Content: "describe", Parts: m.Parts[:1]})
	if len(img.Parts) != 2 || img.Parts[1].Text != "describe" {
		t.Fatalf("content not appended: %+v", img.Parts)
	}
}

// End to end through gilda's Anthropic adapter: default model and max tokens, and a native PDF.
func TestAnthropicRequestDefaults(t *testing.T) {
	answer := llmtest.SSE(
		"message_start", `{"type":"message_start","message":{"id":"m","type":"message","role":"assistant","model":"x","content":[],"stop_reason":null,"stop_sequence":null,"usage":{"input_tokens":5,"output_tokens":1}}}`,
		"content_block_start", `{"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`,
		"content_block_delta", `{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"ok"}}`,
		"content_block_stop", `{"type":"content_block_stop","index":0}`,
		"message_delta", `{"type":"message_delta","delta":{"stop_reason":"end_turn","stop_sequence":null},"usage":{"output_tokens":1}}`,
		"message_stop", `{"type":"message_stop"}`,
	)
	srv := llmtest.New(t, answer)
	c := New(anthropic.New("anthropic", "k", srv.URL), anthropic.Codec)
	resp, err := c.Complete(context.Background(), margo.Request{Messages: []margo.Message{{Role: margo.RoleUser, Content: "read", Parts: []margo.Part{
		{Kind: margo.PartDocument, MimeType: "application/pdf", Data: []byte("PDF"), Name: "a.pdf"},
	}}}})
	if err != nil {
		t.Fatal(err)
	}
	b := srv.Bodies[0]
	if resp.Text != "ok" || b["model"] != margo.DefaultCatalog["anthropic"][0].ID || b["max_tokens"] != float64(anthropicMaxTokens) {
		t.Fatalf("response %+v, body %v", resp, b)
	}
	if llmtest.Get(b, "messages", 0, "content", 0, "type") != "document" || llmtest.Get(b, "messages", 0, "content", 1, "text") != "read" {
		t.Fatalf("content %v", llmtest.Get(b, "messages", 0, "content"))
	}
}

func TestListModels(t *testing.T) {
	got, err := New(mock.New(), nil).ListModels(context.Background())
	if err != nil || len(got) != 1 || got[0].ID != "mock" || got[0].ContextTokens != 200_000 {
		t.Fatalf("models %+v, err %v", got, err)
	}
}

// ListPrices keeps this provider's models under their bare ids and drops variants
// and other providers'.
func TestListPrices(t *testing.T) {
	cache := "0.0000002"
	c := New(mock.New(), nil)
	c.prices = func(context.Context) ([]components.Model, error) {
		return []components.Model{
			{ID: "mock/m-1.5", Pricing: components.PublicPricing{Prompt: "0.000002", Completion: "0.00001", InputCacheRead: &cache}},
			{ID: "mock/m-1.5:batch", Pricing: components.PublicPricing{Prompt: "0.000001", Completion: "0.000005"}},
			{ID: "other/m-1.5", Pricing: components.PublicPricing{Prompt: "1", Completion: "1"}},
		}, nil
	}
	got, err := c.ListPrices(context.Background())
	if err != nil || len(got) != 1 {
		t.Fatalf("prices %+v, err %v", got, err)
	}
	m := got[0]
	if m.ID != "m-1.5" || m.PriceSource != "openrouter" || *m.CostPerMTokIn != 2 || *m.CostPerMTokOut != 10 || *m.CostPerMTokCacheRead != 0.2 || m.CostPerMTokCacheWrite != nil {
		t.Errorf("price %+v", m)
	}
	if got, err := New(mock.New(), nil).ListPrices(context.Background()); got != nil || err != nil {
		t.Errorf("no price source: %v, %v", got, err)
	}
}

const thinkingAnswer = "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"m1\",\"type\":\"message\",\"role\":\"assistant\",\"model\":\"x\",\"content\":[],\"stop_reason\":null,\"stop_sequence\":null,\"usage\":{\"input_tokens\":5,\"output_tokens\":1}}}\n\n" +
	"event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"thinking\",\"thinking\":\"\",\"signature\":\"\"}}\n\n" +
	"event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"thinking_delta\",\"thinking\":\"hmm\"}}\n\n" +
	"event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"signature_delta\",\"signature\":\"sig123\"}}\n\n" +
	"event: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":0}\n\n" +
	"event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":1,\"content_block\":{\"type\":\"text\",\"text\":\"\"}}\n\n" +
	"event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":1,\"delta\":{\"type\":\"text_delta\",\"text\":\"four\"}}\n\n" +
	"event: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":1}\n\n" +
	"event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\",\"stop_sequence\":null},\"usage\":{\"output_tokens\":3}}\n\n" +
	"event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n"

// The signed thinking block of one turn is returned as Native and replayed on the next, as
// JSON a front-end could have stored; a payload from another provider or a corrupt one is not.
func TestNativeReasoningRoundTrips(t *testing.T) {
	srv := llmtest.New(t, thinkingAnswer, thinkingAnswer, thinkingAnswer, thinkingAnswer)
	c := New(anthropic.New("anthropic", "k", srv.URL), anthropic.Codec)
	user := margo.Message{Role: margo.RoleUser, Content: "2+2?"}
	resp, err := c.Complete(context.Background(), margo.Request{Model: "claude-x", Messages: []margo.Message{user}})
	if err != nil {
		t.Fatal(err)
	}
	if resp.Native == nil || resp.Native.Provider != "anthropic" || resp.Native.Model != "claude-x" {
		t.Fatalf("native %+v", resp.Native)
	}
	stored, err := json.Marshal(resp.Native)
	if err != nil {
		t.Fatal(err)
	}
	var native margo.NativePayload
	if err := json.Unmarshal(stored, &native); err != nil {
		t.Fatal(err)
	}
	send := func(n *margo.NativePayload) map[string]any {
		t.Helper()
		history := []margo.Message{user, {Role: margo.RoleAssistant, Content: resp.Text, Native: n}, {Role: margo.RoleUser, Content: "and 3+3?"}}
		if _, err := c.Complete(context.Background(), margo.Request{Model: "claude-x", Messages: history}); err != nil {
			t.Fatal(err)
		}
		return srv.Bodies[len(srv.Bodies)-1]
	}
	b := send(&native)
	if llmtest.Get(b, "messages", 1, "content", 0, "type") != "thinking" || llmtest.Get(b, "messages", 1, "content", 0, "signature") != "sig123" {
		t.Fatalf("replayed %v", llmtest.Get(b, "messages", 1))
	}
	foreign := native
	foreign.Provider = "openai"
	corrupt := native
	corrupt.Data = json.RawMessage(`{"role":"user"}`)
	for name, n := range map[string]*margo.NativePayload{"foreign": &foreign, "corrupt": &corrupt} {
		b := send(n)
		if llmtest.Get(b, "messages", 1, "content", 0, "type") != "text" || llmtest.Get(b, "messages", 1, "content", 0, "text") != "four" {
			t.Errorf("%s: %v", name, llmtest.Get(b, "messages", 1))
		}
	}
}
