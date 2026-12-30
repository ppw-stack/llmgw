// Package autoclaw implements the AutoClaw (Zhipu OpenClaw) domestic cloud
// client protocol used by the built-in autoclaw-cn upstream: SMS login,
// pasted access token verification, refresh token rotation, dual-version
// wallets and expiring-points queries, daily check-in card claiming, live
// model catalog discovery, and chat request/response adaptation.
package autoclaw

import (
	"bytes"
	"context"
	"crypto/md5"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"runtime"
	"strconv"
	"strings"
	"time"

	"github.com/pw/llmgw/internal/netproxy"
)

// Upstream hosts and paths mirrored from the official AutoClaw CN desktop
// client and @magpie-community/opencode-autoclaw-auth.
const (
	CNHost      = "https://autoglm-api.zhipuai.cn"
	ManagedHost = "https://autoglm-acceleration-api.zhipuai.cn"

	ChatPath         = "/autoclaw-proxy/proxy/autoclaw/chat/completions"
	CatalogPath      = "/autoclaw-proxy/proxy/autoclaw-model-config"
	WalletsV2Path    = "/agent-assetmgr/api/v2/wallets?biz_app_id=autoclaw"
	WalletsV1Path    = "/agent-assetmgr/api/v1/wallet-instances?wallet_type=all&wallet_scope=all"
	ExpiringPath     = "/agent-assetmgr/api/v1/points/expiring-instances"
	CheckinCardPath  = "/asset-operation/api/v1/checkin/card"
	CheckinClaimPath = "/asset-operation/api/v1/checkin/claim"

	AppID   = "100003"
	AppKey  = "38d2391985e2369a5fb8227d8e6cd5e5"
	Product = "autoclaw"

	LegacyChannel       = "AutoClaw4"
	LegacyClientVersion = "1.18.1"

	CNChannel       = "AutoClaw26"
	CNClientVersion = "2.1.0"

	OfficialChannel  = "official"
	CheckinCNVersion = "2.6.0"
	CheckinChrome    = "152.0.7977.130"
	CheckinElectron  = "44.7.0"

	OfficialSystemPrompt = "You are AutoClaw. Answer the user directly and concisely."

	// Business error codes returned by AutoClaw gateways.
	CodeOK                  = 0
	CodeRefreshFallback     = 400002
	CodeSignedOut           = 410000
	CodeBanned              = 410004
	CodeQuotaExhausted      = 810000
	CodeNotEligible         = 650301
	CodeProcessing          = 650302
	CodeIdentityUnavailable = 650303
	CodeAlreadyClaimed      = 650304

	// DefaultTimeout bounds individual control-plane HTTP requests.
	DefaultTimeout = 20 * time.Second
	// ExpirySkew subtracts a safety buffer from JWT exp so tokens rotate before
	// they actually lapse.
	ExpirySkew = 10 * time.Minute
	// FallbackExpiresIn is used when a token response omits expires_in and the
	// access token has no readable JWT exp claim.
	FallbackExpiresIn = 5 * time.Hour

	// maxResponseBytes caps control-plane response reads.
	maxResponseBytes = 1 << 20
	// MaxRefusalBytes caps chat error body inspection.
	MaxRefusalBytes = 64 * 1024
)

// ChinaLocation is Asia/Shanghai (UTC+8, no DST).
var ChinaLocation = time.FixedZone("CST", 8*3600)

// ErrSignedOut is returned when AutoClaw explicitly rejects the session with
// code 410000 or an auth HTTP failure on a home host.
var ErrSignedOut = errors.New("autoclaw session expired")

// ErrBanned is returned when AutoClaw rejects an account as banned (410004).
var ErrBanned = errors.New("autoclaw account is banned")

// APIError represents an upstream AutoClaw API refusal.
type APIError struct {
	Status    int
	Code      int
	Message   string
	SignedOut bool
	Banned    bool
}

func (e *APIError) Error() string {
	if e.Code != 0 {
		if e.Message != "" {
			return fmt.Sprintf("autoclaw api error (http=%d code=%d): %s", e.Status, e.Code, e.Message)
		}
		return fmt.Sprintf("autoclaw api error (http=%d code=%d)", e.Status, e.Code)
	}
	if e.Message != "" {
		return fmt.Sprintf("autoclaw api error (http=%d): %s", e.Status, e.Message)
	}
	return fmt.Sprintf("autoclaw api error (http=%d)", e.Status)
}

func (e *APIError) Unwrap() error {
	if e.Banned {
		return ErrBanned
	}
	if e.SignedOut {
		return ErrSignedOut
	}
	return nil
}

// Client talks to the AutoClaw CN control plane and managed gateway.
type Client struct {
	HTTP       *http.Client
	ResolveURL func(string) string
	Now        func() time.Time
}

// NewClient returns a Client using the gateway's per-request proxy transport.
func NewClient() *Client {
	return &Client{
		HTTP: &http.Client{
			Timeout:   DefaultTimeout,
			Transport: netproxy.NewTransport(),
		},
	}
}

func (c *Client) httpClient() *http.Client {
	if c != nil && c.HTTP != nil {
		return c.HTTP
	}
	return http.DefaultClient
}

func (c *Client) now() time.Time {
	if c != nil && c.Now != nil {
		return c.Now()
	}
	return time.Now()
}

func (c *Client) resolve(rawURL string) string {
	if c != nil && c.ResolveURL != nil {
		return c.ResolveURL(rawURL)
	}
	return rawURL
}

// BusinessDate returns the Asia/Shanghai calendar date in YYYY-MM-DD format.
func BusinessDate(now time.Time) string {
	return now.In(ChinaLocation).Format("2006-01-02")
}

// BareToken trims whitespace and strips any leading "Bearer " prefix.
func BareToken(raw string) string {
	s := strings.TrimSpace(raw)
	for {
		lower := strings.ToLower(s)
		if strings.HasPrefix(lower, "bearer ") {
			s = strings.TrimSpace(s[len("bearer "):])
			continue
		}
		break
	}
	if strings.EqualFold(s, "bearer") {
		return ""
	}
	return s
}

func md5Hex(input string) string {
	sum := md5.Sum([]byte(input))
	return hex.EncodeToString(sum[:])
}

func randomHex(n int) string {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		return strings.Repeat("0", n*2)
	}
	return hex.EncodeToString(b)
}

// NewDeviceID returns a 64-character hex device identifier matching the
// official AutoClaw client format.
func NewDeviceID() string {
	return randomHex(32)
}

// RandomUUID returns a random UUID v4 string.
func RandomUUID() string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "00000000-0000-4000-8000-000000000000"
	}
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}

func platformTm() string {
	switch runtime.GOOS {
	case "darwin":
		return "mac"
	case "windows":
		return "win"
	default:
		return runtime.GOOS
	}
}

func legacyUserAgent() string {
	return fmt.Sprintf("AutoClaw/%s (%s-%s)", LegacyClientVersion, platformTm(), runtime.GOARCH)
}

func cnUserAgent() string {
	return fmt.Sprintf("AutoClaw/%s (%s-%s)", CNClientVersion, platformTm(), runtime.GOARCH)
}

func zworkUserAgent(version string) string {
	var osPart string
	switch runtime.GOOS {
	case "darwin":
		osPart = "Macintosh; Intel Mac OS X 10_15_7"
	case "windows":
		osPart = "Windows NT 10.0; Win64; x64"
	default:
		osPart = "X11; Linux x86_64"
	}
	return fmt.Sprintf("Mozilla/5.0 (%s) AppleWebKit/537.36 (KHTML, like Gecko) zwork/%s Chrome/%s Electron/%s Safari/537.36",
		osPart, version, CheckinChrome, CheckinElectron)
}

func signHeaders(h http.Header, now time.Time) {
	ts := strconv.FormatInt(now.Unix(), 10)
	h.Set("X-Auth-Appid", AppID)
	h.Set("X-Auth-TimeStamp", ts)
	h.Set("X-Auth-Sign", md5Hex(AppID+"&"+ts+"&"+AppKey))
}

// BizHeaders returns the legacy signed business headers expected by AutoClaw
// login, refresh, profile, and fallback wallet endpoints.
func BizHeaders(accessToken string, now time.Time) http.Header {
	h := make(http.Header)
	h.Set("Content-Type", "application/json")
	h.Set("Accept", "*/*")
	h.Set("User-Agent", legacyUserAgent())
	h.Set("X-Version", LegacyClientVersion)
	h.Set("X-Tm", platformTm())
	h.Set("X-Product", Product)
	signHeaders(h, now)
	h.Set("X-Trace-Id", randomHex(16))
	h.Set("X-Lang", "zh-CN")
	h.Set("X-Channel", LegacyChannel)
	h.Set("Origin", "http://localhost:18432")
	h.Set("Referer", "http://localhost:18432/")
	if t := BareToken(accessToken); t != "" {
		h.Set("Authorization", "Bearer "+t)
	}
	return h
}

// IdentityHeaders returns the AutoClaw 2.6.0 identity gateway headers used for
// wallets v2, expiring points, and the daily check-in card endpoints.
func IdentityHeaders(accessToken string, now time.Time) http.Header {
	h := make(http.Header)
	h.Set("Accept", "application/json")
	h.Set("User-Agent", zworkUserAgent(CheckinCNVersion))
	h.Set("X-Version", CheckinCNVersion)
	h.Set("X-Tm", platformTm())
	h.Set("X-Product", Product)
	signHeaders(h, now)
	h.Set("X-Lang", "zh-CN")
	h.Set("X-Channel", OfficialChannel)
	h.Set("X-Request-ID", RandomUUID())
	h.Set("x-trace-id", RandomUUID())
	if t := BareToken(accessToken); t != "" {
		h.Set("Authorization", "Bearer "+t)
	}
	return h
}

// CatalogHeaders returns the headers used to fetch /autoclaw-model-config from
// the CN managed gateway.
func CatalogHeaders(accessToken string, now time.Time) http.Header {
	h := BizHeaders(accessToken, now)
	h.Del("Content-Type")
	h.Del("Origin")
	h.Del("Referer")
	h.Set("Accept", "*/*")
	h.Set("X-Version", CNClientVersion)
	h.Set("X-Channel", CNChannel)
	h.Set("X-Lang", "zh-CN")
	h.Set("User-Agent", cnUserAgent())
	return h
}

// ManagedChatHeaders returns the headers required by the CN managed chat
// gateway (/autoclaw-proxy/proxy/autoclaw/chat/completions).
func ManagedChatHeaders(accessToken, model string, now time.Time) http.Header {
	rid := randomHex(16)
	h := BizHeaders("", now)
	h.Set("Accept", "application/json")
	h.Set("User-Agent", cnUserAgent())
	h.Set("X-Channel", CNChannel)
	h.Set("X-Version", CNClientVersion)
	h.Set("X-Trace-Id", rid)
	h.Set("X-Request-Id", rid)
	if strings.TrimSpace(model) != "" {
		h.Set("X-Request-Model", strings.TrimSpace(model))
	}
	h.Set("X-Client-Type", "pc")
	h.Set("x_trace_id", "autoclaw-desktop")
	h.Set("X-Agent-Id", "main")
	if t := BareToken(accessToken); t != "" {
		h.Set("X-Authorization", "Bearer "+t)
	}
	h.Del("Authorization")
	return h
}

// JWTClaims decodes the JSON payload of a JWT without verifying its signature.
func JWTClaims(token string) map[string]any {
	tok := BareToken(token)
	parts := strings.Split(tok, ".")
	if len(parts) < 2 {
		return nil
	}
	seg := parts[1]
	raw, err := base64.RawURLEncoding.DecodeString(seg)
	if err != nil {
		raw, err = base64.URLEncoding.DecodeString(seg)
		if err != nil {
			return nil
		}
	}
	var claims map[string]any
	if err := json.Unmarshal(raw, &claims); err != nil {
		return nil
	}
	return claims
}

// JWTStringClaim returns a string claim from a JWT payload.
func JWTStringClaim(token, key string) string {
	claims := JWTClaims(token)
	if claims == nil {
		return ""
	}
	if s, ok := claims[key].(string); ok {
		return strings.TrimSpace(s)
	}
	return ""
}

// JWTExpiresAt returns the exp claim timestamp from a JWT, if present.
func JWTExpiresAt(token string) (time.Time, bool) {
	claims := JWTClaims(token)
	if claims == nil {
		return time.Time{}, false
	}
	switch v := claims["exp"].(type) {
	case float64:
		if v > 0 {
			return time.Unix(int64(v), 0), true
		}
	case json.Number:
		if n, err := v.Int64(); err == nil && n > 0 {
			return time.Unix(n, 0), true
		}
	}
	return time.Time{}, false
}

type envelopeResponse struct {
	Code    *int            `json:"code"`
	Msg     string          `json:"msg"`
	Message string          `json:"message"`
	Data    json.RawMessage `json:"data"`
}

func (e envelopeResponse) message() string {
	if s := strings.TrimSpace(e.Msg); s != "" {
		return s
	}
	return strings.TrimSpace(e.Message)
}

func (c *Client) callEnvelope(ctx context.Context, method, fullURL string, headers http.Header, body any) (int, envelopeResponse, error) {
	var bodyReader io.Reader
	if body != nil {
		encoded, err := json.Marshal(body)
		if err != nil {
			return 0, envelopeResponse{}, fmt.Errorf("marshal autoclaw request: %w", err)
		}
		bodyReader = bytes.NewReader(encoded)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.resolve(fullURL), bodyReader)
	if err != nil {
		return 0, envelopeResponse{}, fmt.Errorf("build autoclaw request: %w", err)
	}
	for k, vals := range headers {
		for _, v := range vals {
			req.Header.Add(k, v)
		}
	}
	resp, err := c.httpClient().Do(req)
	if err != nil {
		return 0, envelopeResponse{}, fmt.Errorf("autoclaw request %s failed: %w", method, err)
	}
	defer resp.Body.Close()

	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes))
	if err != nil {
		return resp.StatusCode, envelopeResponse{}, fmt.Errorf("read autoclaw response: %w", err)
	}
	var env envelopeResponse
	if len(bytes.TrimSpace(raw)) > 0 {
		if err := json.Unmarshal(raw, &env); err != nil {
			if resp.StatusCode >= 400 {
				return resp.StatusCode, envelopeResponse{}, &APIError{
					Status:    resp.StatusCode,
					Message:   truncateText(string(raw), 200),
					SignedOut: resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden,
				}
			}
			return resp.StatusCode, envelopeResponse{}, fmt.Errorf("decode autoclaw response (http=%d): %w", resp.StatusCode, err)
		}
	}
	if env.Code == nil && resp.StatusCode >= 400 {
		return resp.StatusCode, env, &APIError{
			Status:    resp.StatusCode,
			Message:   truncateText(string(raw), 200),
			SignedOut: resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden,
		}
	}
	return resp.StatusCode, env, nil
}

func truncateText(s string, max int) string {
	s = strings.TrimSpace(s)
	if len(s) <= max {
		return s
	}
	return s[:max] + "…"
}
