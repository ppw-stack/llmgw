package minimaxcode

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// Identity is who the signed-in account is.
type Identity struct {
	RealUserID string
	Email      string
	Name       string
}

// Membership is the account's plan and credits summary.
type Membership struct {
	// HasTokenPlan is whether the account holds an M Plan / Token Plan.
	HasTokenPlan *bool
	// OpGroupID is the plan group id, sent as X-Group-Id on the plan endpoints.
	OpGroupID string
	// Tier is the token plan tier name when reported.
	Tier string
	// ExpiresAt is the subscription end, epoch milliseconds.
	ExpiresAt int64
	// Balance is the credits balance as the vendor reports it.
	Balance string
	// Unknown is true when the site does not expose a membership API.
	Unknown bool
}

// PlanWindow is one allowance window of the M Plan.
type PlanWindow struct {
	ID       string
	Label    string
	UsedPct  float64
	ResetsAt string
	Status   string
	Aside    bool
	Amount   *float64
	Limit    *float64
	Unit     string
}

// CreditsInfo is the account's credits as one window.
type CreditsInfo struct {
	Balance   string
	UsedPct   float64
	Used      float64
	Total     float64
	RunsOutAt string
	Free      bool
}

// Identity reads the account's user id, email and name.
func (c *Client) Identity(ctx context.Context, site Site, access string) (Identity, error) {
	var env struct {
		Data struct {
			UserInfo struct {
				RealUserID string `json:"realUserID"`
				UserEmail  string `json:"userEmail"`
				Email      string `json:"email"`
				Name       string `json:"name"`
			} `json:"userInfo"`
		} `json:"data"`
		UserInfo struct {
			RealUserID string `json:"realUserID"`
			UserEmail  string `json:"userEmail"`
			Email      string `json:"email"`
			Name       string `json:"name"`
		} `json:"userInfo"`
	}
	if err := c.do(ctx, site, "/v1/api/user/info", access, "", nil, nil, &env); err != nil {
		return Identity{}, err
	}
	u := env.Data.UserInfo
	if u.RealUserID == "" {
		u = env.UserInfo
	}
	if u.RealUserID == "" {
		return Identity{}, fmt.Errorf("account: no user id in the reply")
	}
	email := firstNonEmpty(u.UserEmail, u.Email)
	return Identity{RealUserID: u.RealUserID, Email: email, Name: u.Name}, nil
}

// Membership reads the account's plan and credits. It asks the workspace API
// first and falls back to the membership endpoint, mirroring the client.
func (c *Client) Membership(ctx context.Context, site Site, access, userID string) (Membership, error) {
	wsID, wsMembership, wsErr := c.workspace(ctx, site, access, userID)
	if wsErr != nil {
		// Neither workspace nor a direct membership answer: the international
		// site answers both with 404, so its plan is unknown, not Free.
		if isNotFound(wsErr) {
			if m, merr := c.membershipDirect(ctx, site, access, userID, nil); merr == nil {
				return m, nil
			} else if isNotFound(merr) {
				return Membership{Unknown: true}, nil
			} else {
				return Membership{}, merr
			}
		}
		return Membership{}, wsErr
	}
	m, err := c.membershipDirect(ctx, site, access, userID, &wsID)
	if err != nil {
		if isAccountRefused(err) {
			return Membership{}, err
		}
		if wsMembership.HasTokenPlan != nil || wsMembership.OpGroupID != "" {
			return wsMembership, nil
		}
		return Membership{}, err
	}
	merged := mergeMembership(wsMembership, m)
	return merged, nil
}

type workspaceEntry struct {
	WorkspaceID     json.Number `json:"workspace_id"`
	WorkspaceType   json.Number `json:"workspace_type"`
	HasTokenPlan    *bool       `json:"has_token_plan"`
	OpGroupID       string      `json:"op_group_id"`
	TokenPlanTier   string      `json:"token_plan_tier"`
	ExpiresAt       json.Number `json:"token_plan_expires_at"`
	OpCreditSummary struct {
		TotalRemainingAmount string `json:"total_remaining_amount"`
	} `json:"op_credit_summary"`
	OpCreditBalance json.Number `json:"opcredit_balance"`
}

func (c *Client) workspace(ctx context.Context, site Site, access, userID string) (int64, Membership, error) {
	var env struct {
		Workspaces []workspaceEntry `json:"workspaces"`
		Data       struct {
			Workspaces []workspaceEntry `json:"workspaces"`
		} `json:"data"`
	}
	if err := c.do(ctx, site, "/matrix/api/v1/user/get_user_extra_info", access, userID, nil, map[string]any{}, &env); err != nil {
		return 0, Membership{}, err
	}
	list := env.Workspaces
	if len(list) == 0 {
		list = env.Data.Workspaces
	}
	for _, w := range list {
		if w.WorkspaceType.String() != "0" {
			continue
		}
		id, err := w.WorkspaceID.Int64()
		if err != nil || id < 0 {
			continue
		}
		m := Membership{
			HasTokenPlan: w.HasTokenPlan,
			OpGroupID:    w.OpGroupID,
			Tier:         w.TokenPlanTier,
		}
		if m.Balance = w.OpCreditSummary.TotalRemainingAmount; m.Balance == "" {
			m.Balance = w.OpCreditBalance.String()
		}
		if v, err := w.ExpiresAt.Int64(); err == nil && v > 0 {
			m.ExpiresAt = v
		}
		return id, m, nil
	}
	return 0, Membership{}, fmt.Errorf("account: no workspace in the reply")
}

func (c *Client) membershipDirect(ctx context.Context, site Site, access, userID string, workspaceID *int64) (Membership, error) {
	body := map[string]any{}
	if workspaceID != nil {
		body["workspace_id"] = *workspaceID
	}
	var env struct {
		HasTokenPlan    *bool       `json:"has_token_plan"`
		OpGroupID       string      `json:"op_group_id"`
		TokenPlanTier   string      `json:"token_plan_tier"`
		ExpiresAt       json.Number `json:"token_plan_expires_at"`
		OpCreditSummary struct {
			TotalRemainingAmount string `json:"total_remaining_amount"`
		} `json:"op_credit_summary"`
		OpCreditBalance json.Number `json:"opcredit_balance"`
		Data            struct {
			HasTokenPlan    *bool       `json:"has_token_plan"`
			OpGroupID       string      `json:"op_group_id"`
			TokenPlanTier   string      `json:"token_plan_tier"`
			ExpiresAt       json.Number `json:"token_plan_expires_at"`
			OpCreditSummary struct {
				TotalRemainingAmount string `json:"total_remaining_amount"`
			} `json:"op_credit_summary"`
			OpCreditBalance json.Number `json:"opcredit_balance"`
		} `json:"data"`
	}
	if err := c.do(ctx, site, "/matrix/api/v1/commerce/get_membership_info", access, userID, nil, body, &env); err != nil {
		return Membership{}, err
	}
	m := membershipFrom(env.HasTokenPlan, env.OpGroupID, env.TokenPlanTier, env.ExpiresAt, env.OpCreditSummary.TotalRemainingAmount, env.OpCreditBalance)
	if m.Balance == "" {
		m.Balance = env.Data.OpCreditSummary.TotalRemainingAmount
	}
	if m.OpGroupID == "" {
		m.OpGroupID = env.Data.OpGroupID
	}
	if m.HasTokenPlan == nil {
		m.HasTokenPlan = env.Data.HasTokenPlan
	}
	if m.Tier == "" {
		m.Tier = env.Data.TokenPlanTier
	}
	if m.ExpiresAt == 0 {
		if v, err := env.Data.ExpiresAt.Int64(); err == nil {
			m.ExpiresAt = v
		}
	}
	return m, nil
}

func membershipFrom(has *bool, group, tier string, expires json.Number, balance string, opBalance json.Number) Membership {
	m := Membership{HasTokenPlan: has, OpGroupID: group, Tier: tier, Balance: balance}
	if m.Balance == "" {
		m.Balance = opBalance.String()
	}
	if v, err := expires.Int64(); err == nil && v > 0 {
		m.ExpiresAt = v
	}
	return m
}

func mergeMembership(a, b Membership) Membership {
	out := b
	if out.HasTokenPlan == nil {
		out.HasTokenPlan = a.HasTokenPlan
	}
	if out.OpGroupID == "" {
		out.OpGroupID = a.OpGroupID
	}
	if out.Tier == "" {
		out.Tier = a.Tier
	}
	if out.ExpiresAt == 0 {
		out.ExpiresAt = a.ExpiresAt
	}
	if out.Balance == "" {
		out.Balance = a.Balance
	}
	return out
}

// PlanWindows reads the M Plan allowance windows. It asks the console's
// remains_percent endpoint first and falls back to coding_plan/remains.
func (c *Client) PlanWindows(ctx context.Context, site Site, access, groupID string) ([]PlanWindow, error) {
	headersGroup := groupID
	if env, err := c.planQuota(ctx, site, access, headersGroup, site.Platform+"/backend/account/token_plan/remains_percent", 5*time.Second); err == nil && len(env) > 0 {
		return env, nil
	}
	env, err := c.planQuota(ctx, site, access, headersGroup, site.Platform+"/v1/api/openplatform/coding_plan/remains", 10*time.Second)
	if err != nil {
		return nil, err
	}
	return env, nil
}

// planQuota performs one plan quota GET and parses it into windows. The
// platform endpoints authenticate with the bearer token and an optional
// X-Group-Id header; they are not signed like the account API.
func (c *Client) planQuota(ctx context.Context, site Site, access, groupID, rawURL string, timeout time.Duration) ([]PlanWindow, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return nil, fmt.Errorf("build M Plan request: %w", err)
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Authorization", "Bearer "+access)
	if groupID != "" {
		req.Header.Set("X-Group-Id", groupID)
	}
	if c.ResolveURL != nil {
		u, err := url.Parse(c.ResolveURL(req.URL.String()))
		if err != nil {
			return nil, fmt.Errorf("parse M Plan request URL: %w", err)
		}
		req.URL = u
	}
	if timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, timeout)
		defer cancel()
		req = req.WithContext(ctx)
	}
	resp, err := c.httpClient().Do(req)
	if err != nil {
		return nil, fmt.Errorf("query M Plan: %w", err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return nil, fmt.Errorf("read M Plan response: %w", err)
	}
	if resp.StatusCode != http.StatusOK {
		return nil, &accountError{Status: resp.StatusCode, Detail: "M Plan: HTTP " + strconv.Itoa(resp.StatusCode)}
	}
	var parsed struct {
		ModelRemains []planModel `json:"model_remains"`
		BaseResp     struct {
			StatusCode int    `json:"status_code"`
			StatusMsg  string `json:"status_msg"`
		} `json:"base_resp"`
	}
	if err := json.Unmarshal(body, &parsed); err != nil {
		return nil, fmt.Errorf("decode M Plan response: %w", err)
	}
	if parsed.BaseResp.StatusCode != 0 {
		return nil, fmt.Errorf("M Plan rejected the key: %s", parsed.BaseResp.StatusMsg)
	}
	return planWindows(parsed.ModelRemains), nil
}

type planModel struct {
	ModelName                   string      `json:"model_name"`
	CurrentIntervalStatus       json.Number `json:"current_interval_status"`
	CurrentIntervalRemainingPct json.Number `json:"current_interval_remaining_percent"`
	CurrentIntervalUsedPct      json.Number `json:"current_interval_used_percent"`
	CurrentIntervalTotalPct     json.Number `json:"current_interval_total_percent"`
	CurrentIntervalUsedCount    json.Number `json:"current_interval_used_count"`
	CurrentIntervalTotalCount   json.Number `json:"current_interval_total_count"`
	CurrentIntervalStartTime    json.Number `json:"start_time"`
	CurrentIntervalEndTime      json.Number `json:"end_time"`
	CurrentWeeklyStatus         json.Number `json:"current_weekly_status"`
	CurrentWeeklyRemainingPct   json.Number `json:"current_weekly_remaining_percent"`
	CurrentWeeklyUsedPct        json.Number `json:"current_weekly_used_percent"`
	CurrentWeeklyTotalPct       json.Number `json:"current_weekly_total_percent"`
	CurrentWeeklyUsedCount      json.Number `json:"current_weekly_used_count"`
	CurrentWeeklyTotalCount     json.Number `json:"current_weekly_total_count"`
	WeeklyStartTime             json.Number `json:"weekly_start_time"`
	WeeklyEndTime               json.Number `json:"weekly_end_time"`
	WeeklyBoostPermille         json.Number `json:"weekly_boost_permille"`
}

// planWindows parses model_remains into allowance windows. It keeps the same
// rules as the client: the "general" group is the plan's own window, other
// groups are aside; status 2 is exhausted and status 3 is unlimited.
func planWindows(models []planModel) []PlanWindow {
	out := []PlanWindow{}
	for _, m := range models {
		name := strings.ToLower(strings.TrimSpace(m.ModelName))
		if name == "" {
			continue
		}
		general := name == "general"
		for _, spec := range []struct {
			id       string
			label    string
			status   json.Number
			left     json.Number
			used     json.Number
			total    json.Number
			usedCnt  json.Number
			totalCnt json.Number
			start    json.Number
			end      json.Number
			weekly   bool
		}{
			{"5h", "5 小时", m.CurrentIntervalStatus, m.CurrentIntervalRemainingPct, m.CurrentIntervalUsedPct, m.CurrentIntervalTotalPct, m.CurrentIntervalUsedCount, m.CurrentIntervalTotalCount, m.CurrentIntervalStartTime, m.CurrentIntervalEndTime, false},
			{"weekly", "每周", m.CurrentWeeklyStatus, m.CurrentWeeklyRemainingPct, m.CurrentWeeklyUsedPct, m.CurrentWeeklyTotalPct, m.CurrentWeeklyUsedCount, m.CurrentWeeklyTotalCount, m.WeeklyStartTime, m.WeeklyEndTime, true},
		} {
			id := spec.id
			label := spec.label
			status, _ := spec.status.Int64()
			left, _ := spec.left.Float64()
			usedPct, _ := spec.used.Float64()
			totalPct, _ := spec.total.Float64()
			usedCnt, _ := spec.usedCnt.Float64()
			totalCnt, _ := spec.totalCnt.Float64()
			end, _ := spec.end.Int64()
			if status == 3 {
				if general {
					out = append(out, PlanWindow{ID: id, Label: label, Status: "unlimited", Aside: true})
				}
				continue
			}
			// A window the vendor did not report (no remaining and no used
			// percentage) is skipped; a reported 0 remaining means 100% used.
			if status != 2 && spec.left == "" && spec.used == "" {
				continue
			}
			used := 100.0
			if status != 2 {
				if usedPct > 0 && totalPct > 0 {
					used = clampPct(usedPct / totalPct * 100)
				} else if left > 0 {
					used = clampPct(100 - left)
				}
			}
			if status == 2 {
				used = 100
			}
			w := PlanWindow{ID: id, Label: label, UsedPct: used, Status: "ok", Aside: !general}
			if status == 2 {
				w.Status = "exhausted"
			}
			if end > 0 {
				w.ResetsAt = time.UnixMilli(end).UTC().Format(time.RFC3339)
			}
			if totalCnt > 0 && usedCnt >= 0 && usedCnt <= totalCnt {
				w.Amount = &usedCnt
				w.Limit = &totalCnt
				if name == "video" {
					w.Unit = "videos"
				}
			} else if totalPct > 0 && totalPct != 100 {
				w.Limit = &totalPct
				v := used
				if status == 2 {
					v = totalPct
				} else if usedPct > 0 {
					v = usedPct
				} else {
					v = used * totalPct / 100
				}
				w.Amount = &v
				w.Unit = "%"
			}
			out = append(out, w)
		}
	}
	return out
}

// Credits reads the account's credits ledger and turns it into one window.
func (c *Client) Credits(ctx context.Context, site Site, access, userID string) (*CreditsInfo, error) {
	batches, err := c.ledgerBatches(ctx, site, access, userID)
	if err != nil {
		return nil, err
	}
	return creditsWindow(batches, time.Now()), nil
}

const (
	ledgerPageSize = 20
	ledgerMaxPages = 10
)

type ledgerBatch struct {
	CreditType      json.Number `json:"credit_type"`
	GrantedAmount   string      `json:"granted_amount"`
	RemainingAmount string      `json:"remaining_amount"`
	ExpireAtMS      json.Number `json:"expire_at_ms"`
}

func (c *Client) ledgerBatches(ctx context.Context, site Site, access, userID string) ([]ledgerBatch, error) {
	out := []ledgerBatch{}
	for page := 1; page <= ledgerMaxPages; page++ {
		q := url.Values{}
		q.Set("device_platform", "web")
		q.Set("is_desktop", "1")
		q.Set("desktop_version", "0.6.12")
		q.Set("page_number", strconv.Itoa(page))
		q.Set("page_size", strconv.Itoa(ledgerPageSize))
		q.Set("include_expired", "true")
		var env struct {
			Details    []ledgerBatch `json:"details"`
			TotalCount json.Number   `json:"total_count"`
			Data       struct {
				Details    []ledgerBatch `json:"details"`
				TotalCount json.Number   `json:"total_count"`
			} `json:"data"`
		}
		if err := c.do(ctx, site, "/minimax-cloud/api/v1/credit/details", access, userID, q, nil, &env); err != nil {
			return nil, err
		}
		details := env.Details
		total := 0
		if len(details) == 0 {
			details = env.Data.Details
			if v, err := env.Data.TotalCount.Int64(); err == nil {
				total = int(v)
			}
		} else if v, err := env.TotalCount.Int64(); err == nil {
			total = int(v)
		}
		if len(details) == 0 {
			break
		}
		out = append(out, details...)
		if total > 0 && len(out) >= total {
			return out, nil
		}
	}
	return out, nil
}

func creditsWindow(batches []ledgerBatch, now time.Time) *CreditsInfo {
	var total, left float64
	var soonest time.Time
	free := false
	for _, b := range batches {
		typeVal, _ := b.CreditType.Int64()
		if typeVal != 1 && typeVal != 2 {
			continue
		}
		granted, okG := amountOf(b.GrantedAmount)
		remaining, okR := amountOf(b.RemainingAmount)
		if remaining < 0 {
			remaining = 0
		}
		if !okG || !okR {
			return nil
		}
		expire, _ := b.ExpireAtMS.Int64()
		if expire <= now.UnixMilli() {
			continue
		}
		total += granted
		left += mathMin(remaining, granted)
		if typeVal == 2 && mathMin(remaining, granted) > 0 {
			free = true
		}
		if remaining > 0 && (soonest.IsZero() || time.UnixMilli(expire).Before(soonest)) {
			soonest = time.UnixMilli(expire)
		}
	}
	if total <= 0 {
		return nil
	}
	used := mathMax(0, total-left)
	info := &CreditsInfo{
		Balance: formatCredits(left),
		UsedPct: clampPct(used / total * 100),
		Used:    round2(used),
		Total:   round2(total),
		Free:    free,
	}
	if !soonest.IsZero() {
		info.RunsOutAt = soonest.UTC().Format(time.RFC3339)
	}
	return info
}

func amountOf(v string) (float64, bool) {
	s := strings.ReplaceAll(strings.TrimSpace(v), ",", "")
	if s == "" {
		return 0, false
	}
	f, err := strconv.ParseFloat(s, 64)
	if err != nil {
		return 0, false
	}
	return f, true
}

func formatCredits(n float64) string {
	if n == mathTrunc(n) {
		return strconv.FormatInt(int64(n), 10)
	}
	return strconv.FormatFloat(round2(n), 'f', 2, 64)
}

func clampPct(v float64) float64 {
	if v < 0 {
		return 0
	}
	if v > 100 {
		return 100
	}
	return v
}

func mathMin(a, b float64) float64 {
	if a < b {
		return a
	}
	return b
}

func mathMax(a, b float64) float64 {
	if a > b {
		return a
	}
	return b
}

func mathTrunc(n float64) float64 {
	t := float64(int64(n))
	if float64(int64(n)) == n {
		return t
	}
	return n
}

func round2(n float64) float64 {
	return float64(int64(n*100+0.5)) / 100
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if strings.TrimSpace(v) != "" {
			return v
		}
	}
	return ""
}

func isNotFound(err error) bool {
	var ae *accountError
	if errorsAs(err, &ae) {
		return ae.Status == 404
	}
	return false
}

func isAccountRefused(err error) bool {
	return IsAuthError(err)
}
