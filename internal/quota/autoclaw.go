package quota

import (
	"context"
	"fmt"
	"time"

	"github.com/pw/llmgw/internal/autoclaw"
)

// fetchAutoClawCN reads the credit balance and soonest expiring batch of an
// AutoClaw CN account using its access token.
func (c *Client) fetchAutoClawCN(ctx context.Context, accessToken string) ([]Window, *Credits, error) {
	client := &autoclaw.Client{HTTP: c.HTTP, ResolveURL: c.ResolveURL}
	snap, err := client.QueryWallets(ctx, accessToken)
	if err != nil {
		return nil, nil, fmt.Errorf("autoclaw wallets: %w", err)
	}
	status := StatusOK
	usedPct := 0.0
	if snap.TotalBalance <= 0 {
		status = StatusExhausted
		usedPct = 100.0
	}
	win := Window{
		ID:      "credits",
		Label:   "积分余额",
		UsedPct: usedPct,
		Status:  status,
	}
	credits := &Credits{
		Balance: fmt.Sprintf("%.0f", snap.TotalBalance),
		UsedPct: usedPct,
	}
	// QueryExpiring is optional enrichment; ignore errors so a flaky expiry
	// endpoint does not hide the primary wallet balance.
	if exp, err := client.QueryExpiring(ctx, accessToken); err == nil && exp != nil && exp.Amount > 0 {
		runsOut := exp.ExpiresAt.UTC().Format(time.RFC3339)
		win.ResetsAt = runsOut
		credits.RunsOutAt = runsOut
	}
	return []Window{win}, credits, nil
}
