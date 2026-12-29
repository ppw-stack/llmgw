// Package loomy implements the iFlytek Loomy desktop client protocol used by
// the built-in loomy upstream: SMS login (HMAC-SHA1 signed account domain),
// dual-wallet points query, website daily check-in, and chat request/response
// adaptation.
package loomy

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/md5"
	"crypto/rand"
	"crypto/sha1"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/pw/llmgw/internal/netproxy"
)

// Default upstream service origins matching Loomy 2.0.2 desktop release.
const (
	DefaultAccountBaseURL = "https://account.xfinfr.com"
	DefaultGatewayBaseURL = "https://loomyad.xunfei.cn"
	DefaultWebBaseURL     = "https://loomy.xunfei.cn"

	// Client identity headers mirrored from Loomy 2.0.2 desktop.
	ClientVersion = "2.0.2"
	ClientHeader  = "loomy-desktop/" + ClientVersion
	KernelHeader  = "pi/1.4.0"

	// Account-domain client constants used in HMAC-SHA1 request signing.
	// These are public client identifiers extracted from the desktop app.
	defaultAccessKeyID     = "2thryby66wxi53sk"
	defaultAccessKeySecret = "zsak6eadrbawz683wf5r3m2snrwj868r"
	defaultAppID           = "GM3LOOMY"

	// Business status codes returned by Loomy's account and model gateways.
	CodeOK = "000000"

	// SessionTTL is the lifetime requested at SMS sign-in (14 days).
	SessionTTL = 14 * 24 * time.Hour

	// DefaultTimeout bounds individual control-plane HTTP requests.
	DefaultTimeout = 20 * time.Second

	// maxResponseBytes caps control-plane response reads.
	maxResponseBytes = 1 << 20
)

// IsAuthCode reports whether a Loomy business code indicates a lapsed or
// invalid session.
func IsAuthCode(code string) bool {
	c := strings.TrimSpace(code)
	return c == "020002" || c == "100002"
}

// ErrSessionExpired is returned when Loomy explicitly reports business code
// 020002 or 100002.
var ErrSessionExpired = errors.New("loomy session expired")

// APIError represents an upstream non-2xx or non-OK business refusal.
type APIError struct {
	Status  int
	Code    string
	Message string
	// AuthExpired is true only when Loomy explicitly returned auth code
	// 020002 or 100002. Bare HTTP 401/403 from a proxy or firewall keep this
	// false so healthy sessions are not marked dead.
	AuthExpired bool
}

func (e *APIError) Error() string {
	if e.Code != "" {
		if e.Message != "" {
			return fmt.Sprintf("loomy api error (http=%d code=%s): %s", e.Status, e.Code, e.Message)
		}
		return fmt.Sprintf("loomy api error (http=%d code=%s)", e.Status, e.Code)
	}
	if e.Message != "" {
		return fmt.Sprintf("loomy api error (http=%d): %s", e.Status, e.Message)
	}
	return fmt.Sprintf("loomy api error (http=%d)", e.Status)
}

func (e *APIError) Unwrap() error {
	if e.AuthExpired {
		return ErrSessionExpired
	}
	return nil
}

// Client talks to the three Loomy planes (account, gateway, website).
type Client struct {
	HTTP       *http.Client
	ResolveURL func(string) string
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
	return &http.Client{
		Timeout:   DefaultTimeout,
		Transport: netproxy.NewTransport(),
	}
}

func (c *Client) resolve(raw string) string {
	if c != nil && c.ResolveURL != nil {
		return c.ResolveURL(raw)
	}
	return raw
}

func escapeSegment(seg string) string {
	var b strings.Builder
	escaped := url.PathEscape(seg)
	for i := 0; i < len(escaped); i++ {
		ch := escaped[i]
		switch ch {
		case '!', '\'', '(', ')', '*':
			fmt.Fprintf(&b, "%%%02X", ch)
		default:
			b.WriteByte(ch)
		}
	}
	return b.String()
}

func escapedPath(rawPath string) string {
	clean := rawPath
	if !strings.HasPrefix(clean, "/") {
		clean = "/" + clean
	}
	if len(clean) > 1 && strings.HasSuffix(clean, "/") {
		clean = clean[:len(clean)-1]
	}
	parts := strings.Split(clean, "/")
	for i, part := range parts {
		parts[i] = escapeSegment(part)
	}
	return strings.Join(parts, "/")
}

func contentMD5(body []byte) string {
	if len(body) == 0 {
		return ""
	}
	sum := md5.Sum(body)
	return base64.StdEncoding.EncodeToString(sum[:])
}

// RandomUUID generates a lowercase RFC 4122 v4 UUID string.
func RandomUUID() string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		// Fallback should never happen with crypto/rand.
		return fmt.Sprintf("00000000-0000-4000-8000-%012x", time.Now().UnixNano()&0xffffffffffff)
	}
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	return fmt.Sprintf("%08x-%04x-%04x-%04x-%012x",
		b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}

func randomMD5Hex() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	sum := md5.Sum(b[:])
	return hex.EncodeToString(sum[:])
}

// accessKeySecret returns the account-domain HMAC-SHA1 signing key. The
// built-in default is the public client identifier embedded in the Loomy 2.0.2
// desktop app; the LOOMY_ACCESS_KEY_SECRET environment variable overrides it
// for deployments that rotate the client key.
func accessKeySecret() string {
	if v := strings.TrimSpace(os.Getenv("LOOMY_ACCESS_KEY_SECRET")); v != "" {
		return v
	}
	return defaultAccessKeySecret
}

// SignHeaders produces the 9-part HMAC-SHA1 signature headers required by the
// Loomy account domain (account.xfinfr.com).
func SignHeaders(method, path string, body []byte, now time.Time) http.Header {
	md5Val := contentMD5(body)
	date := now.UTC().Format(http.TimeFormat)
	nonce := RandomUUID()
	stringToSign := strings.Join([]string{
		strings.ToUpper(method),
		escapedPath(path),
		"",
		md5Val,
		"application/json",
		date,
		nonce,
		"",
		"",
	}, "\n")
	mac := hmac.New(sha1.New, []byte(accessKeySecret()))
	_, _ = mac.Write([]byte(stringToSign))
	sig := base64.StdEncoding.EncodeToString(mac.Sum(nil))

	h := make(http.Header)
	h.Set("Authorization", "account "+defaultAccessKeyID+":"+sig)
	h.Set("Date", date)
	h.Set("Nonce", nonce)
	h.Set("Content-Type", "application/json")
	if md5Val != "" {
		h.Set("Content-MD5", md5Val)
	}
	return h
}

func makeAccountBase() map[string]string {
	return map[string]string{
		"appid":   defaultAppID,
		"modelid": "Web",
		"version": "1.0.0",
		"devid":   "web",
		"ua":      "Loomy|Desktop|Electron|macOS",
		"traceid": randomMD5Hex(),
	}
}

func (c *Client) signedPost(ctx context.Context, path string, param map[string]any, out any) error {
	envelope := map[string]any{
		"base":  makeAccountBase(),
		"param": param,
	}
	body, err := json.Marshal(envelope)
	if err != nil {
		return fmt.Errorf("marshal loomy account request: %w", err)
	}
	endpoint := c.resolve(DefaultAccountBaseURL + path)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return fmt.Errorf("build loomy account request: %w", err)
	}
	for k, vals := range SignHeaders(http.MethodPost, path, body, time.Now()) {
		for _, v := range vals {
			req.Header.Add(k, v)
		}
	}
	resp, err := c.httpClient().Do(req)
	if err != nil {
		return fmt.Errorf("loomy account request %s: %w", path, err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes))
	if err != nil {
		return fmt.Errorf("read loomy account response %s: %w", path, err)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		code, msg := extractCodeMessage(raw)
		return &APIError{
			Status:      resp.StatusCode,
			Code:        code,
			Message:     fallbackExcerpt(msg, raw),
			AuthExpired: IsAuthCode(code),
		}
	}
	if err := json.Unmarshal(raw, out); err != nil {
		return fmt.Errorf("decode loomy account response %s: %w", path, err)
	}
	return nil
}

func (c *Client) tokenRequest(ctx context.Context, method, path, session string, body any) ([]byte, error) {
	if strings.TrimSpace(session) == "" {
		return nil, &APIError{Status: http.StatusUnauthorized, Code: "100002", Message: "missing loomy session", AuthExpired: true}
	}
	var reader io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			return nil, fmt.Errorf("marshal loomy request: %w", err)
		}
		reader = bytes.NewReader(raw)
	}
	endpoint := c.resolve(DefaultGatewayBaseURL + path)
	req, err := http.NewRequestWithContext(ctx, method, endpoint, reader)
	if err != nil {
		return nil, fmt.Errorf("build loomy request: %w", err)
	}
	req.Header.Set("token", session)
	req.Header.Set("Authorization", "Bearer "+session)
	req.Header.Set("Accept", "application/json")
	req.Header.Set("X-Loomy-Client", ClientHeader)
	if body != nil {
		req.Header.Set("Content-Type", "application/json;charset=utf-8")
	}

	resp, err := c.httpClient().Do(req)
	if err != nil {
		return nil, fmt.Errorf("loomy request %s: %w", path, err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes))
	if err != nil {
		return nil, fmt.Errorf("read loomy response %s: %w", path, err)
	}
	code, msg := extractCodeMessage(raw)
	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
		if IsAuthCode(code) {
			return nil, &APIError{
				Status:      resp.StatusCode,
				Code:        code,
				Message:     msg,
				AuthExpired: true,
			}
		}
		return nil, &APIError{
			Status:      resp.StatusCode,
			Code:        code,
			Message:     fmt.Sprintf("gateway returned HTTP %d (not auth code 100002; likely proxy/network block): %s", resp.StatusCode, fallbackExcerpt(msg, raw)),
			AuthExpired: false,
		}
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, &APIError{
			Status:  resp.StatusCode,
			Code:    code,
			Message: fallbackExcerpt(msg, raw),
		}
	}
	return raw, nil
}

func extractCodeMessage(raw []byte) (code, msg string) {
	var payload map[string]any
	if err := json.Unmarshal(raw, &payload); err != nil {
		return "", ""
	}
	if v, ok := payload["code"]; ok && v != nil {
		code = strings.TrimSpace(fmt.Sprint(v))
	}
	for _, key := range []string{"desc", "message", "msg"} {
		if v, ok := payload[key]; ok && v != nil {
			s := strings.TrimSpace(fmt.Sprint(v))
			if s != "" {
				msg = s
				break
			}
		}
	}
	return code, msg
}

func fallbackExcerpt(msg string, raw []byte) string {
	if msg != "" {
		return msg
	}
	s := strings.Join(strings.Fields(string(raw)), " ")
	if len(s) > 200 {
		s = s[:200] + "…"
	}
	return s
}

// StoredAuth is one account persisted inside an instance's encrypted
// loomy_auth_enc JSON payload.
type StoredAuth struct {
	UID                string          `json:"uid"`
	PhoneMask          string          `json:"phone_mask"`
	Session            string          `json:"session"`
	SignedInAt         time.Time       `json:"signed_in_at"`
	ExpiresAt          time.Time       `json:"expires_at,omitempty"`
	DeviceID           string          `json:"device_id,omitempty"`
	WebSession         string          `json:"web_session,omitempty"`
	ProxyURL           string          `json:"proxy_url,omitempty"`
	SessionDead        bool            `json:"session_dead,omitempty"`
	DeadReason         string          `json:"dead_reason,omitempty"`
	Points             *PointsSnapshot `json:"points,omitempty"`
	LastCheckinDate    string          `json:"last_checkin_date,omitempty"`
	LastCheckinOutcome string          `json:"last_checkin_outcome,omitempty"`
	LastCheckinMessage string          `json:"last_checkin_message,omitempty"`
}

// EncodeStoredAccounts serializes the account pool slice for encrypted storage.
func EncodeStoredAccounts(accounts []StoredAuth) (string, error) {
	if accounts == nil {
		accounts = []StoredAuth{}
	}
	raw, err := json.Marshal(accounts)
	if err != nil {
		return "", fmt.Errorf("encode loomy accounts: %w", err)
	}
	return string(raw), nil
}

// DecodeStoredAccounts parses the decrypted loomy_auth_enc payload.
func DecodeStoredAccounts(plain string) ([]StoredAuth, error) {
	trimmed := strings.TrimSpace(plain)
	if trimmed == "" {
		return []StoredAuth{}, nil
	}
	var accounts []StoredAuth
	if err := json.Unmarshal([]byte(trimmed), &accounts); err != nil {
		return nil, fmt.Errorf("decode loomy accounts: %w", err)
	}
	if accounts == nil {
		accounts = []StoredAuth{}
	}
	return accounts, nil
}
