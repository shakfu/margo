package agent

import (
	"context"
	"strings"
	"testing"

	"github.com/shakfu/gilda/llm"
	"github.com/shakfu/gilda/llm/mock"

	"github.com/shakfu/margo/pkg/margo"
)

// big returns a string sized so estimateTokens reports ~tokens.
func big(tokens int) string {
	return strings.Repeat("x", tokens*4)
}

func TestRewriteMargoForBudgetUnderThreshold(t *testing.T) {
	msgs := []margo.Message{
		{Role: margo.RoleUser, Content: "hi"},
		{Role: margo.RoleAssistant, Content: "hello"},
		{Role: margo.RoleUser, Content: "bye"},
	}
	if out := RewriteMargoForBudget(msgs, "sys", 128_000); len(out) != len(msgs) {
		t.Errorf("under-threshold history trimmed: got %d, want %d", len(out), len(msgs))
	}
}

// A tool result never survives without the assistant message that called it.
func TestRewriteMargoForBudgetKeepsToolGluedToAssistant(t *testing.T) {
	msgs := []margo.Message{
		{Role: margo.RoleUser, Content: big(300)},
		{Role: margo.RoleAssistant, Content: big(100), ToolCalls: []margo.ToolCall{{ID: "t1"}}},
		{Role: margo.RoleTool, Content: big(300), ToolCallID: "t1"},
		{Role: margo.RoleAssistant, Content: big(100)},
		{Role: margo.RoleUser, Content: big(100)},
		{Role: margo.RoleAssistant, Content: big(100)},
		{Role: margo.RoleUser, Content: big(100)},
	}
	out := RewriteMargoForBudget(msgs, "sys", 800)
	if len(out) >= len(msgs) {
		t.Fatalf("expected trim; got len=%d", len(out))
	}
	for i, m := range out {
		if m.Role == margo.RoleTool && (i == 0 || out[i-1].Role != margo.RoleAssistant) {
			t.Errorf("orphaned tool result at %d", i)
		}
	}
}

// The final turn survives even when it alone is over budget.
func TestRewriteMargoForBudgetKeepsFinalTurnEvenIfOversized(t *testing.T) {
	msgs := []margo.Message{
		{Role: margo.RoleUser, Content: big(100)},
		{Role: margo.RoleAssistant, Content: big(100)},
		{Role: margo.RoleUser, Content: big(2000)},
	}
	out := RewriteMargoForBudget(msgs, "sys", 500)
	if len(out) == 0 || out[len(out)-1].Content != msgs[2].Content {
		t.Errorf("final turn dropped: %d messages left", len(out))
	}
}

func TestRewriteMargoForBudget(t *testing.T) {
	msgs := []margo.Message{
		{Role: margo.RoleUser, Content: big(200)},
		{Role: margo.RoleAssistant, Content: big(200)},
		{Role: margo.RoleUser, Content: big(200)},
		{Role: margo.RoleAssistant, Content: big(200)},
		{Role: margo.RoleUser, Content: big(200)},
	}
	out := RewriteMargoForBudget(msgs, "sysprompt", 1000)
	if len(out) >= len(msgs) {
		t.Fatalf("expected trim; got len=%d", len(out))
	}
	if out[len(out)-1].Role != margo.RoleUser {
		t.Errorf("final user turn not preserved")
	}
}

func TestBudgetForModelFallback(t *testing.T) {
	if got := BudgetForModel("claude-sonnet-4-6"); got != 1_000_000 {
		t.Errorf("known model: got %d, want 1000000", got)
	}
	if got := BudgetForModel("totally-made-up-model-id"); got != defaultContextWindow {
		t.Errorf("unknown model: got %d, want fallback %d", got, defaultContextWindow)
	}
}

// TestEstimateCountsAttachmentBytes is the regression net for the
// budget hole: a turn carrying a large attachment used to estimate at
// roughly four tokens, so the rewriter never trimmed and the provider
// rejected the request instead.
func TestEstimateCountsAttachmentBytes(t *testing.T) {
	text := margo.Message{Role: margo.RoleUser, Content: "describe this"}
	withImage := margo.Message{
		Role:    margo.RoleUser,
		Content: "describe this",
		Parts: []margo.Part{
			{Kind: margo.PartText, Text: "describe this"},
			{Kind: margo.PartImage, MimeType: "image/png", Data: make([]byte, 3*1024*1024)},
		},
	}

	bare := estimateMargoTokens(text)
	loaded := estimateMargoTokens(withImage)
	if loaded <= bare {
		t.Fatalf("attachment added %d tokens to the estimate; want a large increase", loaded-bare)
	}
	if loaded < 1000 {
		t.Errorf("3 MB image estimated at %d tokens, which is implausibly low", loaded)
	}
}

func TestEstimatePartTokens(t *testing.T) {
	// A document is capped at the extraction limit, so a huge PDF
	// cannot dominate the estimate without bound.
	huge := margo.Part{Kind: margo.PartDocument, MimeType: "application/pdf", Data: make([]byte, 50*1024*1024)}
	if got, want := estimatePartTokens(huge), margo.MaxExtractedDocChars/4; got != want {
		t.Errorf("document estimate = %d, want the %d cap", got, want)
	}

	// Even a one-byte image costs the floor.
	tiny := margo.Part{Kind: margo.PartImage, Data: []byte{0x1}}
	if got := estimatePartTokens(tiny); got != minImageTokens {
		t.Errorf("tiny image estimate = %d, want the %d floor", got, minImageTokens)
	}

	if got := estimatePartTokens(margo.Part{Kind: margo.PartText, Text: "abcdefgh"}); got != 2 {
		t.Errorf("text estimate = %d, want 2", got)
	}
}

// With attachments counted, an over-budget history actually trims.
func TestRewriteMargoForBudgetTrimsAttachmentHeavyHistory(t *testing.T) {
	img := func() margo.Message {
		return margo.Message{
			Role:    margo.RoleUser,
			Content: "look",
			Parts: []margo.Part{
				{Kind: margo.PartImage, MimeType: "image/png", Data: make([]byte, 2*1024*1024)},
			},
		}
	}
	msgs := []margo.Message{img(), img(), img(), {Role: margo.RoleUser, Content: "and now?"}}

	got := RewriteMargoForBudget(msgs, "", 8000)
	if len(got) >= len(msgs) {
		t.Fatalf("nothing was trimmed: %d messages in, %d out", len(msgs), len(got))
	}
	// The user's latest ask must survive.
	if got[len(got)-1].Content != "and now?" {
		t.Errorf("final turn was dropped: %+v", got[len(got)-1])
	}
}

// bigHistory is six 20k-token turns and a short final ask: over the 96k threshold of the
// default 128k budget, so at most four of the big turns fit.
func bigHistory() []margo.Message {
	var msgs []margo.Message
	for range 3 {
		msgs = append(msgs, margo.Message{Role: margo.RoleUser, Content: big(20_000)}, margo.Message{Role: margo.RoleAssistant, Content: big(20_000)})
	}
	return append(msgs, margo.Message{Role: margo.RoleUser, Content: "and now?"})
}

func bigsIn(msgs []llm.Message) int {
	n := 0
	for _, m := range msgs {
		if len(m.Text) >= 20_000*4 {
			n++
		}
	}
	return n
}

// History over the budget reaches the model trimmed, with the final ask kept.
func TestReactRunnerAppliesBudget(t *testing.T) {
	m, p := newModel(mock.Step{Text: "ok"})
	req := margo.Request{Model: "unlisted-model", Messages: bigHistory()}
	if err := (ReactRunner{}).Run(context.Background(), m, req, nil, nil, nil); err != nil {
		t.Fatalf("Run: %v", err)
	}
	got := p.Requests[0].Messages
	if bigsIn(got) > 4 {
		t.Errorf("model received %d oversized messages, want at most 4", bigsIn(got))
	}
	if last := got[len(got)-1]; last.Role != llm.User || last.Text != "and now?" {
		t.Errorf("final user turn not preserved: %+v", last)
	}
}

// Every workflow stage's request is trimmed.
func TestWorkflowRunnerAppliesBudget(t *testing.T) {
	m, p := newModel(mock.Step{Text: "draft"}, mock.Step{Text: "critique"}, mock.Step{Text: "final"})
	req := margo.Request{Model: "unlisted-model", Messages: bigHistory()}
	if err := (WorkflowRunner{}).Run(context.Background(), m, req, nil, nil, nil); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if len(p.Requests) != 3 {
		t.Fatalf("%d requests, want 3", len(p.Requests))
	}
	for i, r := range p.Requests {
		if n := bigsIn(r.Messages); n > 4 {
			t.Errorf("stage %d sent %d oversized messages, want at most 4", i, n)
		}
	}
}
