package transport

import (
	"bytes"
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/pw/llmgw/internal/config"
	"github.com/pw/llmgw/internal/ingress"
	"github.com/pw/llmgw/internal/preset"
	"github.com/pw/llmgw/internal/router"
	"github.com/pw/llmgw/internal/store"
	"github.com/tidwall/gjson"
)

func openTestRouterAndForwarder(t *testing.T, cfg *config.Config) (*Forwarder, *router.Router, *store.Store) {
	t.Helper()
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	rt := router.New()
	if err := rt.Reload(cfg); err != nil {
		t.Fatalf("router reload: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "t.db"), logger)
	if err != nil {
		t.Fatalf("store open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	return NewWithTimeout(rt, st, logger, 5*time.Second), rt, st
}

// TestAnthropicToStreamOnlyOpenAI exercises WorkBuddy-style upstreams that
// only accept OpenAI Chat streaming requests, served to both streaming and
// non-streaming Anthropic clients.
func TestAnthropicToStreamOnlyOpenAI(t *testing.T) {
	t.Parallel()
	var gotPath, gotAuth, gotBeta string
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		gotAuth = r.Header.Get("Authorization")
		gotBeta = r.Header.Get("Anthropic-Beta")
		body, _ := io.ReadAll(r.Body)
		if !gjson.GetBytes(body, "stream").Bool() {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = io.WriteString(w, `{"code":11101,"msg":"Non-stream chat request is currently not supported"}`)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data: {\"id\":\"wb-1\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"reasoning_content\":\"hmm\",\"content\":\"\"},\"finish_reason\":null}]}\n\n")
		_, _ = io.WriteString(w, "data: {\"id\":\"wb-1\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"OK\"},\"finish_reason\":null}]}\n\n")
		_, _ = io.WriteString(w, "data: {\"id\":\"wb-1\",\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}],\"usage\":{\"prompt_tokens\":30,\"completion_tokens\":5,\"prompt_tokens_details\":{\"cached_tokens\":10}}}\n\n")
		_, _ = io.WriteString(w, "data: [DONE]\n\n")
	}))
	t.Cleanup(up.Close)

	cfg := &config.Config{
		Instances: []config.Instance{{
			Name:      "workbuddy",
			Preset:    "workbuddy",
			APIKey:    upstreamTestKey(),
			Endpoints: []config.Endpoint{{Protocol: config.ProtocolOpenAI, BaseURL: up.URL}},
			Models:    []string{"deepseek-v4.1-flash"},
		}},
		Models: []config.Model{{
			Name:      "auto-deepseek-v4.1-flash",
			Instances: []config.ModelInstance{{Name: "workbuddy", Upstream: "deepseek-v4.1-flash"}},
		}},
	}
	fwd, rt, st := openTestRouterAndForwarder(t, cfg)
	targets, err := rt.Resolve(config.ProtocolAnthropic, "auto-deepseek-v4.1-flash")
	if err != nil {
		t.Fatal(err)
	}

	// 1. Non-streaming Anthropic call.
	raw := []byte(`{"model":"auto-deepseek-v4.1-flash","max_tokens":64,"messages":[{"role":"user","content":"hi"}]}`)
	req := httptest.NewRequest(http.MethodPost, "/anthropic/v1/messages", bytes.NewReader(raw))
	req.Header.Set("Anthropic-Beta", "prompt-caching-2024-07-31")
	rec := httptest.NewRecorder()
	fwd.Forward(rec, req, Request{
		Protocol:  config.ProtocolAnthropic,
		Endpoint:  EndpointDefault,
		Meta:      ingress.Meta{Model: "auto-deepseek-v4.1-flash", Stream: false, RawBody: raw},
		Targets:   targets,
		APIKeyID:  1,
		RequestID: "req-wb-anthro-1",
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
	if gotPath != "/chat/completions" || gotAuth != "Bearer "+upstreamTestKey() || gotBeta != "" {
		t.Fatalf("path=%q auth=%q beta=%q", gotPath, gotAuth, gotBeta)
	}
	if gjson.GetBytes(rec.Body.Bytes(), "type").String() != "message" ||
		gjson.GetBytes(rec.Body.Bytes(), "content.0.type").String() != "thinking" ||
		gjson.GetBytes(rec.Body.Bytes(), "content.1.text").String() != "OK" ||
		gjson.GetBytes(rec.Body.Bytes(), "usage.input_tokens").Int() != 20 ||
		gjson.GetBytes(rec.Body.Bytes(), "usage.cache_read_input_tokens").Int() != 10 {
		t.Fatalf("unexpected anthropic JSON: %s", rec.Body.String())
	}

	// 2. Streaming Anthropic call.
	rawStream := []byte(`{"model":"auto-deepseek-v4.1-flash","stream":true,"max_tokens":64,"messages":[{"role":"user","content":"hi"}]}`)
	reqS := httptest.NewRequest(http.MethodPost, "/anthropic/v1/messages", bytes.NewReader(rawStream))
	recS := httptest.NewRecorder()
	fwd.Forward(recS, reqS, Request{
		Protocol:  config.ProtocolAnthropic,
		Endpoint:  EndpointDefault,
		Meta:      ingress.Meta{Model: "auto-deepseek-v4.1-flash", Stream: true, RawBody: rawStream},
		Targets:   targets,
		APIKeyID:  1,
		RequestID: "req-wb-anthro-2",
	})
	if recS.Code != http.StatusOK {
		t.Fatalf("stream status=%d body=%s", recS.Code, recS.Body.String())
	}
	out := recS.Body.String()
	if !strings.Contains(out, "event: message_start") ||
		!strings.Contains(out, "thinking_delta") ||
		!strings.Contains(out, "text_delta") ||
		!strings.Contains(out, "event: message_stop") {
		t.Fatalf("unexpected anthropic SSE:\n%s", out)
	}

	logs := waitLogs(t, st, 2)
	if logs[0].PromptTokens != 20 || logs[0].CacheReadTokens != 10 || logs[0].CompletionTokens != 5 || logs[0].UsageEstimated {
		t.Fatalf("unexpected usage log: %+v", logs[0])
	}
}

// TestStreamOnlySameProtocolNonStreamAggregates verifies OpenAI non-streaming
// requests targeting a StreamOnly preset (workbuddy) are executed with
// stream=true upstream and aggregated back into a chat.completion JSON body.
func TestStreamOnlySameProtocolNonStreamAggregates(t *testing.T) {
	t.Parallel()
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		if !gjson.GetBytes(body, "stream").Bool() {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = io.WriteString(w, `{"code":11101,"msg":"Non-stream chat request is currently not supported"}`)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data: {\"id\":\"wb-2\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"content\":\"hello world\"},\"finish_reason\":null}]}\n\n")
		_, _ = io.WriteString(w, "data: {\"id\":\"wb-2\",\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}],\"usage\":{\"prompt_tokens\":12,\"completion_tokens\":3}}\n\n")
		_, _ = io.WriteString(w, "data: [DONE]\n\n")
	}))
	t.Cleanup(up.Close)

	cfg := &config.Config{
		Instances: []config.Instance{{
			Name:      "workbuddy",
			Preset:    "workbuddy",
			APIKey:    upstreamTestKey(),
			Endpoints: []config.Endpoint{{Protocol: config.ProtocolOpenAI, BaseURL: up.URL}},
			Models:    []string{"deepseek-v4.1-flash"},
		}},
		Models: []config.Model{{
			Name:      "auto-deepseek-v4.1-flash",
			Instances: []config.ModelInstance{{Name: "workbuddy", Upstream: "deepseek-v4.1-flash"}},
		}},
	}
	fwd, rt, _ := openTestRouterAndForwarder(t, cfg)
	targets, err := rt.Resolve(config.ProtocolOpenAI, "auto-deepseek-v4.1-flash")
	if err != nil {
		t.Fatal(err)
	}
	if !targets[0].StreamOnly || !targets[0].NoResponses {
		t.Fatalf("expected workbuddy capabilities set: %+v", targets[0])
	}

	raw := []byte(`{"model":"auto-deepseek-v4.1-flash","messages":[{"role":"user","content":"hi"}]}`)
	req := httptest.NewRequest(http.MethodPost, "/openai/v1/chat/completions", bytes.NewReader(raw))
	rec := httptest.NewRecorder()
	fwd.Forward(rec, req, Request{
		Protocol:  config.ProtocolOpenAI,
		Endpoint:  EndpointDefault,
		Meta:      ingress.Meta{Model: "auto-deepseek-v4.1-flash", Stream: false, RawBody: raw},
		Targets:   targets,
		APIKeyID:  1,
		RequestID: "req-wb-openai-ns",
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
	if gjson.GetBytes(rec.Body.Bytes(), "object").String() != "chat.completion" ||
		gjson.GetBytes(rec.Body.Bytes(), "choices.0.message.content").String() != "hello world" ||
		gjson.GetBytes(rec.Body.Bytes(), "usage.prompt_tokens").Int() != 12 {
		t.Fatalf("unexpected aggregated OpenAI JSON: %s", rec.Body.String())
	}
}

// TestTruncatedStreamFailsOverToNextCandidate verifies Magpie's truncation
// protection: a mid-stream EOF without completion marker triggers failover
// instead of returning a truncated 200 OK.
func TestTruncatedStreamFailsOverToNextCandidate(t *testing.T) {
	t.Parallel()
	broken := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data: {\"id\":\"bad\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"partial\"},\"finish_reason\":null}]}\n\n")
	}))
	t.Cleanup(broken.Close)

	healthy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data: {\"id\":\"good\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"complete\"},\"finish_reason\":\"stop\"}],\"usage\":{\"prompt_tokens\":8,\"completion_tokens\":1}}\n\n")
		_, _ = io.WriteString(w, "data: [DONE]\n\n")
	}))
	t.Cleanup(healthy.Close)

	cfg := &config.Config{
		Instances: []config.Instance{
			{
				Name:      "p0",
				APIKey:    upstreamTestKey(),
				Endpoints: []config.Endpoint{{Protocol: config.ProtocolOpenAI, BaseURL: broken.URL}},
				Models:    []string{"m"},
			},
			{
				Name:      "p1",
				APIKey:    upstreamTestKey(),
				Endpoints: []config.Endpoint{{Protocol: config.ProtocolOpenAI, BaseURL: healthy.URL}},
				Models:    []string{"m"},
			},
		},
		Models: []config.Model{{
			Name: "m",
			Instances: []config.ModelInstance{
				{Name: "p0", Upstream: "m", Priority: 0},
				{Name: "p1", Upstream: "m", Priority: 1},
			},
		}},
	}
	fwd, rt, _ := openTestRouterAndForwarder(t, cfg)
	targets, err := rt.Resolve(config.ProtocolAnthropic, "m")
	if err != nil {
		t.Fatal(err)
	}

	raw := []byte(`{"model":"m","max_tokens":32,"messages":[{"role":"user","content":"hi"}]}`)
	req := httptest.NewRequest(http.MethodPost, "/anthropic/v1/messages", bytes.NewReader(raw))
	rec := httptest.NewRecorder()
	fwd.Forward(rec, req, Request{
		Protocol:  config.ProtocolAnthropic,
		Endpoint:  EndpointDefault,
		Meta:      ingress.Meta{Model: "m", Stream: false, RawBody: raw},
		Targets:   targets,
		APIKeyID:  1,
		RequestID: "req-trunc-failover",
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("expected failover to 200, got %d: %s", rec.Code, rec.Body.String())
	}
	if gjson.GetBytes(rec.Body.Bytes(), "content.0.text").String() != "complete" {
		t.Fatalf("unexpected body: %s", rec.Body.String())
	}
}

// TestResponsesAutoFallbackAndCache verifies that an OpenAI upstream returning
// 404 on /responses seamlessly falls back to /chat/completions translation and
// caches the capability so the second call skips the 404 probe.
func TestResponsesAutoFallbackAndCache(t *testing.T) {
	t.Parallel()
	var responsesProbes atomic.Int32
	var chatCalls atomic.Int32
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/responses" {
			responsesProbes.Add(1)
			http.NotFound(w, r)
			return
		}
		if r.URL.Path == "/chat/completions" {
			chatCalls.Add(1)
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, "data: {\"id\":\"c1\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"content\":\"translated\"},\"finish_reason\":\"stop\"}],\"usage\":{\"prompt_tokens\":9,\"completion_tokens\":2}}\n\n")
			_, _ = io.WriteString(w, "data: [DONE]\n\n")
			return
		}
		w.WriteHeader(http.StatusBadRequest)
	}))
	t.Cleanup(up.Close)

	fwd, _, targets := newForwarder(t, up.URL, 5*time.Second)
	raw := []byte(`{"model":"m","input":"hi"}`)
	for i := 0; i < 2; i++ {
		req := httptest.NewRequest(http.MethodPost, "/openai/v1/responses", bytes.NewReader(raw))
		rec := httptest.NewRecorder()
		fwd.Forward(rec, req, Request{
			Protocol:  config.ProtocolOpenAI,
			Endpoint:  EndpointOpenAIResponses,
			Meta:      ingress.Meta{Model: "m", Stream: false, RawBody: raw},
			Targets:   targets,
			APIKeyID:  1,
			RequestID: "req-resp-fb",
		})
		if rec.Code != http.StatusOK {
			t.Fatalf("call %d status=%d body=%s", i, rec.Code, rec.Body.String())
		}
		if gjson.GetBytes(rec.Body.Bytes(), "object").String() != "response" ||
			gjson.GetBytes(rec.Body.Bytes(), "output.0.content.0.text").String() != "translated" {
			t.Fatalf("call %d body=%s", i, rec.Body.String())
		}
	}
	if responsesProbes.Load() != 1 || chatCalls.Load() != 2 {
		t.Fatalf("expected 1 probe + 2 chat calls, got probes=%d chat=%d", responsesProbes.Load(), chatCalls.Load())
	}
}

// TestCountTokensLocalFallback verifies /anthropic/v1/messages/count_tokens
// returns a local estimate when the upstream only speaks OpenAI.
func TestCountTokensLocalFallback(t *testing.T) {
	t.Parallel()
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Error("upstream must not be called for local count_tokens fallback")
	}))
	t.Cleanup(up.Close)

	cfg := &config.Config{
		Instances: []config.Instance{{
			Name:      "openai-only",
			APIKey:    upstreamTestKey(),
			Endpoints: []config.Endpoint{{Protocol: config.ProtocolOpenAI, BaseURL: up.URL}},
			Models:    []string{"m"},
		}},
		Models: []config.Model{{
			Name:      "m",
			Instances: []config.ModelInstance{{Name: "openai-only", Upstream: "m"}},
		}},
	}
	fwd, rt, _ := openTestRouterAndForwarder(t, cfg)
	targets, err := rt.Resolve(config.ProtocolAnthropic, "m")
	if err != nil {
		t.Fatal(err)
	}

	raw := []byte(`{"model":"m","messages":[{"role":"user","content":"count these words please"}]}`)
	req := httptest.NewRequest(http.MethodPost, "/anthropic/v1/messages/count_tokens", bytes.NewReader(raw))
	rec := httptest.NewRecorder()
	fwd.Forward(rec, req, Request{
		Protocol:  config.ProtocolAnthropic,
		Endpoint:  EndpointAnthropicCountTokens,
		Meta:      ingress.Meta{Model: "m", Stream: false, RawBody: raw},
		Targets:   targets,
		APIKeyID:  1,
		RequestID: "req-ct-local",
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
	if gjson.GetBytes(rec.Body.Bytes(), "input_tokens").Int() <= 0 {
		t.Fatalf("expected positive input_tokens: %s", rec.Body.String())
	}
}

// TestOpenAIAndResponsesToAnthropicUpstream exercises OpenAI Chat (stream &
// non-stream) and OpenAI Responses against an Anthropic-only upstream.
func TestOpenAIAndResponsesToAnthropicUpstream(t *testing.T) {
	t.Parallel()
	var gotPath, gotKey, gotVer string
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		gotKey = r.Header.Get("x-api-key")
		gotVer = r.Header.Get("anthropic-version")
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"msg_a\",\"model\":\"claude-up\",\"usage\":{\"input_tokens\":14,\"cache_read_input_tokens\":6}}}\n\n")
		_, _ = io.WriteString(w, "event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"text\",\"text\":\"\"}}\n\n")
		_, _ = io.WriteString(w, "event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"pong\"}}\n\n")
		_, _ = io.WriteString(w, "event: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":0}\n\n")
		_, _ = io.WriteString(w, "event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"},\"usage\":{\"output_tokens\":3}}\n\n")
		_, _ = io.WriteString(w, "event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n")
	}))
	t.Cleanup(up.Close)

	cfg := &config.Config{
		Instances: []config.Instance{{
			Name:      "ant",
			APIKey:    upstreamTestKey(),
			Endpoints: []config.Endpoint{{Protocol: config.ProtocolAnthropic, BaseURL: up.URL}},
			Models:    []string{"claude-up"},
		}},
		Models: []config.Model{{
			Name:      "claude-m",
			Instances: []config.ModelInstance{{Name: "ant", Upstream: "claude-up"}},
		}},
	}
	fwd, rt, _ := openTestRouterAndForwarder(t, cfg)
	targets, err := rt.Resolve(config.ProtocolOpenAI, "claude-m")
	if err != nil {
		t.Fatal(err)
	}

	// OpenAI Chat non-stream -> Anthropic SSE -> OpenAI JSON.
	rawChat := []byte(`{"model":"claude-m","messages":[{"role":"user","content":"ping"}]}`)
	reqChat := httptest.NewRequest(http.MethodPost, "/openai/v1/chat/completions", bytes.NewReader(rawChat))
	recChat := httptest.NewRecorder()
	fwd.Forward(recChat, reqChat, Request{
		Protocol:  config.ProtocolOpenAI,
		Endpoint:  EndpointDefault,
		Meta:      ingress.Meta{Model: "claude-m", Stream: false, RawBody: rawChat},
		Targets:   targets,
		APIKeyID:  1,
		RequestID: "req-oai-to-ant-1",
	})
	if recChat.Code != http.StatusOK {
		t.Fatalf("chat status=%d body=%s", recChat.Code, recChat.Body.String())
	}
	if gotPath != "/v1/messages" || gotKey != upstreamTestKey() || gotVer != config.DefaultAnthropicVersion {
		t.Fatalf("path=%q key=%q ver=%q", gotPath, gotKey, gotVer)
	}
	if gjson.GetBytes(recChat.Body.Bytes(), "choices.0.message.content").String() != "pong" ||
		gjson.GetBytes(recChat.Body.Bytes(), "usage.prompt_tokens").Int() != 20 ||
		gjson.GetBytes(recChat.Body.Bytes(), "usage.prompt_tokens_details.cached_tokens").Int() != 6 {
		t.Fatalf("unexpected chat JSON: %s", recChat.Body.String())
	}

	// OpenAI Responses stream -> Anthropic SSE -> Responses SSE.
	rawResp := []byte(`{"model":"claude-m","stream":true,"input":"ping"}`)
	reqResp := httptest.NewRequest(http.MethodPost, "/openai/v1/responses", bytes.NewReader(rawResp))
	recResp := httptest.NewRecorder()
	fwd.Forward(recResp, reqResp, Request{
		Protocol:  config.ProtocolOpenAI,
		Endpoint:  EndpointOpenAIResponses,
		Meta:      ingress.Meta{Model: "claude-m", Stream: true, RawBody: rawResp},
		Targets:   targets,
		APIKeyID:  1,
		RequestID: "req-resp-to-ant-2",
	})
	if recResp.Code != http.StatusOK {
		t.Fatalf("responses stream status=%d body=%s", recResp.Code, recResp.Body.String())
	}
	body := recResp.Body.String()
	if !strings.Contains(body, "event: response.created") ||
		!strings.Contains(body, "event: response.output_text.delta") ||
		!strings.Contains(body, `"delta":"pong"`) ||
		!strings.Contains(body, "event: response.completed") {
		t.Fatalf("unexpected responses SSE:\n%s", body)
	}
}

// TestTranslatedErrorUsesIngressSchema verifies upstream non-2xx errors on a
// translated path are wrapped in the client's protocol error schema.
func TestTranslatedErrorUsesIngressSchema(t *testing.T) {
	t.Parallel()
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		_, _ = io.WriteString(w, `{"code":11101,"msg":"upstream bad param"}`)
	}))
	t.Cleanup(up.Close)

	cfg := &config.Config{
		Instances: []config.Instance{{
			Name:      "openai-only",
			APIKey:    upstreamTestKey(),
			Endpoints: []config.Endpoint{{Protocol: config.ProtocolOpenAI, BaseURL: up.URL}},
			Models:    []string{"m"},
		}},
		Models: []config.Model{{
			Name:      "m",
			Instances: []config.ModelInstance{{Name: "openai-only", Upstream: "m"}},
		}},
	}
	fwd, rt, _ := openTestRouterAndForwarder(t, cfg)
	targets, err := rt.Resolve(config.ProtocolAnthropic, "m")
	if err != nil {
		t.Fatal(err)
	}
	raw := []byte(`{"model":"m","max_tokens":32,"messages":[{"role":"user","content":"hi"}]}`)
	req := httptest.NewRequest(http.MethodPost, "/anthropic/v1/messages", bytes.NewReader(raw))
	rec := httptest.NewRecorder()
	fwd.Forward(rec, req, Request{
		Protocol:  config.ProtocolAnthropic,
		Endpoint:  EndpointDefault,
		Meta:      ingress.Meta{Model: "m", Stream: false, RawBody: raw},
		Targets:   targets,
		APIKeyID:  1,
		RequestID: "req-err-wrap",
	})
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
	if gjson.GetBytes(rec.Body.Bytes(), "type").String() != "error" ||
		gjson.GetBytes(rec.Body.Bytes(), "error.message").String() != "upstream bad param" {
		t.Fatalf("expected anthropic error envelope, got: %s", rec.Body.String())
	}
}

// TestWorkBuddyPresetLocksHeadersAndStripsClientFingerprints verifies both the
// direct OpenAI streaming path and the translated Anthropic path enforce
// WorkBuddy's official User-Agent and product headers while stripping caller
// SDK/harness fingerprint headers such as User-Agent, X-Stainless-*, and
// Sec-Fetch-*.
func TestWorkBuddyPresetLocksHeadersAndStripsClientFingerprints(t *testing.T) {
	t.Parallel()
	var (
		mu       sync.Mutex
		captured []http.Header
	)
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		captured = append(captured, r.Header.Clone())
		mu.Unlock()
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data: {\"id\":\"wb-hdr\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"content\":\"OK\"},\"finish_reason\":null}]}\n\n")
		_, _ = io.WriteString(w, "data: {\"id\":\"wb-hdr\",\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}],\"usage\":{\"prompt_tokens\":5,\"completion_tokens\":1}}\n\n")
		_, _ = io.WriteString(w, "data: [DONE]\n\n")
	}))
	t.Cleanup(up.Close)

	cfg := &config.Config{
		Instances: []config.Instance{{
			Name:      "workbuddy",
			Preset:    "workbuddy",
			APIKey:    upstreamTestKey(),
			Endpoints: []config.Endpoint{{Protocol: config.ProtocolOpenAI, BaseURL: up.URL}},
			Models:    []string{"deepseek-v4.1-flash"},
		}},
		Models: []config.Model{{
			Name:      "auto-deepseek-v4.1-flash",
			Instances: []config.ModelInstance{{Name: "workbuddy", Upstream: "deepseek-v4.1-flash"}},
		}},
	}
	fwd, rt, _ := openTestRouterAndForwarder(t, cfg)

	attachClientHeaders := func(req *http.Request) {
		req.Header.Set("User-Agent", "deepseek-harness/0.3.0-rc.5 (+https://github.com/deepseek-ai/deepseek-harness)")
		req.Header.Set("X-Stainless-Lang", "js")
		req.Header.Set("X-Stainless-OS", "MacOS")
		req.Header.Set("Sec-Fetch-Mode", "cors")
		req.Header.Set("Sec-Ch-Ua", `"Chromium";v="120"`)
		req.Header.Set("Origin", "https://third-party.example")
		req.Header.Set("Referer", "https://third-party.example/")
		req.Header.Set("Accept-Language", "*")
		req.Header.Set("Anthropic-Dangerous-Direct-Browser-Access", "true")
		// Caller-supplied WorkBuddy identity headers still pass through for manual keys.
		req.Header.Set("X-User-Id", "manual-uid")
	}

	// 1. Direct OpenAI streaming path (attempt).
	oaTargets, err := rt.Resolve(config.ProtocolOpenAI, "auto-deepseek-v4.1-flash")
	if err != nil {
		t.Fatal(err)
	}
	oaRaw := []byte(`{"model":"auto-deepseek-v4.1-flash","stream":true,"messages":[{"role":"user","content":"hi"}]}`)
	oaReq := httptest.NewRequest(http.MethodPost, "/openai/v1/chat/completions", bytes.NewReader(oaRaw))
	attachClientHeaders(oaReq)
	oaRec := httptest.NewRecorder()
	fwd.Forward(oaRec, oaReq, Request{
		Protocol:  config.ProtocolOpenAI,
		Endpoint:  EndpointDefault,
		Meta:      ingress.Meta{Model: "auto-deepseek-v4.1-flash", Stream: true, RawBody: oaRaw},
		Targets:   oaTargets,
		APIKeyID:  1,
		RequestID: "req-wb-hdr-oa",
	})
	if oaRec.Code != http.StatusOK {
		t.Fatalf("openai stream status=%d body=%s", oaRec.Code, oaRec.Body.String())
	}

	// 2. Translated Anthropic streaming path (attemptTranslated).
	anTargets, err := rt.Resolve(config.ProtocolAnthropic, "auto-deepseek-v4.1-flash")
	if err != nil {
		t.Fatal(err)
	}
	anRaw := []byte(`{"model":"auto-deepseek-v4.1-flash","stream":true,"max_tokens":32,"messages":[{"role":"user","content":"hi"}]}`)
	anReq := httptest.NewRequest(http.MethodPost, "/anthropic/v1/messages", bytes.NewReader(anRaw))
	attachClientHeaders(anReq)
	anRec := httptest.NewRecorder()
	fwd.Forward(anRec, anReq, Request{
		Protocol:  config.ProtocolAnthropic,
		Endpoint:  EndpointDefault,
		Meta:      ingress.Meta{Model: "auto-deepseek-v4.1-flash", Stream: true, RawBody: anRaw},
		Targets:   anTargets,
		APIKeyID:  1,
		RequestID: "req-wb-hdr-an",
	})
	if anRec.Code != http.StatusOK {
		t.Fatalf("anthropic stream status=%d body=%s", anRec.Code, anRec.Body.String())
	}

	mu.Lock()
	defer mu.Unlock()
	if len(captured) != 2 {
		t.Fatalf("captured %d upstream requests, want 2", len(captured))
	}
	for i, h := range captured {
		for k, want := range map[string]string{
			"Accept":                      "application/json",
			"User-Agent":                  preset.WorkBuddyChatUserAgent,
			"X-IDE-Type":                  "WorkBuddy",
			"X-IDE-Name":                  "WorkBuddy",
			"X-IDE-Version":               preset.WorkBuddyClientVersion,
			"X-Client-Version":            preset.WorkBuddyClientVersion,
			"X-Client-Platform":           preset.WorkBuddyClientPlatform,
			"X-Client-Product":            preset.WorkBuddyClientProduct,
			"X-Product":                   "SaaS",
			"X-Private-Data":              "false",
			"X-Agent-Intent":              "craft",
			"X-Agent-Purpose":             "conversation",
			"X-Agent-Type":                "main",
			"X-Agent-Runtime":             "local-agent",
			"X-Agent-Core":                "agent-cli",
			"X-Feature-Module":            "local-task",
			"X-Stainless-Lang":            "js",
			"X-Stainless-Package-Version": preset.WorkBuddyOpenAISDKVersion,
			"X-Stainless-OS":              "Windows",
			"X-Stainless-Arch":            "x64",
			"X-Stainless-Runtime":         "node",
			"X-Stainless-Runtime-Version": preset.WorkBuddyNodeVersion,
			"X-Stainless-Retry-Count":     "0",
			"X-User-Id":                   "manual-uid",
			"Authorization":               "Bearer " + upstreamTestKey(),
		} {
			if got := h.Get(k); got != want {
				t.Errorf("call %d header %q = %q, want %q", i, k, got, want)
			}
		}
		if conv := h.Get("X-Conversation-ID"); len(conv) != 36 || strings.Count(conv, "-") != 4 || conv[14] != '7' {
			t.Errorf("call %d header X-Conversation-ID = %q, want UUIDv7", i, conv)
		}
		for _, hexHdr := range []string{
			"X-Conversation-Request-ID",
			"X-Conversation-Message-ID",
			"X-Request-ID",
			"X-Root-Request-ID",
		} {
			got := h.Get(hexHdr)
			if len(got) != 32 || strings.Contains(got, "-") {
				t.Errorf("call %d header %q = %q, want 32-hex", i, hexHdr, got)
			}
		}
		if h.Get("X-Conversation-Message-ID") != h.Get("X-Request-ID") {
			t.Errorf("call %d X-Conversation-Message-ID=%q != X-Request-ID=%q",
				i, h.Get("X-Conversation-Message-ID"), h.Get("X-Request-ID"))
		}
		if h.Get("X-Trace-ID") == "" || h.Get("X-B3-TraceId") != h.Get("X-Trace-ID") || h.Get("traceparent") == "" || !strings.Contains(h.Get("baggage"), "workbuddy.client_platform=pc") {
			t.Errorf("call %d incomplete trace/baggage headers: trace=%q b3=%q tp=%q baggage=%q",
				i, h.Get("X-Trace-ID"), h.Get("b3"), h.Get("traceparent"), h.Get("baggage"))
		}
		for _, stripped := range []string{
			"X-Requested-With",
			"X-Codebuddy-Request",
			"Sec-Fetch-Mode",
			"Sec-Ch-Ua",
			"Origin",
			"Referer",
			"Accept-Language",
			"Anthropic-Dangerous-Direct-Browser-Access",
		} {
			if got := h.Get(stripped); got != "" {
				t.Errorf("call %d leaked client header %q = %q", i, stripped, got)
			}
		}
	}
}

// TestCustomInstancePreservesClientUserAgent ensures non-workbuddy instances
// keep forwarding caller User-Agent and SDK headers untouched.
func TestCustomInstancePreservesClientUserAgent(t *testing.T) {
	t.Parallel()
	var got http.Header
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = r.Header.Clone()
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"id":"c-1","choices":[{"index":0,"message":{"role":"assistant","content":"OK"},"finish_reason":"stop"}]}`)
	}))
	t.Cleanup(up.Close)

	cfg := &config.Config{
		Instances: []config.Instance{{
			Name:      "custom",
			APIKey:    upstreamTestKey(),
			Endpoints: []config.Endpoint{{Protocol: config.ProtocolOpenAI, BaseURL: up.URL}},
			Models:    []string{"m"},
		}},
		Models: []config.Model{{
			Name:      "m",
			Instances: []config.ModelInstance{{Name: "custom", Upstream: "m"}},
		}},
	}
	fwd, rt, _ := openTestRouterAndForwarder(t, cfg)
	targets, err := rt.Resolve(config.ProtocolOpenAI, "m")
	if err != nil {
		t.Fatal(err)
	}
	raw := []byte(`{"model":"m","messages":[{"role":"user","content":"hi"}]}`)
	req := httptest.NewRequest(http.MethodPost, "/openai/v1/chat/completions", bytes.NewReader(raw))
	req.Header.Set("User-Agent", "custom-harness/1.0")
	req.Header.Set("X-Stainless-Lang", "js")
	rec := httptest.NewRecorder()
	fwd.Forward(rec, req, Request{
		Protocol:  config.ProtocolOpenAI,
		Endpoint:  EndpointDefault,
		Meta:      ingress.Meta{Model: "m", Stream: false, RawBody: raw},
		Targets:   targets,
		APIKeyID:  1,
		RequestID: "req-custom-ua",
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
	if got.Get("User-Agent") != "custom-harness/1.0" || got.Get("X-Stainless-Lang") != "js" {
		t.Fatalf("custom instance altered client headers: ua=%q stainless=%q",
			got.Get("User-Agent"), got.Get("X-Stainless-Lang"))
	}
}

// TestStripClientHeadersOmitsDefaultGoUserAgent ensures enabling
// StripClientHeaders without a preset User-Agent override omits the header on
// the wire instead of falling back to Go's default "Go-http-client/1.1".
func TestStripClientHeadersOmitsDefaultGoUserAgent(t *testing.T) {
	t.Parallel()
	got := make(chan http.Header, 1)
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got <- r.Header.Clone()
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"id":"strip-1","choices":[{"index":0,"message":{"role":"assistant","content":"OK"},"finish_reason":"stop"}]}`)
	}))
	t.Cleanup(up.Close)

	cfg := &config.Config{
		Instances: []config.Instance{{
			Name:      "strip-only",
			APIKey:    upstreamTestKey(),
			Endpoints: []config.Endpoint{{Protocol: config.ProtocolOpenAI, BaseURL: up.URL}},
			Models:    []string{"m"},
		}},
		Models: []config.Model{{
			Name:      "m",
			Instances: []config.ModelInstance{{Name: "strip-only", Upstream: "m"}},
		}},
	}
	fwd, rt, _ := openTestRouterAndForwarder(t, cfg)
	targets, err := rt.Resolve(config.ProtocolOpenAI, "m")
	if err != nil {
		t.Fatal(err)
	}
	targets[0].StripClientHeaders = true
	targets[0].Headers = nil

	raw := []byte(`{"model":"m","messages":[{"role":"user","content":"hi"}]}`)
	req := httptest.NewRequest(http.MethodPost, "/openai/v1/chat/completions", bytes.NewReader(raw))
	req.Header.Set("User-Agent", "custom-harness/1.0")
	req.Header.Set("X-Stainless-Lang", "js")
	rec := httptest.NewRecorder()
	fwd.Forward(rec, req, Request{
		Protocol:  config.ProtocolOpenAI,
		Endpoint:  EndpointDefault,
		Meta:      ingress.Meta{Model: "m", Stream: false, RawBody: raw},
		Targets:   targets,
		APIKeyID:  1,
		RequestID: "req-strip-no-ua",
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
	select {
	case headers := <-got:
		if vals := headers.Values("User-Agent"); len(vals) != 0 {
			t.Fatalf("expected User-Agent to be omitted on the wire, got %q", vals)
		}
		if headers.Get("X-Stainless-Lang") != "" {
			t.Fatalf("leaked X-Stainless-Lang = %q", headers.Get("X-Stainless-Lang"))
		}
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for upstream request")
	}
}

// TestStripClientHeadersPreservesPresetUserAgent ensures enabling
// StripClientHeaders alongside a preset User-Agent forwards the preset value
// while still stripping client fingerprint headers.
func TestStripClientHeadersPreservesPresetUserAgent(t *testing.T) {
	t.Parallel()
	got := make(chan http.Header, 1)
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got <- r.Header.Clone()
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"id":"strip-2","choices":[{"index":0,"message":{"role":"assistant","content":"OK"},"finish_reason":"stop"}]}`)
	}))
	t.Cleanup(up.Close)

	cfg := &config.Config{
		Instances: []config.Instance{{
			Name:      "strip-with-preset-ua",
			APIKey:    upstreamTestKey(),
			Endpoints: []config.Endpoint{{Protocol: config.ProtocolOpenAI, BaseURL: up.URL}},
			Models:    []string{"m"},
		}},
		Models: []config.Model{{
			Name:      "m",
			Instances: []config.ModelInstance{{Name: "strip-with-preset-ua", Upstream: "m"}},
		}},
	}
	fwd, rt, _ := openTestRouterAndForwarder(t, cfg)
	targets, err := rt.Resolve(config.ProtocolOpenAI, "m")
	if err != nil {
		t.Fatal(err)
	}
	targets[0].StripClientHeaders = true
	targets[0].Headers = map[string]string{"User-Agent": "PresetAgent/1.0"}

	raw := []byte(`{"model":"m","messages":[{"role":"user","content":"hi"}]}`)
	req := httptest.NewRequest(http.MethodPost, "/openai/v1/chat/completions", bytes.NewReader(raw))
	req.Header.Set("User-Agent", "custom-harness/1.0")
	req.Header.Set("X-Stainless-Lang", "js")
	rec := httptest.NewRecorder()
	fwd.Forward(rec, req, Request{
		Protocol:  config.ProtocolOpenAI,
		Endpoint:  EndpointDefault,
		Meta:      ingress.Meta{Model: "m", Stream: false, RawBody: raw},
		Targets:   targets,
		APIKeyID:  1,
		RequestID: "req-strip-preset-ua",
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
	select {
	case headers := <-got:
		if ua := headers.Get("User-Agent"); ua != "PresetAgent/1.0" {
			t.Fatalf("User-Agent = %q, want %q", ua, "PresetAgent/1.0")
		}
		if headers.Get("X-Stainless-Lang") != "" {
			t.Fatalf("leaked X-Stainless-Lang = %q", headers.Get("X-Stainless-Lang"))
		}
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for upstream request")
	}
}
