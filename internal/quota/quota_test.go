package quota

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/pw/llmgw/internal/preset"
)

// testQuotaKey returns the vendor key used by the quota tests. The environment
// variable injects a real key; without it a throwaway value is generated at
// runtime so no credential literal is stored in the repository.
func testQuotaKey() string {
	if v := strings.TrimSpace(os.Getenv("TEST_QUOTA_API_KEY")); v != "" {
		return v
	}
	return strconv.FormatInt(time.Now().UnixNano(), 36)
}

// miniMaxCodeServer starts a fake MiniMax Code account API server that serves
// one 5h window and counts calls to the plan-windows endpoint.
func miniMaxCodeServer(t *testing.T, onPlan func(w http.ResponseWriter, r *http.Request)) (*Client, *atomic.Int64) {
	t.Helper()
	var planCalls atomic.Int64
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
			planCalls.Add(1)
			onPlan(w, r)
		case "/minimax-cloud/api/v1/credit/details":
			encodeJSON(t, w, map[string]any{
				"details":     []map[string]any{},
				"total_count": 0,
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
	return client, &planCalls
}

func TestFetchUnknownKind(t *testing.T) {
	t.Parallel()
	var calls atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(srv.Close)
	client := &Client{
		HTTP:       srv.Client(),
		ResolveURL: func(string) string { return srv.URL },
	}

	if _, _, err := client.Fetch(context.Background(),
		preset.QuotaSpec{Kind: "nope", URL: "https://example.test/usage"}, testQuotaKey(), Credential{}); err == nil {
		t.Fatal("expected an error for an unknown kind")
	}
	if calls.Load() != 0 {
		t.Fatal("an unknown kind must not reach the network")
	}
}

func TestServiceCachesReports(t *testing.T) {
	t.Parallel()
	now := time.UnixMilli(1795417200000)
	client, calls := miniMaxCodeServer(t, func(w http.ResponseWriter, r *http.Request) {
		encodeJSON(t, w, map[string]any{
			"model_remains": []map[string]any{{
				"model_name":                         "general",
				"current_interval_status":            1,
				"current_interval_remaining_percent": 88,
				"current_interval_end_time":          now.UnixMilli(),
			}},
			"base_resp": map[string]any{"status_code": 0},
		})
	})

	svc := NewServiceWithClient(client, time.Minute)
	target := Target{ID: 7, Name: "minimax-code", PresetID: "minimax-code", APIKey: testQuotaKey()}
	first := svc.Report(context.Background(), target)
	second := svc.Report(context.Background(), target)
	if calls.Load() != 1 {
		t.Fatalf("upstream calls = %d, want 1", calls.Load())
	}
	if !first.Supported || len(first.Windows) != 1 || first.Error != "" {
		t.Fatalf("report = %+v", first)
	}
	if second.FetchedAt != first.FetchedAt {
		t.Fatalf("the cached report changed: %q vs %q", second.FetchedAt, first.FetchedAt)
	}
}

func TestServiceSkipsUnsupportedPresets(t *testing.T) {
	t.Parallel()
	client, calls := miniMaxCodeServer(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	})

	svc := NewServiceWithClient(client, time.Minute)
	// A custom instance has no vendor quota endpoint.
	report := svc.Report(context.Background(), Target{ID: 1, Name: "custom", PresetID: "", APIKey: "sk"})
	if report.Supported {
		t.Fatalf("report = %+v", report)
	}
	if len(report.Windows) != 0 || report.Error != "" {
		t.Fatalf("report = %+v", report)
	}
	if calls.Load() != 0 {
		t.Fatal("an unsupported preset must not reach the network")
	}
}

func TestServiceReportsAMissingKey(t *testing.T) {
	t.Parallel()
	client, calls := miniMaxCodeServer(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	})

	svc := NewServiceWithClient(client, time.Minute)
	report := svc.Report(context.Background(), Target{ID: 1, Name: "mm", PresetID: "minimax-code"})
	if !report.Supported {
		t.Fatalf("report = %+v", report)
	}
	if report.Error == "" {
		t.Fatalf("report = %+v", report)
	}
	if calls.Load() != 0 {
		t.Fatal("a missing key must not reach the network")
	}
}

func TestServiceSkipsMissingKeyForTrae(t *testing.T) {
	t.Parallel()
	client, calls := miniMaxCodeServer(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	})

	svc := NewServiceWithClient(client, time.Minute)
	report := svc.Report(context.Background(), Target{ID: 2, Name: "trae-cn", PresetID: "trae-cn"})
	if !report.Supported {
		t.Fatalf("report = %+v", report)
	}
	if report.Error != "" {
		t.Fatalf("trae-cn without accounts should not report missing api key error, got %q", report.Error)
	}
	if calls.Load() != 0 {
		t.Fatal("trae-cn without accounts must not reach the network")
	}
}

// TestServiceTraeEmptyCredentialReturnsCachedReport verifies that trae-cn
// returns a fresh cached quota report instead of a missing-key error when no
// credential is present.
func TestServiceTraeEmptyCredentialReturnsCachedReport(t *testing.T) {
	t.Parallel()

	svc := NewServiceWithClient(nil, time.Minute)
	want := Report{
		InstanceID: 3,
		Instance:   "trae-cn",
		Preset:     "trae-cn",
		Supported:  true,
		Windows:    []Window{{ID: WindowMonthly, UsedPct: 100, Status: StatusExhausted}},
		FetchedAt:  time.Now().UTC().Format(time.RFC3339),
	}
	svc.cache.set(want.InstanceID, want)

	got := svc.Report(context.Background(), Target{ID: want.InstanceID, Name: want.Instance, PresetID: want.Preset})
	if !got.Supported || got.Error != "" {
		t.Fatalf("got = %+v", got)
	}
	if len(got.Windows) != 1 || got.Windows[0].Status != StatusExhausted {
		t.Fatalf("expected cached window, got %+v", got.Windows)
	}
}

// TestServiceTraeEmptyCredentialEvictsStaleCache verifies that an expired
// cached report is evicted when trae-cn has no credential so QuotaState does
// not continue routing on stale exhaustion data.
func TestServiceTraeEmptyCredentialEvictsStaleCache(t *testing.T) {
	t.Parallel()

	svc := NewServiceWithClient(nil, time.Minute)
	stale := Report{
		InstanceID: 4,
		Instance:   "trae-stale",
		Preset:     "trae-cn",
		Supported:  true,
		Windows:    []Window{{ID: WindowMonthly, UsedPct: 100, Status: StatusExhausted}},
		FetchedAt:  time.Now().Add(-2 * time.Minute).UTC().Format(time.RFC3339),
	}
	svc.cache.mu.Lock()
	svc.cache.items[stale.InstanceID] = cacheItem{report: stale, at: time.Now().Add(-2 * time.Minute)}
	svc.cache.byName[stale.Instance] = stale.InstanceID
	svc.cache.mu.Unlock()

	if _, exhausted, ok := svc.QuotaState(stale.Instance); !ok || !exhausted {
		t.Fatalf("precondition: expected stale exhausted state, got exhausted=%v ok=%v", exhausted, ok)
	}

	got := svc.Report(context.Background(), Target{ID: stale.InstanceID, Name: stale.Instance, PresetID: stale.Preset})
	if !got.Supported || got.Error != "" || len(got.Windows) != 0 {
		t.Fatalf("expected empty report after ttl expiry, got %+v", got)
	}
	if _, _, ok := svc.QuotaState(stale.Instance); ok {
		t.Fatalf("expected stale cache entry to be evicted from QuotaState")
	}
}
