package server

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/pw/llmgw/internal/atomcode"
)

func newTestToken(t *testing.T) string {
	t.Helper()
	buf := make([]byte, 16)
	if _, err := rand.Read(buf); err != nil {
		t.Fatalf("generate test token: %v", err)
	}
	return hex.EncodeToString(buf)
}

func TestAtomCodeNeedsRefresh(t *testing.T) {
	t.Parallel()

	now := time.Unix(1_700_000_000, 0)
	rt := newTestToken(t)
	cases := []struct {
		name string
		acct atomcode.Account
		want bool
	}{
		{
			name: "missing_refresh_token",
			acct: atomcode.Account{UID: "u1", Status: "active", ExpiresAt: now.Unix() + 60},
			want: false,
		},
		{
			name: "expired_status",
			acct: atomcode.Account{UID: "u1", RefreshToken: rt, Status: "expired", ExpiresAt: now.Unix() + 60},
			want: false,
		},
		{
			name: "zero_expires_at",
			acct: atomcode.Account{UID: "u1", RefreshToken: rt, Status: "active", ExpiresAt: 0},
			want: true,
		},
		{
			name: "far_from_expiry",
			acct: atomcode.Account{UID: "u1", RefreshToken: rt, Status: "active", ExpiresAt: now.Add(atomCodeRefreshLead + time.Second).Unix()},
			want: false,
		},
		{
			name: "at_refresh_lead",
			acct: atomcode.Account{UID: "u1", RefreshToken: rt, Status: "active", ExpiresAt: now.Add(atomCodeRefreshLead).Unix()},
			want: true,
		},
		{
			name: "inside_refresh_lead",
			acct: atomcode.Account{UID: "u1", RefreshToken: rt, Status: "active", ExpiresAt: now.Add(time.Minute).Unix()},
			want: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := atomCodeNeedsRefresh(tc.acct, now); got != tc.want {
				t.Fatalf("atomCodeNeedsRefresh(%+v) = %v, want %v", tc.acct, got, tc.want)
			}
		})
	}
}

func TestRefreshAtomCodeAccountAndOnce(t *testing.T) {
	t.Parallel()

	freshAT, freshRT := newTestToken(t), newTestToken(t)
	soonAT, soonRT := newTestToken(t), newTestToken(t)
	noExpAT, noExpRT := newTestToken(t), newTestToken(t)
	expAT, expRT := newTestToken(t), newTestToken(t)
	newAT, newRT := newTestToken(t), newTestToken(t)
	newNoExpAT, newNoExpRT := newTestToken(t), newTestToken(t)

	var refreshCalls atomic.Int64
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/oauth/refresh":
			refreshCalls.Add(1)
			var body struct {
				RefreshToken string `json:"refresh_token"`
			}
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				http.Error(w, "invalid json", http.StatusBadRequest)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			// Intentionally omit expires_in for noExpRT to verify fallback TTL.
			if body.RefreshToken == noExpRT {
				_ = json.NewEncoder(w).Encode(map[string]any{
					"access_token":  newNoExpAT,
					"refresh_token": newNoExpRT,
				})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"access_token":  newAT,
				"refresh_token": newRT,
				"expires_in":    3600,
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer upstream.Close()

	gw, _, _, srv := setupConfigServer(t, nil, func(w http.ResponseWriter, r *http.Request) {}, []string{"up-1"}, nil)
	srv.atomCodeHTTP = upstream.Client()
	srv.atomCodePlatformURL = upstream.URL
	srv.atomCodeCodingPlanURL = upstream.URL

	createResp := adminRequest(t, http.MethodPost, gw.URL+"/admin/api/instances",
		`{"name":"atom-pool","preset":"atomcode","models":["GLM-5"]}`)
	defer createResp.Body.Close()
	if createResp.StatusCode != http.StatusCreated {
		body, _ := io.ReadAll(createResp.Body)
		t.Fatalf("create atomcode instance failed: %d %s", createResp.StatusCode, body)
	}
	var created instanceView
	if err := json.NewDecoder(createResp.Body).Decode(&created); err != nil {
		t.Fatalf("decode created instance: %v", err)
	}

	now := time.Now()
	pool := atomcode.AccountPool{
		Accounts: []atomcode.Account{
			{UID: "fresh", AccessToken: freshAT, RefreshToken: freshRT, Status: "active", ExpiresAt: now.Add(2 * time.Hour).Unix()},
			{UID: "soon", AccessToken: soonAT, RefreshToken: soonRT, Status: "active", ExpiresAt: now.Add(5 * time.Minute).Unix()},
			{UID: "no-exp", AccessToken: noExpAT, RefreshToken: noExpRT, Status: "active", ExpiresAt: 0},
			{UID: "expired", AccessToken: expAT, RefreshToken: expRT, Status: "expired", ExpiresAt: now.Add(time.Minute).Unix()},
		},
	}
	if err := srv.saveAtomCodePool(created.ID, pool); err != nil {
		t.Fatalf("saveAtomCodePool: %v", err)
	}

	// force=false must skip a healthy account without calling upstream.
	if code, err := srv.refreshAtomCodeAccount(context.Background(), created.ID, "fresh", false); err != nil || code != http.StatusOK {
		t.Fatalf("refresh fresh (force=false) got code=%d err=%v, want 200 nil", code, err)
	}
	if got := refreshCalls.Load(); got != 0 {
		t.Fatalf("expected 0 refresh calls for fresh account, got %d", got)
	}

	// refreshAtomCodeOnce should only refresh "soon" and "no-exp".
	srv.refreshAtomCodeOnce(context.Background())
	if got := refreshCalls.Load(); got != 2 {
		t.Fatalf("expected 2 refresh calls from refreshAtomCodeOnce, got %d", got)
	}

	rec, err := srv.store.GetInstanceRecord(created.ID)
	if err != nil {
		t.Fatalf("GetInstanceRecord: %v", err)
	}
	updated, err := srv.loadAtomCodePool(*rec)
	if err != nil {
		t.Fatalf("loadAtomCodePool: %v", err)
	}
	if acct := updated.Find("fresh"); acct == nil || acct.AccessToken != freshAT {
		t.Fatalf("fresh account should be untouched, got %+v", acct)
	}
	if acct := updated.Find("soon"); acct == nil || acct.AccessToken != newAT || acct.ExpiresAt <= now.Unix() {
		t.Fatalf("soon account should be refreshed, got %+v", acct)
	}
	if acct := updated.Find("no-exp"); acct == nil || acct.AccessToken != newNoExpAT || acct.ExpiresAt < now.Add(atomCodeDefaultTokenTTL-time.Minute).Unix() {
		t.Fatalf("no-exp account should receive fallback ExpiresAt, got %+v", acct)
	}
	if acct := updated.Find("expired"); acct == nil || acct.AccessToken != expAT {
		t.Fatalf("expired account should be skipped, got %+v", acct)
	}

	// A second tick immediately after must not re-refresh the previously ExpiresAt==0 account.
	srv.refreshAtomCodeOnce(context.Background())
	if got := refreshCalls.Load(); got != 2 {
		t.Fatalf("expected no additional refresh calls on second tick, got %d", got)
	}
}

func TestAdminTestSavedAtomCodeInstanceUsesAccountPool(t *testing.T) {
	t.Parallel()

	var authHeader string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/coding-plan/status-v2":
			authHeader = r.Header.Get("Authorization")
			_, _ = w.Write([]byte(`{"plan":{"plan_name":"Lite"}}`))
		case "/coding-plan/models-v2":
			_, _ = w.Write([]byte(`[{"display_model_name":"deepseek-flash","plan_available":true},{"display_model_name":"glm5.3-flash","plan_available":true}]`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer upstream.Close()

	gw, _, _, srv := setupConfigServer(t, nil, func(w http.ResponseWriter, r *http.Request) {}, []string{"up-1"}, nil)
	srv.atomCodeHTTP = upstream.Client()
	srv.atomCodePlatformURL = upstream.URL
	srv.atomCodeCodingPlanURL = upstream.URL

	createResp := adminRequest(t, http.MethodPost, gw.URL+"/admin/api/instances",
		`{"name":"atom-test","preset":"atomcode","models":["deepseek-flash"]}`)
	defer createResp.Body.Close()
	if createResp.StatusCode != http.StatusCreated {
		body, _ := io.ReadAll(createResp.Body)
		t.Fatalf("create atomcode instance failed: %d %s", createResp.StatusCode, body)
	}
	var created instanceView
	if err := json.NewDecoder(createResp.Body).Decode(&created); err != nil {
		t.Fatalf("decode created instance: %v", err)
	}

	// Without any logged-in account, error must guide the user to account login, not API Key.
	noAcctResp := adminRequest(t, http.MethodPost, gw.URL+"/admin/api/instances/"+itoa(created.ID)+"/test", "")
	defer noAcctResp.Body.Close()
	var noAcctResult instanceTestResponse
	if err := json.NewDecoder(noAcctResp.Body).Decode(&noAcctResult); err != nil {
		t.Fatalf("decode no-account test response: %v", err)
	}
	if noAcctResult.OK || len(noAcctResult.Endpoints) != 1 || noAcctResult.Endpoints[0].Status != "auth_error" {
		t.Fatalf("unexpected no-account test result: %+v", noAcctResult)
	}

	// With an active pool account, test should authenticate with the account Bearer token.
	validAT, validRT := newTestToken(t), newTestToken(t)
	pool := atomcode.AccountPool{
		Accounts: []atomcode.Account{
			{UID: "u-1", Email: "tester@example.com", AccessToken: validAT, RefreshToken: validRT, Status: "active"},
		},
	}
	if err := srv.saveAtomCodePool(created.ID, pool); err != nil {
		t.Fatalf("saveAtomCodePool: %v", err)
	}

	okResp := adminRequest(t, http.MethodPost, gw.URL+"/admin/api/instances/"+itoa(created.ID)+"/test", "")
	defer okResp.Body.Close()
	var okResult instanceTestResponse
	if err := json.NewDecoder(okResp.Body).Decode(&okResult); err != nil {
		t.Fatalf("decode test response: %v", err)
	}
	if !okResult.OK || len(okResult.Endpoints) != 1 || okResult.Endpoints[0].Status != "ok" || okResult.Endpoints[0].ModelCount != 2 {
		t.Fatalf("unexpected test result: %+v", okResult)
	}
	if authHeader != "Bearer "+validAT {
		t.Fatalf("expected Authorization header Bearer %s, got %q", validAT, authHeader)
	}
}
