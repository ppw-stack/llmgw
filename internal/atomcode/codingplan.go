package atomcode

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"
)

var (
	credentialRe  = regexp.MustCompile(`(?i)(?:access|refresh|oauth|bearer|session)[\s_-]*token|token[\s_-]*(?:is[\s_-]*)?(?:expired|invalid|revoked)|(?:invalid|expired|revoked)[\s_-]*token|unauthori[sz]ed|unauthenticated|authentication|credential|sign[\s-]*in|log[\s-]*in|login|令牌|凭证|会话|登录|重新认证`)
	entitlementRe = regexp.MustCompile(`(?i)quota|rate[\s_-]*limit|usage[\s_-]*limit|limit[\s_-]*reached|too many requests|balance|credit|billing|subscription|entitlement|coding[\s_-]*plan|plan[\s_-]*(?:expired|unavailable|required)|no tier|not eligible|ineligible|余额|额度|套餐|名额|限额|限流|订阅|权益|档位|领取`)
	beijingLoc    = time.FixedZone("Asia/Shanghai", 8*3600)
)

// IsCredentialError returns true for 401 or 403 responses whose message
// explicitly refers to an invalid/expired token or session.
func IsCredentialError(status int, message string) bool {
	if status == http.StatusUnauthorized {
		return true
	}
	if status == http.StatusForbidden {
		if credentialRe.MatchString(message) {
			return true
		}
		if entitlementRe.MatchString(message) {
			return false
		}
	}
	return false
}

// PlanOf returns the plan object inside a status-v2 payload.
func PlanOf(status map[string]any) map[string]any {
	if status == nil {
		return nil
	}
	if p, ok := status["codingplan_free"].(map[string]any); ok {
		return p
	}
	if p, ok := status["plan"].(map[string]any); ok {
		return p
	}
	return nil
}

// PlanTier maps a plan name into the plan_type parameter expected by models-v2.
func PlanTier(planName string) string {
	lower := strings.ToLower(planName)
	if strings.Contains(lower, "max") {
		return "Max"
	}
	if strings.Contains(lower, "pro") {
		return "Pro"
	}
	return "Lite"
}

// PlanNeedsClaim reports whether the account should (re-)claim a CodingPlan.
func PlanNeedsClaim(status map[string]any, now time.Time) bool {
	plan := PlanOf(status)
	if plan == nil {
		return true
	}
	name, _ := plan["plan_name"].(string)
	if strings.TrimSpace(name) == "" {
		return true
	}
	if rem, ok := toFloat(plan["remaining_days"]); ok && rem <= 0 {
		return true
	}
	if expMs := parseAtomInstant(plan["expires_at"]); expMs > 0 {
		if now.After(time.UnixMilli(expMs).Add(24 * time.Hour)) {
			return true
		}
	}
	return false
}

func (c *Client) codingPlanGet(ctx context.Context, path, token string) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.codingPlanBase()+"/"+strings.TrimLeft(path, "/"), nil)
	if err != nil {
		return nil, fmt.Errorf("build coding plan request: %w", err)
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("User-Agent", UserAgent(c.version()))

	resp, err := c.httpClient().Do(req)
	if err != nil {
		return nil, fmt.Errorf("coding plan request: %w", err)
	}
	defer resp.Body.Close()
	data, err := readCapped(resp.Body, MaxMetadataBytes)
	if err != nil {
		return nil, fmt.Errorf("read coding plan response: %w", err)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		msg := extractUpstreamMessage(ctx, http.MethodGet, req.URL.Path, data, token)
		return nil, &HTTPError{
			Status:  resp.StatusCode,
			Message: msg,
			Expired: IsCredentialError(resp.StatusCode, msg),
		}
	}
	return data, nil
}

// FetchStatus reads GET /coding-plan/status-v2.
func (c *Client) FetchStatus(ctx context.Context, accessToken string) (map[string]any, error) {
	data, err := c.codingPlanGet(ctx, "coding-plan/status-v2", accessToken)
	if err != nil {
		return nil, err
	}
	var out map[string]any
	if err := json.Unmarshal(data, &out); err != nil {
		return nil, fmt.Errorf("decode coding plan status: %w", err)
	}
	return out, nil
}

// ModelRow is a normalized model returned by models-v2.
type ModelRow struct {
	ID      string   `json:"id"`
	Key     string   `json:"key"`
	Context int      `json:"context"`
	Output  int      `json:"output"`
	Levels  []string `json:"levels,omitempty"`
	Vision  bool     `json:"vision"`
}

// FetchModels reads GET /coding-plan/models-v2?plan_type=<tier> and filters out
// unavailable or deprecated models.
func (c *Client) FetchModels(ctx context.Context, accessToken, tier string) ([]ModelRow, error) {
	if tier == "" {
		tier = "Lite"
	}
	data, err := c.codingPlanGet(ctx, "coding-plan/models-v2?plan_type="+url.QueryEscape(tier), accessToken)
	if err != nil {
		return nil, err
	}
	var rows []map[string]any
	if err := json.Unmarshal(data, &rows); err != nil {
		return nil, fmt.Errorf("decode coding plan models: %w", err)
	}
	out := make([]ModelRow, 0, len(rows))
	for _, r := range rows {
		id, _ := r["display_model_name"].(string)
		id = strings.TrimSpace(id)
		if id == "" {
			continue
		}
		if avail, ok := r["plan_available"].(bool); ok && !avail {
			continue
		}
		if st, _ := r["status"].(string); st == "deprecated" {
			continue
		}
		ctxWin := 64000
		if v, ok := toFloat(r["context_window"]); ok && v > 0 {
			ctxWin = int(v)
		}
		maxOut := 32768
		for _, k := range []string{"max_output_tokens", "max_completion_tokens", "output_token_limit"} {
			if v, ok := toFloat(r[k]); ok && v > 0 {
				maxOut = int(v)
				break
			}
		}
		var levels []string
		if rawLevels, ok := r["reasoning_effort_levels"].([]any); ok {
			for _, lv := range rawLevels {
				if s, ok := lv.(string); ok && strings.TrimSpace(s) != "" {
					levels = append(levels, strings.TrimSpace(s))
				}
			}
		}
		vision, _ := r["supports_vision"].(bool)
		out = append(out, ModelRow{
			ID:      id,
			Key:     id,
			Context: ctxWin,
			Output:  maxOut,
			Levels:  levels,
			Vision:  vision,
		})
	}
	return out, nil
}

// ClaimResult summarizes one CodingPlan claim-v2 cascade (Max -> Pro -> Lite).
type ClaimResult struct {
	Claimed   bool   `json:"claimed"`
	Duplicate bool   `json:"duplicate"`
	Tier      string `json:"tier,omitempty"`
	PlanName  string `json:"plan_name,omitempty"`
	Message   string `json:"message,omitempty"`
}

// ClaimCodingPlan attempts to claim CodingPlan in official Max -> Pro -> Lite
// order. It stops on success, duplicate, or any non-entitlement failure.
func (c *Client) ClaimCodingPlan(ctx context.Context, accessToken string) (ClaimResult, error) {
	lastMessage := "no Coding Plan tier is currently available"
	for _, tier := range []string{"Max", "Pro", "Lite"} {
		payload, err := json.Marshal(map[string]string{"plan_type": tier})
		if err != nil {
			return ClaimResult{}, fmt.Errorf("marshal claim body: %w", err)
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.codingPlanBase()+"/coding-plan/claim-v2", bytes.NewReader(payload))
		if err != nil {
			return ClaimResult{}, fmt.Errorf("build claim request: %w", err)
		}
		req.Header.Set("Accept", "application/json")
		req.Header.Set("Authorization", "Bearer "+accessToken)
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("User-Agent", UserAgent(c.version()))

		resp, err := c.httpClient().Do(req)
		if err != nil {
			return ClaimResult{}, fmt.Errorf("claim coding plan request: %w", err)
		}
		raw, readErr := readCapped(resp.Body, MaxMetadataBytes)
		_ = resp.Body.Close()
		if readErr != nil {
			return ClaimResult{}, fmt.Errorf("read claim coding plan response: %w", readErr)
		}

		var body map[string]any
		if err := json.Unmarshal(raw, &body); err != nil {
			return ClaimResult{}, fmt.Errorf("decode claim response: %w", err)
		}
		okStatus := resp.StatusCode >= 200 && resp.StatusCode < 300
		success, _ := body["success"].(bool)
		duplicate, _ := body["duplicate"].(bool)
		msg := extractUpstreamMessage(ctx, http.MethodPost, req.URL.Path, raw, accessToken)
		if msg == "" && !(okStatus && (success || duplicate)) {
			msg = fmt.Sprintf("HTTP %d", resp.StatusCode)
		}

		if okStatus && (success || duplicate) {
			resTier, _ := body["plan_type"].(string)
			if strings.TrimSpace(resTier) == "" {
				resTier = tier
			}
			planName, _ := body["plan_name"].(string)
			return ClaimResult{
				Claimed:   true,
				Duplicate: duplicate,
				Tier:      resTier,
				PlanName:  planName,
				Message:   msg,
			}, nil
		}

		if resp.StatusCode != 400 && resp.StatusCode != 404 && resp.StatusCode != 409 && resp.StatusCode != 422 {
			return ClaimResult{}, &HTTPError{
				Status:  resp.StatusCode,
				Message: msg,
				Expired: IsCredentialError(resp.StatusCode, msg),
			}
		}
		if msg != "" {
			lastMessage = msg
		}
	}
	return ClaimResult{Claimed: false, Message: lastMessage}, nil
}

// toFloat converts JSON numbers or numeric strings into float64.
func toFloat(v any) (float64, bool) {
	switch n := v.(type) {
	case float64:
		return n, true
	case int:
		return float64(n), true
	case int64:
		return float64(n), true
	case json.Number:
		f, err := n.Float64()
		return f, err == nil
	case string:
		s := strings.TrimSpace(n)
		if s == "" {
			return 0, false
		}
		f, err := strconv.ParseFloat(s, 64)
		return f, err == nil
	default:
		return 0, false
	}
}

// parseAtomInstant parses AtomGit timestamps (treating unzoned dates/times as Beijing time).
func parseAtomInstant(v any) int64 {
	if f, ok := toFloat(v); ok {
		if f < 1e12 {
			return int64(f * 1000)
		}
		return int64(f)
	}
	raw, ok := v.(string)
	if !ok {
		return 0
	}
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return 0
	}
	if len(raw) == 10 && raw[4] == '-' && raw[7] == '-' {
		if t, err := time.ParseInLocation("2006-01-02", raw, beijingLoc); err == nil {
			return t.Add(24*time.Hour - time.Millisecond).UnixMilli()
		}
	}
	local := strings.Replace(raw, " ", "T", 1)
	if t, err := time.Parse(time.RFC3339Nano, local); err == nil {
		return t.UnixMilli()
	}
	if t, err := time.Parse(time.RFC3339, local); err == nil {
		return t.UnixMilli()
	}
	if t, err := time.ParseInLocation("2006-01-02T15:04:05", local, beijingLoc); err == nil {
		return t.UnixMilli()
	}
	return 0
}

// FormatAtomInstantISO formats an upstream timestamp as RFC3339 UTC string.
func FormatAtomInstantISO(v any) string {
	ms := parseAtomInstant(v)
	if ms <= 0 {
		return ""
	}
	return time.UnixMilli(ms).UTC().Format(time.RFC3339)
}
