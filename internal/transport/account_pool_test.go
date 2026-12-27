package transport

import (
	"bytes"
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/pw/llmgw/internal/config"
	"github.com/pw/llmgw/internal/ingress"
	"github.com/pw/llmgw/internal/router"
	"github.com/pw/llmgw/internal/store"
)

func newMultiAccountForwarder(t *testing.T, upstreamURL string) (*Forwarder, []router.Target) {
	t.Helper()
	cfg := &config.Config{
		Instances: []config.Instance{{
			Name:      "wb",
			APIKey:    "key-a",
			APIKeys:   []string{"key-a", "key-b"},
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
			APIKey:  "key-a",
			APIKeys: []string{"key-a", "key-b"},
			Accounts: []config.AccountCredential{
				{Token: "key-a", UID: "u-a", Domain: "www.workbuddy.cn"},
				{Token: "key-b", UID: "u-b", EnterpriseID: "ent-b", Domain: "www.workbuddy.cn"},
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
	if first.auth != "Bearer key-a" || first.user != "u-a" || first.domain != "www.workbuddy.cn" ||
		first.enterprise != "" || first.tenant != "" {
		t.Fatalf("first account headers = %+v", first)
	}
	if second.auth != "Bearer key-b" || second.user != "u-b" || second.domain != "www.workbuddy.cn" ||
		second.enterprise != "ent-b" || second.tenant != "ent-b" {
		t.Fatalf("second account headers = %+v", second)
	}
}

func TestMultiAccountExpiringCreditsPriority(t *testing.T) {
	t.Parallel()
	now := time.Now()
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
		if auth == "Bearer key-b" && fail {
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
			APIKey:  "key-a",
			APIKeys: []string{"key-a", "key-b", "key-c"},
			Accounts: []config.AccountCredential{
				{Token: "key-a", UID: "u-a", CreditsExpireAt: now.Add(48 * time.Hour)},
				{Token: "key-b", UID: "u-b", CreditsExpireAt: now.Add(2 * time.Hour)},
				{Token: "key-c", UID: "u-c"},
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
	if len(firstTwo) != 2 || firstTwo[0] != "Bearer key-b" || firstTwo[1] != "Bearer key-b" {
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
	if len(final) != 4 || final[2] != "Bearer key-b" || final[3] != "Bearer key-a" {
		t.Fatalf("fallback order = %v, want key-b then key-a", final)
	}
}

func TestMultiAccountStickySession(t *testing.T) {
	t.Parallel()
	now := time.Now()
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
		if auth == "Bearer key-a" && fail {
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
			APIKey:  "key-a",
			APIKeys: []string{"key-a", "key-b", "key-c"},
			Accounts: []config.AccountCredential{
				{Token: "key-a", UID: "u-a", CreditsExpireAt: now.Add(2 * time.Hour)},
				{Token: "key-b", UID: "u-b", CreditsExpireAt: now.Add(2 * time.Hour)},
				{Token: "key-c", UID: "u-c", CreditsExpireAt: now.Add(48 * time.Hour)},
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
	if len(firstTwo) != 2 || firstTwo[0] != firstTwo[1] || firstTwo[0] != "Bearer key-a" {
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
	if len(afterFail) != 4 || afterFail[2] != "Bearer key-a" || afterFail[3] != "Bearer key-b" {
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
	if len(final) != 5 || final[4] != "Bearer key-b" {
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
	want := []string{"Bearer key-a", "Bearer key-b", "Bearer key-a", "Bearer key-b"}
	for i, got := range seen {
		if got != want[i] {
			t.Fatalf("call %d auth = %q, want %q (all=%v)", i, got, want[i], seen)
		}
	}
}

func TestMultiAccountFallsBackToNextAccount(t *testing.T) {
	t.Parallel()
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
		if auth == "Bearer key-a" {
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
	if len(seen) != 2 || seen[0] != "Bearer key-a" || seen[1] != "Bearer key-b" {
		t.Fatalf("authorizations = %v", seen)
	}
	if strings.Contains(rec.Body.String(), "expired") {
		t.Fatalf("body should be the successful answer: %s", rec.Body.String())
	}
}
