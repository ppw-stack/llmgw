package quota

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/pw/llmgw/internal/atomcode"
)

type atomCodeWindowAgg struct {
	win    Window
	used   float64
	limit  float64
	pctSum float64
	count  int
	unit   string
	name   string
}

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
		aggs    []atomCodeWindowAgg
		aggIdx  = make(map[string]int)
		okCount int
		errs    []error
	)
	now := time.Now()
	for i, acct := range accounts {
		status, err := client.FetchStatus(ctx, acct.AccessToken)
		if err != nil {
			acctRef := acct.UID
			if acctRef == "" {
				acctRef = fmt.Sprintf("#%d", i+1)
			}
			errs = append(errs, fmt.Errorf("account %s: %w", acctRef, err))
			continue
		}
		okCount++
		snap := atomcode.QuotaFromStatus(status, now)
		for _, w := range snap.Windows {
			key := fmt.Sprintf("%s:%d", w.Unit, w.SpanSeconds)
			pct := clampPercent(w.UsedPct)
			if idx, ok := aggIdx[key]; ok {
				a := &aggs[idx]
				a.used += w.Amount
				a.limit += w.Limit
				a.pctSum += pct
				a.count++
				continue
			}
			winID := atomCodeWindowID(w.SpanSeconds)
			resetsAt := w.ResetsAt
			if resetsAt == "" && w.ResetSecs > 0 {
				resetsAt = now.Add(time.Duration(w.ResetSecs) * time.Second).UTC().Format(time.RFC3339)
			}
			aggIdx[key] = len(aggs)
			aggs = append(aggs, atomCodeWindowAgg{
				win: Window{
					ID:       winID,
					ResetsAt: resetsAt,
				},
				used:   w.Amount,
				limit:  w.Limit,
				pctSum: pct,
				count:  1,
				unit:   w.Unit,
				name:   w.Name,
			})
		}
	}
	if okCount == 0 {
		return nil, nil, fmt.Errorf("atomcode quota: %w", errors.Join(errs...))
	}
	if len(errs) > 0 {
		slog.Warn("atomcode quota partial account failure", "ok", okCount, "failed", len(errs), "err", errors.Join(errs...))
	}
	allWindows := make([]Window, 0, len(aggs))
	for _, a := range aggs {
		avg := clampPercent(a.pctSum / float64(a.count))
		st := StatusOK
		if avg >= 100 {
			st = StatusExhausted
		}
		a.win.UsedPct = avg
		a.win.Status = st
		a.win.Label = formatAtomCodeWindowLabel(a.name, a.used, a.limit, a.unit)
		allWindows = append(allWindows, a.win)
	}
	return allWindows, nil, nil
}

func atomCodeWindowID(spanSeconds int64) string {
	switch {
	case spanSeconds >= 28*24*3600:
		return WindowMonthly
	case spanSeconds >= 7*24*3600:
		return WindowWeekly
	case spanSeconds >= 24*3600:
		return WindowMonthly
	default:
		return Window5H
	}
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
