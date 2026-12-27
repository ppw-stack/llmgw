package protocol

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"strings"

	"github.com/tidwall/gjson"
)

const defaultAnthropicMaxTokens = 8192

// DecodeAnthropicRequest parses an Anthropic Messages JSON request into IR.
func DecodeAnthropicRequest(body []byte) (*IRRequest, error) {
	if !gjson.ValidBytes(body) {
		return nil, fmt.Errorf("invalid JSON in Anthropic messages request")
	}
	var raw struct {
		Model         string            `json:"model"`
		System        json.RawMessage   `json:"system"`
		Messages      []json.RawMessage `json:"messages"`
		Tools         []json.RawMessage `json:"tools"`
		ToolChoice    json.RawMessage   `json:"tool_choice"`
		MaxTokens     *int              `json:"max_tokens"`
		Temperature   *float64          `json:"temperature"`
		TopP          *float64          `json:"top_p"`
		TopK          *int              `json:"top_k"`
		StopSequences []string          `json:"stop_sequences"`
		Stream        bool              `json:"stream"`
		Thinking      *struct {
			Type         string `json:"type"`
			BudgetTokens int    `json:"budget_tokens"`
		} `json:"thinking"`
		Metadata *struct {
			UserID string `json:"user_id"`
		} `json:"metadata"`
	}
	if err := json.Unmarshal(body, &raw); err != nil {
		return nil, fmt.Errorf("decode Anthropic request: %w", err)
	}
	req := &IRRequest{
		Model:       raw.Model,
		System:      decodeAnthropicContent(raw.System),
		MaxTokens:   raw.MaxTokens,
		Temperature: raw.Temperature,
		TopP:        raw.TopP,
		TopK:        raw.TopK,
		Stop:        raw.StopSequences,
		Stream:      raw.Stream,
	}
	if raw.Metadata != nil {
		req.User = raw.Metadata.UserID
	}
	if raw.Thinking != nil && raw.Thinking.Type != "" {
		req.Thinking = &IRThinking{
			Mode:         raw.Thinking.Type,
			BudgetTokens: raw.Thinking.BudgetTokens,
		}
	}

	for _, rawMsg := range raw.Messages {
		var m struct {
			Role    string          `json:"role"`
			Content json.RawMessage `json:"content"`
		}
		if err := json.Unmarshal(rawMsg, &m); err != nil {
			return nil, fmt.Errorf("decode Anthropic message: %w", err)
		}
		parts := decodeAnthropicContent(m.Content)
		if len(parts) == 0 {
			continue
		}
		role := m.Role
		if role != "assistant" {
			role = "user"
		}
		req.Messages = append(req.Messages, IRMessage{Role: role, Parts: parts})
	}

	for _, rawTool := range raw.Tools {
		var t struct {
			Name        string          `json:"name"`
			Description string          `json:"description"`
			InputSchema json.RawMessage `json:"input_schema"`
		}
		if err := json.Unmarshal(rawTool, &t); err != nil || t.Name == "" {
			continue
		}
		schema := t.InputSchema
		if len(trimSpaceBytes(schema)) == 0 {
			schema = json.RawMessage(`{"type":"object","properties":{}}`)
		}
		req.Tools = append(req.Tools, IRTool{
			Name:        t.Name,
			Description: t.Description,
			InputSchema: schema,
		})
	}

	if len(raw.ToolChoice) > 0 && !bytes.Equal(trimSpaceBytes(raw.ToolChoice), []byte("null")) {
		var tc struct {
			Type                   string `json:"type"`
			Name                   string `json:"name"`
			DisableParallelToolUse *bool  `json:"disable_parallel_tool_use"`
		}
		if err := json.Unmarshal(raw.ToolChoice, &tc); err == nil && tc.Type != "" {
			mode := tc.Type
			if mode == "any" {
				mode = "required"
			}
			req.ToolChoice = &IRToolChoice{
				Mode:                   mode,
				Name:                   tc.Name,
				DisableParallelToolUse: tc.DisableParallelToolUse,
			}
		}
	}

	return req, nil
}

func decodeAnthropicContent(raw json.RawMessage) []IRContentPart {
	trimmed := trimSpaceBytes(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return nil
	}
	var text string
	if err := json.Unmarshal(trimmed, &text); err == nil {
		if text == "" {
			return nil
		}
		return []IRContentPart{{Type: PartText, Text: text}}
	}
	var blocks []struct {
		Type      string          `json:"type"`
		Text      string          `json:"text"`
		Thinking  string          `json:"thinking"`
		Signature string          `json:"signature"`
		Data      string          `json:"data"`
		ID        string          `json:"id"`
		Name      string          `json:"name"`
		Input     json.RawMessage `json:"input"`
		ToolUseID string          `json:"tool_use_id"`
		Content   json.RawMessage `json:"content"`
		IsError   bool            `json:"is_error"`
		Source    *struct {
			Type      string `json:"type"`
			MediaType string `json:"media_type"`
			Data      string `json:"data"`
			URL       string `json:"url"`
		} `json:"source"`
	}
	if err := json.Unmarshal(trimmed, &blocks); err != nil {
		return nil
	}
	out := make([]IRContentPart, 0, len(blocks))
	for _, b := range blocks {
		switch b.Type {
		case "text":
			if b.Text != "" {
				out = append(out, IRContentPart{Type: PartText, Text: b.Text})
			}
		case "thinking":
			out = append(out, IRContentPart{
				Type:      PartThinking,
				Thinking:  b.Thinking,
				Signature: b.Signature,
			})
		case "redacted_thinking":
			out = append(out, IRContentPart{
				Type: PartRedactedThinking,
				Data: b.Data,
			})
		case "image":
			if b.Source != nil {
				if b.Source.Type == "url" && b.Source.URL != "" {
					out = append(out, IRContentPart{Type: PartImage, URL: b.Source.URL})
				} else if b.Source.Data != "" {
					out = append(out, IRContentPart{
						Type:       PartImage,
						MediaType:  b.Source.MediaType,
						Base64Data: b.Source.Data,
					})
				}
			}
		case "tool_use":
			out = append(out, IRContentPart{
				Type:      PartToolUse,
				ToolID:    b.ID,
				ToolName:  b.Name,
				ToolInput: normalizeJSONObject(b.Input),
			})
		case "tool_result":
			out = append(out, IRContentPart{
				Type:        PartToolResult,
				ToolUseID:   b.ToolUseID,
				ToolContent: decodeAnthropicContent(b.Content),
				IsError:     b.IsError,
			})
		}
	}
	return out
}

// EncodeAnthropicRequest encodes an IRRequest into an Anthropic Messages JSON
// payload.
func EncodeAnthropicRequest(req *IRRequest, upstreamModel string, forceStream bool) ([]byte, error) {
	maxTokens := defaultAnthropicMaxTokens
	if req.MaxTokens != nil && *req.MaxTokens > 0 {
		maxTokens = *req.MaxTokens
	}
	payload := map[string]any{
		"model":      upstreamModel,
		"max_tokens": maxTokens,
		"stream":     req.Stream || forceStream,
	}

	if len(req.System) > 0 {
		sysBlocks := make([]map[string]any, 0, len(req.System))
		for _, p := range req.System {
			if p.Type == PartText && p.Text != "" {
				sysBlocks = append(sysBlocks, map[string]any{
					"type": "text",
					"text": p.Text,
				})
			}
		}
		if len(sysBlocks) > 0 {
			payload["system"] = sysBlocks
		}
	}

	// Merge adjacent same-role messages (for example consecutive tool results)
	// so Anthropic's alternating user/assistant rule is always satisfied.
	type anthroMsg struct {
		Role    string
		Content []map[string]any
	}
	var merged []anthroMsg
	for _, m := range req.Messages {
		role := "user"
		if m.Role == "assistant" {
			role = "assistant"
		}
		blocks := encodeAnthropicContentBlocks(m.Parts)
		if len(blocks) == 0 {
			continue
		}
		if n := len(merged); n > 0 && merged[n-1].Role == role {
			merged[n-1].Content = append(merged[n-1].Content, blocks...)
		} else {
			merged = append(merged, anthroMsg{Role: role, Content: blocks})
		}
	}
	msgs := make([]map[string]any, 0, len(merged))
	for _, m := range merged {
		msgs = append(msgs, map[string]any{
			"role":    m.Role,
			"content": m.Content,
		})
	}
	payload["messages"] = msgs

	if len(req.Tools) > 0 {
		tools := make([]map[string]any, 0, len(req.Tools))
		for _, t := range req.Tools {
			schema := t.InputSchema
			if len(trimSpaceBytes(schema)) == 0 {
				schema = json.RawMessage(`{"type":"object","properties":{}}`)
			}
			item := map[string]any{
				"name":         t.Name,
				"input_schema": schema,
			}
			if t.Description != "" {
				item["description"] = t.Description
			}
			tools = append(tools, item)
		}
		payload["tools"] = tools
	}

	if req.ToolChoice != nil {
		tc := map[string]any{}
		switch req.ToolChoice.Mode {
		case "auto":
			tc["type"] = "auto"
		case "none":
			tc["type"] = "none"
		case "required":
			tc["type"] = "any"
		case "tool":
			if req.ToolChoice.Name != "" {
				tc["type"] = "tool"
				tc["name"] = req.ToolChoice.Name
			}
		}
		if len(tc) > 0 {
			if req.ToolChoice.DisableParallelToolUse != nil {
				tc["disable_parallel_tool_use"] = *req.ToolChoice.DisableParallelToolUse
			}
			payload["tool_choice"] = tc
		}
	}

	if req.Temperature != nil {
		payload["temperature"] = *req.Temperature
	}
	if req.TopP != nil {
		payload["top_p"] = *req.TopP
	}
	if req.TopK != nil {
		payload["top_k"] = *req.TopK
	}
	if len(req.Stop) > 0 {
		payload["stop_sequences"] = req.Stop
	}
	if req.User != "" {
		payload["metadata"] = map[string]any{"user_id": req.User}
	}
	if req.Thinking != nil && req.Thinking.Mode == "enabled" {
		budget := req.Thinking.BudgetTokens
		if budget <= 0 {
			budget = effortToBudgetTokens(req.Thinking.Effort)
		}
		if budget > 0 {
			if maxTokens <= budget {
				if req.MaxTokens != nil && *req.MaxTokens > 0 {
					// Preserve client-specified max_tokens by lowering the thinking budget.
					budget = maxTokens - 1024
					if budget < 1024 {
						budget = 0
					}
				} else {
					payload["max_tokens"] = budget + 1024
				}
			}
			if budget > 0 {
				payload["thinking"] = map[string]any{
					"type":          "enabled",
					"budget_tokens": budget,
				}
			}
		}
	}

	return json.Marshal(payload)
}

func effortToBudgetTokens(effort string) int {
	switch strings.ToLower(strings.TrimSpace(effort)) {
	case "low":
		return 2048
	case "medium":
		return 8192
	case "high":
		return 16384
	case "xhigh":
		return 24576
	default:
		return 0
	}
}

func encodeAnthropicContentBlocks(parts []IRContentPart) []map[string]any {
	out := make([]map[string]any, 0, len(parts))
	for _, p := range parts {
		switch p.Type {
		case PartText:
			if p.Text != "" {
				out = append(out, map[string]any{"type": "text", "text": p.Text})
			}
		case PartThinking:
			if p.Thinking != "" {
				block := map[string]any{
					"type":     "thinking",
					"thinking": p.Thinking,
				}
				if p.Signature != "" {
					block["signature"] = p.Signature
				}
				out = append(out, block)
			}
		case PartRedactedThinking:
			if p.Data != "" {
				out = append(out, map[string]any{
					"type": "redacted_thinking",
					"data": p.Data,
				})
			}
		case PartImage:
			if p.Base64Data != "" {
				mt := p.MediaType
				if mt == "" {
					mt = "image/png"
				}
				out = append(out, map[string]any{
					"type": "image",
					"source": map[string]any{
						"type":       "base64",
						"media_type": mt,
						"data":       p.Base64Data,
					},
				})
			} else if p.URL != "" {
				out = append(out, map[string]any{
					"type": "image",
					"source": map[string]any{
						"type": "url",
						"url":  p.URL,
					},
				})
			}
		case PartToolUse:
			id := p.ToolID
			if id == "" {
				id = randomID("toolu_")
			}
			out = append(out, map[string]any{
				"type":  "tool_use",
				"id":    id,
				"name":  p.ToolName,
				"input": normalizeJSONObject(p.ToolInput),
			})
		case PartToolResult:
			tr := map[string]any{
				"type":        "tool_result",
				"tool_use_id": p.ToolUseID,
			}
			if p.IsError {
				tr["is_error"] = true
			}
			subBlocks := encodeAnthropicContentBlocks(p.ToolContent)
			if len(subBlocks) > 0 {
				tr["content"] = subBlocks
			} else {
				tr["content"] = ""
			}
			out = append(out, tr)
		}
	}
	return out
}

// AnthropicStreamDecoder parses Anthropic Messages SSE frames into IREvents.
type AnthropicStreamDecoder struct {
	blockToolIdx  map[int]int // content_block index -> dense tool index
	nextToolIdx   int
	sawStopReason bool
	sawMsgStop    bool
	stopReason    StopReason
	usage         IRUsage
	ended         bool
}

// NewAnthropicStreamDecoder constructs a new Anthropic SSE decoder.
func NewAnthropicStreamDecoder() *AnthropicStreamDecoder {
	return &AnthropicStreamDecoder{
		blockToolIdx: make(map[int]int),
	}
}

// Decode processes one Anthropic SSE frame into zero or more IREvents.
func (d *AnthropicStreamDecoder) Decode(frame SSEFrame, emit func(IREvent)) {
	data := trimSpaceBytes(frame.Data)
	if len(data) == 0 || !gjson.ValidBytes(data) {
		return
	}
	evType := gjson.GetBytes(data, "type").String()
	if evType == "" {
		evType = frame.Event
	}
	switch evType {
	case "message_start":
		msg := gjson.GetBytes(data, "message")
		u := parseAnthropicUsageJSON(msg.Get("usage"))
		d.usage.Merge(u)
		emit(IREvent{
			Type:  EventMessageStart,
			ID:    msg.Get("id").String(),
			Model: msg.Get("model").String(),
			Usage: u,
		})

	case "content_block_start":
		idx := int(gjson.GetBytes(data, "index").Int())
		cb := gjson.GetBytes(data, "content_block")
		switch cb.Get("type").String() {
		case "tool_use":
			toolIdx := d.nextToolIdx
			d.nextToolIdx++
			d.blockToolIdx[idx] = toolIdx
			id := cb.Get("id").String()
			if id == "" {
				id = randomID("toolu_")
			}
			emit(IREvent{
				Type:      EventToolCallStart,
				ToolIndex: toolIdx,
				ToolID:    id,
				ToolName:  cb.Get("name").String(),
			})
		case "thinking":
			if t := cb.Get("thinking").String(); t != "" {
				emit(IREvent{Type: EventThinkingDelta, Thinking: t})
			}
		case "text":
			if t := cb.Get("text").String(); t != "" {
				emit(IREvent{Type: EventTextDelta, Text: t})
			}
		}

	case "content_block_delta":
		idx := int(gjson.GetBytes(data, "index").Int())
		delta := gjson.GetBytes(data, "delta")
		switch delta.Get("type").String() {
		case "text_delta":
			if t := delta.Get("text").String(); t != "" {
				emit(IREvent{Type: EventTextDelta, Text: t})
			}
		case "thinking_delta":
			if t := delta.Get("thinking").String(); t != "" {
				emit(IREvent{Type: EventThinkingDelta, Thinking: t})
			}
		case "signature_delta":
			if s := delta.Get("signature").String(); s != "" {
				emit(IREvent{Type: EventThinkingSignature, Signature: s})
			}
		case "input_json_delta":
			if pj := delta.Get("partial_json").String(); pj != "" {
				toolIdx, ok := d.blockToolIdx[idx]
				if !ok {
					toolIdx = d.nextToolIdx
					d.nextToolIdx++
					d.blockToolIdx[idx] = toolIdx
				}
				emit(IREvent{
					Type:           EventToolCallDelta,
					ToolIndex:      toolIdx,
					ArgumentsDelta: pj,
				})
			}
		}

	case "message_delta":
		if sr := gjson.GetBytes(data, "delta.stop_reason").String(); sr != "" {
			d.stopReason = mapAnthropicStopReason(sr)
			d.sawStopReason = true
		}
		if uObj := gjson.GetBytes(data, "usage"); uObj.Exists() && uObj.IsObject() {
			u := parseAnthropicUsageJSON(uObj)
			d.usage.Merge(u)
			emit(IREvent{Type: EventUsage, Usage: u})
		}

	case "message_stop":
		d.sawMsgStop = true
		d.emitEnd(emit)

	case "error":
		errObj := gjson.GetBytes(data, "error")
		emit(IREvent{
			Type:       EventError,
			ErrType:    errObj.Get("type").String(),
			ErrMessage: errObj.Get("message").String(),
		})
	}
}

// Finish emits EventMessageEnd if the stream saw a stop reason or message_stop.
func (d *AnthropicStreamDecoder) Finish(emit func(IREvent)) {
	if d.sawMsgStop || d.sawStopReason {
		d.emitEnd(emit)
	}
}

func (d *AnthropicStreamDecoder) emitEnd(emit func(IREvent)) {
	if d.ended {
		return
	}
	d.ended = true
	stop := d.stopReason
	if stop == StopUnknown {
		stop = StopEndTurn
	}
	emit(IREvent{
		Type:       EventMessageEnd,
		StopReason: stop,
		Usage:      d.usage,
	})
}

func parseAnthropicUsageJSON(u gjson.Result) IRUsage {
	if !u.Exists() || !u.IsObject() {
		return IRUsage{}
	}
	return IRUsage{
		NonCachedInputTokens: u.Get("input_tokens").Int(),
		OutputTokens:         u.Get("output_tokens").Int(),
		CacheReadTokens:      u.Get("cache_read_input_tokens").Int(),
		CacheWriteTokens:     u.Get("cache_creation_input_tokens").Int(),
		Seen:                 true,
	}
}

func mapAnthropicStopReason(sr string) StopReason {
	switch sr {
	case "end_turn":
		return StopEndTurn
	case "max_tokens":
		return StopMaxTokens
	case "tool_use":
		return StopToolUse
	case "stop_sequence":
		return StopSequence
	case "refusal":
		return StopRefusal
	default:
		return StopUnknown
	}
}

func stopReasonToAnthropic(sr StopReason) string {
	switch sr {
	case StopMaxTokens:
		return "max_tokens"
	case StopToolUse:
		return "tool_use"
	case StopSequence:
		return "stop_sequence"
	case StopRefusal:
		return "refusal"
	default:
		return "end_turn"
	}
}

// EncodeAnthropicResponse encodes a completed IRResponse into an Anthropic
// Messages JSON response.
func EncodeAnthropicResponse(resp *IRResponse, clientModel string) ([]byte, error) {
	id := resp.ID
	if id == "" {
		id = randomID("msg_")
	}
	model := clientModel
	if model == "" {
		model = resp.Model
	}
	content := make([]map[string]any, 0, len(resp.Parts))
	for _, p := range resp.Parts {
		switch p.Type {
		case PartThinking:
			blk := map[string]any{
				"type":     "thinking",
				"thinking": p.Thinking,
			}
			if p.Signature != "" {
				blk["signature"] = p.Signature
			}
			content = append(content, blk)
		case PartText:
			content = append(content, map[string]any{
				"type": "text",
				"text": p.Text,
			})
		case PartToolUse:
			content = append(content, map[string]any{
				"type":  "tool_use",
				"id":    p.ToolID,
				"name":  p.ToolName,
				"input": normalizeJSONObject(p.ToolInput),
			})
		}
	}
	if len(content) == 0 {
		content = append(content, map[string]any{"type": "text", "text": ""})
	}
	out := map[string]any{
		"id":            id,
		"type":          "message",
		"role":          "assistant",
		"model":         model,
		"content":       content,
		"stop_reason":   stopReasonToAnthropic(resp.StopReason),
		"stop_sequence": nil,
		"usage":         anthropicUsageObject(resp.Usage),
	}
	return json.Marshal(out)
}

func anthropicUsageObject(u IRUsage) map[string]any {
	obj := map[string]any{
		"input_tokens":  u.NonCachedInputTokens,
		"output_tokens": u.OutputTokens,
	}
	if u.CacheReadTokens > 0 {
		obj["cache_read_input_tokens"] = u.CacheReadTokens
	}
	if u.CacheWriteTokens > 0 {
		obj["cache_creation_input_tokens"] = u.CacheWriteTokens
	}
	return obj
}

type anthropicBlockKind int

const (
	anthroBlockNone anthropicBlockKind = iota
	anthroBlockThinking
	anthroBlockText
	anthroBlockTool
)

// AnthropicStreamEncoder translates IREvents into a spec-compliant Anthropic
// Messages SSE stream, ensuring event names match JSON data.type and every
// opened content block is cleanly stopped before the next block or message_delta.
type AnthropicStreamEncoder struct {
	w              io.Writer
	flush          func()
	id             string
	model          string
	started        bool
	finished       bool
	openKind       anthropicBlockKind
	openToolIdx    int
	nextBlockIndex int
	curBlockIndex  int
	toolBlocks     map[int]int // toolIndex -> anthropic content block index
	usage          IRUsage
	written        int64
	onFirstByte    func()
	firstSent      bool
}

// NewAnthropicStreamEncoder creates an Anthropic Messages SSE encoder.
func NewAnthropicStreamEncoder(w io.Writer, flush func(), clientModel string, onFirstByte func()) *AnthropicStreamEncoder {
	return &AnthropicStreamEncoder{
		w:           w,
		flush:       flush,
		id:          randomID("msg_"),
		model:       clientModel,
		openToolIdx: -1,
		toolBlocks:  make(map[int]int),
		onFirstByte: onFirstByte,
	}
}

// Written returns the total number of bytes written to the client stream.
func (e *AnthropicStreamEncoder) Written() int64 { return e.written }

// Usage returns the accumulated usage observed while encoding.
func (e *AnthropicStreamEncoder) Usage() IRUsage { return e.usage }

// Encode translates one IREvent into zero or more Anthropic SSE frames.
func (e *AnthropicStreamEncoder) Encode(ev IREvent) error {
	switch ev.Type {
	case EventMessageStart:
		if ev.ID != "" {
			e.id = ev.ID
		}
		if e.model == "" && ev.Model != "" {
			e.model = ev.Model
		}
		e.usage.Merge(ev.Usage)
		return e.ensureMessageStart()

	case EventThinkingDelta:
		if ev.Thinking == "" {
			return nil
		}
		if err := e.ensureBlock(anthroBlockThinking, -1, "", ""); err != nil {
			return err
		}
		return e.writeEvent("content_block_delta", map[string]any{
			"type":  "content_block_delta",
			"index": e.curBlockIndex,
			"delta": map[string]any{
				"type":     "thinking_delta",
				"thinking": ev.Thinking,
			},
		})

	case EventThinkingSignature:
		if ev.Signature == "" {
			return nil
		}
		if err := e.ensureBlock(anthroBlockThinking, -1, "", ""); err != nil {
			return err
		}
		return e.writeEvent("content_block_delta", map[string]any{
			"type":  "content_block_delta",
			"index": e.curBlockIndex,
			"delta": map[string]any{
				"type":      "signature_delta",
				"signature": ev.Signature,
			},
		})

	case EventTextDelta:
		if ev.Text == "" {
			return nil
		}
		if err := e.ensureBlock(anthroBlockText, -1, "", ""); err != nil {
			return err
		}
		return e.writeEvent("content_block_delta", map[string]any{
			"type":  "content_block_delta",
			"index": e.curBlockIndex,
			"delta": map[string]any{
				"type": "text_delta",
				"text": ev.Text,
			},
		})

	case EventToolCallStart:
		return e.ensureBlock(anthroBlockTool, ev.ToolIndex, ev.ToolID, ev.ToolName)

	case EventToolCallDelta:
		if ev.ArgumentsDelta == "" {
			return nil
		}
		if err := e.ensureBlock(anthroBlockTool, ev.ToolIndex, ev.ToolID, ev.ToolName); err != nil {
			return err
		}
		return e.writeEvent("content_block_delta", map[string]any{
			"type":  "content_block_delta",
			"index": e.curBlockIndex,
			"delta": map[string]any{
				"type":         "input_json_delta",
				"partial_json": ev.ArgumentsDelta,
			},
		})

	case EventUsage:
		e.usage.Merge(ev.Usage)
		return nil

	case EventMessageEnd:
		if e.finished {
			return nil
		}
		e.finished = true
		e.usage.Merge(ev.Usage)
		if err := e.ensureMessageStart(); err != nil {
			return err
		}
		if err := e.closeOpenBlock(); err != nil {
			return err
		}
		if err := e.writeEvent("message_delta", map[string]any{
			"type": "message_delta",
			"delta": map[string]any{
				"stop_reason":   stopReasonToAnthropic(ev.StopReason),
				"stop_sequence": nil,
			},
			"usage": anthropicUsageObject(e.usage),
		}); err != nil {
			return err
		}
		return e.writeEvent("message_stop", map[string]any{
			"type": "message_stop",
		})

	case EventError:
		errType := ev.ErrType
		if errType == "" {
			errType = "api_error"
		}
		return e.writeEvent("error", map[string]any{
			"type": "error",
			"error": map[string]any{
				"type":    errType,
				"message": ev.ErrMessage,
			},
		})
	}
	return nil
}

func (e *AnthropicStreamEncoder) ensureMessageStart() error {
	if e.started {
		return nil
	}
	e.started = true
	return e.writeEvent("message_start", map[string]any{
		"type": "message_start",
		"message": map[string]any{
			"id":            e.id,
			"type":          "message",
			"role":          "assistant",
			"model":         e.model,
			"content":       []any{},
			"stop_reason":   nil,
			"stop_sequence": nil,
			"usage":         anthropicUsageObject(e.usage),
		},
	})
}

func (e *AnthropicStreamEncoder) ensureBlock(kind anthropicBlockKind, toolIdx int, toolID, toolName string) error {
	if err := e.ensureMessageStart(); err != nil {
		return err
	}
	if e.openKind == kind && (kind != anthroBlockTool || e.openToolIdx == toolIdx) {
		return nil
	}
	if err := e.closeOpenBlock(); err != nil {
		return err
	}
	idx := e.nextBlockIndex
	e.nextBlockIndex++
	e.curBlockIndex = idx
	e.openKind = kind
	e.openToolIdx = toolIdx

	var cb map[string]any
	switch kind {
	case anthroBlockThinking:
		cb = map[string]any{"type": "thinking", "thinking": ""}
	case anthroBlockText:
		cb = map[string]any{"type": "text", "text": ""}
	case anthroBlockTool:
		if toolID == "" {
			toolID = randomID("toolu_")
		}
		e.toolBlocks[toolIdx] = idx
		cb = map[string]any{
			"type":  "tool_use",
			"id":    toolID,
			"name":  toolName,
			"input": map[string]any{},
		}
	}
	return e.writeEvent("content_block_start", map[string]any{
		"type":          "content_block_start",
		"index":         idx,
		"content_block": cb,
	})
}

func (e *AnthropicStreamEncoder) closeOpenBlock() error {
	if e.openKind == anthroBlockNone {
		return nil
	}
	idx := e.curBlockIndex
	e.openKind = anthroBlockNone
	e.openToolIdx = -1
	return e.writeEvent("content_block_stop", map[string]any{
		"type":  "content_block_stop",
		"index": idx,
	})
}

func (e *AnthropicStreamEncoder) writeEvent(name string, payload any) error {
	raw, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	if !e.firstSent {
		e.firstSent = true
		if e.onFirstByte != nil {
			e.onFirstByte()
		}
	}
	frame := fmt.Sprintf("event: %s\ndata: %s\n\n", name, raw)
	n, err := io.WriteString(e.w, frame)
	e.written += int64(n)
	if err != nil {
		return err
	}
	if e.flush != nil {
		e.flush()
	}
	return nil
}
