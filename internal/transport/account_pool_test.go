package transport

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/pw/llmgw/internal/config"
	"github.com/pw/llmgw/internal/ingress"
	"github.com/pw/llmgw/internal/router"
	"github.com/pw/llmgw/internal/store"
	"github.com/pw/llmgw/internal/workbuddy"
)

// Account tokens are injected via environment so no credential-shaped literal
// lives in the test source. When the env var is missing the tests fall back to
// fixed, non-credential placeholder tokens: these tests only assert request
// headers against a local httptest upstream, so placeholder values are enough
// to keep the account-pool isolation regression tests executable everywhere.
func testAccountToken(t *testing.T, envName string) string {
	t.Helper()
	if v := os.Getenv(envName); v != "" {
		return v
	}
	switch envName {
	case "LLMGW_TEST_ACCOUNT_TOKEN_A":
		return "test-account-a"
	case "LLMGW_TEST_ACCOUNT_TOKEN_B":
		return "test-account-b"
	case "LLMGW_TEST_ACCOUNT_TOKEN_C":
		return "test-account-c"
	default:
		t.Fatalf("unsupported test account token env %s", envName)
		return ""
	}
}

func testAccountTokenA(t *testing.T) string {
	return testAccountToken(t, "LLMGW_TEST_ACCOUNT_TOKEN_A")
}

func testAccountTokenB(t *testing.T) string {
	return testAccountToken(t, "LLMGW_TEST_ACCOUNT_TOKEN_B")
}

func testAccountTokenC(t *testing.T) string {
	return testAccountToken(t, "LLMGW_TEST_ACCOUNT_TOKEN_C")
}

func newMultiAccountForwarder(t *testing.T, upstreamURL string) (*Forwarder, []router.Target) {
	t.Helper()
	cfg := &config.Config{
		Instances: []config.Instance{{
			Name:      "wb",
			APIKey:    testAccountTokenA(t),
			APIKeys:   []string{testAccountTokenA(t), testAccountTokenB(t)},
			Endpoints: []config.Endpoint{{Protocol: config.ProtocolOpenAI, BaseURL: upstreamURL}},
			Models:    []string{"upstream-m"},
		}},
		Models: []config.Model{{
			Name:      "m",
			Instances: []config.ModelInstance{{Name: "wb", Upstream: "upstream-m"}},
		}},
	}
	return newForwarderForConfig(t, cfg)
}

func newForwarderForConfig(t *testing.T, cfg *config.Config) (*Forwarder, []router.Target) {
	t.Helper()
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	rt := router.New()
	if err := rt.Reload(cfg); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "t.db"), logger)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	targets, err := rt.Resolve(config.ProtocolOpenAI, "m")
	if err != nil {
		t.Fatal(err)
	}
	return NewWithTimeout(rt, st, logger, 5*time.Second), targets
}

func TestMultiAccountIdentityHeaders(t *testing.T) {
	t.Parallel()
	type capturedRequest struct {
		auth, user, domain, enterprise, tenant string
	}
	var (
		mu   sync.Mutex
		seen []capturedRequest
	)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		seen = append(seen, capturedRequest{
			auth:       r.Header.Get("Authorization"),
			user:       r.Header.Get("X-User-Id"),
			domain:     r.Header.Get("X-Domain"),
			enterprise: r.Header.Get("X-Enterprise-Id"),
			tenant:     r.Header.Get("X-Tenant-Id"),
		})
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"choices":[]}`)
	}))
	defer upstream.Close()

	cfg := &config.Config{
		Instances: []config.Instance{{
			Name:    "wb",
			APIKey:  testAccountTokenA(t),
			APIKeys: []string{testAccountTokenA(t), testAccountTokenB(t)},
			Accounts: []config.AccountCredential{
				{Token: testAccountTokenA(t), UID: "u-a", Domain: "www.workbuddy.cn"},
				{Token: testAccountTokenB(t), UID: "u-b", EnterpriseID: "ent-b", Domain: "www.workbuddy.cn"},
			},
			Endpoints: []config.Endpoint{{Protocol: config.ProtocolOpenAI, BaseURL: upstream.URL}},
			Models:    []string{"upstream-m"},
		}},
		Models: []config.Model{{
			Name:      "m",
			Instances: []config.ModelInstance{{Name: "wb", Upstream: "upstream-m"}},
		}},
	}
	fw, targets := newForwarderForConfig(t, cfg)
	body := []byte(`{"model":"m","messages":[]}`)
	sessions := []string{"identity-a", "identity-b"}
	for i := 0; i < 2; i++ {
		req := httptest.NewRequest(http.MethodPost, "/openai/v1/chat/completions", bytes.NewReader(body))
		req.Header.Set("X-Session-Id", sessions[i])
		// A caller must not be able to pin one account's identity headers onto
		// another account's request; the selected account wins.
		req.Header.Set("X-User-Id", "fixed-user")
		req.Header.Set("X-Enterprise-Id", "fixed-ent")
		req.Header.Set("X-Tenant-Id", "fixed-ent")
		req.Header.Set("X-Domain", "fixed.domain")
		rec := httptest.NewRecorder()
		fw.Forward(rec, req, Request{
			Protocol:  config.ProtocolOpenAI,
			Meta:      ingress.Meta{Model: "m", RawBody: body},
			Targets:   targets,
			APIKeyID:  1,
			RequestID: "req",
		})
		if rec.Code != http.StatusOK {
			t.Fatalf("call %d status = %d body=%s", i, rec.Code, rec.Body.String())
		}
	}
	mu.Lock()
	defer mu.Unlock()
	if len(seen) != 2 {
		t.Fatalf("upstream calls = %d", len(seen))
	}
	first, second := seen[0], seen[1]
	if first.auth != "Bearer "+testAccountTokenA(t) || first.user != "u-a" || first.domain != "www.workbuddy.cn" ||
		first.enterprise != "" || first.tenant != "" {
		t.Fatalf("first account headers = %+v", first)
	}
	if second.auth != "Bearer "+testAccountTokenB(t) || second.user != "u-b" || second.domain != "www.workbuddy.cn" ||
		second.enterprise != "ent-b" || second.tenant != "ent-b" {
		t.Fatalf("second account headers = %+v", second)
	}
}

func TestMultiAccountExpiringCreditsPriority(t *testing.T) {
	t.Parallel()
	now := time.Now()
	tokenB := testAccountTokenB(t)
	var (
		mu          sync.Mutex
		seen        []string
		failSoonest bool
	)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		auth := r.Header.Get("Authorization")
		mu.Lock()
		seen = append(seen, auth)
		fail := failSoonest
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		if auth == "Bearer "+tokenB && fail {
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = io.WriteString(w, `{"error":{"message":"boom"}}`)
			return
		}
		_, _ = io.WriteString(w, `{"choices":[]}`)
	}))
	defer upstream.Close()

	cfg := &config.Config{
		Instances: []config.Instance{{
			Name:    "wb",
			APIKey:  testAccountTokenA(t),
			APIKeys: []string{testAccountTokenA(t), testAccountTokenB(t), testAccountTokenC(t)},
			Accounts: []config.AccountCredential{
				{Token: testAccountTokenA(t), UID: "u-a", CreditsExpireAt: now.Add(48 * time.Hour)},
				{Token: testAccountTokenB(t), UID: "u-b", CreditsExpireAt: now.Add(2 * time.Hour)},
				{Token: testAccountTokenC(t), UID: "u-c"},
			},
			Endpoints: []config.Endpoint{{Protocol: config.ProtocolOpenAI, BaseURL: upstream.URL}},
			Models:    []string{"upstream-m"},
		}},
		Models: []config.Model{{
			Name:      "m",
			Instances: []config.ModelInstance{{Name: "wb", Upstream: "upstream-m"}},
		}},
	}
	fw, targets := newForwarderForConfig(t, cfg)
	body := []byte(`{"model":"m","messages":[]}`)
	for i := 0; i < 2; i++ {
		req := httptest.NewRequest(http.MethodPost, "/openai/v1/chat/completions", bytes.NewReader(body))
		rec := httptest.NewRecorder()
		fw.Forward(rec, req, Request{
			Protocol:  config.ProtocolOpenAI,
			Meta:      ingress.Meta{Model: "m", RawBody: body},
			Targets:   targets,
			APIKeyID:  1,
			RequestID: "req",
		})
		if rec.Code != http.StatusOK {
			t.Fatalf("call %d status = %d body=%s", i, rec.Code, rec.Body.String())
		}
	}
	mu.Lock()
	firstTwo := append([]string(nil), seen...)
	if !failSoonest {
		failSoonest = true
	}
	mu.Unlock()
	if len(firstTwo) != 2 || firstTwo[0] != "Bearer "+testAccountTokenB(t) || firstTwo[1] != "Bearer "+testAccountTokenB(t) {
		t.Fatalf("requests did not prioritize the soonest-expiring account: %v", firstTwo)
	}

	req := httptest.NewRequest(http.MethodPost, "/openai/v1/chat/completions", bytes.NewReader(body))
	rec := httptest.NewRecorder()
	fw.Forward(rec, req, Request{
		Protocol:  config.ProtocolOpenAI,
		Meta:      ingress.Meta{Model: "m", RawBody: body},
		Targets:   targets,
		APIKeyID:  1,
		RequestID: "req",
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("fallback status = %d body=%s", rec.Code, rec.Body.String())
	}
	mu.Lock()
	final := append([]string(nil), seen...)
	mu.Unlock()
	if len(final) != 4 || final[2] != "Bearer "+testAccountTokenB(t) || final[3] != "Bearer "+testAccountTokenA(t) {
		t.Fatalf("fallback order = %v, want %s then %s", final, testAccountTokenB(t), testAccountTokenA(t))
	}
}

func TestMultiAccountStickySession(t *testing.T) {
	t.Parallel()
	now := time.Now()
	tokenA := testAccountTokenA(t)
	var (
		mu    sync.Mutex
		seen  []string
		failA bool
	)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		auth := r.Header.Get("Authorization")
		mu.Lock()
		seen = append(seen, auth)
		fail := failA
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		if auth == "Bearer "+tokenA && fail {
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = io.WriteString(w, `{"error":{"message":"boom"}}`)
			return
		}
		_, _ = io.WriteString(w, `{"choices":[]}`)
	}))
	defer upstream.Close()

	cfg := &config.Config{
		Instances: []config.Instance{{
			Name:    "wb",
			APIKey:  testAccountTokenA(t),
			APIKeys: []string{testAccountTokenA(t), testAccountTokenB(t), testAccountTokenC(t)},
			Accounts: []config.AccountCredential{
				{Token: testAccountTokenA(t), UID: "u-a", CreditsExpireAt: now.Add(2 * time.Hour)},
				{Token: testAccountTokenB(t), UID: "u-b", CreditsExpireAt: now.Add(2 * time.Hour)},
				{Token: testAccountTokenC(t), UID: "u-c", CreditsExpireAt: now.Add(48 * time.Hour)},
			},
			Endpoints: []config.Endpoint{{Protocol: config.ProtocolOpenAI, BaseURL: upstream.URL}},
			Models:    []string{"upstream-m"},
		}},
		Models: []config.Model{{
			Name:      "m",
			Instances: []config.ModelInstance{{Name: "wb", Upstream: "upstream-m"}},
		}},
	}
	fw, targets := newForwarderForConfig(t, cfg)
	body := []byte(`{"model":"m","messages":[]}`)
	call := func() int {
		req := httptest.NewRequest(http.MethodPost, "/openai/v1/chat/completions", bytes.NewReader(body))
		req.Header.Set("X-Session-Id", "conv-sticky-1")
		rec := httptest.NewRecorder()
		fw.Forward(rec, req, Request{
			Protocol:  config.ProtocolOpenAI,
			Meta:      ingress.Meta{Model: "m", RawBody: body},
			Targets:   targets,
			APIKeyID:  1,
			RequestID: "req",
		})
		return rec.Code
	}

	// Both accounts share the earliest expiry; without stickiness rotation
	// would alternate between them. The session must pin to one account.
	if call() != http.StatusOK || call() != http.StatusOK {
		t.Fatal("sticky calls failed")
	}
	mu.Lock()
	firstTwo := append([]string(nil), seen...)
	mu.Unlock()
	if len(firstTwo) != 2 || firstTwo[0] != firstTwo[1] || firstTwo[0] != "Bearer "+testAccountTokenA(t) {
		t.Fatalf("sticky session did not keep one account: %v", firstTwo)
	}

	// When the pinned account fails, the request falls back to the next
	// eligible account and the session re-pins to it.
	mu.Lock()
	failA = true
	mu.Unlock()
	if call() != http.StatusOK {
		t.Fatal("fallback call failed")
	}
	mu.Lock()
	afterFail := append([]string(nil), seen...)
	mu.Unlock()
	if len(afterFail) != 4 || afterFail[2] != "Bearer "+testAccountTokenA(t) || afterFail[3] != "Bearer "+testAccountTokenB(t) {
		t.Fatalf("fallback attempt sequence = %v", afterFail)
	}
	mu.Lock()
	failA = false
	mu.Unlock()
	if call() != http.StatusOK {
		t.Fatal("re-pinned call failed")
	}
	mu.Lock()
	final := append([]string(nil), seen...)
	mu.Unlock()
	if len(final) != 5 || final[4] != "Bearer "+testAccountTokenB(t) {
		t.Fatalf("session did not re-pin to fallback account: %v", final)
	}
}

func TestMultiAccountRoundRobin(t *testing.T) {
	t.Parallel()
	var (
		mu   sync.Mutex
		seen []string
	)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		seen = append(seen, r.Header.Get("Authorization"))
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"choices":[]}`)
	}))
	defer upstream.Close()

	fw, targets := newMultiAccountForwarder(t, upstream.URL)
	if len(targets) != 1 || len(targets[0].Keys) != 2 {
		t.Fatalf("targets = %+v", targets)
	}
	body := []byte(`{"model":"m","messages":[]}`)
	sessions := []string{"conv-a", "conv-b", "conv-c", "conv-d"}
	for i := 0; i < 4; i++ {
		req := httptest.NewRequest(http.MethodPost, "/openai/v1/chat/completions", bytes.NewReader(body))
		req.Header.Set("X-Session-Id", sessions[i])
		rec := httptest.NewRecorder()
		fw.Forward(rec, req, Request{
			Protocol:  config.ProtocolOpenAI,
			Meta:      ingress.Meta{Model: "m", RawBody: body},
			Targets:   targets,
			APIKeyID:  1,
			RequestID: "req",
		})
		if rec.Code != http.StatusOK {
			t.Fatalf("call %d status = %d body=%s", i, rec.Code, rec.Body.String())
		}
	}
	mu.Lock()
	defer mu.Unlock()
	if len(seen) != 4 {
		t.Fatalf("upstream calls = %d", len(seen))
	}
	want := []string{
		"Bearer " + testAccountTokenA(t),
		"Bearer " + testAccountTokenB(t),
		"Bearer " + testAccountTokenA(t),
		"Bearer " + testAccountTokenB(t),
	}
	for i, got := range seen {
		if got != want[i] {
			t.Fatalf("call %d auth = %q, want %q (all=%v)", i, got, want[i], seen)
		}
	}
}

func TestMultiAccountFallsBackToNextAccount(t *testing.T) {
	t.Parallel()
	tokenA := testAccountTokenA(t)
	var (
		mu   sync.Mutex
		seen []string
	)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		auth := r.Header.Get("Authorization")
		mu.Lock()
		seen = append(seen, auth)
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		if auth == "Bearer "+tokenA {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = io.WriteString(w, `{"error":{"message":"account a expired"}}`)
			return
		}
		_, _ = io.WriteString(w, `{"choices":[]}`)
	}))
	defer upstream.Close()

	fw, targets := newMultiAccountForwarder(t, upstream.URL)
	body := []byte(`{"model":"m","messages":[]}`)
	req := httptest.NewRequest(http.MethodPost, "/openai/v1/chat/completions", bytes.NewReader(body))
	rec := httptest.NewRecorder()
	fw.Forward(rec, req, Request{
		Protocol:  config.ProtocolOpenAI,
		Meta:      ingress.Meta{Model: "m", RawBody: body},
		Targets:   targets,
		APIKeyID:  1,
		RequestID: "req",
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d body=%s", rec.Code, rec.Body.String())
	}
	mu.Lock()
	defer mu.Unlock()
	if len(seen) != 2 || seen[0] != "Bearer "+testAccountTokenA(t) || seen[1] != "Bearer "+testAccountTokenB(t) {
		t.Fatalf("authorizations = %v", seen)
	}
	if strings.Contains(rec.Body.String(), "expired") {
		t.Fatalf("body should be the successful answer: %s", rec.Body.String())
	}
}

func TestMultiAccountDeviceHeadersAndPerAccountProxy(t *testing.T) {
	t.Parallel()
	var (
		mu             sync.Mutex
		proxyHits      = map[string][]string{}
		deviceHeaders  = map[string]string{}
		channelHeaders = map[string]string{}
		nameHeaders    = map[string]string{}
	)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		uid := r.Header.Get("X-User-Id")
		mu.Lock()
		deviceHeaders[uid] = r.Header.Get("X-Device-Id")
		channelHeaders[uid] = r.Header.Get("X-Channel-Device-Id")
		nameHeaders[uid] = r.Header.Get("X-Device-Name")
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"choices":[]}`)
	}))
	defer upstream.Close()

	makeProxy := func(label string) *httptest.Server {
		return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			proxyHits[label] = append(proxyHits[label], r.Header.Get("X-User-Id"))
			mu.Unlock()
			outReq, err := http.NewRequestWithContext(r.Context(), r.Method, r.URL.String(), r.Body)
			if err != nil {
				http.Error(w, err.Error(), http.StatusBadGateway)
				return
			}
			outReq.Header = r.Header.Clone()
			resp, err := http.DefaultTransport.RoundTrip(outReq)
			if err != nil {
				http.Error(w, err.Error(), http.StatusBadGateway)
				return
			}
			defer resp.Body.Close()
			for k, vs := range resp.Header {
				for _, v := range vs {
					w.Header().Add(k, v)
				}
			}
			w.WriteHeader(resp.StatusCode)
			_, _ = io.Copy(w, resp.Body)
		}))
	}
	proxyA := makeProxy("proxy-a")
	defer proxyA.Close()
	proxyB := makeProxy("proxy-b")
	defer proxyB.Close()

	cfg := &config.Config{
		Instances: []config.Instance{{
			Name:   "wb",
			APIKey: testAccountTokenA(t),
			Accounts: []config.AccountCredential{
				{
					Token:      testAccountTokenA(t),
					UID:        "u-a",
					Domain:     "www.workbuddy.cn",
					DeviceID:   "dev-a",
					DeviceName: "DESKTOP A1",
					ProxyURL:   proxyA.URL,
				},
				{
					Token:      testAccountTokenB(t),
					UID:        "u-b",
					Domain:     "www.workbuddy.cn",
					DeviceID:   "dev-b",
					DeviceName: "DESKTOP B2",
					ProxyURL:   proxyB.URL,
				},
			},
			Endpoints: []config.Endpoint{{Protocol: config.ProtocolOpenAI, BaseURL: upstream.URL}},
			Models:    []string{"upstream-m"},
		}},
		Models: []config.Model{{
			Name:      "m",
			Instances: []config.ModelInstance{{Name: "wb", Upstream: "upstream-m"}},
		}},
	}
	fw, targets := newForwarderForConfig(t, cfg)
	body := []byte(`{"model":"m","messages":[]}`)
	for i, sid := range []string{"conv-1", "conv-2"} {
		req := httptest.NewRequest(http.MethodPost, "/openai/v1/chat/completions", bytes.NewReader(body))
		req.Header.Set("X-Session-Id", sid)
		rec := httptest.NewRecorder()
		fw.Forward(rec, req, Request{
			Protocol:  config.ProtocolOpenAI,
			Meta:      ingress.Meta{Model: "m", RawBody: body},
			Targets:   targets,
			APIKeyID:  1,
			RequestID: "req-" + sid,
		})
		if rec.Code != http.StatusOK {
			t.Fatalf("call %d status = %d body=%s", i, rec.Code, rec.Body.String())
		}
	}

	mu.Lock()
	defer mu.Unlock()
	if len(proxyHits["proxy-a"]) != 1 || proxyHits["proxy-a"][0] != "u-a" {
		t.Fatalf("proxy-a hits = %v, want [u-a]", proxyHits["proxy-a"])
	}
	if len(proxyHits["proxy-b"]) != 1 || proxyHits["proxy-b"][0] != "u-b" {
		t.Fatalf("proxy-b hits = %v, want [u-b]", proxyHits["proxy-b"])
	}
	if deviceHeaders["u-a"] != "dev-a" || channelHeaders["u-a"] != "dev-a" || nameHeaders["u-a"] != "DESKTOP%20A1" {
		t.Fatalf("u-a device headers = %q / %q / %q", deviceHeaders["u-a"], channelHeaders["u-a"], nameHeaders["u-a"])
	}
	if deviceHeaders["u-b"] != "dev-b" || channelHeaders["u-b"] != "dev-b" || nameHeaders["u-b"] != "DESKTOP%20B2" {
		t.Fatalf("u-b device headers = %q / %q / %q", deviceHeaders["u-b"], channelHeaders["u-b"], nameHeaders["u-b"])
	}
}

func TestMultiAccountQuarantines401AndSkipsDeadAccounts(t *testing.T) {
	t.Parallel()
	var (
		mu            sync.Mutex
		seenUIDs      []string
		hookTriggered = make(chan string, 4)
	)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		uid := r.Header.Get("X-User-Id")
		mu.Lock()
		seenUIDs = append(seenUIDs, uid)
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		if uid == "u-a" {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = io.WriteString(w, `{"error":{"message":"revoked"}}`)
			return
		}
		_, _ = io.WriteString(w, `{"choices":[]}`)
	}))
	defer upstream.Close()

	cfg := &config.Config{
		Instances: []config.Instance{{
			Name:   "wb",
			APIKey: testAccountTokenA(t),
			Accounts: []config.AccountCredential{
				{Token: testAccountTokenA(t), UID: "u-a"},
				{Token: testAccountTokenB(t), UID: "u-b"},
				{Token: testAccountTokenC(t), UID: "u-dead", SessionDead: true},
			},
			Endpoints: []config.Endpoint{{Protocol: config.ProtocolOpenAI, BaseURL: upstream.URL}},
			Models:    []string{"upstream-m"},
		}},
		Models: []config.Model{{
			Name:      "m",
			Instances: []config.ModelInstance{{Name: "wb", Upstream: "upstream-m"}},
		}},
	}
	fw, targets := newForwarderForConfig(t, cfg)
	fw.SetAccountUnauthorizedHook(func(_ context.Context, instance, uid string) {
		hookTriggered <- instance + ":" + uid
	})
	body := []byte(`{"model":"m","messages":[]}`)

	// First request hits u-a (401 -> quarantined) and falls back to u-b (200).
	// u-dead is never touched.
	for i := 0; i < 2; i++ {
		req := httptest.NewRequest(http.MethodPost, "/openai/v1/chat/completions", bytes.NewReader(body))
		req.Header.Set("X-Session-Id", "conv-unique-"+string(rune('0'+i)))
		rec := httptest.NewRecorder()
		fw.Forward(rec, req, Request{
			Protocol:  config.ProtocolOpenAI,
			Meta:      ingress.Meta{Model: "m", RawBody: body},
			Targets:   targets,
			APIKeyID:  1,
			RequestID: "req",
		})
		if rec.Code != http.StatusOK {
			t.Fatalf("call %d status = %d body=%s", i, rec.Code, rec.Body.String())
		}
	}

	select {
	case got := <-hookTriggered:
		if got != "wb:u-a" {
			t.Fatalf("unauthorized hook = %q, want wb:u-a", got)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("unauthorized hook did not fire")
	}

	mu.Lock()
	gotSeen := append([]string(nil), seenUIDs...)
	mu.Unlock()
	// Call 1 tried u-a -> u-b; Call 2 skipped quarantined u-a and dead u-dead,
	// going straight to u-b.
	if len(gotSeen) != 3 || gotSeen[0] != "u-a" || gotSeen[1] != "u-b" || gotSeen[2] != "u-b" {
		t.Fatalf("seen UIDs = %v, want [u-a u-b u-b]", gotSeen)
	}

	// When every account is marked dead, Forwarder returns 503 without calling upstream.
	deadCfg := &config.Config{
		Instances: []config.Instance{{
			Name:   "wb-dead",
			APIKey: testAccountTokenC(t),
			Accounts: []config.AccountCredential{
				{Token: testAccountTokenC(t), UID: "u-dead", SessionDead: true},
			},
			Endpoints: []config.Endpoint{{Protocol: config.ProtocolOpenAI, BaseURL: upstream.URL}},
			Models:    []string{"upstream-m"},
		}},
		Models: []config.Model{{
			Name:      "m",
			Instances: []config.ModelInstance{{Name: "wb-dead", Upstream: "upstream-m"}},
		}},
	}
	deadFW, deadTargets := newForwarderForConfig(t, deadCfg)
	req := httptest.NewRequest(http.MethodPost, "/openai/v1/chat/completions", bytes.NewReader(body))
	rec := httptest.NewRecorder()
	deadFW.Forward(rec, req, Request{
		Protocol:  config.ProtocolOpenAI,
		Meta:      ingress.Meta{Model: "m", RawBody: body},
		Targets:   deadTargets,
		APIKeyID:  1,
		RequestID: "req-dead",
	})
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("all-dead status = %d, want 503 body=%s", rec.Code, rec.Body.String())
	}
	mu.Lock()
	finalCount := len(seenUIDs)
	mu.Unlock()
	if finalCount != 3 {
		t.Fatalf("all-dead request should not hit upstream; seen=%v", seenUIDs)
	}
}

// TestMultiAccountHTTP2PerProxyIsolation reproduces Go's standard http2
// ClientConnPool bug where a single shared http.Transport keys HTTP/2
// connections only by host:port and ignores dynamic per-request ProxyFunc.
// With scoped per-(proxy, account) transports, two accounts talking to the
// same HTTPS/HTTP2 upstream through two different CONNECT proxies must each
// dial their own proxy and never share a TCP/TLS/HTTP2 connection.
func TestMultiAccountHTTP2PerProxyIsolation(t *testing.T) {
	t.Parallel()
	var (
		mu          sync.Mutex
		seenProtos  = map[string]int{}
		seenRemotes = map[string]string{}
	)
	upstream := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		uid := r.Header.Get("X-User-Id")
		mu.Lock()
		seenProtos[uid] = r.ProtoMajor
		seenRemotes[uid] = r.RemoteAddr
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"choices":[]}`)
	}))
	upstream.EnableHTTP2 = true
	upstream.StartTLS()
	defer upstream.Close()

	makeConnectProxy := func() (*httptest.Server, *atomic.Int32) {
		var (
			tunnels atomic.Int32
			connsMu sync.Mutex
			conns   []net.Conn
			closed  bool
			wg      sync.WaitGroup
		)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method != http.MethodConnect {
				http.Error(w, "connect only", http.StatusMethodNotAllowed)
				return
			}
			tunnels.Add(1)
			dst, err := net.DialTimeout("tcp", r.Host, 5*time.Second)
			if err != nil {
				http.Error(w, err.Error(), http.StatusBadGateway)
				return
			}
			hj, ok := w.(http.Hijacker)
			if !ok {
				dst.Close()
				http.Error(w, "no hijack", http.StatusInternalServerError)
				return
			}
			clientConn, _, err := hj.Hijack()
			if err != nil {
				dst.Close()
				return
			}
			connsMu.Lock()
			if closed {
				connsMu.Unlock()
				dst.Close()
				clientConn.Close()
				return
			}
			conns = append(conns, dst, clientConn)
			wg.Add(2)
			connsMu.Unlock()
			_, _ = clientConn.Write([]byte("HTTP/1.1 200 Connection Established\r\n\r\n"))
			go func() {
				defer wg.Done()
				defer dst.Close()
				defer clientConn.Close()
				_, _ = io.Copy(dst, clientConn)
			}()
			go func() {
				defer wg.Done()
				defer dst.Close()
				defer clientConn.Close()
				_, _ = io.Copy(clientConn, dst)
			}()
		}))
		t.Cleanup(func() {
			// Mark the proxy closed under the same lock that guards wg.Add so no
			// CONNECT handler can start copy goroutines after wg.Wait begins, then
			// close both ends of every hijacked tunnel so they unblock and exit.
			connsMu.Lock()
			closed = true
			for _, c := range conns {
				_ = c.Close()
			}
			connsMu.Unlock()
			srv.Close()
			wg.Wait()
		})
		return srv, &tunnels
	}

	proxyA, tunnelsA := makeConnectProxy()
	proxyB, tunnelsB := makeConnectProxy()

	cfg := &config.Config{
		Instances: []config.Instance{{
			Name:   "wb",
			APIKey: testAccountTokenA(t),
			Accounts: []config.AccountCredential{
				{Token: testAccountTokenA(t), UID: "u-a", ProxyURL: proxyA.URL},
				{Token: testAccountTokenB(t), UID: "u-b", ProxyURL: proxyB.URL},
			},
			Endpoints: []config.Endpoint{{Protocol: config.ProtocolOpenAI, BaseURL: upstream.URL}},
			Models:    []string{"upstream-m"},
		}},
		Models: []config.Model{{
			Name:      "m",
			Instances: []config.ModelInstance{{Name: "wb", Upstream: "upstream-m"}},
		}},
	}
	fw, targets := newForwarderForConfig(t, cfg)
	// Trust the httptest TLS server's self-signed cert on the base transport;
	// scoped transports must inherit this TLSClientConfig.
	upTr := upstream.Client().Transport.(*http.Transport)
	fw.client.Transport.(*http.Transport).TLSClientConfig = upTr.TLSClientConfig.Clone()

	body := []byte(`{"model":"m","messages":[]}`)
	// Call 1 (conv-a) -> u-a via proxyA (opens H2 conn).
	// Call 2 (conv-b) -> u-b via proxyB (must NOT reuse proxyA's open H2 conn!).
	// Call 3 (conv-a) -> u-a via proxyA (reuses u-a's existing H2 conn).
	for i, sid := range []string{"conv-a", "conv-b", "conv-a"} {
		req := httptest.NewRequest(http.MethodPost, "/openai/v1/chat/completions", bytes.NewReader(body))
		req.Header.Set("X-Session-Id", sid)
		rec := httptest.NewRecorder()
		fw.Forward(rec, req, Request{
			Protocol:  config.ProtocolOpenAI,
			Meta:      ingress.Meta{Model: "m", RawBody: body},
			Targets:   targets,
			APIKeyID:  1,
			RequestID: "h2-req-" + sid,
		})
		if rec.Code != http.StatusOK {
			t.Fatalf("call %d status = %d body=%s", i, rec.Code, rec.Body.String())
		}
	}

	if got := tunnelsA.Load(); got != 1 {
		t.Fatalf("proxyA CONNECT tunnels = %d, want 1", got)
	}
	if got := tunnelsB.Load(); got != 1 {
		t.Fatalf("proxyB CONNECT tunnels = %d, want 1 (account B must not share account A's HTTP/2 conn)", got)
	}
	mu.Lock()
	defer mu.Unlock()
	if seenProtos["u-a"] != 2 || seenProtos["u-b"] != 2 {
		t.Fatalf("protocols = %v, want HTTP/2 for both accounts", seenProtos)
	}
	if seenRemotes["u-a"] == "" || seenRemotes["u-b"] == "" || seenRemotes["u-a"] == seenRemotes["u-b"] {
		t.Fatalf("accounts shared remote TCP connection: %v", seenRemotes)
	}
}

func TestWorkBuddyDeviceTokenAndClientHeadersInjectedAndSpoofStripped(t *testing.T) {
	t.Parallel()
	var (
		mu         sync.Mutex
		gotDT      = map[string]string{}
		gotPlat    = map[string]string{}
		gotVer     = map[string]string{}
		gotProd    = map[string]string{}
		gotMach    = map[string]string{}
		gotSess    = map[string]string{}
		gotDTErr   = map[string]string{}
		gotDevID   = map[string]string{}
		gotAuthM   = map[string]string{}
		gotUserInf = map[string]string{}
		gotStOS    = map[string]string{}
	)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		uid := r.Header.Get("X-User-Id")
		mu.Lock()
		gotDT[uid] = r.Header.Get("X-Device-Token")
		gotPlat[uid] = r.Header.Get("X-Client-Platform")
		gotVer[uid] = r.Header.Get("X-Client-Version")
		gotProd[uid] = r.Header.Get("X-Client-Product")
		gotMach[uid] = r.Header.Get("X-Machine-ID")
		gotSess[uid] = r.Header.Get("X-Session-ID")
		gotDTErr[uid] = r.Header.Get("X-Device-Token-Error")
		gotDevID[uid] = r.Header.Get("X-Device-Id")
		gotAuthM[uid] = r.Header.Get("X-Auth-Method")
		gotUserInf[uid] = r.Header.Get("X-Userinfo")
		gotStOS[uid] = r.Header.Get("X-Stainless-OS")
		mu.Unlock()
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data: {\"id\":\"1\",\"object\":\"chat.completion.chunk\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"hi\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n")
	}))
	defer upstream.Close()

	mgr := workbuddy.NewDeviceTokenManager(t.TempDir(), nil)
	mgr.ConfigureInstance("wb", workbuddy.DeviceTokenConfig{
		ClientPlatform: "macos",
	}, nil)
	if err := mgr.Push("wb", "", "v3:global-dt#0#111", 10*time.Minute); err != nil {
		t.Fatal(err)
	}
	if err := mgr.Push("wb", "u-b", "v3:acct-b-dt#0#222", 10*time.Minute); err != nil {
		t.Fatal(err)
	}

	cfg := &config.Config{
		Instances: []config.Instance{{
			Name:   "wb",
			Preset: "workbuddy",
			APIKey: testAccountTokenA(t),
			Accounts: []config.AccountCredential{
				{Token: testAccountTokenA(t), UID: "u-a", Domain: "www.workbuddy.cn"},
				{Token: testAccountTokenB(t), UID: "u-b", Domain: "www.workbuddy.cn"},
			},
			Endpoints: []config.Endpoint{{Protocol: config.ProtocolOpenAI, BaseURL: upstream.URL}},
			Models:    []string{"hy4.1-flash"},
		}},
		Models: []config.Model{{
			Name:      "m",
			Instances: []config.ModelInstance{{Name: "wb", Upstream: "hy4.1-flash"}},
		}},
	}
	fw, targets := newForwarderForConfig(t, cfg)
	fw.SetDeviceTokenResolver(mgr)

	body := []byte(`{"model":"m","stream":true,"messages":[{"role":"user","content":"hi"}]}`)
	for _, sid := range []string{"conv-1", "conv-2"} {
		req := httptest.NewRequest(http.MethodPost, "/openai/v1/chat/completions", bytes.NewReader(body))
		req.Header.Set("X-Session-Id", sid)
		req.Header.Set("X-Machine-ID", "spoof-machine")
		req.Header.Set("X-Device-Token", "v3:spoofed-by-client")
		req.Header.Set("X-Device-Token-Error", "spoof-err")
		rec := httptest.NewRecorder()
		fw.Forward(rec, req, Request{
			Protocol:  config.ProtocolOpenAI,
			Meta:      ingress.Meta{Model: "m", Stream: true, RawBody: body},
			Targets:   targets,
			APIKeyID:  1,
			RequestID: "dt-req-" + sid,
		})
		if rec.Code != http.StatusOK {
			t.Fatalf("sid %s status = %d body=%s", sid, rec.Code, rec.Body.String())
		}
	}

	mu.Lock()
	defer mu.Unlock()
	if gotDT["u-a"] != "v3:global-dt#0#111" {
		t.Fatalf("u-a X-Device-Token = %q, want v3:global-dt#0#111", gotDT["u-a"])
	}
	if gotDT["u-b"] != "v3:acct-b-dt#0#222" {
		t.Fatalf("u-b X-Device-Token = %q, want v3:acct-b-dt#0#222", gotDT["u-b"])
	}
	for _, uid := range []string{"u-a", "u-b"} {
		if gotVer[uid] != "5.13.2" || gotPlat[uid] != "macos" || gotProd[uid] != "WorkBuddy" {
			t.Fatalf("%s X-Client-* = %q / %q / %q", uid, gotVer[uid], gotPlat[uid], gotProd[uid])
		}
		if gotStOS[uid] != "MacOS" || gotAuthM[uid] != "bearer" || gotUserInf[uid] == "" {
			t.Fatalf("%s 5.13.2 identity/sdk headers = os:%q method:%q userinfo:%q", uid, gotStOS[uid], gotAuthM[uid], gotUserInf[uid])
		}
		if gotMach[uid] != "" || gotSess[uid] != "" || gotDTErr[uid] != "" || gotDevID[uid] != "" {
			t.Fatalf("%s conflicting headers leaked: machine=%q session=%q err=%q devid=%q", uid, gotMach[uid], gotSess[uid], gotDTErr[uid], gotDevID[uid])
		}
	}
}

func TestWorkBuddyForwarderUsesNodeTLSHttp11(t *testing.T) {
	t.Parallel()
	var gotProto string
	upstream := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotProto = r.Proto
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data: {\"id\":\"1\",\"object\":\"chat.completion.chunk\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"tls-ok\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n")
	}))
	defer upstream.Close()

	cfg := &config.Config{
		Instances: []config.Instance{{
			Name:   "wb-tls",
			Preset: "workbuddy",
			APIKey: testAccountTokenA(t),
			Accounts: []config.AccountCredential{
				{Token: testAccountTokenA(t), UID: "u-tls", Domain: "www.workbuddy.cn"},
			},
			Endpoints: []config.Endpoint{{Protocol: config.ProtocolOpenAI, BaseURL: upstream.URL}},
			Models:    []string{"hy4.1-flash"},
		}},
		Models: []config.Model{{
			Name:      "m",
			Instances: []config.ModelInstance{{Name: "wb-tls", Upstream: "hy4.1-flash"}},
		}},
	}
	fw, targets := newForwarderForConfig(t, cfg)
	// Inject the test TLS server's root CAs into the forwarder base transport.
	baseTr := fw.client.Transport.(*http.Transport)
	srvTr := upstream.Client().Transport.(*http.Transport)
	baseTr.TLSClientConfig = srvTr.TLSClientConfig.Clone()

	body := []byte(`{"model":"m","stream":true,"messages":[{"role":"user","content":"hi"}]}`)
	req := httptest.NewRequest(http.MethodPost, "/openai/v1/chat/completions", bytes.NewReader(body))
	rec := httptest.NewRecorder()
	fw.Forward(rec, req, Request{
		Protocol:  config.ProtocolOpenAI,
		Meta:      ingress.Meta{Model: "m", Stream: true, RawBody: body},
		Targets:   targets,
		APIKeyID:  1,
		RequestID: "wb-tls-req",
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d body=%s", rec.Code, rec.Body.String())
	}
	if gotProto != "HTTP/1.1" {
		t.Fatalf("WorkBuddy HTTPS proto = %q, want HTTP/1.1", gotProto)
	}
}

func TestWorkBuddyChatPayloadAndXDomainFallback(t *testing.T) {
	t.Parallel()
	var (
		gotDomain    string
		gotConvReqID string
		gotTraceID   string
		gotBody      []byte
	)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotDomain = r.Header.Get("X-Domain")
		gotConvReqID = r.Header.Get("X-Conversation-Request-ID")
		gotTraceID = r.Header.Get("X-Trace-ID")
		gotBody, _ = io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data: {\"id\":\"1\",\"object\":\"chat.completion.chunk\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"ok\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n")
	}))
	defer upstream.Close()

	cfg := &config.Config{
		Instances: []config.Instance{{
			Name:   "wb-payload",
			Preset: "workbuddy",
			APIKey: testAccountTokenA(t),
			Accounts: []config.AccountCredential{
				// Empty Domain verifies X-Domain falls back to target host.
				{Token: testAccountTokenA(t), UID: "u-pay"},
			},
			Endpoints: []config.Endpoint{{Protocol: config.ProtocolOpenAI, BaseURL: upstream.URL}},
			Models:    []string{"hy4.1-flash"},
		}},
		Models: []config.Model{{
			Name:      "m",
			Instances: []config.ModelInstance{{Name: "wb-payload", Upstream: "hy4.1-flash"}},
		}},
	}
	fw, targets := newForwarderForConfig(t, cfg)

	rawReq := []byte(`{"model":"m","stream":true,"reasoning_effort":"high","messages":[{"role":"user","content":"first"},{"role":"assistant","content":"reply"},{"role":"user","content":"second"}]}`)
	req := httptest.NewRequest(http.MethodPost, "/openai/v1/chat/completions", bytes.NewReader(rawReq))
	req.Header.Set("X-Session-Id", "conv-payload-test")
	rec := httptest.NewRecorder()
	fw.Forward(rec, req, Request{
		Protocol:  config.ProtocolOpenAI,
		Meta:      ingress.Meta{Model: "m", Stream: true, RawBody: rawReq},
		Targets:   targets,
		APIKeyID:  1,
		RequestID: "wb-pay-req",
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d body=%s", rec.Code, rec.Body.String())
	}
	if gotDomain != "127.0.0.1" {
		t.Fatalf("X-Domain = %q, want 127.0.0.1 fallback", gotDomain)
	}

	var parsed map[string]any
	if err := json.Unmarshal(gotBody, &parsed); err != nil {
		t.Fatalf("unmarshal upstream body: %v", err)
	}
	if parsed["cache_retention"] != "long" {
		t.Errorf("cache_retention = %v, want long", parsed["cache_retention"])
	}
	if parsed["reasoning_summary"] != "auto" {
		t.Errorf("reasoning_summary = %v, want auto", parsed["reasoning_summary"])
	}
	if pk, _ := parsed["prompt_cache_key"].(string); len(pk) != 36 {
		t.Errorf("prompt_cache_key = %q, want UUID", pk)
	}
	ev, ok := parsed["extra_vars"].(map[string]any)
	if !ok {
		t.Fatalf("missing extra_vars: %v", parsed["extra_vars"])
	}
	if ev["initiator"] != "user" || ev["interactionType"] != "prompt" {
		t.Errorf("extra_vars initiator/type = %v / %v", ev["initiator"], ev["interactionType"])
	}
	hmRaw, _ := ev["harnessMetadata"].(string)
	var hm map[string]any
	if err := json.Unmarshal([]byte(hmRaw), &hm); err != nil {
		t.Fatalf("extra_vars.harnessMetadata invalid JSON %q: %v", hmRaw, err)
	}
	if hm["harnessVersion"] != "2.185.0" {
		t.Errorf("harnessVersion = %v, want 2.185.0", hm["harnessVersion"])
	}
	if cw, _ := hm["contextWindowId"].(string); len(cw) != 36 || cw[14] != '7' {
		t.Errorf("contextWindowId = %q, want UUIDv7", cw)
	}

	msgs, _ := parsed["messages"].([]any)
	if len(msgs) != 3 {
		t.Fatalf("messages len = %d", len(msgs))
	}
	asst, _ := msgs[1].(map[string]any)
	if asst["traceId"] != gotTraceID {
		t.Errorf("assistant traceId = %v, want %q", asst["traceId"], gotTraceID)
	}
	lastUser, _ := msgs[2].(map[string]any)
	if lastUser["conversationRequestId"] != gotConvReqID || lastUser["startsNewUserRequest"] != true || lastUser["agent"] != "cli" {
		t.Errorf("last user turn fields = %+v, want convReqID=%q", lastUser, gotConvReqID)
	}
}
