package server

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/pw/llmgw/internal/loomy"
)

func TestLoomyMultiAccountSMSLoginRefreshCheckin(t *testing.T) {
	t.Parallel()
	expiredMode := false
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/login/phone/sendMsgCode":
			_, _ = w.Write([]byte(`{"code":"000000","data":{"msgid":"msg-1"}}`))
		case "/login/phone/checkCode":
			_, _ = w.Write([]byte(`{"code":"000000","data":{"session":"loomy-sess-1","userid":"u-100"}}`))
		case "/api/v2/points/records":
			if expiredMode {
				_, _ = w.Write([]byte(`{"code":"100002","desc":"登录已失效"}`))
				return
			}
			_, _ = w.Write([]byte(`{"code":"000000","data":{"balance":800,"dailyLimitPoints":5000,"dailyRemainingPoints":2000}}`))
		case "/api/workspace/points/daily-check-in":
			today := loomy.BusinessDate(time.Now())
			_, _ = w.Write([]byte(`{"success":true,"data":{"dailyCheckIn":{"status":"claimed","businessDate":"` + today + `","amount":5000}}}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer upstream.Close()

	gw, _, _, srv := setupConfigServer(t, nil, func(w http.ResponseWriter, r *http.Request) {}, []string{"up-1"}, nil)
	srv.loomyHTTP = upstream.Client()
	srv.loomyResolveURL = func(raw string) string {
		for _, base := range []string{loomy.DefaultAccountBaseURL, loomy.DefaultGatewayBaseURL, loomy.DefaultWebBaseURL} {
			if strings.HasPrefix(raw, base) {
				return upstream.URL + strings.TrimPrefix(raw, base)
			}
		}
		return raw
	}

	// Create loomy instance without API key.
	createResp := adminRequest(t, http.MethodPost, gw.URL+"/admin/api/instances",
		`{"name":"loomy-pool","preset":"loomy","models":["DeepSeek-V4.1-Flash"],"loomy_auto_checkin":true}`)
	defer createResp.Body.Close()
	if createResp.StatusCode != http.StatusCreated {
		body, _ := io.ReadAll(createResp.Body)
		t.Fatalf("create loomy instance failed: %d %s", createResp.StatusCode, body)
	}
	var created instanceView
	if err := json.NewDecoder(createResp.Body).Decode(&created); err != nil {
		t.Fatalf("decode created instance: %v", err)
	}

	// Reject loomy_auto_checkin on non-loomy preset.
	badResp := adminRequest(t, http.MethodPost, gw.URL+"/admin/api/instances",
		`{"name":"bad-mm","preset":"minimax-mplan-cn","api_key":"k","models":["MiniMax-M3.1-Flash"],"loomy_auto_checkin":true}`)
	defer badResp.Body.Close()
	if badResp.StatusCode != http.StatusBadRequest {
		body, _ := io.ReadAll(badResp.Body)
		t.Fatalf("expected 400 on wrong preset, got %d %s", badResp.StatusCode, body)
	}

	// SMS send.
	sendResp := adminRequest(t, http.MethodPost, gw.URL+"/admin/api/instances/"+itoa(created.ID)+"/loomy/sms/send",
		`{"phone":"13800138000","web_session":"loomy_web_session=web-cookie-1"}`)
	defer sendResp.Body.Close()
	if sendResp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(sendResp.Body)
		t.Fatalf("sms send failed: %d %s", sendResp.StatusCode, body)
	}
	var sendPayload struct {
		ChallengeID string `json:"challenge_id"`
	}
	if err := json.NewDecoder(sendResp.Body).Decode(&sendPayload); err != nil || sendPayload.ChallengeID == "" {
		t.Fatalf("unexpected sms send response: %v", err)
	}

	// SMS verify.
	verifyResp := adminRequest(t, http.MethodPost, gw.URL+"/admin/api/instances/"+itoa(created.ID)+"/loomy/sms/verify",
		`{"challenge_id":"`+sendPayload.ChallengeID+`","code":"123456"}`)
	defer verifyResp.Body.Close()
	verifyBody, _ := io.ReadAll(verifyResp.Body)
	if verifyResp.StatusCode != http.StatusOK {
		t.Fatalf("sms verify failed: %d %s", verifyResp.StatusCode, verifyBody)
	}
	var view loomyAuthView
	if err := json.Unmarshal(verifyBody, &view); err != nil {
		t.Fatalf("decode auth view: %v", err)
	}
	if !view.LoggedIn || len(view.Accounts) != 1 || view.Accounts[0].UID != "u-100" || !view.Accounts[0].HasWebSession {
		t.Fatalf("unexpected auth view: %+v", view)
	}
	if strings.Contains(string(verifyBody), "loomy-sess-1") || strings.Contains(string(verifyBody), "web-cookie-1") {
		t.Fatalf("raw credentials leaked in response: %s", verifyBody)
	}

	// Check-in once.
	srv.checkinLoomyOnce(context.Background())
	rec, err := srv.findInstanceRecord(created.ID)
	if err != nil || rec == nil {
		t.Fatalf("find instance failed: %v", err)
	}
	afterCheckin := srv.loomyAuthView(*rec)
	if afterCheckin.Accounts[0].LastCheckinOutcome != "done" {
		t.Fatalf("expected checkin done, got %+v", afterCheckin.Accounts[0])
	}

	// Refresh marks session dead on 100002.
	expiredMode = true
	if _, err := srv.refreshLoomyInstance(context.Background(), created.ID); err != nil {
		t.Fatalf("refreshLoomyInstance failed: %v", err)
	}
	rec, _ = srv.findInstanceRecord(created.ID)
	afterDead := srv.loomyAuthView(*rec)
	if !afterDead.Accounts[0].SessionDead {
		t.Fatalf("expected account marked session_dead on 100002, got %+v", afterDead.Accounts[0])
	}

	// Delete account.
	delResp := adminRequest(t, http.MethodDelete, gw.URL+"/admin/api/instances/"+itoa(created.ID)+"/loomy/accounts/u-100", "")
	defer delResp.Body.Close()
	if delResp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(delResp.Body)
		t.Fatalf("delete account failed: %d %s", delResp.StatusCode, body)
	}
	var afterDel loomyAuthView
	if err := json.NewDecoder(delResp.Body).Decode(&afterDel); err != nil {
		t.Fatalf("decode delete view: %v", err)
	}
	if len(afterDel.Accounts) != 0 || afterDel.LoggedIn {
		t.Fatalf("expected empty account pool, got %+v", afterDel)
	}
}
