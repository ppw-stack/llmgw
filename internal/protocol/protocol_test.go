package protocol

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/tidwall/gjson"
)

func TestAnthropicToOpenAIChatRequest(t *testing.T) {
	t.Parallel()
	in := `{
		"model": "auto-deepseek-v4.1-flash",
		"max_tokens": 1024,
		"temperature": 0.3,
		"system": [{"type":"text","text":"You are concise."}],
		"tools": [{
			"name": "get_weather",
			"description": "Lookup weather",
			"input_schema": {"type":"object","properties":{"city":{"type":"string"}},"required":["city"]}
		}],
		"tool_choice": {"type":"tool","name":"get_weather","disable_parallel_tool_use":true},
		"messages": [
			{"role":"user","content":[{"type":"text","text":"Weather in Tokyo?"},{"type":"image","source":{"type":"base64","media_type":"image/png","data":"AAAA"}}]},
			{"role":"assistant","content":[{"type":"thinking","thinking":"need tool","signature":"sig1"},{"type":"tool_use","id":"toolu_1","name":"get_weather","input":{"city":"Tokyo"}}]},
			{"role":"user","content":[{"type":"tool_result","tool_use_id":"toolu_1","content":"22C sunny"},{"type":"text","text":"Thanks"}]}
		]
	}`

	out, err := TranslateRequest(WireAnthropic, WireOpenAIChat, []byte(in), "deepseek-v4.1-flash", true)
	if err != nil {
		t.Fatalf("TranslateRequest: %v", err)
	}
	if gjson.GetBytes(out, "model").String() != "deepseek-v4.1-flash" {
		t.Fatalf("model = %s", gjson.GetBytes(out, "model").String())
	}
	if !gjson.GetBytes(out, "stream").Bool() || !gjson.GetBytes(out, "stream_options.include_usage").Bool() {
		t.Fatalf("forceStream should enable stream + stream_options: %s", out)
	}
	if gjson.GetBytes(out, "messages.0.role").String() != "system" || gjson.GetBytes(out, "messages.0.content").String() != "You are concise." {
		t.Fatalf("system message = %s", gjson.GetBytes(out, "messages.0").Raw)
	}
	// User turn with image should become multimodal array.
	if gjson.GetBytes(out, "messages.1.content.1.image_url.url").String() != "data:image/png;base64,AAAA" {
		t.Fatalf("image block = %s", gjson.GetBytes(out, "messages.1").Raw)
	}
	// Assistant tool_use becomes tool_calls.
	if gjson.GetBytes(out, "messages.2.tool_calls.0.id").String() != "toolu_1" ||
		gjson.GetBytes(out, "messages.2.tool_calls.0.function.name").String() != "get_weather" {
		t.Fatalf("assistant tool_calls = %s", gjson.GetBytes(out, "messages.2").Raw)
	}
	// Mixed tool_result + text splits into role:tool then role:user.
	if gjson.GetBytes(out, "messages.3.role").String() != "tool" ||
		gjson.GetBytes(out, "messages.3.tool_call_id").String() != "toolu_1" ||
		gjson.GetBytes(out, "messages.3.content").String() != "22C sunny" {
		t.Fatalf("tool message = %s", gjson.GetBytes(out, "messages.3").Raw)
	}
	if gjson.GetBytes(out, "messages.4.role").String() != "user" ||
		gjson.GetBytes(out, "messages.4.content").String() != "Thanks" {
		t.Fatalf("trailing user message = %s", gjson.GetBytes(out, "messages.4").Raw)
	}
	if gjson.GetBytes(out, "tool_choice.function.name").String() != "get_weather" ||
		gjson.GetBytes(out, "parallel_tool_calls").Bool() != false {
		t.Fatalf("tool_choice = %s", out)
	}
}

func TestOpenAIChatToAnthropicRequest(t *testing.T) {
	t.Parallel()
	in := `{
		"model": "claude-sonnet",
		"reasoning_effort": "medium",
		"messages": [
			{"role":"developer","content":"Be brief."},
			{"role":"user","content":"Check A and B"},
			{"role":"assistant","content":null,"tool_calls":[
				{"id":"c1","type":"function","function":{"name":"f","arguments":"{\"x\":1}"}},
				{"id":"c2","type":"function","function":{"name":"f","arguments":"{\"x\":2}"}}
			]},
			{"role":"tool","tool_call_id":"c1","content":"r1"},
			{"role":"tool","tool_call_id":"c2","content":"r2"}
		],
		"tools": [{"type":"function","function":{"name":"f","parameters":{"type":"object"}}}],
		"tool_choice": "required"
	}`

	out, err := TranslateRequest(WireOpenAIChat, WireAnthropic, []byte(in), "claude-up", true)
	if err != nil {
		t.Fatalf("TranslateRequest: %v", err)
	}
	if gjson.GetBytes(out, "model").String() != "claude-up" {
		t.Fatalf("model = %s", gjson.GetBytes(out, "model").String())
	}
	if gjson.GetBytes(out, "max_tokens").Int() <= 8192 {
		t.Fatalf("max_tokens should exceed thinking budget 8192: %s", out)
	}
	if gjson.GetBytes(out, "thinking.type").String() != "enabled" || gjson.GetBytes(out, "thinking.budget_tokens").Int() != 8192 {
		t.Fatalf("thinking = %s", gjson.GetBytes(out, "thinking").Raw)
	}
	if gjson.GetBytes(out, "system.0.text").String() != "Be brief." {
		t.Fatalf("system = %s", gjson.GetBytes(out, "system").Raw)
	}
	// Two consecutive tool messages must merge into a single user message.
	if gjson.GetBytes(out, "messages.#").Int() != 3 {
		t.Fatalf("expected 3 alternating messages, got %s", gjson.GetBytes(out, "messages").Raw)
	}
	if gjson.GetBytes(out, "messages.2.role").String() != "user" ||
		gjson.GetBytes(out, "messages.2.content.#").Int() != 2 ||
		gjson.GetBytes(out, "messages.2.content.0.tool_use_id").String() != "c1" ||
		gjson.GetBytes(out, "messages.2.content.1.tool_use_id").String() != "c2" {
		t.Fatalf("merged tool results = %s", gjson.GetBytes(out, "messages.2").Raw)
	}
	if gjson.GetBytes(out, "tool_choice.type").String() != "any" {
		t.Fatalf("tool_choice = %s", gjson.GetBytes(out, "tool_choice").Raw)
	}
}

func TestOpenAIStreamToAnthropicStream(t *testing.T) {
	t.Parallel()
	upstreamSSE := strings.Join([]string{
		`data: {"id":"cmb-1","object":"chat.completion.chunk","model":"deepseek-v4.1-flash","choices":[{"index":0,"delta":{"role":"assistant","reasoning_content":"Let me "},"finish_reason":null}]}`,
		`data: {"id":"cmb-1","object":"chat.completion.chunk","model":"deepseek-v4.1-flash","choices":[{"index":0,"delta":{"reasoning_content":"think."},"finish_reason":null}]}`,
		`data: {"id":"cmb-1","object":"chat.completion.chunk","model":"deepseek-v4.1-flash","choices":[{"index":0,"delta":{"content":"Hello "},"finish_reason":null}]}`,
		`data: {"id":"cmb-1","object":"chat.completion.chunk","model":"deepseek-v4.1-flash","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"call_1","type":"function","function":{"name":"lookup","arguments":"{\"q\":"}}]},"finish_reason":null}]}`,
		`data: {"id":"cmb-1","object":"chat.completion.chunk","model":"deepseek-v4.1-flash","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"function":{"arguments":"\"go\"}"}}]},"finish_reason":null}]}`,
		`data: {"id":"cmb-1","object":"chat.completion.chunk","model":"deepseek-v4.1-flash","choices":[{"index":0,"delta":{},"finish_reason":"tool_calls"}]}`,
		`data: {"id":"cmb-1","object":"chat.completion.chunk","model":"deepseek-v4.1-flash","choices":[],"usage":{"prompt_tokens":100,"completion_tokens":25,"prompt_tokens_details":{"cached_tokens":40}}}`,
		`data: [DONE]`,
	}, "\n\n") + "\n\n"

	rec := httptest.NewRecorder()
	firstByteSeen := false
	usage, written, ended, err := StreamTranslate(
		context.Background(),
		rec,
		io.NopCloser(strings.NewReader(upstreamSSE)),
		WireOpenAIChat,
		WireAnthropic,
		"auto-deepseek-v4.1-flash",
		5*time.Second,
		func() { firstByteSeen = true },
	)
	if err != nil {
		t.Fatalf("StreamTranslate: %v", err)
	}
	if !firstByteSeen || written == 0 || !ended {
		t.Fatalf("firstByte=%v written=%d ended=%v", firstByteSeen, written, ended)
	}
	if usage.NonCachedInputTokens != 60 || usage.CacheReadTokens != 40 || usage.OutputTokens != 25 || usage.TotalInputTokens() != 100 {
		t.Fatalf("unexpected usage: %+v", usage)
	}

	frames := parseSSEFrames(t, rec.Body.String())
	if len(frames) == 0 {
		t.Fatal("expected anthropic SSE frames")
	}
	// Verify every event: name matches data.type strictly.
	var types []string
	for _, f := range frames {
		dt := gjson.GetBytes(f.Data, "type").String()
		if f.Event != dt {
			t.Fatalf("SSE event name %q != data.type %q", f.Event, dt)
		}
		types = append(types, dt)
	}
	if types[0] != "message_start" || types[len(types)-2] != "message_delta" || types[len(types)-1] != "message_stop" {
		t.Fatalf("unexpected event sequence: %v", types)
	}
	if gjson.GetBytes(frames[0].Data, "message.model").String() != "auto-deepseek-v4.1-flash" {
		t.Fatalf("client model not preserved: %s", frames[0].Data)
	}
	deltaFrame := frames[len(frames)-2]
	if gjson.GetBytes(deltaFrame.Data, "delta.stop_reason").String() != "tool_use" {
		t.Fatalf("stop_reason = %s", deltaFrame.Data)
	}
	if gjson.GetBytes(deltaFrame.Data, "usage.input_tokens").Int() != 60 ||
		gjson.GetBytes(deltaFrame.Data, "usage.cache_read_input_tokens").Int() != 40 ||
		gjson.GetBytes(deltaFrame.Data, "usage.output_tokens").Int() != 25 {
		t.Fatalf("message_delta usage = %s", deltaFrame.Data)
	}
}

func TestAnthropicStreamToOpenAIChatStream(t *testing.T) {
	t.Parallel()
	upstreamSSE := strings.Join([]string{
		"event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"msg_1\",\"model\":\"claude-up\",\"usage\":{\"input_tokens\":50,\"cache_read_input_tokens\":20,\"cache_creation_input_tokens\":10}}}",
		"event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"thinking\",\"thinking\":\"\"}}",
		"event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"thinking_delta\",\"thinking\":\"plan\"}}",
		"event: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":0}",
		"event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":1,\"content_block\":{\"type\":\"text\",\"text\":\"\"}}",
		"event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":1,\"delta\":{\"type\":\"text_delta\",\"text\":\"OK\"}}",
		"event: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":1}",
		"event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"},\"usage\":{\"output_tokens\":7}}",
		"event: message_stop\ndata: {\"type\":\"message_stop\"}",
	}, "\n\n") + "\n\n"

	rec := httptest.NewRecorder()
	usage, _, ended, err := StreamTranslate(
		context.Background(),
		rec,
		io.NopCloser(strings.NewReader(upstreamSSE)),
		WireAnthropic,
		WireOpenAIChat,
		"claude-logical",
		5*time.Second,
		nil,
	)
	if err != nil {
		t.Fatalf("StreamTranslate: %v", err)
	}
	if !ended {
		t.Fatal("expected stream ended")
	}
	if usage.TotalInputTokens() != 80 || usage.CacheReadTokens != 20 || usage.CacheWriteTokens != 10 || usage.OutputTokens != 7 {
		t.Fatalf("unexpected usage: %+v", usage)
	}
	out := rec.Body.String()
	if !strings.Contains(out, `"reasoning_content":"plan"`) || !strings.Contains(out, `"content":"OK"`) || !strings.Contains(out, "data: [DONE]") {
		t.Fatalf("unexpected OpenAI SSE output:\n%s", out)
	}
	if !strings.Contains(out, `"prompt_tokens":80`) || !strings.Contains(out, `"cached_tokens":20`) {
		t.Fatalf("expected OpenAI prompt_tokens=80 & cached_tokens=20:\n%s", out)
	}
}

func TestResponsesRequestAndStreamTranslation(t *testing.T) {
	t.Parallel()
	// previous_response_id must be rejected cleanly on translated paths.
	_, err := TranslateRequest(WireOpenAIResponses, WireOpenAIChat,
		[]byte(`{"model":"m","previous_response_id":"resp_prev","input":"next"}`), "up", true)
	if !errors.Is(err, ErrUnsupportedFeature) {
		t.Fatalf("expected ErrUnsupportedFeature, got %v", err)
	}

	reqBody := `{
		"model": "auto-deepseek-v4.1-flash",
		"instructions": "Be terse",
		"max_output_tokens": 256,
		"input": [
			{"type":"message","role":"user","content":[{"type":"input_text","text":"Hi"}]},
			{"type":"function_call","call_id":"call_1","name":"ping","arguments":"{\"host\":\"a\"}"},
			{"type":"function_call_output","call_id":"call_1","output":"pong"}
		],
		"tools": [{"type":"function","name":"ping","description":"ping host","parameters":{"type":"object"}}]
	}`
	chatReq, err := TranslateRequest(WireOpenAIResponses, WireOpenAIChat, []byte(reqBody), "deepseek-v4.1-flash", true)
	if err != nil {
		t.Fatalf("Responses -> Chat: %v", err)
	}
	if gjson.GetBytes(chatReq, "messages.0.role").String() != "system" ||
		gjson.GetBytes(chatReq, "messages.1.role").String() != "user" ||
		gjson.GetBytes(chatReq, "messages.2.tool_calls.0.function.name").String() != "ping" ||
		gjson.GetBytes(chatReq, "messages.3.role").String() != "tool" {
		t.Fatalf("translated chat req = %s", chatReq)
	}

	// Stream OpenAI Chat SSE -> Responses SSE.
	upstreamSSE := strings.Join([]string{
		`data: {"id":"cmb-2","choices":[{"index":0,"delta":{"role":"assistant","content":"All "},"finish_reason":null}]}`,
		`data: {"id":"cmb-2","choices":[{"index":0,"delta":{"content":"good"},"finish_reason":null}]}`,
		`data: {"id":"cmb-2","choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}`,
		`data: {"id":"cmb-2","choices":[],"usage":{"prompt_tokens":15,"completion_tokens":2}}`,
		`data: [DONE]`,
	}, "\n\n") + "\n\n"

	rec := httptest.NewRecorder()
	_, _, ended, err := StreamTranslate(
		context.Background(),
		rec,
		io.NopCloser(strings.NewReader(upstreamSSE)),
		WireOpenAIChat,
		WireOpenAIResponses,
		"auto-deepseek-v4.1-flash",
		5*time.Second,
		nil,
	)
	if err != nil || !ended {
		t.Fatalf("StreamTranslate err=%v ended=%v", err, ended)
	}
	frames := parseSSEFrames(t, rec.Body.String())
	if len(frames) < 5 {
		t.Fatalf("expected responses SSE frames, got %d", len(frames))
	}
	for i, f := range frames {
		if int(gjson.GetBytes(f.Data, "sequence_number").Int()) != i {
			t.Fatalf("sequence_number at frame %d = %d", i, gjson.GetBytes(f.Data, "sequence_number").Int())
		}
	}
	last := frames[len(frames)-1]
	if last.Event != "response.completed" ||
		gjson.GetBytes(last.Data, "response.output.0.content.0.text").String() != "All good" ||
		gjson.GetBytes(last.Data, "response.usage.input_tokens").Int() != 15 {
		t.Fatalf("last responses frame = %s %s", last.Event, last.Data)
	}
}

func TestAggregatorDetectsTruncatedStream(t *testing.T) {
	t.Parallel()
	// Stream drops mid-reply with neither finish_reason nor [DONE].
	truncated := "data: {\"id\":\"c1\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"half\"},\"finish_reason\":null}]}\n\n"
	_, err := AggregateStream(context.Background(), io.NopCloser(strings.NewReader(truncated)), WireOpenAIChat, "m", 5*time.Second)
	if !errors.Is(err, ErrTruncatedStream) {
		t.Fatalf("expected ErrTruncatedStream, got %v", err)
	}

	// Properly terminated stream succeeds and encodes cleanly to all 3 formats.
	complete := truncated +
		"data: {\"id\":\"c1\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"-done\"},\"finish_reason\":\"stop\"}],\"usage\":{\"prompt_tokens\":10,\"completion_tokens\":4}}\n\n" +
		"data: [DONE]\n\n"
	resp, err := AggregateStream(context.Background(), io.NopCloser(strings.NewReader(complete)), WireOpenAIChat, "m", 5*time.Second)
	if err != nil {
		t.Fatalf("AggregateStream: %v", err)
	}
	for _, wire := range []WireProtocol{WireOpenAIChat, WireAnthropic, WireOpenAIResponses} {
		raw, err := EncodeResponse(wire, resp, "m")
		if err != nil || !json.Valid(raw) {
			t.Fatalf("EncodeResponse(%s): err=%v raw=%s", wire, err, raw)
		}
		if !strings.Contains(string(raw), "half-done") {
			t.Fatalf("EncodeResponse(%s) missing text: %s", wire, raw)
		}
	}
}

func TestEstimateAnthropicInputTokens(t *testing.T) {
	t.Parallel()
	body := `{"model":"m","system":"你是一个助手","messages":[{"role":"user","content":[{"type":"text","text":"hello world"},{"type":"image","source":{"type":"base64","media_type":"image/png","data":"` + strings.Repeat("A", 10000) + `"}}]}]}`
	n, err := EstimateAnthropicInputTokens([]byte(body))
	if err != nil {
		t.Fatalf("EstimateAnthropicInputTokens: %v", err)
	}
	// Image must be counted as ~1000 tokens, not 10000/4=2500.
	if n < 900 || n > 1300 {
		t.Fatalf("unexpected token estimate %d", n)
	}
}

func TestThinkingBudgetClampedToExplicitMaxTokens(t *testing.T) {
	t.Parallel()
	// Client max_tokens=4096 with reasoning_effort="medium" (budget=8192):
	// max_tokens must stay 4096 and budget_tokens must shrink to 3072.
	out, err := TranslateRequest(
		WireOpenAIChat,
		WireAnthropic,
		[]byte(`{"model":"m","max_tokens":4096,"reasoning_effort":"medium","messages":[{"role":"user","content":"hi"}]}`),
		"claude-up",
		true,
	)
	if err != nil {
		t.Fatalf("TranslateRequest: %v", err)
	}
	if got := gjson.GetBytes(out, "max_tokens").Int(); got != 4096 {
		t.Fatalf("max_tokens inflated: got %d, want 4096; body=%s", got, out)
	}
	if got := gjson.GetBytes(out, "thinking.budget_tokens").Int(); got != 3072 {
		t.Fatalf("thinking.budget_tokens: got %d, want 3072; body=%s", got, out)
	}

	// Client max_tokens=100 cannot fit minimum 1024-token budget: keep max_tokens=100 and omit thinking.
	outSmall, err := TranslateRequest(
		WireOpenAIChat,
		WireAnthropic,
		[]byte(`{"model":"m","max_tokens":100,"reasoning_effort":"medium","messages":[{"role":"user","content":"hi"}]}`),
		"claude-up",
		true,
	)
	if err != nil {
		t.Fatalf("TranslateRequest(small): %v", err)
	}
	if got := gjson.GetBytes(outSmall, "max_tokens").Int(); got != 100 {
		t.Fatalf("max_tokens inflated: got %d, want 100; body=%s", got, outSmall)
	}
	if gjson.GetBytes(outSmall, "thinking").Exists() {
		t.Fatalf("expected thinking omitted when max_tokens<=1024: %s", outSmall)
	}
}

func TestOpenAIReasoningWithoutSignaturePreservedInAnthropic(t *testing.T) {
	t.Parallel()
	out, err := TranslateRequest(
		WireOpenAIChat,
		WireAnthropic,
		[]byte(`{"model":"m","messages":[{"role":"assistant","reasoning_content":"step 1","content":""},{"role":"user","content":"next"}]}`),
		"claude-up",
		true,
	)
	if err != nil {
		t.Fatalf("TranslateRequest: %v", err)
	}
	if gjson.GetBytes(out, "messages.0.role").String() != "assistant" ||
		gjson.GetBytes(out, "messages.0.content.0.type").String() != "thinking" ||
		gjson.GetBytes(out, "messages.0.content.0.thinking").String() != "step 1" {
		t.Fatalf("thinking-only assistant message dropped: %s", out)
	}
	if gjson.GetBytes(out, "messages.0.content.0.signature").Exists() {
		t.Fatalf("unexpected signature field: %s", out)
	}
}

func TestEncodeChatRequestMapsThinkingToReasoningEffort(t *testing.T) {
	t.Parallel()
	out, err := TranslateRequest(
		WireAnthropic,
		WireOpenAIChat,
		[]byte(`{"model":"m","max_tokens":16384,"thinking":{"type":"enabled","budget_tokens":8192},"messages":[{"role":"user","content":"hi"}]}`),
		"gpt-up",
		true,
	)
	if err != nil {
		t.Fatalf("TranslateRequest: %v", err)
	}
	if got := gjson.GetBytes(out, "reasoning_effort").String(); got != "medium" {
		t.Fatalf("reasoning_effort: got %q, want %q; body=%s", got, "medium", out)
	}
}

func TestChatStreamEncoderDeduplicatesToolCallMetadata(t *testing.T) {
	t.Parallel()
	rec := httptest.NewRecorder()
	enc := NewChatStreamEncoder(rec, nil, "m", nil)
	for _, ev := range []IREvent{
		{Type: EventToolCallStart, ToolIndex: 0, ToolID: "call_1", ToolName: "lookup"},
		{Type: EventToolCallStart, ToolIndex: 0, ToolID: "call_1", ToolName: "lookup"},
		{Type: EventToolCallDelta, ToolIndex: 0, ArgumentsDelta: `{"a":1}`},
		{Type: EventMessageEnd, StopReason: StopToolUse},
	} {
		if err := enc.Encode(ev); err != nil {
			t.Fatalf("Encode(%s): %v", ev.Type, err)
		}
	}
	frames := parseSSEFrames(t, rec.Body.String())
	idCount := 0
	nameCount := 0
	for _, f := range frames {
		if string(f.Data) == "[DONE]" {
			continue
		}
		if gjson.GetBytes(f.Data, "choices.0.delta.tool_calls.0.id").Exists() {
			idCount++
		}
		if gjson.GetBytes(f.Data, "choices.0.delta.tool_calls.0.function.name").Exists() {
			nameCount++
		}
	}
	if idCount != 1 || nameCount != 1 {
		t.Fatalf("expected 1 id and 1 name frame, got id=%d name=%d:\n%s", idCount, nameCount, rec.Body.String())
	}
}

func TestDecodeResponsesRequestErrorsOnInvalidFields(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		body string
	}{
		{"invalid tool_choice object", `{"model":"m","input":"hi","tool_choice":{"name":123}}`},
		{"invalid input item", `{"model":"m","input":["not-an-object"]}`},
		{"invalid item content", `{"model":"m","input":[{"type":"message","role":"user","content":123}]}`},
	}
	for _, tc := range cases {
		if _, err := DecodeResponsesRequest([]byte(tc.body)); err == nil {
			t.Fatalf("%s: expected error, got nil", tc.name)
		}
	}
}

func TestAggregateStreamSizeLimitAndCancel(t *testing.T) {
	old := maxAggregatedStreamBytes
	maxAggregatedStreamBytes = 128
	defer func() { maxAggregatedStreamBytes = old }()

	big := strings.Repeat("data: {\"id\":\"c1\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"abcdefghij\"}}]}\n\n", 4)
	_, err := AggregateStream(context.Background(), io.NopCloser(strings.NewReader(big)), WireOpenAIChat, "m", 5*time.Second)
	if !errors.Is(err, ErrResponseTooLarge) {
		t.Fatalf("expected ErrResponseTooLarge, got %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err = AggregateStream(ctx, io.NopCloser(strings.NewReader(big)), WireOpenAIChat, "m", 5*time.Second)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got %v", err)
	}

	rec := httptest.NewRecorder()
	_, _, _, err = StreamTranslate(ctx, rec, io.NopCloser(strings.NewReader(big)), WireOpenAIChat, WireAnthropic, "m", 5*time.Second, nil)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("StreamTranslate: expected context.Canceled, got %v", err)
	}
}

func parseSSEFrames(t *testing.T, body string) []SSEFrame {
	t.Helper()
	r := NewSSEReader(io.NopCloser(strings.NewReader(body)), 0)
	defer r.Close()
	var frames []SSEFrame
	for {
		f, err := r.Next()
		if errors.Is(err, io.EOF) {
			return frames
		}
		if err != nil {
			t.Fatalf("SSEReader: %v", err)
		}
		frames = append(frames, f)
	}
}
