package quota

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sync/atomic"
	"testing"
	"time"
)

func TestServiceUsesTargetProxyAndInvalidateClearsCache(t *testing.T) {
	t.Parallel()

	now := time.UnixMilli(1795417200000)
	var proxyPlanHits atomic.Int64
	proxySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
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
			proxyPlanHits.Add(1)
			encodeJSON(t, w, map[string]any{
				"model_remains": []map[string]any{{
					"model_name":                         "general",
					"current_interval_status":            1,
					"current_interval_remaining_percent": 58,
					"current_interval_end_time":          now.UnixMilli(),
				}},
				"base_resp": map[string]any{"status_code": 0},
			})
		case "/minimax-cloud/api/v1/credit/details":
			encodeJSON(t, w, map[string]any{"details": []map[string]any{}, "total_count": 0})
		default:
			t.Errorf("unexpected path %q", r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(proxySrv.Close)

	client := NewClient()
	// Point the quota endpoints to an HTTP host so the test HTTP proxy receives
	// plain proxy requests directly without TLS CONNECT.
	client.ResolveURL = func(raw string) string {
		in, err := url.Parse(raw)
		if err != nil {
			return raw
		}
		in.Scheme = "http"
		in.Host = "quota.example.test"
		return in.String()
	}
	svc := NewServiceWithClient(client, time.Minute)

	target := Target{
		ID:       7,
		Name:     "minimax-code-proxied",
		PresetID: "minimax-code",
		APIKey:   "sk-test-placeholder",
		ProxyURL: proxySrv.URL,
	}

	report := svc.Report(context.Background(), target)
	if report.Error != "" {
		t.Fatalf("report.Error = %q", report.Error)
	}
	if len(report.Windows) != 1 || report.Windows[0].UsedPct != 42 {
		t.Fatalf("windows = %+v", report.Windows)
	}
	if proxyPlanHits.Load() != 1 {
		t.Fatalf("proxyPlanHits = %d, want 1", proxyPlanHits.Load())
	}

	// Second call within TTL hits cache.
	_ = svc.Report(context.Background(), target)
	if proxyPlanHits.Load() != 1 {
		t.Fatalf("expected cached hit, proxyPlanHits = %d", proxyPlanHits.Load())
	}

	// Invalidate drops the cached entry so the next call re-queries through the proxy.
	svc.Invalidate(target.ID)
	_ = svc.Report(context.Background(), target)
	if proxyPlanHits.Load() != 2 {
		t.Fatalf("expected fresh query after Invalidate, proxyPlanHits = %d", proxyPlanHits.Load())
	}
}
