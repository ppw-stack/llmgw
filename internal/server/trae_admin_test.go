package server

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
	"time"

	"github.com/pw/llmgw/internal/quota"
	"github.com/pw/llmgw/internal/trae"
)

func TestTraeManualCallbackLogin(t *testing.T) {
	t.Parallel()
	authUpstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == trae.DeviceExchangePath || r.URL.Path == trae.CloudIDEExchangePath {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"Result":{"Token":"exchanged-tok","RefreshToken":"rt-1","TokenExpireAt":1900000000,"UserID":"u-99","ScreenName":"TraeTester"}}`))
			return
		}
		http.NotFound(w, r)
	}))
	defer authUpstream.Close()

	gw, _, _, srv := setupConfigServer(t, nil, func(w http.ResponseWriter, r *http.Request) {}, []string{"up-1"}, nil)
	srv.traeHTTP = authUpstream.Client()
	site := trae.DefaultSite()
	site.AuthHost = authUpstream.URL
	srv.traeSite = &site

	createResp := adminRequest(t, http.MethodPost, gw.URL+"/admin/api/instances",
		`{"name":"trae-pool","preset":"trae-cn","models":["GLM-5.2"]}`)
	defer createResp.Body.Close()
	if createResp.StatusCode != http.StatusCreated {
		body, _ := io.ReadAll(createResp.Body)
		t.Fatalf("create trae instance failed: %d %s", createResp.StatusCode, body)
	}
	var created instanceView
	if err := json.NewDecoder(createResp.Body).Decode(&created); err != nil {
		t.Fatalf("decode created instance: %v", err)
	}

	// Submitting callback before starting login must return 409.
	conflictResp := adminRequest(t, http.MethodPost, gw.URL+"/admin/api/instances/"+itoa(created.ID)+"/trae/callback",
		`{"callback_url":"http://127.0.0.1:43210/authorize?userJwt=%7B%7D"}`)
	defer conflictResp.Body.Close()
	if conflictResp.StatusCode != http.StatusConflict {
		body, _ := io.ReadAll(conflictResp.Body)
		t.Fatalf("expected 409 without pending login, got %d %s", conflictResp.StatusCode, body)
	}

	// Start login session.
	loginResp := adminRequest(t, http.MethodPost, gw.URL+"/admin/api/instances/"+itoa(created.ID)+"/trae/login", `{}`)
	defer loginResp.Body.Close()
	if loginResp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(loginResp.Body)
		t.Fatalf("start login failed: %d %s", loginResp.StatusCode, body)
	}
	var loginView traeAuthView
	if err := json.NewDecoder(loginResp.Body).Decode(&loginView); err != nil {
		t.Fatalf("decode login view: %v", err)
	}
	if loginView.Status != "pending" || loginView.AuthURL == "" {
		t.Fatalf("unexpected login view: %+v", loginView)
	}

	// Submitting an invalid callback URL returns 400 and keeps pending state.
	badCBResp := adminRequest(t, http.MethodPost, gw.URL+"/admin/api/instances/"+itoa(created.ID)+"/trae/callback",
		`{"callback_url":"http://127.0.0.1:43210/authorize?foo=bar"}`)
	defer badCBResp.Body.Close()
	if badCBResp.StatusCode != http.StatusBadRequest {
		body, _ := io.ReadAll(badCBResp.Body)
		t.Fatalf("expected 400 for invalid callback url, got %d %s", badCBResp.StatusCode, body)
	}

	// Submit valid pasted callback URL.
	q := url.Values{}
	q.Set("userJwt", `{"Token":"initial-tok","RefreshToken":"rt-1","TokenExpireAt":1800000000}`)
	q.Set("userInfo", `{"UserID":"u-99","ScreenName":"TraeTester"}`)
	pastedURL := "http://127.0.0.1:43210/authorize?" + q.Encode()
	payload, _ := json.Marshal(map[string]string{"callback_url": pastedURL})
	cbResp := adminRequest(t, http.MethodPost, gw.URL+"/admin/api/instances/"+itoa(created.ID)+"/trae/callback", string(payload))
	defer cbResp.Body.Close()
	if cbResp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(cbResp.Body)
		t.Fatalf("manual callback failed: %d %s", cbResp.StatusCode, body)
	}
	var view traeAuthView
	if err := json.NewDecoder(cbResp.Body).Decode(&view); err != nil {
		t.Fatalf("decode callback view: %v", err)
	}
	if view.Status != "signed_in" || len(view.Accounts) != 1 || view.Accounts[0].UID != "u-99" {
		t.Fatalf("unexpected view after callback: %+v", view)
	}
}

func TestSaveTraePoolInvalidatesQuotaCache(t *testing.T) {
	t.Parallel()

	creditsUpstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != trae.CreditsUsagePath {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"code":0,"user_entitlement_pack_list":[{"entitlement_base_info":{"quota":{"credits_limit":100}},"usage":{"credits_amount":100}}]}`))
	}))
	defer creditsUpstream.Close()

	base, err := url.Parse(creditsUpstream.URL)
	if err != nil {
		t.Fatal(err)
	}
	client := &quota.Client{
		HTTP: creditsUpstream.Client(),
		ResolveURL: func(raw string) string {
			in, parseErr := url.Parse(raw)
			if parseErr != nil {
				return raw
			}
			in.Scheme = base.Scheme
			in.Host = base.Host
			return in.String()
		},
	}

	gw, _, _, srv := setupConfigServer(t, nil, func(w http.ResponseWriter, r *http.Request) {}, []string{"up-1"}, nil)
	srv.quota = quota.NewServiceWithClient(client, time.Minute)

	createResp := adminRequest(t, http.MethodPost, gw.URL+"/admin/api/instances",
		`{"name":"trae-cache","preset":"trae-cn","models":["GLM-5.2"]}`)
	defer createResp.Body.Close()
	if createResp.StatusCode != http.StatusCreated {
		body, _ := io.ReadAll(createResp.Body)
		t.Fatalf("create trae instance failed: %d %s", createResp.StatusCode, body)
	}
	var created instanceView
	if err := json.NewDecoder(createResp.Body).Decode(&created); err != nil {
		t.Fatalf("decode created instance: %v", err)
	}

	// Seed an exhausted cached report for the instance.
	report := srv.quota.Report(context.Background(), quota.Target{
		ID:       created.ID,
		Name:     created.Name,
		PresetID: trae.PresetID,
		APIKey:   "tok-old",
	})
	if report.Error != "" || len(report.Windows) != 1 || report.Windows[0].Status != quota.StatusExhausted {
		t.Fatalf("expected exhausted report precondition, got %+v", report)
	}
	if _, exhausted, ok := srv.quota.QuotaState(created.Name); !ok || !exhausted {
		t.Fatalf("precondition: expected cached exhausted state, got exhausted=%v ok=%v", exhausted, ok)
	}

	// Saving a new pool must invalidate the cached quota entry.
	if err := srv.saveTraePool(created.ID, trae.AccountPool{
		Accounts: []trae.AuthState{{AccessToken: "tok-new"}},
	}); err != nil {
		t.Fatalf("saveTraePool failed: %v", err)
	}
	if _, _, ok := srv.quota.QuotaState(created.Name); ok {
		t.Fatalf("expected quota cache entry for %q to be invalidated after saveTraePool", created.Name)
	}
}

func TestRefreshTraeOnceSkipsHealthyAndExpired(t *testing.T) {
	t.Parallel()

	var refreshCalls int
	authUpstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		refreshCalls++
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"Result":{"Token":"new-tok","RefreshToken":"new-rt","TokenExpireAt":1900000000}}`))
	}))
	defer authUpstream.Close()

	gw, _, _, srv := setupConfigServer(t, nil, func(w http.ResponseWriter, r *http.Request) {}, []string{"up-1"}, nil)
	srv.traeHTTP = authUpstream.Client()
	site := trae.DefaultSite()
	site.AuthHost = authUpstream.URL
	srv.traeSite = &site

	createResp := adminRequest(t, http.MethodPost, gw.URL+"/admin/api/instances",
		`{"name":"trae-refresh","preset":"trae-cn","models":["GLM-5.2"]}`)
	defer createResp.Body.Close()
	if createResp.StatusCode != http.StatusCreated {
		body, _ := io.ReadAll(createResp.Body)
		t.Fatalf("create trae instance failed: %d %s", createResp.StatusCode, body)
	}
	var created instanceView
	if err := json.NewDecoder(createResp.Body).Decode(&created); err != nil {
		t.Fatalf("decode created instance: %v", err)
	}

	now := time.Now()
	freshAT, freshRT := newTestToken(t), newTestToken(t)
	expAT, expRT := newTestToken(t), newTestToken(t)
	noRtAT := newTestToken(t)
	pool := trae.AccountPool{
		Accounts: []trae.AuthState{
			{UID: "fresh", AccessToken: freshAT, RefreshToken: freshRT, Status: "active", ExpiresAt: now.Add(24 * time.Hour).Unix()},
			{UID: "expired", AccessToken: expAT, RefreshToken: expRT, Status: "expired", ExpiresAt: now.Add(time.Minute).Unix()},
			{UID: "no-rt", AccessToken: noRtAT, Status: "active", ExpiresAt: now.Add(time.Minute).Unix()},
		},
	}
	if err := srv.saveTraePool(created.ID, pool); err != nil {
		t.Fatalf("saveTraePool: %v", err)
	}

	srv.refreshTraeOnce(context.Background())
	if refreshCalls != 0 {
		t.Fatalf("expected 0 upstream refresh calls for healthy/expired/no-rt accounts, got %d", refreshCalls)
	}
}

func TestTestTraeInstanceClassifiesByStatus(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name       string
		statusCode int
		wantStatus string
	}{
		{"unauthorized", http.StatusUnauthorized, "auth_error"},
		{"forbidden", http.StatusForbidden, "auth_error"},
		{"non-auth-500-with-401-text", http.StatusInternalServerError, "error"},
		{"non-auth-429-with-403-text", http.StatusTooManyRequests, "error"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				// Put 401/403 digits in the body so the old substring check
				// would have misclassified these non-auth statuses.
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(tc.statusCode)
				_, _ = w.Write([]byte(`{"message":"trae upstream error (HTTP 401 403) latency=14031ms"}`))
			}))
			defer upstream.Close()

			gw, _, _, srv := setupConfigServer(t, nil, func(w http.ResponseWriter, r *http.Request) {}, []string{"up-1"}, nil)
			srv.traeHTTP = upstream.Client()
			site := trae.DefaultSite()
			site.AuthHost = upstream.URL
			site.APIHost = upstream.URL
			srv.traeSite = &site

			createResp := adminRequest(t, http.MethodPost, gw.URL+"/admin/api/instances",
				`{"name":"trae-classify-`+tc.name+`","preset":"trae-cn","models":["GLM-5.2"]}`)
			defer createResp.Body.Close()
			if createResp.StatusCode != http.StatusCreated {
				body, _ := io.ReadAll(createResp.Body)
				t.Fatalf("create trae instance failed: %d %s", createResp.StatusCode, body)
			}
			var created instanceView
			if err := json.NewDecoder(createResp.Body).Decode(&created); err != nil {
				t.Fatalf("decode created instance: %v", err)
			}

			pool := trae.AccountPool{
				Accounts: []trae.AuthState{
					{
						UID:         "acct-" + tc.name,
						AccessToken: newTestToken(t),
						Status:      "active",
						ExpiresAt:   time.Now().Add(24 * time.Hour).Unix(),
					},
				},
			}
			if err := srv.saveTraePool(created.ID, pool); err != nil {
				t.Fatalf("saveTraePool: %v", err)
			}

			resp := adminRequest(t, http.MethodPost, gw.URL+"/admin/api/instances/"+itoa(created.ID)+"/test", "")
			defer resp.Body.Close()
			var out instanceTestResponse
			if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
				t.Fatalf("decode test response: %v", err)
			}
			if out.OK || len(out.Endpoints) != 1 || out.Endpoints[0].Status != tc.wantStatus {
				t.Fatalf("test result = %+v, want endpoint status %q", out, tc.wantStatus)
			}
		})
	}
}
