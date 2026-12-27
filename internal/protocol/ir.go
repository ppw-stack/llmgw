// Package protocol translates requests and responses between OpenAI Chat
// Completions, OpenAI Responses, and Anthropic Messages wire formats through
// a protocol-agnostic intermediate representation (IR).
package protocol

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"sync/atomic"
	"time"
)

// WireProtocol identifies a concrete HTTP/SSE wire format.
type WireProtocol string

const (
	WireOpenAIChat      WireProtocol = "openai_chat"
	WireOpenAIResponses WireProtocol = "openai_responses"
	WireAnthropic       WireProtocol = "anthropic"
)

// StopReason is the normalized finish reason of a model generation.
type StopReason string

const (
	StopUnknown   StopReason = ""
	StopEndTurn   StopReason = "end_turn"
	StopMaxTokens StopReason = "max_tokens"
	StopToolUse   StopReason = "tool_use"
	StopSequence  StopReason = "stop_sequence"
	StopRefusal   StopReason = "refusal"
)

// Sentinel errors returned by translation and stream aggregation.
var (
	// ErrTruncatedStream indicates the upstream stream ended before emitting a
	// valid completion marker (such as OpenAI [DONE]/finish_reason or Anthropic
	// message_stop/stop_reason). Callers must not return a 200 OK with a
	// truncated body.
	ErrTruncatedStream = errors.New("upstream stream ended before completion")

	// ErrResponseTooLarge indicates an aggregated upstream SSE stream exceeded
	// the maximum allowed response size.
	ErrResponseTooLarge = errors.New("upstream stream response exceeded size limit")

	// ErrUnsupportedFeature indicates the client request relies on a stateful
	// or protocol-specific feature that cannot be faithfully translated.
	ErrUnsupportedFeature = errors.New("unsupported feature on translated path")
)

// UnsupportedFeatureError wraps ErrUnsupportedFeature with a client-safe
// explanation.
type UnsupportedFeatureError struct {
	Message string
}

func (e *UnsupportedFeatureError) Error() string { return e.Message }
func (e *UnsupportedFeatureError) Unwrap() error { return ErrUnsupportedFeature }

// StreamEventError represents an explicit error event emitted inside an
// upstream SSE stream.
type StreamEventError struct {
	Type    string
	Message string
}

func (e *StreamEventError) Error() string {
	if e.Type != "" {
		return fmt.Sprintf("upstream stream error (%s): %s", e.Type, e.Message)
	}
	return fmt.Sprintf("upstream stream error: %s", e.Message)
}

// IRUsage tracks token accounting without double-counting cached tokens across
// protocols. NonCachedInputTokens follows Anthropic's input_tokens semantics
// (excluding cache read and cache creation); TotalInputTokens returns OpenAI's
// prompt_tokens/input_tokens total.
type IRUsage struct {
	NonCachedInputTokens int64
	OutputTokens         int64
	CacheReadTokens      int64
	CacheWriteTokens     int64
	Seen                 bool
}

// TotalInputTokens returns total input tokens (OpenAI prompt_tokens semantics).
func (u IRUsage) TotalInputTokens() int64 {
	return u.NonCachedInputTokens + u.CacheReadTokens + u.CacheWriteTokens
}

// Merge overlays non-zero counters from other onto u.
func (u *IRUsage) Merge(other IRUsage) {
	if !other.Seen {
		return
	}
	u.Seen = true
	if other.NonCachedInputTokens > 0 {
		u.NonCachedInputTokens = other.NonCachedInputTokens
	}
	if other.OutputTokens > 0 {
		u.OutputTokens = other.OutputTokens
	}
	if other.CacheReadTokens > 0 {
		u.CacheReadTokens = other.CacheReadTokens
	}
	if other.CacheWriteTokens > 0 {
		u.CacheWriteTokens = other.CacheWriteTokens
	}
}

// UsageFromOpenAI converts OpenAI total prompt/completion/cached counters into
// normalized IRUsage.
func UsageFromOpenAI(totalPrompt, completion, cacheRead int64) IRUsage {
	if cacheRead < 0 {
		cacheRead = 0
	}
	nonCached := totalPrompt - cacheRead
	if nonCached < 0 {
		nonCached = 0
	}
	return IRUsage{
		NonCachedInputTokens: nonCached,
		OutputTokens:         completion,
		CacheReadTokens:      cacheRead,
		Seen:                 true,
	}
}

// PartType identifies one element inside a message's content list.
type PartType string

const (
	PartText             PartType = "text"
	PartThinking         PartType = "thinking"
	PartRedactedThinking PartType = "redacted_thinking"
	PartImage            PartType = "image"
	PartToolUse          PartType = "tool_use"
	PartToolResult       PartType = "tool_result"
)

// IRContentPart is one structured piece of a message.
type IRContentPart struct {
	Type PartType

	// Text holds plain text (PartText).
	Text string

	// Thinking & Signature hold reasoning content (PartThinking).
	Thinking  string
	Signature string

	// Data holds opaque payload for PartRedactedThinking.
	Data string

	// Image fields (PartImage). Either Base64Data+MediaType or URL is set.
	MediaType  string
	Base64Data string
	URL        string

	// Tool call fields (PartToolUse).
	ToolID    string
	ToolName  string
	ToolInput json.RawMessage

	// Tool result fields (PartToolResult).
	ToolUseID   string
	ToolContent []IRContentPart
	IsError     bool
}

// IRMessage is one turn in a conversation.
type IRMessage struct {
	Role  string // "user" | "assistant" | "tool"
	Parts []IRContentPart
}

// IRTool is one function/tool declaration.
type IRTool struct {
	Name        string
	Description string
	InputSchema json.RawMessage
}

// IRToolChoice controls how the model picks tools.
type IRToolChoice struct {
	Mode                   string // "auto" | "none" | "required" | "tool"
	Name                   string // set when Mode == "tool"
	DisableParallelToolUse *bool
}

// IRThinking configures extended thinking / reasoning.
type IRThinking struct {
	Mode         string // "enabled" | "disabled" | "adaptive"
	BudgetTokens int
	Effort       string // "low" | "medium" | "high" | "xhigh"
}

// IRRequest is the normalized representation of a chat/messages/responses call.
type IRRequest struct {
	Model       string
	System      []IRContentPart
	Messages    []IRMessage
	Tools       []IRTool
	ToolChoice  *IRToolChoice
	MaxTokens   *int
	Temperature *float64
	TopP        *float64
	TopK        *int
	Stop        []string
	Stream      bool
	Thinking    *IRThinking
	User        string
}

// IRResponse is the normalized representation of a completed model response.
type IRResponse struct {
	ID         string
	Model      string
	Parts      []IRContentPart
	StopReason StopReason
	Usage      IRUsage
}

// EventType identifies a normalized streaming event.
type EventType string

const (
	EventMessageStart      EventType = "message_start"
	EventTextDelta         EventType = "text_delta"
	EventThinkingDelta     EventType = "thinking_delta"
	EventThinkingSignature EventType = "thinking_signature"
	EventToolCallStart     EventType = "tool_call_start"
	EventToolCallDelta     EventType = "tool_call_delta"
	EventUsage             EventType = "usage"
	EventMessageEnd        EventType = "message_end"
	EventError             EventType = "error"
)

// IREvent is one unit of streaming output produced by a StreamDecoder and
// consumed by a StreamEncoder or Aggregator.
type IREvent struct {
	Type           EventType
	ID             string
	Model          string
	Text           string
	Thinking       string
	Signature      string
	ToolIndex      int
	ToolID         string
	ToolName       string
	ArgumentsDelta string
	StopReason     StopReason
	Usage          IRUsage
	ErrType        string
	ErrMessage     string
}

var fallbackIDSeq atomic.Uint64

// randomID generates a short hex-suffixed identifier when an upstream omits
// response or tool-call IDs.
func randomID(prefix string) string {
	var b [12]byte
	if _, err := rand.Read(b[:]); err != nil {
		seq := fallbackIDSeq.Add(1)
		return fmt.Sprintf("%s%x%x", prefix, time.Now().UnixNano(), seq)
	}
	return prefix + hex.EncodeToString(b[:])
}

// normalizeJSONObject ensures raw is a valid JSON object (for Anthropic
// tool_use.input and OpenAI tool_calls arguments). Empty inputs become "{}".
// Malformed inputs are wrapped in {"_raw": ...} so downstream SDKs never fail
// to parse the translated payload.
func normalizeJSONObject(raw []byte) json.RawMessage {
	trimmed := trimSpaceBytes(raw)
	if len(trimmed) == 0 {
		return json.RawMessage(`{}`)
	}
	if json.Valid(trimmed) && trimmed[0] == '{' {
		cp := make([]byte, len(trimmed))
		copy(cp, trimmed)
		return json.RawMessage(cp)
	}
	if json.Valid(trimmed) {
		wrapped, err := json.Marshal(map[string]json.RawMessage{"_value": json.RawMessage(trimmed)})
		if err == nil {
			return json.RawMessage(wrapped)
		}
	}
	wrapped, err := json.Marshal(map[string]string{"_raw": string(trimmed)})
	if err != nil {
		return json.RawMessage(`{}`)
	}
	return json.RawMessage(wrapped)
}

func trimSpaceBytes(b []byte) []byte {
	start := 0
	for start < len(b) && isSpace(b[start]) {
		start++
	}
	end := len(b)
	for end > start && isSpace(b[end-1]) {
		end--
	}
	return b[start:end]
}

func isSpace(c byte) bool {
	return c == ' ' || c == '\t' || c == '\r' || c == '\n'
}
