package trae

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"
)

func TestGenerateDeviceAndProof(t *testing.T) {
	dev, err := GenerateDevice()
	if err != nil {
		t.Fatalf("GenerateDevice: %v", err)
	}
	if len(dev.DeviceID) != 15 {
		t.Fatalf("device id len = %d, want 15", len(dev.DeviceID))
	}
	if dev.DeviceID[0] == '0' {
		t.Fatalf("device id must not start with 0: %q", dev.DeviceID)
	}
	if len(dev.MachineID) != 64 {
		t.Fatalf("machine id len = %d, want 64", len(dev.MachineID))
	}
	if _, err := hex.DecodeString(dev.MachineID); err != nil {
		t.Fatalf("machine id not hex: %v", err)
	}

	proof, err := SignDeviceProof(DeviceExchangePath, SOLOClientID, "rt-123", dev.PrivateKey, 1700000000, "nonce123")
	if err != nil {
		t.Fatalf("SignDeviceProof: %v", err)
	}
	pubBlock, _ := pem.Decode([]byte(dev.PublicKey))
	if pubBlock == nil {
		t.Fatal("invalid public key PEM")
	}
	pubParsed, err := x509.ParsePKIXPublicKey(pubBlock.Bytes)
	if err != nil {
		t.Fatalf("ParsePKIXPublicKey: %v", err)
	}
	ecPub := pubParsed.(*ecdsa.PublicKey)
	sig, err := base64.StdEncoding.DecodeString(proof.Signature)
	if err != nil {
		t.Fatalf("decode sig: %v", err)
	}
	msg := strings.Join([]string{"POST", DeviceExchangePath, SOLOClientID, "rt-123", "1700000000", "nonce123"}, "\n")
	sum := sha256.Sum256([]byte(msg))
	if !ecdsa.VerifyASN1(ecPub, sum[:], sig) {
		t.Fatal("device proof signature did not verify")
	}
}

func TestAuthorizeURLAndCallback(t *testing.T) {
	dev, err := GenerateDevice()
	if err != nil {
		t.Fatalf("GenerateDevice: %v", err)
	}
	u := BuildAuthorizeURL(DefaultSite(), dev, "http://127.0.0.1:43210/authorize", "trace-1")
	parsed, err := url.Parse(u)
	if err != nil {
		t.Fatalf("parse url: %v", err)
	}
	if parsed.Host != "www.trae.cn" || parsed.Path != "/authorization" {
		t.Fatalf("unexpected url: %s", u)
	}
	if got := parsed.Query().Get("device_id"); got != dev.DeviceID {
		t.Fatalf("device_id = %q, want %q", got, dev.DeviceID)
	}
	if got := parsed.Query().Get("hide_saas_login"); got != "true" {
		t.Fatalf("hide_saas_login = %q, want true", got)
	}

	q := url.Values{}
	q.Set("userJwt", `{"Token":"tok-abc","RefreshToken":"rt-xyz","TokenExpireAt":1800000000,"RefreshExpireAt":1800100000}`)
	q.Set("userInfo", `{"UserID":"u-42","ScreenName":"Tester","Email":"test@example.com"}`)
	auth, err := ParseCallbackParams(q, dev)
	if err != nil {
		t.Fatalf("ParseCallbackParams: %v", err)
	}
	if auth.AccessToken != "tok-abc" || auth.RefreshToken != "rt-xyz" || auth.UID != "u-42" || auth.Name != "Tester" {
		t.Fatalf("unexpected auth state: %+v", auth.PublicView())
	}

	rawCallback := "http://127.0.0.1:43210/authorize?" + q.Encode()
	fromURL, err := ParseCallbackURL(`"`+rawCallback+`"`, dev)
	if err != nil {
		t.Fatalf("ParseCallbackURL(full): %v", err)
	}
	if fromURL.AccessToken != "tok-abc" || fromURL.UID != "u-42" {
		t.Fatalf("unexpected auth state from full URL: %+v", fromURL.PublicView())
	}
	fromQuery, err := ParseCallbackURL("?"+q.Encode(), dev)
	if err != nil {
		t.Fatalf("ParseCallbackURL(query): %v", err)
	}
	if fromQuery.RefreshToken != "rt-xyz" {
		t.Fatalf("unexpected refresh token from query: %+v", fromQuery.PublicView())
	}
}

func TestSealAndOpenV5(t *testing.T) {
	plain := []byte(`{"hello":"trae-v5","n":42}`)
	sealed, err := SealV5(plain, []byte{1, 2, 3, 4, 5, 6, 7, 8}, []byte{9, 8, 7, 6, 5, 4, 3, 2, 1, 0, 11, 12}, 1735000000)
	if err != nil {
		t.Fatalf("SealV5: %v", err)
	}
	got, err := OpenV5(sealed)
	if err != nil {
		t.Fatalf("OpenV5: %v", err)
	}
	if !bytes.Equal(got, plain) {
		t.Fatalf("round-trip mismatch: got %q, want %q", got, plain)
	}
}

func TestParseCreditsResponse(t *testing.T) {
	now := time.Unix(1700000000, 0).UTC()
	raw := []byte(`{
		"code": 0,
		"user_entitlement_pack_list": [
			{
				"entitlement_base_info": {
					"product_type": 0,
					"charge_amount": 0,
					"end_time": 1700086400,
					"quota": { "credits_limit": 100 }
				},
				"usage": { "credits_amount": 25 }
			},
			{
				"entitlement_base_info": {
					"product_type": 1,
					"charge_amount": 99,
					"end_time": 1702592000,
					"quota": { "credits_limit": 500 }
				},
				"usage": { "credits_amount": 75 }
			}
		]
	}`)
	info, err := ParseCreditsResponse(raw, now)
	if err != nil {
		t.Fatalf("ParseCreditsResponse: %v", err)
	}
	if info.Limit != 600 || info.Used != 100 || info.Remaining != 500 {
		t.Fatalf("unexpected credits: %+v", info)
	}
	if !info.Free {
		t.Fatal("expected Free=true for zero-charge non-paid pack")
	}
	if info.Outlasts != 425 {
		t.Fatalf("outlasts = %v, want 425", info.Outlasts)
	}
}

func TestCheckinReadBack(t *testing.T) {
	statusCalls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case CheckinStatusPath:
			statusCalls++
			checked := statusCalls >= 2
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0,
				"data": map[string]any{
					"enable":     true,
					"checked_in": checked,
					"credits":    100,
				},
			})
		case CheckinClaimPath:
			_ = json.NewEncoder(w).Encode(map[string]any{"code": 0, "message": "success"})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	c := &Client{HTTP: srv.Client(), Site: Site{AuthHost: srv.URL}}
	res, err := c.Checkin(context.Background(), AuthState{AccessToken: "t", DeviceID: "123456789012345"})
	if err != nil {
		t.Fatalf("Checkin: %v", err)
	}
	if res.Outcome != "claimed" || res.Credit != 100 {
		t.Fatalf("unexpected checkin result: %+v", res)
	}
	if statusCalls != 2 {
		t.Fatalf("statusCalls = %d, want 2", statusCalls)
	}
}

func TestCheckin9074Ineligible(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case CheckinStatusPath:
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0,
				"data": map[string]any{"enable": true, "checked_in": false},
			})
		case CheckinClaimPath:
			_ = json.NewEncoder(w).Encode(map[string]any{"code": 9074, "message": "busy"})
		}
	}))
	defer srv.Close()

	c := &Client{HTTP: srv.Client(), Site: Site{AuthHost: srv.URL}}
	res, err := c.Checkin(context.Background(), AuthState{AccessToken: "t", DeviceID: "123456789012345"})
	if err != nil {
		t.Fatalf("unexpected error for 9074: %v", err)
	}
	if res.Outcome != "ineligible" {
		t.Fatalf("outcome = %q, want ineligible", res.Outcome)
	}
}

func TestChatRoundTripV5AndV3Fallback(t *testing.T) {
	v5Mode := "ok"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case V5GeneratePath:
			if v5Mode == "404" {
				http.NotFound(w, r)
				return
			}
			body, _ := io.ReadAll(r.Body)
			if _, err := OpenV5(SealedPayload{
				Body: string(body),
				Pin:  r.Header.Get("x-request-pin"),
				At:   r.Header.Get("x-requested-at"),
			}); err != nil {
				http.Error(w, "bad encryption: "+err.Error(), http.StatusBadRequest)
				return
			}
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, "event: output_text_delta\ndata: {\"delta\":\"hello \"}\n\n")
			_, _ = io.WriteString(w, "event: output_text_delta\ndata: {\"delta\":\"world\"}\n\n")
			_, _ = io.WriteString(w, "event: token_usage\ndata: {\"prompt_tokens\":10,\"completion_tokens\":2}\n\n")
			_, _ = io.WriteString(w, "event: request_completion\ndata: {\"finish_reason\":\"stop\"}\n\n")
		case V3ChatPath:
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, "event: output\ndata: {\"response\":\"from-v3\"}\n\n")
			_, _ = io.WriteString(w, "event: done\ndata: {\"finish_reason\":\"stop\"}\n\n")
		}
	}))
	defer srv.Close()

	c := &Client{HTTP: srv.Client(), Site: Site{BillingHost: srv.URL, APIHost: srv.URL}}
	auth := AuthState{AccessToken: "tok", DeviceID: "123456789012345", MachineID: strings.Repeat("a", 64), UID: "u-1"}

	// Non-streaming v5
	resp, err := c.ChatRoundTrip(context.Background(), auth, []byte(`{"model":"GLM-5.2","stream":false,"messages":[{"role":"user","content":"hi"}]}`))
	if err != nil {
		t.Fatalf("v5 chat: %v", err)
	}
	raw, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if !strings.Contains(string(raw), "hello world") {
		t.Fatalf("unexpected v5 response: %s", raw)
	}

	// Streaming v5
	resp, err = c.ChatRoundTrip(context.Background(), auth, []byte(`{"model":"GLM-5.2","stream":true,"messages":[{"role":"user","content":"hi"}]}`))
	if err != nil {
		t.Fatalf("v5 stream: %v", err)
	}
	raw, _ = io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if !strings.Contains(string(raw), "data: [DONE]") || !strings.Contains(string(raw), "hello ") {
		t.Fatalf("unexpected v5 stream: %s", raw)
	}

	// Fallback to v3 on 404
	v5Mode = "404"
	resp, err = c.ChatRoundTrip(context.Background(), auth, []byte(`{"model":"GLM-5.2","stream":false,"messages":[{"role":"user","content":"hi"}]}`))
	if err != nil {
		t.Fatalf("v3 fallback: %v", err)
	}
	raw, _ = io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if !strings.Contains(string(raw), "from-v3") {
		t.Fatalf("unexpected v3 fallback response: %s", raw)
	}
}

func TestRenewDeviceBound(t *testing.T) {
	dev, err := GenerateDevice()
	if err != nil {
		t.Fatalf("GenerateDevice: %v", err)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != DeviceExchangePath {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"Result": map[string]any{
				"Token":         "new-jwt",
				"TokenExpireAt": time.Now().Add(24 * time.Hour).Unix(),
			},
		})
	}))
	defer srv.Close()

	c := &Client{HTTP: srv.Client(), Site: Site{AuthHost: srv.URL}}
	next, err := c.Renew(context.Background(), AuthState{
		AccessToken:      "old-jwt",
		RefreshToken:     "rt-keep",
		DeviceID:         dev.DeviceID,
		MachineID:        dev.MachineID,
		DevicePublicKey:  dev.PublicKey,
		DevicePrivateKey: dev.PrivateKey,
	})
	if err != nil {
		t.Fatalf("Renew: %v", err)
	}
	if next.AccessToken != "new-jwt" || next.RefreshToken != "rt-keep" {
		t.Fatalf("unexpected renewed state: %+v", next.PublicView())
	}
}

func TestFetchModels(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != BatchDetailParamPath {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"function_configs": []any{
				map[string]any{
					"function": "chat_v3",
					"config_info_list": []any{
						map[string]any{
							"config_name":   "GLM-5.2",
							"display_name":  "GLM-5.2",
							"config_source": 1,
							"status":        true,
							"usage":         "chat_completion",
							"multimodal":    false,
							"model_detail_list": []any{
								map[string]any{"model_name": "glm-5.2__dev", "max_tokens": 16384},
							},
							"context_window_tokens": map[string]any{"dev": 128000},
						},
						map[string]any{
							"config_name":   "ent-only",
							"config_source": 2,
							"status":        true,
						},
					},
				},
			},
		})
	}))
	defer srv.Close()

	c := &Client{HTTP: srv.Client(), Site: Site{APIHost: srv.URL}}
	models, err := c.FetchModels(context.Background(), AuthState{AccessToken: "tok", DeviceID: "123456789012345"})
	if err != nil {
		t.Fatalf("FetchModels: %v", err)
	}
	if len(models) != 1 || models[0].ID != "GLM-5.2" || models[0].ContextWindow != 128000 {
		t.Fatalf("unexpected models: %+v", models)
	}
}

func TestAccountPoolDecodeUpsertRemoveAndRotate(t *testing.T) {
	// Legacy single AuthState decodes into a 1-account pool.
	legacy, err := DecodePool([]byte(`{"access_token":"tok-1","uid":"u-1","device_id":"111111111111111"}`))
	if err != nil {
		t.Fatalf("DecodePool legacy: %v", err)
	}
	if len(legacy.Accounts) != 1 || legacy.Accounts[0].UID != "u-1" {
		t.Fatalf("unexpected legacy pool: %+v", legacy)
	}

	// Upsert adds a second account, and updates existing by UID while keeping check-in date.
	legacy.Accounts[0].LastCheckinDate = "2026-12-30"
	legacy.Upsert(AuthState{AccessToken: "tok-1-new", UID: "u-1", DeviceID: "111111111111111"})
	legacy.Upsert(AuthState{AccessToken: "tok-2", UID: "u-2", DeviceID: "222222222222222"})
	legacy.Upsert(AuthState{AccessToken: "tok-3", UID: "u-3", Status: "expired", DeviceID: "333333333333333"})
	if len(legacy.Accounts) != 3 {
		t.Fatalf("len = %d, want 3", len(legacy.Accounts))
	}
	if legacy.Accounts[0].LastCheckinDate != "2026-12-30" || legacy.Accounts[0].AccessToken != "tok-1-new" {
		t.Fatalf("expected check-in metadata preserved on upsert: %+v", legacy.Accounts[0].PublicView())
	}

	// ActiveIndices skips expired account and rotates round-robin.
	r0 := legacy.ActiveIndices(0)
	r1 := legacy.ActiveIndices(1)
	if len(r0) != 2 || r0[0] != 0 || r0[1] != 1 {
		t.Fatalf("r0 = %v, want [0 1]", r0)
	}
	if len(r1) != 2 || r1[0] != 1 || r1[1] != 0 {
		t.Fatalf("r1 = %v, want [1 0]", r1)
	}

	if !legacy.Remove("u-2") || len(legacy.Accounts) != 2 {
		t.Fatalf("Remove u-2 failed: %+v", legacy.PublicViews())
	}
}

func TestParseCallbackParamsIncludesJSONError(t *testing.T) {
	dev, err := GenerateDevice()
	if err != nil {
		t.Fatalf("GenerateDevice: %v", err)
	}
	q := url.Values{}
	q.Set("userJwt", `{not-json`)
	if _, err := ParseCallbackParams(q, dev); err == nil || !strings.Contains(err.Error(), "parse userJwt") {
		t.Fatalf("expected parse userJwt error, got: %v", err)
	}
}

func TestV5StreamErrorEventPropagated(t *testing.T) {
	stream := strings.Join([]string{
		"event: output_text_delta",
		`data: {"delta":"partial"}`,
		"",
		"event: error",
		`data: {"message":"upstream boom"}`,
		"",
		"",
	}, "\n")

	// Non-streaming returns 502 error response instead of 200 partial completion.
	resp, err := collectV5ToOpenAI(strings.NewReader(stream), "GLM-5.2")
	if err != nil {
		t.Fatalf("collectV5ToOpenAI: %v", err)
	}
	raw, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusBadGateway || !strings.Contains(string(raw), "upstream boom") {
		t.Fatalf("expected 502 upstream boom, got %d: %s", resp.StatusCode, raw)
	}

	// Streaming writes OpenAI error event and does not emit [DONE].
	upResp := &http.Response{
		StatusCode: http.StatusOK,
		Body:       io.NopCloser(strings.NewReader(stream)),
	}
	c := NewClient()
	sResp := streamV5ToOpenAI(context.Background(), c, AuthState{}, upResp, "GLM-5.2")
	sRaw, _ := io.ReadAll(sResp.Body)
	_ = sResp.Body.Close()
	sText := string(sRaw)
	if !strings.Contains(sText, `"error"`) || !strings.Contains(sText, "upstream boom") {
		t.Fatalf("expected error chunk in stream, got: %s", sText)
	}
	if strings.Contains(sText, "data: [DONE]") {
		t.Fatalf("did not expect [DONE] after error event, got: %s", sText)
	}
}

func TestFetchModelsReturnsStructuredHTTPError(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name   string
		status int
	}{
		{"unauthorized", http.StatusUnauthorized},
		{"forbidden", http.StatusForbidden},
		{"server-error", http.StatusInternalServerError},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(tc.status)
				_, _ = w.Write([]byte(`{"message":"trae upstream error (HTTP ` + http.StatusText(tc.status) + `)"}`))
			}))
			defer srv.Close()

			c := &Client{HTTP: srv.Client(), Site: Site{APIHost: srv.URL}}
			_, err := c.FetchModels(context.Background(), AuthState{AccessToken: "tok", DeviceID: "123456789012345"})
			if err == nil {
				t.Fatalf("expected error for HTTP %d", tc.status)
			}
			var httpErr *HTTPError
			if !errors.As(err, &httpErr) {
				t.Fatalf("expected *HTTPError, got %T: %v", err, err)
			}
			if httpErr.Status != tc.status {
				t.Fatalf("HTTPError.Status = %d, want %d", httpErr.Status, tc.status)
			}
		})
	}
}

func TestV5StreamErrorExtractsFallbackFieldsAndRawSummary(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		data string
		want string
	}{
		{
			name: "nested error object with code and message",
			data: `{"error":{"code":10042,"message":"model quota exceeded"}}`,
			want: "10042: model quota exceeded",
		},
		{
			name: "alt fields msg and code",
			data: `{"code":"MODEL_DISABLED","msg":"glm-5.4 is disabled"}`,
			want: "MODEL_DISABLED: glm-5.4 is disabled",
		},
		{
			name: "unknown fields preserve raw summary",
			data: `{"foo":"bar","status":99}`,
			want: `trae v5 stream error: {"foo":"bar","status":99}`,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			stream := "event: error\ndata: " + tc.data + "\n\n"
			resp, err := collectV5ToOpenAI(strings.NewReader(stream), "glm-5.4")
			if err != nil {
				t.Fatalf("collectV5ToOpenAI: %v", err)
			}
			defer resp.Body.Close()
			raw, err := io.ReadAll(resp.Body)
			if err != nil {
				t.Fatalf("read response body: %v", err)
			}
			if resp.StatusCode != http.StatusBadGateway {
				t.Fatalf("status = %d, want 502: %s", resp.StatusCode, raw)
			}
			var body struct {
				Error struct {
					Message string `json:"message"`
				} `json:"error"`
			}
			if err := json.Unmarshal(raw, &body); err != nil {
				t.Fatalf("unmarshal error response %s: %v", raw, err)
			}
			if body.Error.Message != tc.want {
				t.Fatalf("error.message = %q, want %q", body.Error.Message, tc.want)
			}
		})
	}
}
