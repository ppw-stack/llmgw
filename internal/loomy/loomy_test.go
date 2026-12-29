package loomy

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestNormalizeAndMaskPhone(t *testing.T) {
	cases := []struct {
		in   string
		want string
		ok   bool
	}{
		{"13800138000", "13800138000", true},
		{"+86 138-0013-8000", "13800138000", true},
		{"8613800138000", "13800138000", true},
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
		t.Fatalf("MaskPhone = %q", got)
	}
}

func TestDeviceIDStable(t *testing.T) {
	a := DeviceID("12345")
	b := DeviceID("12345")
	c := DeviceID("67890")
	if a != b {
		t.Fatalf("DeviceID not stable: %q != %q", a, b)
	}
	if a == c {
		t.Fatalf("DeviceID collided for different users")
	}
	if !strings.HasPrefix(a, "desktop-") {
		t.Fatalf("DeviceID missing desktop- prefix: %q", a)
	}
}

func TestSignHeaders(t *testing.T) {
	body := []byte(`{"a":1}`)
	h := SignHeaders(http.MethodPost, "/login/phone/sendMsgCode", body, time.Unix(1700000000, 0))
	if !strings.HasPrefix(h.Get("Authorization"), "account "+defaultAccessKeyID+":") {
		t.Fatalf("unexpected Authorization: %q", h.Get("Authorization"))
	}
	if h.Get("Content-MD5") == "" || h.Get("Nonce") == "" || h.Get("Date") == "" {
		t.Fatalf("missing required signing headers: %v", h)
	}
}

func TestAdaptChatBody(t *testing.T) {
	in := `{"model":"deepseek-v4-flash-0731","reasoning_effort":"max","reasoning":{"effort":"none"},"messages":[{"role":"user","content":[{"type":"text","text":"hi"},{"type":"image_url","image_url":{"url":"data:image/png;base64,abc"}}]}]}`
	out := AdaptChatBody([]byte(in))
	var parsed map[string]any
	if err := json.Unmarshal(out, &parsed); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if parsed["reasoning_effort"] != "high" {
		t.Fatalf("expected reasoning_effort=high, got %v", parsed["reasoning_effort"])
	}
	r := parsed["reasoning"].(map[string]any)
	if _, exists := r["effort"]; exists {
		t.Fatalf("expected reasoning.effort deleted, got %v", r["effort"])
	}
	msgs := parsed["messages"].([]any)
	content := msgs[0].(map[string]any)["content"].([]any)
	if len(content) != 1 || !strings.Contains(content[0].(map[string]any)["text"].(string), "<image_base64>data:image/png;base64,abc</image_base64>") {
		t.Fatalf("expected merged image_base64 tag, got %v", content)
	}

	// V4.1-Flash must NOT rewrite image_url into tags.
	v41 := `{"model":"DeepSeek-V4.1-Flash","messages":[{"role":"user","content":[{"type":"image_url","image_url":{"url":"data:image/png;base64,abc"}}]}]}`
	if got := string(AdaptChatBody([]byte(v41))); got != v41 {
		t.Fatalf("V4.1-Flash should stay unchanged, got %s", got)
	}
}

func TestInspectResponses(t *testing.T) {
	// Business 200 with 100002 -> 401 auth expired
	act := InspectBusiness200([]byte(`{"code":"100002","desc":"登录已失效"}`))
	if !act.Rewrite || act.Status != http.StatusUnauthorized || !act.AuthExpired {
		t.Fatalf("unexpected action for 200/100002: %+v", act)
	}

	// Bare HTTP 401 without business code -> 502 proxy denied, NOT auth expired
	act = InspectErrorResponse(http.StatusUnauthorized, []byte(`<html>blocked</html>`), 100)
	if !act.Rewrite || act.Status != http.StatusBadGateway || act.AuthExpired || !act.ProxyDenied {
		t.Fatalf("unexpected action for bare 401: %+v", act)
	}

	// Generic 400 over 3 MiB -> 413
	act = InspectErrorResponse(http.StatusBadRequest, []byte(`{"error":{"message":"请求有误，请重试；若多次出现请更新应用版本"}}`), BodyCapBytes+10)
	if !act.Rewrite || act.Status != http.StatusRequestEntityTooLarge {
		t.Fatalf("unexpected action for body cap: %+v", act)
	}
}

func TestParseChatModels(t *testing.T) {
	body := `{"code":"000000","data":[
		{"id":"DeepSeek-V4.1-Flash","name":"DeepSeek V4.1 Flash (x2.0)","type":"chat"},
		{"id":"doubao-seedream-5-lite","type":"image"},
		{"id":"seedance-2.0","type":"video"},
		{"id":"qwen-3.8-max","name":"Qwen 3.8 Max（x12.0）","capabilities":{"output_modalities":["text"]}}
	]}`
	models, err := ParseChatModels([]byte(body))
	if err != nil {
		t.Fatalf("ParseChatModels: %v", err)
	}
	if len(models) != 2 {
		t.Fatalf("expected 2 chat models, got %d: %+v", len(models), models)
	}
	if models[0].ID != "DeepSeek-V4.1-Flash" || models[0].Rate != "x2.0" {
		t.Fatalf("unexpected model[0]: %+v", models[0])
	}
	if models[1].ID != "qwen-3.8-max" || models[1].Rate != "x12.0" {
		t.Fatalf("unexpected model[1]: %+v", models[1])
	}
}

func TestSMSLoginPointsAndCheckin(t *testing.T) {
	var seenDualHeaders bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/login/phone/sendMsgCode":
			if !strings.HasPrefix(r.Header.Get("Authorization"), "account ") {
				http.Error(w, "missing signature", http.StatusBadRequest)
				return
			}
			_, _ = w.Write([]byte(`{"code":"000000","data":{"msgid":"m123"}}`))
		case "/login/phone/checkCode":
			_, _ = w.Write([]byte(`{"code":"000000","data":{"session":"sess-abc","userid":"9988"}}`))
		case "/api/v2/points/records":
			if r.Header.Get("token") == "sess-abc" && r.Header.Get("Authorization") == "Bearer sess-abc" {
				seenDualHeaders = true
			}
			_, _ = w.Write([]byte(`{"code":"000000","data":{"balance":1200,"dailyLimitPoints":5000,"dailyRemainingPoints":3500}}`))
		case "/api/workspace/points/daily-check-in":
			hasCookie := strings.Contains(r.Header.Get("Cookie"), "loomy_web_session=web-tok")
			hasSess := r.Header.Get("token") == "sess-abc" && r.Header.Get("Origin") == DefaultWebBaseURL
			if !hasCookie && !hasSess {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			today := BusinessDate(time.Now())
			_, _ = w.Write([]byte(`{"success":true,"data":{"dailyCheckIn":{"status":"claimed","businessDate":"` + today + `","amount":5000}}}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	c := &Client{
		HTTP: srv.Client(),
		ResolveURL: func(raw string) string {
			for _, base := range []string{DefaultAccountBaseURL, DefaultGatewayBaseURL, DefaultWebBaseURL} {
				if strings.HasPrefix(raw, base) {
					return srv.URL + strings.TrimPrefix(raw, base)
				}
			}
			return raw
		},
	}

	ctx := context.Background()
	sent, err := c.SendMsgCode(ctx, "13800138000")
	if err != nil || sent.MsgID != "m123" {
		t.Fatalf("SendMsgCode = (%+v, %v)", sent, err)
	}
	res, err := c.CheckCode(ctx, "13800138000", sent.MsgID, "123456")
	if err != nil || res.Session != "sess-abc" || res.UserID != "9988" {
		t.Fatalf("CheckCode = (%+v, %v)", res, err)
	}
	pts, err := c.QueryPoints(ctx, res.Session)
	if err != nil || !seenDualHeaders {
		t.Fatalf("QueryPoints = (%+v, %v), dual=%v", pts, err, seenDualHeaders)
	}
	if pts.DailyRemaining != 3500 || pts.DailySpent != 1500 || pts.Permanent != 1200 {
		t.Fatalf("unexpected points: %+v", pts)
	}
	chk := c.Checkin(ctx, "loomy_web_session=web-tok", time.Now())
	if chk.Outcome != "done" || chk.Amount != 5000 {
		t.Fatalf("Checkin = %+v", chk)
	}
	// Session-based check-in (token + Origin, no cookie)
	chkSess := c.CheckinWithSession(ctx, res.Session, "", time.Now())
	if chkSess.Outcome != "done" || chkSess.Amount != 5000 {
		t.Fatalf("CheckinWithSession = %+v", chkSess)
	}
	// Missing both session and cookie fails cleanly
	miss := c.Checkin(ctx, "", time.Now())
	if miss.Outcome != "failed" {
		t.Fatalf("expected failed checkin without cookie, got %+v", miss)
	}
	// Auth code detection
	var apiErr *APIError
	if err := (&APIError{Status: 200, Code: "100002", AuthExpired: true}); !errors.Is(err, ErrSessionExpired) {
		t.Fatalf("expected ErrSessionExpired wrap")
	} else if !errors.As(err, &apiErr) {
		t.Fatalf("expected APIError")
	}
}
