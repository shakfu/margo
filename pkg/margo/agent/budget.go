package agent

import (
	"github.com/shakfu/margo/pkg/margo"
)

// defaultContextWindow is the fallback when a model id isn't in the
// catalog. Conservative to avoid silently overflowing newly-added models
// that haven't yet been declared in pkg/margo/models.json.
const defaultContextWindow = 128_000

// BudgetForModel returns the input-token budget for the given model id.
// Reads through margo.LookupModel so a catalog fetched from the provider
// at runtime wins over the embedded models.json — a model added after
// the binary was built still gets its real context window.
func BudgetForModel(model string) int {
	if m, ok := margo.LookupModel(model); ok && m.ContextTokens > 0 {
		return m.ContextTokens
	}
	return defaultContextWindow
}

// outputReserveRatio reserves part of the budget for the model's response.
// 0.25 leaves 25% of the window free.
const outputReserveRatio = 0.25

// RewriteMargoForBudget trims msgs so the estimated input-token count,
// with the system prompt, stays under budget * (1 - outputReserveRatio).
// It drops the oldest turns first and always keeps the final one, so the
// user's latest ask survives even when it alone is over budget. A tool
// result moves with the assistant message that called it, since an
// orphaned result fails at the provider.
func RewriteMargoForBudget(msgs []margo.Message, systemPrompt string, budget int) []margo.Message {
	if budget <= 0 || len(msgs) == 0 {
		return msgs
	}
	threshold := int(float64(budget) * (1 - outputReserveRatio))
	systemCost := len(systemPrompt) / 4
	if estimateTotalMargo(msgs)+systemCost <= threshold {
		return msgs
	}

	groups := groupTurnsMargo(msgs)
	if len(groups) <= 1 {
		return msgs
	}

	for len(groups) > 1 {
		var trimmed []margo.Message
		for _, g := range groups[1:] {
			trimmed = append(trimmed, g...)
		}
		if estimateTotalMargo(trimmed)+systemCost <= threshold {
			return trimmed
		}
		groups = groups[1:]
	}

	if len(groups) == 1 {
		return groups[0]
	}
	return nil
}

// imageBytesPerToken approximates an image's prompt cost from its
// encoded size. Providers price images by pixel count, which we would
// have to decode the image to learn; encoded size is the proxy that is
// free to compute. Deliberately aggressive — over-estimating trims a
// turn early, under-estimating overflows the request at the provider.
const imageBytesPerToken = 750

// minImageTokens is the floor for any image. Even a tiny icon costs a
// provider more than its byte count suggests.
const minImageTokens = 100

// estimateMargoTokens approximates a message's prompt cost, including
// its attachments. Counting only Content was the original bug: a turn
// carrying a 5 MB PDF estimated at about 4 tokens, so the rewriter
// decided a request that could not fit was comfortably under budget.
func estimateMargoTokens(m margo.Message) int {
	n := len(m.Content) / 4
	for _, p := range m.Parts {
		n += estimatePartTokens(p)
	}
	for _, tc := range m.ToolCalls {
		n += (len(tc.Name) + len(tc.Arguments)) / 4
		n += 8
	}
	return n + 4
}

// estimatePartTokens approximates one structured content part.
func estimatePartTokens(p margo.Part) int {
	switch p.Kind {
	case margo.PartText:
		return len(p.Text) / 4
	case margo.PartImage:
		n := len(p.Data) / imageBytesPerToken
		if n < minImageTokens {
			return minImageTokens
		}
		return n
	case margo.PartDocument:
		// Providers without a native document block get extracted text,
		// which margo caps at MaxExtractedDocChars. Raw bytes over-count
		// a compressed PDF, and the cap bounds the over-count.
		size := len(p.Data)
		if size > margo.MaxExtractedDocChars {
			size = margo.MaxExtractedDocChars
		}
		return size / 4
	default:
		return 0
	}
}

func estimateTotalMargo(msgs []margo.Message) int {
	total := 0
	for _, m := range msgs {
		total += estimateMargoTokens(m)
	}
	return total
}

func groupTurnsMargo(msgs []margo.Message) [][]margo.Message {
	var groups [][]margo.Message
	for _, m := range msgs {
		switch m.Role {
		case margo.RoleUser, margo.RoleAssistant, margo.RoleSystem:
			groups = append(groups, []margo.Message{m})
		case margo.RoleTool:
			if len(groups) == 0 {
				groups = append(groups, []margo.Message{m})
			} else {
				groups[len(groups)-1] = append(groups[len(groups)-1], m)
			}
		default:
			groups = append(groups, []margo.Message{m})
		}
	}
	return groups
}
