package server

import (
	"bytes"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/pw/llmgw/internal/config"
	"github.com/pw/llmgw/internal/quota"
	"github.com/pw/llmgw/internal/store"
)

// TestAdminQuota checks that the quota endpoint reports the windows of a
// built-in instance and leaves custom instances alone.
func TestAdminQuota(t *testing.T) {
	now := time.UnixMilli(1795417200000)
	vendor := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/v1/api/user/info":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"data": map[string]any{"userInfo": map[string]any{"realUserID": "u-1"}},
			})
		case "/matrix/api/v1/user/get_user_extra_info":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"workspaces": []map[string]any{{"workspace_id": 7, "workspace_type": 0, "has_token_plan": true, "op_group_id": "g-1"}},
			})
		case "/matrix/api/v1/commerce/get_membership_info":
			_ = json.NewEncoder(w).Encode(map[string]any{"has_token_plan": true, "op_group_id": "g-1"})
		case "/backend/account/token_plan/remains_percent":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"model_remains": []map[string]any{{
					"model_name":                         "general",
					"current_interval_status":            1,
					"current_interval_remaining_percent": 88,
					"current_interval_end_time":          now.UnixMilli(),
					"current_weekly_status":              1,
					"current_weekly_remaining_percent":   22,
					"current_weekly_end_time":            now.UnixMilli(),
				}},
				"base_resp": map[string]any{"status_code": 0},
			})
		case "/minimax-cloud/api/v1/credit/details":
			_ = json.NewEncoder(w).Encode(map[string]any{"details": []map[string]any{}, "total_count": 0})
		default:
			t.Errorf("unexpected path %q", r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(vendor.Close)

	base, err := url.Parse(vendor.URL)
	if err != nil {
		t.Fatal(err)
	}
	client := &quota.Client{
		HTTP: vendor.Client(),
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
	gw, _, _ := setup(t, nil, func(w http.ResponseWriter, r *http.Request) {}, []string{"k"},
		func(o *Options) { o.Quota = quota.NewServiceWithClient(client, 0) })

	create := adminRequest(t, http.MethodPost, gw.URL+"/admin/api/instances",
		`{"name":"mm","api_key":"sk-test","preset":"minimax-code","models":["MiniMax-M4"]}`)
	if create.StatusCode != http.StatusCreated {
		body, _ := io.ReadAll(create.Body)
		create.Body.Close()
		t.Fatalf("create = %d %s", create.StatusCode, body)
	}
	create.Body.Close()

	resp := adminRequest(t, http.MethodGet, gw.URL+"/admin/api/quota", "")
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("quota = %d", resp.StatusCode)
	}
	var payload quotaReportsResponse
	if err := json.NewDecoder(resp.Body).Decode(&payload); err != nil {
		t.Fatal(err)
	}
	// The seeded custom instance and the new built-in one.
	if len(payload.Reports) != 2 {
		t.Fatalf("reports = %+v", payload.Reports)
	}

	var builtin *quota.Report
	for i := range payload.Reports {
		report := payload.Reports[i]
		if report.Preset == "minimax-code" {
			builtin = &payload.Reports[i]
			continue
		}
		// A custom instance has no vendor quota endpoint.
		if report.Supported {
			t.Fatalf("a custom instance reports a quota: %+v", report)
		}
	}
	if builtin == nil {
		t.Fatalf("the built-in instance has no report: %+v", payload.Reports)
	}
	if !builtin.Supported || len(builtin.Windows) != 2 {
		t.Fatalf("report = %+v", builtin)
	}
	if builtin.Windows[0].ID != quota.Window5H || builtin.Windows[0].UsedPct != 12 {
		t.Fatalf("window = %+v", builtin.Windows[0])
	}
	if builtin.Error != "" {
		t.Fatalf("error = %q", builtin.Error)
	}
}

// TestAdminQuotaLogsUndecryptableProxy makes sure a proxy that cannot be
// decrypted is logged on the server. The console only sees a generic message,
// so the real reason has to reach the log.
func TestAdminQuotaLogsUndecryptableProxy(t *testing.T) {
	t.Parallel()

	var logs bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelError}))

	gw, st, _ := setup(t, nil, func(w http.ResponseWriter, r *http.Request) {}, []string{"k"},
		func(o *Options) { o.Log = logger })

	if _, err := st.CreateInstance(store.InstanceSpec{
		Name:              "broken-proxy",
		Models:            []string{"gpt-upstream"},
		Endpoints:         []config.Endpoint{{Protocol: config.ProtocolOpenAI, BaseURL: "https://api.example.com/v1"}},
		EncryptedProxyURL: "not-valid-ciphertext",
	}); err != nil {
		t.Fatal(err)
	}

	resp := adminRequest(t, http.MethodGet, gw.URL+"/admin/api/quota", "")
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("quota = %d", resp.StatusCode)
	}
	if !strings.Contains(logs.String(), "decrypt proxy url") {
		t.Fatalf("the decryption failure was not logged: %q", logs.String())
	}
	if !strings.Contains(logs.String(), "broken-proxy") {
		t.Fatalf("the log does not name the instance: %q", logs.String())
	}
}

// TestAdminQuotaRejectsOtherMethods makes sure the quota endpoint is read
// only.
func TestAdminQuotaRejectsOtherMethods(t *testing.T) {
	gw, _, _ := setup(t, nil, func(w http.ResponseWriter, r *http.Request) {}, []string{"k"})

	resp := adminRequest(t, http.MethodPost, gw.URL+"/admin/api/quota", "{}")
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusMethodNotAllowed {
		t.Fatalf("post = %d", resp.StatusCode)
	}
}

func TestAdminQuotaTraeWithoutAccountsHasNoMissingKeyError(t *testing.T) {
	t.Parallel()

	gw, _, _ := setup(t, nil, func(w http.ResponseWriter, r *http.Request) {}, []string{"k"})

	create := adminRequest(t, http.MethodPost, gw.URL+"/admin/api/instances",
		`{"name":"trae-pool","preset":"trae-cn","models":["GLM-5.2"]}`)
	if create.StatusCode != http.StatusCreated {
		body, _ := io.ReadAll(create.Body)
		create.Body.Close()
		t.Fatalf("create = %d %s", create.StatusCode, body)
	}
	create.Body.Close()

	resp := adminRequest(t, http.MethodGet, gw.URL+"/admin/api/quota", "")
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("quota = %d", resp.StatusCode)
	}
	var payload quotaReportsResponse
	if err := json.NewDecoder(resp.Body).Decode(&payload); err != nil {
		t.Fatal(err)
	}
	var found *quota.Report
	for i := range payload.Reports {
		if payload.Reports[i].Preset == "trae-cn" {
			found = &payload.Reports[i]
			break
		}
	}
	if found == nil {
		t.Fatalf("missing trae-cn report in %+v", payload.Reports)
	}
	if found.Error != "" {
		t.Fatalf("trae-cn without accounts should not have error, got %q", found.Error)
	}
}
