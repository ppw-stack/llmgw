package server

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

	"github.com/pw/llmgw/internal/config"
	"github.com/pw/llmgw/internal/store"
	"github.com/pw/llmgw/internal/workbuddy"
)

type fakeWorkBuddyGateway struct {
	server             *httptest.Server
	mu                 sync.Mutex
	stateSeq           int
	deviceIDs          []string
	deviceTokens       []string
	accounts           map[string]fakeWorkBuddyAccount // state -> account
	refreshCalls       atomic.Int32
	logoutCalls        atomic.Int32
	checkinCalls       atomic.Int32
	checkinUsers       []string
	checkinStatusCalls atomic.Int32
	creditsCalls       atomic.Int32
	travelStates       map[string]string
	travelLimits       map[string]bool
	travelDepartCalls  atomic.Int32
	travelClaimCalls   atomic.Int32
	travelLocations    []int64
	travelStatusCalls  atomic.Int32
	revokedRefresh     map[string]bool
	expiresIn          int64
}

type fakeWorkBuddyAccount struct {
	accessToken  string
	refreshToken string
	uid          string
}

func newFakeWorkBuddyGateway(t *testing.T, expiresIn int64) *fakeWorkBuddyGateway {
	t.Helper()
	fake := &fakeWorkBuddyGateway{
		accounts:       map[string]fakeWorkBuddyAccount{},
		travelStates:   map[string]string{},
		travelLimits:   map[string]bool{},
		revokedRefresh: map[string]bool{},
		expiresIn:      expiresIn,
	}
	fake.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v2/plugin/auth/state":
			fake.mu.Lock()
			fake.deviceIDs = append(fake.deviceIDs, r.Header.Get("X-Device-Id"))
			fake.deviceTokens = append(fake.deviceTokens, r.Header.Get("X-Device-Token"))
			fake.stateSeq++
			n := fake.stateSeq
			state := fmt.Sprintf("st-%d", n)
			account := fakeWorkBuddyAccount{
				accessToken:  fmt.Sprintf("at-%d", n),
				refreshToken: fmt.Sprintf("rt-%d", n),
				uid:          fmt.Sprintf("u-%d", n),
			}
			fake.accounts[state] = account
			fake.mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0,
				"data": map[string]any{
					"state":   state,
					"authUrl": "/login?state=" + state,
				},
			})
		case "/v2/plugin/auth/token":
			state := r.URL.Query().Get("state")
			fake.mu.Lock()
			account, ok := fake.accounts[state]
			fake.mu.Unlock()
			if !ok {
				_, _ = io.WriteString(w, `{"code":9999,"msg":"unknown state"}`)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0,
				"data": map[string]any{
					"accessToken":      account.accessToken,
					"refreshToken":     account.refreshToken,
					"tokenType":        "Bearer",
					"expiresIn":        fake.expiresIn,
					"refreshExpiresIn": 30 * 24 * 3600,
					"domain":           "www.workbuddy.cn",
					"sessionState":     state,
				},
			})
		case "/v2/plugin/account":
			uid := fake.uidFromToken(r.Header.Get("Authorization"))
			if uid == "" {
				_, _ = io.WriteString(w, `{"code":401,"msg":"unknown token"}`)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0,
				"data": map[string]any{
					"uid":          uid,
					"nickname":     "Nick " + strings.TrimPrefix(uid, "u-"),
					"type":         "personal",
					"enterpriseId": "ent-1",
				},
			})
		case "/v2/plugin/auth/token/refresh":
			refresh := r.Header.Get("X-Refresh-Token")
			fake.mu.Lock()
			isRevoked := fake.revokedRefresh[refresh]
			fake.mu.Unlock()
			if isRevoked {
				fake.refreshCalls.Add(1)
				w.WriteHeader(http.StatusUnauthorized)
				_, _ = io.WriteString(w, `{"code":12153,"msg":"12153:refresh token failed:idsvc token: invalid_grant: refresh token revoked (http 401)"}`)
				return
			}
			n := strings.TrimPrefix(strings.TrimPrefix(refresh, "rt-"), "")
			if n == "" || n == refresh {
				_, _ = io.WriteString(w, `{"code":401,"msg":"bad refresh token"}`)
				return
			}
			fake.refreshCalls.Add(1)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0,
				"data": map[string]any{
					"accessToken":      "at-" + n + "-r",
					"refreshToken":     "rt-" + n + "-r",
					"expiresIn":        2 * 24 * 3600,
					"refreshExpiresIn": 30 * 24 * 3600,
				},
			})
		case "/v2/plugin/auth/logout":
			fake.logoutCalls.Add(1)
			_, _ = io.WriteString(w, `{"code":0}`)
		case "/v2/billing/meter/daily-checkin":
			fake.checkinCalls.Add(1)
			fake.mu.Lock()
			fake.checkinUsers = append(fake.checkinUsers, r.Header.Get("X-User-Id"))
			fake.mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0,
				"data": map[string]any{"credit": 10, "daily_credit": 5, "streak_days": 3},
			})
		case "/billing/meter/get-user-resource-summary":
			fake.creditsCalls.Add(1)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0,
				"data": map[string]any{
					"Packages": []map[string]any{
						{"PackageCode": "p1", "CycleTotalCapacity": 1000, "CycleRemainCapacity": 800, "CycleUsedCapacity": 200},
					},
					"SubscriptionPackageName": "个人版",
				},
			})
		case "/billing/meter/get-user-resource-paid-packages":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0,
				"data": map[string]any{"Accounts": []any{}},
			})
		case "/billing/meter/get-user-resource-free-packages":
			future := time.Date(2099, 1, 2, 2, 0, 0, 0, time.UTC).UnixMilli()
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0,
				"data": map[string]any{"Accounts": []map[string]any{{
					"PackageCode":                "p-near",
					"PackageName":                "近到期",
					"Status":                     0,
					"CycleCapacityRemainPrecise": "120.5",
					"CapacityRemainPrecise":      "120.5",
					"CycleEndTime":               "2099-01-02 10:00:00",
					"DeductionEndTime":           future,
					"AccountAttributes":          []map[string]any{{"Key": "grantSource", "Value": "daily_checkin"}},
				}}},
			})
		case "/v2/billing/meter/checkin-activity-status":
			fake.checkinStatusCalls.Add(1)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0,
				"data": map[string]any{
					"active":            true,
					"today_checked_in":  true,
					"streak_days":       5,
					"daily_credit":      10,
					"today_credit":      5,
					"is_streak_day":     false,
					"next_streak_day":   7,
					"checkin_dates":     []string{"2026-12-27"},
					"total_credits":     50,
					"cumulative_days":   12,
					"milestones":        []map[string]any{{"days": 7, "type": "streak", "credit": 20, "claimed": false}},
					"tier_info":         map[string]any{"current": map[string]any{"daily_credit": 10, "max_credits": 20}},
					"activity_name":     "每日签到",
					"claim_button_text": "签到",
					"action_button":     "查看",
				},
			})
		case "/activity/growth/buddy/travel/status":
			fake.travelStatusCalls.Add(1)
			fake.mu.Lock()
			uid := r.Header.Get("X-User-Id")
			state := fake.travelStates[uid]
			if state == "" {
				state = "idle"
			}
			limited := fake.travelLimits[uid]
			fake.mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0,
				"data": map[string]any{
					"state": state, "daily_limit_reached": limited,
					"buddy_id": 1, "record_id": 2, "depart_at": 1798350000,
					"arrive_at": 1798360000, "server_now": 1798355000,
					"duration_hours": 2, "reward_credit": 8, "reward_type": "credit",
				},
			})
		case "/activity/growth/buddy/travel/config":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0,
				"data": map[string]any{"locations": []map[string]any{
					{"id": 2, "code": "mall", "name": "商场店铺", "sort": 2, "duration_hours_min": 1, "duration_hours_max": 4, "reward_credit_min": 5, "reward_credit_max": 10},
					{"id": 1, "code": "coffee", "name": "咖啡馆", "sort": 1, "duration_hours_min": 1, "duration_hours_max": 4, "reward_credit_min": 5, "reward_credit_max": 10},
				}},
			})
		case "/activity/growth/buddy/travel/depart":
			var body struct {
				LocationID int64 `json:"location_id"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			uid := r.Header.Get("X-User-Id")
			fake.travelDepartCalls.Add(1)
			fake.mu.Lock()
			fake.travelLocations = append(fake.travelLocations, body.LocationID)
			fake.travelStates[uid] = "traveling"
			fake.mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{"code": 0, "data": map[string]any{}})
		case "/activity/growth/buddy/travel/claim":
			fake.travelClaimCalls.Add(1)
			uid := r.Header.Get("X-User-Id")
			fake.mu.Lock()
			fake.travelStates[uid] = "idle"
			fake.travelLimits[uid] = true
			fake.mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{"code": 0, "data": map[string]any{"credit": 8}})
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(fake.server.Close)
	return fake
}

func (f *fakeWorkBuddyGateway) uidFromToken(auth string) string {
	token := strings.TrimPrefix(auth, "Bearer ")
	token = strings.TrimPrefix(token, "at-")
	token = strings.TrimSuffix(token, "-r")
	if token == "" {
		return ""
	}
	return "u-" + token
}

func workBuddyInstanceSpec(fake *fakeWorkBuddyGateway) store.InstanceSpec {
	return store.InstanceSpec{
		Name:   "wb",
		Preset: "workbuddy",
		Endpoints: []config.Endpoint{
			{Protocol: config.ProtocolOpenAI, BaseURL: fake.server.URL + "/v2"},
		},
		Models: []string{"hy4.1-flash"},
	}
}

func findInstanceKeys(t *testing.T, st *store.Store, srv *Server, name string) (string, []string) {
	t.Helper()
	instances, _, err := st.Topology(srv.box)
	if err != nil {
		t.Fatal(err)
	}
	for _, inst := range instances {
		if inst.Name == name {
			return inst.APIKey, inst.APIKeys
		}
	}
	t.Fatalf("instance %q not found in topology", name)
	return "", nil
}

func getWorkBuddyView(t *testing.T, baseURL string) workBuddyAuthView {
	t.Helper()
	resp := adminRequest(t, http.MethodGet, baseURL+"/workbuddy/login", "")
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		t.Fatalf("workbuddy status = %d %s", resp.StatusCode, body)
	}
	var view workBuddyAuthView
	if err := json.NewDecoder(resp.Body).Decode(&view); err != nil {
		t.Fatal(err)
	}
	return view
}

func waitWorkBuddyView(t *testing.T, baseURL string, ready func(workBuddyAuthView) bool) workBuddyAuthView {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		view := getWorkBuddyView(t, baseURL)
		if ready(view) {
			return view
		}
		if time.Now().After(deadline) {
			t.Fatalf("workbuddy view did not reach expected state: %+v", view)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestWorkBuddyInstanceCanBeCreatedWithoutAPIKey(t *testing.T) {
	t.Parallel()
	gw, st, _ := setup(t, nil, func(w http.ResponseWriter, r *http.Request) {}, []string{"up-1"})

	resp := adminRequest(t, http.MethodPost, gw.URL+"/admin/api/instances",
		`{"name":"wb","preset":"workbuddy","models":["hy4.1-flash"],"workbuddy_auto_checkin":true,"workbuddy_auto_travel":true}`)
	if resp.StatusCode != http.StatusCreated {
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		t.Fatalf("create workbuddy instance = %d %s", resp.StatusCode, body)
	}
	view := decodeInstance(t, resp)
	if view.Preset != "workbuddy" || view.WorkBuddy == nil || view.WorkBuddy.Status != "idle" {
		t.Fatalf("created view = %+v", view)
	}
	if !view.WorkBuddyAutoCheckin {
		t.Fatal("created instance did not keep workbuddy_auto_checkin")
	}
	if !view.WorkBuddyAutoTravel {
		t.Fatal("created instance did not keep workbuddy_auto_travel")
	}
	if len(view.WorkBuddy.Accounts) != 0 {
		t.Fatalf("accounts = %+v", view.WorkBuddy.Accounts)
	}
	if len(view.Endpoints) != 1 || view.Endpoints[0].BaseURL != "https://www.workbuddy.cn/v2" {
		t.Fatalf("endpoints = %+v", view.Endpoints)
	}

	records, err := st.ListInstanceRecords()
	if err != nil {
		t.Fatal(err)
	}
	var customID int64
	for _, rec := range records {
		if rec.Name == "test" {
			customID = rec.ID
		}
	}
	if customID == 0 {
		t.Fatal("seeded custom instance not found")
	}
	loginResp := adminRequest(t, http.MethodPost, gw.URL+"/admin/api/instances/"+itoa(customID)+"/workbuddy/login", "")
	defer loginResp.Body.Close()
	if loginResp.StatusCode != http.StatusBadRequest {
		t.Fatalf("login on a custom instance = %d", loginResp.StatusCode)
	}
}

func TestWorkBuddyLoginFlow(t *testing.T) {
	t.Parallel()
	fake := newFakeWorkBuddyGateway(t, 2*24*3600)
	gw, st, _, srv := setupConfigServer(t, nil, func(w http.ResponseWriter, r *http.Request) {}, []string{"up-1"}, nil)
	srv.workbuddy.httpClient = fake.server.Client()

	rec, err := st.CreateInstance(workBuddyInstanceSpec(fake))
	if err != nil {
		t.Fatal(err)
	}
	if err := srv.reloadTopology(); err != nil {
		t.Fatal(err)
	}
	base := gw.URL + "/admin/api/instances/" + itoa(rec.ID)

	resp := adminRequest(t, http.MethodPost, base+"/workbuddy/login", "")
	if resp.StatusCode != http.StatusAccepted {
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		t.Fatalf("login start = %d %s", resp.StatusCode, body)
	}
	var started struct {
		LoginID string `json:"login_id"`
		AuthURL string `json:"auth_url"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&started); err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if started.LoginID == "" || !strings.Contains(started.AuthURL, "state=st-1") {
		t.Fatalf("started = %+v", started)
	}
	parsedStart, err := url.Parse(started.AuthURL)
	if err != nil || parsedStart.Query().Get("ww_device_nonce") == "" {
		t.Fatalf("auth url has no ww_device_nonce: %q", started.AuthURL)
	}

	view := waitWorkBuddyView(t, base, func(v workBuddyAuthView) bool {
		return v.Status == "authenticated" && len(v.Accounts) == 1
	})
	if view.Accounts[0].UID != "u-1" || view.Accounts[0].Nickname != "Nick 1" {
		t.Fatalf("account view = %+v", view.Accounts[0])
	}
	if view.Accounts[0].DeviceID == "" {
		t.Fatal("logged-in account has no device fingerprint")
	}
	if _, keys := findInstanceKeys(t, st, srv, "wb"); len(keys) != 1 || keys[0] != "at-1" {
		t.Fatalf("topology keys after login = %v", keys)
	}

	refreshResp := adminRequest(t, http.MethodPost, base+"/workbuddy/refresh", "")
	if refreshResp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(refreshResp.Body)
		refreshResp.Body.Close()
		t.Fatalf("refresh = %d %s", refreshResp.StatusCode, body)
	}
	refreshResp.Body.Close()
	if fake.refreshCalls.Load() != 1 {
		t.Fatalf("refresh calls = %d", fake.refreshCalls.Load())
	}
	if _, keys := findInstanceKeys(t, st, srv, "wb"); len(keys) != 1 || keys[0] != "at-1-r" {
		t.Fatalf("topology keys after refresh = %v", keys)
	}

	logoutResp := adminRequest(t, http.MethodPost, base+"/workbuddy/logout", "")
	if logoutResp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(logoutResp.Body)
		logoutResp.Body.Close()
		t.Fatalf("logout = %d %s", logoutResp.StatusCode, body)
	}
	if err := json.NewDecoder(logoutResp.Body).Decode(&view); err != nil {
		t.Fatal(err)
	}
	logoutResp.Body.Close()
	if view.Status != "idle" || len(view.Accounts) != 0 {
		t.Fatalf("status after logout = %+v", view)
	}
	if fake.logoutCalls.Load() != 1 {
		t.Fatalf("logout calls = %d", fake.logoutCalls.Load())
	}
	if _, keys := findInstanceKeys(t, st, srv, "wb"); len(keys) != 0 {
		t.Fatalf("topology keys after logout = %v", keys)
	}
}

func TestWorkBuddyMultipleAccountsInOneInstance(t *testing.T) {
	t.Parallel()
	fake := newFakeWorkBuddyGateway(t, 2*24*3600)
	gw, st, _, srv := setupConfigServer(t, nil, func(w http.ResponseWriter, r *http.Request) {}, []string{"up-1"}, nil)
	srv.workbuddy.httpClient = fake.server.Client()

	rec, err := st.CreateInstance(workBuddyInstanceSpec(fake))
	if err != nil {
		t.Fatal(err)
	}
	if err := srv.reloadTopology(); err != nil {
		t.Fatal(err)
	}
	base := gw.URL + "/admin/api/instances/" + itoa(rec.ID)

	// Start two concurrent logins on the same instance and check that each
	// gets a distinct device fingerprint.
	var loginNonces []string
	for i := 0; i < 2; i++ {
		resp := adminRequest(t, http.MethodPost, base+"/workbuddy/login", "")
		if resp.StatusCode != http.StatusAccepted {
			body, _ := io.ReadAll(resp.Body)
			resp.Body.Close()
			t.Fatalf("login start %d = %d %s", i, resp.StatusCode, body)
		}
		var started struct {
			AuthURL string `json:"auth_url"`
		}
		if err := json.NewDecoder(resp.Body).Decode(&started); err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		parsed, err := url.Parse(started.AuthURL)
		if err != nil {
			t.Fatal(err)
		}
		nonce := parsed.Query().Get("ww_device_nonce")
		if nonce == "" {
			t.Fatalf("login %d auth url has no ww_device_nonce: %q", i, started.AuthURL)
		}
		loginNonces = append(loginNonces, nonce)
	}
	if loginNonces[0] == loginNonces[1] {
		t.Fatalf("logins share the same device nonce: %v", loginNonces)
	}

	view := waitWorkBuddyView(t, base, func(v workBuddyAuthView) bool {
		return len(v.Accounts) == 2 && len(v.Logins) == 0
	})
	seen := map[string]bool{}
	deviceIDs := map[string]bool{}
	for _, account := range view.Accounts {
		seen[account.UID] = true
		if account.DeviceID == "" {
			t.Fatalf("account %s has no device fingerprint", account.UID)
		}
		deviceIDs[account.DeviceID] = true
	}
	if !seen["u-1"] || !seen["u-2"] {
		t.Fatalf("accounts = %+v", view.Accounts)
	}
	if len(deviceIDs) != 2 {
		t.Fatalf("accounts share a device fingerprint: %+v", view.Accounts)
	}
	fake.mu.Lock()
	deviceHeaders := append([]string(nil), fake.deviceIDs...)
	fake.mu.Unlock()
	if len(deviceHeaders) != 2 || deviceHeaders[0] == "" || deviceHeaders[0] == deviceHeaders[1] {
		t.Fatalf("auth state device id headers = %v", deviceHeaders)
	}
	_, keys := findInstanceKeys(t, st, srv, "wb")
	if len(keys) != 2 {
		t.Fatalf("topology keys = %v", keys)
	}
	if !((keys[0] == "at-1" && keys[1] == "at-2") || (keys[0] == "at-2" && keys[1] == "at-1")) {
		t.Fatalf("topology keys = %v", keys)
	}

	// Log out one account and keep the other.
	logoutResp := adminRequest(t, http.MethodDelete, base+"/workbuddy/accounts/u-1", "")
	if logoutResp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(logoutResp.Body)
		logoutResp.Body.Close()
		t.Fatalf("logout one account = %d %s", logoutResp.StatusCode, body)
	}
	if err := json.NewDecoder(logoutResp.Body).Decode(&view); err != nil {
		t.Fatal(err)
	}
	logoutResp.Body.Close()
	if len(view.Accounts) != 1 || view.Accounts[0].UID != "u-2" {
		t.Fatalf("accounts after removing one = %+v", view.Accounts)
	}
	_, keys = findInstanceKeys(t, st, srv, "wb")
	if len(keys) != 1 || keys[0] != "at-2" {
		t.Fatalf("topology keys after removing one = %v", keys)
	}

	// Log out all remaining accounts.
	logoutAll := adminRequest(t, http.MethodPost, base+"/workbuddy/logout", "")
	if logoutAll.StatusCode != http.StatusOK {
		t.Fatalf("logout all = %d", logoutAll.StatusCode)
	}
	logoutAll.Body.Close()
	if _, keys := findInstanceKeys(t, st, srv, "wb"); len(keys) != 0 {
		t.Fatalf("topology keys after logout all = %v", keys)
	}
}

func TestWorkBuddyBackgroundRefresh(t *testing.T) {
	t.Parallel()
	fake := newFakeWorkBuddyGateway(t, 3600)
	_, st, _, srv := setupConfigServer(t, nil, func(w http.ResponseWriter, r *http.Request) {}, []string{"up-1"}, nil)
	srv.workbuddy.httpClient = fake.server.Client()

	rec, err := st.CreateInstance(workBuddyInstanceSpec(fake))
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	accounts := []workbuddy.StoredAuth{
		workbuddy.NewStoredAuth(&workbuddy.Token{
			AccessToken: "at-1", RefreshToken: "rt-1", ExpiresIn: 3600, RefreshExpiresIn: 30 * 24 * 3600,
		}, &workbuddy.Account{UID: "u-1"}, now),
		workbuddy.NewStoredAuth(&workbuddy.Token{
			AccessToken: "at-2", RefreshToken: "rt-2", ExpiresIn: 3600, RefreshExpiresIn: 30 * 24 * 3600,
		}, &workbuddy.Account{UID: "u-2"}, now),
	}
	if err := srv.saveWorkBuddyAccounts(*rec, accounts); err != nil {
		t.Fatal(err)
	}
	srv.refreshWorkBuddyOnce(context.Background())
	if fake.refreshCalls.Load() != 2 {
		t.Fatalf("refresh calls = %d", fake.refreshCalls.Load())
	}
	_, keys := findInstanceKeys(t, st, srv, "wb")
	if len(keys) != 2 {
		t.Fatalf("topology keys after background refresh = %v", keys)
	}
	for _, key := range keys {
		if key != "at-1-r" && key != "at-2-r" {
			t.Fatalf("unexpected refreshed key %q (keys=%v)", key, keys)
		}
	}
}

func TestWorkBuddyAutoCheckin(t *testing.T) {
	t.Parallel()
	fake := newFakeWorkBuddyGateway(t, 2*24*3600)
	gw, st, _, srv := setupConfigServer(t, nil, func(w http.ResponseWriter, r *http.Request) {}, []string{"up-1"}, nil)
	srv.workbuddy.httpClient = fake.server.Client()

	spec := workBuddyInstanceSpec(fake)
	spec.WorkBuddyAutoCheckin = true
	rec, err := st.CreateInstance(spec)
	if err != nil {
		t.Fatal(err)
	}
	if err := srv.reloadTopology(); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	accounts := []workbuddy.StoredAuth{
		workbuddy.NewStoredAuth(&workbuddy.Token{
			AccessToken: "at-1", RefreshToken: "rt-1", ExpiresIn: 2 * 24 * 3600, RefreshExpiresIn: 30 * 24 * 3600,
		}, &workbuddy.Account{UID: "u-1"}, now),
		workbuddy.NewStoredAuth(&workbuddy.Token{
			AccessToken: "at-2", RefreshToken: "rt-2", ExpiresIn: 2 * 24 * 3600, RefreshExpiresIn: 30 * 24 * 3600,
		}, &workbuddy.Account{UID: "u-2"}, now),
	}
	if err := srv.saveWorkBuddyAccounts(*rec, accounts); err != nil {
		t.Fatal(err)
	}
	srv.checkinWorkBuddyOnce(context.Background())
	if fake.checkinCalls.Load() != 2 {
		t.Fatalf("check-in calls = %d, want 2", fake.checkinCalls.Load())
	}
	fake.mu.Lock()
	users := append([]string(nil), fake.checkinUsers...)
	fake.mu.Unlock()
	if len(users) != 2 || users[0] == users[1] {
		t.Fatalf("check-in users = %v", users)
	}
	view := getWorkBuddyView(t, gw.URL+"/admin/api/instances/"+itoa(rec.ID))
	today := workBuddyCheckinDay(now)
	if len(view.Accounts) != 2 {
		t.Fatalf("accounts = %+v", view.Accounts)
	}
	for _, account := range view.Accounts {
		if account.LastCheckinDate != today || account.LastCheckinStatus != "claimed" {
			t.Fatalf("account after check-in = %+v", account)
		}
	}
	// A second pass on the same day must not call the upstream again.
	srv.checkinWorkBuddyOnce(context.Background())
	if fake.checkinCalls.Load() != 2 {
		t.Fatalf("check-in calls after second pass = %d, want 2", fake.checkinCalls.Load())
	}
}

func TestWorkBuddyCredits(t *testing.T) {
	t.Parallel()
	fake := newFakeWorkBuddyGateway(t, 2*24*3600)
	gw, st, _, srv := setupConfigServer(t, nil, func(w http.ResponseWriter, r *http.Request) {}, []string{"up-1"}, nil)
	srv.workbuddy.httpClient = fake.server.Client()

	rec, err := st.CreateInstance(workBuddyInstanceSpec(fake))
	if err != nil {
		t.Fatal(err)
	}
	if err := srv.reloadTopology(); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	accounts := []workbuddy.StoredAuth{
		workbuddy.NewStoredAuth(&workbuddy.Token{
			AccessToken: "at-1", RefreshToken: "rt-1", ExpiresIn: 2 * 24 * 3600, RefreshExpiresIn: 30 * 24 * 3600,
		}, &workbuddy.Account{UID: "u-1"}, now),
		workbuddy.NewStoredAuth(&workbuddy.Token{
			AccessToken: "at-2", RefreshToken: "rt-2", ExpiresIn: 2 * 24 * 3600, RefreshExpiresIn: 30 * 24 * 3600,
		}, &workbuddy.Account{UID: "u-2"}, now),
	}
	if err := srv.saveWorkBuddyAccounts(*rec, accounts); err != nil {
		t.Fatal(err)
	}
	srv.refreshWorkBuddyCreditsInstance(context.Background(), rec.ID)
	if fake.creditsCalls.Load() != 2 {
		t.Fatalf("credits calls = %d, want 2", fake.creditsCalls.Load())
	}
	view := getWorkBuddyView(t, gw.URL+"/admin/api/instances/"+itoa(rec.ID))
	if len(view.Accounts) != 2 {
		t.Fatalf("accounts = %+v", view.Accounts)
	}
	for _, account := range view.Accounts {
		if account.Credits == nil || account.Credits.Total != 1000 ||
			account.Credits.Remaining != 800 || account.Credits.Used != 200 ||
			account.Credits.Plan != "个人版" {
			t.Fatalf("account credits = %+v", account.Credits)
		}
		if account.Credits.EarliestExpiry == "" || len(account.Credits.ExpiringPackages) != 1 {
			t.Fatalf("account expiring packages = %+v", account.Credits)
		}
		pkg := account.Credits.ExpiringPackages[0]
		if pkg.PackageCode != "p-near" || pkg.Remaining < 120.4 || pkg.Remaining > 120.6 || pkg.GrantSource != "daily_checkin" {
			t.Fatalf("nearest expiring package = %+v", pkg)
		}
	}
}

func TestWorkBuddyCheckinStatus(t *testing.T) {
	t.Parallel()
	fake := newFakeWorkBuddyGateway(t, 2*24*3600)
	gw, st, _, srv := setupConfigServer(t, nil, func(w http.ResponseWriter, r *http.Request) {}, []string{"up-1"}, nil)
	srv.workbuddy.httpClient = fake.server.Client()

	rec, err := st.CreateInstance(workBuddyInstanceSpec(fake))
	if err != nil {
		t.Fatal(err)
	}
	if err := srv.reloadTopology(); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	accounts := []workbuddy.StoredAuth{
		workbuddy.NewStoredAuth(&workbuddy.Token{
			AccessToken: "at-1", RefreshToken: "rt-1", ExpiresIn: 2 * 24 * 3600, RefreshExpiresIn: 30 * 24 * 3600,
		}, &workbuddy.Account{UID: "u-1"}, now),
		workbuddy.NewStoredAuth(&workbuddy.Token{
			AccessToken: "at-2", RefreshToken: "rt-2", ExpiresIn: 2 * 24 * 3600, RefreshExpiresIn: 30 * 24 * 3600,
		}, &workbuddy.Account{UID: "u-2"}, now),
	}
	if err := srv.saveWorkBuddyAccounts(*rec, accounts); err != nil {
		t.Fatal(err)
	}
	srv.refreshWorkBuddyCheckinStatusInstance(context.Background(), rec.ID)
	if fake.checkinStatusCalls.Load() != 2 {
		t.Fatalf("check-in status calls = %d, want 2", fake.checkinStatusCalls.Load())
	}
	view := getWorkBuddyView(t, gw.URL+"/admin/api/instances/"+itoa(rec.ID))
	if len(view.Accounts) != 2 {
		t.Fatalf("accounts = %+v", view.Accounts)
	}
	for _, account := range view.Accounts {
		status := account.CheckinStatus
		if status == nil || !status.Active || !status.TodayCheckedIn || status.StreakDays != 5 ||
			status.DailyCredit != 10 || status.TodayCredit != 5 || status.CumulativeDays != 12 ||
			status.NextStreakDay != 7 || len(status.Milestones) != 1 ||
			status.TierInfo == nil || status.TierInfo.Current.DailyCredit != 10 ||
			!strings.Contains(string(status.ActivityName), "每日签到") {
			t.Fatalf("account check-in status = %+v", status)
		}
	}
}

func TestWorkBuddyPresetModelsUsesAccountToken(t *testing.T) {
	t.Parallel()
	var (
		mu                         sync.Mutex
		gotAuth, gotUID, gotDomain string
	)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v2/enterprises/personal/models" {
			http.NotFound(w, r)
			return
		}
		mu.Lock()
		gotAuth = r.Header.Get("Authorization")
		gotUID = r.Header.Get("X-User-Id")
		gotDomain = r.Header.Get("X-Domain")
		mu.Unlock()
		_, _ = io.WriteString(w, `{"code":0,"data":{"models":[
			{"id":"hy4.1-flash","name":"Hy4.1 flash","tags":["badge:限时免费:#FF0000"]},
			{"id":"glm-5.3-flash","name":"GLM-5.3-Flash"},
			{"id":"hunyuan-image-alpha","tags":["text-to-image"]},
			{"id":"disabled-model","disabled":true}
		]}}`)
	}))
	defer upstream.Close()

	gw, st, _, srv := setupConfigServer(t, nil, func(w http.ResponseWriter, r *http.Request) {}, []string{"up-1"}, nil)
	srv.workbuddy.httpClient = upstream.Client()
	rec, err := st.CreateInstance(store.InstanceSpec{
		Name:   "wb",
		Preset: "workbuddy",
		Endpoints: []config.Endpoint{
			{Protocol: config.ProtocolOpenAI, BaseURL: upstream.URL + "/v2"},
		},
		Models: []string{"hy4.1-flash", "glm-5.3-flash"},
	})
	if err != nil {
		t.Fatal(err)
	}
	accounts := []workbuddy.StoredAuth{
		workbuddy.NewStoredAuth(&workbuddy.Token{
			AccessToken: "at-1", RefreshToken: "rt-1", ExpiresIn: 3600, Domain: "www.workbuddy.cn",
		}, &workbuddy.Account{UID: "u-1"}, time.Now()),
	}
	if err := srv.saveWorkBuddyAccounts(*rec, accounts); err != nil {
		t.Fatal(err)
	}

	resp := adminRequest(t, http.MethodPost, gw.URL+"/admin/api/preset-models",
		`{"preset":"workbuddy","instance_id":`+itoa(rec.ID)+`}`)
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		t.Fatalf("preset models = %d %s", resp.StatusCode, body)
	}
	var view presetModelsView
	if err := json.NewDecoder(resp.Body).Decode(&view); err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	mu.Lock()
	auth, uid, domain := gotAuth, gotUID, gotDomain
	mu.Unlock()
	if auth != "Bearer at-1" || uid != "u-1" || domain != "www.workbuddy.cn" {
		t.Fatalf("model list headers = auth %q uid %q domain %q", auth, uid, domain)
	}
	if len(view.Models) != 2 || view.Models[0].ID != "hy4.1-flash" || view.Models[1].ID != "glm-5.3-flash" {
		t.Fatalf("preset models = %+v", view.Models)
	}
	if len(view.Suggested) != 0 {
		t.Fatalf("preset suggestions = %v, want empty", view.Suggested)
	}

	// Without a saved instance the endpoint falls back to the preset suggestion
	// list with a warning instead of failing.
	resp = adminRequest(t, http.MethodPost, gw.URL+"/admin/api/preset-models", `{"preset":"workbuddy"}`)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("unsaved preset models = %d", resp.StatusCode)
	}
	if err := json.NewDecoder(resp.Body).Decode(&view); err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if len(view.Models) != 0 || !strings.Contains(view.Warning, "保存接入点并登录 WorkBuddy") {
		t.Fatalf("unsaved fallback = %+v", view)
	}
}

func TestWorkBuddyAutoTravel(t *testing.T) {
	t.Parallel()
	fake := newFakeWorkBuddyGateway(t, 2*24*3600)
	gw, st, _, srv := setupConfigServer(t, nil, func(w http.ResponseWriter, r *http.Request) {}, []string{"up-1"}, nil)
	srv.workbuddy.httpClient = fake.server.Client()

	spec := workBuddyInstanceSpec(fake)
	spec.WorkBuddyAutoTravel = true
	rec, err := st.CreateInstance(spec)
	if err != nil {
		t.Fatal(err)
	}
	if err := srv.reloadTopology(); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	accounts := []workbuddy.StoredAuth{
		workbuddy.NewStoredAuth(&workbuddy.Token{
			AccessToken: "at-1", RefreshToken: "rt-1", ExpiresIn: 2 * 24 * 3600, RefreshExpiresIn: 30 * 24 * 3600,
		}, &workbuddy.Account{UID: "u-1"}, now),
		workbuddy.NewStoredAuth(&workbuddy.Token{
			AccessToken: "at-2", RefreshToken: "rt-2", ExpiresIn: 2 * 24 * 3600, RefreshExpiresIn: 30 * 24 * 3600,
		}, &workbuddy.Account{UID: "u-2"}, now),
	}
	if err := srv.saveWorkBuddyAccounts(*rec, accounts); err != nil {
		t.Fatal(err)
	}
	srv.autoTravelWorkBuddyInstance(context.Background(), rec.ID)
	if fake.travelDepartCalls.Load() != 2 {
		t.Fatalf("depart calls = %d, want 2", fake.travelDepartCalls.Load())
	}
	fake.mu.Lock()
	locations := append([]int64(nil), fake.travelLocations...)
	fake.mu.Unlock()
	if len(locations) != 2 || locations[0] != 1 || locations[1] != 1 {
		t.Fatalf("depart locations = %v, want [1 1]", locations)
	}
	view := getWorkBuddyView(t, gw.URL+"/admin/api/instances/"+itoa(rec.ID))
	if len(view.Accounts) != 2 {
		t.Fatalf("accounts = %+v", view.Accounts)
	}
	for _, account := range view.Accounts {
		if account.TravelStatus == nil || account.TravelStatus.State != "traveling" {
			t.Fatalf("travel status after depart = %+v", account.TravelStatus)
		}
	}
	// While traveling nothing else is dispatched.
	srv.autoTravelWorkBuddyInstance(context.Background(), rec.ID)
	if fake.travelDepartCalls.Load() != 2 {
		t.Fatalf("depart calls while traveling = %d, want 2", fake.travelDepartCalls.Load())
	}
	// Arrived cats are claimed; the daily limit then blocks more trips today.
	fake.mu.Lock()
	fake.travelStates["u-1"] = "arrived"
	fake.travelStates["u-2"] = "arrived"
	fake.mu.Unlock()
	srv.autoTravelWorkBuddyInstance(context.Background(), rec.ID)
	if fake.travelClaimCalls.Load() != 2 {
		t.Fatalf("claim calls = %d, want 2", fake.travelClaimCalls.Load())
	}
	if fake.travelDepartCalls.Load() != 2 {
		t.Fatalf("depart calls after claim = %d, want 2", fake.travelDepartCalls.Load())
	}
	view = getWorkBuddyView(t, gw.URL+"/admin/api/instances/"+itoa(rec.ID))
	for _, account := range view.Accounts {
		status := account.TravelStatus
		if status == nil || status.State != "idle" || !status.DailyLimitReached {
			t.Fatalf("travel status after claim = %+v", status)
		}
	}
}

func TestWorkBuddyPerAccountProxyUpdateAndLogin(t *testing.T) {
	t.Parallel()
	fake := newFakeWorkBuddyGateway(t, 2*24*3600)
	gw, st, _, srv := setupConfigServer(t, nil, func(w http.ResponseWriter, r *http.Request) {}, []string{"up-1"}, nil)
	srv.workbuddy.httpClient = fake.server.Client()

	rec, err := st.CreateInstance(workBuddyInstanceSpec(fake))
	if err != nil {
		t.Fatal(err)
	}
	if err := srv.reloadTopology(); err != nil {
		t.Fatal(err)
	}

	now := time.Now()
	accounts := []workbuddy.StoredAuth{
		workbuddy.NewStoredAuth(&workbuddy.Token{
			AccessToken: "at-1", RefreshToken: "rt-1", ExpiresIn: 2 * 24 * 3600, RefreshExpiresIn: 30 * 24 * 3600,
		}, &workbuddy.Account{UID: "u-1", Nickname: "One"}, now),
	}
	if err := srv.saveWorkBuddyAccounts(*rec, accounts); err != nil {
		t.Fatal(err)
	}

	// Set per-account proxy with credentials; API view must mask password.
	proxyURL := (&url.URL{
		Scheme: "http",
		User:   url.UserPassword("alice", proxyTestPassword()),
		Host:   "127.0.0.1:7901",
	}).String()
	resp := adminRequest(t, http.MethodPut,
		gw.URL+"/admin/api/instances/"+itoa(rec.ID)+"/workbuddy/accounts/u-1/proxy",
		fmt.Sprintf(`{"proxy_url":%q}`, proxyURL))
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		t.Fatalf("set account proxy status = %d body=%s", resp.StatusCode, body)
	}
	var view workBuddyAuthView
	if err := json.NewDecoder(resp.Body).Decode(&view); err != nil {
		t.Fatal(err)
	}
	if len(view.Accounts) != 1 || view.Accounts[0].ProxyURL != "http://alice:****@127.0.0.1:7901" || !view.Accounts[0].ProxyHasAuth {
		t.Fatalf("account proxy view = %+v", view.Accounts)
	}

	// Invalid scheme is rejected with 400.
	badResp := adminRequest(t, http.MethodPut,
		gw.URL+"/admin/api/instances/"+itoa(rec.ID)+"/workbuddy/accounts/u-1/proxy",
		`{"proxy_url":"ftp://127.0.0.1:21"}`)
	badResp.Body.Close()
	if badResp.StatusCode != http.StatusBadRequest {
		t.Fatalf("bad proxy status = %d, want 400", badResp.StatusCode)
	}

	// Clear account proxy.
	clearResp := adminRequest(t, http.MethodPut,
		gw.URL+"/admin/api/instances/"+itoa(rec.ID)+"/workbuddy/accounts/u-1/proxy",
		`{"proxy_url":""}`)
	defer clearResp.Body.Close()
	if clearResp.StatusCode != http.StatusOK {
		t.Fatalf("clear proxy status = %d", clearResp.StatusCode)
	}
	var cleared workBuddyAuthView
	if err := json.NewDecoder(clearResp.Body).Decode(&cleared); err != nil {
		t.Fatal(err)
	}
	if cleared.Accounts[0].ProxyURL != "" || cleared.Accounts[0].ProxyHasAuth {
		t.Fatalf("cleared proxy view = %+v", cleared.Accounts[0])
	}

	// Starting login with invalid proxy returns 400.
	badLogin := adminRequest(t, http.MethodPost,
		gw.URL+"/admin/api/instances/"+itoa(rec.ID)+"/workbuddy/login",
		`{"proxy_url":"ftp://127.0.0.1:21"}`)
	badLogin.Body.Close()
	if badLogin.StatusCode != http.StatusBadRequest {
		t.Fatalf("bad login proxy status = %d, want 400", badLogin.StatusCode)
	}
}

func TestWorkBuddyUnauthorizedMarksSessionDeadAndSkipsBackground(t *testing.T) {
	t.Parallel()
	fake := newFakeWorkBuddyGateway(t, 2*24*3600)
	fake.mu.Lock()
	fake.revokedRefresh["rt-1"] = true
	fake.mu.Unlock()

	gw, st, _, srv := setupConfigServer(t, nil, func(w http.ResponseWriter, r *http.Request) {}, []string{"up-1"}, nil)
	srv.workbuddy.httpClient = fake.server.Client()

	spec := workBuddyInstanceSpec(fake)
	spec.WorkBuddyAutoCheckin = true
	spec.WorkBuddyAutoTravel = true
	rec, err := st.CreateInstance(spec)
	if err != nil {
		t.Fatal(err)
	}
	if err := srv.reloadTopology(); err != nil {
		t.Fatal(err)
	}

	now := time.Now()
	accounts := []workbuddy.StoredAuth{
		workbuddy.NewStoredAuth(&workbuddy.Token{
			AccessToken: "at-1", RefreshToken: "rt-1", ExpiresIn: 2 * 24 * 3600, RefreshExpiresIn: 30 * 24 * 3600,
		}, &workbuddy.Account{UID: "u-1"}, now),
		workbuddy.NewStoredAuth(&workbuddy.Token{
			AccessToken: "at-2", RefreshToken: "rt-2", ExpiresIn: 2 * 24 * 3600, RefreshExpiresIn: 30 * 24 * 3600,
		}, &workbuddy.Account{UID: "u-2"}, now),
	}
	if err := srv.saveWorkBuddyAccounts(*rec, accounts); err != nil {
		t.Fatal(err)
	}

	// Simulate 401 on u-1: refresh returns 12153 revoked -> u-1 marked SessionDead.
	srv.verifyWorkBuddyAccountUnauthorized(context.Background(), rec.ID, "u-1", "HTTP 401")

	view := getWorkBuddyView(t, gw.URL+"/admin/api/instances/"+itoa(rec.ID))
	if len(view.Accounts) != 2 {
		t.Fatalf("accounts = %+v", view.Accounts)
	}
	if !view.Accounts[0].SessionDead || view.Accounts[0].SessionDeadReason == "" {
		t.Fatalf("u-1 should be marked session_dead: %+v", view.Accounts[0])
	}
	if view.Accounts[1].SessionDead {
		t.Fatalf("u-2 should remain active: %+v", view.Accounts[1])
	}

	// Background tasks must skip u-1 and only call upstream for u-2.
	srv.checkinWorkBuddyInstance(context.Background(), rec.ID)
	srv.autoTravelWorkBuddyInstance(context.Background(), rec.ID)
	srv.refreshWorkBuddyCheckinStatusInstance(context.Background(), rec.ID)
	srv.refreshWorkBuddyCreditsInstance(context.Background(), rec.ID)

	if fake.checkinCalls.Load() != 1 {
		t.Fatalf("checkin calls = %d, want 1 (only u-2)", fake.checkinCalls.Load())
	}
	if fake.checkinStatusCalls.Load() != 1 {
		t.Fatalf("checkin status calls = %d, want 1 (only u-2)", fake.checkinStatusCalls.Load())
	}
	if fake.creditsCalls.Load() != 1 {
		t.Fatalf("credits calls = %d, want 1 (only u-2)", fake.creditsCalls.Load())
	}
	if fake.travelStatusCalls.Load() != 2 {
		// 1 initial status + 1 post-depart refresh for u-2 only.
		t.Fatalf("travel status calls = %d, want 2 (only u-2)", fake.travelStatusCalls.Load())
	}
}

func TestWorkBuddyScopedTransportIsolatesPerProxyAndAccount(t *testing.T) {
	t.Parallel()
	tr := newWorkBuddyScopedTransport()
	defer tr.closeIdleConnections()

	p1, err := url.Parse("http://127.0.0.1:7901")
	if err != nil {
		t.Fatal(err)
	}
	p2, err := url.Parse("http://127.0.0.1:7902")
	if err != nil {
		t.Fatal(err)
	}

	tA1 := tr.transportFor(p1, "u-1")
	tA2 := tr.transportFor(p1, "u-1")
	tB := tr.transportFor(p2, "u-2")
	tC := tr.transportFor(p1, "u-2")
	tDirect1 := tr.transportFor(nil, "u-1")
	tDirect2 := tr.transportFor(nil, "u-2")

	if tA1 != tA2 {
		t.Fatal("same (proxy, account) should reuse its transport")
	}
	if tA1 == tB || tA1 == tC || tB == tC {
		t.Fatal("distinct proxies or accounts must not share an HTTP/2 transport")
	}
	if tDirect1 == tDirect2 {
		t.Fatal("distinct direct accounts must not share an HTTP/2 transport")
	}
}

func TestWorkBuddyDeviceTokenAdminEndpointsAndLoginHeader(t *testing.T) {
	t.Parallel()
	fake := newFakeWorkBuddyGateway(t, 3600)
	gw, st, _, srv := setupConfigServer(t, nil, func(w http.ResponseWriter, r *http.Request) {}, []string{"up-1"}, nil)

	rec, err := st.CreateInstance(workBuddyInstanceSpec(fake))
	if err != nil {
		t.Fatal(err)
	}
	if err := srv.reloadTopology(); err != nil {
		t.Fatal(err)
	}
	base := fmt.Sprintf("%s/admin/api/instances/%d/workbuddy", gw.URL, rec.ID)

	feederKey := os.Getenv("WORKBUDDY_TEST_FEEDER_KEY")
	if feederKey == "" {
		feederKey = "fixture-feeder-key-" + t.Name()
	}
	rawTok := os.Getenv("WORKBUDDY_TEST_DEVICE_TOKEN")
	if rawTok == "" {
		rawTok = "v3:fixture-" + t.Name()
	}
	accountTok := os.Getenv("WORKBUDDY_TEST_DEVICE_TOKEN_ACCOUNT")
	if accountTok == "" {
		accountTok = "v3:fixture-account-" + t.Name()
	}

	// 1. Save encrypted config (Feeder API key must never be echoed back).
	resp := adminRequest(t, http.MethodPut, base+"/device-token/config",
		fmt.Sprintf(`{"sdk_enabled":false,"client_platform":"macos","feeder_url":"https://feeder.example.com","feeder_api_key":%q,"feeder_interval_secs":90,"allow_private_feeder":false}`, feederKey))
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("put config = %d %s", resp.StatusCode, body)
	}
	if strings.Contains(string(body), feederKey) {
		t.Fatalf("config response leaked feeder_api_key: %s", body)
	}
	var stView workbuddy.DeviceTokenStatusView
	if err := json.Unmarshal(body, &stView); err != nil {
		t.Fatal(err)
	}
	if !stView.Config.FeederHasKey || stView.Config.EffectivePlatform != "macos" || stView.Config.FeederIntervalSecs != 90 {
		t.Fatalf("unexpected config view: %+v", stView.Config)
	}

	// Verify encrypted at rest in SQLite.
	storedRec, err := st.GetInstanceRecord(rec.ID)
	if err != nil {
		t.Fatal(err)
	}
	if storedRec.EncryptedWorkBuddyDeviceToken == "" || strings.Contains(storedRec.EncryptedWorkBuddyDeviceToken, feederKey) {
		t.Fatalf("device token config not encrypted at rest: %q", storedRec.EncryptedWorkBuddyDeviceToken)
	}

	// 2. Push global X-Device-Token and verify redacted response.
	resp = adminRequest(t, http.MethodPut, base+"/device-token",
		fmt.Sprintf(`{"token":%q,"ttl_seconds":600}`, rawTok))
	body, _ = io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("push global = %d %s", resp.StatusCode, body)
	}
	if strings.Contains(string(body), rawTok) {
		t.Fatalf("push response leaked raw token: %s", body)
	}
	if err := json.Unmarshal(body, &stView); err != nil {
		t.Fatal(err)
	}
	if !stView.Ready || stView.Mode != "push_global" || stView.TokenLen != len(rawTok) {
		t.Fatalf("unexpected status after push: %+v", stView)
	}

	// 3. Start login and verify X-Device-Token was sent to /v2/plugin/auth/state.
	resp = adminRequest(t, http.MethodPost, base+"/login", `{}`)
	body, _ = io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusAccepted {
		t.Fatalf("start login = %d %s", resp.StatusCode, body)
	}
	view := waitWorkBuddyView(t, fmt.Sprintf("%s/admin/api/instances/%d", gw.URL, rec.ID), func(v workBuddyAuthView) bool {
		return v.Status == "authenticated" && len(v.Accounts) == 1
	})
	fake.mu.Lock()
	gotLoginTokens := append([]string(nil), fake.deviceTokens...)
	fake.mu.Unlock()
	if len(gotLoginTokens) == 0 || gotLoginTokens[0] != rawTok {
		t.Fatalf("login auth/state X-Device-Token = %v, want [%q]", gotLoginTokens, rawTok)
	}

	// 4. Bind per-account profile and push per-account token.
	uid := view.Accounts[0].UID
	resp = adminRequest(t, http.MethodPut, base+"/accounts/"+uid+"/device-token-profile", `{"profile":"prof-1"}`)
	body, _ = io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("set profile = %d %s", resp.StatusCode, body)
	}
	resp = adminRequest(t, http.MethodPut, base+"/accounts/"+uid+"/device-token",
		fmt.Sprintf(`{"token":%q,"ttl_seconds":600}`, accountTok))
	body, _ = io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("push account token = %d %s", resp.StatusCode, body)
	}
	if tok, src := srv.deviceTokens.ResolveDeviceToken("wb", uid, "prof-1"); tok != accountTok || src != "push_account" {
		t.Fatalf("resolve per-account = (%q, %q)", tok, src)
	}

	// 5. Clear all pushed tokens.
	resp = adminRequest(t, http.MethodDelete, base+"/device-token?all=1", "")
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("clear all = %d", resp.StatusCode)
	}
	if tok, _ := srv.deviceTokens.ResolveDeviceToken("wb", uid, ""); tok != "" {
		t.Fatalf("expected cleared token, got %q", tok)
	}

	// 6. Generate dedicated per-instance Push Token and verify narrow-scope auth.
	resp = adminRequest(t, http.MethodPut, base+"/device-token/config", `{"generate_push_token":true}`)
	body, _ = io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("generate push token = %d %s", resp.StatusCode, body)
	}
	var cfgResp struct {
		workbuddy.DeviceTokenStatusView
		GeneratedPushToken string `json:"generated_push_token"`
	}
	if err := json.Unmarshal(body, &cfgResp); err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(cfgResp.GeneratedPushToken, "wbt_") || !cfgResp.Config.HasPushToken {
		t.Fatalf("unexpected generated push token response: %+v", cfgResp)
	}
	pushSecret := cfgResp.GeneratedPushToken

	// GET status must never echo the push token plaintext.
	resp = adminRequest(t, http.MethodGet, base+"/device-token", "")
	body, _ = io.ReadAll(resp.Body)
	resp.Body.Close()
	if strings.Contains(string(body), pushSecret) {
		t.Fatalf("GET device-token leaked push token plaintext")
	}

	// Unauthenticated (no admin cookie) PUT with Push Token succeeds and adopts platform hint.
	pushReq, err := http.NewRequest(http.MethodPut, base+"/device-token",
		strings.NewReader(`{"token":"v3:remote-native-mac#0#abc","ttl_seconds":600,"platform":"macos"}`))
	if err != nil {
		t.Fatal(err)
	}
	pushReq.Header.Set("Content-Type", "application/json")
	pushReq.Header.Set("Authorization", "Bearer "+pushSecret)
	resp, err = http.DefaultClient.Do(pushReq)
	if err != nil {
		t.Fatal(err)
	}
	body, _ = io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("push with push_token = %d %s", resp.StatusCode, body)
	}
	if plat := srv.deviceTokens.ResolveClientPlatform("wb"); plat != "macos" {
		t.Fatalf("effective platform = %q, want macos from pushed token hint", plat)
	}

	// Push token MUST NOT grant access to any other admin endpoint.
	for _, tc := range []struct {
		method string
		url    string
	}{
		{http.MethodGet, base + "/device-token"},
		{http.MethodDelete, base + "/device-token"},
		{http.MethodGet, gw.URL + "/admin/api/instances"},
	} {
		req, _ := http.NewRequest(tc.method, tc.url, nil)
		req.Header.Set("Authorization", "Bearer "+pushSecret)
		r2, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		r2.Body.Close()
		if r2.StatusCode != http.StatusUnauthorized {
			t.Fatalf("push token unexpectedly allowed %s %s: status %d", tc.method, tc.url, r2.StatusCode)
		}
	}

	// Clearing push token revokes it immediately.
	resp = adminRequest(t, http.MethodPut, base+"/device-token/config", `{"clear_push_token":true}`)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("clear push token = %d", resp.StatusCode)
	}
	revokedReq, _ := http.NewRequest(http.MethodPut, base+"/device-token",
		strings.NewReader(`{"token":"v3:after-revoke#0#1","ttl_seconds":600}`))
	revokedReq.Header.Set("Content-Type", "application/json")
	revokedReq.Header.Set("Authorization", "Bearer "+pushSecret)
	resp, err = http.DefaultClient.Do(revokedReq)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("revoked push token status = %d, want 401", resp.StatusCode)
	}
}
