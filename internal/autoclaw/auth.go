package autoclaw

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"
)

var (
	cnPhoneRe = regexp.MustCompile(`^1\d{10}$`)
	digitsRe  = regexp.MustCompile(`^\d+$`)
)

// StoredAuth is the persisted state of one AutoClaw CN account inside an
// instance's encrypted multi-account pool.
type StoredAuth struct {
	UID                string          `json:"uid"`
	DisplayName        string          `json:"display_name,omitempty"`
	PhoneMask          string          `json:"phone_mask,omitempty"`
	DeviceID           string          `json:"device_id,omitempty"`
	AccessToken        string          `json:"access_token"`
	RefreshToken       string          `json:"refresh_token,omitempty"`
	ExpiresAt          string          `json:"expires_at,omitempty"`
	SignedInAt         string          `json:"signed_in_at,omitempty"`
	ProxyURL           string          `json:"proxy_url,omitempty"`
	SessionDead        bool            `json:"session_dead,omitempty"`
	DeadReason         string          `json:"dead_reason,omitempty"`
	Wallets            *WalletSnapshot `json:"wallets,omitempty"`
	LastCheckinDate    string          `json:"last_checkin_date,omitempty"`
	LastCheckinOutcome string          `json:"last_checkin_outcome,omitempty"`
	LastCheckinMessage string          `json:"last_checkin_message,omitempty"`
}

// AccountKey returns a stable key for identifying this account within a pool.
func (a StoredAuth) AccountKey() string {
	if s := strings.TrimSpace(a.UID); s != "" {
		return s
	}
	if s := strings.TrimSpace(a.PhoneMask); s != "" {
		return s
	}
	if s := strings.TrimSpace(a.DisplayName); s != "" {
		return s
	}
	return ""
}

// Label returns a concise human-readable label for logs and UI fallback.
func (a StoredAuth) Label() string {
	if s := strings.TrimSpace(a.DisplayName); s != "" {
		return s
	}
	if s := strings.TrimSpace(a.PhoneMask); s != "" {
		return s
	}
	return strings.TrimSpace(a.UID)
}

// EncodeStoredAccounts serializes the account pool for encryption at rest.
func EncodeStoredAccounts(accounts []StoredAuth) ([]byte, error) {
	if accounts == nil {
		accounts = []StoredAuth{}
	}
	out, err := json.Marshal(accounts)
	if err != nil {
		return nil, fmt.Errorf("encode autoclaw accounts: %w", err)
	}
	return out, nil
}

// DecodeStoredAccounts deserializes the decrypted account pool JSON.
func DecodeStoredAccounts(plain []byte) ([]StoredAuth, error) {
	trimmed := strings.TrimSpace(string(plain))
	if trimmed == "" {
		return []StoredAuth{}, nil
	}
	var accounts []StoredAuth
	if err := json.Unmarshal([]byte(trimmed), &accounts); err != nil {
		return nil, fmt.Errorf("decode autoclaw accounts: %w", err)
	}
	if accounts == nil {
		accounts = []StoredAuth{}
	}
	return accounts, nil
}

// NormalizePhone strips spaces, dashes, and an optional +86 / 86 prefix, then
// validates a mainland China 11-digit mobile number.
func NormalizePhone(raw string) (string, bool) {
	s := strings.ReplaceAll(strings.TrimSpace(raw), " ", "")
	s = strings.ReplaceAll(s, "-", "")
	s = strings.TrimPrefix(s, "+86")
	if len(s) == 13 && strings.HasPrefix(s, "86") {
		s = s[2:]
	}
	if !cnPhoneRe.MatchString(s) {
		return "", false
	}
	return s, true
}

// MaskPhone masks the middle four digits of an 11-digit mobile number.
func MaskPhone(phone string) string {
	if len(phone) != 11 {
		return phone
	}
	return phone[:3] + "****" + phone[7:]
}

// TokenBundle is the normalized result of a login or refresh response.
type TokenBundle struct {
	UserID       string
	AccessToken  string
	RefreshToken string
	ExpiresAt    time.Time
}

type tokenPayload struct {
	UserID       string `json:"user_id"`
	AccessToken  string `json:"access_token"`
	RefreshToken string `json:"refresh_token"`
	ExpiresIn    int64  `json:"expires_in"`
}

func (c *Client) parseTokenPayload(raw json.RawMessage, fallbackRefresh string) (TokenBundle, error) {
	var d tokenPayload
	if err := json.Unmarshal(raw, &d); err != nil {
		return TokenBundle{}, fmt.Errorf("decode autoclaw token data: %w", err)
	}
	access := BareToken(d.AccessToken)
	if access == "" {
		return TokenBundle{}, errors.New("autoclaw token response contained no access_token")
	}
	refresh := BareToken(d.RefreshToken)
	if refresh == "" {
		refresh = BareToken(fallbackRefresh)
	}
	var expires time.Time
	if exp, ok := JWTExpiresAt(access); ok {
		expires = exp.Add(-ExpirySkew)
	} else if d.ExpiresIn > 0 {
		expires = c.now().Add(time.Duration(d.ExpiresIn)*time.Second - ExpirySkew)
	} else {
		expires = c.now().Add(FallbackExpiresIn - ExpirySkew)
	}
	uid := strings.TrimSpace(d.UserID)
	if uid == "" {
		uid = JWTStringClaim(access, "user_id")
	}
	if uid == "" {
		uid = JWTStringClaim(access, "sub")
	}
	return TokenBundle{
		UserID:       uid,
		AccessToken:  access,
		RefreshToken: refresh,
		ExpiresAt:    expires,
	}, nil
}

// SendSMSResult contains the generated device ID required for SMS login.
type SendSMSResult struct {
	DeviceID  string
	PhoneMask string
}

// SendSMSCode requests an SMS verification code from AutoClaw CN.
func (c *Client) SendSMSCode(ctx context.Context, rawPhone string) (SendSMSResult, error) {
	phone, ok := NormalizePhone(rawPhone)
	if !ok {
		return SendSMSResult{}, errors.New("请输入 11 位手机号（不带 +86）")
	}
	deviceID := NewDeviceID()
	status, env, err := c.callEnvelope(
		ctx,
		http.MethodPost,
		CNHost+"/userapi/v1/agent-send-code",
		BizHeaders("", c.now()),
		map[string]any{
			"source_id": Product,
			"device_id": deviceID,
			"phone":     phone,
		},
	)
	if err != nil {
		return SendSMSResult{}, fmt.Errorf("send autoclaw sms code: %w", err)
	}
	if env.Code == nil || *env.Code != CodeOK {
		code := 0
		if env.Code != nil {
			code = *env.Code
		}
		return SendSMSResult{}, &APIError{
			Status:  status,
			Code:    code,
			Message: env.message(),
		}
	}
	return SendSMSResult{
		DeviceID:  deviceID,
		PhoneMask: MaskPhone(phone),
	}, nil
}

// LoginSMSCode verifies an SMS code and exchanges it for AutoClaw tokens.
// The upstream validates `code` as a number when all characters are digits.
func (c *Client) LoginSMSCode(ctx context.Context, rawPhone, deviceID, rawCode string) (TokenBundle, error) {
	phone, ok := NormalizePhone(rawPhone)
	if !ok {
		return TokenBundle{}, errors.New("请输入 11 位手机号（不带 +86）")
	}
	codeStr := strings.TrimSpace(rawCode)
	if codeStr == "" {
		return TokenBundle{}, errors.New("请输入短信验证码")
	}
	var codeVal any = codeStr
	if digitsRe.MatchString(codeStr) {
		if n, err := strconv.Atoi(codeStr); err == nil {
			codeVal = n
		}
	}
	status, env, err := c.callEnvelope(
		ctx,
		http.MethodPost,
		CNHost+"/userapi/v1/agent-login/",
		BizHeaders("", c.now()),
		map[string]any{
			"source_id": Product,
			"device_id": deviceID,
			"phone":     phone,
			"code":      codeVal,
		},
	)
	if err != nil {
		return TokenBundle{}, fmt.Errorf("login autoclaw sms code: %w", err)
	}
	if env.Code == nil || *env.Code != CodeOK || len(env.Data) == 0 {
		code := 0
		if env.Code != nil {
			code = *env.Code
		}
		return TokenBundle{}, &APIError{
			Status:  status,
			Code:    code,
			Message: env.message(),
			Banned:  code == CodeBanned,
		}
	}
	return c.parseTokenPayload(env.Data, "")
}

// UserProfile holds the display metadata returned by /userapi/v1/user-profile.
type UserProfile struct {
	UserID string
	Name   string
	Phone  string
}

// DisplayName chooses the best console display name: nickname > phone > uid.
func (p *UserProfile) DisplayName(fallback string) string {
	if p == nil {
		return fallback
	}
	if s := strings.TrimSpace(p.Name); s != "" {
		return s
	}
	if s := strings.TrimSpace(p.Phone); s != "" {
		return s
	}
	if s := strings.TrimSpace(p.UserID); s != "" {
		return s
	}
	return fallback
}

// FetchUserProfile reads the signed-in account's nickname/phone/uid.
func (c *Client) FetchUserProfile(ctx context.Context, accessToken, deviceID string) (*UserProfile, error) {
	token := BareToken(accessToken)
	if token == "" {
		return nil, errors.New("empty autoclaw access token")
	}
	if strings.TrimSpace(deviceID) == "" {
		deviceID = JWTStringClaim(token, "device_id")
	}
	if strings.TrimSpace(deviceID) == "" {
		deviceID = NewDeviceID()
	}
	status, env, err := c.callEnvelope(
		ctx,
		http.MethodPost,
		CNHost+"/userapi/v1/user-profile",
		BizHeaders(token, c.now()),
		map[string]any{
			"source_id": Product,
			"device_id": deviceID,
		},
	)
	if err != nil {
		return nil, fmt.Errorf("fetch autoclaw user profile: %w", err)
	}
	if env.Code == nil || *env.Code != CodeOK || len(env.Data) == 0 {
		code := 0
		if env.Code != nil {
			code = *env.Code
		}
		return nil, &APIError{
			Status:    status,
			Code:      code,
			Message:   env.message(),
			SignedOut: code == CodeSignedOut || status == http.StatusUnauthorized || status == http.StatusForbidden,
			Banned:    code == CodeBanned,
		}
	}
	var d struct {
		UserID    string `json:"user_id"`
		UserName  string `json:"user_name"`
		UserPhone string `json:"user_phone"`
	}
	if err := json.Unmarshal(env.Data, &d); err != nil {
		return nil, fmt.Errorf("decode autoclaw user profile: %w", err)
	}
	p := &UserProfile{
		UserID: strings.TrimSpace(d.UserID),
		Name:   strings.TrimSpace(d.UserName),
		Phone:  strings.TrimSpace(d.UserPhone),
	}
	if p.UserID == "" && p.Name == "" && p.Phone == "" {
		return nil, nil
	}
	return p, nil
}

// ProbeToken verifies that a pasted access token is accepted by AutoClaw CN.
// Upstream returns HTTP 200 + code 410000 for invalid tokens, so HTTP status
// alone is never sufficient.
func (c *Client) ProbeToken(ctx context.Context, accessToken string) error {
	token := BareToken(accessToken)
	if token == "" {
		return errors.New("access token 不能为空")
	}
	hosts := []struct {
		url     string
		headers http.Header
	}{
		{ManagedHost + WalletsV2Path, IdentityHeaders(token, c.now())},
		{CNHost + WalletsV2Path, BizHeaders(token, c.now())},
	}
	var lastErr error
	refused := 0
	for _, h := range hosts {
		status, env, err := c.callEnvelope(ctx, http.MethodGet, h.url, h.headers, nil)
		if err != nil {
			var apiErr *APIError
			if errors.As(err, &apiErr) && (apiErr.Status == http.StatusUnauthorized || apiErr.Status == http.StatusForbidden) {
				refused++
				lastErr = apiErr
				continue
			}
			lastErr = err
			continue
		}
		if env.Code != nil && *env.Code == CodeOK {
			return nil
		}
		if env.Code != nil && *env.Code == CodeBanned {
			return &APIError{Status: status, Code: CodeBanned, Message: env.message(), Banned: true}
		}
		if env.Code != nil && *env.Code == CodeSignedOut {
			refused++
			lastErr = &APIError{Status: status, Code: CodeSignedOut, Message: env.message(), SignedOut: true}
			continue
		}
		lastErr = &APIError{Status: status, Code: derefInt(env.Code), Message: env.message()}
	}
	if refused == len(hosts) {
		return ErrSignedOut
	}
	if lastErr != nil {
		return lastErr
	}
	return errors.New("autoclaw token verification failed")
}

// RefreshToken rotates an AutoClaw CN refresh token (one-time use!).
// On code 400002 it falls back to /userapi/v1/agent-refresh.
func (c *Client) RefreshToken(ctx context.Context, refreshToken, deviceID string) (TokenBundle, error) {
	rt := BareToken(refreshToken)
	if rt == "" {
		return TokenBundle{}, errors.New("缺少 refresh_token，无法刷新")
	}
	if strings.TrimSpace(deviceID) == "" {
		deviceID = JWTStringClaim(rt, "device_id")
	}
	body := map[string]any{
		"source_id":     Product,
		"device_id":     deviceID,
		"refresh_token": rt,
	}
	status, env, err := c.callEnvelope(ctx, http.MethodPost, CNHost+"/userapi/v1/refresh", BizHeaders("", c.now()), body)
	if err != nil {
		return TokenBundle{}, fmt.Errorf("refresh autoclaw token: %w", err)
	}
	if env.Code != nil && *env.Code == CodeRefreshFallback {
		status, env, err = c.callEnvelope(ctx, http.MethodPost, CNHost+"/userapi/v1/agent-refresh", BizHeaders("", c.now()), body)
		if err != nil {
			return TokenBundle{}, fmt.Errorf("agent-refresh autoclaw token: %w", err)
		}
	}
	code := derefInt(env.Code)
	if env.Code == nil || code != CodeOK || len(env.Data) == 0 {
		msg := env.message()
		if code == CodeBanned || isBannedText(msg) {
			return TokenBundle{}, &APIError{Status: status, Code: code, Message: msg, Banned: true}
		}
		dead := status == http.StatusUnauthorized || status == http.StatusForbidden ||
			code == CodeSignedOut || isExpiredRefreshMessage(msg)
		return TokenBundle{}, &APIError{
			Status:    status,
			Code:      code,
			Message:   msg,
			SignedOut: dead,
		}
	}
	return c.parseTokenPayload(env.Data, rt)
}

func derefInt(p *int) int {
	if p == nil {
		return 0
	}
	return *p
}

func isExpiredRefreshMessage(msg string) bool {
	low := strings.ToLower(msg)
	return strings.Contains(low, "invalid_grant") ||
		strings.Contains(low, "invalid grant") ||
		strings.Contains(low, "revoked") ||
		strings.Contains(low, "expired") ||
		strings.Contains(msg, "登录已失效") ||
		strings.Contains(msg, "token 失效")
}
