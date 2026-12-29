package quota

import (
	"context"
	"fmt"
	"net/url"
	"strings"

	"github.com/pw/llmgw/internal/minimaxcode"
)

// fetchMiniMaxCode reads the allowance windows and credits of a MiniMax Code
// account. The API key is the account's OAuth access token; the request goes
// to MiniMax Code's signed account API through the minimaxcode client.
func (c *Client) fetchMiniMaxCode(ctx context.Context, platformURL, apiKey string) ([]Window, *Credits, error) {
	site, err := siteFromPlatformURL(platformURL)
	if err != nil {
		return nil, nil, err
	}
	client := &minimaxcode.Client{HTTP: c.HTTP, ResolveURL: c.ResolveURL}

	identity, err := client.Identity(ctx, site, apiKey)
	if err != nil {
		return nil, nil, fmt.Errorf("minimax code identity: %w", err)
	}
	membership, err := client.Membership(ctx, site, apiKey, identity.RealUserID)
	if err != nil {
		return nil, nil, fmt.Errorf("minimax code membership: %w", err)
	}

	windows := []Window{}
	var planErr error
	hasPlan := membership.HasTokenPlan == nil || *membership.HasTokenPlan
	if hasPlan {
		plan, err := client.PlanWindows(ctx, site, apiKey, membership.OpGroupID)
		if err != nil {
			planErr = fmt.Errorf("minimax code plan windows: %w", err)
		} else {
			windows = make([]Window, 0, len(plan))
			for _, w := range plan {
				// Model-specific windows and unlimited entries are aside: they are not
				// part of the plan's own allowance that routing counts.
				if w.Aside {
					continue
				}
				window := Window{
					ID:      w.ID,
					Label:   w.Label,
					UsedPct: w.UsedPct,
					Status:  w.Status,
				}
				if w.ResetsAt != "" {
					window.ResetsAt = w.ResetsAt
				}
				windows = append(windows, window)
			}
		}
	}

	creditsInfo, err := client.Credits(ctx, site, apiKey, identity.RealUserID)
	if err != nil {
		if len(windows) > 0 {
			return windows, nil, nil
		}
		if planErr != nil {
			return nil, nil, planErr
		}
		return nil, nil, fmt.Errorf("minimax code credits: %w", err)
	}
	var credits *Credits
	if creditsInfo != nil {
		credits = &Credits{
			Balance:   creditsInfo.Balance,
			UsedPct:   creditsInfo.UsedPct,
			Used:      creditsInfo.Used,
			Total:     creditsInfo.Total,
			RunsOutAt: creditsInfo.RunsOutAt,
			Free:      creditsInfo.Free,
		}
	}
	// If the account has no active M Plan (Free tier) but does have credits,
	// return the credits instead of surfacing the M Plan rejection error.
	if len(windows) == 0 && credits == nil && planErr != nil {
		return nil, nil, planErr
	}
	return windows, credits, nil
}

// siteFromPlatformURL maps a preset quota URL (the M Plan console host) to the
// MiniMax Code site it belongs to.
func siteFromPlatformURL(raw string) (minimaxcode.Site, error) {
	u, err := url.Parse(raw)
	if err != nil {
		return minimaxcode.Site{}, fmt.Errorf("parse minimax code quota url: %w", err)
	}
	host := strings.ToLower(u.Host)
	id := ""
	switch {
	case strings.Contains(host, "minimaxi.com"):
		id = "minimax-code"
	case strings.Contains(host, "minimax.io"):
		id = "minimax-code-global"
	default:
		return minimaxcode.Site{}, fmt.Errorf("unknown minimax code platform host %q", u.Host)
	}
	site, ok := minimaxcode.SiteByID(id)
	if !ok {
		return minimaxcode.Site{}, fmt.Errorf("unknown minimax code site %q", id)
	}
	return site, nil
}
