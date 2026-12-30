package atomcode

import (
	"fmt"
	"math"
	"regexp"
	"strings"
	"time"
)

var (
	tokenUnitRe = regexp.MustCompile(`(?i)token|词元`)
	callUnitRe  = regexp.MustCompile(`(?i)call|request|次`)
)

// QuotaFromStatus maps a status-v2 payload into a normalized QuotaSnapshot.
func QuotaFromStatus(status map[string]any, now time.Time) QuotaSnapshot {
	plan := PlanOf(status)
	usage, _ := status["current_usage"].(map[string]any)
	snap := QuotaSnapshot{
		Plan:      "CodingPlan",
		UpdatedAt: now.Unix(),
	}
	if plan != nil {
		if name, ok := plan["plan_name"].(string); ok && strings.TrimSpace(name) != "" {
			snap.Plan = strings.TrimSpace(name)
		}
		if exp := FormatAtomInstantISO(plan["expires_at"]); exp != "" {
			snap.ExpiresAt = exp
		}
	}

	seen := make(map[string]bool)
	addWin := func(w QuotaWindowSnapshot) {
		key := fmt.Sprintf("%s:%d", w.Unit, w.SpanSeconds)
		seen[key] = true
		snap.Windows = append(snap.Windows, w)
	}

	if rawList, ok := status["rate_limit_windows"].([]any); ok {
		for _, item := range rawList {
			raw, ok := item.(map[string]any)
			if !ok {
				continue
			}
			unit := detectUnit(raw)
			tokAmt, hasTokAmt := firstFloat(raw, "window_tokens_used", "tokens_used", "token_count_used", "tokens", "used_tokens")
			tokLim, hasTokLim := firstFloat(raw, "window_token_limit", "token_limit", "token_count_limit", "tokens_limit", "limit_tokens")
			tokPct, hasTokPct := firstFloat(raw, "token_usage_percent", "tokens_usage_percent")

			callAmt, hasCallAmt := firstFloat(raw, "calls_used", "requests_used", "request_count_used")
			callLim, hasCallLim := firstFloat(raw, "call_limit", "requests_limit", "request_count_limit")
			callPct, hasCallPct := firstFloat(raw, "call_usage_percent", "requests_usage_percent")

			hasCall := hasCallAmt || hasCallLim || hasCallPct
			hasTok := hasTokAmt || hasTokLim || hasTokPct
			isToken := unit == "tokens" || (unit == "" && !hasCall && hasTok)

			span, hours := spanAndHours(raw)
			resetsAt, resetSecs := resetFields(raw, usage)

			if isToken {
				used := tokPct
				if !hasTokPct && hasTokAmt && hasTokLim && tokLim > 0 {
					used = (tokAmt / tokLim) * 100
				}
				addWin(QuotaWindowSnapshot{
					Name:        fmt.Sprintf("%d小时 Token 额度", hours),
					Unit:        "tokens",
					SpanSeconds: span,
					UsedPct:     used,
					Amount:      tokAmt,
					Limit:       tokLim,
					ResetsAt:    resetsAt,
					ResetSecs:   resetSecs,
				})
			} else {
				used := callPct
				if !hasCallPct {
					if u, ok := toFloat(raw["usage_percent"]); ok {
						used = u
					} else if hasCallAmt && hasCallLim && callLim > 0 {
						used = (callAmt / callLim) * 100
					}
				}
				addWin(QuotaWindowSnapshot{
					Name:        fmt.Sprintf("%d小时额度", hours),
					Unit:        "calls",
					SpanSeconds: span,
					UsedPct:     used,
					Amount:      callAmt,
					Limit:       callLim,
					ResetsAt:    resetsAt,
					ResetSecs:   resetSecs,
				})
			}
		}
	}

	if usage != nil {
		curHours := 5
		if h, ok := toFloat(usage["window_hours"]); ok && h > 0 {
			curHours = int(math.Round(h))
		}
		curSpan := int64(curHours) * 3600
		resetsAt, resetSecs := resetFields(usage, nil)
		curUnit := detectUnit(usage)
		if curUnit == "tokens" {
			key := fmt.Sprintf("tokens:%d", curSpan)
			if !seen[key] {
				tokAmt, hasTokAmt := firstFloat(usage, "window_tokens_used", "tokens_used")
				tokLim, hasTokLim := firstFloat(usage, "window_token_limit", "token_limit")
				tokPct, hasTokPct := firstFloat(usage, "token_usage_percent")
				if !hasTokPct && hasTokAmt && hasTokLim && tokLim > 0 {
					tokPct = (tokAmt / tokLim) * 100
				}
				addWin(QuotaWindowSnapshot{
					Name:        fmt.Sprintf("%d小时 Token 额度", curHours),
					Unit:        "tokens",
					SpanSeconds: curSpan,
					UsedPct:     tokPct,
					Amount:      tokAmt,
					Limit:       tokLim,
					ResetsAt:    resetsAt,
					ResetSecs:   resetSecs,
				})
			}
		} else {
			key := fmt.Sprintf("calls:%d", curSpan)
			_, hasHours := toFloat(usage["window_hours"])
			pct, hasPct := toFloat(usage["usage_percent"])
			if !seen[key] && (hasPct || hasHours) {
				addWin(QuotaWindowSnapshot{
					Name:        fmt.Sprintf("%d小时额度", curHours),
					Unit:        "calls",
					SpanSeconds: curSpan,
					UsedPct:     pct,
					ResetsAt:    resetsAt,
					ResetSecs:   resetSecs,
				})
			}
		}
	}
	return snap
}

func firstFloat(m map[string]any, keys ...string) (float64, bool) {
	for _, k := range keys {
		if v, ok := toFloat(m[k]); ok {
			return v, true
		}
	}
	return 0, false
}

func detectUnit(m map[string]any) string {
	for _, k := range []string{"unit", "quota_unit", "limit_type", "resource"} {
		if s, ok := m[k].(string); ok {
			if tokenUnitRe.MatchString(s) {
				return "tokens"
			}
			if callUnitRe.MatchString(s) {
				return "calls"
			}
		}
	}
	return ""
}

func spanAndHours(m map[string]any) (int64, int) {
	var span int64
	if s, ok := toFloat(m["window_size_seconds"]); ok && s > 0 {
		span = int64(s)
	}
	var hours int
	if h, ok := toFloat(m["window_hours"]); ok && h > 0 {
		hours = int(math.Round(h))
	}
	if span == 0 {
		if hours == 0 {
			hours = 5
		}
		span = int64(hours) * 3600
	}
	if hours == 0 {
		hours = int(math.Max(1, math.Round(float64(span)/3600)))
	}
	return span, hours
}

func resetFields(raw, fallback map[string]any) (string, int64) {
	if s, ok := toFloat(raw["seconds_until_reset"]); ok && s >= 0 {
		return "", int64(s)
	}
	if exp := FormatAtomInstantISO(raw["reset_at"]); exp != "" {
		return exp, 0
	}
	if fallback != nil {
		if exp := FormatAtomInstantISO(fallback["reset_at"]); exp != "" {
			return exp, 0
		}
	}
	return "", 0
}
