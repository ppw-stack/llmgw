package trae

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

// v5Aliases maps invisible legacy aliases to visible Trae CN model names.
var v5Aliases = map[string]string{
	"Doubao_1_6":      "Doubao-Seed-Code",
	"doubao-for-auto": "Doubao-Seed-Code",
}

// ChatRequest is the subset of OpenAI /v1/chat/completions consumed by the
// Trae CN bridge.
type ChatRequest struct {
	Model           string        `json:"model"`
	Messages        []ChatMessage `json:"messages"`
	Stream          bool          `json:"stream"`
	MaxTokens       int           `json:"max_tokens,omitempty"`
	ReasoningEffort string        `json:"reasoning_effort,omitempty"`
	Tools           []any         `json:"tools,omitempty"`
	ToolChoice      any           `json:"tool_choice,omitempty"`
}

// ChatMessage is an OpenAI chat message.
type ChatMessage struct {
	Role       string `json:"role"`
	Content    any    `json:"content"`
	Name       string `json:"name,omitempty"`
	ToolCallID string `json:"tool_call_id,omitempty"`
	ToolCalls  []any  `json:"tool_calls,omitempty"`
}

type usageCounts struct {
	PromptTokens     int
	CompletionTokens int
	ReasoningTokens  int
	CachedTokens     int
}

// ChatRoundTrip translates an OpenAI /v1/chat/completions HTTP payload to Trae CN
// v5/generate (falling back to v3/llm_utils_chat if v5 answers HTTP 404) and
// returns a standard OpenAI JSON or SSE *http.Response.
func (c *Client) ChatRoundTrip(ctx context.Context, a AuthState, openAIPayload []byte) (*http.Response, error) {
	var req ChatRequest
	if err := json.Unmarshal(openAIPayload, &req); err != nil {
		return nil, fmt.Errorf("decode openai chat request: %w", err)
	}
	model := strings.TrimPrefix(strings.TrimSpace(req.Model), PresetID+"/")
	if mapped, ok := v5Aliases[model]; ok {
		model = mapped
	}
	if model == "" {
		return errorResponse(http.StatusBadRequest, "model is required", "invalid_request_error"), nil
	}

	model = strings.TrimPrefix(strings.TrimSpace(model), PresetID+"/")
	fn := c.resolveFunction(ctx, a, model)
	resp, err := c.doV5Chat(ctx, a, req, model, fn)
	if err == nil && (resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode == http.StatusForbidden || resp.StatusCode >= 500) {
		for _, fallbackFn := range []string{"chat_v3", "solo_coder", "solo_work_lite", "builder_v3", "builder"} {
			if fallbackFn == fn {
				continue
			}
			_ = resp.Body.Close()
			resp, err = c.doV5Chat(ctx, a, req, model, fallbackFn)
			if err != nil {
				break
			}
			if resp.StatusCode == http.StatusOK {
				c.rememberFunction(model, fallbackFn)
				break
			}
		}
	}
	if err == nil && resp.StatusCode == http.StatusNotFound {
		_ = resp.Body.Close()
		return c.doV3Chat(ctx, a, req, model)
	}
	return resp, err
}

func (c *Client) resolveFunction(ctx context.Context, a AuthState, model string) string {
	c.mu.Lock()
	if c.fnCache != nil {
		if fn, ok := c.fnCache[model]; ok && fn != "" {
			c.mu.Unlock()
			return fn
		}
	}
	c.mu.Unlock()

	if models, err := c.FetchModels(ctx, a); err == nil {
		c.mu.Lock()
		if c.fnCache == nil {
			c.fnCache = make(map[string]string, len(models))
		}
		for _, m := range models {
			if m.ID != "" && m.Function != "" {
				c.fnCache[m.ID] = m.Function
			}
		}
		fn := c.fnCache[model]
		c.mu.Unlock()
		if fn != "" {
			return fn
		}
	}
	return "chat_v3"
}

func (c *Client) rememberFunction(model, fn string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.fnCache == nil {
		c.fnCache = make(map[string]string)
	}
	c.fnCache[model] = fn
}

func (c *Client) doV5Chat(ctx context.Context, a AuthState, req ChatRequest, model, fn string) (*http.Response, error) {
	plain, err := buildV5Body(req, a, model, fn)
	if err != nil {
		return nil, err
	}
	sealed, err := SealV5(plain, nil, nil, 0)
	if err != nil {
		return nil, err
	}
	endpoint := strings.TrimRight(c.site().BillingHost, "/") + V5GeneratePath
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, strings.NewReader(sealed.Body))
	if err != nil {
		return nil, fmt.Errorf("create v5 request: %w", err)
	}
	setV5Headers(httpReq, a, sealed)

	upResp, err := c.httpClient().Do(httpReq)
	if err != nil {
		return nil, fmt.Errorf("trae v5 request: %w", err)
	}
	if upResp.StatusCode == http.StatusNotFound {
		return upResp, nil
	}
	if upResp.StatusCode < 200 || upResp.StatusCode >= 300 {
		raw, _ := io.ReadAll(io.LimitReader(upResp.Body, 8<<10))
		_ = upResp.Body.Close()
		status, msg := mapTraeError(upResp.StatusCode, raw)
		return errorResponse(status, msg, "upstream_error"), nil
	}

	if req.Stream {
		return streamV5ToOpenAI(ctx, c, a, upResp, model), nil
	}
	defer upResp.Body.Close()
	return collectV5ToOpenAI(upResp.Body, model)
}

func buildV5Body(req ChatRequest, a AuthState, model, fn string) ([]byte, error) {
	var tmpl map[string]any
	if err := json.Unmarshal(v5TemplateBytes, &tmpl); err != nil {
		return nil, fmt.Errorf("decode v5 template: %w", err)
	}
	prompt := flattenMessages(req.Messages)
	if strings.TrimSpace(prompt) == "" {
		prompt = "Hello"
	}
	umid := randomHex(12)
	if strings.TrimSpace(fn) == "" {
		fn = "chat_v3"
	}
	if runCtx, ok := tmpl["run_context"].(map[string]any); ok {
		if agent, ok := runCtx["agent"].(map[string]any); ok {
			agent["model_name"] = model
			agent["config_name"] = model
			agent["agent_type"] = fn
			agent["agent_id"] = fn
			agent["function"] = fn
			if fn == "solo_agent" {
				agent["agent_name"] = "Agent"
			} else {
				agent["agent_name"] = fn
			}
		}
		if brc, ok := runCtx["base_render_context"].(map[string]any); ok {
			if rc, ok := brc["render_context"].(map[string]any); ok {
				if rawVars, ok := rc["variables"].(string); ok && rawVars != "" {
					var vars map[string]any
					if err := json.Unmarshal([]byte(rawVars), &vars); err == nil {
						loc := time.FixedZone("CST", 8*3600)
						now := time.Now().In(loc)
						vars["input"] = prompt
						vars["raw_input"] = prompt
						vars["conversation_name"] = "New chat"
						vars["date"] = now.Format("2006-01-02")
						vars["current_time"] = now.Format("20060102 15:04:05, Monday, UTC+8")
						uniqueID := a.DeviceID
						if uniqueID == "" {
							uniqueID = a.UID
						}
						vars["unique_user_id"] = uniqueID
						extMem, err := json.Marshal(map[string]any{
							"schemaVersion":    1,
							"requestId":        umid,
							"settingsRevision": 0,
							"enabled":          false,
							"status":           "disabled",
							"text":             "",
						})
						if err == nil {
							vars["external_memory_context"] = string(extMem)
						}
						if encoded, err := json.Marshal(vars); err == nil {
							rc["variables"] = string(encoded)
						}
					}
				}
			}
		}
	}
	if opt, ok := tmpl["options"].(map[string]any); ok {
		opt["reasoning_effort_level"] = mapReasoningEffort(req.ReasoningEffort)
	}
	tmpl["turn"] = map[string]any{
		"user_message_id": umid,
		"conversation_id": randomHex(16),
		"agent_run_id":    "arun_" + randomHex(10),
	}
	if input, ok := tmpl["input"].(map[string]any); ok {
		if um, ok := input["user_message"].(map[string]any); ok {
			um["messages"] = []map[string]any{
				{"type": "text", "text_content": prompt},
			}
			um["skill_list_changed"] = false
		}
	}
	raw, err := json.Marshal(tmpl)
	if err != nil {
		return nil, fmt.Errorf("marshal v5 body: %w", err)
	}
	return raw, nil
}

func mapReasoningEffort(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "low", "light", "minimal":
		return "light"
	case "xhigh", "extra_high", "max":
		return "extra_high"
	default:
		return "high"
	}
}

func flattenMessages(msgs []ChatMessage) string {
	var b strings.Builder
	for _, m := range msgs {
		text := contentText(m.Content)
		if text == "" && len(m.ToolCalls) == 0 {
			continue
		}
		if b.Len() > 0 {
			b.WriteString("\n\n")
		}
		role := strings.ToLower(strings.TrimSpace(m.Role))
		switch role {
		case "system", "developer":
			b.WriteString("[System]\n")
		case "assistant":
			b.WriteString("[Assistant]\n")
		case "tool":
			b.WriteString("[Tool Result]\n")
		default:
			b.WriteString("[User]\n")
		}
		b.WriteString(text)
	}
	return b.String()
}

func contentText(v any) string {
	switch c := v.(type) {
	case string:
		return c
	case []any:
		var parts []string
		for _, p := range c {
			m, ok := p.(map[string]any)
			if !ok {
				continue
			}
			if t, ok := m["text"].(string); ok && t != "" {
				parts = append(parts, t)
			}
		}
		return strings.Join(parts, "\n")
	default:
		return ""
	}
}

func (c *Client) sendV5Stop(a AuthState, contextID string) {
	if contextID == "" {
		return
	}
	plain, err := json.Marshal(map[string]string{
		"context_id": contextID,
		"action":     "cancel",
	})
	if err != nil {
		return
	}
	sealed, err := SealV5(plain, nil, nil, 0)
	if err != nil {
		return
	}
	stopCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	endpoint := strings.TrimRight(c.site().BillingHost, "/") + V5StopPath
	req, err := http.NewRequestWithContext(stopCtx, http.MethodPost, endpoint, strings.NewReader(sealed.Body))
	if err != nil {
		return
	}
	setV5Headers(req, a, sealed)
	resp, err := c.httpClient().Do(req)
	if err == nil && resp != nil {
		_ = resp.Body.Close()
	}
}

type sseEvent struct {
	Event string
	Data  string
}

func readSSEEvents(r io.Reader, handle func(sseEvent) bool) error {
	scanner := bufio.NewScanner(r)
	scanner.Buffer(make([]byte, 64<<10), 4<<20)
	var evName string
	var dataLines []string
	flush := func() bool {
		if evName == "" && len(dataLines) == 0 {
			return true
		}
		ev := sseEvent{Event: evName, Data: strings.Join(dataLines, "\n")}
		evName = ""
		dataLines = nil
		return handle(ev)
	}
	for scanner.Scan() {
		line := scanner.Text()
		if line == "" {
			if !flush() {
				return nil
			}
			continue
		}
		if strings.HasPrefix(line, ":") {
			continue
		}
		if strings.HasPrefix(line, "event:") {
			evName = strings.TrimSpace(strings.TrimPrefix(line, "event:"))
		} else if strings.HasPrefix(line, "data:") {
			dataLines = append(dataLines, strings.TrimSpace(strings.TrimPrefix(line, "data:")))
		}
	}
	flush()
	return scanner.Err()
}

func parseV5EventData(ev sseEvent) (text, reasoning, contextID, finish, errMsg string, usage *usageCounts) {
	if ev.Data == "" || ev.Data == "[DONE]" {
		return
	}
	var m map[string]any
	if err := json.Unmarshal([]byte(ev.Data), &m); err != nil {
		return
	}
	if cid := firstString(m, "context_id"); cid != "" {
		contextID = cid
	}
	switch ev.Event {
	case "output_text_delta":
		text = firstRawString(m, "delta", "text", "content")
	case "reasoning_delta":
		reasoning = firstRawString(m, "delta", "text", "reasoning_content")
	case "token_usage":
		u := &usageCounts{}
		if p, ok := asInt(m["prompt_tokens"]); ok {
			u.PromptTokens = p
		}
		if c, ok := asInt(m["completion_tokens"]); ok {
			u.CompletionTokens = c
		}
		if r, ok := asInt(m["reasoning_tokens"]); ok {
			u.ReasoningTokens = r
		}
		if ch, ok := asInt(m["cache_read_input_tokens"]); ok {
			u.CachedTokens = ch
		}
		usage = u
	case "request_completion":
		finish = firstString(m, "finish_reason")
		if finish == "" {
			finish = "stop"
		}
	case "error":
		errMsg = extractV5StreamError(m, ev.Data)
		if errMsg == "" {
			errMsg = "trae v5 stream error"
		}
	default:
		if ev.Event == "" {
			text = firstRawString(m, "delta", "response", "content")
			reasoning = firstRawString(m, "reasoning_content")
		}
	}
	return
}

func extractV5StreamError(m map[string]any, raw string) string {
	code := firstScalarString(m, "code", "err_code", "error_code")
	msg := firstString(m, "message", "error", "msg", "err_msg", "error_message", "detail", "reason")
	if msg == "" {
		if nested, ok := m["error"].(map[string]any); ok {
			if code == "" {
				code = firstScalarString(nested, "code", "err_code", "error_code", "type")
			}
			msg = firstString(nested, "message", "msg", "err_msg", "error_message", "detail", "reason")
		}
	}
	switch {
	case code != "" && msg != "":
		return code + ": " + msg
	case msg != "":
		return msg
	case code != "":
		return "trae v5 stream error (" + code + ")"
	}
	summary := strings.TrimSpace(raw)
	if summary == "" {
		return ""
	}
	if len(summary) > 240 {
		summary = summary[:240] + "…"
	}
	return "trae v5 stream error: " + summary
}

func firstScalarString(m map[string]any, keys ...string) string {
	for _, k := range keys {
		v, ok := m[k]
		if !ok || v == nil {
			continue
		}
		switch t := v.(type) {
		case string:
			if s := strings.TrimSpace(t); s != "" {
				return s
			}
		case float64, int, int64:
			return fmt.Sprint(t)
		}
	}
	return ""
}

func firstRawString(m map[string]any, keys ...string) string {
	for _, k := range keys {
		if v, ok := m[k]; ok {
			if s, ok := v.(string); ok && s != "" {
				return s
			}
		}
	}
	return ""
}

func streamV5ToOpenAI(ctx context.Context, client *Client, a AuthState, upResp *http.Response, model string) *http.Response {
	pr, pw := io.Pipe()
	// Close the pipe when the request context is done: a write blocked on a
	// reader that stopped consuming (client disconnect) would otherwise hang
	// this goroutine and the upstream connection forever.
	go func() {
		<-ctx.Done()
		_ = pw.CloseWithError(ctx.Err())
	}()
	id := "chatcmpl-" + randomHex(8)
	created := time.Now().Unix()
	go func() {
		defer upResp.Body.Close()
		defer pw.Close()
		completed := false
		var contextID string
		var finalUsage *usageCounts
		var streamErrMsg string
		finish := "stop"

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
				return
			}
			_, _ = fmt.Fprintf(pw, "data: %s\n\n", b)
		}

		readErr := readSSEEvents(upResp.Body, func(ev sseEvent) bool {
			if ctx.Err() != nil {
				return false
			}
			text, reasoning, cid, fin, errMsg, u := parseV5EventData(ev)
			if cid != "" {
				contextID = cid
			}
			if u != nil {
				finalUsage = u
			}
			if reasoning != "" {
				writeChunk(map[string]any{"reasoning_content": reasoning}, nil, nil)
			}
			if text != "" {
				writeChunk(map[string]any{"content": text}, nil, nil)
			}
			if errMsg != "" {
				streamErrMsg = errMsg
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

		if !completed && ctx.Err() != nil {
			client.sendV5Stop(a, contextID)
			return
		}
		if streamErrMsg != "" {
			errBody, err := json.Marshal(map[string]any{
				"error": map[string]any{
					"message": streamErrMsg,
					"type":    "upstream_error",
				},
			})
			if err == nil {
				_, _ = fmt.Fprintf(pw, "data: %s\n\n", errBody)
			}
			return
		}
		if readErr != nil && !completed {
			// The upstream stream broke: surface the failure instead of a
			// completion that looks normal.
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

func collectV5ToOpenAI(body io.Reader, model string) (*http.Response, error) {
	var textBuf, reasonBuf strings.Builder
	var usage usageCounts
	var streamErrMsg string
	finish := "stop"
	if err := readSSEEvents(body, func(ev sseEvent) bool {
		text, reasoning, _, fin, errMsg, u := parseV5EventData(ev)
		if text != "" {
			textBuf.WriteString(text)
		}
		if reasoning != "" {
			reasonBuf.WriteString(reasoning)
		}
		if u != nil {
			usage = *u
		}
		if errMsg != "" {
			streamErrMsg = errMsg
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
			fmt.Sprintf("read trae v5 stream: %v", err), "upstream_error"), nil
	}
	if streamErrMsg != "" {
		return errorResponse(http.StatusBadGateway, streamErrMsg, "upstream_error"), nil
	}
	return jsonCompletionResponse(model, textBuf.String(), reasonBuf.String(), finish, usage), nil
}

func toOpenAIUsage(u usageCounts) map[string]any {
	out := map[string]any{
		"prompt_tokens":     u.PromptTokens,
		"completion_tokens": u.CompletionTokens,
		"total_tokens":      u.PromptTokens + u.CompletionTokens,
	}
	if u.CachedTokens > 0 {
		out["prompt_tokens_details"] = map[string]any{"cached_tokens": u.CachedTokens}
	}
	if u.ReasoningTokens > 0 {
		out["completion_tokens_details"] = map[string]any{"reasoning_tokens": u.ReasoningTokens}
	}
	return out
}

// jsonBodyResponse builds a response from an already-encoded JSON body.
func jsonBodyResponse(status int, body []byte) *http.Response {
	return &http.Response{
		StatusCode:    status,
		Status:        fmt.Sprintf("%d %s", status, http.StatusText(status)),
		Header:        http.Header{"Content-Type": []string{"application/json"}},
		ContentLength: int64(len(body)),
		Body:          io.NopCloser(bytes.NewReader(body)),
	}
}

// encodeErrorResponse renders a JSON error body, falling back to a static
// body when the payload cannot be encoded.
func encodeErrorResponse(status int, msg, errType string) *http.Response {
	body, err := json.Marshal(map[string]any{
		"error": map[string]any{
			"message": msg,
			"type":    errType,
		},
	})
	if err != nil {
		return jsonBodyResponse(http.StatusInternalServerError,
			[]byte(`{"error":{"message":"failed to encode error response","type":"server_error"}}`))
	}
	return jsonBodyResponse(status, body)
}

func jsonCompletionResponse(model, content, reasoning, finish string, usage usageCounts) *http.Response {
	msg := map[string]any{
		"role":    "assistant",
		"content": content,
	}
	if reasoning != "" {
		msg["reasoning_content"] = reasoning
	}
	body, err := json.Marshal(map[string]any{
		"id":      "chatcmpl-" + randomHex(8),
		"object":  "chat.completion",
		"created": time.Now().Unix(),
		"model":   model,
		"choices": []any{
			map[string]any{
				"index":         0,
				"message":       msg,
				"finish_reason": finish,
			},
		},
		"usage": toOpenAIUsage(usage),
	})
	if err != nil {
		return encodeErrorResponse(http.StatusInternalServerError,
			"failed to encode completion response", "server_error")
	}
	return jsonBodyResponse(http.StatusOK, body)
}

func errorResponse(status int, msg, errType string) *http.Response {
	return encodeErrorResponse(status, msg, errType)
}

func mapTraeError(httpStatus int, raw []byte) (int, string) {
	var env map[string]any
	// A non-JSON upstream body leaves env empty; the generic fallback message
	// below still describes the failure.
	if err := json.Unmarshal(raw, &env); err != nil {
		env = nil
	}
	code, _ := asInt(env["code"])
	msg := firstString(env, "message", "msg", "error")
	if msg == "" {
		msg = fmt.Sprintf("trae upstream error (HTTP %d)", httpStatus)
	}
	switch {
	case httpStatus == http.StatusUnauthorized || code == 1001:
		return http.StatusUnauthorized, msg
	case code == 4008 || code == 1005 || code == 4011:
		return http.StatusTooManyRequests, fmt.Sprintf("%s (code %d)", msg, code)
	default:
		if httpStatus >= 400 && httpStatus < 600 {
			return httpStatus, msg
		}
		return http.StatusBadGateway, msg
	}
}
