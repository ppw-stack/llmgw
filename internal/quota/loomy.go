package quota

import (
	"context"
	"fmt"

	"github.com/pw/llmgw/internal/loomy"
)

// fetchLoomy reads the dual point wallets (daily grant + permanent balance) of
// a Loomy account using its gateway session.
func (c *Client) fetchLoomy(ctx context.Context, session string) ([]Window, *Credits, error) {
	client := &loomy.Client{HTTP: c.HTTP, ResolveURL: c.ResolveURL}
	snap, err := client.QueryPoints(ctx, session)
	if err != nil {
		return nil, nil, fmt.Errorf("loomy points: %w", err)
	}

	spent := 0.0
	if snap.HasDailyLimit {
		spent = snap.DailySpent
	}
	left := snap.TotalRemaining()
	limit := spent + left
	usedPct := 100.0
	if limit > 0 {
		usedPct = clampPercent((100.0 * spent) / limit)
	}
	status := StatusOK
	if left <= 0 {
		status = StatusExhausted
	}
	win := Window{
		ID:      "credits",
		Label:   "积分合计",
		UsedPct: usedPct,
		Status:  status,
	}
	if snap.HasDaily && (snap.DailyRemaining > 0 || left <= 0) && snap.ResetsAt != "" {
		win.ResetsAt = snap.ResetsAt
	}

	credits := &Credits{
		Balance: fmt.Sprintf("%.0f", left),
		UsedPct: usedPct,
		Used:    spent,
		Total:   limit,
		Free:    snap.HasDaily && snap.DailyRemaining > 0,
	}
	if snap.HasDaily && snap.DailyRemaining > 0 && snap.ResetsAt != "" {
		credits.RunsOutAt = snap.ResetsAt
	}
	return []Window{win}, credits, nil
}
