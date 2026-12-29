package workbuddy

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/pw/llmgw/internal/preset"
)

func TestEndpointsFor(t *testing.T) {
	t.Parallel()
	ep, err := EndpointsFor("https://www.workbuddy.cn/v2")
	if err != nil {
		t.Fatal(err)
	}
	if ep.Origin != "https://www.workbuddy.cn" || ep.AuthBase != "https://www.workbuddy.cn/v2/plugin" {
		t.Fatalf("endpoints = %+v", ep)
	}
	if _, err := EndpointsFor("not a url"); err == nil {
		t.Fatal("expected an error for an invalid base url")
	}
	if _, err := EndpointsFor("ftp://www.workbuddy.cn/v2"); err == nil {
		t.Fatal("expected an error for an unsupported scheme")
	}
}

func TestLoginFlow(t *testing.T) {
	testAccessToken := os.Getenv("WORKBUDDY_TEST_ACCESS_TOKEN")
	if testAccessToken == "" {
		testAccessToken = "access-fixture-" + t.Name()
	}
	testRefreshToken := os.Getenv("WORKBUDDY_TEST_REFRESH_TOKEN")
	if testRefreshToken == "" {
		testRefreshToken = "refresh-fixture-" + t.Name()
	}
	var (
		tokenPolls   atomic.Int32
		accountPolls atomic.Int32
		refreshCalls atomic.Int32
		logoutCalls  atomic.Int32
	)
	var serverURL string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		switch r.URL.Path {
		case "/v2/plugin/auth/state":
			if r.Method != http.MethodPost {
				t.Errorf("state method = %s", r.Method)
			}
			if r.URL.Query().Get("platform") != Platform {
				t.Errorf("platform = %q", r.URL.Query().Get("platform"))
			}
			if r.Header.Get("X-No-Authorization") != "true" {
				t.Errorf("missing X-No-Authorization")
			}
			if r.Header.Get("X-Domain") == "" {
				t.Errorf("missing X-Domain")
			}
			if !strings.Contains(string(body), "{") {
				t.Errorf("state body = %q", body)
			}
			_, _ = io.WriteString(w, `{"code":0,"data":{"state":"st-1","authUrl":"/login?state=st-1"}}`)
		case "/v2/plugin/auth/token":
			if r.URL.Query().Get("state") != "st-1" {
				t.Errorf("token state = %q", r.URL.Query().Get("state"))
			}
			if tokenPolls.Add(1) == 1 {
				_, _ = io.WriteString(w, `{"code":11217,"msg":"pending"}`)
				return
			}
			_, _ = fmt.Fprintf(w, `{"code":0,"data":{
				"accessToken":%q,"refreshToken":%q,"tokenType":"Bearer",
				"expiresIn":3600,"refreshExpiresIn":7200,"domain":"www.workbuddy.cn","sessionState":"test-session-state"}}`,
				testAccessToken, testRefreshToken)
		case "/v2/plugin/account":
			if r.Header.Get("Authorization") != "Bearer "+testAccessToken {
				t.Errorf("account Authorization = %q", r.Header.Get("Authorization"))
			}
			if accountPolls.Add(1) == 1 {
				_, _ = io.WriteString(w, `{"code":12151,"msg":"pending"}`)
				return
			}
			_, _ = io.WriteString(w, `{"code":0,"data":{
				"uid":"u-1","nickname":"Nick","type":"personal",
				"enterpriseId":"ent-1","enterprise_name":"Ent","loginMethod":"phone"}}`)
		case "/v2/plugin/auth/token/refresh":
			if r.Method != http.MethodPost {
				t.Errorf("refresh method = %s", r.Method)
			}
			if r.Header.Get("X-Refresh-Token") != "rt-old" {
				t.Errorf("refresh token header = %q", r.Header.Get("X-Refresh-Token"))
			}
			if r.Header.Get("X-Auth-Refresh-Source") != "plugin" {
				t.Errorf("refresh source = %q", r.Header.Get("X-Auth-Refresh-Source"))
			}
			refreshCalls.Add(1)
			_, _ = io.WriteString(w, `{"code":0,"data":{"accessToken":"at-2","refreshToken":"rt-2","expiresIn":7200,"refreshExpiresIn":14400}}`)
		case "/v2/plugin/auth/logout":
			if r.Header.Get("X-Refresh-Token") != "rt-2" {
				t.Errorf("logout refresh token = %q", r.Header.Get("X-Refresh-Token"))
			}
			if r.Header.Get("X-No-Authorization") != "true" {
				t.Errorf("logout missing X-No-Authorization")
			}
			logoutCalls.Add(1)
			_, _ = io.WriteString(w, `{"code":0}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	serverURL = srv.URL

	previousPoll := pollEvery
	pollEvery = 5 * time.Millisecond
	t.Cleanup(func() { pollEvery = previousPoll })

	client, err := NewClient(serverURL+"/v2", srv.Client())
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()

	state, err := client.StartAuth(ctx)
	if err != nil {
		t.Fatal(err)
	}
	parsedAuthURL, err := url.Parse(state.AuthURL)
	if err != nil {
		t.Fatalf("parse auth url %q: %v", state.AuthURL, err)
	}
	if state.State != "st-1" ||
		parsedAuthURL.Scheme+"://"+parsedAuthURL.Host+parsedAuthURL.Path != serverURL+"/login" ||
		parsedAuthURL.Query().Get("state") != "st-1" ||
		parsedAuthURL.Query().Get("version") != preset.WorkBuddyClientVersion ||
		len(parsedAuthURL.Query().Get("loginSessionId")) != 36 {
		t.Fatalf("state = %+v", state)
	}

	token, err := client.WaitToken(ctx, state.State)
	if err != nil {
		t.Fatal(err)
	}
	if token.AccessToken != testAccessToken || token.RefreshToken != testRefreshToken {
		t.Fatalf("token = %+v", token)
	}
	if tokenPolls.Load() != 2 {
		t.Fatalf("token polls = %d", tokenPolls.Load())
	}

	account, err := client.WaitAccount(ctx, token.AccessToken)
	if err != nil {
		t.Fatal(err)
	}
	if account.UID != "u-1" || account.Nickname != "Nick" || account.EnterpriseID != "ent-1" {
		t.Fatalf("account = %+v", account)
	}
	if accountPolls.Load() != 2 {
		t.Fatalf("account polls = %d", accountPolls.Load())
	}

	refreshed, err := client.Refresh(ctx, "rt-old")
	if err != nil {
		t.Fatal(err)
	}
	if refreshed.AccessToken != "at-2" || refreshed.RefreshToken != "rt-2" || refreshCalls.Load() != 1 {
		t.Fatalf("refreshed = %+v calls=%d", refreshed, refreshCalls.Load())
	}
	if err := client.Logout(ctx, "rt-2"); err != nil {
		t.Fatal(err)
	}
	if logoutCalls.Load() != 1 {
		t.Fatalf("logout calls = %d", logoutCalls.Load())
	}
}

func TestEnvelopeErrors(t *testing.T) {
	t.Parallel()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v2/plugin/auth/state":
			_, _ = io.WriteString(w, `{"code":8,"msg":"state rejected"}`)
		case "/v2/plugin/auth/token":
			_, _ = io.WriteString(w, `{"code":42,"msg":"token rejected"}`)
		case "/v2/plugin/auth/token/refresh":
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = io.WriteString(w, `{"code":401,"msg":"refresh expired"}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	client, err := NewClient(srv.URL+"/v2", srv.Client())
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if _, err := client.StartAuth(ctx); err == nil || !strings.Contains(err.Error(), "state rejected") {
		t.Fatalf("StartAuth error = %v", err)
	}
	if _, _, err := client.PollToken(ctx, "st"); err == nil || !strings.Contains(err.Error(), "token rejected") {
		t.Fatalf("PollToken error = %v", err)
	}
	if _, err := client.Refresh(ctx, "rt"); err == nil || !strings.Contains(err.Error(), "refresh expired") {
		t.Fatalf("Refresh error = %v", err)
	}
}

func TestStoredAuth(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 27, 12, 0, 0, 0, time.UTC)
	auth := NewStoredAuth(&Token{
		AccessToken:      "at",
		RefreshToken:     "rt",
		ExpiresIn:        2 * 24 * 3600,
		RefreshExpiresIn: 30 * 24 * 3600,
	}, &Account{UID: "u1"}, now)
	if auth.ExpiresAt.Sub(now) != 48*time.Hour {
		t.Fatalf("expires at = %v", auth.ExpiresAt)
	}
	if auth.NeedsRefresh(now, 24*time.Hour) {
		t.Fatal("token valid for two days must not need a refresh yet")
	}
	if !auth.NeedsRefresh(now.Add(25*time.Hour), 24*time.Hour) {
		t.Fatal("token within the lead window must need a refresh")
	}
	if auth.RefreshExpired(now) {
		t.Fatal("fresh refresh token must not be expired")
	}
	if !auth.RefreshExpired(now.Add(31 * 24 * time.Hour)) {
		t.Fatal("old refresh token must be expired")
	}

	raw, err := json.Marshal(auth)
	if err != nil {
		t.Fatal(err)
	}
	decoded, err := DecodeStoredAuth(string(raw))
	if err != nil {
		t.Fatal(err)
	}
	if decoded.AccessToken != "at" || decoded.Account.UID != "u1" {
		t.Fatalf("decoded = %+v", decoded)
	}
	if _, err := DecodeStoredAuth(`{"access_token":""}`); err == nil {
		t.Fatal("expected an error for a missing access token")
	}
}

func TestStoredAccountsBundle(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 27, 12, 0, 0, 0, time.UTC)
	a1 := NewStoredAuth(&Token{AccessToken: "at-1", RefreshToken: "rt-1", ExpiresIn: 3600}, &Account{UID: "u-1"}, now)
	a2 := NewStoredAuth(&Token{AccessToken: "at-2", RefreshToken: "rt-2", ExpiresIn: 3600}, &Account{UID: "u-2"}, now)
	raw, err := EncodeStoredAccounts([]StoredAuth{a1, a2})
	if err != nil {
		t.Fatal(err)
	}
	accounts, err := DecodeStoredAccounts(raw)
	if err != nil {
		t.Fatal(err)
	}
	if len(accounts) != 2 || accounts[0].Account.UID != "u-1" || accounts[1].AccessToken != "at-2" {
		t.Fatalf("decoded accounts = %+v", accounts)
	}

	// Legacy single-account blobs still decode.
	legacy, err := json.Marshal(a1)
	if err != nil {
		t.Fatal(err)
	}
	legacyAccounts, err := DecodeStoredAccounts(string(legacy))
	if err != nil {
		t.Fatal(err)
	}
	if len(legacyAccounts) != 1 || legacyAccounts[0].Account.UID != "u-1" {
		t.Fatalf("legacy accounts = %+v", legacyAccounts)
	}

	// Upsert replaces the account with the same uid instead of appending.
	replacement := NewStoredAuth(&Token{AccessToken: "at-1b", RefreshToken: "rt-1b", ExpiresIn: 3600}, &Account{UID: "u-1"}, now)
	updated := UpsertStoredAccount(accounts, replacement)
	if len(updated) != 2 || updated[0].AccessToken != "at-1b" {
		t.Fatalf("upserted accounts = %+v", updated)
	}
	// Remove drops only the requested account.
	remaining := RemoveStoredAccount(updated, "u-1")
	if len(remaining) != 1 || remaining[0].Account.UID != "u-2" {
		t.Fatalf("remaining accounts = %+v", remaining)
	}

	empty, err := EncodeStoredAccounts(nil)
	if err != nil || empty != "" {
		t.Fatalf("empty encode = %q, %v", empty, err)
	}
	decodedEmpty, err := DecodeStoredAccounts("")
	if err != nil || len(decodedEmpty) != 0 {
		t.Fatalf("empty decode = %+v, %v", decodedEmpty, err)
	}
}

func TestFingerprintAndAuthURL(t *testing.T) {
	t.Parallel()
	fp1, err := NewFingerprint()
	if err != nil {
		t.Fatal(err)
	}
	fp2, err := NewFingerprint()
	if err != nil {
		t.Fatal(err)
	}
	if len(fp1.DeviceNonce) != 32 || strings.ContainsAny(fp1.DeviceNonce, "ghijklmnopqrstuvwxyz") {
		t.Fatalf("device nonce is not 32 hex chars: %q", fp1.DeviceNonce)
	}
	if len(fp1.DeviceID) != 36 || strings.Count(fp1.DeviceID, "-") != 4 {
		t.Fatalf("device id is not a UUID: %q", fp1.DeviceID)
	}
	if !strings.HasPrefix(fp1.DeviceName, "DESKTOP-") || len(fp1.DeviceName) != len("DESKTOP-")+7 {
		t.Fatalf("device name = %q", fp1.DeviceName)
	}
	if fp1.DeviceNonce == fp2.DeviceNonce || fp1.DeviceID == fp2.DeviceID || fp1.DeviceName == fp2.DeviceName {
		t.Fatalf("two fingerprints collided: %+v %+v", fp1, fp2)
	}

	var gotHeaders http.Header
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotHeaders = r.Header.Clone()
		_, _ = io.WriteString(w, `{"code":0,"data":{"state":"st-1","authUrl":"/login?foo=bar"}}`)
	}))
	defer srv.Close()
	client, err := NewClient(srv.URL+"/v2", srv.Client())
	if err != nil {
		t.Fatal(err)
	}
	state, err := client.StartAuthWithFingerprint(context.Background(), fp1)
	if err != nil {
		t.Fatal(err)
	}
	if gotHeaders.Get("X-Device-Id") != fp1.DeviceID ||
		gotHeaders.Get("X-Channel-Device-Id") != fp1.DeviceID {
		t.Fatalf("device id headers = %q / %q", gotHeaders.Get("X-Device-Id"), gotHeaders.Get("X-Channel-Device-Id"))
	}
	wantName := strings.ReplaceAll(url.QueryEscape(fp1.DeviceName), "+", "%20")
	if gotHeaders.Get("X-Device-Name") != wantName {
		t.Fatalf("device name header = %q, want %q", gotHeaders.Get("X-Device-Name"), wantName)
	}
	parsed, err := url.Parse(state.AuthURL)
	if err != nil {
		t.Fatal(err)
	}
	if parsed.Query().Get("ww_device_nonce") != fp1.DeviceNonce ||
		parsed.Query().Get("foo") != "bar" ||
		parsed.Query().Get("version") != preset.WorkBuddyClientVersion ||
		len(parsed.Query().Get("loginSessionId")) != 36 ||
		strings.Count(parsed.Query().Get("loginSessionId"), "-") != 4 {
		t.Fatalf("auth url query = %v", parsed.Query())
	}
	if gotHeaders.Get("User-Agent") != preset.WorkBuddyChatUserAgent {
		t.Fatalf("StartAuth User-Agent = %q, want %q", gotHeaders.Get("User-Agent"), preset.WorkBuddyChatUserAgent)
	}
	if gotHeaders.Get("X-Custom-Channel-Id") != "" {
		t.Fatalf("unexpected X-Custom-Channel-Id header: %q", gotHeaders.Get("X-Custom-Channel-Id"))
	}
}

func TestCheckin(t *testing.T) {
	t.Parallel()
	var (
		gotPath    string
		gotMethod  string
		gotHeaders http.Header
		gotBody    string
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		gotMethod = r.Method
		gotHeaders = r.Header.Clone()
		raw, _ := io.ReadAll(r.Body)
		gotBody = string(raw)
		_, _ = io.WriteString(w, `{"code":0,"data":{"credit":10,"daily_credit":5,"streak_days":3}}`)
	}))
	defer srv.Close()
	client, err := NewClient(srv.URL+"/v2", srv.Client())
	if err != nil {
		t.Fatal(err)
	}
	result, err := client.Checkin(context.Background(), "at-1", "u-1", "ent-1", "www.workbuddy.cn")
	if err != nil {
		t.Fatal(err)
	}
	if gotMethod != http.MethodPost || gotPath != "/v2/billing/meter/daily-checkin" {
		t.Fatalf("request = %s %s", gotMethod, gotPath)
	}
	if gotHeaders.Get("Authorization") != "Bearer at-1" ||
		gotHeaders.Get("X-User-Id") != "u-1" ||
		gotHeaders.Get("X-Enterprise-Id") != "ent-1" ||
		gotHeaders.Get("X-Tenant-Id") != "ent-1" ||
		gotHeaders.Get("X-Domain") != "www.workbuddy.cn" ||
		gotHeaders.Get("User-Agent") != preset.WorkBuddyChatUserAgent ||
		gotHeaders.Get("X-IDE-Type") != "WorkBuddy" ||
		gotHeaders.Get("X-IDE-Name") != "WorkBuddy" ||
		gotHeaders.Get("X-IDE-Version") != preset.WorkBuddyClientVersion ||
		gotHeaders.Get("X-Product") != "SaaS" ||
		gotHeaders.Get("X-Private-Data") != "true" {
		t.Fatalf("headers = %v", gotHeaders)
	}
	if strings.TrimSpace(gotBody) != "{}" {
		t.Fatalf("body = %q", gotBody)
	}
	if !result.Claimed || !result.Settled() || result.Status != "claimed" ||
		result.Credit != 10 || result.DailyCredit != 5 || result.StreakDays != 3 {
		t.Fatalf("result = %+v", result)
	}

	for _, tc := range []struct {
		code   int
		status string
	}{
		{1001, "already_claimed"},
		{1002, "not_eligible"},
		{1003, "event_ended"},
	} {
		code := tc.code
		srv2 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.WriteString(w, fmt.Sprintf(`{"code":%d,"msg":"x"}`, code))
		}))
		client2, err := NewClient(srv2.URL+"/v2", srv2.Client())
		if err != nil {
			t.Fatal(err)
		}
		res, err := client2.Checkin(context.Background(), "at", "u", "", "")
		srv2.Close()
		if err != nil {
			t.Fatal(err)
		}
		if res.Status != tc.status || !res.Settled() {
			t.Fatalf("code %d result = %+v", code, res)
		}
	}

	// The live endpoint answers HTTP 400 with a "today already checked in"
	// message instead of a 1001 business code; that is still a settled day.
	srv3 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
		_, _ = io.WriteString(w, `{"code":9999,"msg":"今天已签到，请明天再来"}`)
	}))
	defer srv3.Close()
	client3, err := NewClient(srv3.URL+"/v2", srv3.Client())
	if err != nil {
		t.Fatal(err)
	}
	res, err := client3.Checkin(context.Background(), "at", "u", "", "")
	if err != nil {
		t.Fatal(err)
	}
	if !res.AlreadyClaimed || !res.Settled() || res.Status != "already_claimed" {
		t.Fatalf("already-checked result = %+v", res)
	}
}

func TestCredits(t *testing.T) {
	t.Parallel()
	var (
		gotPath   string
		gotAuth   string
		gotUser   string
		gotDomain string
		gotEnt    string
		gotLang   string
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		gotAuth = r.Header.Get("Authorization")
		gotUser = r.Header.Get("X-User-Id")
		gotDomain = r.Header.Get("X-Domain")
		gotEnt = r.Header.Get("X-Enterprise-Id")
		gotLang = r.Header.Get("Accept-Language")
		_, _ = io.WriteString(w, `{"code":0,"data":{
			"Packages":[
				{"PackageCode":"a","CycleTotalCapacity":100,"CycleRemainCapacity":60,"CycleUsedCapacity":40},
				{"PackageCode":"b","CycleTotalCapacity":50,"CycleRemainCapacity":10,"CycleUsedCapacity":40}
			],
			"SubscriptionPackageName":"个人版"
		}}`)
	}))
	defer srv.Close()
	client, err := NewClient(srv.URL+"/v2", srv.Client())
	if err != nil {
		t.Fatal(err)
	}
	credits, err := client.Credits(context.Background(), "at-1", "u-1", "", "www.workbuddy.cn")
	if err != nil {
		t.Fatal(err)
	}
	if gotPath != "/billing/meter/get-user-resource-summary" || gotAuth != "Bearer at-1" ||
		gotUser != "u-1" || gotDomain != "www.workbuddy.cn" || gotLang != "zh" || gotEnt != "" {
		t.Fatalf("personal credits request: path=%s auth=%s user=%s domain=%s lang=%s ent=%s",
			gotPath, gotAuth, gotUser, gotDomain, gotLang, gotEnt)
	}
	if credits.Total != 150 || credits.Remaining != 70 || credits.Used != 80 ||
		credits.Unlimited || credits.Plan != "个人版" || credits.UpdatedAt == "" {
		t.Fatalf("personal credits = %+v", credits)
	}

	var entPath, entLimit, entUsed string
	entSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		entPath = r.URL.Path
		entLimit = r.Header.Get("X-Enterprise-Id")
		entUsed = r.Header.Get("X-Tenant-Id")
		_, _ = io.WriteString(w, `{"code":0,"data":{"limit_num":1000,"used_num":250}}`)
	}))
	defer entSrv.Close()
	entClient, err := NewClient(entSrv.URL+"/v2", entSrv.Client())
	if err != nil {
		t.Fatal(err)
	}
	credits, err = entClient.Credits(context.Background(), "at-2", "u-2", "ent-2", "")
	if err != nil {
		t.Fatal(err)
	}
	if entPath != "/v2/billing/meter/get-enterprise-user-usage" || entLimit != "ent-2" || entUsed != "ent-2" {
		t.Fatalf("enterprise credits request: path=%s ent=%s tenant=%s", entPath, entLimit, entUsed)
	}
	if credits.Total != 1000 || credits.Remaining != 750 || credits.Used != 250 || credits.Unlimited {
		t.Fatalf("enterprise credits = %+v", credits)
	}

	unlimitedSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, `{"code":0,"data":{"limit_num":-1,"used_num":42}}`)
	}))
	defer unlimitedSrv.Close()
	unlimitedClient, err := NewClient(unlimitedSrv.URL+"/v2", unlimitedSrv.Client())
	if err != nil {
		t.Fatal(err)
	}
	credits, err = unlimitedClient.Credits(context.Background(), "at-3", "u-3", "ent-3", "")
	if err != nil {
		t.Fatal(err)
	}
	if !credits.Unlimited || credits.Used != 42 {
		t.Fatalf("unlimited credits = %+v", credits)
	}
}

func TestCheckinStatus(t *testing.T) {
	t.Parallel()
	var (
		gotPath string
		gotAuth string
		gotUser string
		gotEnt  string
		gotDom  string
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		gotAuth = r.Header.Get("Authorization")
		gotUser = r.Header.Get("X-User-Id")
		gotEnt = r.Header.Get("X-Enterprise-Id")
		gotDom = r.Header.Get("X-Domain")
		_, _ = io.WriteString(w, `{"code":0,"data":{
			"active":true,
			"today_checked_in":true,
			"streak_days":5,
			"daily_credit":10,
			"today_credit":5,
			"is_streak_day":false,
			"next_streak_day":7,
			"streak_bonus_days":3,
			"streak_bonus_credit":20,
			"checkin_dates":["2026-12-26","2026-12-27"],
			"total_credits":50,
			"cumulative_days":12,
			"milestones":[
				{"days":7,"type":"streak","credit":20,"claimed":false},
				{"days":30,"type":"cumulative","credit":100,"claimed":true}
			],
			"tier_info":{
				"current":{"daily_credit":10,"max_credits":20},
				"upgrades":[{"daily_credit":15,"max_credits":30,"max_credits_diff":10}]
			},
			"start_time":"2026-12-01",
			"end_time":"2027-01-01",
			"theme_name":"冬季","season":1,
			"activity_name":"每日签到",
			"claim_button_text":{"zh":"签到"},"action_button":{"type":"link","url":"/checkin"}
		}}`)
	}))
	defer srv.Close()
	client, err := NewClient(srv.URL+"/v2", srv.Client())
	if err != nil {
		t.Fatal(err)
	}
	status, err := client.CheckinStatus(context.Background(), "at-1", "u-1", "ent-1", "www.workbuddy.cn")
	if err != nil {
		t.Fatal(err)
	}
	if gotPath != "/v2/billing/meter/checkin-activity-status" || gotAuth != "Bearer at-1" ||
		gotUser != "u-1" || gotEnt != "ent-1" || gotDom != "www.workbuddy.cn" {
		t.Fatalf("request path=%s auth=%s user=%s ent=%s domain=%s",
			gotPath, gotAuth, gotUser, gotEnt, gotDom)
	}
	if !status.Active || !status.TodayCheckedIn || status.StreakDays != 5 ||
		status.DailyCredit != 10 || status.TodayCredit != 5 || status.IsStreakDay ||
		status.NextStreakDay != 7 || status.TotalCredits != 50 || status.CumulativeDays != 12 ||
		len(status.CheckinDates) != 2 ||
		!strings.Contains(string(status.ActivityName), "每日签到") ||
		!strings.Contains(string(status.ThemeName), "冬季") || string(status.Season) != "1" ||
		!strings.Contains(string(status.ClaimButtonText), "签到") ||
		!strings.Contains(string(status.ActionButton), "link") ||
		status.UpdatedAt == "" {
		t.Fatalf("status = %+v", status)
	}
	if len(status.Milestones) != 2 || status.Milestones[0].Type != "streak" ||
		status.Milestones[0].Days != 7 || status.Milestones[0].Credit != 20 ||
		status.Milestones[0].Claimed || !status.Milestones[1].Claimed {
		t.Fatalf("milestones = %+v", status.Milestones)
	}
	if status.TierInfo == nil || status.TierInfo.Current.DailyCredit != 10 ||
		status.TierInfo.Current.MaxCredits != 20 || len(status.TierInfo.Upgrades) != 1 ||
		status.TierInfo.Upgrades[0].MaxCreditsDiff != 10 {
		t.Fatalf("tier info = %+v", status.TierInfo)
	}
}

func TestTravel(t *testing.T) {
	t.Parallel()
	var (
		mu         sync.Mutex
		paths      []string
		departBody string
		lastAuth   string
		lastUser   string
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		paths = append(paths, r.Method+" "+r.URL.Path)
		lastAuth = r.Header.Get("Authorization")
		lastUser = r.Header.Get("X-User-Id")
		mu.Unlock()
		switch r.URL.Path {
		case "/activity/growth/buddy/travel/config":
			_, _ = io.WriteString(w, `{"code":0,"data":{"locations":[
				{"id":2,"code":"mall","name":"商场店铺","sort":2,"duration_hours_min":1,"duration_hours_max":4,"reward_credit_min":5,"reward_credit_max":10},
				{"id":1,"code":"coffee","name":"咖啡馆","sort":1,"duration_hours_min":1,"duration_hours_max":4,"reward_credit_min":5,"reward_credit_max":10}
			]}}`)
		case "/activity/growth/buddy/travel/status":
			_, _ = io.WriteString(w, `{"code":0,"data":{
				"state":"traveling","buddy_id":11,"record_id":22,
				"location":{"id":1,"code":"coffee"},"depart_at":1798350000,"arrive_at":1798360000,
				"server_now":1798355000,"daily_limit_reached":false,"duration_hours":3,
				"reward_credit":8,"reward_type":"credit","reward_energy":0
			}}`)
		case "/activity/growth/buddy/travel/depart":
			raw, _ := io.ReadAll(r.Body)
			mu.Lock()
			departBody = string(raw)
			mu.Unlock()
			_, _ = io.WriteString(w, `{"code":0,"data":{}}`)
		case "/activity/growth/buddy/travel/claim":
			_, _ = io.WriteString(w, `{"code":0,"data":{"credit":8}}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	client, err := NewClient(srv.URL+"/v2", srv.Client())
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	cfg, err := client.TravelConfig(ctx, "at-1", "u-1", "", "www.workbuddy.cn")
	if err != nil {
		t.Fatal(err)
	}
	if len(cfg.Locations) != 2 || cfg.Locations[0].ID != 2 || cfg.Locations[0].Code != "mall" ||
		cfg.Locations[0].Sort != 2 || cfg.Locations[0].RewardCreditMax != 10 {
		t.Fatalf("travel config = %+v", cfg)
	}
	status, err := client.TravelStatus(ctx, "at-1", "u-1", "", "www.workbuddy.cn")
	if err != nil {
		t.Fatal(err)
	}
	if status.State != "traveling" || status.BuddyID != 11 || status.RecordID != 22 ||
		status.ArriveAt != 1798360000 || status.DailyLimitReached || status.RewardCredit != 8 ||
		status.RewardType != "credit" || status.UpdatedAt == "" || len(status.Location) == 0 {
		t.Fatalf("travel status = %+v", status)
	}
	if err := client.DepartTravel(ctx, "at-1", "u-1", "", "www.workbuddy.cn", 1); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	if !strings.Contains(departBody, `"location_id":1`) {
		t.Fatalf("depart body = %s", departBody)
	}
	if lastAuth != "Bearer at-1" || lastUser != "u-1" {
		t.Fatalf("depart headers auth=%q user=%q", lastAuth, lastUser)
	}
	mu.Unlock()
	if err := client.ClaimTravelReward(ctx, "at-1", "u-1", "", "www.workbuddy.cn"); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	gotPaths := append([]string(nil), paths...)
	mu.Unlock()
	wantPaths := []string{
		"GET /activity/growth/buddy/travel/config",
		"GET /activity/growth/buddy/travel/status",
		"POST /activity/growth/buddy/travel/depart",
		"POST /activity/growth/buddy/travel/claim",
	}
	if len(gotPaths) != len(wantPaths) {
		t.Fatalf("paths = %v", gotPaths)
	}
	for i := range wantPaths {
		if gotPaths[i] != wantPaths[i] {
			t.Fatalf("paths = %v", gotPaths)
		}
	}
}

func TestCreditPackages(t *testing.T) {
	t.Parallel()
	var (
		mu    sync.Mutex
		paths []string
	)
	near := time.Date(2099, 1, 2, 2, 0, 0, 0, time.UTC).UnixMilli()
	far := time.Date(2099, 2, 1, 2, 0, 0, 0, time.UTC).UnixMilli()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		paths = append(paths, r.URL.Path)
		mu.Unlock()
		switch r.URL.Path {
		case "/billing/meter/get-user-resource-paid-packages":
			_, _ = io.WriteString(w, `{"code":0,"data":{"Accounts":[]}}`)
		case "/billing/meter/get-user-resource-free-packages":
			if err := json.NewEncoder(w).Encode(map[string]any{
				"code": 0,
				"data": map[string]any{"Accounts": []map[string]any{
					{
						"PackageCode": "p-far", "PackageName": "远到期", "Status": 0,
						"CycleCapacityRemainPrecise": "100", "CapacityRemainPrecise": "100",
						"CycleEndTime": "2099-02-01 10:00:00", "DeductionEndTime": far,
					},
					{
						"PackageCode": "p-near", "PackageName": "近到期", "Status": 0,
						"CycleCapacityRemainPrecise": "3.78", "CapacityRemainPrecise": "3.78",
						"CycleEndTime": "2099-01-02 10:00:00", "DeductionEndTime": near,
						"AccountAttributes": []map[string]any{
							{"Key": "grantSource", "Value": "growth_travel"},
							{"Key": "grantReason", "Value": "成长计划奖励"},
						},
					},
					{
						"PackageCode": "used", "PackageName": "已用完", "Status": 3,
						"CycleCapacityRemainPrecise": "0", "CapacityRemainPrecise": "0",
						"CycleEndTime": "2099-01-02 10:00:00", "DeductionEndTime": near,
					},
					{
						"PackageCode": "cycle-zero", "PackageName": "周期已用完", "Status": 0,
						"CycleCapacityRemainPrecise": "0", "CapacityRemainPrecise": "500",
						"CycleEndTime": "2099-01-01 10:00:00", "DeductionEndTime": near,
					},
				}},
			}); err != nil {
				t.Errorf("encode free packages: %v", err)
			}
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	client, err := NewClient(srv.URL+"/v2", srv.Client())
	if err != nil {
		t.Fatal(err)
	}
	packages, err := client.CreditPackages(context.Background(), "at-1", "u-1", "www.workbuddy.cn")
	if err != nil {
		t.Fatal(err)
	}
	if len(packages) != 2 {
		t.Fatalf("packages = %+v", packages)
	}
	first, second := packages[0], packages[1]
	if first.PackageCode != "p-near" || first.PackageName != "近到期" ||
		first.Remaining < 3.77 || first.Remaining > 3.79 ||
		first.ExpiresAt != time.UnixMilli(near).UTC().Format(time.RFC3339) ||
		first.GrantSource != "growth_travel" || first.GrantReason != "成长计划奖励" {
		t.Fatalf("nearest package = %+v", first)
	}
	if second.PackageCode != "p-far" || second.ExpiresAt != time.UnixMilli(far).UTC().Format(time.RFC3339) {
		t.Fatalf("second package = %+v", second)
	}
	mu.Lock()
	gotPaths := append([]string(nil), paths...)
	mu.Unlock()
	if len(gotPaths) != 2 ||
		gotPaths[0] != "/billing/meter/get-user-resource-paid-packages" ||
		gotPaths[1] != "/billing/meter/get-user-resource-free-packages" {
		t.Fatalf("paths = %v", gotPaths)
	}
}

func TestListModels(t *testing.T) {
	t.Parallel()
	var gotAuth, gotUID, gotDomain, gotPath string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		gotUID = r.Header.Get("X-User-Id")
		gotDomain = r.Header.Get("X-Domain")
		gotPath = r.URL.Path
		_, _ = io.WriteString(w, `{"code":0,"data":{"models":[
			{"id":"hy4.1-flash","name":"Hy4.1 flash","credits":"x0.00","tags":["badge:限时免费:#FF0000"]},
			{"id":"glm-5.3-flash","name":"GLM-5.3-Flash"},
			{"id":"disabled-model","disabled":true}
		]}}`)
	}))
	defer srv.Close()
	client, err := NewClient(srv.URL+"/v2", srv.Client())
	if err != nil {
		t.Fatal(err)
	}
	models, err := client.ListModels(context.Background(), "at-1", "u-1", "www.workbuddy.cn")
	if err != nil {
		t.Fatal(err)
	}
	if gotPath != "/v2/enterprises/personal/models" {
		t.Fatalf("path = %q", gotPath)
	}
	if gotAuth != "Bearer at-1" || gotUID != "u-1" || gotDomain != "www.workbuddy.cn" {
		t.Fatalf("headers = auth %q uid %q domain %q", gotAuth, gotUID, gotDomain)
	}
	if len(models) != 3 || models[0].ID != "hy4.1-flash" || !models[2].Disabled {
		t.Fatalf("models = %+v", models)
	}
}

func TestFingerprintContextNotLeakedOutsideAuthState(t *testing.T) {
	t.Parallel()
	var gotDeviceID, gotChannelDeviceID, gotDeviceName, gotReqID string
	var gotRefreshAuth, gotRefreshUID string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v2/enterprises/personal/models":
			gotDeviceID = r.Header.Get("X-Device-Id")
			gotChannelDeviceID = r.Header.Get("X-Channel-Device-Id")
			gotDeviceName = r.Header.Get("X-Device-Name")
			gotReqID = r.Header.Get("X-Request-ID")
			_, _ = io.WriteString(w, `{"code":0,"data":{"models":[{"id":"hy4.1-flash"}]}}`)
		case "/v2/plugin/auth/token/refresh":
			gotRefreshAuth = r.Header.Get("Authorization")
			gotRefreshUID = r.Header.Get("X-User-Id")
			if r.Header.Get("X-Device-Id") != "" {
				t.Errorf("refresh unexpectedly leaked X-Device-Id = %q", r.Header.Get("X-Device-Id"))
			}
			_, _ = io.WriteString(w, `{"code":0,"data":{"accessToken":"at-new","refreshToken":"rt-new","expiresIn":3600}}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	client, err := NewClient(srv.URL+"/v2", srv.Client())
	if err != nil {
		t.Fatal(err)
	}
	fp := Fingerprint{DeviceID: "dev-uuid-123", DeviceName: "DESKTOP MYPC"}
	ctx := WithFingerprint(context.Background(), fp)
	if _, err := client.ListModels(ctx, "at-1", "u-1", "www.workbuddy.cn"); err != nil {
		t.Fatal(err)
	}
	if gotDeviceID != "" || gotChannelDeviceID != "" || gotDeviceName != "" {
		t.Fatalf("non-auth/state endpoint leaked device headers: id=%q ch=%q name=%q",
			gotDeviceID, gotChannelDeviceID, gotDeviceName)
	}
	if len(gotReqID) != 32 {
		t.Fatalf("X-Request-ID = %q, want 32-hex", gotReqID)
	}
	if _, err := client.RefreshWithAccount(ctx, "rt-old", "at-old", "u-1"); err != nil {
		t.Fatal(err)
	}
	if gotRefreshAuth != "Bearer at-old" || gotRefreshUID != "u-1" {
		t.Fatalf("refresh headers auth=%q uid=%q", gotRefreshAuth, gotRefreshUID)
	}
}

func TestIsUnauthorized(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		err  error
		want bool
	}{
		{"http 401", &APIError{Status: http.StatusUnauthorized, Msg: "401 Authorization Required"}, true},
		{"code 12153", &APIError{Status: http.StatusOK, Code: RefreshRevokedCode, HasCode: true, Msg: "refresh token revoked"}, true},
		{"invalid_grant msg", &APIError{Status: http.StatusBadRequest, Msg: "invalid_grant: token revoked"}, true},
		{"http 500", &APIError{Status: http.StatusInternalServerError, Msg: "internal error"}, false},
		{"http 400", &APIError{Status: http.StatusBadRequest, Msg: "request illegal"}, false},
	}
	for _, tc := range cases {
		if got := IsUnauthorized(tc.err); got != tc.want {
			t.Errorf("%s: IsUnauthorized = %v, want %v", tc.name, got, tc.want)
		}
	}
}

func TestDeviceTokenAndClientIdentityControlHeaders(t *testing.T) {
	t.Parallel()
	var gotDT, gotVer, gotPlat, gotProd, gotMachine, gotSession string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotDT = r.Header.Get("X-Device-Token")
		gotVer = r.Header.Get("X-Client-Version")
		gotPlat = r.Header.Get("X-Client-Platform")
		gotProd = r.Header.Get("X-Client-Product")
		gotMachine = r.Header.Get("X-Machine-ID")
		gotSession = r.Header.Get("X-Session-ID")
		_, _ = io.WriteString(w, `{"code":0,"data":{"models":[{"id":"hy4.1-flash"}]}}`)
	}))
	defer srv.Close()

	client, err := NewClient(srv.URL+"/v2", srv.Client())
	if err != nil {
		t.Fatal(err)
	}
	deviceToken := os.Getenv("WORKBUDDY_TEST_DEVICE_TOKEN")
	if deviceToken == "" {
		deviceToken = "v3:fixture-" + t.Name()
	}
	ctx := WithClientPlatform(WithDeviceToken(context.Background(), deviceToken), "macos")
	if _, err := client.ListModels(ctx, "at-1", "u-1", "www.workbuddy.cn"); err != nil {
		t.Fatal(err)
	}
	if gotDT != deviceToken {
		t.Fatalf("X-Device-Token = %q", gotDT)
	}
	if gotVer != "5.13.2" || gotPlat != "macos" || gotProd != "WorkBuddy" {
		t.Fatalf("client identity headers = %q / %q / %q", gotVer, gotPlat, gotProd)
	}
	if gotMachine != "" || gotSession != "" {
		t.Fatalf("conflicting headers leaked: machine=%q session=%q", gotMachine, gotSession)
	}
}
