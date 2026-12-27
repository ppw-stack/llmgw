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

// DecodeResponsesRequest parses an OpenAI Responses API JSON request into IR.
// Stateful previous_response_id requests cannot be faithfully translated by a
// stateless gateway and return UnsupportedFeatureError.
func DecodeResponsesRequest(body []byte) (*IRRequest, error) {
	if !gjson.ValidBytes(body) {
		return nil, fmt.Errorf("invalid JSON in OpenAI responses request")
	}
	var raw struct {
		Model              string            `json:"model"`
		Instructions       string            `json:"instructions"`
		Input              json.RawMessage   `json:"input"`
		PreviousResponseID string            `json:"previous_response_id"`
		Tools              []json.RawMessage `json:"tools"`
		ToolChoice         json.RawMessage   `json:"tool_choice"`
		ParallelToolCalls  *bool             `json:"parallel_tool_calls"`
		MaxOutputTokens    *int              `json:"max_output_tokens"`
		Temperature        *float64          `json:"temperature"`
		TopP               *float64          `json:"top_p"`
		Stream             bool              `json:"stream"`
		User               string            `json:"user"`
		Reasoning          *struct {
			Effort string `json:"effort"`
		} `json:"reasoning"`
	}
	if err := json.Unmarshal(body, &raw); err != nil {
		return nil, fmt.Errorf("decode OpenAI responses request: %w", err)
	}
	if strings.TrimSpace(raw.PreviousResponseID) != "" {
		return nil, &UnsupportedFeatureError{
			Message: "previous_response_id is not supported when translating /openai/v1/responses to an upstream without native Responses API support",
		}
	}

	req := &IRRequest{
		Model:       raw.Model,
		MaxTokens:   raw.MaxOutputTokens,
		Temperature: raw.Temperature,
		TopP:        raw.TopP,
		Stream:      raw.Stream,
		User:        raw.User,
	}
	if raw.Instructions != "" {
		req.System = append(req.System, IRContentPart{Type: PartText, Text: raw.Instructions})
	}
	if raw.Reasoning != nil && strings.TrimSpace(raw.Reasoning.Effort) != "" {
		req.Thinking = &IRThinking{
			Mode:   "enabled",
			Effort: strings.ToLower(strings.TrimSpace(raw.Reasoning.Effort)),
		}
	}

	if err := decodeResponsesInput(raw.Input, req); err != nil {
		return nil, err
	}

	for _, rawTool := range raw.Tools {
		var t struct {
			Type        string          `json:"type"`
			Name        string          `json:"name"`
			Description string          `json:"description"`
			Parameters  json.RawMessage `json:"parameters"`
			Function    *struct {
				Name        string          `json:"name"`
				Description string          `json:"description"`
				Parameters  json.RawMessage `json:"parameters"`
			} `json:"function"`
		}
		if err := json.Unmarshal(rawTool, &t); err != nil {
			continue
		}
		name, desc, params := t.Name, t.Description, t.Parameters
		if name == "" && t.Function != nil {
			name = t.Function.Name
			desc = t.Function.Description
			params = t.Function.Parameters
		}
		if name == "" {
			continue
		}
		if len(trimSpaceBytes(params)) == 0 {
			params = json.RawMessage(`{"type":"object","properties":{}}`)
		}
		req.Tools = append(req.Tools, IRTool{
			Name:        name,
			Description: desc,
			InputSchema: params,
		})
	}

	if len(raw.ToolChoice) > 0 && !bytes.Equal(trimSpaceBytes(raw.ToolChoice), []byte("null")) {
		var mode string
		if err := json.Unmarshal(raw.ToolChoice, &mode); err == nil {
			req.ToolChoice = &IRToolChoice{Mode: mode}
		} else {
			var obj struct {
				Type     string `json:"type"`
				Name     string `json:"name"`
				Function *struct {
					Name string `json:"name"`
				} `json:"function"`
			}
			if err := json.Unmarshal(raw.ToolChoice, &obj); err != nil {
				return nil, fmt.Errorf("decode OpenAI responses tool_choice: %w", err)
			}
			name := obj.Name
			if name == "" && obj.Function != nil {
				name = obj.Function.Name
			}
			if name != "" {
				req.ToolChoice = &IRToolChoice{Mode: "tool", Name: name}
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

func decodeResponsesInput(raw json.RawMessage, req *IRRequest) error {
	trimmed := trimSpaceBytes(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return nil
	}
	var single string
	if err := json.Unmarshal(trimmed, &single); err == nil {
		if single != "" {
			req.Messages = append(req.Messages, IRMessage{
				Role:  "user",
				Parts: []IRContentPart{{Type: PartText, Text: single}},
			})
		}
		return nil
	}
	var items []json.RawMessage
	if err := json.Unmarshal(trimmed, &items); err != nil {
		return fmt.Errorf("decode OpenAI responses input: %w", err)
	}
	for _, rawItem := range items {
		var item struct {
			Type      string          `json:"type"`
			Role      string          `json:"role"`
			Content   json.RawMessage `json:"content"`
			CallID    string          `json:"call_id"`
			Name      string          `json:"name"`
			Arguments string          `json:"arguments"`
			Output    json.RawMessage `json:"output"`
			Summary   []struct {
				Type string `json:"type"`
				Text string `json:"text"`
			} `json:"summary"`
		}
		if err := json.Unmarshal(rawItem, &item); err != nil {
			return fmt.Errorf("decode OpenAI responses input item: %w", err)
		}
		switch item.Type {
		case "function_call":
			id := item.CallID
			if id == "" {
				id = randomID("call_")
			}
			part := IRContentPart{
				Type:      PartToolUse,
				ToolID:    id,
				ToolName:  item.Name,
				ToolInput: normalizeJSONObject([]byte(item.Arguments)),
			}
			appendToLastRoleOrNew(req, "assistant", part)

		case "function_call_output":
			parts, err := decodeResponsesItemContent(item.Output)
			if err != nil {
				return fmt.Errorf("decode OpenAI responses function_call_output content: %w", err)
			}
			req.Messages = append(req.Messages, IRMessage{
				Role: "tool",
				Parts: []IRContentPart{{
					Type:        PartToolResult,
					ToolUseID:   item.CallID,
					ToolContent: parts,
				}},
			})

		case "reasoning":
			var sb strings.Builder
			for _, s := range item.Summary {
				if s.Text != "" {
					if sb.Len() > 0 {
						sb.WriteByte('\n')
					}
					sb.WriteString(s.Text)
				}
			}
			if sb.Len() > 0 {
				appendToLastRoleOrNew(req, "assistant", IRContentPart{
					Type:     PartThinking,
					Thinking: sb.String(),
				})
			}

		default:
			// Treat "message" or role-only objects as conversation messages.
			parts, err := decodeResponsesItemContent(item.Content)
			if err != nil {
				return fmt.Errorf("decode OpenAI responses message content: %w", err)
			}
			if len(parts) == 0 {
				continue
			}
			switch item.Role {
			case "system", "developer":
				req.System = append(req.System, parts...)
			case "assistant":
				req.Messages = append(req.Messages, IRMessage{Role: "assistant", Parts: parts})
			default:
				req.Messages = append(req.Messages, IRMessage{Role: "user", Parts: parts})
			}
		}
	}
	return nil
}

func appendToLastRoleOrNew(req *IRRequest, role string, part IRContentPart) {
	if n := len(req.Messages); n > 0 && req.Messages[n-1].Role == role {
		req.Messages[n-1].Parts = append(req.Messages[n-1].Parts, part)
		return
	}
	req.Messages = append(req.Messages, IRMessage{Role: role, Parts: []IRContentPart{part}})
}

func decodeResponsesItemContent(raw json.RawMessage) ([]IRContentPart, error) {
	trimmed := trimSpaceBytes(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return nil, nil
	}
	var text string
	if err := json.Unmarshal(trimmed, &text); err == nil {
		if text == "" {
			return nil, nil
		}
		return []IRContentPart{{Type: PartText, Text: text}}, nil
	}
	var blocks []struct {
		Type     string `json:"type"`
		Text     string `json:"text"`
		ImageURL string `json:"image_url"`
	}
	if err := json.Unmarshal(trimmed, &blocks); err != nil {
		return nil, fmt.Errorf("decode OpenAI responses item content: %w", err)
	}
	out := make([]IRContentPart, 0, len(blocks))
	for _, b := range blocks {
		switch b.Type {
		case "input_text", "output_text", "text":
			if b.Text != "" {
				out = append(out, IRContentPart{Type: PartText, Text: b.Text})
			}
		case "input_image":
			if b.ImageURL != "" {
				out = append(out, parseImageURLPart(b.ImageURL))
			}
		}
	}
	return out, nil
}

// EncodeResponsesResponse encodes an aggregated IRResponse into a standard
// OpenAI Responses API JSON object.
func EncodeResponsesResponse(resp *IRResponse, clientModel string) ([]byte, error) {
	id := resp.ID
	if id == "" || !strings.HasPrefix(id, "resp_") {
		id = randomID("resp_")
	}
	model := clientModel
	if model == "" {
		model = resp.Model
	}
	output := buildResponsesOutputItems(resp.Parts)
	status := "completed"
	var incompleteDetails any
	if resp.StopReason == StopMaxTokens {
		status = "incomplete"
		incompleteDetails = map[string]any{"reason": "max_output_tokens"}
	}
	obj := map[string]any{
		"id":                 id,
		"object":             "response",
		"created_at":         time.Now().Unix(),
		"status":             status,
		"model":              model,
		"output":             output,
		"incomplete_details": incompleteDetails,
	}
	if resp.Usage.Seen {
		obj["usage"] = responsesUsageObject(resp.Usage)
	}
	return json.Marshal(obj)
}

func buildResponsesOutputItems(parts []IRContentPart) []map[string]any {
	var (
		out      []map[string]any
		thinkBuf strings.Builder
		textBuf  strings.Builder
	)
	flushReasoning := func() {
		if thinkBuf.Len() == 0 {
			return
		}
		out = append(out, map[string]any{
			"id":     randomID("rs_"),
			"type":   "reasoning",
			"status": "completed",
			"summary": []map[string]any{{
				"type": "summary_text",
				"text": thinkBuf.String(),
			}},
		})
		thinkBuf.Reset()
	}
	flushText := func() {
		if textBuf.Len() == 0 {
			return
		}
		out = append(out, map[string]any{
			"id":     randomID("msg_"),
			"type":   "message",
			"status": "completed",
			"role":   "assistant",
			"content": []map[string]any{{
				"type":        "output_text",
				"text":        textBuf.String(),
				"annotations": []any{},
			}},
		})
		textBuf.Reset()
	}
	for _, p := range parts {
		switch p.Type {
		case PartThinking:
			flushText()
			thinkBuf.WriteString(p.Thinking)
		case PartText:
			flushReasoning()
			textBuf.WriteString(p.Text)
		case PartToolUse:
			flushReasoning()
			flushText()
			callID := p.ToolID
			if callID == "" {
				callID = randomID("call_")
			}
			out = append(out, map[string]any{
				"id":        randomID("fc_"),
				"type":      "function_call",
				"status":    "completed",
				"call_id":   callID,
				"name":      p.ToolName,
				"arguments": string(normalizeJSONObject(p.ToolInput)),
			})
		}
	}
	flushReasoning()
	flushText()
	if out == nil {
		out = []map[string]any{}
	}
	return out
}

func responsesUsageObject(u IRUsage) map[string]any {
	totalIn := u.TotalInputTokens()
	obj := map[string]any{
		"input_tokens":  totalIn,
		"output_tokens": u.OutputTokens,
		"total_tokens":  totalIn + u.OutputTokens,
	}
	if u.CacheReadTokens > 0 {
		obj["input_tokens_details"] = map[string]any{
			"cached_tokens": u.CacheReadTokens,
		}
	}
	return obj
}

type respOpenKind int

const (
	respOpenNone respOpenKind = iota
	respOpenReasoning
	respOpenMessage
	respOpenTool
)

// ResponsesStreamEncoder translates IREvents into OpenAI Responses API SSE
// events with monotonically increasing sequence numbers and output indices.
type ResponsesStreamEncoder struct {
	w               io.Writer
	flush           func()
	respID          string
	model           string
	createdAt       int64
	started         bool
	finished        bool
	seq             int
	nextOutputIndex int
	curOutputIndex  int
	openKind        respOpenKind
	openItemID      string
	openToolIdx     int
	openToolCallID  string
	openToolName    string
	curBuf          strings.Builder
	completedItems  []map[string]any
	usage           IRUsage
	written         int64
	onFirstByte     func()
	firstSent       bool
}

// NewResponsesStreamEncoder constructs an OpenAI Responses SSE encoder.
func NewResponsesStreamEncoder(w io.Writer, flush func(), clientModel string, onFirstByte func()) *ResponsesStreamEncoder {
	return &ResponsesStreamEncoder{
		w:           w,
		flush:       flush,
		respID:      randomID("resp_"),
		model:       clientModel,
		createdAt:   time.Now().Unix(),
		openToolIdx: -1,
		onFirstByte: onFirstByte,
	}
}

// Written returns the total number of bytes written to the client stream.
func (e *ResponsesStreamEncoder) Written() int64 { return e.written }

// Usage returns the accumulated usage observed while encoding.
func (e *ResponsesStreamEncoder) Usage() IRUsage { return e.usage }

// Encode writes zero or more OpenAI Responses SSE frames for ev.
func (e *ResponsesStreamEncoder) Encode(ev IREvent) error {
	switch ev.Type {
	case EventMessageStart:
		if e.model == "" && ev.Model != "" {
			e.model = ev.Model
		}
		e.usage.Merge(ev.Usage)
		return e.ensureStarted()

	case EventThinkingDelta:
		if ev.Thinking == "" {
			return nil
		}
		if err := e.ensureItem(respOpenReasoning, -1, "", ""); err != nil {
			return err
		}
		e.curBuf.WriteString(ev.Thinking)
		return e.writeEvent("response.reasoning_summary_text.delta", map[string]any{
			"type":          "response.reasoning_summary_text.delta",
			"item_id":       e.openItemID,
			"output_index":  e.curOutputIndex,
			"summary_index": 0,
			"delta":         ev.Thinking,
		})

	case EventTextDelta:
		if ev.Text == "" {
			return nil
		}
		if err := e.ensureItem(respOpenMessage, -1, "", ""); err != nil {
			return err
		}
		e.curBuf.WriteString(ev.Text)
		return e.writeEvent("response.output_text.delta", map[string]any{
			"type":          "response.output_text.delta",
			"item_id":       e.openItemID,
			"output_index":  e.curOutputIndex,
			"content_index": 0,
			"delta":         ev.Text,
		})

	case EventToolCallStart:
		return e.ensureItem(respOpenTool, ev.ToolIndex, ev.ToolID, ev.ToolName)

	case EventToolCallDelta:
		if ev.ArgumentsDelta == "" {
			return nil
		}
		if err := e.ensureItem(respOpenTool, ev.ToolIndex, ev.ToolID, ev.ToolName); err != nil {
			return err
		}
		e.curBuf.WriteString(ev.ArgumentsDelta)
		return e.writeEvent("response.function_call_arguments.delta", map[string]any{
			"type":         "response.function_call_arguments.delta",
			"item_id":      e.openItemID,
			"output_index": e.curOutputIndex,
			"delta":        ev.ArgumentsDelta,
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
		if err := e.ensureStarted(); err != nil {
			return err
		}
		if err := e.closeOpenItem(); err != nil {
			return err
		}
		evName := "response.completed"
		status := "completed"
		var incompleteDetails any
		if ev.StopReason == StopMaxTokens {
			evName = "response.incomplete"
			status = "incomplete"
			incompleteDetails = map[string]any{"reason": "max_output_tokens"}
		}
		items := e.completedItems
		if items == nil {
			items = []map[string]any{}
		}
		respObj := map[string]any{
			"id":                 e.respID,
			"object":             "response",
			"created_at":         e.createdAt,
			"status":             status,
			"model":              e.model,
			"output":             items,
			"incomplete_details": incompleteDetails,
		}
		if e.usage.Seen {
			respObj["usage"] = responsesUsageObject(e.usage)
		}
		return e.writeEvent(evName, map[string]any{
			"type":     evName,
			"response": respObj,
		})

	case EventError:
		return e.writeEvent("error", map[string]any{
			"type":    "error",
			"code":    ev.ErrType,
			"message": ev.ErrMessage,
		})
	}
	return nil
}

func (e *ResponsesStreamEncoder) ensureStarted() error {
	if e.started {
		return nil
	}
	e.started = true
	base := map[string]any{
		"id":         e.respID,
		"object":     "response",
		"created_at": e.createdAt,
		"status":     "in_progress",
		"model":      e.model,
		"output":     []any{},
	}
	if err := e.writeEvent("response.created", map[string]any{
		"type":     "response.created",
		"response": base,
	}); err != nil {
		return err
	}
	return e.writeEvent("response.in_progress", map[string]any{
		"type":     "response.in_progress",
		"response": base,
	})
}

func (e *ResponsesStreamEncoder) ensureItem(kind respOpenKind, toolIdx int, toolID, toolName string) error {
	if err := e.ensureStarted(); err != nil {
		return err
	}
	if e.openKind == kind && (kind != respOpenTool || e.openToolIdx == toolIdx) {
		return nil
	}
	if err := e.closeOpenItem(); err != nil {
		return err
	}
	e.curOutputIndex = e.nextOutputIndex
	e.nextOutputIndex++
	e.openKind = kind
	e.openToolIdx = toolIdx
	e.curBuf.Reset()

	switch kind {
	case respOpenReasoning:
		e.openItemID = randomID("rs_")
		return e.writeEvent("response.output_item.added", map[string]any{
			"type":         "response.output_item.added",
			"output_index": e.curOutputIndex,
			"item": map[string]any{
				"id":      e.openItemID,
				"type":    "reasoning",
				"status":  "in_progress",
				"summary": []any{},
			},
		})
	case respOpenMessage:
		e.openItemID = randomID("msg_")
		if err := e.writeEvent("response.output_item.added", map[string]any{
			"type":         "response.output_item.added",
			"output_index": e.curOutputIndex,
			"item": map[string]any{
				"id":      e.openItemID,
				"type":    "message",
				"status":  "in_progress",
				"role":    "assistant",
				"content": []any{},
			},
		}); err != nil {
			return err
		}
		return e.writeEvent("response.content_part.added", map[string]any{
			"type":          "response.content_part.added",
			"item_id":       e.openItemID,
			"output_index":  e.curOutputIndex,
			"content_index": 0,
			"part": map[string]any{
				"type":        "output_text",
				"text":        "",
				"annotations": []any{},
			},
		})
	case respOpenTool:
		e.openItemID = randomID("fc_")
		if toolID == "" {
			toolID = randomID("call_")
		}
		e.openToolCallID = toolID
		e.openToolName = toolName
		return e.writeEvent("response.output_item.added", map[string]any{
			"type":         "response.output_item.added",
			"output_index": e.curOutputIndex,
			"item": map[string]any{
				"id":        e.openItemID,
				"type":      "function_call",
				"status":    "in_progress",
				"call_id":   e.openToolCallID,
				"name":      e.openToolName,
				"arguments": "",
			},
		})
	}
	return nil
}

func (e *ResponsesStreamEncoder) closeOpenItem() error {
	if e.openKind == respOpenNone {
		return nil
	}
	kind := e.openKind
	itemID := e.openItemID
	outIdx := e.curOutputIndex
	text := e.curBuf.String()
	callID := e.openToolCallID
	toolName := e.openToolName

	e.openKind = respOpenNone
	e.openToolIdx = -1
	e.openItemID = ""
	e.openToolCallID = ""
	e.openToolName = ""
	e.curBuf.Reset()

	switch kind {
	case respOpenReasoning:
		item := map[string]any{
			"id":     itemID,
			"type":   "reasoning",
			"status": "completed",
			"summary": []map[string]any{{
				"type": "summary_text",
				"text": text,
			}},
		}
		e.completedItems = append(e.completedItems, item)
		return e.writeEvent("response.output_item.done", map[string]any{
			"type":         "response.output_item.done",
			"output_index": outIdx,
			"item":         item,
		})

	case respOpenMessage:
		if err := e.writeEvent("response.output_text.done", map[string]any{
			"type":          "response.output_text.done",
			"item_id":       itemID,
			"output_index":  outIdx,
			"content_index": 0,
			"text":          text,
		}); err != nil {
			return err
		}
		part := map[string]any{
			"type":        "output_text",
			"text":        text,
			"annotations": []any{},
		}
		if err := e.writeEvent("response.content_part.done", map[string]any{
			"type":          "response.content_part.done",
			"item_id":       itemID,
			"output_index":  outIdx,
			"content_index": 0,
			"part":          part,
		}); err != nil {
			return err
		}
		item := map[string]any{
			"id":      itemID,
			"type":    "message",
			"status":  "completed",
			"role":    "assistant",
			"content": []map[string]any{part},
		}
		e.completedItems = append(e.completedItems, item)
		return e.writeEvent("response.output_item.done", map[string]any{
			"type":         "response.output_item.done",
			"output_index": outIdx,
			"item":         item,
		})

	case respOpenTool:
		args := string(normalizeJSONObject([]byte(text)))
		if err := e.writeEvent("response.function_call_arguments.done", map[string]any{
			"type":         "response.function_call_arguments.done",
			"item_id":      itemID,
			"output_index": outIdx,
			"arguments":    args,
		}); err != nil {
			return err
		}
		item := map[string]any{
			"id":        itemID,
			"type":      "function_call",
			"status":    "completed",
			"call_id":   callID,
			"name":      toolName,
			"arguments": args,
		}
		e.completedItems = append(e.completedItems, item)
		return e.writeEvent("response.output_item.done", map[string]any{
			"type":         "response.output_item.done",
			"output_index": outIdx,
			"item":         item,
		})
	}
	return nil
}

func (e *ResponsesStreamEncoder) writeEvent(name string, payload map[string]any) error {
	payload["sequence_number"] = e.seq
	e.seq++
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
