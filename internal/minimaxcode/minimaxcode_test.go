package minimaxcode

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"
)

// fakeAccountServer answers the account API and the platform endpoints by
// path. The client rewrites every URL to it through ResolveURL.
type fakeAccountServer struct {
	t       *testing.T
	server  *httptest.Server
	calls   []string
	handler http.HandlerFunc
}

func newFakeAccountServer(t *testing.T, handler http.HandlerFunc) *fakeAccountServer {
	t.Helper()
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)
	return &fakeAccountServer{t: t, server: srv, handler: handler}
}

func (f *fakeAccountServer) client() *Client {
	base, err := url.Parse(f.server.URL)
	if err != nil {
		f.t.Fatalf("parse fake server url: %v", err)
	}
	return &Client{
		HTTP: f.server.Client(),
		ResolveURL: func(raw string) string {
			in, err := url.Parse(raw)
			if err != nil {
				return raw
			}
			in.Scheme = base.Scheme
			in.Host = base.Host
			return in.String()
		},
	}
}

func (f *fakeAccountServer) record(r *http.Request) {
	f.calls = append(f.calls, r.URL.Path)
}

func writeJSON(t *testing.T, w http.ResponseWriter, status int, body any) {
	t.Helper()
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	if err := json.NewEncoder(w).Encode(body); err != nil {
		t.Fatalf("write response: %v", err)
	}
}

// testToken returns the access token used by the client tests. The environment
// variable injects a real token; the fallback is an obviously synthetic
// placeholder so no credential is stored in the repository.
func testToken() string {
	if v := strings.TrimSpace(os.Getenv("TEST_MINIMAX_CODE_TOKEN")); v != "" {
		return v
	}
	return "test-placeholder-token"
}

func testSite(t *testing.T, id string) Site {
	t.Helper()
	site, ok := SiteByID(id)
	if !ok {
		t.Fatalf("unknown site %q", id)
	}
	return site
}

func TestIdentity(t *testing.T) {
	t.Parallel()
	var fake *fakeAccountServer
	fake = newFakeAccountServer(t, func(w http.ResponseWriter, r *http.Request) {
		fake.record(r)
		if r.URL.Path != "/v1/api/user/info" {
			t.Errorf("path = %q", r.URL.Path)
		}
		writeJSON(t, w, http.StatusOK, map[string]any{
			"data": map[string]any{"userInfo": map[string]any{
				"realUserID": "u-1", "userEmail": "a@b.c", "name": "A",
			}},
		})
	})

	id, err := fake.client().Identity(context.Background(), testSite(t, "minimax-code"), testToken())
	if err != nil {
		t.Fatalf("identity: %v", err)
	}
	if id.RealUserID != "u-1" || id.Email != "a@b.c" || id.Name != "A" {
		t.Fatalf("identity = %+v", id)
	}
}

func TestMembership(t *testing.T) {
	t.Parallel()
	var fake *fakeAccountServer
	fake = newFakeAccountServer(t, func(w http.ResponseWriter, r *http.Request) {
		fake.record(r)
		switch r.URL.Path {
		case "/matrix/api/v1/user/get_user_extra_info":
			writeJSON(t, w, http.StatusOK, map[string]any{
				"workspaces": []map[string]any{{
					"workspace_id": 7, "workspace_type": 0,
					"has_token_plan": true, "op_group_id": "g-1",
				}},
			})
		case "/matrix/api/v1/commerce/get_membership_info":
			writeJSON(t, w, http.StatusOK, map[string]any{
				"has_token_plan": true, "op_group_id": "g-1",
				"op_credit_summary": map[string]any{"total_remaining_amount": "120.5"},
			})
		default:
			t.Errorf("unexpected path %q", r.URL.Path)
		}
	})

	m, err := fake.client().Membership(context.Background(), testSite(t, "minimax-code"), testToken(), "u-1")
	if err != nil {
		t.Fatalf("membership: %v", err)
	}
	if m.OpGroupID != "g-1" || m.Balance != "120.5" || m.HasTokenPlan == nil || !*m.HasTokenPlan {
		t.Fatalf("membership = %+v", m)
	}
}

func TestPlanWindows(t *testing.T) {
	t.Parallel()
	var fake *fakeAccountServer
	fake = newFakeAccountServer(t, func(w http.ResponseWriter, r *http.Request) {
		fake.record(r)
		if r.URL.Path != "/backend/account/token_plan/remains_percent" {
			t.Errorf("path = %q", r.URL.Path)
		}
		if got := r.Header.Get("X-Group-Id"); got != "g-1" {
			t.Errorf("x-group-id = %q", got)
		}
		writeJSON(t, w, http.StatusOK, map[string]any{
			"model_remains": []map[string]any{{
				"model_name":                         "general",
				"current_interval_status":            1,
				"current_interval_remaining_percent": 68,
				"current_interval_end_time":          1795417200000,
				"current_weekly_status":              1,
				"current_weekly_remaining_percent":   88,
				"current_weekly_end_time":            1795968000000,
			}},
			"base_resp": map[string]any{"status_code": 0},
		})
	})

	windows, err := fake.client().PlanWindows(context.Background(), testSite(t, "minimax-code"), testToken(), "g-1")
	if err != nil {
		t.Fatalf("plan: %v", err)
	}
	if len(windows) != 2 {
		t.Fatalf("windows = %+v", windows)
	}
	if windows[0].ID != "5h" || windows[0].UsedPct != 32 {
		t.Fatalf("5h = %+v", windows[0])
	}
	if windows[1].ID != "weekly" || windows[1].UsedPct != 12 {
		t.Fatalf("weekly = %+v", windows[1])
	}
}

func TestCredits(t *testing.T) {
	t.Parallel()
	now := time.Now().UnixMilli()
	var fake *fakeAccountServer
	fake = newFakeAccountServer(t, func(w http.ResponseWriter, r *http.Request) {
		fake.record(r)
		if r.URL.Path != "/minimax-cloud/api/v1/credit/details" {
			t.Errorf("path = %q", r.URL.Path)
		}
		writeJSON(t, w, http.StatusOK, map[string]any{
			"details": []map[string]any{{
				"credit_type": 1, "granted_amount": "100", "remaining_amount": "40",
				"expire_at_ms": now + 86400000,
			}},
			"total_count": 1,
		})
	})

	info, err := fake.client().Credits(context.Background(), testSite(t, "minimax-code"), testToken(), "u-1")
	if err != nil {
		t.Fatalf("credits: %v", err)
	}
	if info == nil {
		t.Fatal("credits is nil")
	}
	if info.Total != 100 || info.Used != 60 || info.UsedPct != 60 || info.Balance != "40" {
		t.Fatalf("credits = %+v", info)
	}
}

func TestCheckinClaimed(t *testing.T) {
	t.Parallel()
	var fake *fakeAccountServer
	fake = newFakeAccountServer(t, func(w http.ResponseWriter, r *http.Request) {
		fake.record(r)
		switch r.URL.Path {
		case "/minimax-cloud/api/v1/signin/status":
			writeJSON(t, w, http.StatusOK, map[string]any{
				"data": map[string]any{"days": []map[string]any{
					{"day_no": 1, "status": 3}, {"day_no": 2, "status": 3},
					{"day_no": 3, "status": 3}, {"day_no": 4, "status": 3},
					{"day_no": 5, "status": 3}, {"day_no": 6, "status": 3},
					{"day_no": 7, "is_today": true, "status": 2, "points": 5},
				}},
			})
		case "/minimax-cloud/api/v1/signin/claim":
			writeJSON(t, w, http.StatusOK, map[string]any{
				"data": map[string]any{"claim_result": 1, "points": 5},
			})
		default:
			t.Errorf("unexpected path %q", r.URL.Path)
		}
	})

	result, err := fake.client().Checkin(context.Background(), testSite(t, "minimax-code"), testToken(), "u-1")
	if err != nil {
		t.Fatalf("checkin: %v", err)
	}
	if result.Outcome != "claimed" || result.Credit != 5 {
		t.Fatalf("result = %+v", result)
	}
}

func TestCheckinDone(t *testing.T) {
	t.Parallel()
	var fake *fakeAccountServer
	fake = newFakeAccountServer(t, func(w http.ResponseWriter, r *http.Request) {
		fake.record(r)
		if r.URL.Path != "/minimax-cloud/api/v1/signin/status" {
			t.Errorf("path = %q", r.URL.Path)
		}
		writeJSON(t, w, http.StatusOK, map[string]any{
			"data": map[string]any{"days": []map[string]any{
				{"day_no": 1, "status": 3}, {"day_no": 2, "status": 3},
				{"day_no": 3, "status": 3}, {"day_no": 4, "status": 3},
				{"day_no": 5, "status": 3}, {"day_no": 6, "status": 3},
				{"day_no": 7, "is_today": true, "status": 3, "points": 5},
			}},
		})
	})

	result, err := fake.client().Checkin(context.Background(), testSite(t, "minimax-code"), testToken(), "u-1")
	if err != nil {
		t.Fatalf("checkin: %v", err)
	}
	if result.Outcome != "done" || result.Credit != 5 {
		t.Fatalf("result = %+v", result)
	}
}

func TestCheckinInactive(t *testing.T) {
	t.Parallel()
	var fake *fakeAccountServer
	fake = newFakeAccountServer(t, func(w http.ResponseWriter, r *http.Request) {
		fake.record(r)
		writeJSON(t, w, http.StatusOK, map[string]any{
			"data": map[string]any{"days": []map[string]any{
				{"day_no": 1, "status": 1}, {"day_no": 2, "status": 1},
				{"day_no": 3, "status": 1}, {"day_no": 4, "status": 1},
				{"day_no": 5, "status": 1}, {"day_no": 6, "status": 1},
				{"day_no": 7, "is_today": true, "status": 1},
			}},
		})
	})

	result, err := fake.client().Checkin(context.Background(), testSite(t, "minimax-code"), testToken(), "u-1")
	if err != nil {
		t.Fatalf("checkin: %v", err)
	}
	if result.Outcome != "inactive" {
		t.Fatalf("result = %+v", result)
	}
}

func TestSignedHeadersPresent(t *testing.T) {
	t.Parallel()
	var got map[string]string
	var fake *fakeAccountServer
	fake = newFakeAccountServer(t, func(w http.ResponseWriter, r *http.Request) {
		got = map[string]string{
			"user-agent":    r.Header.Get("User-Agent"),
			"authorization": r.Header.Get("Authorization"),
			"yy":            r.Header.Get("yy"),
			"x-timestamp":   r.Header.Get("x-timestamp"),
			"x-signature":   r.Header.Get("x-signature"),
		}
		writeJSON(t, w, http.StatusOK, map[string]any{"data": map[string]any{"userInfo": map[string]any{"realUserID": "u-1"}}})
	})

	if _, err := fake.client().Identity(context.Background(), testSite(t, "minimax-code"), testToken()); err != nil {
		t.Fatalf("identity: %v", err)
	}
	if got["user-agent"] != "MiniMaxCode" {
		t.Errorf("user-agent = %q", got["user-agent"])
	}
	if got["authorization"] != "Bearer "+testToken() {
		t.Errorf("authorization = %q", got["authorization"])
	}
	if got["yy"] == "" || got["x-timestamp"] == "" || got["x-signature"] == "" {
		t.Errorf("signature headers missing: %+v", got)
	}
}

func TestCheckinGlobalIneligible(t *testing.T) {
	t.Parallel()
	var fake *fakeAccountServer
	fake = newFakeAccountServer(t, func(w http.ResponseWriter, r *http.Request) {
		fake.record(r)
		if r.URL.Path != "/minimax-cloud/api/v1/signin/status" {
			t.Errorf("path = %q", r.URL.Path)
		}
		writeJSON(t, w, http.StatusOK, map[string]any{
			"base_resp": map[string]any{"status_code": 1406010471, "status_msg": "unavailable"},
		})
	})

	result, err := fake.client().Checkin(context.Background(), testSite(t, "minimax-code-global"), testToken(), "u-1")
	if err != nil {
		t.Fatalf("checkin: %v", err)
	}
	if result.Outcome != "ineligible" {
		t.Fatalf("result = %+v", result)
	}
}
