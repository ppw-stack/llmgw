package quota

import (
	"context"
	"fmt"
	"math"
	"strings"

	"github.com/pw/llmgw/internal/trae"
)

// fetchTrae reads the credits packs of a Trae CN account or multi-account pool.
// apiKey may be a JSON AccountPool, a legacy single AuthState, or a raw JWT.
func (c *Client) fetchTrae(ctx context.Context, rawURL, apiKey string) ([]Window, *Credits, error) {
	trimmed := strings.TrimSpace(apiKey)
	var accounts []trae.AuthState
	if strings.HasPrefix(trimmed, "{") {
		pool, err := trae.DecodePool([]byte(trimmed))
		if err != nil {
			return nil, nil, fmt.Errorf("decode trae pool: %w", err)
		}
		for _, a := range pool.Accounts {
			if a.AccessToken != "" && a.Status != "expired" {
				accounts = append(accounts, a)
			}
		}
	} else if trimmed != "" {
		accounts = []trae.AuthState{{AccessToken: trimmed}}
	}
	if len(accounts) == 0 {
		return nil, nil, fmt.Errorf("no active trae account available")
	}

	site := trae.DefaultSite()
	if c.ResolveURL != nil {
		resolved := c.ResolveURL(rawURL)
		if idx := strings.Index(resolved, trae.CreditsUsagePath); idx > 0 {
			site.AuthHost = resolved[:idx]
		}
	}
	client := &trae.Client{HTTP: c.HTTP, Site: site}

	var (
		totalLimit, totalUsed, totalRem float64
		anyUnlimited, anyFree           bool
		soonestReset                    string
		successCount                    int
		lastErr                         error
	)
	for _, auth := range accounts {
		info, err := client.FetchCredits(ctx, auth)
		if err != nil {
			lastErr = err
			continue
		}
		successCount++
		if info.Unlimited {
			anyUnlimited = true
		} else {
			totalLimit += info.Limit
			totalRem += info.Remaining
		}
		totalUsed += info.Used
		if info.Free {
			anyFree = true
		}
		if info.ResetsAt != "" && (soonestReset == "" || info.ResetsAt < soonestReset) {
			soonestReset = info.ResetsAt
		}
	}
	if successCount == 0 {
		return nil, nil, fmt.Errorf("trae credits: %w", lastErr)
	}

	var usedPct float64
	if !anyUnlimited && totalLimit > 0 {
		usedPct = (totalUsed / totalLimit) * 100
		if usedPct < 0 {
			usedPct = 0
		} else if usedPct > 100 {
			usedPct = 100
		}
	}
	status := StatusOK
	if !anyUnlimited && totalLimit > 0 && totalRem <= 0 {
		status = StatusExhausted
	}
	windows := []Window{
		{
			ID:       WindowMonthly,
			Label:    "积分额度",
			UsedPct:  usedPct,
			ResetsAt: soonestReset,
			Status:   status,
		},
	}
	roundedUsed := roundTwoDecimals(totalUsed)
	roundedLimit := roundTwoDecimals(totalLimit)
	balance := "∞"
	if !anyUnlimited {
		balance = fmt.Sprintf("%.0f", totalRem)
	}
	credits := &Credits{
		Balance:   balance,
		UsedPct:   usedPct,
		Used:      roundedUsed,
		Total:     roundedLimit,
		RunsOutAt: soonestReset,
		Free:      anyFree,
	}
	return windows, credits, nil
}

func roundTwoDecimals(v float64) float64 {
	r := math.Round(v*100) / 100
	if r == 0 {
		return 0
	}
	return r
}
