package server

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sync/atomic"
	"testing"
	"time"
)

// createMiniMaxCodeInstance creates a minimax-code instance through the admin
// API and returns its id.
func createMiniMaxCodeInstance(t *testing.T, baseURL, presetID string) int64 {
	t.Helper()
	key := testAPIKey("TEST_MINIMAX_CODE_API_KEY", "minimax-code")
	resp := adminRequest(t, http.MethodPost, baseURL+"/admin/api/instances",
		`{"name":"mm","api_key":"`+key+`","preset":"`+presetID+`","models":["MiniMax-M4"],"minimax_code_auto_checkin":true}`)
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusCreated {
		body, _ := io.ReadAll(resp.Body)
		t.Fatalf("create = %d %s", resp.StatusCode, body)
	}
	var view instanceView
	if err := json.NewDecoder(resp.Body).Decode(&view); err != nil {
		t.Fatal(err)
	}
	return view.ID
}

func pointMiniMaxCodeAt(t *testing.T, srv *Server, fake *fakeMiniMaxCodeServer) {
	t.Helper()
	base, _ := url.Parse(fake.URL)
	srv.miniMaxCodeHTTP = fake.Client()
	srv.miniMaxCodeResolveURL = func(raw string) string {
		in, err := url.Parse(raw)
		if err != nil {
			return raw
		}
		in.Scheme = base.Scheme
		in.Host = base.Host
		return in.String()
	}
}

func TestMiniMaxCodeManualCheckin(t *testing.T) {
	t.Parallel()
	fake := newFakeMiniMaxCodeServer(t, 1, 5)
	gw, st, _, srv := setupConfigServer(t, nil, func(w http.ResponseWriter, r *http.Request) {}, []string{"up-1"}, nil)
	pointMiniMaxCodeAt(t, srv, fake)
	id := createMiniMaxCodeInstance(t, gw.URL, "minimax-code")

	resp := adminRequest(t, http.MethodPost, gw.URL+"/admin/api/instances/"+itoa(id)+"/minimax-code/checkin", "")
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		t.Fatalf("checkin = %d %s", resp.StatusCode, body)
	}
	var payload struct {
		Outcome string `json:"outcome"`
		Credit  int64  `json:"credit"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&payload); err != nil {
		t.Fatal(err)
	}
	if payload.Outcome != "claimed" || payload.Credit != 5 {
		t.Fatalf("payload = %+v", payload)
	}
	got, err := st.GetInstanceRecord(id)
	if err != nil {
		t.Fatal(err)
	}
	if got.MiniMaxCodeLastCheckinDate.IsZero() {
		t.Fatal("last check-in date was not recorded")
	}
}

func TestMiniMaxCodeAutoCheckin(t *testing.T) {
	t.Parallel()
	fake := newFakeMiniMaxCodeServer(t, 1, 5)
	gw, st, _, srv := setupConfigServer(t, nil, func(w http.ResponseWriter, r *http.Request) {}, []string{"up-1"}, nil)
	pointMiniMaxCodeAt(t, srv, fake)
	id := createMiniMaxCodeInstance(t, gw.URL, "minimax-code")

	srv.checkinMiniMaxCodeOnce(context.Background())
	got, err := st.GetInstanceRecord(id)
	if err != nil {
		t.Fatal(err)
	}
	if got.MiniMaxCodeLastCheckinDate.IsZero() {
		t.Fatal("auto check-in did not record the date")
	}
	// A second run on the same day skips the instance.
	before := fake.claimCalls
	srv.checkinMiniMaxCodeOnce(context.Background())
	if fake.claimCalls != before {
		t.Fatalf("check-in ran twice in one day: claims = %d", fake.claimCalls)
	}
}

func TestMiniMaxCodeAutoCheckinRejectedOnOtherPresets(t *testing.T) {
	t.Parallel()
	gw, _, _ := setup(t, nil, func(w http.ResponseWriter, r *http.Request) {}, []string{"k"})
	key := testAPIKey("TEST_OPENCODE_API_KEY", "opencode")
	resp := adminRequest(t, http.MethodPost, gw.URL+"/admin/api/instances",
		`{"name":"go","api_key":"`+key+`","preset":"opencode-go","models":["glm-5.3"],"minimax_code_auto_checkin":true}`)
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest {
		body, _ := io.ReadAll(resp.Body)
		t.Fatalf("create = %d %s", resp.StatusCode, body)
	}
}

func TestMiniMaxCodeKeylessCreateAndOAuthFlow(t *testing.T) {
	t.Parallel()
	var refreshCalls atomic.Int32
	var deadRefresh atomic.Bool
	fakeOAuth := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/oauth2/device/code":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"device_code":      "dev-abc",
				"user_code":        "CODE-1234",
				"verification_uri": "https://account.minimax.cn/device",
				"expires_in":       60,
				"interval":         1,
			})
		case "/oauth2/token":
			_ = r.ParseForm()
			if r.Form.Get("grant_type") == "refresh_token" {
				if deadRefresh.Load() {
					w.WriteHeader(http.StatusBadRequest)
					_ = json.NewEncoder(w).Encode(map[string]any{"error": "invalid_grant"})
					return
				}
				n := refreshCalls.Add(1)
				_ = json.NewEncoder(w).Encode(map[string]any{
					"access_token":  "refreshed-token-" + itoa(int64(n)),
					"refresh_token": "ref-new-" + itoa(int64(n)),
					"expires_in":    3600,
				})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"access_token":  "oauth-access-1",
				"refresh_token": "oauth-refresh-1",
				"expires_in":    3600,
			})
		case "/v1/api/user/info":
			_, _ = io.WriteString(w, `{"data":{"userInfo":{"realUserID":"u-42","name":"Alice","email":"alice@example.com"}}}`)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer fakeOAuth.Close()

	gw, st, _, srv := setupConfigServer(t, nil, func(w http.ResponseWriter, r *http.Request) {}, []string{"up-1"}, nil)
	base, _ := url.Parse(fakeOAuth.URL)
	srv.miniMaxCodeHTTP = fakeOAuth.Client()
	srv.miniMaxCodeResolveURL = func(raw string) string {
		in, err := url.Parse(raw)
		if err != nil {
			return raw
		}
		in.Scheme = base.Scheme
		in.Host = base.Host
		return in.String()
	}

	// Create without api_key: must succeed for minimax-code.
	createResp := adminRequest(t, http.MethodPost, gw.URL+"/admin/api/instances",
		`{"name":"mm-oauth","preset":"minimax-code","models":["MiniMax-M4"]}`)
	defer createResp.Body.Close()
	if createResp.StatusCode != http.StatusCreated {
		body, _ := io.ReadAll(createResp.Body)
		t.Fatalf("keyless create = %d %s", createResp.StatusCode, body)
	}
	var view instanceView
	if err := json.NewDecoder(createResp.Body).Decode(&view); err != nil {
		t.Fatal(err)
	}
	if view.MiniMaxCode == nil || view.MiniMaxCode.Status != "logged_out" {
		t.Fatalf("initial auth view = %+v", view.MiniMaxCode)
	}

	// Start device login.
	loginResp := adminRequest(t, http.MethodPost, gw.URL+"/admin/api/instances/"+itoa(view.ID)+"/minimax-code/login", "")
	defer loginResp.Body.Close()
	if loginResp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(loginResp.Body)
		t.Fatalf("start login = %d %s", loginResp.StatusCode, body)
	}
	var authView miniMaxCodeAuthView
	if err := json.NewDecoder(loginResp.Body).Decode(&authView); err != nil {
		t.Fatal(err)
	}
	if authView.Status != "pending" || len(authView.Logins) != 1 || authView.Logins[0].UserCode != "CODE-1234" {
		t.Fatalf("pending auth view = %+v", authView)
	}

	// Wait for background poll to finish and save encrypted auth.
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		rec, err := st.GetInstanceRecord(view.ID)
		if err == nil && rec.EncryptedMiniMaxCodeAuth != "" {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	rec, err := st.GetInstanceRecord(view.ID)
	if err != nil || rec.EncryptedMiniMaxCodeAuth == "" {
		t.Fatalf("OAuth auth was not persisted")
	}

	// Manual refresh succeeds.
	refResp := adminRequest(t, http.MethodPost, gw.URL+"/admin/api/instances/"+itoa(view.ID)+"/minimax-code/refresh", "")
	defer refResp.Body.Close()
	if refResp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(refResp.Body)
		t.Fatalf("refresh = %d %s", refResp.StatusCode, body)
	}
	if refreshCalls.Load() != 1 {
		t.Fatalf("refresh calls = %d, want 1", refreshCalls.Load())
	}

	// invalid_grant marks session expired.
	deadRefresh.Store(true)
	deadResp := adminRequest(t, http.MethodPost, gw.URL+"/admin/api/instances/"+itoa(view.ID)+"/minimax-code/refresh", "")
	defer deadResp.Body.Close()
	if deadResp.StatusCode != http.StatusBadGateway {
		t.Fatalf("expired refresh status = %d, want 502", deadResp.StatusCode)
	}
	rec, err = st.GetInstanceRecord(view.ID)
	if err != nil {
		t.Fatalf("get instance record after invalid_grant: %v", err)
	}
	if got := srv.miniMaxCodeAuthView(*rec); got.Status != "expired" {
		t.Fatalf("status after invalid_grant = %q, want expired", got.Status)
	}

	// Logout clears stored auth.
	outResp := adminRequest(t, http.MethodPost, gw.URL+"/admin/api/instances/"+itoa(view.ID)+"/minimax-code/logout", "")
	defer outResp.Body.Close()
	if outResp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(outResp.Body)
		t.Fatalf("logout = %d %s", outResp.StatusCode, body)
	}
	rec, err = st.GetInstanceRecord(view.ID)
	if err != nil {
		t.Fatalf("get instance record after logout: %v", err)
	}
	if rec.EncryptedMiniMaxCodeAuth != "" {
		t.Fatalf("auth not cleared on logout")
	}
}

func TestMiniMaxCodeMultiAccountPool(t *testing.T) {
	t.Parallel()
	var loginSeq atomic.Int32
	fakeOAuth := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/oauth2/device/code":
			n := loginSeq.Add(1)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"device_code":      "dev-" + itoa(int64(n)),
				"user_code":        "CODE-" + itoa(int64(n)),
				"verification_uri": "https://account.minimax.cn/device",
				"expires_in":       60,
				"interval":         1,
			})
		case "/oauth2/token":
			_ = r.ParseForm()
			dev := r.Form.Get("device_code")
			suffix := "1"
			if dev == "dev-2" {
				suffix = "2"
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"access_token":  "tok-" + suffix,
				"refresh_token": "ref-" + suffix,
				"expires_in":    3600,
			})
		case "/v1/api/user/info":
			auth := r.Header.Get("Authorization")
			if auth == "Bearer tok-2" {
				_, _ = io.WriteString(w, `{"data":{"userInfo":{"realUserID":"u-2","name":"Bob"}}}`)
			} else {
				_, _ = io.WriteString(w, `{"data":{"userInfo":{"realUserID":"u-1","name":"Alice"}}}`)
			}
		case "/v1/api/user/workspace":
			w.WriteHeader(http.StatusNotFound)
		case "/v1/api/user/membership":
			w.WriteHeader(http.StatusNotFound)
		case "/minimax-cloud/api/v1/credit/details":
			_, _ = io.WriteString(w, `{"data":{"total_count":0,"details":[]}}`)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer fakeOAuth.Close()

	gw, st, _, srv := setupConfigServer(t, nil, func(w http.ResponseWriter, r *http.Request) {}, []string{"up-1"}, nil)
	base, _ := url.Parse(fakeOAuth.URL)
	srv.miniMaxCodeHTTP = fakeOAuth.Client()
	srv.miniMaxCodeResolveURL = func(raw string) string {
		in, err := url.Parse(raw)
		if err != nil {
			return raw
		}
		in.Scheme = base.Scheme
		in.Host = base.Host
		return in.String()
	}

	createResp := adminRequest(t, http.MethodPost, gw.URL+"/admin/api/instances",
		`{"name":"mm-pool","preset":"minimax-code","models":["MiniMax-M4"]}`)
	defer createResp.Body.Close()
	if createResp.StatusCode != http.StatusCreated {
		body, _ := io.ReadAll(createResp.Body)
		t.Fatalf("create = %d %s", createResp.StatusCode, body)
	}
	var view instanceView
	if err := json.NewDecoder(createResp.Body).Decode(&view); err != nil {
		t.Fatal(err)
	}

	// Start two concurrent logins.
	r1 := adminRequest(t, http.MethodPost, gw.URL+"/admin/api/instances/"+itoa(view.ID)+"/minimax-code/login", "")
	r1.Body.Close()
	r2 := adminRequest(t, http.MethodPost, gw.URL+"/admin/api/instances/"+itoa(view.ID)+"/minimax-code/login", "")
	defer r2.Body.Close()
	var av miniMaxCodeAuthView
	if err := json.NewDecoder(r2.Body).Decode(&av); err != nil {
		t.Fatal(err)
	}
	if len(av.Logins) != 2 {
		t.Fatalf("expected 2 concurrent pending logins, got %d", len(av.Logins))
	}

	// Wait for both accounts to persist.
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		rec, err := st.GetInstanceRecord(view.ID)
		if err == nil {
			accts, _ := srv.decryptMiniMaxCodeAccounts(*rec)
			if len(accts) == 2 {
				break
			}
		}
		time.Sleep(50 * time.Millisecond)
	}
	rec, _ := st.GetInstanceRecord(view.ID)
	accts, _ := srv.decryptMiniMaxCodeAccounts(*rec)
	if len(accts) != 2 {
		t.Fatalf("expected 2 persisted accounts, got %d", len(accts))
	}

	// Set proxy for u-1 only.
	pxResp := adminRequest(t, http.MethodPut, gw.URL+"/admin/api/instances/"+itoa(view.ID)+"/minimax-code/accounts/u-1/proxy",
		`{"proxy_url":"http://127.0.0.1:7890"}`)
	defer pxResp.Body.Close()
	if pxResp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(pxResp.Body)
		t.Fatalf("set proxy = %d %s", pxResp.StatusCode, body)
	}

	// Delete u-1 and keep u-2.
	delResp := adminRequest(t, http.MethodDelete, gw.URL+"/admin/api/instances/"+itoa(view.ID)+"/minimax-code/accounts/u-1", "")
	defer delResp.Body.Close()
	if delResp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(delResp.Body)
		t.Fatalf("delete u-1 = %d %s", delResp.StatusCode, body)
	}
	var after miniMaxCodeAuthView
	if err := json.NewDecoder(delResp.Body).Decode(&after); err != nil {
		t.Fatal(err)
	}
	if len(after.Accounts) != 1 || after.Accounts[0].ID != "u-2" {
		t.Fatalf("after remove = %+v", after.Accounts)
	}
}

// fakeMiniMaxCodeServer answers the account API endpoints used by check-in.
type fakeMiniMaxCodeServer struct {
	*httptest.Server
	claimCalls int
}

func newFakeMiniMaxCodeServer(t *testing.T, claimResult, points int64) *fakeMiniMaxCodeServer {
	t.Helper()
	f := &fakeMiniMaxCodeServer{}
	f.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/v1/api/user/info":
			_, _ = io.WriteString(w, `{"data":{"userInfo":{"realUserID":"u-1"}}}`)
		case "/minimax-cloud/api/v1/signin/status":
			_, _ = io.WriteString(w, `{"data":{"days":[
				{"day_no":1,"status":3},{"day_no":2,"status":3},{"day_no":3,"status":3},
				{"day_no":4,"status":3},{"day_no":5,"status":3},{"day_no":6,"status":3},
				{"day_no":7,"is_today":true,"status":2,"points":5}]}}`)
		case "/minimax-cloud/api/v1/signin/claim":
			f.claimCalls++
			_, _ = io.WriteString(w, `{"data":{"claim_result":`+itoa(claimResult)+`,"points":`+itoa(points)+`}}`)
		default:
			t.Errorf("unexpected path %q", r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(f.Server.Close)
	return f
}
