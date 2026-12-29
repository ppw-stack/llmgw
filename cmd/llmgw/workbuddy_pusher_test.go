package main

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestWorkBuddyPusherFlagsAndHTTPPush(t *testing.T) {
	t.Parallel()
	tokenFile := filepath.Join(t.TempDir(), "push.tok")
	if err := os.WriteFile(tokenFile, []byte("wbt_test_secret_123\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	var gotPath, gotAuth string
	var gotBody map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		gotAuth = r.Header.Get("Authorization")
		raw, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(raw, &gotBody)
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, `{"ready":true}`)
	}))
	defer srv.Close()

	cfg, err := parseWorkBuddyPusherFlags([]string{
		"--url", srv.URL,
		"--instance", "7",
		"--token-file", tokenFile,
		"--uid", "acct-42",
		"--interval", "2m",
		"--ttl", "10m",
		"--once",
	})
	if err != nil {
		t.Fatalf("parseWorkBuddyPusherFlags: %v", err)
	}
	if cfg.PushToken != "wbt_test_secret_123" || cfg.InstanceID != 7 || cfg.AccountUID != "acct-42" || cfg.Interval != 2*time.Minute || !cfg.Once {
		t.Fatalf("unexpected cfg: %+v", cfg)
	}

	if err := pushWorkBuddyDeviceToken(context.Background(), srv.Client(), cfg, "v3:native-tok#0#abc"); err != nil {
		t.Fatalf("pushWorkBuddyDeviceToken: %v", err)
	}
	if gotPath != "/admin/api/instances/7/workbuddy/accounts/acct-42/device-token" {
		t.Fatalf("path = %q", gotPath)
	}
	if gotAuth != "Bearer wbt_test_secret_123" {
		t.Fatalf("Authorization = %q", gotAuth)
	}
	if gotBody["token"] != "v3:native-tok#0#abc" || gotBody["platform"] != cfg.Platform {
		t.Fatalf("body = %+v", gotBody)
	}
}
