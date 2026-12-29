package loomy

import (
	"encoding/json"
	"fmt"
	"net/http"
	"regexp"
	"strings"
)

// BodyCapBytes is Loomy's effective request-body limit (~3 MiB minus safety
// headroom). Requests above this size that fail with Loomy's generic 400
// message are rewritten to HTTP 413 so the router/client can compact or fail over.
const BodyCapBytes = 3*1024*1024 - 4096

// MaxBusinessRefusalBytes bounds how large a JSON 200 body we inspect for a
// business-code refusal envelope.
const MaxBusinessRefusalBytes = 64 << 10

var (
	oldDeepSeekTagRe = regexp.MustCompile(`^deepseek-v4-flash(?:-0731)?$`)
	capSaidRe        = regexp.MustCompile(`请求有误，请重试|若多次出现请更新应用版本`)
	tooLongSaidRe    = regexp.MustCompile(`内容太长(了)?|内容过长`)
	rateSuffixRe     = regexp.MustCompile(`^x\d+(?:\.\d+)?$`)
)

// PrefersTagFormat reports whether model expects legacy <image_base64> tags
// instead of OpenAI image_url parts. Only deepseek-v4-flash and
// deepseek-v4-flash-0731 use this format; V4.1 and 1017 expect image_url.
func PrefersTagFormat(model string) bool {
	m := strings.ToLower(strings.TrimSpace(model))
	if idx := strings.LastIndex(m, "/"); idx >= 0 {
		m = m[idx+1:]
	}
	return oldDeepSeekTagRe.MatchString(m)
}

func foldLevel(raw string) (string, bool) {
	switch raw {
	case "minimal", "low":
		return "low", true
	case "medium":
		return "medium", true
	case "high", "max":
		return "high", true
	default:
		return "", false
	}
}

// AdaptChatBody applies Loomy's chat payload adaptations (reasoning effort
// folding and legacy DeepSeek data-URI image tagging). If nothing changes, the
// original slice is returned untouched.
func AdaptChatBody(body []byte) []byte {
	var payload map[string]any
	if err := json.Unmarshal(body, &payload); err != nil {
		return body
	}
	changed := false

	if raw, ok := payload["reasoning_effort"].(string); ok {
		if folded, keep := foldLevel(raw); keep {
			if folded != raw {
				payload["reasoning_effort"] = folded
				changed = true
			}
		} else {
			delete(payload, "reasoning_effort")
			changed = true
		}
	}
	if reasoning, ok := payload["reasoning"].(map[string]any); ok {
		if raw, ok := reasoning["effort"].(string); ok {
			if folded, keep := foldLevel(raw); keep {
				if folded != raw {
					reasoning["effort"] = folded
					changed = true
				}
			} else {
				delete(reasoning, "effort")
				changed = true
			}
		}
	}

	model, _ := payload["model"].(string)
	if PrefersTagFormat(model) && rewriteImagesToTags(payload) {
		changed = true
	}

	if !changed {
		return body
	}
	out, err := json.Marshal(payload)
	if err != nil {
		return body
	}
	return out
}

func toImageTag(part map[string]any) (string, bool) {
	kind, _ := part["type"].(string)
	kind = strings.ToLower(strings.TrimSpace(kind))
	if kind != "image_url" && kind != "input_image" {
		return "", false
	}
	var imgURL string
	switch v := part["image_url"].(type) {
	case string:
		imgURL = v
	case map[string]any:
		imgURL, _ = v["url"].(string)
	}
	if !strings.HasPrefix(imgURL, "data:") {
		return "", false
	}
	return "<image_base64>" + imgURL + "</image_base64>", true
}

func rewriteImagesToTags(payload map[string]any) bool {
	messages, ok := payload["messages"].([]any)
	if !ok {
		return false
	}
	changed := false
	for _, rawMsg := range messages {
		msg, ok := rawMsg.(map[string]any)
		if !ok {
			continue
		}
		content, ok := msg["content"].([]any)
		if !ok {
			continue
		}
		for i := len(content) - 1; i >= 0; i-- {
			part, ok := content[i].(map[string]any)
			if !ok {
				continue
			}
			tag, ok := toImageTag(part)
			if !ok {
				continue
			}
			// Remove the image part.
			content = append(content[:i], content[i+1:]...)
			if i > 0 {
				if prev, ok := content[i-1].(map[string]any); ok {
					if pt, _ := prev["type"].(string); pt == "text" {
						txt, _ := prev["text"].(string)
						prev["text"] = txt + "\n" + tag
						changed = true
						continue
					}
				}
			}
			if i < len(content) {
				if cur, ok := content[i].(map[string]any); ok {
					if ct, _ := cur["type"].(string); ct == "text" {
						txt, _ := cur["text"].(string)
						cur["text"] = tag + "\n" + txt
						changed = true
						continue
					}
				}
			}
			tagPart := map[string]any{"type": "text", "text": tag}
			content = append(content, nil)
			copy(content[i+1:], content[i:])
			content[i] = tagPart
			changed = true
		}
		msg["content"] = content
	}
	return changed
}

// RefusalAction describes how the transport should handle a Loomy gateway
// response that is actually an error envelope.
type RefusalAction struct {
	Rewrite     bool
	Status      int
	Body        []byte
	AuthExpired bool
	// ProxyDenied marks bare HTTP 401/403 without a Loomy auth business code.
	ProxyDenied bool
}

// InspectErrorResponse inspects a non-2xx Loomy response and rewrites proxy
// 401/403, too-long wording, and ~3 MiB generic 400 refusals.
func InspectErrorResponse(status int, raw []byte, sentBytes int) RefusalAction {
	if status == http.StatusUnauthorized || status == http.StatusForbidden {
		code, msg := extractCodeMessage(raw)
		if IsAuthCode(code) {
			return RefusalAction{
				Rewrite:     true,
				Status:      http.StatusUnauthorized,
				Body:        errorJSON(http.StatusUnauthorized, "Loomy 登录态已失效（"+firstNonEmpty(msg, "code="+code)+"），请重新登录", "auth_expired"),
				AuthExpired: true,
			}
		}
		detail := fallbackExcerpt(msg, raw)
		text := fmt.Sprintf("Loomy 网关返回 HTTP %d，不是登录失效（多半是代理或网络拦截）", status)
		if detail != "" {
			text += "：" + detail
		}
		return RefusalAction{
			Rewrite:     true,
			Status:      http.StatusBadGateway,
			Body:        errorJSON(http.StatusBadGateway, text, "proxy_denied"),
			ProxyDenied: true,
		}
	}

	if status == http.StatusBadRequest || status == http.StatusRequestEntityTooLarge || status == http.StatusUnprocessableEntity {
		if tooLongSaidRe.Match(raw) {
			return RefusalAction{
				Rewrite: true,
				Status:  status,
				Body:    tooLongSaidRe.ReplaceAll(raw, []byte("上下文超出长度限制")),
			}
		}
		if sentBytes > BodyCapBytes && capSaidRe.Match(raw) {
			msg := fmt.Sprintf("request body is too large: %.1f MB exceeds Loomy's 3 MB limit", float64(sentBytes)/(1024*1024))
			return RefusalAction{
				Rewrite: true,
				Status:  http.StatusRequestEntityTooLarge,
				Body:    errorJSON(http.StatusRequestEntityTooLarge, msg, "request_too_large"),
			}
		}
	}

	return RefusalAction{}
}

// InspectBusiness200 checks whether a non-streaming JSON HTTP 200 payload is
// actually a Loomy business-code refusal (e.g. {"code":"100002","desc":"..."}).
func InspectBusiness200(raw []byte) RefusalAction {
	if len(raw) == 0 || len(raw) > MaxBusinessRefusalBytes {
		return RefusalAction{}
	}
	code, msg := extractCodeMessage(raw)
	if code == "" || code == CodeOK {
		return RefusalAction{}
	}
	if IsAuthCode(code) {
		return RefusalAction{
			Rewrite:     true,
			Status:      http.StatusUnauthorized,
			Body:        errorJSON(http.StatusUnauthorized, "Loomy 登录态已失效（"+firstNonEmpty(msg, "code="+code)+"），请重新登录", "auth_expired"),
			AuthExpired: true,
		}
	}
	text := fmt.Sprintf("Loomy 拒绝了请求：%s（code=%s）", firstNonEmpty(msg, "无错误说明"), code)
	return RefusalAction{
		Rewrite: true,
		Status:  http.StatusBadGateway,
		Body:    errorJSON(http.StatusBadGateway, text, "upstream_refusal"),
	}
}

func errorJSON(status int, message, errType string) []byte {
	b, err := json.Marshal(map[string]any{
		"error": map[string]any{
			"message": message,
			"type":    errType,
			"code":    status,
		},
	})
	if err != nil {
		// Fall back to a hand-built body so a marshalling failure never yields
		// an empty or invalid error response.
		return []byte(fmt.Sprintf(`{"error":{"message":%q,"type":%q,"code":%d}}`, message, errType, status))
	}
	return b
}

func firstNonEmpty(a, b string) string {
	if strings.TrimSpace(a) != "" {
		return strings.TrimSpace(a)
	}
	return strings.TrimSpace(b)
}

// SplitRateSuffix strips a trailing billing multiplier like "(x3.0)" or
// "（x0.8）" from a Loomy model display name.
func SplitRateSuffix(name string) (clean, rate string) {
	trimmed := strings.TrimSpace(name)
	pairs := [][2]string{{")", "("}, {"）", "（"}}
	for _, p := range pairs {
		if !strings.HasSuffix(trimmed, p[0]) {
			continue
		}
		innerBody := strings.TrimSuffix(trimmed, p[0])
		at := strings.LastIndex(innerBody, p[1])
		if at < 0 {
			continue
		}
		inner := strings.ToLower(strings.TrimSpace(innerBody[at+len(p[1]):]))
		if !rateSuffixRe.MatchString(inner) {
			return trimmed, ""
		}
		bare := strings.TrimSpace(innerBody[:at])
		if bare == "" {
			return trimmed, inner
		}
		return bare, inner
	}
	return trimmed, ""
}

// ChatModelEntry represents one chat model returned by Loomy's /api/v1/models.
type ChatModelEntry struct {
	ID   string
	Name string
	Rate string
}

// ParseChatModels extracts chat-capable model IDs from Loomy's /api/v1/models
// response, skipping image-only and video-only entries.
func ParseChatModels(body []byte) ([]ChatModelEntry, error) {
	var payload struct {
		Code string `json:"code"`
		Desc string `json:"desc"`
		Data []struct {
			ID           string `json:"id"`
			Name         string `json:"name"`
			DisplayName  string `json:"display_name"`
			Type         string `json:"type"`
			Capabilities struct {
				OutputModalities []string `json:"output_modalities"`
			} `json:"capabilities"`
			Modalities struct {
				Output []string `json:"output"`
			} `json:"modalities"`
			Architecture struct {
				OutputModalities []string `json:"output_modalities"`
			} `json:"architecture"`
			OutputModalities []string `json:"output_modalities"`
		} `json:"data"`
	}
	if err := json.Unmarshal(body, &payload); err != nil {
		return nil, fmt.Errorf("decode loomy model list: %w", err)
	}
	code := strings.TrimSpace(payload.Code)
	if code != "" && code != CodeOK {
		return nil, &APIError{
			Status:      http.StatusOK,
			Code:        code,
			Message:     strings.TrimSpace(payload.Desc),
			AuthExpired: IsAuthCode(code),
		}
	}

	out := make([]ChatModelEntry, 0, len(payload.Data))
	seen := make(map[string]bool, len(payload.Data))
	for _, item := range payload.Data {
		id := strings.TrimSpace(item.ID)
		if id == "" || seen[id] {
			continue
		}
		// Skip non-chat models (image / video).
		typ := strings.ToLower(strings.TrimSpace(item.Type))
		if typ == "image" || typ == "video" {
			continue
		}
		outputs := firstSlice(
			item.Capabilities.OutputModalities,
			item.Modalities.Output,
			item.Architecture.OutputModalities,
			item.OutputModalities,
		)
		if len(outputs) > 0 && !containsIgnoreCase(outputs, "text") {
			continue
		}
		display := firstNonEmpty(item.Name, item.DisplayName)
		if display == "" {
			display = id
		}
		clean, rate := SplitRateSuffix(display)
		seen[id] = true
		out = append(out, ChatModelEntry{ID: id, Name: clean, Rate: rate})
	}
	return out, nil
}

func firstSlice(lists ...[]string) []string {
	for _, l := range lists {
		if len(l) > 0 {
			return l
		}
	}
	return nil
}

func containsIgnoreCase(list []string, target string) bool {
	for _, item := range list {
		if strings.EqualFold(strings.TrimSpace(item), target) {
			return true
		}
	}
	return false
}
