package minimaxcode

import (
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"strings"
)

// CheckinResult is the outcome of a daily check-in.
type CheckinResult struct {
	// Outcome is claimed, done, inactive or ineligible.
	Outcome string
	// Credit is the points the check-in paid, when it claims.
	Credit int64
	// Streak is the consecutive claimed days up to and including today.
	Streak int64
	// Message explains an inactive or ineligible outcome.
	Message string
}

// The check-in calls, as MiniMax Code's own /checkin sends them.
const (
	checkinStatusPath = "/minimax-cloud/api/v1/signin/status"
	checkinClaimPath  = "/minimax-cloud/api/v1/signin/claim"
)

// checkinQuery returns a fresh copy of the fixed query of the check-in calls.
func checkinQuery() url.Values {
	return url.Values{
		"device_platform": {"web"},
		"is_desktop":      {"1"},
		"desktop_version": {"0.6.12"},
	}
}

// Global-site check-in refusals.
const (
	globalCheckinPaidCode        = "1406011050"
	globalCheckinUnavailableCode = "1406010471"
)

// Checkin reads the daily check-in panel and claims today.
func (c *Client) Checkin(ctx context.Context, site Site, access, userID string) (CheckinResult, error) {
	if strings.TrimSpace(userID) == "" {
		id, err := c.Identity(ctx, site, access)
		if err != nil {
			return CheckinResult{}, fmt.Errorf("minimax code identity: %w", err)
		}
		userID = id.RealUserID
	}
	panel, err := c.checkinCall(ctx, site, access, userID, checkinStatusPath, nil)
	if err != nil {
		if site.ID == "minimax-code-global" && hasCode(err, globalCheckinUnavailableCode) {
			return CheckinResult{Outcome: "ineligible", Message: "该账号当前不可用签到积分（1406010471）"}, nil
		}
		if site.ID == "minimax-code-global" && hasCode(err, globalCheckinPaidCode) {
			return CheckinResult{Outcome: "ineligible", Message: "国际站每日签到需要有效的付费套餐（1406011050）"}, nil
		}
		return CheckinResult{}, fmt.Errorf("minimax code check-in status: %w", err)
	}
	days := panel.Data.Days
	if len(days) == 0 {
		return CheckinResult{}, fmt.Errorf("check-in status: no panel in the reply")
	}
	sorted := append([]checkinDay(nil), days...)
	for i := 0; i < len(sorted); i++ {
		for j := i + 1; j < len(sorted); j++ {
			if sorted[j].DayNo < sorted[i].DayNo {
				sorted[i], sorted[j] = sorted[j], sorted[i]
			}
		}
	}
	if len(sorted) != 7 {
		return CheckinResult{}, fmt.Errorf("check-in status: malformed panel")
	}
	for i, d := range sorted {
		dayNo, err := d.DayNo.Int64()
		if err != nil {
			return CheckinResult{}, fmt.Errorf("check-in status: invalid day_no: %w", err)
		}
		if dayNo != int64(i+1) {
			return CheckinResult{}, fmt.Errorf("check-in status: malformed panel")
		}
	}
	var today *checkinDay
	var claimable []checkinDay
	for i := range sorted {
		if sorted[i].IsToday {
			if today != nil {
				return CheckinResult{}, fmt.Errorf("check-in status: malformed panel")
			}
			today = &sorted[i]
		}
		if sorted[i].Status == 2 {
			claimable = append(claimable, sorted[i])
		}
	}
	if len(claimable) > 1 {
		return CheckinResult{}, fmt.Errorf("check-in status: malformed panel")
	}
	if today == nil {
		return CheckinResult{Outcome: "inactive"}, nil
	}
	streak := streakFrom(sorted, indexOf(sorted, *today))
	switch today.Status {
	case 3:
		credit, err := today.Points.Int64()
		if err != nil {
			return CheckinResult{}, fmt.Errorf("check-in status: invalid points: %w", err)
		}
		return CheckinResult{Outcome: "done", Credit: credit, Streak: streak}, nil
	case 2:
		claim, err := c.checkinCall(ctx, site, access, userID, checkinClaimPath, map[string]any{})
		if err != nil {
			return CheckinResult{}, fmt.Errorf("minimax code check-in claim: %w", err)
		}
		result, err := claim.Data.ClaimResult.Int64()
		if err != nil {
			return CheckinResult{}, fmt.Errorf("check-in claim: invalid claim_result: %w", err)
		}
		credit, err := claim.Data.Points.Int64()
		if err != nil {
			return CheckinResult{}, fmt.Errorf("check-in claim: invalid points: %w", err)
		}
		got := CheckinResult{Credit: credit, Streak: streakFrom(sorted, indexOf(sorted, *today)-1) + 1}
		switch result {
		case 1:
			got.Outcome = "claimed"
			return got, nil
		case 2:
			got.Outcome = "done"
			return got, nil
		default:
			return CheckinResult{}, fmt.Errorf("check-in claim: unknown claim_result %s", claim.Data.ClaimResult.String())
		}
	case 4:
		return CheckinResult{Outcome: "ineligible"}, nil
	default:
		return CheckinResult{Outcome: "inactive"}, nil
	}
}

type checkinDay struct {
	DayNo   json.Number `json:"day_no"`
	IsToday bool        `json:"is_today"`
	Status  int64       `json:"status"`
	Points  json.Number `json:"points"`
}

type checkinEnvelope struct {
	Data struct {
		Days        []checkinDay `json:"days"`
		ClaimResult json.Number  `json:"claim_result"`
		Points      json.Number  `json:"points"`
	} `json:"data"`
}

func (c *Client) checkinCall(ctx context.Context, site Site, access, userID, path string, body any) (checkinEnvelope, error) {
	var env checkinEnvelope
	if err := c.do(ctx, site, path, access, userID, checkinQuery(), body, &env); err != nil {
		return checkinEnvelope{}, err
	}
	return env, nil
}

func streakFrom(days []checkinDay, i int) int64 {
	var n int64
	for j := i; j >= 0 && days[j].Status == 3; j-- {
		n++
	}
	return n
}

func indexOf(days []checkinDay, d checkinDay) int {
	for i := range days {
		if days[i].DayNo == d.DayNo {
			return i
		}
	}
	return -1
}

func hasCode(err error, code string) bool {
	var ae *accountError
	if errorsAs(err, &ae) {
		for _, c := range ae.Codes {
			if c == code {
				return true
			}
		}
	}
	return false
}
