// Package workbuddy implements the WorkBuddy login and token exchange flow
// used by the built-in workbuddy upstream.
//
// WorkBuddy does not hand out static API keys. The desktop app asks the
// product gateway for an auth state, opens the returned login page in a
// browser, and polls the gateway until the user finishes the login there.
// This package speaks the same server-side protocol so the gateway can run
// that login on behalf of an administrator and keep the session fresh.
package workbuddy

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/pw/llmgw/internal/preset"
)

const (
	// Platform is the platform query parameter of the auth state endpoint.
	Platform = "workbuddy"
	// PendingTokenCode is the business code the token endpoint returns while
	// the user has not finished logging in.
	PendingTokenCode = 11217
	// PendingAccountCode is the matching pending code of the account endpoint.
	PendingAccountCode = 12151
	// PollInterval is how often the desktop client polls after opening the
	// login page.
	PollInterval = time.Second
	// LoginTimeout bounds how long a login page stays pending.
	LoginTimeout = 5 * time.Minute
	// RefreshLead is how long before access token expiry the token is
	// refreshed in the background, matching the desktop client's schedule.
	RefreshLead = 24 * time.Hour
)

// pollEvery is a variable so tests can shorten the polling interval.
var pollEvery = PollInterval

// Endpoints groups the WorkBuddy product gateway addresses derived from an
// OpenAI-compatible base URL (for example https://www.workbuddy.cn/v2).
type Endpoints struct {
	Origin   string
	AuthBase string
}

// EndpointsFor resolves the auth endpoints from an instance's OpenAI base URL.
func EndpointsFor(baseURL string) (Endpoints, error) {
	u, err := url.Parse(strings.TrimSpace(baseURL))
	if err != nil || u.Scheme == "" || u.Host == "" {
		return Endpoints{}, fmt.Errorf("invalid workbuddy base url %q", baseURL)
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return Endpoints{}, fmt.Errorf("unsupported workbuddy base url scheme %q", u.Scheme)
	}
	origin := u.Scheme + "://" + u.Host
	return Endpoints{Origin: origin, AuthBase: origin + "/v2/plugin"}, nil
}

// State is the response of the auth state endpoint.
type State struct {
	State   string `json:"state"`
	AuthURL string `json:"authUrl"`
}

// Token is the auth token payload returned by the token and refresh endpoints.
type Token struct {
	AccessToken      string `json:"accessToken"`
	RefreshToken     string `json:"refreshToken"`
	TokenType        string `json:"tokenType"`
	ExpiresIn        int64  `json:"expiresIn"`
	RefreshExpiresIn int64  `json:"refreshExpiresIn"`
	ExpiresAt        int64  `json:"expiresAt"`
	RefreshExpiresAt int64  `json:"refreshExpiresAt"`
	Scope            string `json:"scope"`
	Domain           string `json:"domain"`
	SessionState     string `json:"sessionState"`
}

// UnmarshalJSON accepts both the camelCase fields the product gateway returns
// and snake_case variants used by some gateway versions.
func (t *Token) UnmarshalJSON(data []byte) error {
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	t.AccessToken = firstString(raw, "accessToken", "access_token")
	t.RefreshToken = firstString(raw, "refreshToken", "refresh_token")
	t.TokenType = firstString(raw, "tokenType", "token_type")
	t.Scope = firstString(raw, "scope")
	t.Domain = firstString(raw, "domain")
	t.SessionState = firstString(raw, "sessionState", "session_state")
	t.ExpiresIn = firstInt(raw, "expiresIn", "expires_in")
	t.RefreshExpiresIn = firstInt(raw, "refreshExpiresIn", "refresh_expires_in")
	t.ExpiresAt = firstInt(raw, "expiresAt", "expires_at")
	t.RefreshExpiresAt = firstInt(raw, "refreshExpiresAt", "refresh_expires_at")
	return nil
}

// Account is the subset of the WorkBuddy account payload the gateway keeps.
type Account struct {
	UID            string `json:"uid"`
	UIN            string `json:"uin,omitempty"`
	Nickname       string `json:"nickname,omitempty"`
	Type           string `json:"type,omitempty"`
	EnterpriseID   string `json:"enterprise_id,omitempty"`
	EnterpriseName string `json:"enterprise_name,omitempty"`
	OneIDAccountID string `json:"oneid_account_id,omitempty"`
	LoginMethod    string `json:"login_method,omitempty"`
}

// UnmarshalJSON accepts both the camelCase and snake_case account fields.
func (a *Account) UnmarshalJSON(data []byte) error {
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	a.UID = firstString(raw, "uid")
	a.UIN = firstString(raw, "uin")
	a.Nickname = firstString(raw, "nickname")
	a.Type = firstString(raw, "type")
	a.EnterpriseID = firstString(raw, "enterpriseId", "enterprise_id")
	a.EnterpriseName = firstString(raw, "enterpriseName", "enterprise_name")
	a.OneIDAccountID = firstString(raw, "oneidAccountId", "oneid_account_id")
	a.LoginMethod = firstString(raw, "loginMethod", "login_method")
	return nil
}

// StoredAuth is the encrypted-at-rest form of one logged-in WorkBuddy session.
type StoredAuth struct {
	AccessToken        string         `json:"access_token"`
	RefreshToken       string         `json:"refresh_token,omitempty"`
	TokenType          string         `json:"token_type,omitempty"`
	Domain             string         `json:"domain,omitempty"`
	ExpiresAt          time.Time      `json:"expires_at"`
	RefreshExpiresAt   time.Time      `json:"refresh_expires_at"`
	SessionState       string         `json:"session_state,omitempty"`
	DeviceNonce        string         `json:"device_nonce,omitempty"`
	DeviceID           string         `json:"device_id,omitempty"`
	DeviceName         string         `json:"device_name,omitempty"`
	DeviceTokenProfile string         `json:"device_token_profile,omitempty"`
	ProxyURL           string         `json:"proxy_url,omitempty"`
	SessionDead        bool           `json:"session_dead,omitempty"`
	SessionDeadAt      string         `json:"session_dead_at,omitempty"`
	SessionDeadReason  string         `json:"session_dead_reason,omitempty"`
	LastCheckinDate    string         `json:"last_checkin_date,omitempty"`
	LastCheckinAt      string         `json:"last_checkin_at,omitempty"`
	LastCheckinStatus  string         `json:"last_checkin_status,omitempty"`
	CheckinStatus      *CheckinStatus `json:"checkin_status,omitempty"`
	TravelStatus       *TravelStatus  `json:"travel_status,omitempty"`
	Credits            *CreditsInfo   `json:"credits,omitempty"`
	Account            Account        `json:"account"`
	UpdatedAt          time.Time      `json:"updated_at"`
}

// Fingerprint returns the stored per-account device identity.
func (a StoredAuth) Fingerprint() Fingerprint {
	return Fingerprint{
		DeviceNonce: a.DeviceNonce,
		DeviceID:    a.DeviceID,
		DeviceName:  a.DeviceName,
	}
}

// CreditsInfo is the account credit (积分) snapshot reported by WorkBuddy.
type CreditsInfo struct {
	Remaining        int64           `json:"remaining"`
	Total            int64           `json:"total"`
	Used             int64           `json:"used"`
	Unlimited        bool            `json:"unlimited,omitempty"`
	Plan             string          `json:"plan,omitempty"`
	EarliestExpiry   string          `json:"earliest_expiry,omitempty"`
	ExpiringPackages []CreditPackage `json:"expiring_packages,omitempty"`
	UpdatedAt        string          `json:"updated_at,omitempty"`
}

// CreditPackage is one active credit package with a remaining balance and
// (when applicable) its expiration time.
type CreditPackage struct {
	PackageCode string  `json:"package_code,omitempty"`
	PackageName string  `json:"package_name,omitempty"`
	Remaining   float64 `json:"remaining"`
	ExpiresAt   string  `json:"expires_at,omitempty"`
	GrantSource string  `json:"grant_source,omitempty"`
	GrantReason string  `json:"grant_reason,omitempty"`
}

var creditPaidPackageCodes = [...]string{
	"TCACA_code_002_AkiJS3ZHF5", "TCACA_code_005_maRGyrHhw1", "TCACA_code_003_FAnt7lcmRT",
	"TCACA_code_023_4xbGhMrE6q", "TCACA_code_026_BaESVICNoi", "TCACA_code_027_0FCGVA6vSa",
	"TCACA_code_043_6oIkxT7Z0S", "TCACA_code_009_0XmEQc2xOf", "TCACA_code_038_OhvqZtiPKr",
	"TCACA_code_036_lupO5WgNdG",
}

var creditFreePackageCodes = [...]string{
	"TCACA_code_001_PqouKr6QWV", "TCACA_code_008_cfWoLwvjU4", "TCACA_code_035_ArVxJcGDsm",
	"TCACA_code_006_DbXS0lrypC", "TCACA_code_039_KRcQj7wUat", "TCACA_code_040_mi9rCYg46x",
	"TCACA_code_007_nzdH5h4Nl0", "TCACA_code_028_NtpWi0jzXs", "TCACA_code_037_WxOD3MpI2o",
	"TCACA_code_029_6wCGEWquYy", "TCACA_code_030_BjSt89qTvr",
}

// Fingerprint is the per-account device identity reported to WorkBuddy. It
// mirrors the desktop app: a 32-hex browser login nonce (ww_device_nonce), a
// UUID device id (X-Device-Id / X-Channel-Device-Id) and a device name
// (X-Device-Name). Distinct accounts use distinct fingerprints so risk
// control does not link them as one device.
type Fingerprint struct {
	DeviceNonce string `json:"device_nonce,omitempty"`
	DeviceID    string `json:"device_id,omitempty"`
	DeviceName  string `json:"device_name,omitempty"`
}

// NewFingerprint generates a fresh device identity for one WorkBuddy account.
func NewFingerprint() (Fingerprint, error) {
	nonce := make([]byte, 16)
	if _, err := rand.Read(nonce); err != nil {
		return Fingerprint{}, fmt.Errorf("generate WorkBuddy device nonce: %w", err)
	}
	idBytes := make([]byte, 16)
	if _, err := rand.Read(idBytes); err != nil {
		return Fingerprint{}, fmt.Errorf("generate WorkBuddy device id: %w", err)
	}
	idBytes[6] = (idBytes[6] & 0x0f) | 0x40
	idBytes[8] = (idBytes[8] & 0x3f) | 0x80
	deviceID := fmt.Sprintf("%x-%x-%x-%x-%x",
		idBytes[0:4], idBytes[4:6], idBytes[6:8], idBytes[8:10], idBytes[10:16])

	const alphabet = "ABCDEFGHJKLMNPQRSTUVWXYZ23456789"
	randomSuffix := make([]byte, 7)
	if _, err := rand.Read(randomSuffix); err != nil {
		return Fingerprint{}, fmt.Errorf("generate WorkBuddy device name: %w", err)
	}
	suffix := make([]byte, 7)
	for i, b := range randomSuffix {
		suffix[i] = alphabet[int(b)%len(alphabet)]
	}
	return Fingerprint{
		DeviceNonce: hex.EncodeToString(nonce),
		DeviceID:    deviceID,
		DeviceName:  "DESKTOP-" + string(suffix),
	}, nil
}

// NewStoredAuth converts one login result into its stored form.
func NewStoredAuth(t *Token, account *Account, now time.Time) StoredAuth {
	auth := StoredAuth{
		AccessToken:  t.AccessToken,
		RefreshToken: t.RefreshToken,
		TokenType:    t.TokenType,
		Domain:       t.Domain,
		SessionState: t.SessionState,
		UpdatedAt:    now.UTC(),
	}
	if t.ExpiresAt > 0 {
		auth.ExpiresAt = time.UnixMilli(t.ExpiresAt).UTC()
	} else if t.ExpiresIn > 0 {
		auth.ExpiresAt = now.Add(time.Duration(t.ExpiresIn) * time.Second).UTC()
	}
	if t.RefreshExpiresAt > 0 {
		auth.RefreshExpiresAt = time.UnixMilli(t.RefreshExpiresAt).UTC()
	} else if t.RefreshExpiresIn > 0 {
		auth.RefreshExpiresAt = now.Add(time.Duration(t.RefreshExpiresIn) * time.Second).UTC()
	}
	if account != nil {
		auth.Account = *account
	}
	return auth
}

// DecodeStoredAuth parses the plaintext JSON of a stored WorkBuddy session.
func DecodeStoredAuth(raw string) (StoredAuth, error) {
	var auth StoredAuth
	if err := json.Unmarshal([]byte(raw), &auth); err != nil {
		return StoredAuth{}, fmt.Errorf("decode WorkBuddy auth: %w", err)
	}
	if auth.AccessToken == "" {
		return StoredAuth{}, errors.New("stored workbuddy auth has no access token")
	}
	return auth, nil
}

// StoredAuthBundleVersion is the version of the multi-account stored form.
const StoredAuthBundleVersion = 2

// storedAuthBundle wraps the versioned multi-account payload stored in the
// encrypted WorkBuddy auth column.
type storedAuthBundle struct {
	Version  int          `json:"version"`
	Accounts []StoredAuth `json:"accounts"`
}

// EncodeStoredAccounts serializes an account pool into its stored JSON form.
// An empty pool encodes to an empty string so the column can be cleared.
func EncodeStoredAccounts(accounts []StoredAuth) (string, error) {
	if len(accounts) == 0 {
		return "", nil
	}
	raw, err := json.Marshal(storedAuthBundle{
		Version:  StoredAuthBundleVersion,
		Accounts: accounts,
	})
	if err != nil {
		return "", fmt.Errorf("encode WorkBuddy accounts: %w", err)
	}
	return string(raw), nil
}

// DecodeStoredAccounts parses the multi-account bundle or the legacy
// single-account blob written before account pools existed.
func DecodeStoredAccounts(raw string) ([]StoredAuth, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return nil, nil
	}
	var probe struct {
		Version  int             `json:"version"`
		Accounts json.RawMessage `json:"accounts"`
	}
	if err := json.Unmarshal([]byte(trimmed), &probe); err == nil &&
		(probe.Version >= StoredAuthBundleVersion || len(probe.Accounts) > 0) {
		var bundle storedAuthBundle
		if err := json.Unmarshal([]byte(trimmed), &bundle); err != nil {
			return nil, fmt.Errorf("decode WorkBuddy accounts: %w", err)
		}
		out := make([]StoredAuth, 0, len(bundle.Accounts))
		for _, auth := range bundle.Accounts {
			if auth.AccessToken != "" {
				out = append(out, auth)
			}
		}
		return out, nil
	}
	auth, err := DecodeStoredAuth(trimmed)
	if err != nil {
		return nil, err
	}
	return []StoredAuth{auth}, nil
}

// AccountKey returns the stable identity of one stored account: the WorkBuddy
// account uid when present, otherwise a fingerprint of its tokens.
func AccountKey(auth StoredAuth) string {
	if uid := strings.TrimSpace(auth.Account.UID); uid != "" {
		return uid
	}
	seed := auth.RefreshToken
	if seed == "" {
		seed = auth.AccessToken
	}
	sum := sha256.Sum256([]byte(seed))
	return "token:" + hex.EncodeToString(sum[:8])
}

// UpsertStoredAccount inserts or replaces the account with the same key.
func UpsertStoredAccount(accounts []StoredAuth, auth StoredAuth) []StoredAuth {
	key := AccountKey(auth)
	for i := range accounts {
		if AccountKey(accounts[i]) == key {
			accounts[i] = auth
			return accounts
		}
	}
	return append(accounts, auth)
}

// RemoveStoredAccount removes one account by uid (or AccountKey value).
func RemoveStoredAccount(accounts []StoredAuth, id string) []StoredAuth {
	out := make([]StoredAuth, 0, len(accounts))
	for _, auth := range accounts {
		if auth.Account.UID == id || AccountKey(auth) == id {
			continue
		}
		out = append(out, auth)
	}
	return out
}

// NeedsRefresh reports whether the access token is gone or will expire within
// the lead window.
func (a StoredAuth) NeedsRefresh(now time.Time, lead time.Duration) bool {
	if a.AccessToken == "" {
		return true
	}
	if a.ExpiresAt.IsZero() {
		return false
	}
	return !now.Add(lead).Before(a.ExpiresAt)
}

// RefreshExpired reports whether the refresh token is unusable at now.
func (a StoredAuth) RefreshExpired(now time.Time) bool {
	return a.RefreshToken == "" || (!a.RefreshExpiresAt.IsZero() && !now.Before(a.RefreshExpiresAt))
}

// Client speaks the WorkBuddy auth protocol for one product gateway origin.
type Client struct {
	HTTP      *http.Client
	Endpoints Endpoints
}

// NewClient builds a client for the given OpenAI-compatible base URL.
func NewClient(baseURL string, httpClient *http.Client) (*Client, error) {
	endpoints, err := EndpointsFor(baseURL)
	if err != nil {
		return nil, err
	}
	if httpClient == nil {
		httpClient = &http.Client{Timeout: 30 * time.Second}
	}
	return &Client{HTTP: httpClient, Endpoints: endpoints}, nil
}

type envelope struct {
	Code json.RawMessage `json:"code"`
	Msg  string          `json:"msg"`
	Data json.RawMessage `json:"data"`
}

type apiResponse struct {
	Status  int
	Code    int
	HasCode bool
	Msg     string
	Data    json.RawMessage
}

// APIError represents an HTTP >= 400 or non-zero business code returned by the
// WorkBuddy product gateway.
type APIError struct {
	Status  int
	Code    int
	HasCode bool
	Msg     string
}

func (e *APIError) Error() string {
	if e.Status >= 400 {
		if e.Msg != "" {
			return fmt.Errorf("workbuddy API HTTP %d: %s", e.Status, e.Msg).Error()
		}
		return fmt.Errorf("workbuddy API HTTP %d", e.Status).Error()
	}
	if e.Msg != "" {
		return fmt.Errorf("workbuddy API code %d: %s", e.Code, e.Msg).Error()
	}
	return fmt.Errorf("workbuddy API code %d", e.Code).Error()
}

// RefreshRevokedCode is the WorkBuddy business code returned when the refresh
// token has been revoked server-side (for example invalid_grant).
const RefreshRevokedCode = 12153

// IsUnauthorized reports whether err indicates the WorkBuddy session or
// refresh token was rejected as unauthorized / revoked by the upstream.
func IsUnauthorized(err error) bool {
	var apiErr *APIError
	if !errors.As(err, &apiErr) {
		return false
	}
	if apiErr.Status == http.StatusUnauthorized || (apiErr.HasCode && apiErr.Code == RefreshRevokedCode) {
		return true
	}
	msg := strings.ToLower(apiErr.Msg)
	return strings.Contains(msg, "invalid_grant") || strings.Contains(msg, "refresh token revoked")
}

type fingerprintContextKey struct{}
type deviceTokenContextKey struct{}
type clientPlatformContextKey struct{}

// WithFingerprint attaches one account's device fingerprint to ctx so
// control-plane API calls carry its X-Device-Id / X-Channel-Device-Id /
// X-Device-Name headers consistently.
func WithFingerprint(ctx context.Context, fp Fingerprint) context.Context {
	if fp.DeviceID == "" && fp.DeviceName == "" && fp.DeviceNonce == "" {
		return ctx
	}
	return context.WithValue(ctx, fingerprintContextKey{}, fp)
}

// FingerprintFromContext returns the device fingerprint attached to ctx, if any.
func FingerprintFromContext(ctx context.Context) Fingerprint {
	if ctx == nil {
		return Fingerprint{}
	}
	fp, _ := ctx.Value(fingerprintContextKey{}).(Fingerprint)
	return fp
}

// WithDeviceToken attaches an X-Device-Token value to ctx so control-plane
// WorkBuddy API calls (login, refresh, check-in, travel, credits, models)
// send the risk-control token consistently.
func WithDeviceToken(ctx context.Context, token string) context.Context {
	tok := strings.TrimSpace(token)
	if tok == "" {
		return ctx
	}
	return context.WithValue(ctx, deviceTokenContextKey{}, tok)
}

// DeviceTokenFromContext returns the X-Device-Token attached to ctx, if any.
func DeviceTokenFromContext(ctx context.Context) string {
	if ctx == nil {
		return ""
	}
	tok, _ := ctx.Value(deviceTokenContextKey{}).(string)
	return tok
}

// WithClientPlatform overrides X-Client-Platform for control-plane WorkBuddy
// calls on ctx (for example "macos" when using the native macOS Turing SDK).
func WithClientPlatform(ctx context.Context, platform string) context.Context {
	p := strings.TrimSpace(platform)
	if p == "" {
		return ctx
	}
	return context.WithValue(ctx, clientPlatformContextKey{}, p)
}

// ClientPlatformFromContext returns the X-Client-Platform override on ctx.
func ClientPlatformFromContext(ctx context.Context) string {
	if ctx == nil {
		return ""
	}
	p, _ := ctx.Value(clientPlatformContextKey{}).(string)
	return p
}

func (r *apiResponse) check() error {
	if r.Status >= 400 {
		return &APIError{Status: r.Status, Code: r.Code, HasCode: r.HasCode, Msg: r.Msg}
	}
	if r.HasCode && r.Code != 0 {
		return &APIError{Status: r.Status, Code: r.Code, HasCode: r.HasCode, Msg: r.Msg}
	}
	return nil
}

func (c *Client) request(ctx context.Context, method, path string, body any, headers map[string]string) (*apiResponse, error) {
	return c.requestURL(ctx, method, c.Endpoints.AuthBase+path, body, headers)
}

func (c *Client) requestURL(ctx context.Context, method, target string, body any, headers map[string]string) (*apiResponse, error) {
	var payload io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			return nil, fmt.Errorf("marshal WorkBuddy request: %w", err)
		}
		payload = bytes.NewReader(raw)
	}
	req, err := http.NewRequestWithContext(ctx, method, target, payload)
	if err != nil {
		return nil, fmt.Errorf("build WorkBuddy request: %w", err)
	}
	req.Header.Set("Accept", "application/json, text/plain, */*")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	for k, v := range preset.WorkBuddyControlHeaders() {
		req.Header.Set(k, v)
	}
	if platform := ClientPlatformFromContext(ctx); platform != "" {
		req.Header.Set("X-Client-Platform", platform)
	}
	req.Header.Set("X-Domain", domainOf(c.Endpoints.Origin))
	if reqID, rerr := randomHex16(); rerr == nil {
		req.Header.Set("X-Request-ID", reqID)
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	req.Header.Del("X-Machine-ID")
	req.Header.Del("X-Session-ID")
	req.Header.Del("X-Device-Token-Error")
	if dt := DeviceTokenFromContext(ctx); dt != "" {
		req.Header.Set("X-Device-Token", dt)
	} else {
		req.Header.Del("X-Device-Token")
	}
	NormalizeWireHeaderCase(req.Header)
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return nil, fmt.Errorf("request WorkBuddy %s: %w", target, err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return nil, fmt.Errorf("read WorkBuddy %s response: %w", target, err)
	}
	out := &apiResponse{Status: resp.StatusCode}
	var env envelope
	if len(bytes.TrimSpace(raw)) > 0 {
		if err := json.Unmarshal(raw, &env); err != nil {
			if resp.StatusCode >= 400 {
				out.Msg = strings.TrimSpace(string(raw))
				return out, nil
			}
			return nil, fmt.Errorf("decode WorkBuddy %s response: %w", target, err)
		}
		out.Msg = env.Msg
		out.Data = env.Data
		if len(env.Code) > 0 && string(env.Code) != "null" {
			if code, ok := parseCode(env.Code); ok {
				out.Code = code
				out.HasCode = true
			}
		}
	}
	return out, nil
}

// CheckinResult is the business outcome of one daily check-in attempt.
type CheckinResult struct {
	Code           int
	Msg            string
	Status         string
	Claimed        bool
	AlreadyClaimed bool
	NotEligible    bool
	EventEnded     bool
	Credit         int64
	DailyCredit    int64
	StreakDays     int64
}

// CheckinMilestone is one cumulative or streak reward step of the check-in
// activity.
type CheckinMilestone struct {
	Days    int64  `json:"days"`
	Type    string `json:"type"`
	Credit  int64  `json:"credit"`
	Claimed bool   `json:"claimed"`
}

// CheckinTier is the current daily-credit tier of a check-in account.
type CheckinTier struct {
	DailyCredit int64 `json:"daily_credit"`
	MaxCredits  int64 `json:"max_credits"`
}

// CheckinTierUpgrade is one next-tier option with its daily credit gain.
type CheckinTierUpgrade struct {
	DailyCredit    int64 `json:"daily_credit"`
	MaxCredits     int64 `json:"max_credits"`
	MaxCreditsDiff int64 `json:"max_credits_diff"`
}

// CheckinTierInfo groups the current and upgradeable check-in tiers.
type CheckinTierInfo struct {
	Current  CheckinTier          `json:"current"`
	Upgrades []CheckinTierUpgrade `json:"upgrades,omitempty"`
}

// CheckinStatus is the daily check-in activity state returned by
// /v2/billing/meter/checkin-activity-status.
type CheckinStatus struct {
	Active            bool               `json:"active"`
	TodayCheckedIn    bool               `json:"today_checked_in"`
	StreakDays        int64              `json:"streak_days"`
	DailyCredit       int64              `json:"daily_credit"`
	TodayCredit       int64              `json:"today_credit"`
	IsStreakDay       bool               `json:"is_streak_day"`
	NextStreakDay     int64              `json:"next_streak_day"`
	StreakBonusDays   json.RawMessage    `json:"streak_bonus_days,omitempty"`
	StreakBonusCredit json.RawMessage    `json:"streak_bonus_credit,omitempty"`
	CheckinDates      []string           `json:"checkin_dates,omitempty"`
	TotalCredits      int64              `json:"total_credits"`
	CumulativeDays    int64              `json:"cumulative_days"`
	Milestones        []CheckinMilestone `json:"milestones,omitempty"`
	TierInfo          *CheckinTierInfo   `json:"tier_info,omitempty"`
	StartTime         json.RawMessage    `json:"start_time,omitempty"`
	EndTime           json.RawMessage    `json:"end_time,omitempty"`
	ThemeName         json.RawMessage    `json:"theme_name,omitempty"`
	Season            json.RawMessage    `json:"season,omitempty"`
	ActivityName      json.RawMessage    `json:"activity_name,omitempty"`
	ClaimButtonText   json.RawMessage    `json:"claim_button_text,omitempty"`
	ActionButton      json.RawMessage    `json:"action_button,omitempty"`
	UpdatedAt         string             `json:"updated_at,omitempty"`
}

// Settled reports whether the check-in reached a definitive daily state, so
// the scheduler should not retry again today.
func (r *CheckinResult) Settled() bool {
	if r == nil {
		return false
	}
	return r.Claimed || r.AlreadyClaimed || r.NotEligible || r.EventEnded
}

// Checkin calls the WorkBuddy daily check-in endpoint with one account's
// access token and identity headers.
func (c *Client) Checkin(ctx context.Context, accessToken, uid, enterpriseID, domain string) (*CheckinResult, error) {
	accessToken = strings.TrimSpace(accessToken)
	if accessToken == "" {
		return nil, errors.New("workbuddy check-in requires an access token")
	}
	headers := map[string]string{
		"Authorization": "Bearer " + accessToken,
	}
	if uid = strings.TrimSpace(uid); uid != "" {
		headers["X-User-Id"] = uid
	}
	if enterpriseID = strings.TrimSpace(enterpriseID); enterpriseID != "" {
		headers["X-Enterprise-Id"] = enterpriseID
		headers["X-Tenant-Id"] = enterpriseID
	}
	if domain = strings.TrimSpace(domain); domain != "" {
		headers["X-Domain"] = domain
	}
	resp, err := c.requestURL(ctx, http.MethodPost,
		c.Endpoints.Origin+"/v2/billing/meter/daily-checkin", map[string]any{}, headers)
	if err != nil {
		return nil, err
	}
	out := &CheckinResult{Code: resp.Code, Msg: resp.Msg}
	switch {
	case !resp.HasCode || resp.Code == 0:
		out.Claimed = true
		out.Status = "claimed"
	case resp.Code == 1001:
		out.AlreadyClaimed = true
		out.Status = "already_claimed"
	case resp.Code == 1002:
		out.NotEligible = true
		out.Status = "not_eligible"
	case resp.Code == 1003:
		out.EventEnded = true
		out.Status = "event_ended"
	case checkinAlreadyClaimedMessage(resp.Msg):
		out.AlreadyClaimed = true
		out.Status = "already_claimed"
	default:
		out.Status = "unknown"
		if resp.Status >= 400 {
			return nil, resp.check()
		}
	}
	if len(resp.Data) > 0 && string(resp.Data) != "null" {
		var raw map[string]json.RawMessage
		if json.Unmarshal(resp.Data, &raw) == nil {
			out.Credit = firstInt(raw, "credit")
			out.DailyCredit = firstInt(raw, "daily_credit", "dailyCredit")
			out.StreakDays = firstInt(raw, "streak_days", "streakDays")
		}
	}
	return out, nil
}

func checkinAlreadyClaimedMessage(msg string) bool {
	m := strings.ToLower(strings.TrimSpace(msg))
	if m == "" {
		return false
	}
	return strings.Contains(m, "已签到") || strings.Contains(m, "已领取") ||
		strings.Contains(m, "already checked") || strings.Contains(m, "already claimed")
}

// CheckinStatus fetches the daily check-in activity state for one account.
func (c *Client) CheckinStatus(ctx context.Context, accessToken, uid, enterpriseID, domain string) (*CheckinStatus, error) {
	accessToken = strings.TrimSpace(accessToken)
	if accessToken == "" {
		return nil, errors.New("workbuddy check-in status requires an access token")
	}
	headers := map[string]string{
		"Authorization":   "Bearer " + accessToken,
		"Accept-Language": "zh",
	}
	if uid = strings.TrimSpace(uid); uid != "" {
		headers["X-User-Id"] = uid
	}
	if enterpriseID = strings.TrimSpace(enterpriseID); enterpriseID != "" {
		headers["X-Enterprise-Id"] = enterpriseID
		headers["X-Tenant-Id"] = enterpriseID
	}
	if domain = strings.TrimSpace(domain); domain != "" {
		headers["X-Domain"] = domain
	}
	resp, err := c.requestURL(ctx, http.MethodPost,
		c.Endpoints.Origin+"/v2/billing/meter/checkin-activity-status", map[string]any{}, headers)
	if err != nil {
		return nil, err
	}
	if err := resp.check(); err != nil {
		return nil, err
	}
	if len(resp.Data) == 0 || string(resp.Data) == "null" {
		return nil, errors.New("workbuddy check-in status response is empty")
	}
	var status CheckinStatus
	if err := json.Unmarshal(resp.Data, &status); err != nil {
		return nil, fmt.Errorf("decode WorkBuddy check-in status: %w", err)
	}
	status.StreakBonusDays = trimNullRaw(status.StreakBonusDays)
	status.StreakBonusCredit = trimNullRaw(status.StreakBonusCredit)
	status.StartTime = trimNullRaw(status.StartTime)
	status.EndTime = trimNullRaw(status.EndTime)
	status.Season = trimNullRaw(status.Season)
	status.ThemeName = trimNullRaw(status.ThemeName)
	status.ActivityName = trimNullRaw(status.ActivityName)
	status.ClaimButtonText = trimNullRaw(status.ClaimButtonText)
	status.ActionButton = trimNullRaw(status.ActionButton)
	status.UpdatedAt = time.Now().UTC().Format(time.RFC3339)
	return &status, nil
}

func trimNullRaw(raw json.RawMessage) json.RawMessage {
	if len(raw) == 0 || string(bytes.TrimSpace(raw)) == "null" {
		return nil
	}
	return raw
}

// TravelLocation is one destination offered by the Buddy travel activity.
type TravelLocation struct {
	ID               int64           `json:"id"`
	Code             string          `json:"code,omitempty"`
	Name             json.RawMessage `json:"name,omitempty"`
	ExpireAt         string          `json:"expire_at,omitempty"`
	Sort             int64           `json:"sort,omitempty"`
	DurationHoursMin int64           `json:"duration_hours_min,omitempty"`
	DurationHoursMax int64           `json:"duration_hours_max,omitempty"`
	RewardCreditMin  int64           `json:"reward_credit_min,omitempty"`
	RewardCreditMax  int64           `json:"reward_credit_max,omitempty"`
}

// TravelConfig is the destination list of the Buddy travel activity.
type TravelConfig struct {
	Locations []TravelLocation `json:"locations"`
}

// TravelStatus is the current Buddy travel state.
type TravelStatus struct {
	State             string          `json:"state"`
	BuddyID           int64           `json:"buddy_id"`
	RecordID          int64           `json:"record_id"`
	Location          json.RawMessage `json:"location,omitempty"`
	DepartAt          int64           `json:"depart_at"`
	ArriveAt          int64           `json:"arrive_at"`
	ServerNow         int64           `json:"server_now"`
	Letter            json.RawMessage `json:"letter,omitempty"`
	UseDeeplink       string          `json:"use_deeplink,omitempty"`
	DailyLimitReached bool            `json:"daily_limit_reached"`
	DurationHours     int64           `json:"duration_hours"`
	RewardCredit      int64           `json:"reward_credit"`
	RewardType        string          `json:"reward_type,omitempty"`
	RewardEnergy      int64           `json:"reward_energy"`
	UpdatedAt         string          `json:"updated_at,omitempty"`
}

func workBuddyAccountHeaders(accessToken, uid, enterpriseID, domain string) map[string]string {
	headers := map[string]string{"Authorization": "Bearer " + strings.TrimSpace(accessToken)}
	if uid = strings.TrimSpace(uid); uid != "" {
		headers["X-User-Id"] = uid
	}
	if enterpriseID = strings.TrimSpace(enterpriseID); enterpriseID != "" {
		headers["X-Enterprise-Id"] = enterpriseID
		headers["X-Tenant-Id"] = enterpriseID
	}
	if domain = strings.TrimSpace(domain); domain != "" {
		headers["X-Domain"] = domain
	}
	return headers
}

// GrowthBuddy fetches the current Growth Buddy (猫猫) travel state.
func (c *Client) GrowthBuddy(ctx context.Context, accessToken, uid, enterpriseID, domain string) (json.RawMessage, error) {
	accessToken = strings.TrimSpace(accessToken)
	if accessToken == "" {
		return nil, errors.New("workbuddy growth buddy requires an access token")
	}
	headers := workBuddyAccountHeaders(accessToken, uid, enterpriseID, domain)
	resp, err := c.requestURL(ctx, http.MethodGet,
		c.Endpoints.Origin+"/v2/activity/growth/buddy/info", nil, headers)
	if err != nil {
		return nil, err
	}
	if err := resp.check(); err != nil {
		return nil, err
	}
	if len(resp.Data) == 0 || string(resp.Data) == "null" {
		return nil, errors.New("workbuddy growth buddy response is empty")
	}
	return resp.Data, nil
}

// TravelConfig fetches the list of available Buddy travel destinations.
func (c *Client) TravelConfig(ctx context.Context, accessToken, uid, enterpriseID, domain string) (*TravelConfig, error) {
	accessToken = strings.TrimSpace(accessToken)
	if accessToken == "" {
		return nil, errors.New("workbuddy travel config requires an access token")
	}
	resp, err := c.requestURL(ctx, http.MethodGet,
		c.Endpoints.Origin+"/activity/growth/buddy/travel/config", nil,
		workBuddyAccountHeaders(accessToken, uid, enterpriseID, domain))
	if err != nil {
		return nil, err
	}
	if err := resp.check(); err != nil {
		return nil, err
	}
	if len(resp.Data) == 0 || string(resp.Data) == "null" {
		return nil, errors.New("workbuddy travel config response is empty")
	}
	var cfg TravelConfig
	if err := json.Unmarshal(resp.Data, &cfg); err != nil {
		return nil, fmt.Errorf("decode WorkBuddy travel config: %w", err)
	}
	return &cfg, nil
}

// TravelStatus fetches the current Buddy travel state for one account.
func (c *Client) TravelStatus(ctx context.Context, accessToken, uid, enterpriseID, domain string) (*TravelStatus, error) {
	accessToken = strings.TrimSpace(accessToken)
	if accessToken == "" {
		return nil, errors.New("workbuddy travel status requires an access token")
	}
	resp, err := c.requestURL(ctx, http.MethodGet,
		c.Endpoints.Origin+"/activity/growth/buddy/travel/status", nil,
		workBuddyAccountHeaders(accessToken, uid, enterpriseID, domain))
	if err != nil {
		return nil, err
	}
	if err := resp.check(); err != nil {
		return nil, err
	}
	if len(resp.Data) == 0 || string(resp.Data) == "null" {
		return nil, errors.New("workbuddy travel status response is empty")
	}
	var status TravelStatus
	if err := json.Unmarshal(resp.Data, &status); err != nil {
		return nil, fmt.Errorf("decode WorkBuddy travel status: %w", err)
	}
	status.Location = trimNullRaw(status.Location)
	status.Letter = trimNullRaw(status.Letter)
	status.UpdatedAt = time.Now().UTC().Format(time.RFC3339)
	return &status, nil
}

// DepartTravel sends the Buddy (猫猫) to one travel location.
func (c *Client) DepartTravel(ctx context.Context, accessToken, uid, enterpriseID, domain string, locationID int64) error {
	accessToken = strings.TrimSpace(accessToken)
	if accessToken == "" {
		return errors.New("workbuddy travel depart requires an access token")
	}
	if locationID <= 0 {
		return errors.New("workbuddy travel depart requires a location id")
	}
	resp, err := c.requestURL(ctx, http.MethodPost,
		c.Endpoints.Origin+"/activity/growth/buddy/travel/depart",
		map[string]any{"location_id": locationID},
		workBuddyAccountHeaders(accessToken, uid, enterpriseID, domain))
	if err != nil {
		return err
	}
	return resp.check()
}

// ClaimTravelReward claims the reward of a returned Buddy (猫猫) trip.
func (c *Client) ClaimTravelReward(ctx context.Context, accessToken, uid, enterpriseID, domain string) error {
	accessToken = strings.TrimSpace(accessToken)
	if accessToken == "" {
		return errors.New("workbuddy travel reward requires an access token")
	}
	resp, err := c.requestURL(ctx, http.MethodPost,
		c.Endpoints.Origin+"/activity/growth/buddy/travel/claim", map[string]any{},
		workBuddyAccountHeaders(accessToken, uid, enterpriseID, domain))
	if err != nil {
		return err
	}
	return resp.check()
}

// Credits fetches the account credit (积分) summary. Personal accounts read
// the resource summary packages; enterprise accounts read the enterprise
// usage limit instead.
func (c *Client) Credits(ctx context.Context, accessToken, uid, enterpriseID, domain string) (*CreditsInfo, error) {
	accessToken = strings.TrimSpace(accessToken)
	if accessToken == "" {
		return nil, errors.New("workbuddy credits requires an access token")
	}
	headers := map[string]string{
		"Authorization":   "Bearer " + accessToken,
		"Accept-Language": "zh",
	}
	if uid = strings.TrimSpace(uid); uid != "" {
		headers["X-User-Id"] = uid
	}
	if enterpriseID = strings.TrimSpace(enterpriseID); enterpriseID != "" {
		headers["X-Enterprise-Id"] = enterpriseID
		headers["X-Tenant-Id"] = enterpriseID
	}
	if domain = strings.TrimSpace(domain); domain != "" {
		headers["X-Domain"] = domain
	}
	path := "/billing/meter/get-user-resource-summary"
	if enterpriseID != "" {
		path = "/v2/billing/meter/get-enterprise-user-usage"
	}
	resp, err := c.requestURL(ctx, http.MethodPost, c.Endpoints.Origin+path, map[string]any{}, headers)
	if err != nil {
		return nil, err
	}
	if err := resp.check(); err != nil {
		return nil, err
	}
	if len(resp.Data) == 0 || string(resp.Data) == "null" {
		return nil, errors.New("workbuddy credits response is empty")
	}
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(resp.Data, &raw); err != nil {
		return nil, fmt.Errorf("decode WorkBuddy credits: %w", err)
	}
	out := &CreditsInfo{UpdatedAt: time.Now().UTC().Format(time.RFC3339)}
	if enterpriseID != "" {
		limit := firstNumber(raw, "limit_num", "limitNum")
		used := firstNumber(raw, "used_num", "usedNum")
		out.Plan = "enterprise"
		if limit == -1 {
			out.Unlimited = true
			out.Used = used
			return out, nil
		}
		remaining := limit - used
		if remaining < 0 {
			remaining = 0
		}
		out.Total = limit
		out.Used = used
		out.Remaining = remaining
		return out, nil
	}
	var packages []map[string]json.RawMessage
	if rawPackages, ok := raw["Packages"]; ok {
		if err := json.Unmarshal(rawPackages, &packages); err != nil {
			return nil, fmt.Errorf("decode WorkBuddy credit packages: %w", err)
		}
	}
	if len(packages) == 0 {
		if rawPackages, ok := raw["packages"]; ok {
			if err := json.Unmarshal(rawPackages, &packages); err != nil {
				return nil, fmt.Errorf("decode WorkBuddy credit packages: %w", err)
			}
		}
	}
	var total, remaining, used int64
	for _, pkg := range packages {
		total += firstNumber(pkg, "CycleTotalCapacity", "cycle_total_capacity")
		remaining += firstNumber(pkg, "CycleRemainCapacity", "cycle_remain_capacity")
		used += firstNumber(pkg, "CycleUsedCapacity", "cycle_used_capacity")
	}
	if len(packages) == 0 {
		total = firstNumber(raw, "CycleTotalCapacity", "cycle_total_capacity")
		remaining = firstNumber(raw, "CycleRemainCapacity", "cycle_remain_capacity")
		used = firstNumber(raw, "CycleUsedCapacity", "cycle_used_capacity")
	}
	out.Total = total
	out.Remaining = remaining
	out.Used = used
	out.Plan = firstString(raw,
		"SubscriptionPackageName", "subscription_package_name",
		"SubscriptionPackageCode", "subscription_package_code")
	return out, nil
}

type creditPackageRow struct {
	PackageCode                string          `json:"PackageCode"`
	PackageName                string          `json:"PackageName"`
	Status                     int             `json:"Status"`
	CycleCapacityRemainPrecise json.RawMessage `json:"CycleCapacityRemainPrecise"`
	CapacityRemainPrecise      json.RawMessage `json:"CapacityRemainPrecise"`
	CycleEndTime               string          `json:"CycleEndTime"`
	DeductionEndTime           int64           `json:"DeductionEndTime"`
	AccountAttributes          []struct {
		Key   string `json:"Key"`
		Value string `json:"Value"`
	} `json:"AccountAttributes"`
}

// CreditPackages fetches the active credit packages of a personal account and
// returns those with remaining credits and a future/no expiry, earliest first.
// It is used to prioritize accounts whose credits expire sooner.
func (c *Client) CreditPackages(ctx context.Context, accessToken, uid, domain string) ([]CreditPackage, error) {
	accessToken = strings.TrimSpace(accessToken)
	if accessToken == "" {
		return nil, errors.New("workbuddy credit packages require an access token")
	}
	headers := map[string]string{
		"Authorization":   "Bearer " + accessToken,
		"Accept-Language": "zh",
	}
	if uid = strings.TrimSpace(uid); uid != "" {
		headers["X-User-Id"] = uid
	}
	if domain = strings.TrimSpace(domain); domain != "" {
		headers["X-Domain"] = domain
	}
	loc, err := time.LoadLocation("Asia/Shanghai")
	if err != nil {
		loc = time.FixedZone("CST", 8*3600)
	}
	now := time.Now()
	var out []CreditPackage
	var firstErr error
	for _, source := range []struct {
		path  string
		codes []string
	}{
		{"/billing/meter/get-user-resource-paid-packages", creditPaidPackageCodes[:]},
		{"/billing/meter/get-user-resource-free-packages", creditFreePackageCodes[:]},
	} {
		body := map[string]any{
			"PageNumber":         1,
			"PageSize":           200,
			"Status":             []int{0, 3},
			"IsDisplayTotalInfo": true,
			"PackageCodes":       source.codes,
		}
		resp, reqErr := c.requestURL(ctx, http.MethodPost, c.Endpoints.Origin+source.path, body, headers)
		if reqErr != nil {
			if firstErr == nil {
				firstErr = reqErr
			}
			continue
		}
		if checkErr := resp.check(); checkErr != nil {
			if firstErr == nil {
				firstErr = checkErr
			}
			continue
		}
		if len(resp.Data) == 0 || string(resp.Data) == "null" {
			continue
		}
		var payload struct {
			Accounts []creditPackageRow `json:"Accounts"`
		}
		if err := json.Unmarshal(resp.Data, &payload); err != nil {
			if firstErr == nil {
				firstErr = fmt.Errorf("decode WorkBuddy credit packages: %w", err)
			}
			continue
		}
		for _, row := range payload.Accounts {
			if row.Status != 0 {
				continue
			}
			remaining := rawFloat(row.CycleCapacityRemainPrecise)
			if len(bytes.TrimSpace(row.CycleCapacityRemainPrecise)) == 0 {
				remaining = rawFloat(row.CapacityRemainPrecise)
			}
			if remaining <= 0 {
				continue
			}
			var expiry time.Time
			if row.DeductionEndTime > 0 {
				expiry = time.UnixMilli(row.DeductionEndTime)
			}
			if cycle, parseErr := time.ParseInLocation("2006-01-02 15:04:05", strings.TrimSpace(row.CycleEndTime), loc); parseErr == nil {
				if expiry.IsZero() || cycle.Before(expiry) {
					expiry = cycle
				}
			} else if cycle, parseErr := time.Parse(time.RFC3339, strings.TrimSpace(row.CycleEndTime)); parseErr == nil {
				if expiry.IsZero() || cycle.Before(expiry) {
					expiry = cycle
				}
			}
			if !expiry.IsZero() && !expiry.After(now) {
				continue
			}
			expiresAt := ""
			if !expiry.IsZero() {
				expiresAt = expiry.UTC().Format(time.RFC3339)
			}
			var grantSource, grantReason string
			for _, attr := range row.AccountAttributes {
				switch attr.Key {
				case "grantSource":
					grantSource = attr.Value
				case "grantReason":
					grantReason = attr.Value
				}
			}
			out = append(out, CreditPackage{
				PackageCode: row.PackageCode,
				PackageName: row.PackageName,
				Remaining:   remaining,
				ExpiresAt:   expiresAt,
				GrantSource: grantSource,
				GrantReason: grantReason,
			})
		}
	}
	if len(out) == 0 && firstErr != nil {
		return nil, firstErr
	}
	sort.SliceStable(out, func(i, j int) bool {
		a, b := out[i].ExpiresAt, out[j].ExpiresAt
		if a == b {
			return false
		}
		if a == "" {
			return false
		}
		if b == "" {
			return true
		}
		return a < b
	})
	if len(out) > 10 {
		out = out[:10]
	}
	return out, nil
}

func rawFloat(raw json.RawMessage) float64 {
	if len(raw) == 0 {
		return 0
	}
	var f float64
	if err := json.Unmarshal(raw, &f); err == nil {
		return f
	}
	var s string
	if err := json.Unmarshal(raw, &s); err == nil {
		if parsed, err := strconv.ParseFloat(strings.TrimSpace(s), 64); err == nil {
			return parsed
		}
	}
	return 0
}

// AvailableModel is one entry of the WorkBuddy model catalog returned for a
// logged-in account.
type AvailableModel struct {
	ID       string   `json:"id"`
	Name     string   `json:"name,omitempty"`
	Credits  string   `json:"credits,omitempty"`
	Disabled bool     `json:"disabled,omitempty"`
	Tags     []string `json:"tags,omitempty"`
}

// ListModels queries the product gateway for the models available to the
// logged-in account. WorkBuddy exposes this list at
// /v2/enterprises/personal/models rather than at the OpenAI-compatible
// /models path, and it authenticates with the account access token plus the
// account identity headers.
func (c *Client) ListModels(ctx context.Context, accessToken, uid, domain string) ([]AvailableModel, error) {
	headers := map[string]string{
		"Authorization": "Bearer " + accessToken,
	}
	if uid != "" {
		headers["X-User-Id"] = uid
	}
	if domain != "" {
		headers["X-Domain"] = domain
	}
	resp, err := c.requestURL(ctx, http.MethodGet, c.Endpoints.Origin+"/v2/enterprises/personal/models", nil, headers)
	if err != nil {
		return nil, err
	}
	if err := resp.check(); err != nil {
		return nil, err
	}
	if len(resp.Data) == 0 || string(resp.Data) == "null" {
		return nil, errors.New("workbuddy model list response is empty")
	}
	var payload struct {
		Models []AvailableModel `json:"models"`
	}
	if err := json.Unmarshal(resp.Data, &payload); err != nil {
		return nil, fmt.Errorf("decode WorkBuddy model list: %w", err)
	}
	return payload.Models, nil
}

var noAuthHeaders = map[string]string{
	"X-No-Authorization":   "true",
	"X-No-User-Id":         "true",
	"X-No-Enterprise-Id":   "true",
	"X-No-Department-Info": "true",
	"X-No-Tenant-Id":       "true",
}

var anonIdentityHeaders = map[string]string{
	"X-No-User-Id":         "true",
	"X-No-Enterprise-Id":   "true",
	"X-No-Department-Info": "true",
	"X-No-Tenant-Id":       "true",
}

func withHeaders(base map[string]string, extra map[string]string) map[string]string {
	out := make(map[string]string, len(base)+len(extra))
	for k, v := range base {
		out[k] = v
	}
	for k, v := range extra {
		out[k] = v
	}
	return out
}

// StartAuth asks the gateway for a one-time auth state and login page URL.
func (c *Client) StartAuth(ctx context.Context) (*State, error) {
	return c.StartAuthWithFingerprint(ctx, Fingerprint{})
}

// StartAuthWithFingerprint asks the gateway for an auth state using a
// per-account device fingerprint. The device id/name travel as the desktop
// device report headers, and the nonce is appended to the login URL as
// ww_device_nonce.
func (c *Client) StartAuthWithFingerprint(ctx context.Context, fp Fingerprint) (*State, error) {
	headers := withHeaders(noAuthHeaders, fingerprintHeaders(fp))
	resp, err := c.request(ctx, http.MethodPost, "/auth/state?platform="+url.QueryEscape(Platform), map[string]any{}, headers)
	if err != nil {
		return nil, err
	}
	if err := resp.check(); err != nil {
		return nil, err
	}
	var state State
	if len(resp.Data) > 0 && string(resp.Data) != "null" {
		if err := json.Unmarshal(resp.Data, &state); err != nil {
			return nil, fmt.Errorf("decode WorkBuddy auth state: %w", err)
		}
	}
	if state.State == "" || state.AuthURL == "" {
		return nil, errors.New("workbuddy auth state response is empty")
	}
	authURL, err := alignAuthURL(state.AuthURL, c.Endpoints.Origin)
	if err != nil {
		return nil, err
	}
	decorated, err := decorateAuthURL(authURL, fp.DeviceNonce)
	if err != nil {
		return nil, err
	}
	state.AuthURL = decorated
	return &state, nil
}

// decorateAuthURL appends the official WorkBuddy desktop 5.13.2 browser login
// query parameters (version, loginSessionId, and ww_device_nonce when present)
// while preserving any query parameters already returned by the server.
func decorateAuthURL(rawURL, deviceNonce string) (string, error) {
	u, err := url.Parse(rawURL)
	if err != nil {
		return rawURL, fmt.Errorf("parse auth URL: %w", err)
	}
	q := u.Query()
	if q.Get("version") == "" {
		q.Set("version", preset.WorkBuddyClientVersion)
	}
	if q.Get("loginSessionId") == "" {
		sessionID, uuidErr := newUUIDv4()
		if uuidErr != nil {
			return "", fmt.Errorf("generate login session id: %w", uuidErr)
		}
		q.Set("loginSessionId", sessionID)
	}
	if deviceNonce != "" {
		q.Set("ww_device_nonce", deviceNonce)
	}
	u.RawQuery = q.Encode()
	return u.String(), nil
}

func newUUIDv4() (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", fmt.Errorf("generate uuid: %w", err)
	}
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16]), nil
}

func randomHex16() (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", fmt.Errorf("generate request id: %w", err)
	}
	return hex.EncodeToString(b[:]), nil
}

func fingerprintHeaders(fp Fingerprint) map[string]string {
	out := map[string]string{}
	if id := strings.TrimSpace(fp.DeviceID); id != "" {
		out["X-Device-Id"] = id
		out["X-Channel-Device-Id"] = id
	}
	if name := strings.TrimSpace(fp.DeviceName); name != "" {
		out["X-Device-Name"] = EncodeDeviceNameHeader(name)
	}
	return out
}

// EncodeDeviceNameHeader mirrors the desktop app: at most 64 code points,
// URI-encoded like encodeURIComponent (spaces become %20, not +).
func EncodeDeviceNameHeader(name string) string {
	runes := []rune(name)
	if len(runes) > 64 {
		runes = runes[:64]
	}
	return strings.ReplaceAll(url.QueryEscape(string(runes)), "+", "%20")
}

// PollToken performs one token poll. pending is true while the user has not
// finished logging in.
func (c *Client) PollToken(ctx context.Context, state string) (tok *Token, pending bool, err error) {
	resp, err := c.request(ctx, http.MethodGet, "/auth/token?state="+url.QueryEscape(state), nil, noAuthHeaders)
	if err != nil {
		return nil, false, err
	}
	if resp.HasCode && resp.Code == PendingTokenCode {
		return nil, true, nil
	}
	if resp.Status >= 400 {
		if resp.HasCode && resp.Code == PendingTokenCode {
			return nil, true, nil
		}
		return nil, false, resp.check()
	}
	if resp.HasCode && resp.Code != 0 {
		return nil, false, resp.check()
	}
	if len(resp.Data) > 0 && string(resp.Data) != "null" {
		var out Token
		if err := json.Unmarshal(resp.Data, &out); err != nil {
			return nil, false, fmt.Errorf("decode WorkBuddy token: %w", err)
		}
		if out.AccessToken != "" {
			return &out, false, nil
		}
	}
	return nil, false, errors.New("workbuddy token response is empty")
}

// WaitToken polls the token endpoint until a token arrives, the context ends,
// or LoginTimeout elapses.
func (c *Client) WaitToken(ctx context.Context, state string) (*Token, error) {
	ctx, cancel := withLoginTimeout(ctx)
	defer cancel()
	for {
		tok, pending, err := c.PollToken(ctx, state)
		if err != nil {
			return nil, err
		}
		if !pending {
			return tok, nil
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(pollEvery):
		}
	}
}

// PollAccount performs one account poll.
func (c *Client) PollAccount(ctx context.Context, accessToken string) (acct *Account, pending bool, err error) {
	headers := withHeaders(anonIdentityHeaders, map[string]string{
		"Authorization": "Bearer " + accessToken,
	})
	resp, err := c.request(ctx, http.MethodGet, "/account", nil, headers)
	if err != nil {
		return nil, false, err
	}
	if resp.HasCode && resp.Code == PendingAccountCode {
		return nil, true, nil
	}
	if resp.Status >= 400 {
		return nil, false, resp.check()
	}
	if resp.HasCode && resp.Code != 0 {
		return nil, false, resp.check()
	}
	if len(resp.Data) > 0 && string(resp.Data) != "null" {
		var out Account
		if err := json.Unmarshal(resp.Data, &out); err != nil {
			return nil, false, fmt.Errorf("decode WorkBuddy account: %w", err)
		}
		if out.UID != "" {
			return &out, false, nil
		}
	}
	return nil, false, errors.New("workbuddy account response is empty")
}

// WaitAccount polls the account endpoint until the account resolves.
func (c *Client) WaitAccount(ctx context.Context, accessToken string) (*Account, error) {
	ctx, cancel := withLoginTimeout(ctx)
	defer cancel()
	for {
		acct, pending, err := c.PollAccount(ctx, accessToken)
		if err != nil {
			return nil, err
		}
		if !pending {
			return acct, nil
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(pollEvery):
		}
	}
}

// Account fetches the current account once with an existing access token.
func (c *Client) Account(ctx context.Context, accessToken string) (*Account, error) {
	acct, _, err := c.PollAccount(ctx, accessToken)
	if err != nil {
		return nil, err
	}
	return acct, nil
}

// Refresh exchanges the refresh token for a fresh token pair.
func (c *Client) Refresh(ctx context.Context, refreshToken string) (*Token, error) {
	return c.RefreshWithAccount(ctx, refreshToken, "", "")
}

// RefreshWithAccount exchanges the refresh token for a fresh token pair while
// sending the official desktop refresh headers (Authorization + X-User-Id when
// known alongside X-Refresh-Token).
func (c *Client) RefreshWithAccount(ctx context.Context, refreshToken, accessToken, uid string) (*Token, error) {
	headers := map[string]string{
		"X-Refresh-Token":       refreshToken,
		"X-Auth-Refresh-Source": "plugin",
	}
	if at := strings.TrimSpace(accessToken); at != "" {
		headers["Authorization"] = "Bearer " + at
	} else {
		headers["X-No-Authorization"] = "true"
	}
	if u := strings.TrimSpace(uid); u != "" {
		headers["X-User-Id"] = u
	}
	resp, err := c.request(ctx, http.MethodPost, "/auth/token/refresh", map[string]any{}, headers)
	if err != nil {
		return nil, err
	}
	if err := resp.check(); err != nil {
		return nil, err
	}
	var tok Token
	if len(resp.Data) == 0 || string(resp.Data) == "null" {
		return nil, errors.New("workbuddy refresh response is empty")
	}
	if err := json.Unmarshal(resp.Data, &tok); err != nil {
		return nil, fmt.Errorf("decode WorkBuddy refresh response: %w", err)
	}
	if tok.AccessToken == "" {
		return nil, errors.New("workbuddy refresh response has no access token")
	}
	return &tok, nil
}

// Logout revokes the server session of a refresh token.
func (c *Client) Logout(ctx context.Context, refreshToken string) error {
	headers := withHeaders(noAuthHeaders, map[string]string{
		"X-Refresh-Token":       refreshToken,
		"X-Auth-Refresh-Source": "plugin",
	})
	resp, err := c.request(ctx, http.MethodPost, "/auth/logout", map[string]any{}, headers)
	if err != nil {
		return err
	}
	return resp.check()
}

func withLoginTimeout(ctx context.Context) (context.Context, context.CancelFunc) {
	if deadline, ok := ctx.Deadline(); ok && time.Until(deadline) < LoginTimeout {
		return context.WithCancel(ctx)
	}
	return context.WithTimeout(ctx, LoginTimeout)
}

func alignAuthURL(raw, origin string) (string, error) {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil {
		return "", fmt.Errorf("invalid WorkBuddy auth url: %w", err)
	}
	if !u.IsAbs() {
		base, baseErr := url.Parse(origin)
		if baseErr != nil {
			return "", fmt.Errorf("invalid WorkBuddy origin %q", origin)
		}
		u = base.ResolveReference(u)
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return "", fmt.Errorf("unsupported WorkBuddy auth url scheme %q", u.Scheme)
	}
	if u.Host == "" {
		return "", errors.New("workbuddy auth url has no host")
	}
	return u.String(), nil
}

func domainOf(origin string) string {
	u, err := url.Parse(origin)
	if err != nil {
		return ""
	}
	return u.Host
}

func firstString(raw map[string]json.RawMessage, keys ...string) string {
	for _, key := range keys {
		value, ok := raw[key]
		if !ok {
			continue
		}
		var s string
		if err := json.Unmarshal(value, &s); err == nil && s != "" {
			return s
		}
	}
	return ""
}

func firstInt(raw map[string]json.RawMessage, keys ...string) int64 {
	for _, key := range keys {
		value, ok := raw[key]
		if !ok {
			continue
		}
		var n int64
		if err := json.Unmarshal(value, &n); err == nil {
			return n
		}
		var s string
		if err := json.Unmarshal(value, &s); err == nil {
			if parsed, parseErr := strconv.ParseInt(strings.TrimSpace(s), 10, 64); parseErr == nil {
				return parsed
			}
		}
	}
	return 0
}

func firstNumber(raw map[string]json.RawMessage, keys ...string) int64 {
	for _, key := range keys {
		value, ok := raw[key]
		if !ok {
			continue
		}
		var n int64
		if err := json.Unmarshal(value, &n); err == nil {
			return n
		}
		var f float64
		if err := json.Unmarshal(value, &f); err == nil {
			return int64(f)
		}
		var s string
		if err := json.Unmarshal(value, &s); err == nil {
			if parsed, err := strconv.ParseFloat(strings.TrimSpace(s), 64); err == nil {
				return int64(parsed)
			}
		}
	}
	return 0
}

func parseCode(raw json.RawMessage) (int, bool) {
	var n int
	if err := json.Unmarshal(raw, &n); err == nil {
		return n, true
	}
	var s string
	if err := json.Unmarshal(raw, &s); err == nil {
		if parsed, parseErr := strconv.Atoi(strings.TrimSpace(s)); parseErr == nil {
			return parsed, true
		}
	}
	return 0, false
}
