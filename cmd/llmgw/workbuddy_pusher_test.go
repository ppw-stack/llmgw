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
	pushToken := os.Getenv("WORKBUDDY_TEST_PUSH_TOKEN")
	if pushToken == "" {
		pushToken = "wbt_test_secret_" + t.Name()
	}
	deviceToken := os.Getenv("WORKBUDDY_TEST_DEVICE_TOKEN")
	if deviceToken == "" {
		deviceToken = "v3:fixture-" + t.Name()
	}
	tokenFile := filepath.Join(t.TempDir(), "push.tok")
	if err := os.WriteFile(tokenFile, []byte(pushToken+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	var gotPath, gotAuth string
	var gotBody map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		gotAuth = r.Header.Get("Authorization")
		raw, _ := io.ReadAll(r.Body)
		if err := json.Unmarshal(raw, &gotBody); err != nil {
			t.Errorf("unmarshal request body: %v", err)
		}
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
	if cfg.PushToken != pushToken || cfg.InstanceID != 7 || cfg.AccountUID != "acct-42" || cfg.Interval != 2*time.Minute || !cfg.Once {
		t.Fatalf("unexpected cfg: %+v", cfg)
	}

	if err := pushWorkBuddyDeviceToken(context.Background(), srv.Client(), cfg, deviceToken); err != nil {
		t.Fatalf("pushWorkBuddyDeviceToken: %v", err)
	}
	if gotPath != "/admin/api/instances/7/workbuddy/accounts/acct-42/device-token" {
		t.Fatalf("path = %q", gotPath)
	}
	if gotAuth != "Bearer "+pushToken {
		t.Fatalf("Authorization = %q", gotAuth)
	}
	if gotBody["token"] != deviceToken || gotBody["platform"] != cfg.Platform {
		t.Fatalf("body = %+v", gotBody)
	}
}
