package workbuddy

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestCleanDeviceTokenValidation(t *testing.T) {
	t.Parallel()

	// Accepts standard v3 token and trims surrounding whitespace.
	got, err := CleanDeviceToken("  v3:abc123#0#def456 \n")
	if err != nil || got != "v3:abc123#0#def456" {
		t.Fatalf("CleanDeviceToken plain = (%q, %v)", got, err)
	}

	// Accepts JSON formats used by HTTP feeders.
	got, err = CleanDeviceToken(`{"token":"v3:json-tok#0#xyz"}`)
	if err != nil || got != "v3:json-tok#0#xyz" {
		t.Fatalf("CleanDeviceToken json token = (%q, %v)", got, err)
	}
	got, err = CleanDeviceToken(`{"device_token":"v3:dt-tok#0#xyz"}`)
	if err != nil || got != "v3:dt-tok#0#xyz" {
		t.Fatalf("CleanDeviceToken json device_token = (%q, %v)", got, err)
	}

	// Accepts 32 KiB realistic 5.13.x tokens (issue #441 regression guard).
	large := "v3:" + strings.Repeat("A", 32*1024)
	if got, err = CleanDeviceToken(large); err != nil || len(got) != len(large) {
		t.Fatalf("CleanDeviceToken 32KiB failed: len=%d err=%v", len(got), err)
	}

	// Rejects oversized (> 64 KiB) tokens.
	tooBig := "v3:" + strings.Repeat("B", DefaultDeviceTokenMaxLen)
	if _, err = CleanDeviceToken(tooBig); err != ErrDeviceTokenTooLarge {
		t.Fatalf("expected ErrDeviceTokenTooLarge, got %v", err)
	}

	// Rejects control characters, newlines, and spaces inside token.
	for _, bad := range []string{"", "   ", "v3:foo bar", "v3:foo\r\nX-Inject: 1", "v3:中文"} {
		if _, err = CleanDeviceToken(bad); err == nil {
			t.Fatalf("expected CleanDeviceToken(%q) to fail", bad)
		}
	}
}

func TestDeviceTokenResolutionPriorityAndStrictIsolation(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 29, 12, 0, 0, 0, time.UTC)
	mgr := NewDeviceTokenManager(t.TempDir(), nil)
	mgr.now = func() time.Time { return now }
	mgr.hostOS = "linux"
	mgr.hostArch = "amd64"

	mgr.ConfigureInstance("wb", DeviceTokenConfig{
		SDKEnabled: true,
		FeederURL:  "http://feeder.example",
	}, map[string]string{
		"uid-isolated": "prof-a",
	})

	// Populate SDK default, Feeder default, Feeder profile, and global push.
	mgr.mu.Lock()
	st := mgr.instances["wb"]
	st.sdkTokens[defaultTokenSlotKey] = &cachedDeviceToken{token: "v3:sdk-default", updatedAt: now, expiresAt: now.Add(15 * time.Minute)}
	st.feederTokens[defaultTokenSlotKey] = &cachedDeviceToken{token: "v3:feeder-default", updatedAt: now, expiresAt: now.Add(15 * time.Minute)}
	st.feederTokens["prof-a"] = &cachedDeviceToken{token: "v3:feeder-prof-a", updatedAt: now, expiresAt: now.Add(15 * time.Minute)}
	mgr.mu.Unlock()

	// Normal account (no profile) gets SDK default before Feeder default.
	if tok, src := mgr.ResolveDeviceToken("wb", "uid-1", ""); tok != "v3:sdk-default" || src != "sdk" {
		t.Fatalf("resolve default = (%q, %q), want (v3:sdk-default, sdk)", tok, src)
	}

	// Global push overrides SDK default for normal accounts.
	if err := mgr.Push("wb", "", "v3:push-global", 10*time.Minute); err != nil {
		t.Fatalf("Push global: %v", err)
	}
	if tok, src := mgr.ResolveDeviceToken("wb", "uid-1", ""); tok != "v3:push-global" || src != "push_global" {
		t.Fatalf("resolve with global push = (%q, %q)", tok, src)
	}

	// Account with explicit profile uses its dedicated profile slot.
	if tok, src := mgr.ResolveDeviceToken("wb", "uid-isolated", "prof-a"); tok != "v3:feeder-prof-a" || src != "feeder_profile" {
		t.Fatalf("resolve profile = (%q, %q)", tok, src)
	}

	// Strict isolation: account with explicit missing profile MUST NOT fall back to global push or default SDK.
	if tok, src := mgr.ResolveDeviceToken("wb", "uid-missing", "prof-missing"); tok != "" || src != "" {
		t.Fatalf("missing profile leaked fallback token: (%q, %q)", tok, src)
	}

	// Per-account push overrides even a dedicated profile.
	if err := mgr.Push("wb", "uid-isolated", "v3:push-acct", 10*time.Minute); err != nil {
		t.Fatalf("Push per-account: %v", err)
	}
	if tok, src := mgr.ResolveDeviceToken("wb", "uid-isolated", "prof-a"); tok != "v3:push-acct" || src != "push_account" {
		t.Fatalf("resolve per-account push = (%q, %q)", tok, src)
	}

	// Status view must never expose raw tokens.
	view := mgr.Status("wb", []StoredAuth{
		{Account: Account{UID: "uid-1"}},
		{Account: Account{UID: "uid-isolated"}, DeviceTokenProfile: "prof-a"},
	})
	rawJSON, err := json.Marshal(view)
	if err != nil {
		t.Fatalf("marshal status view: %v", err)
	}
	for _, secret := range []string{"v3:sdk-default", "v3:push-global", "v3:push-acct", "v3:feeder-prof-a"} {
		if strings.Contains(string(rawJSON), secret) {
			t.Fatalf("Status view leaked raw token %q", secret)
		}
	}
	if view.TokenPrefix != "v3:p…" || !view.Ready {
		t.Fatalf("unexpected status view: %+v", view)
	}
}

func TestDeviceTokenFeederFetchAuthSSRFAndRedirect(t *testing.T) {
	t.Parallel()
	var authHeader, keyHeader atomic.Value
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		authHeader.Store(r.Header.Get("Authorization"))
		keyHeader.Store(r.Header.Get("X-Feeder-Key"))
		switch r.URL.Path {
		case "/token":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"token":"v3:feeder-main#0#aaa"}`))
		case "/token/acct-1":
			_, _ = w.Write([]byte("v3:feeder-acct-1#0#bbb\n"))
		case "/redirect/token":
			http.Redirect(w, r, "/token", http.StatusFound)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	// 1. Private address blocked when AllowPrivateFeeder is false.
	mgrBlocked := NewDeviceTokenManager(t.TempDir(), nil)
	mgrBlocked.ConfigureInstance("wb-blocked", DeviceTokenConfig{
		FeederURL:          srv.URL,
		FeederAPIKey:       "secret-key",
		AllowPrivateFeeder: false,
	}, nil)
	mgrBlocked.feederTick(context.Background())
	if tok, _ := mgrBlocked.ResolveDeviceToken("wb-blocked", "u1", ""); tok != "" {
		t.Fatalf("expected loopback feeder to be blocked, got %q", tok)
	}
	stBlocked := mgrBlocked.Status("wb-blocked", nil)
	if stBlocked.Feeder == nil || stBlocked.Feeder.LastError == "" {
		t.Fatalf("expected private address error recorded, got %+v", stBlocked.Feeder)
	}

	// 2. Succeeds when AllowPrivateFeeder is true, fetching both default & profile.
	mgr := NewDeviceTokenManager(t.TempDir(), nil)
	mgr.ConfigureInstance("wb", DeviceTokenConfig{
		FeederURL:          srv.URL,
		FeederAPIKey:       "secret-key",
		AllowPrivateFeeder: true,
	}, map[string]string{"u-prof": "acct-1"})
	mgr.feederTick(context.Background())

	if got, _ := authHeader.Load().(string); got != "Bearer secret-key" {
		t.Fatalf("Authorization = %q, want Bearer secret-key", got)
	}
	if got, _ := keyHeader.Load().(string); got != "secret-key" {
		t.Fatalf("X-Feeder-Key = %q, want secret-key", got)
	}
	if tok, src := mgr.ResolveDeviceToken("wb", "u-default", ""); tok != "v3:feeder-main#0#aaa" || src != "feeder" {
		t.Fatalf("default feeder resolve = (%q, %q)", tok, src)
	}
	if tok, src := mgr.ResolveDeviceToken("wb", "u-prof", "acct-1"); tok != "v3:feeder-acct-1#0#bbb" || src != "feeder_profile" {
		t.Fatalf("profile feeder resolve = (%q, %q)", tok, src)
	}

	// 3. Redirects are rejected so API keys are never forwarded.
	mgrRedir := NewDeviceTokenManager(t.TempDir(), nil)
	mgrRedir.ConfigureInstance("wb-redir", DeviceTokenConfig{
		FeederURL:          srv.URL + "/redirect",
		FeederAPIKey:       "secret-key",
		AllowPrivateFeeder: true,
	}, nil)
	mgrRedir.feederTick(context.Background())
	if tok, _ := mgrRedir.ResolveDeviceToken("wb-redir", "u1", ""); tok != "" {
		t.Fatalf("expected redirect to fail, got token %q", tok)
	}
}

func TestSDKBootstrapDownloadVerifyAndExtract(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("darwin mock extraction test runs on unix")
	}

	// Build a realistic mock macOS zip containing native/turing-sdk/.
	var zipBuf bytes.Buffer
	zw := zip.NewWriter(&zipBuf)
	addZipFile := func(name string, body []byte) {
		t.Helper()
		w, err := zw.Create(name)
		if err != nil {
			t.Fatalf("zip create %s: %v", name, err)
		}
		if _, err := w.Write(body); err != nil {
			t.Fatalf("zip write %s: %v", name, err)
		}
	}
	addZipFile("WorkBuddy.app/Contents/Resources/app.asar.unpacked/native/turing-sdk/index.cjs", []byte("module.exports = {};"))
	addZipFile("WorkBuddy.app/Contents/Resources/app.asar.unpacked/native/turing-sdk/build/Release/turing_sdk.node", []byte("mock-macho-binary"))
	addZipFile("WorkBuddy.app/Contents/Resources/app.asar.unpacked/native/turing-sdk/build/Release/turing-sdk-variant.json", []byte(`{"variant":"domestic"}`))
	if err := zw.Close(); err != nil {
		t.Fatalf("zip close: %v", err)
	}
	zipBytes := zipBuf.Bytes()
	zipSum := sha256.Sum256(zipBytes)
	zipSHA := hex.EncodeToString(zipSum[:])

	// Build a mock Node darwin-arm64 tar.gz containing bin/node.
	var tgzBuf bytes.Buffer
	gw := gzip.NewWriter(&tgzBuf)
	tw := tar.NewWriter(gw)
	nodeBody := []byte("#!/bin/sh\necho ok\n")
	if err := tw.WriteHeader(&tar.Header{
		Name: "node-v" + officialNodeVersion + "-darwin-arm64/bin/node",
		Mode: 0o755,
		Size: int64(len(nodeBody)),
	}); err != nil {
		t.Fatalf("tar header: %v", err)
	}
	if _, err := tw.Write(nodeBody); err != nil {
		t.Fatalf("tar write: %v", err)
	}
	if err := tw.Close(); err != nil {
		t.Fatalf("tar close: %v", err)
	}
	if err := gw.Close(); err != nil {
		t.Fatalf("gzip close: %v", err)
	}
	tgzBytes := tgzBuf.Bytes()
	tgzSum := sha256.Sum256(tgzBytes)
	tgzSHA := hex.EncodeToString(tgzSum[:])

	var tamperZIP atomic.Bool
	var badHost atomic.Bool
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/v2/update":
			dlURL := srv.URL + "/cdn/WorkBuddy-darwin-arm64.zip"
			if badHost.Load() {
				dlURL = "https://evil.example/WorkBuddy.zip"
			}
			if err := json.NewEncoder(w).Encode(workBuddyUpdateFeed{
				Version:        "5.13.2.46730741",
				ProductVersion: "5.13.2.46730741",
				URL:            dlURL,
				SHA256Hash:     zipSHA,
			}); err != nil {
				t.Errorf("encode update feed: %v", err)
			}
		case r.URL.Path == "/cdn/WorkBuddy-darwin-arm64.zip":
			if tamperZIP.Load() {
				_, _ = w.Write([]byte("corrupted"))
				return
			}
			_, _ = w.Write(zipBytes)
		case r.URL.Path == "/node/SHASUMS256.txt":
			_, _ = io.WriteString(w, tgzSHA+"  node-v"+officialNodeVersion+"-darwin-arm64.tar.gz\n")
		case r.URL.Path == "/node/node-v"+officialNodeVersion+"-darwin-arm64.tar.gz":
			_, _ = w.Write(tgzBytes)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	newTestMgr := func() *DeviceTokenManager {
		m := NewDeviceTokenManager(t.TempDir(), nil)
		m.hostOS = "darwin"
		m.hostArch = "arm64"
		m.downloadClient = srv.Client()
		m.updateFeedBaseURL = srv.URL + "/v2/update"
		m.allowedDownloadPrefix = srv.URL + "/cdn/"
		m.nodeDistBaseURL = srv.URL + "/node"
		// Stub SDK execution so probe succeeds without a real native Mach-O binary.
		m.sdkExecFn = func(ctx context.Context, req sdkExecRequest) (string, error) {
			return "v3:mock-minted-token#0#abc", nil
		}
		return m
	}

	// 1. Rejects non-whitelisted CDN URL.
	badHost.Store(true)
	if _, err := newTestMgr().Bootstrap(context.Background(), true); err == nil || !strings.Contains(err.Error(), "official CDN") {
		t.Fatalf("expected CDN prefix rejection, got %v", err)
	}
	badHost.Store(false)

	// 2. Rejects tampered SHA-256 download.
	tamperZIP.Store(true)
	if _, err := newTestMgr().Bootstrap(context.Background(), true); err == nil || !strings.Contains(err.Error(), "SHA-256 mismatch") {
		t.Fatalf("expected SHA-256 mismatch error, got %v", err)
	}
	tamperZIP.Store(false)

	// 3. Happy path (only when clang is present on darwin; otherwise test extraction helpers directly).
	if runtime.GOOS == "darwin" {
		mgr := newTestMgr()
		info, err := mgr.Bootstrap(context.Background(), true)
		if err != nil {
			t.Fatalf("Bootstrap failed: %v", err)
		}
		if !info.Installed || info.WorkBuddyVer != "5.13.2.46730741" || info.Variant != "domestic" {
			t.Fatalf("unexpected ManagedSDKInfo: %+v", info)
		}
		if !fileExistsRegular(filepath.Join(info.SDKDir, "build", "Release", "turing_sdk.node")) {
			t.Fatal("turing_sdk.node was not extracted")
		}
		if !fileExistsRegular(info.NodeBinaryPath) {
			t.Fatal("node binary was not extracted")
		}
		// Reload from manifest.json on a fresh manager pointing at the same dataDir.
		mgr2 := NewDeviceTokenManager(mgr.dataDir, nil)
		mgr2.hostOS = "darwin"
		mgr2.hostArch = "arm64"
		loaded, ok := mgr2.ManagedSDK()
		if !ok || loaded.WorkBuddyVer != "5.13.2.46730741" {
			t.Fatalf("reload ManagedSDK failed: ok=%v info=%+v", ok, loaded)
		}
	}
}

func TestNativeSDKRunnerExecAndEnvIsolation(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell mock node script runs on unix")
	}

	// Set a fake secret in parent env and assert the subprocess does not receive it.
	t.Setenv("LLMGW_TEST_SECRET_MUST_NOT_LEAK", "top-secret-value")

	root := t.TempDir()
	sdkDir := filepath.Join(root, "turing-sdk", "native", "turing-sdk")
	if err := os.MkdirAll(filepath.Join(sdkDir, "build", "Release"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(sdkDir, "build", "Release", "turing_sdk.node"), []byte("dummy"), 0o644); err != nil {
		t.Fatal(err)
	}

	// Create a mock node binary that verifies the parent secret is absent and
	// writes a v3 token into TURING_OUT_FILE.
	mockNode := filepath.Join(root, "mock-node.sh")
	script := `#!/bin/sh
set -e
if [ -n "$LLMGW_TEST_SECRET_MUST_NOT_LEAK" ]; then
  echo "secret leaked" >&2
  exit 9
fi
printf '{"ok":true,"token":"v3:isolated-subproc#0#ok"}' > "$TURING_OUT_FILE"
`
	if err := os.WriteFile(mockNode, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}

	mgr := NewDeviceTokenManager(root, nil)
	info := &ManagedSDKInfo{
		Installed:      true,
		SDKDir:         sdkDir,
		NodeBinaryPath: mockNode,
	}
	tok, err := mgr.execManagedSDK(context.Background(), sdkExecRequest{
		mode: "token",
		info: info,
	})
	if err != nil {
		t.Fatalf("execManagedSDK failed: %v", err)
	}
	if tok != "v3:isolated-subproc#0#ok" {
		t.Fatalf("got token %q, want v3:isolated-subproc#0#ok", tok)
	}
}
