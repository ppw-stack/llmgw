package protocol

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/tidwall/gjson"
)

// DecodeChatRequest parses an OpenAI Chat Completions JSON request into IR.
func DecodeChatRequest(body []byte) (*IRRequest, error) {
	if !gjson.ValidBytes(body) {
		return nil, fmt.Errorf("invalid JSON in OpenAI chat request")
	}
	var raw struct {
		Model               string            `json:"model"`
		Messages            []json.RawMessage `json:"messages"`
		Tools               []json.RawMessage `json:"tools"`
		ToolChoice          json.RawMessage   `json:"tool_choice"`
		ParallelToolCalls   *bool             `json:"parallel_tool_calls"`
		MaxTokens           *int              `json:"max_tokens"`
		MaxCompletionTokens *int              `json:"max_completion_tokens"`
		Temperature         *float64          `json:"temperature"`
		TopP                *float64          `json:"top_p"`
		Stop                json.RawMessage   `json:"stop"`
		Stream              bool              `json:"stream"`
		ReasoningEffort     string            `json:"reasoning_effort"`
		User                string            `json:"user"`
	}
	if err := json.Unmarshal(body, &raw); err != nil {
		return nil, fmt.Errorf("decode OpenAI chat request: %w", err)
	}
	req := &IRRequest{
		Model:       raw.Model,
		MaxTokens:   raw.MaxCompletionTokens,
		Temperature: raw.Temperature,
		TopP:        raw.TopP,
		Stream:      raw.Stream,
		User:        raw.User,
	}
	if req.MaxTokens == nil {
		req.MaxTokens = raw.MaxTokens
	}
	if eff := strings.TrimSpace(raw.ReasoningEffort); eff != "" {
		req.Thinking = &IRThinking{Mode: "enabled", Effort: strings.ToLower(eff)}
	}
	if len(raw.Stop) > 0 && !bytes.Equal(trimSpaceBytes(raw.Stop), []byte("null")) {
		var single string
		if err := json.Unmarshal(raw.Stop, &single); err == nil {
			if single != "" {
				req.Stop = []string{single}
			}
		} else {
			var list []string
			if err := json.Unmarshal(raw.Stop, &list); err == nil {
				req.Stop = list
			}
		}
	}

	for _, rawMsg := range raw.Messages {
		var m struct {
			Role             string          `json:"role"`
			Content          json.RawMessage `json:"content"`
			ReasoningContent string          `json:"reasoning_content"`
			ToolCallID       string          `json:"tool_call_id"`
			ToolCalls        []struct {
				ID       string `json:"id"`
				Type     string `json:"type"`
				Function struct {
					Name      string `json:"name"`
					Arguments string `json:"arguments"`
				} `json:"function"`
			} `json:"tool_calls"`
		}
		if err := json.Unmarshal(rawMsg, &m); err != nil {
			return nil, fmt.Errorf("decode OpenAI message: %w", err)
		}
		switch m.Role {
		case "system", "developer":
			parts := decodeOpenAIContent(m.Content)
			req.System = append(req.System, parts...)
		case "tool":
			contentParts := decodeOpenAIContent(m.Content)
			req.Messages = append(req.Messages, IRMessage{
				Role: "tool",
				Parts: []IRContentPart{{
					Type:        PartToolResult,
					ToolUseID:   m.ToolCallID,
					ToolContent: contentParts,
				}},
			})
		case "assistant":
			var parts []IRContentPart
			if m.ReasoningContent != "" {
				parts = append(parts, IRContentPart{
					Type:     PartThinking,
					Thinking: m.ReasoningContent,
				})
			}
			parts = append(parts, decodeOpenAIContent(m.Content)...)
			for _, tc := range m.ToolCalls {
				id := tc.ID
				if id == "" {
					id = randomID("call_")
				}
				parts = append(parts, IRContentPart{
					Type:      PartToolUse,
					ToolID:    id,
					ToolName:  tc.Function.Name,
					ToolInput: normalizeJSONObject([]byte(tc.Function.Arguments)),
				})
			}
			if len(parts) > 0 {
				req.Messages = append(req.Messages, IRMessage{Role: "assistant", Parts: parts})
			}
		default:
			parts := decodeOpenAIContent(m.Content)
			if len(parts) > 0 {
				req.Messages = append(req.Messages, IRMessage{Role: "user", Parts: parts})
			}
		}
	}

	for _, rawTool := range raw.Tools {
		var t struct {
			Type     string `json:"type"`
			Function struct {
				Name        string          `json:"name"`
				Description string          `json:"description"`
				Parameters  json.RawMessage `json:"parameters"`
			} `json:"function"`
		}
		if err := json.Unmarshal(rawTool, &t); err != nil {
			continue
		}
		if t.Function.Name == "" {
			continue
		}
		schema := t.Function.Parameters
		if len(trimSpaceBytes(schema)) == 0 {
			schema = json.RawMessage(`{"type":"object","properties":{}}`)
		}
		req.Tools = append(req.Tools, IRTool{
			Name:        t.Function.Name,
			Description: t.Function.Description,
			InputSchema: schema,
		})
	}

	if len(raw.ToolChoice) > 0 && !bytes.Equal(trimSpaceBytes(raw.ToolChoice), []byte("null")) {
		var mode string
		if err := json.Unmarshal(raw.ToolChoice, &mode); err == nil {
			req.ToolChoice = &IRToolChoice{Mode: mode}
		} else {
			var obj struct {
				Type     string `json:"type"`
				Function struct {
					Name string `json:"name"`
				} `json:"function"`
			}
			if err := json.Unmarshal(raw.ToolChoice, &obj); err == nil && obj.Function.Name != "" {
				req.ToolChoice = &IRToolChoice{Mode: "tool", Name: obj.Function.Name}
			}
		}
	}
	if raw.ParallelToolCalls != nil && !*raw.ParallelToolCalls {
		if req.ToolChoice == nil {
			req.ToolChoice = &IRToolChoice{Mode: "auto"}
		}
		disable := true
		req.ToolChoice.DisableParallelToolUse = &disable
	}

	return req, nil
}

func decodeOpenAIContent(raw json.RawMessage) []IRContentPart {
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
		Type     string `json:"type"`
		Text     string `json:"text"`
		ImageURL *struct {
			URL string `json:"url"`
		} `json:"image_url"`
	}
	if err := json.Unmarshal(trimmed, &blocks); err != nil {
		return nil
	}
	out := make([]IRContentPart, 0, len(blocks))
	for _, b := range blocks {
		switch b.Type {
		case "text", "input_text", "output_text":
			if b.Text != "" {
				out = append(out, IRContentPart{Type: PartText, Text: b.Text})
			}
		case "image_url":
			if b.ImageURL != nil && b.ImageURL.URL != "" {
				out = append(out, parseImageURLPart(b.ImageURL.URL))
			}
		}
	}
	return out
}

func parseImageURLPart(rawURL string) IRContentPart {
	if strings.HasPrefix(rawURL, "data:") {
		if comma := strings.IndexByte(rawURL, ','); comma > 0 {
			meta := rawURL[len("data:"):comma]
			data := rawURL[comma+1:]
			if strings.HasSuffix(meta, ";base64") {
				mediaType := strings.TrimSuffix(meta, ";base64")
				if mediaType == "" {
					mediaType = "image/png"
				}
				return IRContentPart{
					Type:       PartImage,
					MediaType:  mediaType,
					Base64Data: data,
				}
			}
		}
	}
	return IRContentPart{Type: PartImage, URL: rawURL}
}

// EncodeChatRequest encodes an IRRequest into an OpenAI Chat Completions JSON
// payload. When forceStream is true, stream=true and
// stream_options.include_usage=true are set regardless of req.Stream.
func EncodeChatRequest(req *IRRequest, upstreamModel string, forceStream bool) ([]byte, error) {
	payload := map[string]any{
		"model": upstreamModel,
	}

	messages := make([]map[string]any, 0, len(req.Messages)+1)
	if len(req.System) > 0 {
		sysText := joinTextParts(req.System)
		if sysText != "" {
			messages = append(messages, map[string]any{
				"role":    "system",
				"content": sysText,
			})
		}
	}

	for _, m := range req.Messages {
		switch m.Role {
		case "assistant":
			var textParts []string
			var toolCalls []map[string]any
			for _, p := range m.Parts {
				switch p.Type {
				case PartText:
					if p.Text != "" {
						textParts = append(textParts, p.Text)
					}
				case PartToolUse:
					id := p.ToolID
					if id == "" {
						id = randomID("call_")
					}
					toolCalls = append(toolCalls, map[string]any{
						"id":   id,
						"type": "function",
						"function": map[string]any{
							"name":      p.ToolName,
							"arguments": string(normalizeJSONObject(p.ToolInput)),
						},
					})
				}
			}
			msg := map[string]any{"role": "assistant"}
			if len(textParts) > 0 {
				msg["content"] = strings.Join(textParts, "\n")
			} else if len(toolCalls) > 0 {
				msg["content"] = nil
			} else {
				continue
			}
			if len(toolCalls) > 0 {
				msg["tool_calls"] = toolCalls
			}
			messages = append(messages, msg)

		default:
			// Separate tool_result blocks into role:"tool" messages first so
			// OpenAI's assistant(tool_calls) -> tool -> user ordering holds.
			var toolResults []IRContentPart
			var userParts []IRContentPart
			for _, p := range m.Parts {
				if p.Type == PartToolResult {
					toolResults = append(toolResults, p)
				} else {
					userParts = append(userParts, p)
				}
			}
			for _, tr := range toolResults {
				content := joinTextParts(tr.ToolContent)
				if tr.IsError && content != "" && !strings.HasPrefix(content, "Error:") {
					content = "Error: " + content
				}
				messages = append(messages, map[string]any{
					"role":         "tool",
					"tool_call_id": tr.ToolUseID,
					"content":      content,
				})
			}
			if len(userParts) > 0 {
				messages = append(messages, map[string]any{
					"role":    "user",
					"content": encodeOpenAIUserContent(userParts),
				})
			}
		}
	}
	payload["messages"] = messages

	if len(req.Tools) > 0 {
		tools := make([]map[string]any, 0, len(req.Tools))
		for _, t := range req.Tools {
			params := t.InputSchema
			if len(trimSpaceBytes(params)) == 0 {
				params = json.RawMessage(`{"type":"object","properties":{}}`)
			}
			fn := map[string]any{
				"name":       t.Name,
				"parameters": params,
			}
			if t.Description != "" {
				fn["description"] = t.Description
			}
			tools = append(tools, map[string]any{
				"type":     "function",
				"function": fn,
			})
		}
		payload["tools"] = tools
	}

	if req.ToolChoice != nil {
		switch req.ToolChoice.Mode {
		case "auto", "none", "required":
			payload["tool_choice"] = req.ToolChoice.Mode
		case "tool":
			if req.ToolChoice.Name != "" {
				payload["tool_choice"] = map[string]any{
					"type":     "function",
					"function": map[string]any{"name": req.ToolChoice.Name},
				}
			}
		}
		if req.ToolChoice.DisableParallelToolUse != nil && *req.ToolChoice.DisableParallelToolUse {
			payload["parallel_tool_calls"] = false
		}
	}

	if req.MaxTokens != nil && *req.MaxTokens > 0 {
		payload["max_tokens"] = *req.MaxTokens
	}
	if req.Temperature != nil {
		payload["temperature"] = *req.Temperature
	}
	if req.TopP != nil {
		payload["top_p"] = *req.TopP
	}
	if len(req.Stop) == 1 {
		payload["stop"] = req.Stop[0]
	} else if len(req.Stop) > 1 {
		payload["stop"] = req.Stop
	}
	if req.User != "" {
		payload["user"] = req.User
	}
	if req.Thinking != nil && req.Thinking.Mode == "enabled" {
		effort := strings.ToLower(strings.TrimSpace(req.Thinking.Effort))
		if effort == "" {
			effort = budgetTokensToEffort(req.Thinking.BudgetTokens)
		}
		if effort != "" {
			payload["reasoning_effort"] = effort
		}
	}

	stream := req.Stream || forceStream
	payload["stream"] = stream
	if stream {
		payload["stream_options"] = map[string]any{"include_usage": true}
	}

	return json.Marshal(payload)
}

func budgetTokensToEffort(budget int) string {
	switch {
	case budget <= 0:
		return ""
	case budget <= 4096:
		return "low"
	case budget <= 12288:
		return "medium"
	default:
		return "high"
	}
}

func encodeOpenAIUserContent(parts []IRContentPart) any {
	hasImage := false
	for _, p := range parts {
		if p.Type == PartImage {
			hasImage = true
			break
		}
	}
	if !hasImage {
		return joinTextParts(parts)
	}
	out := make([]map[string]any, 0, len(parts))
	for _, p := range parts {
		switch p.Type {
		case PartText:
			if p.Text != "" {
				out = append(out, map[string]any{"type": "text", "text": p.Text})
			}
		case PartImage:
			urlStr := p.URL
			if urlStr == "" && p.Base64Data != "" {
				mt := p.MediaType
				if mt == "" {
					mt = "image/png"
				}
				urlStr = "data:" + mt + ";base64," + p.Base64Data
			}
			if urlStr != "" {
				out = append(out, map[string]any{
					"type":      "image_url",
					"image_url": map[string]any{"url": urlStr},
				})
			}
		}
	}
	return out
}

func joinTextParts(parts []IRContentPart) string {
	var b strings.Builder
	for _, p := range parts {
		if p.Type != PartText || p.Text == "" {
			continue
		}
		if b.Len() > 0 {
			b.WriteByte('\n')
		}
		b.WriteString(p.Text)
	}
	return b.String()
}

// ChatStreamDecoder parses OpenAI Chat Completions SSE frames into IREvents.
type ChatStreamDecoder struct {
	started      bool
	id           string
	model        string
	toolStarted  map[int]bool
	toolIDs      map[int]string
	hasToolCalls bool
	finishReason string
	sawFinish    bool
	sawDone      bool
	ended        bool
	usage        IRUsage
}

// NewChatStreamDecoder creates a new OpenAI Chat SSE decoder.
func NewChatStreamDecoder() *ChatStreamDecoder {
	return &ChatStreamDecoder{
		toolStarted: make(map[int]bool),
		toolIDs:     make(map[int]string),
	}
}

// Decode processes one SSE frame and emits zero or more normalized IREvents.
func (d *ChatStreamDecoder) Decode(frame SSEFrame, emit func(IREvent)) {
	data := trimSpaceBytes(frame.Data)
	if len(data) == 0 {
		return
	}
	if bytes.Equal(data, []byte("[DONE]")) {
		d.sawDone = true
		return
	}
	if !gjson.ValidBytes(data) {
		return
	}
	if errObj := gjson.GetBytes(data, "error"); errObj.Exists() && errObj.IsObject() {
		emit(IREvent{
			Type:       EventError,
			ErrType:    errObj.Get("type").String(),
			ErrMessage: errObj.Get("message").String(),
		})
		return
	}

	if !d.started {
		d.started = true
		d.id = gjson.GetBytes(data, "id").String()
		d.model = gjson.GetBytes(data, "model").String()
		emit(IREvent{
			Type:  EventMessageStart,
			ID:    d.id,
			Model: d.model,
		})
	}

	if usage := gjson.GetBytes(data, "usage"); usage.Exists() && usage.IsObject() {
		u := parseOpenAIUsageJSON(usage)
		d.usage.Merge(u)
		emit(IREvent{Type: EventUsage, Usage: u})
	}

	choices := gjson.GetBytes(data, "choices")
	if !choices.Exists() || !choices.IsArray() {
		return
	}
	choice := choices.Get("0")
	if !choice.Exists() {
		return
	}
	delta := choice.Get("delta")
	if delta.Exists() && delta.IsObject() {
		if rc := delta.Get("reasoning_content").String(); rc != "" {
			emit(IREvent{Type: EventThinkingDelta, Thinking: rc})
		} else if r := delta.Get("reasoning").String(); r != "" {
			emit(IREvent{Type: EventThinkingDelta, Thinking: r})
		}
		if c := delta.Get("content").String(); c != "" {
			emit(IREvent{Type: EventTextDelta, Text: c})
		}
		if tcs := delta.Get("tool_calls"); tcs.Exists() && tcs.IsArray() {
			tcs.ForEach(func(_, tc gjson.Result) bool {
				idx := int(tc.Get("index").Int())
				id := tc.Get("id").String()
				name := tc.Get("function.name").String()
				args := tc.Get("function.arguments").String()
				d.hasToolCalls = true
				if !d.toolStarted[idx] {
					d.toolStarted[idx] = true
					if id == "" {
						id = randomID("call_")
					}
					d.toolIDs[idx] = id
					emit(IREvent{
						Type:      EventToolCallStart,
						ToolIndex: idx,
						ToolID:    id,
						ToolName:  name,
					})
				} else if name != "" {
					emit(IREvent{
						Type:      EventToolCallStart,
						ToolIndex: idx,
						ToolID:    d.toolIDs[idx],
						ToolName:  name,
					})
				}
				if args != "" {
					emit(IREvent{
						Type:           EventToolCallDelta,
						ToolIndex:      idx,
						ToolID:         d.toolIDs[idx],
						ArgumentsDelta: args,
					})
				}
				return true
			})
		}
	}

	if fr := choice.Get("finish_reason").String(); fr != "" {
		d.finishReason = fr
		d.sawFinish = true
	}
}

// Finish emits EventMessageEnd only when the upstream stream terminated cleanly
// (either via [DONE] or a non-empty finish_reason).
func (d *ChatStreamDecoder) Finish(emit func(IREvent)) {
	if d.ended {
		return
	}
	if !d.sawDone && !d.sawFinish {
		return
	}
	d.ended = true
	stop := mapOpenAIStopReason(d.finishReason)
	if d.hasToolCalls && (stop == StopUnknown || stop == StopEndTurn) {
		stop = StopToolUse
	}
	if stop == StopUnknown {
		stop = StopEndTurn
	}
	emit(IREvent{
		Type:       EventMessageEnd,
		StopReason: stop,
		Usage:      d.usage,
	})
}

func parseOpenAIUsageJSON(usage gjson.Result) IRUsage {
	var prompt, completion, cacheRead int64
	if usage.Get("input_tokens").Exists() || usage.Get("output_tokens").Exists() {
		prompt = usage.Get("input_tokens").Int()
		completion = usage.Get("output_tokens").Int()
		cacheRead = usage.Get("input_tokens_details.cached_tokens").Int()
	} else {
		prompt = usage.Get("prompt_tokens").Int()
		completion = usage.Get("completion_tokens").Int()
		cacheRead = usage.Get("prompt_tokens_details.cached_tokens").Int()
	}
	if cacheRead == 0 {
		cacheRead = usage.Get("prompt_cache_hit_tokens").Int()
	}
	return UsageFromOpenAI(prompt, completion, cacheRead)
}

func mapOpenAIStopReason(fr string) StopReason {
	switch fr {
	case "stop":
		return StopEndTurn
	case "length":
		return StopMaxTokens
	case "tool_calls", "function_call":
		return StopToolUse
	case "content_filter":
		return StopRefusal
	default:
		return StopUnknown
	}
}

func stopReasonToOpenAI(sr StopReason) string {
	switch sr {
	case StopMaxTokens:
		return "length"
	case StopToolUse:
		return "tool_calls"
	case StopRefusal:
		return "content_filter"
	default:
		return "stop"
	}
}

// EncodeChatResponse encodes an aggregated IRResponse into an OpenAI Chat
// Completions JSON body.
func EncodeChatResponse(resp *IRResponse, clientModel string) ([]byte, error) {
	id := resp.ID
	if id == "" {
		id = randomID("chatcmpl-")
	}
	model := clientModel
	if model == "" {
		model = resp.Model
	}
	var textBuf, thinkBuf strings.Builder
	var toolCalls []map[string]any
	for _, p := range resp.Parts {
		switch p.Type {
		case PartThinking:
			thinkBuf.WriteString(p.Thinking)
		case PartText:
			textBuf.WriteString(p.Text)
		case PartToolUse:
			toolCalls = append(toolCalls, map[string]any{
				"id":   p.ToolID,
				"type": "function",
				"function": map[string]any{
					"name":      p.ToolName,
					"arguments": string(normalizeJSONObject(p.ToolInput)),
				},
			})
		}
	}
	msg := map[string]any{
		"role": "assistant",
	}
	if textBuf.Len() > 0 || len(toolCalls) == 0 {
		msg["content"] = textBuf.String()
	} else {
		msg["content"] = nil
	}
	if thinkBuf.Len() > 0 {
		msg["reasoning_content"] = thinkBuf.String()
	}
	if len(toolCalls) > 0 {
		msg["tool_calls"] = toolCalls
	}

	out := map[string]any{
		"id":      id,
		"object":  "chat.completion",
		"created": time.Now().Unix(),
		"model":   model,
		"choices": []map[string]any{{
			"index":         0,
			"message":       msg,
			"finish_reason": stopReasonToOpenAI(resp.StopReason),
		}},
	}
	if resp.Usage.Seen {
		out["usage"] = openAIUsageObject(resp.Usage)
	}
	return json.Marshal(out)
}

func openAIUsageObject(u IRUsage) map[string]any {
	prompt := u.TotalInputTokens()
	obj := map[string]any{
		"prompt_tokens":     prompt,
		"completion_tokens": u.OutputTokens,
		"total_tokens":      prompt + u.OutputTokens,
	}
	if u.CacheReadTokens > 0 {
		obj["prompt_tokens_details"] = map[string]any{
			"cached_tokens": u.CacheReadTokens,
		}
	}
	return obj
}

// ChatStreamEncoder writes normalized IREvents as OpenAI Chat Completions SSE
// frames.
type ChatStreamEncoder struct {
	w           io.Writer
	flush       func()
	id          string
	model       string
	created     int64
	sentRole    bool
	finished    bool
	toolStarted map[int]bool
	usage       IRUsage
	written     int64
	onFirstByte func()
	firstSent   bool
}

// NewChatStreamEncoder constructs an OpenAI Chat SSE encoder.
func NewChatStreamEncoder(w io.Writer, flush func(), clientModel string, onFirstByte func()) *ChatStreamEncoder {
	return &ChatStreamEncoder{
		w:           w,
		flush:       flush,
		id:          randomID("chatcmpl-"),
		model:       clientModel,
		created:     time.Now().Unix(),
		toolStarted: make(map[int]bool),
		onFirstByte: onFirstByte,
	}
}

// Written returns the total number of bytes written to the client stream.
func (e *ChatStreamEncoder) Written() int64 { return e.written }

// Usage returns the accumulated usage observed while encoding.
func (e *ChatStreamEncoder) Usage() IRUsage { return e.usage }

// Encode translates one IREvent into zero or more OpenAI SSE frames.
func (e *ChatStreamEncoder) Encode(ev IREvent) error {
	switch ev.Type {
	case EventMessageStart:
		if ev.ID != "" {
			e.id = ev.ID
		}
		if e.model == "" && ev.Model != "" {
			e.model = ev.Model
		}
		e.usage.Merge(ev.Usage)
		return e.ensureRole()

	case EventThinkingDelta:
		if ev.Thinking == "" {
			return nil
		}
		if err := e.ensureRole(); err != nil {
			return err
		}
		return e.writeChunk(map[string]any{"reasoning_content": ev.Thinking}, nil, nil)

	case EventTextDelta:
		if ev.Text == "" {
			return nil
		}
		if err := e.ensureRole(); err != nil {
			return err
		}
		return e.writeChunk(map[string]any{"content": ev.Text}, nil, nil)

	case EventToolCallStart:
		if err := e.ensureRole(); err != nil {
			return err
		}
		if e.toolStarted[ev.ToolIndex] {
			if ev.ArgumentsDelta == "" {
				return nil
			}
			tc := map[string]any{
				"index":    ev.ToolIndex,
				"function": map[string]any{"arguments": ev.ArgumentsDelta},
			}
			return e.writeChunk(map[string]any{"tool_calls": []map[string]any{tc}}, nil, nil)
		}
		e.toolStarted[ev.ToolIndex] = true
		fn := map[string]any{"arguments": ""}
		if ev.ToolName != "" {
			fn["name"] = ev.ToolName
		}
		tc := map[string]any{
			"index":    ev.ToolIndex,
			"type":     "function",
			"function": fn,
		}
		if ev.ToolID != "" {
			tc["id"] = ev.ToolID
		}
		return e.writeChunk(map[string]any{"tool_calls": []map[string]any{tc}}, nil, nil)

	case EventToolCallDelta:
		if ev.ArgumentsDelta == "" {
			return nil
		}
		if err := e.ensureRole(); err != nil {
			return err
		}
		tc := map[string]any{
			"index":    ev.ToolIndex,
			"function": map[string]any{"arguments": ev.ArgumentsDelta},
		}
		return e.writeChunk(map[string]any{"tool_calls": []map[string]any{tc}}, nil, nil)

	case EventUsage:
		e.usage.Merge(ev.Usage)
		return nil

	case EventMessageEnd:
		if e.finished {
			return nil
		}
		e.finished = true
		e.usage.Merge(ev.Usage)
		if err := e.ensureRole(); err != nil {
			return err
		}
		fr := stopReasonToOpenAI(ev.StopReason)
		if err := e.writeChunk(map[string]any{}, &fr, nil); err != nil {
			return err
		}
		if e.usage.Seen {
			if err := e.writeUsageChunk(); err != nil {
				return err
			}
		}
		return e.writeRaw("data: [DONE]\n\n")

	case EventError:
		// Emit an inline error object if the stream already began.
		payload, err := json.Marshal(map[string]any{
			"error": map[string]any{
				"type":    ev.ErrType,
				"message": ev.ErrMessage,
			},
		})
		if err != nil {
			return err
		}
		return e.writeRaw("data: " + string(payload) + "\n\n")
	}
	return nil
}

func (e *ChatStreamEncoder) ensureRole() error {
	if e.sentRole {
		return nil
	}
	e.sentRole = true
	return e.writeChunk(map[string]any{"role": "assistant", "content": ""}, nil, nil)
}

func (e *ChatStreamEncoder) writeChunk(delta map[string]any, finishReason *string, usage map[string]any) error {
	choice := map[string]any{
		"index":         0,
		"delta":         delta,
		"finish_reason": finishReason,
	}
	chunk := map[string]any{
		"id":      e.id,
		"object":  "chat.completion.chunk",
		"created": e.created,
		"model":   e.model,
		"choices": []map[string]any{choice},
	}
	if usage != nil {
		chunk["usage"] = usage
	}
	raw, err := json.Marshal(chunk)
	if err != nil {
		return err
	}
	return e.writeRaw("data: " + string(raw) + "\n\n")
}

func (e *ChatStreamEncoder) writeUsageChunk() error {
	chunk := map[string]any{
		"id":      e.id,
		"object":  "chat.completion.chunk",
		"created": e.created,
		"model":   e.model,
		"choices": []any{},
		"usage":   openAIUsageObject(e.usage),
	}
	raw, err := json.Marshal(chunk)
	if err != nil {
		return err
	}
	return e.writeRaw("data: " + string(raw) + "\n\n")
}

func (e *ChatStreamEncoder) writeRaw(s string) error {
	if !e.firstSent {
		e.firstSent = true
		if e.onFirstByte != nil {
			e.onFirstByte()
		}
	}
	n, err := io.WriteString(e.w, s)
	e.written += int64(n)
	if err != nil {
		return err
	}
	if e.flush != nil {
		e.flush()
	}
	return nil
}
