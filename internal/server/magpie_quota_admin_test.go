package server

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/pw/llmgw/internal/quota"
)

const magpieQuotaSample = `{"data":[
	{"provider":"zcode","name":"ZCode","kind":"subscription","plan":"ZCode Start Plan",
	 "user":"lwbmzq25","readAt":"2026-12-06T01:16:48+08:00","until":"2026-12-10T15:59:59Z",
	 "renew":"off","windows":[
	   {"name":"GLM-5.3-Flash","used":0.06594,"remaining":99.93406,
	    "resetsAt":"2026-12-06T15:59:59Z","display":"3297 / 5000000",
	    "limit":5000000,"amount":3297,"holdsWhy":"low"}]},
	{"provider":"autoclaw-cn","name":"AutoClaw","user":"152****2850",
	 "balance":"10,500 积分","windows":[
	   {"name":"每日签到","used":0,"remaining":100,"display":"今日已签 ✓ +200","text":true}]}
]}`

// magpieTestAPIKey is the upstream key shared by the magpie quota tests. The
// environment variable injects a real one; the fallback keeps no credential
// literal in the repository.
func magpieTestAPIKey() string {
	return testAPIKey("TEST_MAGPIE_API_KEY", "magpie-key")
}

func magpieServer(t *testing.T, calls *atomic.Int64) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if calls != nil {
			calls.Add(1)
		}
		if r.URL.Path != "/v1/magpie/quotas" {
			t.Errorf("path = %q", r.URL.Path)
		}
		if got := r.Header.Get("Authorization"); got != "Bearer "+magpieTestAPIKey() {
			t.Errorf("authorization = %q", got)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, magpieQuotaSample)
	}))
	t.Cleanup(srv.Close)
	return srv
}

func createMagpieInstance(t *testing.T, gwURL, name, key, baseURL string) int64 {
	t.Helper()
	body := fmt.Sprintf(`{"name":%q,"preset":"magpie","api_key":%q,
		"allow_private_upstream":true,
		"endpoints":[{"protocol":"openai","base_url":%q}],
		"models":["auto/glm-5.3-flash"]}`, name, key, baseURL)
	resp := adminRequest(t, http.MethodPost, gwURL+"/admin/api/instances", body)
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusCreated {
		raw, _ := io.ReadAll(resp.Body)
		t.Fatalf("create = %d %s", resp.StatusCode, raw)
	}
	var view struct {
		ID int64 `json:"id"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&view); err != nil {
		t.Fatal(err)
	}
	return view.ID
}

func TestAdminMagpieQuotas(t *testing.T) {
	var calls atomic.Int64
	magpie := magpieServer(t, &calls)
	gw, _, _ := setup(t, nil, func(w http.ResponseWriter, r *http.Request) {}, []string{"k"})

	createMagpieInstance(t, gw.URL, "magpie", magpieTestAPIKey(), magpie.URL+"/v1")

	resp := adminRequest(t, http.MethodGet, gw.URL+"/admin/api/magpie/quotas", "")
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		raw, _ := io.ReadAll(resp.Body)
		t.Fatalf("quota = %d %s", resp.StatusCode, raw)
	}
	var payload magpieQuotaResponse
	if err := json.NewDecoder(resp.Body).Decode(&payload); err != nil {
		t.Fatal(err)
	}
	if len(payload.Reports) != 1 {
		t.Fatalf("reports = %+v", payload.Reports)
	}
	report := payload.Reports[0]
	if report.Instance != "magpie" || !report.Supported || report.Error != "" {
		t.Fatalf("report = %+v", report)
	}
	if len(report.Accounts) != 2 {
		t.Fatalf("accounts = %+v", report.Accounts)
	}
	first := report.Accounts[0]
	if first.Provider != "zcode" || first.Plan != "ZCode Start Plan" {
		t.Fatalf("account = %+v", first)
	}
	if len(first.Windows) != 1 || first.Windows[0].Display != "3297 / 5000000" {
		t.Fatalf("windows = %+v", first.Windows)
	}
	if first.Windows[0].Used == nil || *first.Windows[0].Used != 0.06594 {
		t.Fatalf("used = %v", first.Windows[0].Used)
	}
	if !report.Accounts[1].Windows[0].Text {
		t.Fatalf("text window = %+v", report.Accounts[1].Windows[0])
	}

	if calls.Load() != 1 {
		t.Fatalf("calls = %d, want 1", calls.Load())
	}
	// The second request is served from the 60 second cache.
	cached := adminRequest(t, http.MethodGet, gw.URL+"/admin/api/magpie/quotas", "")
	cached.Body.Close()
	if calls.Load() != 1 {
		t.Fatalf("cached calls = %d, want 1", calls.Load())
	}
	// refresh=1 bypasses the cache.
	refreshed := adminRequest(t, http.MethodGet, gw.URL+"/admin/api/magpie/quotas?refresh=1", "")
	refreshed.Body.Close()
	if calls.Load() != 2 {
		t.Fatalf("refreshed calls = %d, want 2", calls.Load())
	}
}

func TestAdminMagpieQuotasCustomInstance(t *testing.T) {
	var calls atomic.Int64
	magpie := magpieServer(t, &calls)
	gw, _, _ := setup(t, nil, func(w http.ResponseWriter, r *http.Request) {}, []string{"k"})

	// A custom instance that predates the magpie preset. It must not show up
	// by default, but the console can select it through ?instance=.
	body := fmt.Sprintf(`{"name":"legacy-magpie","api_key":%q,
		"allow_private_upstream":true,
		"endpoints":[{"protocol":"openai","base_url":%q}],
		"models":["auto/glm-5.3-flash"]}`, magpieTestAPIKey(), magpie.URL+"/v1")
	created := adminRequest(t, http.MethodPost, gw.URL+"/admin/api/instances", body)
	if created.StatusCode != http.StatusCreated {
		raw, _ := io.ReadAll(created.Body)
		created.Body.Close()
		t.Fatalf("create = %d %s", created.StatusCode, raw)
	}
	var view struct {
		ID int64 `json:"id"`
	}
	if err := json.NewDecoder(created.Body).Decode(&view); err != nil {
		created.Body.Close()
		t.Fatal(err)
	}
	created.Body.Close()

	// Default listing only includes preset instances, and this test has none.
	def := adminRequest(t, http.MethodGet, gw.URL+"/admin/api/magpie/quotas", "")
	var defaultPayload magpieQuotaResponse
	if err := json.NewDecoder(def.Body).Decode(&defaultPayload); err != nil {
		def.Body.Close()
		t.Fatal(err)
	}
	def.Body.Close()
	if len(defaultPayload.Reports) != 0 {
		t.Fatalf("default reports = %+v", defaultPayload.Reports)
	}

	resp := adminRequest(t, http.MethodGet, fmt.Sprintf("%s/admin/api/magpie/quotas?instance=%d", gw.URL, view.ID), "")
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		raw, _ := io.ReadAll(resp.Body)
		t.Fatalf("quota = %d %s", resp.StatusCode, raw)
	}
	var payload magpieQuotaResponse
	if err := json.NewDecoder(resp.Body).Decode(&payload); err != nil {
		t.Fatal(err)
	}
	if len(payload.Reports) != 1 || payload.Reports[0].Instance != "legacy-magpie" {
		t.Fatalf("reports = %+v", payload.Reports)
	}
	if len(payload.Reports[0].Accounts) != 2 {
		t.Fatalf("accounts = %+v", payload.Reports[0].Accounts)
	}
}

func TestAdminMagpieQuotasIsolatesFailures(t *testing.T) {
	var calls atomic.Int64
	magpie := magpieServer(t, &calls)
	broken := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "upstream down", http.StatusBadGateway)
	}))
	t.Cleanup(broken.Close)

	gw, _, _ := setup(t, nil, func(w http.ResponseWriter, r *http.Request) {}, []string{"k"})
	createMagpieInstance(t, gw.URL, "healthy", magpieTestAPIKey(), magpie.URL+"/v1")
	createMagpieInstance(t, gw.URL, "broken", magpieTestAPIKey(), broken.URL+"/v1")

	resp := adminRequest(t, http.MethodGet, gw.URL+"/admin/api/magpie/quotas", "")
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("quota = %d", resp.StatusCode)
	}
	var payload magpieQuotaResponse
	if err := json.NewDecoder(resp.Body).Decode(&payload); err != nil {
		t.Fatal(err)
	}
	if len(payload.Reports) != 2 {
		t.Fatalf("reports = %+v", payload.Reports)
	}
	var healthy, failed *quota.MagpieReport
	for i := range payload.Reports {
		if payload.Reports[i].Instance == "healthy" {
			healthy = &payload.Reports[i]
		} else {
			failed = &payload.Reports[i]
		}
	}
	if healthy == nil || len(healthy.Accounts) != 2 || healthy.Error != "" {
		t.Fatalf("healthy = %+v", healthy)
	}
	if failed == nil || failed.Error == "" {
		t.Fatalf("failed = %+v", failed)
	}
	if !strings.Contains(failed.Error, "502") {
		t.Fatalf("error = %q", failed.Error)
	}
}

func TestAdminMagpieQuotasInvalidatesOnUpdate(t *testing.T) {
	var calls atomic.Int64
	magpie := magpieServer(t, &calls)
	gw, _, _ := setup(t, nil, func(w http.ResponseWriter, r *http.Request) {}, []string{"k"})
	id := createMagpieInstance(t, gw.URL, "magpie", magpieTestAPIKey(), magpie.URL+"/v1")

	first := adminRequest(t, http.MethodGet, gw.URL+"/admin/api/magpie/quotas", "")
	first.Body.Close()
	if calls.Load() != 1 {
		t.Fatalf("calls = %d, want 1", calls.Load())
	}

	// An instance edit must drop the cached report.
	body := fmt.Sprintf(`{"name":"magpie",
		"allow_private_upstream":true,
		"endpoints":[{"protocol":"openai","base_url":%q}],
		"models":["auto/glm-5.3-flash"]}`, magpie.URL+"/v1")
	updated := adminRequest(t, http.MethodPut, fmt.Sprintf("%s/admin/api/instances/%d", gw.URL, id), body)
	if updated.StatusCode != http.StatusOK {
		raw, _ := io.ReadAll(updated.Body)
		updated.Body.Close()
		t.Fatalf("update = %d %s", updated.StatusCode, raw)
	}
	updated.Body.Close()

	second := adminRequest(t, http.MethodGet, gw.URL+"/admin/api/magpie/quotas", "")
	defer second.Body.Close()
	if calls.Load() != 2 {
		t.Fatalf("calls after update = %d, want 2", calls.Load())
	}
	var payload magpieQuotaResponse
	if err := json.NewDecoder(second.Body).Decode(&payload); err != nil {
		t.Fatal(err)
	}
	if len(payload.Reports) != 1 || len(payload.Reports[0].Accounts) != 2 {
		t.Fatalf("reports = %+v", payload.Reports)
	}
}

func TestAdminMagpieQuotasRejectsBadRequests(t *testing.T) {
	gw, _, _ := setup(t, nil, func(w http.ResponseWriter, r *http.Request) {}, []string{"k"})

	resp := adminRequest(t, http.MethodPost, gw.URL+"/admin/api/magpie/quotas", "{}")
	resp.Body.Close()
	if resp.StatusCode != http.StatusMethodNotAllowed {
		t.Fatalf("post = %d", resp.StatusCode)
	}

	resp = adminRequest(t, http.MethodGet, gw.URL+"/admin/api/magpie/quotas?instance=abc", "")
	resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("bad instance = %d", resp.StatusCode)
	}

	resp = adminRequest(t, http.MethodGet, gw.URL+"/admin/api/magpie/quotas?instance=999", "")
	resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("missing instance = %d", resp.StatusCode)
	}
}
