// Package minimaxcode talks to MiniMax Code's account-side API.
//
// MiniMax Code (the coding agent) exposes its plan windows, credits ledger and
// daily check-in on a signed account API that is separate from the chat
// endpoint. The request signature is MiniMax Code's own client's, reverse
// engineered from the product: MD5 over the path, query and body with a fixed
// client secret, sent in the yy and x-signature headers. It is not documented
// by MiniMax, so the constants here follow the client build and may need to be
// updated if MiniMax changes them.
package minimaxcode

import (
	"context"
	"crypto/md5"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"runtime"
	"strconv"
	"strings"
	"time"

	"github.com/pw/llmgw/internal/netproxy"
)

// The fixed client identity and signing secret, as MiniMax Code's client sends
// them. These are public protocol constants of the MiniMax Code client, not
// user credentials.
const (
	clientID       = "mcode-public"
	signSecret     = "I*7Cf%WZ#S&%1RlZJ&C2"
	userAgent      = "MiniMaxCode"
	devicePlatform = "mcode"
	bizID          = "3"
	appID          = "3001"
	versionCode    = "22201"
	browserName    = "mcode"
	clientName     = "mcode"
)

// Site is one MiniMax Code site: the China site and the international site
// have different hosts and do not accept each other's tokens.
type Site struct {
	// ID is "minimax-code" or "minimax-code-global".
	ID string
	// Name is the display name.
	Name string
	// Lang is the interface language the client reports.
	Lang string
	// Account is the OAuth host (unused by the account API).
	Account string
	// LLM is the chat/model host.
	LLM string
	// Agent is the account API host.
	Agent string
	// AgentFallback is the alternate account API host for the China site,
	// used only when Agent cannot be reached at all.
	AgentFallback string
	// Platform is the M Plan console host.
	Platform string
}

// SiteByID returns the compiled-in catalog entry for a MiniMax Code site id.
func SiteByID(id string) (Site, bool) {
	switch id {
	case "minimax-code":
		return Site{
			ID:            "minimax-code",
			Name:          "MiniMax Code",
			Lang:          "zh",
			Account:       "https://account.minimax.cn",
			LLM:           "https://agent.minimax.cn",
			Agent:         "https://agent.minimaxi.com",
			AgentFallback: "https://agent.minimax.cn",
			Platform:      "https://www.minimaxi.com",
		}, true
	case "minimax-code-global":
		return Site{
			ID:       "minimax-code-global",
			Name:     "MiniMax Code (Global)",
			Lang:     "en",
			Account:  "https://account.minimax.io",
			LLM:      "https://agent.minimax.io",
			Agent:    "https://agent.minimax.io",
			Platform: "https://platform.minimax.io",
		}, true
	default:
		return Site{}, false
	}
}

// Client queries the MiniMax Code account API.
type Client struct {
	// HTTP is the client used for the queries.
	HTTP *http.Client
	// ResolveURL rewrites every request URL before it is sent. Tests use it
	// to point the account API at a local server; production leaves it nil.
	ResolveURL func(string) string
}

// NewClient returns a client with the default timeout and per-request proxy
// support.
func NewClient() *Client {
	return &Client{
		HTTP: &http.Client{
			Timeout:   15 * time.Second,
			Transport: netproxy.NewTransport(),
		},
	}
}

func (c *Client) httpClient() *http.Client {
	if c.HTTP == nil {
		return http.DefaultClient
	}
	return c.HTTP
}

func (c *Client) resolve(raw string) string {
	if c.ResolveURL != nil {
		return c.ResolveURL(raw)
	}
	return raw
}

// jsEncodeURIComponent mirrors JavaScript's encodeURIComponent, which the
// signature uses. It leaves the unreserved set untouched and percent-encodes
// everything else with uppercase hex, including a literal percent sign.
func jsEncodeURIComponent(s string) string {
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		ch := s[i]
		switch {
		case ch >= 'A' && ch <= 'Z', ch >= 'a' && ch <= 'z', ch >= '0' && ch <= '9':
			b.WriteByte(ch)
		case ch == '-', ch == '_', ch == '.', ch == '!', ch == '~', ch == '*', ch == '\'', ch == '(', ch == ')':
			b.WriteByte(ch)
		default:
			b.WriteString("%")
			b.WriteString(strings.ToUpper(hex.EncodeToString([]byte{ch})))
		}
	}
	return b.String()
}

func md5Hex(s string) string {
	sum := md5.Sum([]byte(s))
	return hex.EncodeToString(sum[:])
}

// jsOSName maps the Go OS to the platform string JavaScript's process.platform
// reports, as the client sends it in os_name.
func jsOSName() string {
	switch runtime.GOOS {
	case "darwin":
		return "darwin"
	case "linux":
		return "linux"
	case "windows":
		return "win32"
	default:
		return runtime.GOOS
	}
}

// signed builds one account API request with MiniMax Code's signature.
//
// The query carries the client identity and the call's own parameters; yy is
// MD5 over the encoded path+query, the body and the current time; x-signature
// is MD5 over the second-level timestamp, the secret and the body.
func signed(site Site, path string, access, userID string, query url.Values, body any, now time.Time) (*http.Request, error) {
	base, err := url.Parse(site.Agent)
	if err != nil {
		return nil, fmt.Errorf("parse account host: %w", err)
	}
	u, err := url.Parse(path)
	if err != nil {
		return nil, fmt.Errorf("parse account path: %w", err)
	}
	q := url.Values{}
	q.Set("device_platform", devicePlatform)
	q.Set("biz_id", bizID)
	q.Set("app_id", appID)
	q.Set("version_code", versionCode)
	q.Set("unix", strconv.FormatInt(now.UnixMilli(), 10))
	// The client reports its local timezone offset in seconds, east positive
	// (matching JS getTimezoneOffset() * -60; e.g. Asia/Shanghai is 28800).
	_, localOffset := now.Zone()
	q.Set("timezone_offset", strconv.Itoa(localOffset))
	q.Set("sys_language", site.Lang)
	q.Set("lang", site.Lang)
	q.Set("device_id", "0")
	q.Set("os_name", jsOSName())
	q.Set("browser_name", browserName)
	userIDValue := strings.TrimSpace(userID)
	if userIDValue == "" {
		userIDValue = "0"
	}
	q.Set("user_id", userIDValue)
	q.Set("client", clientName)
	for k, vs := range query {
		if len(vs) > 0 {
			q.Set(k, vs[len(vs)-1])
		}
	}
	at := u.Path + "?" + q.Encode()
	ts := now.Unix()
	var bodyJSON string
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			return nil, fmt.Errorf("encode account body: %w", err)
		}
		bodyJSON = string(raw)
	}
	yyBody := bodyJSON
	if body == nil {
		yyBody = "{}"
	}
	yy := md5Hex(jsEncodeURIComponent(at) + "_" + yyBody + md5Hex(strconv.FormatInt(now.UnixMilli(), 10)) + "ooui")
	signature := md5Hex(strconv.FormatInt(ts, 10) + signSecret + bodyJSON)

	target := *base
	target.Path = u.Path
	target.RawQuery = q.Encode()

	var reader io.Reader
	method := http.MethodGet
	if body != nil {
		method = http.MethodPost
		reader = strings.NewReader(bodyJSON)
	}
	req, err := http.NewRequest(method, target.String(), reader)
	if err != nil {
		return nil, fmt.Errorf("build account request: %w", err)
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", userAgent)
	req.Header.Set("Authorization", "Bearer "+access)
	req.Header.Set("yy", yy)
	req.Header.Set("x-timestamp", strconv.FormatInt(ts, 10))
	req.Header.Set("x-signature", signature)
	return req, nil
}

// accountError is an account API failure: an HTTP status or a business error
// in the body.
type accountError struct {
	Status int
	Codes  []string
	Detail string
}

func (e *accountError) Error() string {
	if e.Status != 0 {
		return fmt.Sprintf("minimax code account API: HTTP %d: %s", e.Status, e.Detail)
	}
	return fmt.Sprintf("minimax code account API: %s", e.Detail)
}

// IsAuthError reports whether the error means the access token was refused.
func IsAuthError(err error) bool {
	var ae *accountError
	if !errorsAs(err, &ae) {
		return false
	}
	return ae.Status == http.StatusUnauthorized || ae.Status == http.StatusForbidden
}

func errorsAs(err error, target **accountError) bool {
	for err != nil {
		if ae, ok := err.(*accountError); ok {
			*target = ae
			return true
		}
		u, ok := err.(interface{ Unwrap() error })
		if !ok {
			return false
		}
		err = u.Unwrap()
	}
	return false
}

// do sends one signed account request and decodes its JSON body. When the
// primary account host cannot be reached at all it retries once on
// Site.AgentFallback.
func (c *Client) do(ctx context.Context, site Site, path, access, userID string, query url.Values, body any, out any) error {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	hosts := []string{site.Agent}
	if site.AgentFallback != "" && site.AgentFallback != site.Agent {
		hosts = append(hosts, site.AgentFallback)
	}
	var resp *http.Response
	var err error
	for i, host := range hosts {
		attempt := site
		attempt.Agent = host
		req, rerr := signed(attempt, path, access, userID, query, body, time.Now())
		if rerr != nil {
			return rerr
		}
		resolved, rerr := url.Parse(c.resolve(req.URL.String()))
		if rerr != nil {
			return fmt.Errorf("parse minimax code account URL: %w", rerr)
		}
		req = req.WithContext(ctx)
		req.URL = resolved
		resp, err = c.httpClient().Do(req)
		if err == nil {
			break
		}
		err = fmt.Errorf("query minimax code account API: %w", err)
		if i+1 >= len(hosts) || ctx.Err() != nil {
			return err
		}
	}
	defer resp.Body.Close()

	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return fmt.Errorf("read minimax code account response: %w", err)
	}
	codes := bodyCodes(raw)
	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
		return &accountError{Status: resp.StatusCode, Detail: sanitizeBody(raw), Codes: codes}
	}
	if resp.StatusCode != http.StatusOK {
		return &accountError{Status: resp.StatusCode, Detail: sanitizeBody(raw), Codes: codes}
	}
	var env map[string]any
	if err := json.Unmarshal(raw, &env); err != nil {
		return fmt.Errorf("decode minimax code account response: %w", err)
	}
	if err := checkEnvelope(env); err != nil {
		return err
	}
	if out != nil {
		if err := json.Unmarshal(raw, out); err != nil {
			return fmt.Errorf("decode minimax code account response: %w", err)
		}
	}
	return nil
}

// checkEnvelope throws on a business error carried inside an HTTP 200 body,
// collecting the numeric codes so callers can recognise specific refusals.
func checkEnvelope(env map[string]any) error {
	codes := []string{}
	add := func(v any) {
		switch n := v.(type) {
		case float64:
			if n != 0 {
				codes = append(codes, strconv.FormatInt(int64(n), 10))
			}
		case json.Number:
			if s := n.String(); s != "" && s != "0" {
				codes = append(codes, s)
			}
		case string:
			if s := strings.TrimSpace(n); s != "" && s != "0" {
				codes = append(codes, s)
			}
		}
	}
	if si, ok := env["statusInfo"].(map[string]any); ok {
		if code, ok := numberAt(env, "statusInfo", "code"); ok && code != 0 {
			add(si["code"])
			if code == 1000048 {
				return &accountError{Status: http.StatusUnauthorized, Detail: "the sign-in was refused", Codes: codes}
			}
			return &accountError{Detail: fmt.Sprintf("status %d", int64(code)), Codes: codes}
		}
	}
	if br, ok := env["base_resp"].(map[string]any); ok {
		if code, ok := numberAt(env, "base_resp", "status_code"); ok && code != 0 {
			msg, _ := br["status_msg"].(string)
			add(br["status_code"])
			return &accountError{Detail: fmt.Sprintf("status %d: %s", int64(code), msg), Codes: codes}
		}
	}
	return nil
}

func numberAt(env map[string]any, path ...string) (float64, bool) {
	cur := any(env)
	for _, key := range path {
		m, ok := cur.(map[string]any)
		if !ok {
			return 0, false
		}
		cur = m[key]
	}
	switch v := cur.(type) {
	case float64:
		return v, true
	case json.Number:
		f, err := v.Float64()
		return f, err == nil
	case string:
		f, err := strconv.ParseFloat(v, 64)
		return f, err == nil
	}
	return 0, false
}

func sanitizeBody(raw []byte) string {
	s := strings.TrimSpace(string(raw))
	if len(s) > 200 {
		s = s[:200] + "…"
	}
	return s
}

// bodyCodes collects the numeric business codes of a reply body, for the
// callers that recognise a specific refusal by its code.
func bodyCodes(raw []byte) []string {
	var env map[string]any
	if err := json.Unmarshal(raw, &env); err != nil {
		return nil
	}
	out := []string{}
	collect := func(path ...string) {
		if v, ok := numberAt(env, path...); ok && v != 0 {
			out = append(out, strconv.FormatInt(int64(v), 10))
		}
	}
	collect("code")
	collect("error_code")
	collect("status_code")
	collect("statusInfo", "code")
	collect("base_resp", "status_code")
	if _, ok := env["error"].(map[string]any); ok {
		if v, ok := numberAt(env, "error", "code"); ok && v != 0 {
			out = append(out, strconv.FormatInt(int64(v), 10))
		}
	}
	return out
}
