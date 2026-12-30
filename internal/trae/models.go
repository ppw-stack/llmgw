package trae

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strings"
)

// HTTPError reports a non-2xx HTTP response from the Trae CN model catalog
// endpoints so callers can classify failures by status code instead of
// matching substrings in the error text.
type HTTPError struct {
	Status int
	Op     string
}

// Error formats the HTTP error as "<Op> HTTP <Status>" when Op is set,
// falling back to "trae HTTP <Status>" otherwise.
func (e *HTTPError) Error() string {
	if e.Op != "" {
		return fmt.Sprintf("%s HTTP %d", e.Op, e.Status)
	}
	return fmt.Sprintf("trae HTTP %d", e.Status)
}

// ModelInfo describes a model returned by Trae CN's detail param endpoint.
type ModelInfo struct {
	ID            string `json:"id"`
	Name          string `json:"name,omitempty"`
	Function      string `json:"function,omitempty"`
	ModelName     string `json:"model_name,omitempty"`
	ContextWindow int    `json:"context_window,omitempty"`
	MaxTokens     int    `json:"max_tokens,omitempty"`
	Multimodal    bool   `json:"multimodal,omitempty"`
	ClientKind    string `json:"client_kind,omitempty"` // "solo" or "ide"
}

// FetchModels fetches the live model catalog from Trae CN, combining SOLO
// (0.1.69) and IDE (3.4.30) lists and deduplicating by config_name.
// It falls back to per-function get_detail_param when batch returns empty.
func (c *Client) FetchModels(ctx context.Context, a AuthState) ([]ModelInfo, error) {
	soloModels, soloErr := c.fetchBatchModels(ctx, a, ClientVersion, ClientVersionCode, "solo")
	if len(soloModels) == 0 {
		soloModels, soloErr = c.fetchPerFunctionModels(ctx, a, ClientVersion, ClientVersionCode, "solo")
	}
	ideModels, ideErr := c.fetchBatchModels(ctx, a, IDEVersion, IDEVersionCode, "ide")

	byID := make(map[string]ModelInfo)
	order := make([]string, 0, len(soloModels)+len(ideModels))
	add := func(m ModelInfo) {
		if m.ID == "" {
			return
		}
		if _, exists := byID[m.ID]; exists {
			return
		}
		byID[m.ID] = m
		order = append(order, m.ID)
	}
	for _, m := range soloModels {
		add(m)
	}
	for _, m := range ideModels {
		add(m)
	}
	if len(order) == 0 {
		if soloErr != nil {
			return nil, fmt.Errorf("fetch trae models: %w", soloErr)
		}
		if ideErr != nil {
			return nil, fmt.Errorf("fetch trae models: %w", ideErr)
		}
		return nil, fmt.Errorf("trae returned an empty model list")
	}
	sort.Strings(order)
	out := make([]ModelInfo, 0, len(order))
	for _, id := range order {
		out = append(out, byID[id])
	}
	return out, nil
}

func (c *Client) fetchBatchModels(ctx context.Context, a AuthState, ver, code, clientKind string) ([]ModelInfo, error) {
	endpoint := strings.TrimRight(c.site().APIHost, "/") + BatchDetailParamPath
	body, err := json.Marshal(map[string]any{
		"functions":  ChatFunctions,
		"agent_type": "",
		"current_config_info": map[string]any{
			"config_name":     "",
			"is_custom_model": false,
		},
		"mode_type":                 0,
		"access_type":               0,
		"ab_force_vids":             "",
		"ab_autotest_advanced_mode": 0,
		"show_custom_model":         true,
	})
	if err != nil {
		return nil, fmt.Errorf("marshal batch_get_detail_param: %w", err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return nil, fmt.Errorf("create batch_get_detail_param request: %w", err)
	}
	setIDEHeaders(req, a, ver, code)

	resp, err := c.httpClient().Do(req)
	if err != nil {
		return nil, fmt.Errorf("batch_get_detail_param: %w", err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil {
		return nil, fmt.Errorf("read batch_get_detail_param: %w", err)
	}
	if resp.StatusCode == http.StatusUnauthorized {
		return nil, fmt.Errorf("batch_get_detail_param unauthorized (HTTP 401): %w", &HTTPError{Status: resp.StatusCode, Op: "batch_get_detail_param"})
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, &HTTPError{Status: resp.StatusCode, Op: "batch_get_detail_param"}
	}
	return parseBatchModels(raw, clientKind)
}

func (c *Client) fetchPerFunctionModels(ctx context.Context, a AuthState, ver, code, clientKind string) ([]ModelInfo, error) {
	endpoint := strings.TrimRight(c.site().APIHost, "/") + DetailParamPath
	var out []ModelInfo
	seen := make(map[string]bool)
	var lastErr error
	for _, fn := range ChatFunctions {
		body, err := json.Marshal(map[string]any{
			"function":            fn,
			"config_names":        nil,
			"need_prompt":         false,
			"current_config_info": nil,
			"poly_prompt":         true,
			"mode_type":           nil,
			"agent_type":          nil,
		})
		if err != nil {
			lastErr = fmt.Errorf("marshal get_detail_param for %s: %w", fn, err)
			continue
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
		if err != nil {
			lastErr = err
			continue
		}
		setIDEHeaders(req, a, ver, code)
		resp, err := c.httpClient().Do(req)
		if err != nil {
			lastErr = err
			continue
		}
		raw, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
		_ = resp.Body.Close()
		if err != nil {
			lastErr = fmt.Errorf("read get_detail_param for %s: %w", fn, err)
			continue
		}
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			lastErr = &HTTPError{Status: resp.StatusCode, Op: "get_detail_param"}
			continue
		}
		var env map[string]any
		if err := json.Unmarshal(raw, &env); err != nil {
			lastErr = fmt.Errorf("decode get_detail_param for %s: %w", fn, err)
			continue
		}
		list, _ := env["config_info_list"].([]any)
		if len(list) == 0 {
			if data := nestedMap(env, "data", "Data"); len(data) > 0 {
				list, _ = data["config_info_list"].([]any)
			}
		}
		for _, m := range parseModelConfigList(list, fn, clientKind, seen) {
			out = append(out, m)
		}
	}
	if len(out) == 0 && lastErr != nil {
		return nil, lastErr
	}
	return out, nil
}

func parseBatchModels(raw []byte, clientKind string) ([]ModelInfo, error) {
	var env map[string]any
	if err := json.Unmarshal(raw, &env); err != nil {
		return nil, fmt.Errorf("decode model list: %w", err)
	}
	groups, _ := env["function_configs"].([]any)
	if len(groups) == 0 {
		if data := nestedMap(env, "data", "Data"); len(data) > 0 {
			groups, _ = data["function_configs"].([]any)
		}
	}

	var out []ModelInfo
	seen := make(map[string]bool)
	if len(groups) > 0 {
		for _, g := range groups {
			gm, ok := g.(map[string]any)
			if !ok {
				continue
			}
			fn := firstString(gm, "function")
			if fn == "" {
				continue
			}
			list, _ := gm["config_info_list"].([]any)
			out = append(out, parseModelConfigList(list, fn, clientKind, seen)...)
		}
		return out, nil
	}

	// Legacy map-keyed fallback shape.
	data := nestedMap(env, "data", "Data")
	if len(data) == 0 {
		data = env
	}
	for _, fn := range ChatFunctions {
		fnVal, ok := data[fn]
		if !ok {
			continue
		}
		list := extractModelSlice(fnVal)
		out = append(out, parseModelConfigList(list, fn, clientKind, seen)...)
	}
	return out, nil
}

func parseModelConfigList(list []any, fn, clientKind string, seen map[string]bool) []ModelInfo {
	var out []ModelInfo
	for _, item := range list {
		m, ok := item.(map[string]any)
		if !ok {
			continue
		}
		// Skip personal custom models (3) and enterprise-only built-ins (2).
		if src, ok := asInt(m["config_source"]); ok && (src == 2 || src == 3) {
			continue
		}
		if status, ok := m["status"].(bool); ok && !status {
			continue
		}
		if usage := firstString(m, "usage"); usage != "" && usage != "chat_completion" {
			continue
		}
		if inv, ok := m["is_invisible_to_user"].(bool); ok && inv {
			continue
		}
		id := firstString(m, "config_name", "name")
		if id == "" || seen[id] {
			continue
		}
		seen[id] = true
		info := ModelInfo{
			ID:         id,
			Name:       firstString(m, "display_name", "name", "config_name"),
			Function:   fn,
			ClientKind: clientKind,
		}
		if mm, ok := m["multimodal"].(bool); ok {
			info.Multimodal = mm
		}
		if details, ok := m["model_detail_list"].([]any); ok {
			for _, d := range details {
				dm, ok := d.(map[string]any)
				if !ok {
					continue
				}
				if mn := firstString(dm, "model_name"); mn != "" && (info.ModelName == "" || strings.Contains(mn, "__dev")) {
					info.ModelName = mn
				}
				if mt, ok := asInt(dm["max_tokens"]); ok && mt > info.MaxTokens {
					info.MaxTokens = mt
				}
			}
		}
		if cw := nestedMap(m, "context_window_tokens"); len(cw) > 0 {
			if dev, ok := asInt(cw["dev"]); ok && dev > 0 {
				info.ContextWindow = dev
			}
		}
		out = append(out, info)
	}
	return out
}

func extractModelSlice(v any) []any {
	if arr, ok := v.([]any); ok {
		return arr
	}
	if m, ok := v.(map[string]any); ok {
		for _, k := range []string{"config_info_list", "model_config_list", "detail_list", "list", "models"} {
			if arr, ok := m[k].([]any); ok {
				return arr
			}
		}
	}
	return nil
}

func asInt(v any) (int, bool) {
	switch n := v.(type) {
	case float64:
		return int(n), true
	case int:
		return n, true
	case int64:
		return int(n), true
	default:
		return 0, false
	}
}
