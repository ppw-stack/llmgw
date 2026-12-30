package autoclaw

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func makeTestJWT(claims map[string]any) string {
	header := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"HS256","typ":"JWT"}`))
	b, _ := json.Marshal(claims)
	payload := base64.RawURLEncoding.EncodeToString(b)
	return header + "." + payload + ".sig"
}

func TestNormalizeAndMaskPhone(t *testing.T) {
	t.Parallel()
	cases := []struct {
		in   string
		want string
		ok   bool
	}{
		{"13800138000", "13800138000", true},
		{"+86 138-0013-8000", "13800138000", true},
		{"8613912345678", "13912345678", true},
		{"12345", "", false},
		{"23800138000", "", false},
	}
	for _, tc := range cases {
		got, ok := NormalizePhone(tc.in)
		if ok != tc.ok || got != tc.want {
			t.Errorf("NormalizePhone(%q) = (%q, %v), want (%q, %v)", tc.in, got, ok, tc.want, tc.ok)
		}
	}
	if got := MaskPhone("13800138000"); got != "138****8000" {
		t.Fatalf("MaskPhone = %q, want 138****8000", got)
	}
}

func TestBareTokenAndHeaders(t *testing.T) {
	t.Parallel()
	if got := BareToken("  Bearer  abc.def.ghi  "); got != "abc.def.ghi" {
		t.Fatalf("BareToken = %q", got)
	}
	if got := BareToken("Bearer "); got != "" {
		t.Fatalf("BareToken('Bearer ') = %q, want empty", got)
	}

	now := time.Unix(1700000000, 0)
	h := ManagedChatHeaders("Bearer tok123", "zai_auto", now)
	if h.Get("Authorization") != "" {
		t.Fatalf("expected Authorization header stripped, got %q", h.Get("Authorization"))
	}
	if got := h.Get("X-Authorization"); got != "Bearer tok123" {
		t.Fatalf("X-Authorization = %q, want 'Bearer tok123'", got)
	}
	if got := h.Get("X-Request-Model"); got != "zai_auto" {
		t.Fatalf("X-Request-Model = %q, want zai_auto", got)
	}
	if got := h.Get("X-Channel"); got != CNChannel {
		t.Fatalf("X-Channel = %q, want %q", got, CNChannel)
	}
	if got := h.Get("X-Auth-Sign"); got == "" {
		t.Fatal("expected X-Auth-Sign to be set")
	}
}

func TestAdaptChatBody(t *testing.T) {
	t.Parallel()
	raw := []byte(`{
		"model": "zai_auto",
		"max_tokens": 1024,
		"max_completion_tokens": 512,
		"tools": [],
		"tool_choice": "auto",
		"messages": [
			{"role": "system", "content": "You are Claude Code and you run inside DeepSeek Harness."},
			{"role": "user", "content": null, "reasoning_content": "secret"},
			{"role": "assistant", "content": "", "tool_calls": [{"id": "c1", "type": "function", "function": {"name": "ls", "arguments": {"path": "."}}}]}
		]
	}`)
	out, model := AdaptChatBody(raw)
	if model != "zai_auto" {
		t.Fatalf("model = %q, want zai_auto", model)
	}
	var parsed map[string]any
	if err := json.Unmarshal(out, &parsed); err != nil {
		t.Fatalf("unmarshal adapted body: %v", err)
	}
	if _, exists := parsed["max_tokens"]; exists {
		t.Fatal("max_tokens should be stripped")
	}
	if _, exists := parsed["max_completion_tokens"]; exists {
		t.Fatal("max_completion_tokens should be stripped")
	}
	if _, exists := parsed["tools"]; exists {
		t.Fatal("empty tools should be stripped")
	}
	if _, exists := parsed["tool_choice"]; exists {
		t.Fatal("tool_choice with empty tools should be stripped")
	}
	msgs, ok := parsed["messages"].([]any)
	if !ok || len(msgs) != 3 {
		t.Fatalf("unexpected messages: %#v", parsed["messages"])
	}
	sys := msgs[0].(map[string]any)["content"].(string)
	if !strings.HasPrefix(sys, OfficialSystemPrompt) {
		t.Fatalf("system prompt missing official prefix: %q", sys)
	}
	if strings.Contains(sys, "You are Claude Code") || strings.Contains(sys, "DeepSeek Harness") {
		t.Fatalf("system prompt not unflagged: %q", sys)
	}
	user := msgs[1].(map[string]any)
	if user["content"] != "" {
		t.Fatalf("null user content should become empty string, got %#v", user["content"])
	}
	if _, exists := user["reasoning_content"]; exists {
		t.Fatal("reasoning_content should be removed")
	}
	asst := msgs[2].(map[string]any)
	tc := asst["tool_calls"].([]any)[0].(map[string]any)
	args := tc["function"].(map[string]any)["arguments"]
	if argsStr, ok := args.(string); !ok || argsStr != `{"path":"."}` {
		t.Fatalf("tool_calls arguments should be stringified JSON, got %#v", args)
	}
}

func TestInspectErrorResponse(t *testing.T) {
	t.Parallel()
	quotaAct := InspectErrorResponse(http.StatusForbidden, []byte(`{"code":810000,"message":"GLM-5.3 免费额度已用完"}`))
	if !quotaAct.Rewrite || quotaAct.Status != http.StatusTooManyRequests {
		t.Fatalf("expected 403 810000 -> 429, got %+v", quotaAct)
	}
	bannedAct := InspectErrorResponse(http.StatusForbidden, []byte(`{"code":410004,"message":"The account has been banned"}`))
	if !bannedAct.Rewrite || bannedAct.Status != http.StatusForbidden {
		t.Fatalf("expected 403 410004 -> 403 permission_error, got %+v", bannedAct)
	}
	other := InspectErrorResponse(http.StatusBadRequest, []byte(`{"code":400,"message":"bad"}`))
	if other.Rewrite {
		t.Fatalf("unexpected rewrite for 400: %+v", other)
	}
}

func TestSMSLoginAndRefreshFallback(t *testing.T) {
	t.Parallel()
	exp := time.Now().Add(24 * time.Hour).Truncate(time.Second)
	newAT := makeTestJWT(map[string]any{"user_id": "u-1", "exp": exp.Unix()})
	var seenCodeType string
	refreshHits := 0

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/userapi/v1/agent-send-code":
			_ = json.NewEncoder(w).Encode(map[string]any{"code": 0, "data": map[string]any{}})
		case "/userapi/v1/agent-login/":
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			if _, ok := body["code"].(float64); ok {
				seenCodeType = "number"
			} else {
				seenCodeType = "string"
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0,
				"data": map[string]any{
					"user_id":       "u-1",
					"access_token":  newAT,
					"refresh_token": "rt-1",
				},
			})
		case "/userapi/v1/refresh":
			refreshHits++
			_ = json.NewEncoder(w).Encode(map[string]any{"code": CodeRefreshFallback, "msg": "use agent-refresh"})
		case "/userapi/v1/agent-refresh":
			refreshHits++
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0,
				"data": map[string]any{
					"access_token":  newAT,
					"refresh_token": "rt-2",
				},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	c := &Client{
		HTTP: srv.Client(),
		ResolveURL: func(raw string) string {
			return strings.Replace(raw, CNHost, srv.URL, 1)
		},
	}

	sent, err := c.SendSMSCode(context.Background(), "13800138000")
	if err != nil {
		t.Fatalf("SendSMSCode error: %v", err)
	}
	if sent.PhoneMask != "138****8000" || len(sent.DeviceID) != 64 {
		t.Fatalf("unexpected SendSMSResult: %+v", sent)
	}

	bundle, err := c.LoginSMSCode(context.Background(), "13800138000", sent.DeviceID, "123456")
	if err != nil {
		t.Fatalf("LoginSMSCode error: %v", err)
	}
	if seenCodeType != "number" {
		t.Fatalf("expected numeric SMS code in JSON payload, got %s", seenCodeType)
	}
	if bundle.UserID != "u-1" || bundle.RefreshToken != "rt-1" {
		t.Fatalf("unexpected bundle: %+v", bundle)
	}

	refreshed, err := c.RefreshToken(context.Background(), "rt-1", sent.DeviceID)
	if err != nil {
		t.Fatalf("RefreshToken error: %v", err)
	}
	if refreshHits != 2 || refreshed.RefreshToken != "rt-2" {
		t.Fatalf("expected refresh fallback hit=2 rt=rt-2, got hits=%d rt=%s", refreshHits, refreshed.RefreshToken)
	}
}

func TestWalletsCheckinAndCatalog(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 30, 12, 0, 0, 0, ChinaLocation)
	soon := now.Add(48 * time.Hour).Unix()
	claimCalls := 0

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/agent-assetmgr/api/v2/wallets":
			if r.Header.Get("Authorization") == "Bearer bad-tok" {
				_ = json.NewEncoder(w).Encode(map[string]any{"code": CodeSignedOut, "msg": "Please log in"})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0,
				"data": map[string]any{
					"total_balance": 1234,
					"wallets": []map[string]any{
						{"name": "赠送积分", "wallet_scope": "gift", "balance": 500},
						{"name": "会员积分", "wallet_scope": "member", "balance": 734},
					},
				},
			})
		case "/agent-assetmgr/api/v1/points/expiring-instances":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0,
				"data": map[string]any{
					"instances": []map[string]any{
						{"wallet_id": "w1", "balance": 300, "effective_at": now.Add(-time.Hour).Unix(), "expires_at": soon},
					},
					"next_page_token": "",
				},
			})
		case CheckinCardPath:
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0,
				"data": map[string]any{
					"biz_date":     "2026-12-30",
					"card_visible": true,
					"claim_status": "unclaimed",
					"daily": map[string]any{
						"streak": map[string]any{
							"current_streak_days":           2,
							"projected_current_streak_days": 3,
						},
					},
				},
			})
		case CheckinClaimPath:
			claimCalls++
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0,
				"data": map[string]any{
					"result":         "success",
					"claimed_amount": 300,
					"streak":         map[string]any{"current_streak_days": 3},
					"items":          []map[string]any{{"replayed": false}},
				},
			})
		case CatalogPath:
			_ = json.NewEncoder(w).Encode(map[string]any{
				"models": []map[string]any{
					{"id": "zai_auto", "name": "Auto", "creditCostFactor": 1.0},
					{"id": "claude-ignore", "name": "Ignored", "api": "anthropic-messages"},
					{"id": "zaicoding_glm-5.3", "name": "GLM-5.3", "creditCostFactor": 1.5},
				},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	c := &Client{
		HTTP: srv.Client(),
		Now:  func() time.Time { return now },
		ResolveURL: func(raw string) string {
			raw = strings.Replace(raw, ManagedHost, srv.URL, 1)
			raw = strings.Replace(raw, CNHost, srv.URL, 1)
			return raw
		},
	}

	if err := c.ProbeToken(context.Background(), "bad-tok"); !errors.Is(err, ErrSignedOut) {
		t.Fatalf("expected ErrSignedOut for bad-tok, got %v", err)
	}
	if err := c.ProbeToken(context.Background(), "good-tok"); err != nil {
		t.Fatalf("expected good-tok valid, got %v", err)
	}

	snap, err := c.QueryWallets(context.Background(), "good-tok")
	if err != nil || snap.TotalBalance != 1234 || len(snap.Wallets) != 2 {
		t.Fatalf("unexpected wallets: snap=%+v err=%v", snap, err)
	}

	exp, err := c.QueryExpiring(context.Background(), "good-tok")
	if err != nil || exp == nil || exp.Amount != 300 {
		t.Fatalf("unexpected expiring: %+v err=%v", exp, err)
	}

	ci, err := c.Checkin(context.Background(), "good-tok")
	if err != nil || ci.Outcome != OutcomeClaimed || ci.Credit != 300 || ci.Streak != 3 || claimCalls != 1 {
		t.Fatalf("unexpected checkin: %+v err=%v calls=%d", ci, err, claimCalls)
	}

	models, err := c.FetchModels(context.Background(), "good-tok")
	if err != nil || len(models) != 2 || models[0].ID != "zai_auto" || models[1].ID != "zaicoding_glm-5.3" {
		t.Fatalf("unexpected catalog models: %+v err=%v", models, err)
	}
}
