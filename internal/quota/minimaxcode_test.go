package quota

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
	"time"

	"github.com/pw/llmgw/internal/preset"
)

// encodeJSON writes a JSON test response and fails the test if encoding fails.
func encodeJSON(t *testing.T, w http.ResponseWriter, body any) {
	t.Helper()
	if err := json.NewEncoder(w).Encode(body); err != nil {
		t.Fatalf("encode response: %v", err)
	}
}

func TestFetchMiniMaxCode(t *testing.T) {
	t.Parallel()
	now := time.UnixMilli(1795417200000)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/v1/api/user/info":
			encodeJSON(t, w, map[string]any{
				"data": map[string]any{"userInfo": map[string]any{"realUserID": "u-1"}},
			})
		case "/matrix/api/v1/user/get_user_extra_info":
			encodeJSON(t, w, map[string]any{
				"workspaces": []map[string]any{{"workspace_id": 7, "workspace_type": 0, "has_token_plan": true, "op_group_id": "g-1"}},
			})
		case "/matrix/api/v1/commerce/get_membership_info":
			encodeJSON(t, w, map[string]any{"has_token_plan": true, "op_group_id": "g-1"})
		case "/backend/account/token_plan/remains_percent":
			encodeJSON(t, w, map[string]any{
				"model_remains": []map[string]any{{
					"model_name":                         "general",
					"current_interval_status":            1,
					"current_interval_remaining_percent": 68,
					"current_interval_end_time":          now.UnixMilli(),
					"current_weekly_status":              1,
					"current_weekly_remaining_percent":   88,
					"current_weekly_end_time":            now.UnixMilli(),
				}},
				"base_resp": map[string]any{"status_code": 0},
			})
		case "/minimax-cloud/api/v1/credit/details":
			encodeJSON(t, w, map[string]any{
				"details": []map[string]any{{
					"credit_type": 1, "granted_amount": "100", "remaining_amount": "40",
					"expire_at_ms": time.Now().Add(24 * time.Hour).UnixMilli(),
				}},
				"total_count": 1,
			})
		default:
			t.Errorf("unexpected path %q", r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)

	base, err := url.Parse(srv.URL)
	if err != nil {
		t.Fatalf("parse server url: %v", err)
	}
	client := &Client{
		HTTP: srv.Client(),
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

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	windows, credits, err := client.Fetch(ctx,
		preset.QuotaSpec{Kind: KindMiniMaxCode, URL: "https://www.minimaxi.com"}, testQuotaKey(), Credential{})
	if err != nil {
		t.Fatalf("fetch (ctx error: %v): %v", ctx.Err(), err)
	}
	if len(windows) != 2 {
		t.Fatalf("windows = %+v", windows)
	}
	if windows[0].ID != Window5H || windows[0].UsedPct != 32 {
		t.Fatalf("5h = %+v", windows[0])
	}
	if windows[1].ID != WindowWeekly || windows[1].UsedPct != 12 {
		t.Fatalf("weekly = %+v", windows[1])
	}
	if credits == nil {
		t.Fatal("credits is nil")
	}
	if credits.Total != 100 || credits.Used != 60 || credits.Balance != "40" {
		t.Fatalf("credits = %+v", credits)
	}
}
