package trae

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

// doV3Chat sends a chat request through Trae CN's legacy /api/agent/v3/llm_utils_chat
// endpoint and adapts its SSE events to OpenAI chat completion format.
func (c *Client) doV3Chat(ctx context.Context, a AuthState, req ChatRequest, model string) (*http.Response, error) {
	msgs := make([]map[string]any, 0, len(req.Messages))
	for _, m := range req.Messages {
		text := contentText(m.Content)
		if text == "" {
			continue
		}
		msgs = append(msgs, map[string]any{
			"role":    m.Role,
			"content": []map[string]any{{"type": "text", "text": text}},
		})
	}
	sessionID := randomHex(16)
	bodyObj := map[string]any{
		"messages":        msgs,
		"function":        "chat_v3",
		"config_name":     model,
		"model":           model,
		"stream":          true,
		"request_id":      randomHex(16),
		"session_id":      sessionID,
		"conversation_id": sessionID,
	}
	if req.MaxTokens > 0 {
		bodyObj["max_tokens"] = req.MaxTokens
	}
	raw, err := json.Marshal(bodyObj)
	if err != nil {
		return nil, fmt.Errorf("marshal v3 chat body: %w", err)
	}
	endpoint := strings.TrimRight(c.site().APIHost, "/") + V3ChatPath
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(raw))
	if err != nil {
		return nil, fmt.Errorf("create v3 chat request: %w", err)
	}
	setIDEHeaders(httpReq, a, ClientVersion, ClientVersionCode)

	upResp, err := c.httpClient().Do(httpReq)
	if err != nil {
		return nil, fmt.Errorf("trae v3 chat request: %w", err)
	}
	if upResp.StatusCode < 200 || upResp.StatusCode >= 300 {
		respRaw, _ := io.ReadAll(io.LimitReader(upResp.Body, 8<<10))
		_ = upResp.Body.Close()
		status, msg := mapTraeError(upResp.StatusCode, respRaw)
		return errorResponse(status, msg, "upstream_error"), nil
	}

	if req.Stream {
		return streamV3ToOpenAI(ctx, upResp, model), nil
	}
	defer upResp.Body.Close()
	return collectV3ToOpenAI(upResp.Body, model)
}

func parseV3EventData(ev sseEvent) (text, reasoning, finish string, usage *usageCounts, failed bool) {
	if ev.Data == "" || ev.Data == "[DONE]" {
		return
	}
	var m map[string]any
	if err := json.Unmarshal([]byte(ev.Data), &m); err != nil {
		return
	}
	switch ev.Event {
	case "output":
		text = firstRawString(m, "response", "content", "message", "delta")
		reasoning = firstRawString(m, "reasoning_content", "reasoning")
	case "token_usage":
		u := &usageCounts{}
		if p, ok := asInt(m["prompt_tokens"]); ok {
			u.PromptTokens = p
		}
		if c, ok := asInt(m["completion_tokens"]); ok {
			u.CompletionTokens = c
		}
		if ch, ok := asInt(m["cache_read_input_tokens"]); ok {
			u.CachedTokens = ch
		} else if ch, ok := asInt(m["prompt_cache_hit_tokens"]); ok {
			u.CachedTokens = ch
		}
		usage = u
	case "done":
		f := firstString(m, "finish_reason")
		if f == "max_tokens" || f == "length" {
			finish = "length"
		} else {
			finish = "stop"
		}
	case "error":
		failed = true
	default:
		if ev.Event == "" {
			text = firstRawString(m, "response", "content", "message", "delta")
		}
	}
	return
}

func streamV3ToOpenAI(ctx context.Context, upResp *http.Response, model string) *http.Response {
	pr, pw := io.Pipe()
	id := "chatcmpl-" + randomHex(8)
	created := time.Now().Unix()
	go func() {
		defer upResp.Body.Close()
		defer pw.Close()
		var finalUsage *usageCounts
		finish := "stop"
		completed := false
		writeChunk := func(delta map[string]any, finishReason any, usage any) {
			choice := map[string]any{"index": 0, "delta": delta}
			if finishReason != nil {
				choice["finish_reason"] = finishReason
			}
			obj := map[string]any{
				"id":      id,
				"object":  "chat.completion.chunk",
				"created": created,
				"model":   model,
				"choices": []any{choice},
			}
			if usage != nil {
				obj["usage"] = usage
			}
			b, err := json.Marshal(obj)
			if err != nil {
				_, _ = fmt.Fprintf(pw, "data: {\"error\":{\"message\":\"marshal chunk failed\",\"type\":\"upstream_error\"}}\n\n")
				return
			}
			_, _ = fmt.Fprintf(pw, "data: %s\n\n", b)
		}
		readErr := readSSEEvents(upResp.Body, func(ev sseEvent) bool {
			if ctx.Err() != nil {
				return false
			}
			text, reasoning, fin, u, failed := parseV3EventData(ev)
			if u != nil {
				finalUsage = u
			}
			if reasoning != "" {
				writeChunk(map[string]any{"reasoning_content": reasoning}, nil, nil)
			}
			if text != "" {
				writeChunk(map[string]any{"content": text}, nil, nil)
			}
			if failed {
				completed = true
				return false
			}
			if fin != "" {
				finish = fin
				completed = true
				return false
			}
			return true
		})
		if readErr != nil && !completed {
			// The upstream stream broke: surface the failure instead of a
			// completion stream that looks normal.
			errBody, err := json.Marshal(map[string]any{
				"error": map[string]any{
					"message": readErr.Error(),
					"type":    "upstream_error",
				},
			})
			if err == nil {
				_, _ = fmt.Fprintf(pw, "data: %s\n\n", errBody)
			}
			return
		}
		var usageObj any
		if finalUsage != nil {
			usageObj = toOpenAIUsage(*finalUsage)
		}
		writeChunk(map[string]any{}, finish, usageObj)
		_, _ = io.WriteString(pw, "data: [DONE]\n\n")
	}()
	return &http.Response{
		StatusCode: http.StatusOK,
		Status:     "200 OK",
		Header: http.Header{
			"Content-Type":  []string{"text/event-stream; charset=utf-8"},
			"Cache-Control": []string{"no-cache"},
		},
		Body: pr,
	}
}

func collectV3ToOpenAI(body io.Reader, model string) (*http.Response, error) {
	var textBuf, reasonBuf strings.Builder
	var usage usageCounts
	finish := "stop"
	if err := readSSEEvents(body, func(ev sseEvent) bool {
		text, reasoning, fin, u, failed := parseV3EventData(ev)
		if text != "" {
			textBuf.WriteString(text)
		}
		if reasoning != "" {
			reasonBuf.WriteString(reasoning)
		}
		if u != nil {
			usage = *u
		}
		if failed {
			return false
		}
		if fin != "" {
			finish = fin
			return false
		}
		return true
	}); err != nil {
		// The upstream stream broke: report the failure instead of a
		// completion response built from partial content.
		return errorResponse(http.StatusBadGateway,
			fmt.Sprintf("read trae v3 stream: %v", err), "upstream_error"), nil
	}
	return jsonCompletionResponse(model, textBuf.String(), reasonBuf.String(), finish, usage), nil
}
