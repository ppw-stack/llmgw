package minimaxcode

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"
)

const (
	oauthScope       = "agent.default"
	oauthAudience    = "agent-backend"
	oauthDeviceGrant = "urn:ietf:params:oauth:grant-type:device_code"
	defaultSignInTTL = 10 * time.Minute
	defaultPollWait  = 5 * time.Second
	maxPollRetries   = 3
	maxOAuthBody     = 1 << 20
)

// DeviceAuth holds the state of an in-progress OAuth 2.0 device authorization
// flow with PKCE (S256).
type DeviceAuth struct {
	Verifier        string
	UserCode        string
	DeviceCode      string
	PollByUser      bool
	VerificationURL string
	ExpiresAt       time.Time
	Interval        time.Duration
}

// Token is the credential returned by MiniMax Code's OAuth token endpoint.
type Token struct {
	AccessToken  string
	RefreshToken string
	ExpiresAt    time.Time
	Subject      string
	AccountID    string
}

// StoredAuth is one MiniMax Code OAuth account stored inside
// instances.minimax_code_auth_enc.
type StoredAuth struct {
	AccessToken      string       `json:"access_token"`
	RefreshToken     string       `json:"refresh_token"`
	ExpiresAt        time.Time    `json:"expires_at"`
	Subject          string       `json:"subject,omitempty"`
	AccountID        string       `json:"account_id,omitempty"`
	UserID           string       `json:"user_id,omitempty"`
	Name             string       `json:"name,omitempty"`
	Email            string       `json:"email,omitempty"`
	PlanTier         string       `json:"plan_tier,omitempty"`
	HasTokenPlan     *bool        `json:"has_token_plan,omitempty"`
	LoggedInAt       time.Time    `json:"logged_in_at"`
	LastCheckinDate  string       `json:"last_checkin_date,omitempty"`
	SessionDead      bool         `json:"session_dead,omitempty"`
	LastError        string       `json:"last_error,omitempty"`
	ProxyURL         string       `json:"proxy_url,omitempty"`
	Credits          *CreditsInfo `json:"credits,omitempty"`
	CreditsUpdatedAt time.Time    `json:"credits_updated_at,omitempty"`
}

// AccountKey returns a stable identifier for deduplicating and addressing this
// account inside an instance's multi-account pool.
func (a StoredAuth) AccountKey() string {
	for _, candidate := range []string{a.UserID, a.Subject, a.AccountID, a.Email, a.Name} {
		if s := strings.TrimSpace(candidate); s != "" {
			return s
		}
	}
	if tok := strings.TrimSpace(a.AccessToken); tok != "" {
		sum := sha256.Sum256([]byte(tok))
		return fmt.Sprintf("tok-%x", sum[:6])
	}
	return ""
}

// EncodeStoredAuth serializes a single StoredAuth for encryption (kept for
// compatibility with single-account callers).
func EncodeStoredAuth(a *StoredAuth) (string, error) {
	if a == nil {
		return "", errors.New("minimax code auth is nil")
	}
	return EncodeStoredAccounts([]StoredAuth{*a})
}

// DecodeStoredAuth deserializes the first StoredAuth from storage.
func DecodeStoredAuth(raw string) (*StoredAuth, error) {
	accounts, err := DecodeStoredAccounts(raw)
	if err != nil {
		return nil, err
	}
	if len(accounts) == 0 {
		return nil, nil
	}
	first := accounts[0]
	return &first, nil
}

// EncodeStoredAccounts serializes a pool of MiniMax Code accounts for
// encryption.
func EncodeStoredAccounts(accounts []StoredAuth) (string, error) {
	raw, err := json.Marshal(accounts)
	if err != nil {
		return "", fmt.Errorf("encode minimax code accounts: %w", err)
	}
	return string(raw), nil
}

// DecodeStoredAccounts deserializes either a JSON array of accounts or a
// legacy single StoredAuth JSON object into a slice.
func DecodeStoredAccounts(raw string) ([]StoredAuth, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return nil, nil
	}
	if strings.HasPrefix(trimmed, "[") {
		var accounts []StoredAuth
		if err := json.Unmarshal([]byte(trimmed), &accounts); err != nil {
			return nil, fmt.Errorf("decode minimax code accounts: %w", err)
		}
		return accounts, nil
	}
	var single StoredAuth
	if err := json.Unmarshal([]byte(trimmed), &single); err != nil {
		return nil, fmt.Errorf("decode minimax code auth: %w", err)
	}
	if single.AccessToken == "" && single.RefreshToken == "" && single.AccountKey() == "" {
		return nil, nil
	}
	return []StoredAuth{single}, nil
}

// UpsertAccount inserts or updates next in accounts matched by AccountKey(),
// preserving per-account settings (ProxyURL, LastCheckinDate, Credits) when
// omitted on next.
func UpsertAccount(accounts []StoredAuth, next StoredAuth) []StoredAuth {
	key := next.AccountKey()
	out := make([]StoredAuth, len(accounts))
	copy(out, accounts)
	if key != "" {
		for i := range out {
			if out[i].AccountKey() == key {
				if next.ProxyURL == "" {
					next.ProxyURL = out[i].ProxyURL
				}
				if next.LastCheckinDate == "" {
					next.LastCheckinDate = out[i].LastCheckinDate
				}
				if next.Credits == nil && out[i].Credits != nil {
					next.Credits = out[i].Credits
					next.CreditsUpdatedAt = out[i].CreditsUpdatedAt
				}
				if next.HasTokenPlan == nil && out[i].HasTokenPlan != nil {
					next.HasTokenPlan = out[i].HasTokenPlan
				}
				if next.PlanTier == "" {
					next.PlanTier = out[i].PlanTier
				}
				out[i] = next
				return out
			}
		}
	}
	return append(out, next)
}

// NeedsRefresh reports whether the stored auth has a refresh token and its
// access token is already expired or within lead of expiring.
func NeedsRefresh(a *StoredAuth, lead time.Duration, now time.Time) bool {
	if a == nil || a.SessionDead || strings.TrimSpace(a.RefreshToken) == "" {
		return false
	}
	if a.ExpiresAt.IsZero() {
		return false
	}
	return !now.Add(lead).Before(a.ExpiresAt)
}

// OAuthError represents an error returned by MiniMax's OAuth server.
type OAuthError struct {
	Code       string
	HTTPStatus int
	Message    string
}

func (e *OAuthError) Error() string {
	if e.Message != "" {
		return e.Message
	}
	if e.HTTPStatus != 0 {
		return fmt.Sprintf("MiniMax sign-in server returned %s (HTTP %d)", e.Code, e.HTTPStatus)
	}
	return fmt.Sprintf("MiniMax sign-in server returned %s", e.Code)
}

// OtherSiteError is returned when MiniMax redirects a request to a different
// host (for example agent.minimax.io -> agent.minimaxi.com from mainland China).
type OtherSiteError struct {
	Site   Site
	From   string
	To     string
	Status int
}

func (e *OtherSiteError) Error() string {
	hint := fmt.Sprintf("set a proxy for %s on a network served from %s", e.Site.Name, e.From)
	if e.Site.ID == "minimax-code-global" {
		hint = "MiniMax redirects mainland China networks to the China site; set a proxy outside mainland China for " + e.Site.Name
	}
	return fmt.Sprintf("%s redirected from %s to %s (HTTP %d), which does not accept this site's sign-in; %s",
		e.Site.Name, e.From, e.To, e.Status, hint)
}

// IsSignedOut reports whether err is the sole OAuth answer that means the
// MiniMax Code session was revoked/expired (invalid_grant with HTTP 400).
// Transient errors (5xx, timeouts, network errors) return false so the stored
// auth is preserved.
func IsSignedOut(err error) bool {
	var oe *OAuthError
	if !errors.As(err, &oe) {
		return false
	}
	return oe.Code == "invalid_grant" && oe.HTTPStatus == http.StatusBadRequest
}

// IsTransientDeviceError reports whether a device-code polling error should be
// retried. Refresh token calls must never be retried because refresh tokens
// may be single-use.
func IsTransientDeviceError(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, context.Canceled) {
		return false
	}
	var other *OtherSiteError
	if errors.As(err, &other) {
		return false
	}
	var oe *OAuthError
	if errors.As(err, &oe) {
		switch oe.Code {
		case "invalid_grant", "access_denied", "expired_token", "invalid_client", "unauthorized_client":
			return false
		}
		if oe.HTTPStatus == http.StatusRequestTimeout || oe.HTTPStatus == http.StatusTooManyRequests {
			return true
		}
		if oe.HTTPStatus >= 500 && oe.HTTPStatus <= 599 {
			return true
		}
		if oe.Code == "invalid_json_response" && oe.HTTPStatus == http.StatusBadRequest {
			return true
		}
		return false
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	var netErr net.Error
	if errors.As(err, &netErr) {
		return netErr.Timeout() || true
	}
	return false
}

// noCrossHostClient clones the configured http.Client with a CheckRedirect
// that follows same-host redirects but stops on cross-host redirects.
func (c *Client) noCrossHostClient(site Site) *http.Client {
	base := c.httpClient()
	cp := *base
	cp.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		if len(via) >= 10 {
			return errors.New("stopped after 10 redirects")
		}
		if len(via) > 0 && !strings.EqualFold(req.URL.Host, via[len(via)-1].URL.Host) {
			return &OtherSiteError{
				Site:   site,
				From:   via[len(via)-1].URL.Host,
				To:     req.URL.Host,
				Status: http.StatusTemporaryRedirect,
			}
		}
		return nil
	}
	return &cp
}

type oauthResponse struct {
	ok     bool
	status int
	body   map[string]any
	errStr string
}

func (c *Client) postOAuthForm(ctx context.Context, site Site, targetURL string, fields url.Values, timeout time.Duration) (oauthResponse, error) {
	if timeout <= 0 {
		timeout = 30 * time.Second
	}
	reqCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	resolvedStr := c.resolve(targetURL)
	req, err := http.NewRequestWithContext(reqCtx, http.MethodPost, resolvedStr, strings.NewReader(fields.Encode()))
	if err != nil {
		return oauthResponse{}, fmt.Errorf("build minimax code oauth request: %w", err)
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")

	hc := c.noCrossHostClient(site)
	resp, err := hc.Do(req)
	if err != nil {
		var other *OtherSiteError
		if errors.As(err, &other) {
			return oauthResponse{}, other
		}
		return oauthResponse{}, fmt.Errorf("send minimax code oauth request: %w", err)
	}
	defer resp.Body.Close()

	// Check for an explicit cross-host redirect response if not already caught.
	if resp.StatusCode >= 300 && resp.StatusCode < 400 {
		if loc := strings.TrimSpace(resp.Header.Get("Location")); loc != "" {
			if next, perr := req.URL.Parse(loc); perr == nil && !strings.EqualFold(next.Host, req.URL.Host) {
				return oauthResponse{}, &OtherSiteError{
					Site:   site,
					From:   req.URL.Host,
					To:     next.Host,
					Status: resp.StatusCode,
				}
			}
		}
	}

	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxOAuthBody))
	if err != nil {
		return oauthResponse{}, fmt.Errorf("read minimax code oauth response: %w", err)
	}
	var body map[string]any
	if err := json.Unmarshal(raw, &body); err != nil || body == nil {
		return oauthResponse{}, &OAuthError{
			Code:       "invalid_json_response",
			HTTPStatus: resp.StatusCode,
		}
	}
	errCode := strField(body, "error")
	return oauthResponse{
		ok:     resp.StatusCode >= 200 && resp.StatusCode < 300 && errCode == "",
		status: resp.StatusCode,
		body:   body,
		errStr: errCode,
	}, nil
}

// StartDevice initiates the OAuth 2.0 device authorization flow with PKCE S256
// against the site's account host.
func (c *Client) StartDevice(ctx context.Context, site Site) (*DeviceAuth, error) {
	verifierBytes := make([]byte, 32)
	if _, err := rand.Read(verifierBytes); err != nil {
		return nil, fmt.Errorf("generate pkce verifier: %w", err)
	}
	verifier := base64.RawURLEncoding.EncodeToString(verifierBytes)
	sum := sha256.Sum256([]byte(verifier))
	challenge := base64.RawURLEncoding.EncodeToString(sum[:])

	fields := url.Values{
		"client_id":             {clientID},
		"scope":                 {oauthScope},
		"audience":              {oauthAudience},
		"code_challenge":        {challenge},
		"code_challenge_method": {"S256"},
	}
	r, err := c.postOAuthForm(ctx, site, site.Account+"/oauth2/device/code", fields, 30*time.Second)
	if err != nil {
		return nil, err
	}
	if !r.ok {
		code := r.errStr
		if code == "" {
			code = "oauth_request_failed"
		}
		return nil, &OAuthError{Code: code, HTTPStatus: r.status}
	}

	b := r.body
	userCode := strField(b, "user_code")
	deviceCode := strField(b, "device_code")
	expiredIn, hasExpiredIn := posNum(b, "expired_in")
	// MiniMax's own variant: no device_code, poll by user_code, expired_in
	// may be a millisecond timestamp, interval is in milliseconds.
	byUser := deviceCode == "" && userCode != "" && hasExpiredIn
	uri := strField(b, "verification_uri")
	if uri == "" {
		uri = strField(b, "verification_url")
	}
	completeURI := strField(b, "verification_uri_complete")
	if completeURI == "" {
		completeURI = uri
	}

	var expiresInSec float64
	if v, ok := posNum(b, "expires_in"); ok {
		expiresInSec = v
	} else if hasExpiredIn {
		if expiredIn < 1e12 {
			expiresInSec = expiredIn
		} else {
			msLeft := expiredIn - float64(time.Now().UnixMilli())
			if msLeft > 0 {
				expiresInSec = math.Ceil(msLeft / 1000)
			}
		}
	}

	interval := defaultPollWait
	if iv, ok := posNum(b, "interval"); ok {
		if byUser {
			interval = time.Duration(iv) * time.Millisecond
		} else {
			interval = time.Duration(iv) * time.Second
		}
	}
	if interval < 500*time.Millisecond {
		interval = 500 * time.Millisecond
	}

	hasPollCode := deviceCode != "" || (byUser && userCode != "")
	if !hasPollCode || userCode == "" || completeURI == "" {
		return nil, &OAuthError{Code: "invalid_device_authorization_response"}
	}

	ttl := defaultSignInTTL
	if expiresInSec > 0 {
		ttl = time.Duration(expiresInSec) * time.Second
	}

	return &DeviceAuth{
		Verifier:        verifier,
		UserCode:        userCode,
		DeviceCode:      deviceCode,
		PollByUser:      byUser,
		VerificationURL: completeURI,
		ExpiresAt:       time.Now().Add(ttl),
		Interval:        interval,
	}, nil
}

// PollDevice polls MiniMax's OAuth token endpoint until the user approves,
// denies, the code expires, or ctx is cancelled.
func (c *Client) PollDevice(ctx context.Context, site Site, d *DeviceAuth) (*Token, error) {
	wait := d.Interval
	if wait <= 0 {
		wait = defaultPollWait
	}
	delay := wait
	failures := 0

	for {
		remaining := time.Until(d.ExpiresAt)
		if remaining <= 0 {
			return nil, &OAuthError{Code: "expired_token", Message: "the sign-in code expired"}
		}
		sleepDur := delay
		if sleepDur > remaining {
			sleepDur = remaining
		}
		timer := time.NewTimer(sleepDur)
		select {
		case <-ctx.Done():
			timer.Stop()
			return nil, ctx.Err()
		case <-timer.C:
		}
		remaining = time.Until(d.ExpiresAt)
		if remaining <= 0 {
			return nil, &OAuthError{Code: "expired_token", Message: "the sign-in code expired"}
		}

		fields := url.Values{
			"grant_type":    {oauthDeviceGrant},
			"client_id":     {clientID},
			"code_verifier": {d.Verifier},
		}
		if d.PollByUser {
			fields.Set("user_code", d.UserCode)
		} else {
			fields.Set("device_code", d.DeviceCode)
		}

		reqTimeout := 30 * time.Second
		if remaining < reqTimeout {
			reqTimeout = remaining
		}
		r, err := c.postOAuthForm(ctx, site, site.Account+"/oauth2/token", fields, reqTimeout)
		if err == nil && !r.ok && r.errStr != "authorization_pending" && r.errStr != "slow_down" {
			code := r.errStr
			if code == "" {
				code = "device_authorization_failed"
			}
			err = &OAuthError{Code: code, HTTPStatus: r.status}
		}
		if err != nil {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			if !IsTransientDeviceError(err) || failures >= maxPollRetries {
				return nil, err
			}
			failures++
			base := wait
			if base < time.Second {
				base = time.Second
			}
			backoff := base * time.Duration(1<<failures)
			if backoff > 30*time.Second {
				backoff = 30 * time.Second
			}
			if backoff < wait {
				backoff = wait
			}
			delay = backoff
			continue
		}

		failures = 0
		delay = wait

		status := strField(r.body, "status")
		if (r.ok && status == "pending") || r.errStr == "authorization_pending" {
			continue
		}
		if (r.ok && status == "slow_down") || r.errStr == "slow_down" {
			wait += 5 * time.Second
			delay = wait
			continue
		}
		if r.ok && (status == "denied" || status == "access_denied") {
			return nil, &OAuthError{Code: "access_denied", Message: "the sign-in was turned down"}
		}
		if r.ok && (status == "expired" || status == "expired_token") {
			return nil, &OAuthError{Code: "expired_token", Message: "the sign-in code expired"}
		}
		if r.ok {
			return parseTokenResponse(r.body, "")
		}
		code := r.errStr
		if code == "" {
			code = "device_authorization_failed"
		}
		return nil, &OAuthError{Code: code, HTTPStatus: r.status}
	}
}

// RefreshToken trades a refresh token for a new access token. Callers must
// serialize refreshes per account because MiniMax refresh tokens are
// single-use.
func (c *Client) RefreshToken(ctx context.Context, site Site, refresh string) (*Token, error) {
	refresh = strings.TrimSpace(refresh)
	if refresh == "" {
		return nil, &OAuthError{Code: "invalid_grant", HTTPStatus: http.StatusBadRequest, Message: "no refresh token available"}
	}
	fields := url.Values{
		"grant_type":    {"refresh_token"},
		"refresh_token": {refresh},
		"client_id":     {clientID},
		"scope":         {oauthScope},
		"audience":      {oauthAudience},
	}
	r, err := c.postOAuthForm(ctx, site, site.Account+"/oauth2/token", fields, 30*time.Second)
	if err != nil {
		return nil, err
	}
	if !r.ok {
		code := r.errStr
		if code == "" {
			code = "oauth_request_failed"
		}
		return nil, &OAuthError{Code: code, HTTPStatus: r.status}
	}
	return parseTokenResponse(r.body, refresh)
}

func parseTokenResponse(body map[string]any, fallbackRefresh string) (*Token, error) {
	access := strField(body, "access_token")
	expiresIn, ok := posNum(body, "expires_in")
	if access == "" || !ok {
		return nil, &OAuthError{Code: "invalid_token_response"}
	}
	refresh := strField(body, "refresh_token")
	if refresh == "" {
		refresh = fallbackRefresh
	}
	claims := decodeJWTPayload(access)
	return &Token{
		AccessToken:  access,
		RefreshToken: refresh,
		ExpiresAt:    time.Now().Add(time.Duration(expiresIn) * time.Second),
		Subject:      strField(claims, "sub"),
		AccountID:    strField(claims, "account_id"),
	}, nil
}

func decodeJWTPayload(token string) map[string]any {
	parts := strings.Split(token, ".")
	if len(parts) < 2 {
		return nil
	}
	raw, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return nil
	}
	var claims map[string]any
	if err := json.Unmarshal(raw, &claims); err != nil {
		return nil
	}
	return claims
}

func strField(m map[string]any, key string) string {
	if m == nil {
		return ""
	}
	v, ok := m[key].(string)
	if !ok {
		return ""
	}
	return strings.TrimSpace(v)
}

func posNum(m map[string]any, key string) (float64, bool) {
	if m == nil {
		return 0, false
	}
	switch v := m[key].(type) {
	case float64:
		if v > 0 && !math.IsNaN(v) && !math.IsInf(v, 0) {
			return v, true
		}
	case json.Number:
		f, err := v.Float64()
		if err == nil && f > 0 && !math.IsNaN(f) && !math.IsInf(f, 0) {
			return f, true
		}
	}
	return 0, false
}
