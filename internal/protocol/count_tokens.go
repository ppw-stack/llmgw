package protocol

import (
	"encoding/json"
	"fmt"
	"unicode/utf8"
)

const (
	// estimatedTokensPerImage approximates an Anthropic image block when no
	// upstream tokenizer is available.
	estimatedTokensPerImage = 1000
)

// EstimateAnthropicInputTokens provides a local token estimate for
// /anthropic/v1/messages/count_tokens when the selected upstream does not
// expose a native Anthropic count_tokens endpoint (for example OpenAI-only
// providers like WorkBuddy).
func EstimateAnthropicInputTokens(body []byte) (int64, error) {
	req, err := DecodeAnthropicRequest(body)
	if err != nil {
		return 0, fmt.Errorf("estimate anthropic input tokens: %w", err)
	}
	var total float64
	for _, p := range req.System {
		total += estimatePartTokens(p)
	}
	for _, m := range req.Messages {
		// Small per-message framing overhead.
		total += 4
		for _, p := range m.Parts {
			total += estimatePartTokens(p)
		}
	}
	for _, t := range req.Tools {
		total += 8
		total += estimateTextTokens(t.Name)
		total += estimateTextTokens(t.Description)
		if len(t.InputSchema) > 0 {
			total += estimateTextTokens(string(t.InputSchema))
		}
	}
	n := int64(total + 0.5)
	if n < 1 && (len(req.System) > 0 || len(req.Messages) > 0 || len(req.Tools) > 0) {
		n = 1
	}
	return n, nil
}

func estimatePartTokens(p IRContentPart) float64 {
	switch p.Type {
	case PartText:
		return estimateTextTokens(p.Text)
	case PartThinking:
		return estimateTextTokens(p.Thinking)
	case PartRedactedThinking:
		return estimateTextTokens(p.Data) / 2
	case PartImage:
		return estimatedTokensPerImage
	case PartToolUse:
		return 8 + estimateTextTokens(p.ToolName) + estimateTextTokens(string(p.ToolInput))
	case PartToolResult:
		sum := 6.0
		for _, sub := range p.ToolContent {
			sum += estimatePartTokens(sub)
		}
		return sum
	default:
		return 0
	}
}

// estimateTextTokens distinguishes ASCII (~4 chars/token) from CJK / non-ASCII
// (~1.5 runes/token) so Chinese prompts are not wildly over- or under-counted.
func estimateTextTokens(s string) float64 {
	if s == "" {
		return 0
	}
	var asciiCount, nonASCIICount int
	for _, r := range s {
		if r < utf8.RuneSelf {
			asciiCount++
		} else {
			nonASCIICount++
		}
	}
	return float64(asciiCount)/4.0 + float64(nonASCIICount)/1.5
}

// EncodeCountTokensResponse formats the Anthropic count_tokens response body.
func EncodeCountTokensResponse(inputTokens int64) ([]byte, error) {
	return json.Marshal(struct {
		InputTokens int64 `json:"input_tokens"`
	}{InputTokens: inputTokens})
}
