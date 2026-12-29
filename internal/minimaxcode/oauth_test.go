package minimaxcode

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func makeTestJWT(t *testing.T, claims map[string]any) string {
	t.Helper()
	hdr := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"none"}`))
	raw, err := json.Marshal(claims)
	if err != nil {
		t.Fatal(err)
	}
	pay := base64.RawURLEncoding.EncodeToString(raw)
	return hdr + "." + pay + ".sig"
}

func pointClientAt(c *Client, ts *httptest.Server) {
	base, _ := url.Parse(ts.URL)
	c.HTTP = ts.Client()
	c.ResolveURL = func(raw string) string {
		u, err := url.Parse(raw)
		if err != nil {
			return raw
		}
		u.Scheme = base.Scheme
		u.Host = base.Host
		return u.String()
	}
}

func TestStartDeviceAndPollStandard(t *testing.T) {
	t.Parallel()
	var gotChallenge string
	var gotVerifier string
	var polls atomic.Int32
	jwtTok := makeTestJWT(t, map[string]any{"sub": "user-1", "account_id": "acct-9"})

	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := r.ParseForm(); err != nil {
			t.Fatal(err)
		}
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/oauth2/device/code":
			if r.Form.Get("client_id") != "mcode-public" {
				t.Fatalf("client_id = %q", r.Form.Get("client_id"))
			}
			if r.Form.Get("scope") != "agent.default" || r.Form.Get("audience") != "agent-backend" {
				t.Fatalf("scope/audience = %q/%q", r.Form.Get("scope"), r.Form.Get("audience"))
			}
			if r.Form.Get("code_challenge_method") != "S256" {
				t.Fatalf("method = %q", r.Form.Get("code_challenge_method"))
			}
			gotChallenge = r.Form.Get("code_challenge")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"device_code":      "dev-123",
				"user_code":        "ABCD-EFGH",
				"verification_uri": "https://account.minimax.cn/device",
				"expires_in":       120,
				"interval":         1,
			})
		case "/oauth2/token":
			if r.Form.Get("grant_type") != oauthDeviceGrant {
				t.Fatalf("grant_type = %q", r.Form.Get("grant_type"))
			}
			if r.Form.Get("device_code") != "dev-123" {
				t.Fatalf("device_code = %q", r.Form.Get("device_code"))
			}
			gotVerifier = r.Form.Get("code_verifier")
			n := polls.Add(1)
			if n == 1 {
				w.WriteHeader(http.StatusBadRequest)
				_ = json.NewEncoder(w).Encode(map[string]any{"error": "authorization_pending"})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"access_token":  jwtTok,
				"refresh_token": "ref-1",
				"expires_in":    3600,
			})
		default:
			t.Fatalf("unexpected path %s", r.URL.Path)
		}
	}))
	defer ts.Close()

	site, _ := SiteByID("minimax-code")
	c := NewClient()
	pointClientAt(c, ts)

	d, err := c.StartDevice(context.Background(), site)
	if err != nil {
		t.Fatalf("StartDevice: %v", err)
	}
	if d.UserCode != "ABCD-EFGH" || d.VerificationURL != "https://account.minimax.cn/device" || d.PollByUser {
		t.Fatalf("device = %+v", d)
	}
	// Verify PKCE challenge matches verifier.
	sum := sha256.Sum256([]byte(d.Verifier))
	if gotChallenge != base64.RawURLEncoding.EncodeToString(sum[:]) {
		t.Fatalf("PKCE challenge mismatch")
	}

	d.Interval = 10 * time.Millisecond
	tok, err := c.PollDevice(context.Background(), site, d)
	if err != nil {
		t.Fatalf("PollDevice: %v", err)
	}
	if gotVerifier != d.Verifier {
		t.Fatalf("verifier mismatch")
	}
	if tok.AccessToken != jwtTok || tok.RefreshToken != "ref-1" {
		t.Fatalf("token = %+v", tok)
	}
	if tok.Subject != "user-1" || tok.AccountID != "acct-9" {
		t.Fatalf("claims = sub:%q acct:%q", tok.Subject, tok.AccountID)
	}
}

func TestStartDeviceMiniMaxVariant(t *testing.T) {
	t.Parallel()
	var sawUserCode string
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/oauth2/device/code":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"user_code":        "MM-9999",
				"verification_url": "https://account.minimax.cn/verify",
				"expired_in":       float64(time.Now().Add(2 * time.Minute).UnixMilli()),
				"interval":         100,
			})
		case "/oauth2/token":
			sawUserCode = r.Form.Get("user_code")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"access_token":  "tok-variant",
				"refresh_token": "ref-variant",
				"expires_in":    1800,
			})
		}
	}))
	defer ts.Close()

	site, _ := SiteByID("minimax-code")
	c := NewClient()
	pointClientAt(c, ts)

	d, err := c.StartDevice(context.Background(), site)
	if err != nil {
		t.Fatalf("StartDevice: %v", err)
	}
	if !d.PollByUser || d.UserCode != "MM-9999" {
		t.Fatalf("device = %+v", d)
	}
	d.Interval = 10 * time.Millisecond
	tok, err := c.PollDevice(context.Background(), site, d)
	if err != nil {
		t.Fatalf("PollDevice: %v", err)
	}
	if sawUserCode != "MM-9999" || tok.AccessToken != "tok-variant" {
		t.Fatalf("saw=%q tok=%+v", sawUserCode, tok)
	}
}

func TestRefreshTokenAndSignedOutClassification(t *testing.T) {
	t.Parallel()
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		w.Header().Set("Content-Type", "application/json")
		switch r.Form.Get("refresh_token") {
		case "good":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"access_token": "new-access",
				"expires_in":   3600,
			})
		case "dead":
			w.WriteHeader(http.StatusBadRequest)
			_ = json.NewEncoder(w).Encode(map[string]any{"error": "invalid_grant"})
		case "flaky":
			w.WriteHeader(http.StatusBadGateway)
			_ = json.NewEncoder(w).Encode(map[string]any{"error": "server_error"})
		}
	}))
	defer ts.Close()

	site, _ := SiteByID("minimax-code-global")
	c := NewClient()
	pointClientAt(c, ts)

	tok, err := c.RefreshToken(context.Background(), site, "good")
	if err != nil {
		t.Fatalf("RefreshToken good: %v", err)
	}
	// When the server omits refresh_token, keep the old one.
	if tok.AccessToken != "new-access" || tok.RefreshToken != "good" {
		t.Fatalf("tok = %+v", tok)
	}

	_, err = c.RefreshToken(context.Background(), site, "dead")
	if !IsSignedOut(err) {
		t.Fatalf("expected IsSignedOut for HTTP 400 invalid_grant, got %v", err)
	}

	_, err = c.RefreshToken(context.Background(), site, "flaky")
	if IsSignedOut(err) {
		t.Fatalf("HTTP 502 must not be treated as signed out: %v", err)
	}
}

func TestCrossHostRedirectReturnsOtherSiteError(t *testing.T) {
	t.Parallel()
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Fatal("cross-host redirect target must not be contacted")
	}))
	defer other.Close()

	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, other.URL+"/oauth2/token", http.StatusTemporaryRedirect)
	}))
	defer ts.Close()

	site, ok := SiteByID("minimax-code")
	if !ok {
		t.Fatal("minimax-code site not found")
	}
	c := NewClient()
	pointClientAt(c, ts)

	_, err := c.RefreshToken(context.Background(), site, "ref")
	var oe *OtherSiteError
	if !errors.As(err, &oe) {
		t.Fatalf("expected OtherSiteError, got %T: %v", err, err)
	}
	if !strings.Contains(oe.Error(), "set a proxy for "+site.Name) {
		t.Fatalf("unexpected message: %s", oe.Error())
	}
}

func TestNeedsRefresh(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)
	a := &StoredAuth{
		AccessToken:  "a",
		RefreshToken: "r",
		ExpiresAt:    now.Add(8 * time.Minute),
	}
	if !NeedsRefresh(a, 10*time.Minute, now) {
		t.Fatal("expected refresh needed within 10m lead")
	}
	if NeedsRefresh(a, 5*time.Minute, now) {
		t.Fatal("expected no refresh needed with 5m lead")
	}
	a.SessionDead = true
	if NeedsRefresh(a, 10*time.Minute, now) {
		t.Fatal("dead session must not refresh")
	}
}

func TestDecodeStoredAccountsLegacyAndPool(t *testing.T) {
	t.Parallel()
	// Legacy single-object JSON migrates seamlessly to a 1-element slice.
	legacy := `{"access_token":"tok-1","refresh_token":"ref-1","user_id":"u-1","name":"Alice"}`
	accounts, err := DecodeStoredAccounts(legacy)
	if err != nil {
		t.Fatalf("DecodeStoredAccounts legacy: %v", err)
	}
	if len(accounts) != 1 || accounts[0].AccountKey() != "u-1" {
		t.Fatalf("accounts = %+v", accounts)
	}

	// Upsert replaces matching account while preserving proxy and checkin date.
	accounts[0].ProxyURL = "http://127.0.0.1:7890"
	accounts[0].LastCheckinDate = "2026-12-30"
	accounts = UpsertAccount(accounts, StoredAuth{
		AccessToken: "tok-1-new",
		UserID:      "u-1",
		Name:        "Alice",
	})
	if len(accounts) != 1 {
		t.Fatalf("expected 1 account after upsert, got %d", len(accounts))
	}
	if accounts[0].AccessToken != "tok-1-new" || accounts[0].ProxyURL != "http://127.0.0.1:7890" || accounts[0].LastCheckinDate != "2026-12-30" {
		t.Fatalf("upsert did not preserve fields: %+v", accounts[0])
	}

	// Adding a second account grows the pool.
	accounts = UpsertAccount(accounts, StoredAuth{
		AccessToken: "tok-2",
		UserID:      "u-2",
		Name:        "Bob",
	})
	encoded, err := EncodeStoredAccounts(accounts)
	if err != nil {
		t.Fatalf("EncodeStoredAccounts: %v", err)
	}
	decoded, err := DecodeStoredAccounts(encoded)
	if err != nil {
		t.Fatalf("DecodeStoredAccounts pool: %v", err)
	}
	if len(decoded) != 2 || decoded[0].AccountKey() != "u-1" || decoded[1].AccountKey() != "u-2" {
		t.Fatalf("decoded = %+v", decoded)
	}
}
