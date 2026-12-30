package loomy

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"
)

var (
	cnPhoneRe = regexp.MustCompile(`^1[3-9]\d{9}$`)
	smsCodeRe = regexp.MustCompile(`^\d{6}$`)
)

// ChinaLocation is Asia/Shanghai (UTC+8, no DST).
var ChinaLocation = time.FixedZone("CST", 8*3600)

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

// DeviceID derives a stable desktop-<uuid> value from the account user ID so
// each account consistently presents the same virtual Loomy installation.
func DeviceID(userID string) string {
	who := strings.TrimSpace(userID)
	if who == "" {
		return ""
	}
	sum := sha256.Sum256([]byte("loomy-device:" + who))
	h := hex.EncodeToString(sum[:])
	vByte, err := strconv.ParseUint(h[16:17], 16, 8)
	if err != nil {
		vByte = 0x8
	}
	v := strconv.FormatUint((vByte&0x3)|0x8, 16)
	return fmt.Sprintf("desktop-%s-%s-4%s-%s%s-%s", h[0:8], h[8:12], h[13:16], v, h[17:20], h[20:32])
}

// BeijingMidnight returns the next 00:00 Asia/Shanghai instant after now.
func BeijingMidnight(now time.Time) time.Time {
	local := now.In(ChinaLocation)
	y, m, d := local.Date()
	return time.Date(y, m, d+1, 0, 0, 0, 0, ChinaLocation)
}

// BusinessDate returns the Asia/Shanghai calendar date in YYYY-MM-DD format.
func BusinessDate(now time.Time) string {
	return now.In(ChinaLocation).Format("2006-01-02")
}

// SendMsgCodeResult is the message ID returned by /login/phone/sendMsgCode.
type SendMsgCodeResult struct {
	MsgID     string
	PhoneMask string
}

// SendMsgCode asks the Loomy account domain to send an SMS verification code.
func (c *Client) SendMsgCode(ctx context.Context, rawPhone string) (SendMsgCodeResult, error) {
	phone, ok := NormalizePhone(rawPhone)
	if !ok {
		return SendMsgCodeResult{}, errors.New("请填写 11 位中国大陆手机号")
	}
	var resp struct {
		Code string `json:"code"`
		Desc string `json:"desc"`
		Msg  string `json:"message"`
		Data struct {
			MsgID string `json:"msgid"`
		} `json:"data"`
	}
	err := c.signedPost(ctx, "/login/phone/sendMsgCode", map[string]any{
		"ccode":  "86",
		"phone":  phone,
		"expire": 300,
	}, &resp)
	if err != nil {
		return SendMsgCodeResult{}, fmt.Errorf("send sms code: %w", err)
	}
	code := strings.TrimSpace(resp.Code)
	if code != CodeOK {
		msg := strings.TrimSpace(resp.Desc)
		if msg == "" {
			msg = strings.TrimSpace(resp.Msg)
		}
		return SendMsgCodeResult{}, &APIError{
			Status:      http.StatusBadGateway,
			Code:        code,
			Message:     msg,
			AuthExpired: IsAuthCode(code),
		}
	}
	msgID := strings.TrimSpace(resp.Data.MsgID)
	if msgID == "" {
		return SendMsgCodeResult{}, errors.New("loomy sendMsgCode returned empty msgid")
	}
	return SendMsgCodeResult{MsgID: msgID, PhoneMask: MaskPhone(phone)}, nil
}

// CheckCodeResult holds the session returned by /login/phone/checkCode.
type CheckCodeResult struct {
	Session    string
	UserID     string
	PhoneMask  string
	DeviceID   string
	SignedInAt time.Time
	ExpiresAt  time.Time
}

// CheckCode verifies the 6-digit SMS code and exchanges it for a 14-day
// Loomy gateway session.
func (c *Client) CheckCode(ctx context.Context, rawPhone, msgID, code string) (CheckCodeResult, error) {
	phone, ok := NormalizePhone(rawPhone)
	if !ok {
		return CheckCodeResult{}, errors.New("请填写 11 位中国大陆手机号")
	}
	mcode := strings.TrimSpace(code)
	if !smsCodeRe.MatchString(mcode) {
		return CheckCodeResult{}, errors.New("请输入 6 位数字验证码")
	}
	if strings.TrimSpace(msgID) == "" {
		return CheckCodeResult{}, errors.New("缺少验证码会话 msgid，请重新发送验证码")
	}
	var resp struct {
		Code string `json:"code"`
		Desc string `json:"desc"`
		Msg  string `json:"message"`
		Data struct {
			Session string `json:"session"`
			UserID  any    `json:"userid"`
		} `json:"data"`
	}
	err := c.signedPost(ctx, "/login/phone/checkCode", map[string]any{
		"ccode":  "86",
		"phone":  phone,
		"mcode":  mcode,
		"msgid":  strings.TrimSpace(msgID),
		"expire": int(SessionTTL.Seconds()),
	}, &resp)
	if err != nil {
		return CheckCodeResult{}, fmt.Errorf("verify sms code: %w", err)
	}
	respCode := strings.TrimSpace(resp.Code)
	if respCode != CodeOK {
		msg := strings.TrimSpace(resp.Desc)
		if msg == "" {
			msg = strings.TrimSpace(resp.Msg)
		}
		return CheckCodeResult{}, &APIError{
			Status:      http.StatusUnauthorized,
			Code:        respCode,
			Message:     msg,
			AuthExpired: IsAuthCode(respCode),
		}
	}
	session := strings.TrimSpace(resp.Data.Session)
	if session == "" {
		return CheckCodeResult{}, errors.New("loomy checkCode returned empty session")
	}
	userID := ""
	if resp.Data.UserID != nil {
		userID = strings.TrimSpace(fmt.Sprint(resp.Data.UserID))
	}
	now := time.Now().UTC()
	return CheckCodeResult{
		Session:    session,
		UserID:     userID,
		PhoneMask:  MaskPhone(phone),
		DeviceID:   DeviceID(userID),
		SignedInAt: now,
		ExpiresAt:  now.Add(SessionTTL),
	}, nil
}
