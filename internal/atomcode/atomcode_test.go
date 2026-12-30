package atomcode

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestSignRequest(t *testing.T) {
	t.Parallel()
	nonce := make([]byte, 16)
	for i := range nonce {
		nonce[i] = byte(i + 1)
	}
	token := "fixture-" + strings.ToLower(t.Name())
	headers, err := SignRequest(SignParams{
		Method:        "POST",
		Path:          "/v1/chat/completions",
		Body:          []byte(`{"model":"glm5.3-flash","messages":[]}`),
		OAuthToken:    token,
		UserID:        "42",
		ClientVersion: "5.2.3",
		Timestamp:     1700000000,
		Nonce:         nonce,
	})
	if err != nil {
		t.Fatalf("SignRequest failed: %v", err)
	}
	if !strings.HasPrefix(headers["X-AtomCode-Sig"], "v1:") || len(headers["X-AtomCode-Sig"]) != 3+64 {
		t.Fatalf("unexpected sig: %q", headers["X-AtomCode-Sig"])
	}
	if headers["X-AtomCode-Ts"] != "1700000000" {
		t.Fatalf("unexpected ts: %q", headers["X-AtomCode-Ts"])
	}
	if headers["X-AtomCode-Alg"] != "1" || headers["X-AtomCode-Ver"] != "5.2.3" {
		t.Fatalf("unexpected alg/ver: %+v", headers)
	}
	// Deterministic check.
	headers2, err := SignRequest(SignParams{
		Method:        "post",
		Path:          "/v1/chat/completions",
		Body:          []byte(`{"model":"glm5.3-flash","messages":[]}`),
		OAuthToken:    token,
		UserID:        "42",
		ClientVersion: "5.2.3",
		Timestamp:     1700000000,
		Nonce:         nonce,
	})
	if err != nil {
		t.Fatalf("SignRequest second call failed: %v", err)
	}
	if headers["X-AtomCode-Sig"] != headers2["X-AtomCode-Sig"] {
		t.Fatalf("signature not deterministic for lower/upper method")
	}
}

func TestExtractVersionFromManifest(t *testing.T) {
	t.Parallel()
	cargo := `
[package]
name = "example"
version = "0.1.0"

[workspace.package]
version = "5.4.1"
edition = "2021"
`
	if got := ExtractVersionFromManifest(cargo); got != "5.4.1" {
		t.Fatalf("got %q, want 5.4.1", got)
	}
	if got := ExtractVersionFromManifest("[package]\nversion = \"1.0.0\"\n"); got != "" {
		t.Fatalf("expected empty when workspace.package missing, got %q", got)
	}
}

func TestClaimCodingPlanCascade(t *testing.T) {
	t.Parallel()
	var tried []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req map[string]string
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Errorf("decode claim request body: %v", err)
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}
		tier := req["plan_type"]
		tried = append(tried, tier)
		w.Header().Set("Content-Type", "application/json")
		if tier == "Max" || tier == "Pro" {
			w.WriteHeader(http.StatusConflict)
			_, _ = w.Write([]byte(`{"message":"quota full"}`))
			return
		}
		_, _ = w.Write([]byte(`{"success":true,"plan_type":"Lite","plan_name":"CodingPlan Lite-体验版"}`))
	}))
	defer srv.Close()

	client := &Client{HTTP: srv.Client(), CodingPlanAPIURL: srv.URL, ClientVersion: "5.2.3"}
	token := "fixture-" + strings.ToLower(t.Name())
	res, err := client.ClaimCodingPlan(context.Background(), token)
	if err != nil {
		t.Fatalf("ClaimCodingPlan failed: %v", err)
	}
	if !res.Claimed || res.Tier != "Lite" {
		t.Fatalf("unexpected claim result: %+v", res)
	}
	if strings.Join(tried, ",") != "Max,Pro,Lite" {
		t.Fatalf("unexpected tier cascade: %v", tried)
	}
}

func TestQuotaFromStatus(t *testing.T) {
	t.Parallel()
	status := map[string]any{
		"codingplan_free": map[string]any{
			"plan_name":      "CodingPlan Lite-体验版",
			"expires_at":     "2026-12-31",
			"remaining_days": float64(10),
		},
		"rate_limit_windows": []any{
			map[string]any{
				"window_hours":        float64(5),
				"calls_used":          float64(25),
				"call_limit":          float64(100),
				"seconds_until_reset": float64(3600),
			},
		},
	}
	snap := QuotaFromStatus(status, time.Unix(1700000000, 0))
	if snap.Plan != "CodingPlan Lite-体验版" {
		t.Fatalf("unexpected plan: %q", snap.Plan)
	}
	if len(snap.Windows) != 1 || snap.Windows[0].UsedPct != 25 || snap.Windows[0].ResetSecs != 3600 {
		t.Fatalf("unexpected windows: %+v", snap.Windows)
	}
}
