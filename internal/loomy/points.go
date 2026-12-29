package loomy

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// PointsSnapshot caches a Loomy account's two point wallets: daily bonus
// credits (reset at Beijing midnight) and permanent credits.
type PointsSnapshot struct {
	// HasDaily indicates the vendor returned a daily balance or limit/remaining pair.
	HasDaily bool `json:"has_daily"`
	// DailyRemaining is the remaining daily bonus credits.
	DailyRemaining float64 `json:"daily_remaining"`
	// DailyLimit is the daily grant limit when reported by the vendor.
	DailyLimit float64 `json:"daily_limit,omitempty"`
	// HasDailyLimit is true when both dailyLimitPoints and dailyRemainingPoints were present.
	HasDailyLimit bool `json:"has_daily_limit,omitempty"`
	// DailySpent is clamped to [0, DailyLimit] when HasDailyLimit is true.
	DailySpent float64 `json:"daily_spent,omitempty"`
	// HasPermanent indicates the vendor returned the permanent balance field.
	HasPermanent bool `json:"has_permanent"`
	// Permanent is the permanent credits balance.
	Permanent float64 `json:"permanent"`
	// ResetsAt is the next Beijing midnight (RFC 3339 UTC) when daily credits
	// are active.
	ResetsAt string `json:"resets_at,omitempty"`
	// FetchedAt is when this snapshot was read (RFC 3339 UTC).
	FetchedAt string `json:"fetched_at"`
}

// TotalRemaining returns daily remaining (if present) plus permanent balance.
func (p *PointsSnapshot) TotalRemaining() float64 {
	if p == nil {
		return 0
	}
	var total float64
	if p.HasDaily && p.DailyRemaining > 0 {
		total += p.DailyRemaining
	}
	if p.HasPermanent && p.Permanent > 0 {
		total += p.Permanent
	}
	return total
}

// ExpiringAt returns the instant the daily credits expire when this account
// still has daily credits left. Zero means no expiring credits to prioritize.
func (p *PointsSnapshot) ExpiringAt() time.Time {
	if p == nil || !p.HasDaily || p.DailyRemaining <= 0 || p.ResetsAt == "" {
		return time.Time{}
	}
	t, err := time.Parse(time.RFC3339, p.ResetsAt)
	if err != nil {
		return time.Time{}
	}
	return t
}

func parseOptionalFloat(m map[string]any, key string) (float64, bool) {
	v, exists := m[key]
	if !exists || v == nil {
		return 0, false
	}
	switch n := v.(type) {
	case float64:
		if math.IsNaN(n) || math.IsInf(n, 0) {
			return 0, false
		}
		return n, true
	case json.Number:
		f, err := n.Float64()
		if err != nil || math.IsNaN(f) || math.IsInf(f, 0) {
			return 0, false
		}
		return f, true
	case string:
		s := strings.TrimSpace(n)
		if s == "" {
			return 0, false
		}
		f, err := strconv.ParseFloat(s, 64)
		if err != nil || math.IsNaN(f) || math.IsInf(f, 0) {
			return 0, false
		}
		return f, true
	default:
		return 0, false
	}
}

// QueryPoints reads the account's two point wallets from /api/v2/points/records.
func (c *Client) QueryPoints(ctx context.Context, session string) (*PointsSnapshot, error) {
	raw, err := c.tokenRequest(ctx, http.MethodGet, "/api/v2/points/records?pageNo=1&pageSize=1&direction=debit&granularity=chat", session, nil)
	if err != nil {
		return nil, fmt.Errorf("query points: %w", err)
	}
	var envelope struct {
		Code string          `json:"code"`
		Desc string          `json:"desc"`
		Msg  string          `json:"message"`
		Data json.RawMessage `json:"data"`
	}
	if err := json.Unmarshal(raw, &envelope); err != nil {
		return nil, fmt.Errorf("decode points response: %w", err)
	}
	code := strings.TrimSpace(envelope.Code)
	if code != CodeOK {
		msg := strings.TrimSpace(envelope.Desc)
		if msg == "" {
			msg = strings.TrimSpace(envelope.Msg)
		}
		return nil, &APIError{
			Status:      http.StatusOK,
			Code:        code,
			Message:     msg,
			AuthExpired: IsAuthCode(code),
		}
	}

	var dataMap map[string]any
	if len(envelope.Data) > 0 {
		dec := json.NewDecoder(strings.NewReader(string(envelope.Data)))
		dec.UseNumber()
		if err := dec.Decode(&dataMap); err == nil {
			if nested, ok := dataMap["data"].(map[string]any); ok {
				dataMap = nested
			}
		}
	}
	if len(dataMap) == 0 {
		return nil, errors.New("loomy points response missing data object")
	}

	dailyBalance, hasDailyBalance := parseOptionalFloat(dataMap, "dailyBalance")
	dailyLimit, hasDailyLimitVal := parseOptionalFloat(dataMap, "dailyLimitPoints")
	dailyRemaining, hasDailyRemainingVal := parseOptionalFloat(dataMap, "dailyRemainingPoints")
	permanent, hasPermanent := parseOptionalFloat(dataMap, "balance")

	hasPair := hasDailyLimitVal && hasDailyRemainingVal
	if !hasDailyBalance && !hasPermanent && !hasPair {
		return nil, fmt.Errorf("loomy points response missing balance fields")
	}

	now := time.Now().UTC()
	snap := &PointsSnapshot{
		HasPermanent: hasPermanent,
		Permanent:    permanent,
		FetchedAt:    now.Format(time.RFC3339),
	}
	if hasPair {
		spent := dailyLimit - dailyRemaining
		if spent < 0 {
			spent = 0
		}
		if spent > dailyLimit {
			spent = dailyLimit
		}
		snap.HasDaily = true
		snap.HasDailyLimit = true
		snap.DailyLimit = dailyLimit
		snap.DailyRemaining = dailyRemaining
		snap.DailySpent = spent
		snap.ResetsAt = BeijingMidnight(now).UTC().Format(time.RFC3339)
	} else if hasDailyBalance {
		snap.HasDaily = true
		snap.DailyRemaining = dailyBalance
		snap.ResetsAt = BeijingMidnight(now).UTC().Format(time.RFC3339)
	}
	return snap, nil
}
