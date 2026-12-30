package server

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/pw/llmgw/internal/autoclaw"
)

func TestAutoClawMultiAccountAdminLifecycle(t *testing.T) {
	t.Parallel()
	loginAccess := "test-at-" + autoclaw.RandomUUID()
	loginRefresh := "test-rt-" + autoclaw.RandomUUID()
	refreshedAccess := "test-at-" + autoclaw.RandomUUID()
	refreshedRefresh := "test-rt-" + autoclaw.RandomUUID()
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/userapi/v1/agent-send-code":
			_, _ = w.Write([]byte(`{"code":0,"data":{}}`))
		case "/userapi/v1/agent-login/":
			if err := json.NewEncoder(w).Encode(map[string]any{
				"code": 0,
				"data": map[string]any{
					"user_id":       "ac-u1",
					"access_token":  loginAccess,
					"refresh_token": loginRefresh,
					"expires_in":    3600,
				},
			}); err != nil {
				http.Error(w, err.Error(), http.StatusInternalServerError)
			}
		case "/userapi/v1/user-profile":
			_, _ = w.Write([]byte(`{"code":0,"data":{"user_id":"ac-u1","user_name":"测试用户","user_phone":"13800138000"}}`))
		case "/userapi/v1/refresh":
			if err := json.NewEncoder(w).Encode(map[string]any{
				"code": 0,
				"data": map[string]any{
					"user_id":       "ac-u1",
					"access_token":  refreshedAccess,
					"refresh_token": refreshedRefresh,
					"expires_in":    3600,
				},
			}); err != nil {
				http.Error(w, err.Error(), http.StatusInternalServerError)
			}
		case "/agent-assetmgr/api/v2/wallets":
			if r.Header.Get("Authorization") == "Bearer invalid-tok" {
				_, _ = w.Write([]byte(`{"code":410000,"msg":"Please log in"}`))
				return
			}
			_, _ = w.Write([]byte(`{"code":0,"data":{"total_balance":1500,"wallets":[{"name":"会员积分","wallet_scope":"member","balance":1500}]}}`))
		case "/agent-assetmgr/api/v1/points/expiring-instances":
			exp := time.Now().Add(72 * time.Hour).Unix()
			eff := time.Now().Add(-time.Hour).Unix()
			if err := json.NewEncoder(w).Encode(map[string]any{
				"code": 0,
				"data": map[string]any{
					"instances": []map[string]any{
						{"wallet_id": "w1", "balance": 300, "effective_at": eff, "expires_at": exp},
					},
					"next_page_token": "",
				},
			}); err != nil {
				http.Error(w, err.Error(), http.StatusInternalServerError)
			}
		case autoclaw.CheckinCardPath:
			today := autoclaw.BusinessDate(time.Now())
			_, _ = w.Write([]byte(`{"code":0,"data":{"biz_date":"` + today + `","card_visible":true,"claim_status":"unclaimed","daily":{"streak":{"current_streak_days":1,"projected_current_streak_days":2}}}}`))
		case autoclaw.CheckinClaimPath:
			_, _ = w.Write([]byte(`{"code":0,"data":{"result":"success","claimed_amount":300,"streak":{"current_streak_days":2},"items":[{"replayed":false}]}}`))
		case autoclaw.CatalogPath:
			_, _ = w.Write([]byte(`{"models":[{"id":"zai_auto","name":"Auto"},{"id":"zaicoding_glm-5.3","name":"GLM-5.3"}]}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer upstream.Close()

	gw, _, _, srv := setupConfigServer(t, nil, func(w http.ResponseWriter, r *http.Request) {}, []string{"up-1"}, nil)
	srv.autoclawHTTP = upstream.Client()
	srv.autoclawResolveURL = func(raw string) string {
		for _, base := range []string{autoclaw.ManagedHost, autoclaw.CNHost} {
			if strings.HasPrefix(raw, base) {
				return upstream.URL + strings.TrimPrefix(raw, base)
			}
		}
		return raw
	}

	// Create autoclaw-cn instance without API key.
	createResp := adminRequest(t, http.MethodPost, gw.URL+"/admin/api/instances",
		`{"name":"autoclaw-pool","preset":"autoclaw-cn","models":["zai_auto"],"autoclaw_auto_checkin":true}`)
	defer createResp.Body.Close()
	if createResp.StatusCode != http.StatusCreated {
		body, _ := io.ReadAll(createResp.Body)
		t.Fatalf("create autoclaw-cn instance failed: %d %s", createResp.StatusCode, body)
	}
	var created instanceView
	if err := json.NewDecoder(createResp.Body).Decode(&created); err != nil {
		t.Fatalf("decode created instance: %v", err)
	}
	base := gw.URL + "/admin/api/instances/" + itoa(created.ID) + "/autoclaw/"

	// Reject autoclaw_auto_checkin on non-autoclaw-cn preset.
	badResp := adminRequest(t, http.MethodPost, gw.URL+"/admin/api/instances",
		`{"name":"bad-loomy","preset":"loomy","models":["DeepSeek-V4.1-Flash"],"autoclaw_auto_checkin":true}`)
	defer badResp.Body.Close()
	if badResp.StatusCode != http.StatusBadRequest {
		t.Fatalf("expected 400 on wrong preset, got %d", badResp.StatusCode)
	}

	// Reject invalid pasted token (HTTP 200 + code 410000).
	badTok := adminRequest(t, http.MethodPost, base+"token", `{"access_token":"invalid-tok"}`)
	defer badTok.Body.Close()
	if badTok.StatusCode != http.StatusUnauthorized {
		body, _ := io.ReadAll(badTok.Body)
		t.Fatalf("expected 401 for invalid token, got %d %s", badTok.StatusCode, body)
	}

	// SMS send + verify.
	sendResp := adminRequest(t, http.MethodPost, base+"sms/send", `{"phone":"13800138000"}`)
	defer sendResp.Body.Close()
	if sendResp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(sendResp.Body)
		t.Fatalf("sms send failed: %d %s", sendResp.StatusCode, body)
	}
	var sent struct {
		ChallengeID string `json:"challenge_id"`
	}
	if err := json.NewDecoder(sendResp.Body).Decode(&sent); err != nil {
		t.Fatalf("decode sms send: %v", err)
	}
	verifyResp := adminRequest(t, http.MethodPost, base+"sms/verify",
		`{"challenge_id":"`+sent.ChallengeID+`","code":"123456"}`)
	defer verifyResp.Body.Close()
	if verifyResp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(verifyResp.Body)
		t.Fatalf("sms verify failed: %d %s", verifyResp.StatusCode, body)
	}
	var auth autoClawAuthView
	if err := json.NewDecoder(verifyResp.Body).Decode(&auth); err != nil {
		t.Fatalf("decode auth view: %v", err)
	}
	if !auth.LoggedIn || len(auth.Accounts) != 1 || auth.Accounts[0].UID != "ac-u1" || auth.Accounts[0].Wallets == nil || auth.Accounts[0].Wallets.TotalBalance != 1500 {
		t.Fatalf("unexpected auth view after sms verify: %+v", auth)
	}

	// Check-in.
	ciResp := adminRequest(t, http.MethodPost, base+"accounts/checkin", `{"uid":"ac-u1"}`)
	defer ciResp.Body.Close()
	if ciResp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(ciResp.Body)
		t.Fatalf("checkin failed: %d %s", ciResp.StatusCode, body)
	}

	// Refresh token.
	refResp := adminRequest(t, http.MethodPost, base+"accounts/refresh", `{"uid":"ac-u1"}`)
	defer refResp.Body.Close()
	if refResp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(refResp.Body)
		t.Fatalf("refresh failed: %d %s", refResp.StatusCode, body)
	}

	// Delete account.
	delResp := adminRequest(t, http.MethodPost, base+"accounts/delete", `{"uid":"ac-u1"}`)
	defer delResp.Body.Close()
	if delResp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(delResp.Body)
		t.Fatalf("delete failed: %d %s", delResp.StatusCode, body)
	}
	var afterDel autoClawAuthView
	if err := json.NewDecoder(delResp.Body).Decode(&afterDel); err != nil {
		t.Fatalf("decode after delete: %v", err)
	}
	if afterDel.LoggedIn || len(afterDel.Accounts) != 0 {
		t.Fatalf("expected empty account pool after delete, got %+v", afterDel)
	}
}
