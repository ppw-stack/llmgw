package trae

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

// CreditsInfo summarizes a Trae CN account's credits packs.
type CreditsInfo struct {
	Limit     float64
	Used      float64
	Remaining float64
	UsedPct   float64
	Unlimited bool
	Free      bool
	ResetsAt  string
	Outlasts  float64
}

// creditsFetchTimeout bounds the FetchCredits HTTP call so the request never
// hangs when the caller's context carries no deadline.
const creditsFetchTimeout = 10 * time.Second

// FetchCredits reads /trae/api/v2/pay/ide_user_ent_usage for a Trae CN account.
func (c *Client) FetchCredits(ctx context.Context, a AuthState) (*CreditsInfo, error) {
	endpoint := strings.TrimRight(c.site().AuthHost, "/") + CreditsUsagePath
	body := []byte(`{"require_usage":true,"req_source":0}`)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return nil, fmt.Errorf("create credits request: %w", err)
	}
	setIDEHeaders(req, a, ClientVersion, ClientVersionCode)

	callCtx, cancel := context.WithTimeout(ctx, creditsFetchTimeout)
	defer cancel()
	req = req.WithContext(callCtx)
	resp, err := c.httpClient().Do(req)
	if err != nil {
		return nil, fmt.Errorf("fetch trae credits: %w", err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 2<<20))
	if err != nil {
		return nil, fmt.Errorf("read trae credits: %w", err)
	}
	if resp.StatusCode == http.StatusUnauthorized {
		return nil, fmt.Errorf("trae credits unauthorized (HTTP 401)")
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("trae credits HTTP %d", resp.StatusCode)
	}
	return ParseCreditsResponse(raw, time.Now())
}

// ParseCreditsResponse parses the JSON body of /trae/api/v2/pay/ide_user_ent_usage.
func ParseCreditsResponse(raw []byte, now time.Time) (*CreditsInfo, error) {
	var env struct {
		Code                   int    `json:"code"`
		Message                string `json:"message"`
		UserEntitlementPackLst []struct {
			EndTime             any `json:"end_time"`
			EntitlementBaseInfo struct {
				ProductType  *int `json:"product_type"`
				ChargeAmount *int `json:"charge_amount"`
				EndTime      any  `json:"end_time"`
				ExpireTime   any  `json:"expire_time"`
				Quota        struct {
					CreditsLimit *float64 `json:"credits_limit"`
				} `json:"quota"`
			} `json:"entitlement_base_info"`
			Usage struct {
				CreditsAmount float64 `json:"credits_amount"`
			} `json:"usage"`
		} `json:"user_entitlement_pack_list"`
	}
	if err := json.Unmarshal(raw, &env); err != nil {
		return nil, fmt.Errorf("decode trae credits: %w", err)
	}
	if env.Code != 0 {
		if env.Message != "" {
			return nil, fmt.Errorf("trae credits code %d: %s", env.Code, env.Message)
		}
		return nil, fmt.Errorf("trae credits code %d", env.Code)
	}

	paidTypes := map[int]bool{100: true, 6: true, 4: true, 1: true, 8: true}
	var limit, used, dated, lapsing float64
	var unlimited, free, live bool
	var soonest time.Time

	for _, p := range env.UserEntitlementPackLst {
		bi := p.EntitlementBaseInfo
		if bi.Quota.CreditsLimit == nil {
			continue
		}
		l := *bi.Quota.CreditsLimit
		u := p.Usage.CreditsAmount
		if l == -1 {
			unlimited = true
		} else if l >= 0 {
			limit += l
		}
		if u > 0 {
			used += u
		}
		end := parseTimeUnix(bi.EndTime)
		if end == 0 {
			end = parseTimeUnix(bi.ExpireTime)
		}
		if end == 0 {
			end = parseTimeUnix(p.EndTime)
		}
		hasLeft := l == -1 || (l > 0 && u < l)
		endT := time.Unix(end, 0)
		if hasLeft && (end == 0 || endT.After(now)) {
			live = true
		}
		if !hasLeft || !endT.After(now) {
			continue
		}
		if l > 0 && bi.ChargeAmount != nil && *bi.ChargeAmount == 0 {
			if bi.ProductType == nil || !paidTypes[*bi.ProductType] {
				free = true
			}
		}
		rest := 0.0
		if l > 0 && l > u {
			rest = l - u
		}
		dated += rest
		if soonest.IsZero() || endT.Before(soonest) {
			soonest = endT
			lapsing = rest
		} else if endT.Equal(soonest) {
			lapsing += rest
		}
	}

	info := &CreditsInfo{
		Limit:     limit,
		Used:      used,
		Unlimited: unlimited,
		Free:      free,
	}
	if !unlimited && limit > 0 {
		rem := limit - used
		if rem < 0 {
			rem = 0
		}
		info.Remaining = rem
		pct := (used / limit) * 100
		if pct < 0 {
			pct = 0
		} else if pct > 100 {
			pct = 100
		}
		info.UsedPct = pct
	}
	if out := dated - lapsing; out > 0 {
		if !unlimited && out > info.Remaining {
			out = info.Remaining
		}
		info.Outlasts = out
	}
	if !soonest.IsZero() {
		info.ResetsAt = soonest.UTC().Format(time.RFC3339)
	} else if len(env.UserEntitlementPackLst) > 0 && !live {
		// Next 00:00 Beijing time when daily check-in can grant credits again.
		loc := time.FixedZone("CST", 8*3600)
		cnNow := now.In(loc)
		nextDay := time.Date(cnNow.Year(), cnNow.Month(), cnNow.Day()+1, 0, 0, 0, 0, loc)
		info.ResetsAt = nextDay.UTC().Format(time.RFC3339)
	}
	return info, nil
}
