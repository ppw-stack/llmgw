package trae

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"
)

// AuthState is the persisted login session for a Trae CN personal account.
// It is stored encrypted in the database; tokens and keys must never be logged
// or returned to API clients.
type AuthState struct {
	AccessToken      string `json:"access_token"`
	RefreshToken     string `json:"refresh_token"`
	ExpiresAt        int64  `json:"expires_at"`
	RefreshExpiresAt int64  `json:"refresh_expires_at,omitempty"`
	RefreshSettled   bool   `json:"refresh_end_settled,omitempty"`

	DeviceID         string `json:"device_id"`
	MachineID        string `json:"machine_id"`
	DevicePublicKey  string `json:"device_public_key,omitempty"`
	DevicePrivateKey string `json:"device_private_key,omitempty"`

	UID                string `json:"uid,omitempty"`
	Name               string `json:"name,omitempty"`
	Email              string `json:"email,omitempty"`
	Status             string `json:"status,omitempty"`
	LastErr            string `json:"last_error,omitempty"`
	AuthTime           int64  `json:"auth_time,omitempty"`
	LastCheckinDate    string `json:"last_checkin_date,omitempty"`
	LastCheckinOutcome string `json:"last_checkin_outcome,omitempty"`
	LastCheckinCredit  int    `json:"last_checkin_credit,omitempty"`
}

// PublicView returns a redacted summary safe to expose through admin APIs.
func (a AuthState) PublicView() AuthView {
	return AuthView{
		Status:             a.Status,
		UID:                a.UID,
		Name:               a.Name,
		Email:              a.Email,
		DeviceID:           a.DeviceID,
		ExpiresAt:          a.ExpiresAt,
		RefreshExpiresAt:   a.RefreshExpiresAt,
		HasToken:           a.AccessToken != "",
		LastError:          a.LastErr,
		AuthTime:           a.AuthTime,
		LastCheckinDate:    a.LastCheckinDate,
		LastCheckinOutcome: a.LastCheckinOutcome,
		LastCheckinCredit:  a.LastCheckinCredit,
	}
}

// AuthView is the secret-free view of a Trae CN login session.
type AuthView struct {
	Status             string `json:"status"`
	UID                string `json:"uid,omitempty"`
	Name               string `json:"name,omitempty"`
	Email              string `json:"email,omitempty"`
	DeviceID           string `json:"device_id,omitempty"`
	ExpiresAt          int64  `json:"expires_at,omitempty"`
	RefreshExpiresAt   int64  `json:"refresh_expires_at,omitempty"`
	HasToken           bool   `json:"has_token"`
	LastError          string `json:"last_error,omitempty"`
	AuthTime           int64  `json:"auth_time,omitempty"`
	LastCheckinDate    string `json:"last_checkin_date,omitempty"`
	LastCheckinOutcome string `json:"last_checkin_outcome,omitempty"`
	LastCheckinCredit  int    `json:"last_checkin_credit,omitempty"`
}

// Device holds a generated Trae CN device identity and ECDSA P-256 keypair.
type Device struct {
	DeviceID   string
	MachineID  string
	PublicKey  string
	PrivateKey string
}

// GenerateDevice creates a 15-digit device_id, 64-hex machine_id, and an
// ECDSA P-256 keypair in PEM form matching Trae CN's official client shape.
func GenerateDevice() (Device, error) {
	devID, err := randomDigits(15)
	if err != nil {
		return Device{}, fmt.Errorf("generate device id: %w", err)
	}
	machBytes := make([]byte, 32)
	if _, err := rand.Read(machBytes); err != nil {
		return Device{}, fmt.Errorf("generate machine id: %w", err)
	}
	priv, pub, err := generateP256PEM()
	if err != nil {
		return Device{}, fmt.Errorf("generate device key: %w", err)
	}
	return Device{
		DeviceID:   devID,
		MachineID:  hex.EncodeToString(machBytes),
		PublicKey:  pub,
		PrivateKey: priv,
	}, nil
}

// EnsureDeviceKey guarantees a has a valid P-256 keypair and device ids.
func (a *AuthState) EnsureDeviceKey() error {
	if a.DeviceID == "" {
		devID, err := randomDigits(15)
		if err != nil {
			return fmt.Errorf("generate device id: %w", err)
		}
		a.DeviceID = devID
	}
	if a.MachineID == "" {
		b := make([]byte, 32)
		if _, err := rand.Read(b); err != nil {
			return fmt.Errorf("generate machine id: %w", err)
		}
		a.MachineID = hex.EncodeToString(b)
	}
	if a.DevicePrivateKey == "" || a.DevicePublicKey == "" {
		priv, pub, err := generateP256PEM()
		if err != nil {
			return fmt.Errorf("generate device keypair: %w", err)
		}
		a.DevicePrivateKey = priv
		a.DevicePublicKey = pub
	}
	return nil
}

func randomDigits(n int) (string, error) {
	out := make([]byte, n)
	for i := range out {
		limit := int64(10)
		offset := int64(0)
		if i == 0 {
			limit = 9
			offset = 1
		}
		v, err := rand.Int(rand.Reader, big.NewInt(limit))
		if err != nil {
			return "", fmt.Errorf("generate random digit: %w", err)
		}
		out[i] = byte('0' + offset + v.Int64())
	}
	return string(out), nil
}

func generateP256PEM() (privPEM, pubPEM string, err error) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return "", "", fmt.Errorf("ecdsa generate key: %w", err)
	}
	privDER, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		return "", "", fmt.Errorf("marshal private key: %w", err)
	}
	pubDER, err := x509.MarshalPKIXPublicKey(&key.PublicKey)
	if err != nil {
		return "", "", fmt.Errorf("marshal public key: %w", err)
	}
	privPEM = string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: privDER}))
	pubPEM = string(pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: pubDER}))
	return privPEM, pubPEM, nil
}

// DeviceProof is the ECDSA-SHA256 signature proving possession of the device key.
type DeviceProof struct {
	Signature string `json:"Signature"`
	Timestamp int64  `json:"Timestamp"`
	Nonce     string `json:"Nonce"`
}

// SignDeviceProof signs POST\n<path>\n<clientID>\n<refreshToken>\n<ts>\n<nonce>.
func SignDeviceProof(path, clientID, refreshToken, privPEM string, at int64, nonce string) (DeviceProof, error) {
	block, _ := pem.Decode([]byte(privPEM))
	if block == nil {
		return DeviceProof{}, errors.New("invalid device private key PEM")
	}
	parsed, err := x509.ParsePKCS8PrivateKey(block.Bytes)
	if err != nil {
		return DeviceProof{}, fmt.Errorf("parse device private key: %w", err)
	}
	ecKey, ok := parsed.(*ecdsa.PrivateKey)
	if !ok {
		return DeviceProof{}, errors.New("device private key is not ECDSA")
	}
	if at <= 0 {
		at = time.Now().Unix()
	}
	if nonce == "" {
		b := make([]byte, 16)
		if _, err := rand.Read(b); err != nil {
			return DeviceProof{}, fmt.Errorf("generate nonce: %w", err)
		}
		nonce = hex.EncodeToString(b)
	}
	msg := strings.Join([]string{"POST", path, clientID, refreshToken, strconv.FormatInt(at, 10), nonce}, "\n")
	sum := sha256.Sum256([]byte(msg))
	sig, err := ecdsa.SignASN1(rand.Reader, ecKey, sum[:])
	if err != nil {
		return DeviceProof{}, fmt.Errorf("sign device proof: %w", err)
	}
	return DeviceProof{
		Signature: base64.StdEncoding.EncodeToString(sig),
		Timestamp: at,
		Nonce:     nonce,
	}, nil
}

// BuildAuthorizeURL returns the Trae CN browser authorization URL that redirects
// back to callbackURL (which must be http://127.0.0.1:<port>/authorize).
func BuildAuthorizeURL(site Site, device Device, callbackURL, traceID string) string {
	web := strings.TrimRight(site.WebHost, "/")
	if web == "" {
		web = DefaultWebHost
	}
	q := url.Values{}
	q.Set("auth_from", "solo")
	q.Set("login_channel", "native_ide")
	q.Set("plugin_version", PluginVersion)
	q.Set("auth_type", "local")
	q.Set("client_id", IDEClientID)
	q.Set("redirect", "0")
	q.Set("login_trace_id", traceID)
	q.Set("auth_callback_url", callbackURL)
	q.Set("machine_id", device.MachineID)
	q.Set("device_id", device.DeviceID)
	q.Set("x_device_id", device.DeviceID)
	q.Set("x_machine_id", device.MachineID)
	q.Set("x_device_brand", DeviceBrand)
	q.Set("x_device_type", "windows")
	q.Set("x_os_version", "Windows 10 Pro")
	q.Set("x_env", "")
	q.Set("x_app_version", AuthIDEVersion)
	q.Set("x_app_type", "stable")
	q.Set("hide_saas_login", "true")
	return web + "/authorization?" + q.Encode()
}

// ParseCallbackQuery extracts OAuth callback query parameters from a pasted
// callback URL (e.g. http://127.0.0.1:43210/authorize?userJwt=...), a leading
// query string (?userJwt=...), or a bare query string.
func ParseCallbackQuery(raw string) (url.Values, error) {
	s := strings.TrimSpace(raw)
	if len(s) >= 2 && ((s[0] == '"' && s[len(s)-1] == '"') || (s[0] == '\'' && s[len(s)-1] == '\'')) {
		s = strings.TrimSpace(s[1 : len(s)-1])
	}
	if s == "" {
		return nil, errors.New("callback URL is empty")
	}
	if strings.HasPrefix(s, "?") {
		q, err := url.ParseQuery(s[1:])
		if err != nil {
			return nil, fmt.Errorf("parse callback query: %w", err)
		}
		return q, nil
	}
	if parsed, err := url.Parse(s); err == nil {
		if parsed.RawQuery != "" {
			return parsed.Query(), nil
		}
		if parsed.Fragment != "" {
			frag := parsed.Fragment
			if idx := strings.IndexByte(frag, '?'); idx >= 0 {
				frag = frag[idx+1:]
			}
			if strings.Contains(frag, "=") {
				if q, qErr := url.ParseQuery(frag); qErr == nil && len(q) > 0 {
					return q, nil
				}
			}
		}
	}
	if strings.Contains(s, "=") && !strings.Contains(s, "://") {
		q, err := url.ParseQuery(s)
		if err != nil {
			return nil, fmt.Errorf("parse callback query: %w", err)
		}
		return q, nil
	}
	return url.Values{}, nil
}

// ParseCallbackURL extracts a Trae CN AuthState from a pasted callback URL or
// query string.
func ParseCallbackURL(raw string, device Device) (AuthState, error) {
	q, err := ParseCallbackQuery(raw)
	if err != nil {
		return AuthState{}, err
	}
	return ParseCallbackParams(q, device)
}

// ParseCallbackParams extracts a Trae CN AuthState from the loopback OAuth
// callback query parameters.
func ParseCallbackParams(q url.Values, device Device) (AuthState, error) {
	if errMsg := strings.TrimSpace(q.Get("error")); errMsg != "" {
		if desc := strings.TrimSpace(q.Get("error_description")); desc != "" {
			errMsg = desc
		}
		return AuthState{}, fmt.Errorf("trae authorization failed: %s", errMsg)
	}
	var parseErr error
	var jwtObj map[string]any
	if raw := strings.TrimSpace(q.Get("userJwt")); raw != "" {
		if err := json.Unmarshal([]byte(raw), &jwtObj); err != nil {
			jwtObj = nil
			parseErr = fmt.Errorf("parse userJwt: %w", err)
		}
	}
	var infoObj map[string]any
	if raw := strings.TrimSpace(q.Get("userInfo")); raw != "" {
		if err := json.Unmarshal([]byte(raw), &infoObj); err != nil {
			infoObj = nil
			if parseErr == nil {
				parseErr = fmt.Errorf("parse userInfo: %w", err)
			}
		}
	}

	token := firstString(jwtObj, "Token", "token")
	refresh := firstString(jwtObj, "RefreshToken", "refreshToken")
	if refresh == "" {
		refresh = strings.TrimSpace(q.Get("refreshToken"))
	}
	if token == "" && refresh == "" {
		if parseErr != nil {
			return AuthState{}, fmt.Errorf("callback contained neither userJwt nor refreshToken: %w", parseErr)
		}
		return AuthState{}, errors.New("callback contained neither userJwt nor refreshToken")
	}

	expires := parseTimeUnix(firstAny(jwtObj, "TokenExpireAt", "tokenExpireAt"))
	if expires == 0 && token != "" {
		expires = parseJWTExp(token)
	}
	refreshExp := parseTimeUnix(firstAny(jwtObj, "RefreshExpireAt", "refreshExpireAt"))
	if refreshExp == 0 {
		refreshExp = parseTimeUnix(strings.TrimSpace(q.Get("refreshExpireAt")))
	}

	uid := firstString(infoObj, "UserID", "userId", "user_id", "uid")
	if uid == "" {
		uid = strings.TrimSpace(q.Get("userId"))
	}
	if uid == "" && token != "" {
		uid = parseJWTUID(token)
	}
	name := firstString(infoObj, "ScreenName", "screenName", "Nickname", "nickname", "Name", "name")
	email := firstString(infoObj, "Email", "email")

	return AuthState{
		AccessToken:      token,
		RefreshToken:     refresh,
		ExpiresAt:        expires,
		RefreshExpiresAt: refreshExp,
		DeviceID:         device.DeviceID,
		MachineID:        device.MachineID,
		DevicePublicKey:  device.PublicKey,
		DevicePrivateKey: device.PrivateKey,
		UID:              uid,
		Name:             name,
		Email:            email,
		Status:           "signed_in",
		AuthTime:         time.Now().Unix(),
	}, nil
}

// NeedsRefresh reports whether a should renew its JWT or refresh token soon.
func (a AuthState) NeedsRefresh(now time.Time) bool {
	if a.AccessToken == "" {
		return a.RefreshToken != ""
	}
	if a.ExpiresAt > 0 && now.Unix() >= a.ExpiresAt-600 {
		return true
	}
	if a.RefreshExpiresAt > 0 && !a.RefreshSettled {
		lead := int64(24 * 3600)
		if rem := a.RefreshExpiresAt - a.AuthTime; rem > 0 && rem/2 < lead {
			lead = rem / 2
		}
		if now.Unix() >= a.RefreshExpiresAt-lead {
			return true
		}
	}
	return false
}

// Client talks to Trae CN's account, quota, check-in, model discovery, and
// inference APIs.
type Client struct {
	HTTP    *http.Client
	Site    Site
	mu      sync.Mutex // serializes non-device-bound refresh token exchanges and fnCache
	fnCache map[string]string
}

// NewClient constructs a Client pointing at the default Trae CN endpoints.
func NewClient() *Client {
	return &Client{
		HTTP: &http.Client{Timeout: 30 * time.Second},
		Site: DefaultSite(),
	}
}

func (c *Client) httpClient() *http.Client {
	if c != nil && c.HTTP != nil {
		return c.HTTP
	}
	return http.DefaultClient
}

func (c *Client) site() Site {
	def := DefaultSite()
	if c == nil {
		return def
	}
	s := c.Site
	if s.WebHost == "" {
		s.WebHost = def.WebHost
	}
	if s.AuthHost == "" {
		s.AuthHost = def.AuthHost
	}
	if s.APIHost == "" {
		s.APIHost = def.APIHost
	}
	if s.BillingHost == "" {
		s.BillingHost = def.BillingHost
	}
	return s
}

// Renew refreshes a's JWT. It first attempts the device-bound exchange
// (/trae/api/v3/oauth/ExchangeToken) which keeps the refresh token intact, and
// falls back to /cloudide/api/v3/trae/oauth/ExchangeToken (serialized with a
// mutex because it rotates the refresh token).
func (c *Client) Renew(ctx context.Context, a AuthState) (AuthState, error) {
	if a.RefreshToken == "" {
		return a, errors.New("trae: no refresh token")
	}
	if err := a.EnsureDeviceKey(); err != nil {
		return a, err
	}
	site := c.site()
	authHost := strings.TrimRight(site.AuthHost, "/")

	// 1. Device-bound exchange (does not spend refresh token).
	var lastErr error
	for _, client := range DeviceExchangeClients {
		proof, err := SignDeviceProof(DeviceExchangePath, client.ClientID, a.RefreshToken, a.DevicePrivateKey, 0, "")
		if err != nil {
			lastErr = err
			continue
		}
		payload := map[string]any{
			"ClientID":     client.ClientID,
			"ClientSecret": "",
			"RefreshToken": a.RefreshToken,
			"DeviceInfo": map[string]string{
				"DeviceID":        a.DeviceID,
				"MachineID":       a.MachineID,
				"PlatformCode":    client.Platform,
				"DeviceType":      "PC",
				"DeviceName":      "",
				"DeviceModel":     "",
				"ClientVersion":   client.Version,
				"DevicePublicKey": a.DevicePublicKey,
				"DeviceBrand":     DeviceBrand,
				"DeviceCPU":       "AMD",
				"OSInfo":          "Windows",
				"OSVersion":       "10.0.22631",
			},
			"DeviceProof": proof,
			"IDEVersion":  client.Version,
		}
		updated, err := c.postExchange(ctx, authHost+DeviceExchangePath, a, payload, true)
		if err == nil {
			return updated, nil
		}
		lastErr = err
	}

	// 2. Fallback: cloudide exchange (rotates refresh token).
	c.mu.Lock()
	defer c.mu.Unlock()
	payload := map[string]any{
		"ClientID":     IDEClientID,
		"ClientSecret": "",
		"RefreshToken": a.RefreshToken,
		"IDEVersion":   AuthIDEVersion,
	}
	updated, err := c.postExchange(ctx, authHost+CloudIDEExchangePath, a, payload, false)
	if err != nil {
		return a, fmt.Errorf("trae token renewal failed (device: %v): %w", lastErr, err)
	}
	return updated, nil
}

func (c *Client) postExchange(ctx context.Context, endpoint string, a AuthState, payload map[string]any, deviceBound bool) (AuthState, error) {
	bodyBytes, err := json.Marshal(payload)
	if err != nil {
		return a, fmt.Errorf("marshal exchange request: %w", err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(bodyBytes))
	if err != nil {
		return a, fmt.Errorf("create exchange request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	if a.AccessToken != "" {
		req.Header.Set("Authorization", "Cloud-IDE-JWT "+a.AccessToken)
	}
	resp, err := c.httpClient().Do(req)
	if err != nil {
		return a, fmt.Errorf("exchange request: %w", err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return a, fmt.Errorf("read exchange response: %w", err)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return a, fmt.Errorf("exchange HTTP %d", resp.StatusCode)
	}
	var env map[string]any
	if err := json.Unmarshal(raw, &env); err != nil {
		return a, fmt.Errorf("decode exchange response: %w", err)
	}
	res := nestedMap(env, "Result", "result")
	if len(res) == 0 {
		res = env
	}
	token := firstString(res, "Token", "token")
	if token == "" {
		msg := firstString(env, "Message", "message")
		if msg == "" {
			msg = "missing token in exchange response"
		}
		return a, errors.New(msg)
	}
	next := a
	next.AccessToken = token
	if r := firstString(res, "RefreshToken", "refreshToken"); r != "" {
		next.RefreshToken = r
	}
	if exp := parseTimeUnix(firstAny(res, "TokenExpireAt", "tokenExpireAt")); exp > 0 {
		next.ExpiresAt = exp
	} else if exp := parseJWTExp(token); exp > 0 {
		next.ExpiresAt = exp
	}
	if rexp := parseTimeUnix(firstAny(res, "RefreshExpireAt", "refreshExpireAt")); rexp > 0 {
		if rexp > next.RefreshExpiresAt {
			next.RefreshSettled = false
		}
		next.RefreshExpiresAt = rexp
	}
	if deviceBound && next.RefreshToken == a.RefreshToken && a.RefreshExpiresAt > 0 && next.RefreshExpiresAt == a.RefreshExpiresAt {
		next.RefreshSettled = true
	}
	if next.UID == "" {
		next.UID = firstString(res, "UserID", "userId", "user_id", "uid")
	}
	if next.UID == "" {
		next.UID = parseJWTUID(token)
	}
	if next.Name == "" {
		next.Name = firstString(res, "ScreenName", "screenName", "Nickname", "nickname", "Name", "name")
	}
	next.Status = "signed_in"
	next.LastErr = ""
	return next, nil
}

func firstString(m map[string]any, keys ...string) string {
	for _, k := range keys {
		if v, ok := m[k]; ok {
			if s, ok := v.(string); ok && strings.TrimSpace(s) != "" {
				return strings.TrimSpace(s)
			}
		}
	}
	return ""
}

func firstAny(m map[string]any, keys ...string) any {
	for _, k := range keys {
		if v, ok := m[k]; ok && v != nil {
			return v
		}
	}
	return nil
}

func nestedMap(m map[string]any, keys ...string) map[string]any {
	for _, k := range keys {
		if v, ok := m[k].(map[string]any); ok {
			return v
		}
	}
	return nil
}

func parseTimeUnix(v any) int64 {
	if v == nil {
		return 0
	}
	switch t := v.(type) {
	case float64:
		n := int64(t)
		if n > 1e12 {
			n /= 1000
		}
		return n
	case int64:
		if t > 1e12 {
			t /= 1000
		}
		return t
	case string:
		s := strings.TrimSpace(t)
		if s == "" {
			return 0
		}
		if n, err := strconv.ParseInt(s, 10, 64); err == nil {
			if n > 1e12 {
				n /= 1000
			}
			return n
		}
		if parsed, err := time.Parse(time.RFC3339, s); err == nil {
			return parsed.Unix()
		}
	}
	return 0
}

func parseJWTClaims(token string) map[string]any {
	parts := strings.Split(token, ".")
	if len(parts) < 2 {
		return nil
	}
	payload, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return nil
	}
	var claims map[string]any
	if err := json.Unmarshal(payload, &claims); err != nil {
		return nil
	}
	return claims
}

func parseJWTExp(token string) int64 {
	claims := parseJWTClaims(token)
	if claims == nil {
		return 0
	}
	return parseTimeUnix(claims["exp"])
}

func parseJWTUID(token string) string {
	claims := parseJWTClaims(token)
	if claims == nil {
		return ""
	}
	if data, ok := claims["data"].(map[string]any); ok {
		if id := firstString(data, "id", "uid", "user_id"); id != "" {
			return id
		}
	}
	return firstString(claims, "sub", "uid", "user_id")
}
