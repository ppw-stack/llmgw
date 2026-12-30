package server

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/pw/llmgw/internal/atomcode"
)

func TestAtomCodeNeedsRefresh(t *testing.T) {
	t.Parallel()

	now := time.Unix(1_700_000_000, 0)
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
			acct: atomcode.Account{UID: "u1", RefreshToken: "rt", Status: "expired", ExpiresAt: now.Unix() + 60},
			want: false,
		},
		{
			name: "zero_expires_at",
			acct: atomcode.Account{UID: "u1", RefreshToken: "rt", Status: "active", ExpiresAt: 0},
			want: true,
		},
		{
			name: "far_from_expiry",
			acct: atomcode.Account{UID: "u1", RefreshToken: "rt", Status: "active", ExpiresAt: now.Add(atomCodeRefreshLead + time.Second).Unix()},
			want: false,
		},
		{
			name: "at_refresh_lead",
			acct: atomcode.Account{UID: "u1", RefreshToken: "rt", Status: "active", ExpiresAt: now.Add(atomCodeRefreshLead).Unix()},
			want: true,
		},
		{
			name: "inside_refresh_lead",
			acct: atomcode.Account{UID: "u1", RefreshToken: "rt", Status: "active", ExpiresAt: now.Add(time.Minute).Unix()},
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

	var refreshCalls atomic.Int64
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/oauth/refresh":
			refreshCalls.Add(1)
			var body struct {
				RefreshToken string `json:"refresh_token"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			w.Header().Set("Content-Type", "application/json")
			// Intentionally omit expires_in for rt-no-exp to verify fallback TTL.
			if body.RefreshToken == "rt-no-exp" {
				_, _ = w.Write([]byte(`{"access_token":"at-new-no-exp","refresh_token":"rt-new-no-exp"}`))
				return
			}
			_, _ = w.Write([]byte(`{"access_token":"at-new","refresh_token":"rt-new","expires_in":3600}`))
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
			{UID: "fresh", AccessToken: "at-fresh", RefreshToken: "rt-fresh", Status: "active", ExpiresAt: now.Add(2 * time.Hour).Unix()},
			{UID: "soon", AccessToken: "at-soon", RefreshToken: "rt-soon", Status: "active", ExpiresAt: now.Add(5 * time.Minute).Unix()},
			{UID: "no-exp", AccessToken: "at-no-exp", RefreshToken: "rt-no-exp", Status: "active", ExpiresAt: 0},
			{UID: "expired", AccessToken: "at-exp", RefreshToken: "rt-exp", Status: "expired", ExpiresAt: now.Add(time.Minute).Unix()},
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
	if acct := updated.Find("fresh"); acct == nil || acct.AccessToken != "at-fresh" {
		t.Fatalf("fresh account should be untouched, got %+v", acct)
	}
	if acct := updated.Find("soon"); acct == nil || acct.AccessToken != "at-new" || acct.ExpiresAt <= now.Unix() {
		t.Fatalf("soon account should be refreshed, got %+v", acct)
	}
	if acct := updated.Find("no-exp"); acct == nil || acct.AccessToken != "at-new-no-exp" || acct.ExpiresAt < now.Add(atomCodeDefaultTokenTTL-time.Minute).Unix() {
		t.Fatalf("no-exp account should receive fallback ExpiresAt, got %+v", acct)
	}
	if acct := updated.Find("expired"); acct == nil || acct.AccessToken != "at-exp" {
		t.Fatalf("expired account should be skipped, got %+v", acct)
	}

	// A second tick immediately after must not re-refresh the previously ExpiresAt==0 account.
	srv.refreshAtomCodeOnce(context.Background())
	if got := refreshCalls.Load(); got != 2 {
		t.Fatalf("expected no additional refresh calls on second tick, got %d", got)
	}
}
