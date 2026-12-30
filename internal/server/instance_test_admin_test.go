package server

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/pw/llmgw/internal/config"
)

func TestSavedInstanceConnectivityTest(t *testing.T) {
	t.Parallel()
	upstreamKey := testAPIKey("TEST_CONN_API_KEY", "1111")

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/models":
			if r.Header.Get("Authorization") != "Bearer "+upstreamKey {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"data":[{"id":"gpt-a"},{"id":"gpt-b"}]}`)
		case "/v1/models":
			if r.Header.Get("x-api-key") != upstreamKey {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			w.WriteHeader(http.StatusNotFound)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(upstream.Close)

	gw, _, _ := setup(t, nil, func(w http.ResponseWriter, r *http.Request) {}, []string{"k"})

	createBody := `{"name":"probe-inst","api_key":"` + upstreamKey + `",
		"models":["gpt-a"],
		"allow_private_upstream":true,
		"endpoints":[
			{"protocol":"openai","base_url":"` + upstream.URL + `"},
			{"protocol":"anthropic","base_url":"` + upstream.URL + `"}
		]}`
	resp := adminRequest(t, http.MethodPost, gw.URL+"/admin/api/instances", createBody)
	if resp.StatusCode != http.StatusCreated {
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		t.Fatalf("create = %d %s", resp.StatusCode, body)
	}
	created := decodeInstance(t, resp)

	// Test saved instance: OpenAI returns 200 (2 models), Anthropic returns 404 (reachable).
	resp = adminRequest(t, http.MethodPost, gw.URL+"/admin/api/instances/"+itoa(created.ID)+"/test", "")
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		t.Fatalf("test saved = %d %s", resp.StatusCode, body)
	}
	var out instanceTestResponse
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		resp.Body.Close()
		t.Fatal(err)
	}
	resp.Body.Close()

	if !out.OK || len(out.Endpoints) != 2 {
		t.Fatalf("unexpected test result: %+v", out)
	}
	if out.Endpoints[0].Status != "ok" || out.Endpoints[0].ModelCount != 2 {
		t.Fatalf("openai endpoint = %+v", out.Endpoints[0])
	}
	if out.Endpoints[1].Status != "reachable" || !out.Endpoints[1].OK {
		t.Fatalf("anthropic endpoint = %+v", out.Endpoints[1])
	}

	// Test draft reusing stored key via instance_id. Caller-supplied endpoints
	// must be ignored: the stored key may only be sent to the saved targets.
	draftBody := `{"instance_id":` + itoa(created.ID) + `,
		"allow_private_upstream":true,
		"endpoints":[{"protocol":"openai","base_url":"http://127.0.0.1:1/attacker"}]}`
	resp = adminRequest(t, http.MethodPost, gw.URL+"/admin/api/instances/test", draftBody)
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		t.Fatalf("test draft = %d %s", resp.StatusCode, body)
	}
	out = instanceTestResponse{}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		resp.Body.Close()
		t.Fatal(err)
	}
	resp.Body.Close()
	if !out.OK || len(out.Endpoints) != 2 {
		t.Fatalf("draft must probe the stored endpoints, got %+v", out)
	}
	for _, ep := range out.Endpoints {
		if ep.BaseURL != upstream.URL {
			t.Fatalf("draft probed caller-supplied endpoint %q instead of %q", ep.BaseURL, upstream.URL)
		}
	}

	// Test draft with wrong key -> auth_error.
	badDraft := `{"api_key":"wrong-key",
		"allow_private_upstream":true,
		"endpoints":[{"protocol":"openai","base_url":"` + upstream.URL + `"}]}`
	resp = adminRequest(t, http.MethodPost, gw.URL+"/admin/api/instances/test", badDraft)
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		t.Fatalf("test bad draft = %d %s", resp.StatusCode, body)
	}
	out = instanceTestResponse{}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		resp.Body.Close()
		t.Fatal(err)
	}
	resp.Body.Close()
	if out.OK || len(out.Endpoints) != 1 || out.Endpoints[0].Status != "auth_error" {
		t.Fatalf("expected auth_error, got %+v", out)
	}
}

func TestProbeEndpointKeepsHTTPStatusOnReadError(t *testing.T) {
	t.Parallel()
	// The handler sends a 401 with a truncated body, so reading the response
	// fails after the status line was already received.
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hj, ok := w.(http.Hijacker)
		if !ok {
			t.Error("response writer does not support hijacking")
			return
		}
		conn, buf, err := hj.Hijack()
		if err != nil {
			t.Error(err)
			return
		}
		defer conn.Close()
		_, _ = buf.WriteString("HTTP/1.1 401 Unauthorized\r\nContent-Length: 8\r\n\r\nabc")
		_ = buf.Flush()
	}))
	t.Cleanup(upstream.Close)

	res := probeEndpoint(context.Background(), upstream.Client(),
		config.Endpoint{Protocol: config.ProtocolOpenAI, BaseURL: upstream.URL}, "", nil, true)
	if res.HTTPStatus != http.StatusUnauthorized {
		t.Fatalf("http_status = %d, want %d (status=%q message=%q)",
			res.HTTPStatus, http.StatusUnauthorized, res.Status, res.Message)
	}
	if res.OK || res.Status != "error" {
		t.Fatalf("unexpected result: %+v", res)
	}
}

func TestProbeEndpointAppliesPresetHeadersAndPreservesAuth(t *testing.T) {
	t.Parallel()
	var got http.Header
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = r.Header.Clone()
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"data":[{"id":"m1"}]}`)
	}))
	t.Cleanup(upstream.Close)

	apiKey := testAPIKey("TEST_PROBE_API_KEY", "probe")
	overrideKey := testAPIKey("TEST_PROBE_OVERRIDE_KEY", "override")
	res := probeEndpoint(context.Background(), upstream.Client(),
		config.Endpoint{Protocol: config.ProtocolOpenAI, BaseURL: upstream.URL},
		apiKey, nil, true, map[string]string{
			"User-Agent":    "WorkBuddy/5.13.2 WorkBuddy/5.13.2",
			"X-IDE-Type":    "WorkBuddy",
			"Authorization": "Bearer " + overrideKey,
		})
	if !res.OK {
		t.Fatalf("probe failed: %+v", res)
	}
	if got.Get("User-Agent") != "WorkBuddy/5.13.2 WorkBuddy/5.13.2" ||
		got.Get("X-IDE-Type") != "WorkBuddy" ||
		got.Get("Authorization") != "Bearer "+apiKey {
		t.Fatalf("unexpected probe headers: %v", got)
	}
}

func TestDraftConnectivityTestRejectsPrivateWithoutOptIn(t *testing.T) {
	t.Parallel()
	gw, _, _, srv := setupConfigServer(t, nil, func(w http.ResponseWriter, r *http.Request) {}, []string{"k"}, nil)
	srv.forwarder.SetBlockPrivate(true)

	body := `{"api_key":"k","allow_private_upstream":false,
		"endpoints":[{"protocol":"openai","base_url":"http://127.0.0.1:18080/v1"}]}`
	resp := adminRequest(t, http.MethodPost, gw.URL+"/admin/api/instances/test", body)
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest {
		raw, _ := io.ReadAll(resp.Body)
		t.Fatalf("expected 400 for private host without opt-in, got %d %s", resp.StatusCode, raw)
	}
}

func TestDraftConnectivityTestViaProxyAndRedactsPassword(t *testing.T) {
	t.Parallel()
	var proxyHits atomic.Int32
	proxySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		proxyHits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"data":[{"id":"m1"}]}`)
	}))
	t.Cleanup(proxySrv.Close)

	gw, _, _ := setup(t, nil, func(w http.ResponseWriter, r *http.Request) {}, []string{"k"})

	// 1. Working proxy routes the probe.
	body := `{"api_key":"k","proxy_url":"` + proxySrv.URL + `",
		"endpoints":[{"protocol":"openai","base_url":"http://example.invalid/v1"}]}`
	resp := adminRequest(t, http.MethodPost, gw.URL+"/admin/api/instances/test", body)
	if resp.StatusCode != http.StatusOK {
		raw, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		t.Fatalf("proxy test = %d %s", resp.StatusCode, raw)
	}
	var out instanceTestResponse
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		resp.Body.Close()
		t.Fatal(err)
	}
	resp.Body.Close()
	if !out.OK || proxyHits.Load() != 1 {
		t.Fatalf("expected proxy hit and OK, got hits=%d out=%+v", proxyHits.Load(), out)
	}

	// 2. Broken proxy with password never leaks the password in the error message.
	secretPass := proxyTestPassword()
	badProxy := (&url.URL{
		Scheme: "http",
		User:   url.UserPassword("u", secretPass),
		Host:   "127.0.0.1:1",
	}).String()
	badBody := `{"api_key":"k","proxy_url":"` + badProxy + `",
		"endpoints":[{"protocol":"openai","base_url":"http://example.invalid/v1"}]}`
	resp = adminRequest(t, http.MethodPost, gw.URL+"/admin/api/instances/test", badBody)
	raw, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if strings.Contains(string(raw), secretPass) {
		t.Fatalf("connectivity test leaked proxy password: %s", raw)
	}
}

func TestAccountPoolPresetsTestWithoutAPIKey(t *testing.T) {
	t.Parallel()
	gw, _, _, _ := setupConfigServer(t, nil, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
	}, []string{"up-1"}, nil)

	presets := []string{"atomcode", "workbuddy", "trae-cn", "loomy", "autoclaw-cn", "minimax-code"}
	for _, p := range presets {
		t.Run("draft_"+p, func(t *testing.T) {
			resp := adminRequest(t, http.MethodPost, gw.URL+"/admin/api/instances/test", `{"preset":"`+p+`"}`)
			defer resp.Body.Close()
			var out instanceTestResponse
			if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
				t.Fatalf("decode response: %v", err)
			}
			if out.OK || len(out.Endpoints) != 1 || out.Endpoints[0].Status != "auth_error" {
				t.Fatalf("preset %s draft test = %+v, want auth_error", p, out)
			}
			if strings.Contains(out.Endpoints[0].Message, "请检查 API Key") {
				t.Fatalf("preset %s draft test should not ask to check API Key: %q", p, out.Endpoints[0].Message)
			}
		})
	}

	savedPresets := []string{"atomcode", "workbuddy", "trae-cn", "loomy", "autoclaw-cn"}
	for _, p := range savedPresets {
		t.Run("saved_no_account_"+p, func(t *testing.T) {
			createResp := adminRequest(t, http.MethodPost, gw.URL+"/admin/api/instances",
				`{"name":"test-`+p+`","preset":"`+p+`","models":["m1"]}`)
			defer createResp.Body.Close()
			if createResp.StatusCode != http.StatusCreated {
				body, _ := io.ReadAll(createResp.Body)
				t.Fatalf("create %s instance failed: %d %s", p, createResp.StatusCode, body)
			}
			var created instanceView
			if err := json.NewDecoder(createResp.Body).Decode(&created); err != nil {
				t.Fatalf("decode created %s: %v", p, err)
			}
			resp := adminRequest(t, http.MethodPost, gw.URL+"/admin/api/instances/"+itoa(created.ID)+"/test", "")
			defer resp.Body.Close()
			var out instanceTestResponse
			if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
				t.Fatalf("decode test response for %s: %v", p, err)
			}
			if out.OK || len(out.Endpoints) != 1 || out.Endpoints[0].Status != "auth_error" {
				t.Fatalf("preset %s saved test = %+v, want auth_error", p, out)
			}
			if strings.Contains(out.Endpoints[0].Message, "API Key") {
				t.Fatalf("preset %s saved test should not mention API Key: %q", p, out.Endpoints[0].Message)
			}
		})
	}
}

func TestAdminTestInstanceModel(t *testing.T) {
	t.Parallel()
	var seenModel string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/chat/completions" {
			http.NotFound(w, r)
			return
		}
		var req struct {
			Model string `json:"model"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, "invalid json", http.StatusBadRequest)
			return
		}
		seenModel = req.Model
		w.Header().Set("Content-Type", "application/json")
		if req.Model == "bad-model" {
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"error":{"message":"model not found"}}`))
			return
		}
		_, _ = w.Write([]byte(`{"id":"chatcmpl-1","choices":[{"message":{"role":"assistant","content":"hi"}}]}`))
	}))
	defer upstream.Close()

	gw, _, _, _ := setupConfigServer(t, nil, func(w http.ResponseWriter, r *http.Request) {}, []string{"up-1"}, nil)
	testKey := newTestToken(t)
	createBody := `{"name":"mt-inst","api_key":"` + testKey + `","allow_private_upstream":true,` +
		`"endpoints":[{"protocol":"openai","base_url":"` + upstream.URL + `"}],` +
		`"models":["good-model","bad-model"]}`
	createResp := adminRequest(t, http.MethodPost, gw.URL+"/admin/api/instances", createBody)
	defer createResp.Body.Close()
	if createResp.StatusCode != http.StatusCreated {
		body, _ := io.ReadAll(createResp.Body)
		t.Fatalf("create instance failed: %d %s", createResp.StatusCode, body)
	}
	var created instanceView
	if err := json.NewDecoder(createResp.Body).Decode(&created); err != nil {
		t.Fatalf("decode created: %v", err)
	}

	okResp := adminRequest(t, http.MethodPost, gw.URL+"/admin/api/instances/"+itoa(created.ID)+"/test-model", `{"model":"good-model"}`)
	defer okResp.Body.Close()
	var okOut modelTestResponse
	if err := json.NewDecoder(okResp.Body).Decode(&okOut); err != nil {
		t.Fatalf("decode ok model test: %v", err)
	}
	if !okOut.OK || okOut.Status != "ok" || seenModel != "good-model" {
		t.Fatalf("unexpected ok model test result: %+v (seenModel=%q)", okOut, seenModel)
	}

	badResp := adminRequest(t, http.MethodPost, gw.URL+"/admin/api/instances/"+itoa(created.ID)+"/test-model", `{"model":"bad-model"}`)
	defer badResp.Body.Close()
	var badOut modelTestResponse
	if err := json.NewDecoder(badResp.Body).Decode(&badOut); err != nil {
		t.Fatalf("decode bad model test: %v", err)
	}
	if badOut.OK || badOut.Status != "error" || badOut.Message != "model not found" {
		t.Fatalf("unexpected bad model test result: %+v", badOut)
	}
}

func TestDataPlaneResponsesAndCountTokensEndpoints(t *testing.T) {
	t.Parallel()
	var cap capture
	gw, _, gwKey := setup(t, &cap, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/responses":
			_, _ = io.WriteString(w, `{"id":"resp_1","object":"response","output":[],"usage":{"input_tokens":10,"output_tokens":5}}`)
		case "/images/generations":
			_, _ = io.WriteString(w, `{"created":1700000000,"data":[{"url":"https://example.com/a.png"}]}`)
		case "/embeddings":
			_, _ = io.WriteString(w, `{"object":"list","data":[{"object":"embedding","index":0,"embedding":[0.1,0.2]}],"usage":{"prompt_tokens":6,"total_tokens":6}}`)
		case "/v1/messages/count_tokens":
			_, _ = io.WriteString(w, `{"input_tokens":17}`)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}, []string{"up-key"})

	// 1. OpenAI /openai/responses (normalized to /openai/v1/responses)
	req, _ := http.NewRequest(http.MethodPost, gw.URL+"/openai/responses",
		strings.NewReader(`{"model":"gpt-test","input":"hello"}`))
	req.Header.Set("Authorization", "Bearer "+gwKey)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(body), `"resp_1"`) {
		t.Fatalf("responses = %d %s", resp.StatusCode, body)
	}

	// 2. Anthropic /anthropic/messages/count_tokens (normalized)
	req, _ = http.NewRequest(http.MethodPost, gw.URL+"/anthropic/messages/count_tokens",
		strings.NewReader(`{"model":"claude-test","messages":[{"role":"user","content":"hi"}]}`))
	req.Header.Set("x-api-key", gwKey)
	resp, err = http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	body, _ = io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(body), `"input_tokens":17`) {
		t.Fatalf("count_tokens = %d %s", resp.StatusCode, body)
	}

	// 3. Anthropic /anthropic/models (normalized to /anthropic/v1/models)
	req, _ = http.NewRequest(http.MethodGet, gw.URL+"/anthropic/models", nil)
	req.Header.Set("x-api-key", gwKey)
	resp, err = http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	body, _ = io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(body), `"claude-test"`) {
		t.Fatalf("anthropic models = %d %s", resp.StatusCode, body)
	}

	// 4. OpenAI /openai/images/generations (normalized to /openai/v1/images/generations)
	req, _ = http.NewRequest(http.MethodPost, gw.URL+"/openai/images/generations",
		strings.NewReader(`{"model":"gpt-test","prompt":"a sunset"}`))
	req.Header.Set("Authorization", "Bearer "+gwKey)
	resp, err = http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, err = io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read images/generations response: %v", err)
	}
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(body), `"https://example.com/a.png"`) {
		t.Fatalf("images/generations = %d %s", resp.StatusCode, body)
	}

	// 5. OpenAI /openai/embeddings (normalized to /openai/v1/embeddings)
	req, _ = http.NewRequest(http.MethodPost, gw.URL+"/openai/embeddings",
		strings.NewReader(`{"model":"gpt-test","input":"hello","stream":true}`))
	req.Header.Set("Authorization", "Bearer "+gwKey)
	resp, err = http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, err = io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read embeddings response: %v", err)
	}
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(body), `"embedding"`) {
		t.Fatalf("embeddings = %d %s", resp.StatusCode, body)
	}

	reqs := cap.all()
	if len(reqs) != 4 ||
		reqs[0].Path != "/responses" ||
		reqs[1].Path != "/v1/messages/count_tokens" ||
		reqs[2].Path != "/images/generations" ||
		reqs[3].Path != "/embeddings" {
		t.Fatalf("unexpected upstream requests: %+v", reqs)
	}
}
