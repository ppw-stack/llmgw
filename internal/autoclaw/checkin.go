package autoclaw

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
)

const (
	// OutcomeClaimed indicates the check-in reward was claimed in this call.
	OutcomeClaimed = "claimed"
	// OutcomeDone indicates today's check-in was already completed.
	OutcomeDone = "done"
	// OutcomeInactive indicates the account has no active check-in card.
	OutcomeInactive = "inactive"
	// OutcomeIneligible indicates the account is currently ineligible to claim.
	OutcomeIneligible = "ineligible"
	// OutcomeFailed indicates the check-in attempt failed.
	OutcomeFailed = "failed"
)

// CheckinResult summarizes one AutoClaw CN daily check-in card attempt.
type CheckinResult struct {
	Date    string  `json:"date"`
	Outcome string  `json:"outcome"`
	Credit  float64 `json:"credit,omitempty"`
	Streak  int     `json:"streak,omitempty"`
	Message string  `json:"message,omitempty"`
}

type checkinCardData struct {
	BizDate       string  `json:"biz_date"`
	CardVisible   bool    `json:"card_visible"`
	ClaimStatus   string  `json:"claim_status"`
	ClaimedAmount float64 `json:"claimed_amount"`
	Daily         *struct {
		Streak *struct {
			CurrentStreakDays          int `json:"current_streak_days"`
			ProjectedCurrentStreakDays int `json:"projected_current_streak_days"`
		} `json:"streak"`
	} `json:"daily"`
}

type checkinClaimData struct {
	Result        string  `json:"result"`
	ClaimedAmount float64 `json:"claimed_amount"`
	Streak        *struct {
		CurrentStreakDays int `json:"current_streak_days"`
	} `json:"streak"`
	Items []struct {
		Replayed bool `json:"replayed"`
	} `json:"items"`
}

func (c *Client) checkinCall(ctx context.Context, method, path, accessToken string, body any) (int, envelopeResponse, error) {
	hosts := []string{ManagedHost, CNHost}
	var lastErr error
	for _, host := range hosts {
		headers := IdentityHeaders(accessToken, c.now())
		if body != nil {
			headers.Set("Content-Type", "application/json")
		}
		status, env, err := c.callEnvelope(ctx, method, host+path, headers, body)
		if err != nil {
			lastErr = err
			continue
		}
		if status >= 500 {
			lastErr = &APIError{Status: status, Code: derefInt(env.Code), Message: env.message()}
			continue
		}
		return status, env, nil
	}
	return 0, envelopeResponse{}, lastErr
}

// Checkin reads today's AutoClaw 2.6 continuous check-in card and claims it
// when visible and unclaimed. The legacy task-list/task-complete API was
// retired upstream, so the card API is the active daily check-in path.
func (c *Client) Checkin(ctx context.Context, accessToken string) (CheckinResult, error) {
	token := BareToken(accessToken)
	date := BusinessDate(c.now())
	if token == "" {
		return CheckinResult{Date: date, Outcome: OutcomeFailed, Message: "缺少 access_token"}, errors.New("empty autoclaw access token")
	}
	status, env, err := c.checkinCall(ctx, http.MethodGet, CheckinCardPath, token, nil)
	if err != nil {
		return CheckinResult{Date: date, Outcome: OutcomeFailed, Message: "连续签到卡片无响应"}, fmt.Errorf("read autoclaw checkin card: %w", err)
	}
	code := derefInt(env.Code)
	if env.Code == nil || code != CodeOK {
		return cardRefusalResult(date, status, code, env.message(), "卡片读取")
	}
	var card checkinCardData
	if err := json.Unmarshal(env.Data, &card); err != nil {
		return CheckinResult{Date: date, Outcome: OutcomeFailed, Message: "连续签到卡片无法解析"}, fmt.Errorf("decode autoclaw checkin card: %w", err)
	}
	if strings.TrimSpace(card.BizDate) == "" {
		return CheckinResult{Date: date, Outcome: OutcomeFailed, Message: "连续签到卡片无法解析"}, errors.New("autoclaw checkin card missing biz_date")
	}
	date = strings.TrimSpace(card.BizDate)
	streakBefore := 0
	projectedStreak := 0
	if card.Daily != nil && card.Daily.Streak != nil {
		streakBefore = card.Daily.Streak.CurrentStreakDays
		projectedStreak = card.Daily.Streak.ProjectedCurrentStreakDays
	}
	if card.ClaimStatus == "claimed" {
		msg := "今日已签到"
		if card.ClaimedAmount > 0 {
			msg = fmt.Sprintf("今日已签到（+%.0f）", card.ClaimedAmount)
		}
		if streakBefore > 0 {
			msg += fmt.Sprintf(" · 连签 %d 天", streakBefore)
		}
		return CheckinResult{
			Date:    date,
			Outcome: OutcomeDone,
			Credit:  card.ClaimedAmount,
			Streak:  streakBefore,
			Message: msg,
		}, nil
	}
	if !card.CardVisible {
		return CheckinResult{Date: date, Outcome: OutcomeInactive, Message: "该账号无连续签到卡片"}, nil
	}
	if card.ClaimStatus == "processing" {
		return CheckinResult{Date: date, Outcome: OutcomeFailed, Message: "连续签到奖励发放中，稍后再查"}, nil
	}

	claimStatus, claimEnv, err := c.checkinCall(ctx, http.MethodPost, CheckinClaimPath, token, map[string]string{
		"client_request_id": RandomUUID(),
	})
	if err != nil {
		return CheckinResult{Date: date, Outcome: OutcomeFailed, Message: "连续签到领取无响应"}, fmt.Errorf("claim autoclaw checkin card: %w", err)
	}
	claimCode := derefInt(claimEnv.Code)
	if claimEnv.Code == nil || claimCode != CodeOK {
		if claimCode == CodeAlreadyClaimed {
			res := CheckinResult{Date: date, Outcome: OutcomeDone, Streak: streakBefore, Message: "今日已签到"}
			if _, reEnv, reErr := c.checkinCall(ctx, http.MethodGet, CheckinCardPath, token, nil); reErr == nil && reEnv.Code != nil && *reEnv.Code == CodeOK {
				var updated checkinCardData
				if json.Unmarshal(reEnv.Data, &updated) == nil {
					res.Credit = updated.ClaimedAmount
					if updated.Daily != nil && updated.Daily.Streak != nil && updated.Daily.Streak.CurrentStreakDays > 0 {
						res.Streak = updated.Daily.Streak.CurrentStreakDays
					}
					if res.Credit > 0 {
						res.Message = fmt.Sprintf("今日已签到（+%.0f）", res.Credit)
					}
					if res.Streak > 0 {
						res.Message += fmt.Sprintf(" · 连签 %d 天", res.Streak)
					}
				}
			}
			return res, nil
		}
		return cardRefusalResult(date, claimStatus, claimCode, claimEnv.message(), "领取")
	}

	var claimed checkinClaimData
	if err := json.Unmarshal(claimEnv.Data, &claimed); err != nil {
		return CheckinResult{Date: date, Outcome: OutcomeFailed, Message: "连续签到领取结果无法解析"}, fmt.Errorf("decode autoclaw checkin claim: %w", err)
	}
	streak := streakBefore
	if claimed.Streak != nil && claimed.Streak.CurrentStreakDays > 0 {
		streak = claimed.Streak.CurrentStreakDays
	} else if projectedStreak > 0 {
		streak = projectedStreak
	}
	if claimed.Result == "partial_success" {
		return CheckinResult{
			Date:    date,
			Outcome: OutcomeFailed,
			Credit:  claimed.ClaimedAmount,
			Streak:  streak,
			Message: fmt.Sprintf("连续签到部分到账 +%.0f，其余稍后重试", claimed.ClaimedAmount),
		}, nil
	}
	if claimed.Result != "success" {
		return CheckinResult{
			Date:    date,
			Outcome: OutcomeFailed,
			Message: fmt.Sprintf("连续签到领取失败（%s）", claimed.Result),
		}, nil
	}
	allReplayed := len(claimed.Items) > 0
	for _, it := range claimed.Items {
		if !it.Replayed {
			allReplayed = false
			break
		}
	}
	outcome := OutcomeClaimed
	msg := "连续签到成功"
	if allReplayed {
		outcome = OutcomeDone
		msg = "今日已签到"
	}
	if claimed.ClaimedAmount > 0 {
		msg += fmt.Sprintf(" +%.0f", claimed.ClaimedAmount)
	}
	if streak > 0 {
		msg += fmt.Sprintf(" · 连签 %d 天", streak)
	}
	return CheckinResult{
		Date:    date,
		Outcome: outcome,
		Credit:  claimed.ClaimedAmount,
		Streak:  streak,
		Message: msg,
	}, nil
}

func cardRefusalResult(date string, status, code int, message, what string) (CheckinResult, error) {
	if code == CodeNotEligible {
		msg := "连续签到不可领"
		if message != "" {
			msg += "（" + message + "）"
		}
		return CheckinResult{Date: date, Outcome: OutcomeIneligible, Message: msg}, nil
	}
	if code == CodeAlreadyClaimed {
		return CheckinResult{Date: date, Outcome: OutcomeDone, Message: "今日已签到"}, nil
	}
	msg := message
	if msg == "" {
		msg = "未知错误"
	}
	return CheckinResult{
		Date:    date,
		Outcome: OutcomeFailed,
		Message: fmt.Sprintf("连续签到%s失败：%s（%d）", what, msg, code),
	}, &APIError{
		Status:    status,
		Code:      code,
		Message:   message,
		SignedOut: code == CodeSignedOut,
		Banned:    code == CodeBanned,
	}
}
