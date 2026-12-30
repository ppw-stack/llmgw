package atomcode

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// ErrAuthExpired indicates that the upstream rejected the OAuth credential or
// refresh token and the account requires re-authentication.
var ErrAuthExpired = errors.New("atomcode auth expired")

// HTTPError captures a non-2xx upstream response with a short sanitized message.
type HTTPError struct {
	Status  int
	Message string
	Expired bool
}

// Error returns the formatted HTTP status code and sanitized upstream message.
func (e *HTTPError) Error() string {
	if e.Message != "" {
		return fmt.Sprintf("HTTP %d: %s", e.Status, e.Message)
	}
	return fmt.Sprintf("HTTP %d", e.Status)
}

// Unwrap returns ErrAuthExpired when Expired is true.
func (e *HTTPError) Unwrap() error {
	if e.Expired {
		return ErrAuthExpired
	}
	return nil
}

// OAuthUser holds the identity fields returned by /auth/token.
type OAuthUser struct {
	ID       json.RawMessage `json:"id"`
	Username string          `json:"username"`
	Name     string          `json:"name"`
	Email    string          `json:"email"`
}

// IDString normalizes user.id whether upstream encodes it as a string or number.
func (u OAuthUser) IDString() string {
	raw := strings.TrimSpace(string(u.ID))
	if raw == "" || raw == "null" {
		return ""
	}
	var s string
	if err := json.Unmarshal(u.ID, &s); err == nil {
		return strings.TrimSpace(s)
	}
	return strings.Trim(raw, `"`)
}

// TokenResult is returned by TokenFor and RefreshTokens.
type TokenResult struct {
	AccessToken  string
	RefreshToken string
	TokenType    string
	ExpiresIn    int64
	User         OAuthUser
}

// LoginSession is returned by StartLogin.
type LoginSession struct {
	LoginURL string
	State    string
}

// Client calls the AtomGit OAuth broker and CodingPlan REST APIs.
type Client struct {
	HTTP             *http.Client
	PlatformBaseURL  string
	CodingPlanAPIURL string
	ClientVersion    string
}

// NewClient builds a Client with default official endpoints.
func NewClient(httpClient *http.Client) *Client {
	if httpClient == nil {
		httpClient = &http.Client{
			Timeout: 20 * time.Second,
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return http.ErrUseLastResponse
			},
		}
	}
	return &Client{
		HTTP:             httpClient,
		PlatformBaseURL:  PlatformBaseURL,
		CodingPlanAPIURL: CodingPlanAPIURL,
	}
}

func (c *Client) version() string {
	if strings.TrimSpace(c.ClientVersion) != "" {
		return strings.TrimSpace(c.ClientVersion)
	}
	return DefaultVersionSource().CurrentVersion()
}

func (c *Client) platformBase() string {
	b := strings.TrimRight(strings.TrimSpace(c.PlatformBaseURL), "/")
	if b == "" {
		return PlatformBaseURL
	}
	return b
}

func (c *Client) codingPlanBase() string {
	b := strings.TrimRight(strings.TrimSpace(c.CodingPlanAPIURL), "/")
	if b == "" {
		return CodingPlanAPIURL
	}
	return b
}

func (c *Client) httpClient() *http.Client {
	if c.HTTP != nil {
		return c.HTTP
	}
	return &http.Client{
		Timeout: 20 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
}

// StripForceLogin removes force_login from an OAuth login URL so an existing
// browser session can complete SSO without re-prompting.
func StripForceLogin(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return strings.ReplaceAll(raw, "&force_login=true", "")
	}
	q := u.Query()
	q.Del("force_login")
	u.RawQuery = q.Encode()
	return u.String()
}

func (c *Client) brokerRequest(ctx context.Context, method, path string, body any) ([]byte, error) {
	var bodyReader *bytes.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			return nil, fmt.Errorf("marshal oauth broker body: %w", err)
		}
		bodyReader = bytes.NewReader(raw)
	} else {
		bodyReader = bytes.NewReader(nil)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.platformBase()+"/"+strings.TrimLeft(path, "/"), bodyReader)
	if err != nil {
		return nil, fmt.Errorf("build oauth broker request: %w", err)
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", UserAgent(c.version()))
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.httpClient().Do(req)
	if err != nil {
		return nil, fmt.Errorf("oauth broker request: %w", err)
	}
	defer resp.Body.Close()
	data, err := readCapped(resp.Body, MaxMetadataBytes)
	if err != nil {
		return nil, fmt.Errorf("read oauth broker response: %w", err)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		msg := extractUpstreamMessage(ctx, method, req.URL.Path, data, "")
		return nil, &HTTPError{
			Status:  resp.StatusCode,
			Message: msg,
			Expired: resp.StatusCode == 400 || resp.StatusCode == 401 || resp.StatusCode == 403,
		}
	}
	return data, nil
}

// StartLogin initiates a browser OAuth flow against the AtomGit broker.
func (c *Client) StartLogin(ctx context.Context) (LoginSession, error) {
	data, err := c.brokerRequest(ctx, http.MethodGet, "auth/login?provider=atomgit", nil)
	if err != nil {
		return LoginSession{}, err
	}
	var out struct {
		LoginURL string `json:"login_url"`
		State    string `json:"state"`
	}
	if err := json.Unmarshal(data, &out); err != nil {
		return LoginSession{}, fmt.Errorf("decode login session: %w", err)
	}
	if out.LoginURL == "" || out.State == "" {
		return LoginSession{}, errors.New("oauth broker returned incomplete login session")
	}
	loginURL := StripForceLogin(out.LoginURL)
	if u, err := url.Parse(loginURL); err != nil || u.Scheme != "https" || !isAllowedAtomGitHost(u.Hostname()) {
		return LoginSession{}, errors.New("oauth broker returned untrusted login URL")
	}
	return LoginSession{LoginURL: loginURL, State: out.State}, nil
}

func isAllowedAtomGitHost(host string) bool {
	h := strings.ToLower(strings.TrimSpace(host))
	return h == "atomgit.com" || strings.HasSuffix(h, ".atomgit.com")
}

// CheckLogin polls whether the user has completed browser authentication.
func (c *Client) CheckLogin(ctx context.Context, state string) (bool, error) {
	data, err := c.brokerRequest(ctx, http.MethodGet, "auth/check?state="+url.QueryEscape(state), nil)
	if err != nil {
		return false, err
	}
	var out struct {
		Valid bool `json:"valid"`
	}
	if err := json.Unmarshal(data, &out); err != nil {
		return false, fmt.Errorf("decode login check: %w", err)
	}
	return out.Valid, nil
}

// TokenFor exchanges a completed login state for access/refresh tokens and user info.
func (c *Client) TokenFor(ctx context.Context, state string) (TokenResult, error) {
	data, err := c.brokerRequest(ctx, http.MethodGet, "auth/token?state="+url.QueryEscape(state), nil)
	if err != nil {
		return TokenResult{}, err
	}
	var out struct {
		AccessToken  string    `json:"access_token"`
		RefreshToken string    `json:"refresh_token"`
		TokenType    string    `json:"token_type"`
		ExpiresIn    int64     `json:"expires_in"`
		User         OAuthUser `json:"user"`
	}
	if err := json.Unmarshal(data, &out); err != nil {
		return TokenResult{}, fmt.Errorf("decode oauth token response: %w", err)
	}
	if strings.TrimSpace(out.AccessToken) == "" || out.User.IDString() == "" {
		return TokenResult{}, errors.New("oauth broker returned incomplete credentials")
	}
	tokenType := strings.TrimSpace(out.TokenType)
	if tokenType == "" {
		tokenType = "Bearer"
	}
	return TokenResult{
		AccessToken:  out.AccessToken,
		RefreshToken: out.RefreshToken,
		TokenType:    tokenType,
		ExpiresIn:    out.ExpiresIn,
		User:         out.User,
	}, nil
}

// RefreshTokens renews an account's access token using its refresh token.
func (c *Client) RefreshTokens(ctx context.Context, refreshToken string) (TokenResult, error) {
	if strings.TrimSpace(refreshToken) == "" {
		return TokenResult{}, fmt.Errorf("no refresh token available: %w", ErrAuthExpired)
	}
	data, err := c.brokerRequest(ctx, http.MethodPost, "oauth/refresh", map[string]string{
		"refresh_token": refreshToken,
	})
	if err != nil {
		return TokenResult{}, err
	}
	var out struct {
		AccessToken  string `json:"access_token"`
		RefreshToken string `json:"refresh_token"`
		ExpiresIn    int64  `json:"expires_in"`
	}
	if err := json.Unmarshal(data, &out); err != nil {
		return TokenResult{}, fmt.Errorf("decode oauth refresh response: %w", err)
	}
	if strings.TrimSpace(out.AccessToken) == "" {
		return TokenResult{}, fmt.Errorf("oauth refresh returned empty access token: %w", ErrAuthExpired)
	}
	newRefresh := out.RefreshToken
	if strings.TrimSpace(newRefresh) == "" {
		newRefresh = refreshToken
	}
	return TokenResult{
		AccessToken:  out.AccessToken,
		RefreshToken: newRefresh,
		ExpiresIn:    out.ExpiresIn,
	}, nil
}

func extractUpstreamMessage(ctx context.Context, method, path string, data []byte, token string) string {
	if len(bytes.TrimSpace(data)) == 0 {
		return ""
	}
	var m map[string]any
	if err := json.Unmarshal(data, &m); err != nil {
		slog.WarnContext(ctx, "atomcode: failed to decode upstream error body",
			"method", method, "path", path, "body_len", len(data), "err", err)
		return ""
	}
	for _, key := range []string{"message", "error_description", "error", "code"} {
		if s, ok := m[key].(string); ok && strings.TrimSpace(s) != "" {
			msg := strings.TrimSpace(s)
			if len(token) >= 8 {
				msg = strings.ReplaceAll(msg, token, "[redacted]")
			}
			if len(msg) > 200 {
				msg = msg[:200] + "…"
			}
			return msg
		}
	}
	return ""
}
