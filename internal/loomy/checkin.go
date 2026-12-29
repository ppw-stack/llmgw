package loomy

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"
)

var (
	cookieValueRe = regexp.MustCompile(`(?:^|;\s*)loomy_web_session=([^;]*)`)
	invalidCookie = regexp.MustCompile(`[\s;,"\\\x00-\x1f\x7f]`)
)

// NoWebSessionMessage explains why website daily check-in cannot run without
// the browser loomy_web_session cookie.
const NoWebSessionMessage = "未签到：Loomy 的每日签到需要网页会话 loomy_web_session，请在 loomy.xunfei.cn 登录后从浏览器 Cookie 复制并填入（网关 session 不能代替它）"

// WebSessionOf extracts the raw loomy_web_session cookie value from either a
// bare value, "loomy_web_session=...", or a full Cookie header. It returns ""
// when empty or containing characters illegal in a Cookie header.
func WebSessionOf(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	val := s
	if m := cookieValueRe.FindStringSubmatch(s); len(m) == 2 {
		val = strings.TrimSpace(m[1])
	}
	if val == "" || invalidCookie.MatchString(val) {
		return ""
	}
	return val
}

// CheckinResult describes the outcome of one website daily check-in call.
type CheckinResult struct {
	Outcome string `json:"outcome"` // "done" or "failed"
	Date    string `json:"date"`
	Message string `json:"message"`
	Amount  int64  `json:"amount,omitempty"`
	Until   string `json:"until,omitempty"`
	// WebSessionExpired is true when the website returned 401 or a 3xx redirect
	// to login. It does NOT affect the chat gateway session.
	WebSessionExpired bool `json:"web_session_expired,omitempty"`
}

// Checkin calls the Loomy website's idempotent daily check-in endpoint using
// the account's loomy_web_session cookie.
func (c *Client) Checkin(ctx context.Context, rawWebSession string, now time.Time) CheckinResult {
	return c.CheckinWithSession(ctx, "", rawWebSession, now)
}

// CheckinWithSession calls the Loomy website's idempotent daily check-in
// endpoint. Matching Loomy 2.0.2 desktop (createWorkspaceFetch), when a
// gateway session is present it authenticates with token + Origin headers and
// omits cookies; otherwise it falls back to loomy_web_session.
//
// Because /api/workspace/points/daily-check-in returns the same claimed payload
// on repeated calls, a confirmed day is reported as "done" rather than
// "claimed".
func (c *Client) CheckinWithSession(ctx context.Context, session, rawWebSession string, now time.Time) CheckinResult {
	date := BusinessDate(now)
	sess := strings.TrimSpace(session)
	cookie := WebSessionOf(rawWebSession)
	if sess == "" && cookie == "" {
		return CheckinResult{
			Outcome: "failed",
			Date:    date,
			Message: "未签到：缺少登录会话 session，请先通过短信登录",
		}
	}

	body, err := json.Marshal(map[string]string{"businessDate": date})
	if err != nil {
		return CheckinResult{
			Outcome: "failed",
			Date:    date,
			Message: fmt.Sprintf("每日签到编码请求失败：%v", err),
		}
	}

	endpoint := c.resolve(DefaultWebBaseURL + "/api/workspace/points/daily-check-in")
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return CheckinResult{
			Outcome: "failed",
			Date:    date,
			Message: fmt.Sprintf("每日签到构造请求失败：%v", err),
		}
	}
	if sess != "" {
		req.Header.Set("token", sess)
		req.Header.Set("Origin", DefaultWebBaseURL)
	} else {
		req.Header.Set("Cookie", "loomy_web_session="+cookie)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	req.Header.Set("X-Loomy-Client", ClientHeader)

	// Do not follow login redirects: a 3xx answer means the web cookie expired.
	base := c.httpClient()
	httpClient := *base
	httpClient.CheckRedirect = func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}

	resp, err := httpClient.Do(req)
	if err != nil {
		return CheckinResult{
			Outcome: "failed",
			Date:    date,
			Message: fmt.Sprintf("每日签到请求失败：%v", err),
		}
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes))
	said := webSaid(raw)

	if resp.StatusCode == http.StatusUnauthorized || (resp.StatusCode >= 300 && resp.StatusCode < 400) {
		msg := fmt.Sprintf("未签到：Loomy 网页签到返回 HTTP %d，网页会话 loomy_web_session 可能已失效，请在网页重新登录后更新", resp.StatusCode)
		if said != "" {
			msg += "（" + said + "）"
		}
		return CheckinResult{
			Outcome:           "failed",
			Date:              date,
			Message:           msg,
			WebSessionExpired: true,
		}
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		msg := fmt.Sprintf("未签到：Loomy 网页签到返回 HTTP %d", resp.StatusCode)
		if said != "" {
			msg += "：" + said
		}
		return CheckinResult{
			Outcome: "failed",
			Date:    date,
			Message: msg,
		}
	}

	var payload struct {
		Success bool `json:"success"`
		Data    struct {
			DailyCheckIn struct {
				Status       string `json:"status"`
				BusinessDate string `json:"businessDate"`
				Amount       any    `json:"amount"`
				ResetsAt     string `json:"resetsAt"`
			} `json:"dailyCheckIn"`
		} `json:"data"`
	}
	if err := json.Unmarshal(raw, &payload); err != nil {
		return CheckinResult{
			Outcome: "failed",
			Date:    date,
			Message: fmt.Sprintf("未确认今日（%s）签到：响应解析失败", date),
		}
	}
	day := payload.Data.DailyCheckIn
	if !payload.Success || day.Status != "claimed" || day.BusinessDate != date {
		return CheckinResult{
			Outcome: "failed",
			Date:    date,
			Message: fmt.Sprintf("未确认今日（%s）签到：%s", date, fallbackExcerpt(said, raw)),
		}
	}

	var amount int64
	switch v := day.Amount.(type) {
	case float64:
		amount = int64(v)
	case string:
		if parsed, err := strconv.ParseInt(strings.TrimSpace(v), 10, 64); err == nil {
			amount = parsed
		}
	}
	msg := fmt.Sprintf("今日（%s）签到已确认", date)
	if amount > 0 {
		msg += fmt.Sprintf("：每日赠送 %d 积分", amount)
	}
	return CheckinResult{
		Outcome: "done",
		Date:    date,
		Message: msg,
		Amount:  amount,
		Until:   strings.TrimSpace(day.ResetsAt),
	}
}

func webSaid(raw []byte) string {
	var payload map[string]any
	if err := json.Unmarshal(raw, &payload); err != nil {
		return fallbackExcerpt("", raw)
	}
	var parts []string
	seen := make(map[string]bool)
	add := func(s string) {
		s = strings.TrimSpace(s)
		if s != "" && !seen[s] {
			seen[s] = true
			parts = append(parts, s)
		}
	}
	if e, ok := payload["error"]; ok && e != nil {
		switch ev := e.(type) {
		case string:
			add(ev)
		case map[string]any:
			if v, ok := ev["code"]; ok && v != nil {
				add(fmt.Sprint(v))
			}
			if v, ok := ev["message"]; ok && v != nil {
				add(fmt.Sprint(v))
			}
		}
	}
	for _, key := range []string{"code", "message", "msg"} {
		if v, ok := payload[key]; ok && v != nil {
			add(fmt.Sprint(v))
		}
	}
	if len(parts) > 0 {
		return strings.Join(parts, " ")
	}
	return fallbackExcerpt("", raw)
}
