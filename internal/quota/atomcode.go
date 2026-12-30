package quota

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/pw/llmgw/internal/atomcode"
)

// fetchAtomCode reads CodingPlan status-v2 windows for an AtomCode account pool
// or single bearer token.
func (c *Client) fetchAtomCode(ctx context.Context, rawURL, apiKey string) ([]Window, *Credits, error) {
	trimmed := strings.TrimSpace(apiKey)
	var accounts []atomcode.Account
	if strings.HasPrefix(trimmed, "{") {
		pool, err := atomcode.DecodePool([]byte(trimmed))
		if err != nil {
			return nil, nil, fmt.Errorf("decode atomcode pool: %w", err)
		}
		accounts = pool.ActiveAccounts()
	} else if trimmed != "" {
		accounts = []atomcode.Account{{AccessToken: trimmed}}
	}
	if len(accounts) == 0 {
		return nil, nil, fmt.Errorf("no active atomcode account available")
	}

	baseURL := rawURL
	if c.ResolveURL != nil {
		baseURL = c.ResolveURL(rawURL)
	}
	if strings.TrimSpace(baseURL) == "" {
		baseURL = atomcode.CodingPlanAPIURL
	}
	client := &atomcode.Client{
		HTTP:             c.HTTP,
		CodingPlanAPIURL: baseURL,
	}

	var (
		allWindows []Window
		winUsed    []float64
		winLimit   []float64
		winUnit    []string
		winBase    []string
		okCount    int
		lastErr    error
	)
	now := time.Now()
	for _, acct := range accounts {
		status, err := client.FetchStatus(ctx, acct.AccessToken)
		if err != nil {
			lastErr = err
			continue
		}
		okCount++
		snap := atomcode.QuotaFromStatus(status, now)
		if len(allWindows) == 0 {
			for _, w := range snap.Windows {
				st := StatusOK
				if w.UsedPct >= 100 {
					st = StatusExhausted
				}
				winID := Window5H
				if w.SpanSeconds >= 24*3600 {
					winID = WindowMonthly
				} else if w.SpanSeconds >= 7*24*3600 {
					winID = WindowWeekly
				}
				resetsAt := w.ResetsAt
				if resetsAt == "" && w.ResetSecs > 0 {
					resetsAt = now.Add(time.Duration(w.ResetSecs) * time.Second).UTC().Format(time.RFC3339)
				}
				winUsed = append(winUsed, w.Amount)
				winLimit = append(winLimit, w.Limit)
				winUnit = append(winUnit, w.Unit)
				winBase = append(winBase, w.Name)
				allWindows = append(allWindows, Window{
					ID:       winID,
					Label:    formatAtomCodeWindowLabel(w.Name, w.Amount, w.Limit, w.Unit),
					UsedPct:  clampPercent(w.UsedPct),
					ResetsAt: resetsAt,
					Status:   st,
				})
			}
		} else {
			// Average percentage and sum usage/limit across active accounts.
			for i, w := range snap.Windows {
				if i < len(allWindows) {
					prev := allWindows[i].UsedPct * float64(okCount-1)
					avg := (prev + clampPercent(w.UsedPct)) / float64(okCount)
					allWindows[i].UsedPct = clampPercent(avg)
					winUsed[i] += w.Amount
					winLimit[i] += w.Limit
					allWindows[i].Label = formatAtomCodeWindowLabel(winBase[i], winUsed[i], winLimit[i], winUnit[i])
					if avg < 100 {
						allWindows[i].Status = StatusOK
					}
				}
			}
		}
	}
	if okCount == 0 {
		return nil, nil, fmt.Errorf("atomcode quota: %w", lastErr)
	}
	return allWindows, nil, nil
}

func formatAtomCodeWindowLabel(name string, used, limit float64, unit string) string {
	if limit <= 0 {
		return name
	}
	suffix := "次"
	if unit == "tokens" {
		suffix = "tokens"
	}
	return fmt.Sprintf("%s（%.0f / %.0f %s）", name, used, limit, suffix)
}
