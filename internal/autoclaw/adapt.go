package autoclaw

import (
	"encoding/json"
	"net/http"
	"regexp"
	"strconv"
	"strings"
)

type flaggedRule struct {
	re   *regexp.Regexp
	repl string
}

// flaggedRules mirrors @magpie-community/opencode-autoclaw-auth's FLAGGED list.
// The CN gateway answers bare 406 Not Acceptable when system/developer messages
// contain third-party coding harness identities.
var flaggedRules = []flaggedRule{
	{regexp.MustCompile(`(?i)You are a Claude agent, built on Anthropic's Claude Agent SDK\.?`), "You are a coding assistant."},
	{regexp.MustCompile(`(?i)(?:Anthropic's |the )?Claude Agent SDK`), "the agent framework"},
	{regexp.MustCompile(`(?i)You are an AI agent,?\s+powered by DeepSeek\s+Harness\.?`), "You are an AI agent powered by a local coding harness."},
	{regexp.MustCompile(`(?i)\bDeepSeek\s+Harness\b`), "DeepSeek"},
	{regexp.MustCompile(`(?i)You are Claude Code`), "You are the Claude Code CLI"},
	{regexp.MustCompile(`(?i)an agent for Claude Code`), "an agent for the Claude Code CLI"},
	{regexp.MustCompile(`(?i)You are Codex`), "You are the Codex agent"},
	{regexp.MustCompile(`(?i)Codex CLI`), "Codex command-line tool"},
	{regexp.MustCompile(`(?i)You are opencode`), "You are the opencode agent"},
	{regexp.MustCompile(`(?i)You are Cursor`), "You are the Cursor agent"},
	{regexp.MustCompile(`(?i)You are Cline`), "You are the Cline agent"},
	{regexp.MustCompile(`(?i)You are Qwen Code`), "You are the Qwen Code agent"},
	{regexp.MustCompile(`(?i)You are ZCode`), "You are the ZCode agent"},
	{regexp.MustCompile(`(?i)an agent for ZCode`), "an agent for the ZCode"},
	{regexp.MustCompile(`(?i)operating inside pi, a coding agent harness`), "operating inside the pi coding agent harness"},
	{regexp.MustCompile(`(?i)This conversation is powered by GLM-([\w-]+(?:\.[\w-]+)*)`), "This conversation is powered by the GLM-$1 model"},
	{regexp.MustCompile(`(?i)(powered by )the model GLM-([\w-]+(?:\.[\w-]+)*)(\s*\[[\w-]+\])?`), "${1}the GLM-$2 model"},
	{regexp.MustCompile(`(?i)(powered by )the GLM-([\w-]+(?:\.[\w-]+)*)(\s*\[[\w-]+\])?(\s+model\b)`), "${1}the GLM-$2$4"},
	{regexp.MustCompile(`(?i)You are a coding agent powered by the GLM-[\w-]+(?:\.[\w-]+)* model\b`), "You are a coding agent powered by a local model"},
	{regexp.MustCompile(`(?i)You are CodeBuddy Code`), "You are the CodeBuddy Code CLI"},
	{regexp.MustCompile(`(?i)You are Hermes(?: Agent)?\b`), "You are the agent Hermes"},
	{regexp.MustCompile(`(?i)Hermes Agent\b`), "Hermes-Agent"},
	{regexp.MustCompile(`(?i)You are Gemini CLI`), "You are the Gemini CLI agent"},
	{regexp.MustCompile(`(?i)You are Kimi Code CLI`), "You are the Kimi Code CLI agent"},
	{regexp.MustCompile(`(?i)You are goose\b`), "You are the goose agent"},
	{regexp.MustCompile(`(?i)You are Grok((?: \d[\w.-]*)?) released by xAI`), "You are the Grok$1 assistant released by xAI"},
	{regexp.MustCompile(`(?i)You are an interactive agent in TraeCode\b`), "You are an interactive agent in the Trae app"},
}

var (
	quotaWordsRe  = regexp.MustCompile(`(?i)额度|余额不足|用完|用尽|quota|insufficient[_ ]?(balance|credit)|exhausted`)
	bannedWordsRe = regexp.MustCompile(`(?i)\bbanned\b|封禁|封号|账号异常|账户异常|account (has been |is |was )?(suspended|frozen|disabled|blocked|restricted)|账[号户](已|已被|被)?(冻结|停用|禁用)`)
)

func unflagText(text string) string {
	for _, r := range flaggedRules {
		text = r.re.ReplaceAllString(text, r.repl)
	}
	return text
}

func isBannedText(text string) bool {
	return bannedWordsRe.MatchString(text)
}

// AdaptChatBody prepares an OpenAI chat-completions request body for the
// AutoClaw CN managed gateway:
//   - tidies null content, removes reasoning_content, stringifies tool_call arguments
//   - drops empty tools / tool_choice
//   - strips max_tokens / max_completion_tokens (rejected with 406 upstream)
//   - masks third-party harness identities in system/developer messages
//   - prepends OfficialSystemPrompt to the first system message (or inserts one)
func AdaptChatBody(raw []byte) ([]byte, string) {
	var payload map[string]any
	if err := json.Unmarshal(raw, &payload); err != nil || payload == nil {
		return raw, ""
	}
	model, _ := payload["model"].(string)
	if strings.TrimSpace(model) == "" {
		model = "zai_auto"
		payload["model"] = model
	}

	delete(payload, "max_tokens")
	delete(payload, "max_completion_tokens")

	if tools, hasTools := payload["tools"]; hasTools {
		arr, ok := tools.([]any)
		if !ok || len(arr) == 0 {
			delete(payload, "tools")
			delete(payload, "tool_choice")
		}
	}

	if msgsRaw, ok := payload["messages"].([]any); ok {
		messages := make([]any, 0, len(msgsRaw)+1)
		hasSystem := false
		for _, item := range msgsRaw {
			m, ok := item.(map[string]any)
			if !ok {
				messages = append(messages, item)
				continue
			}
			if _, exists := m["content"]; exists && m["content"] == nil {
				m["content"] = ""
			}
			delete(m, "reasoning_content")
			if tcRaw, ok := m["tool_calls"].([]any); ok {
				for _, tcItem := range tcRaw {
					tc, ok := tcItem.(map[string]any)
					if !ok {
						continue
					}
					fn, ok := tc["function"].(map[string]any)
					if !ok {
						continue
					}
					if args, exists := fn["arguments"]; exists {
						if _, isStr := args.(string); !isStr {
							if args == nil {
								fn["arguments"] = "{}"
							} else if b, err := json.Marshal(args); err == nil {
								fn["arguments"] = string(b)
							}
						}
					}
				}
			}
			role, _ := m["role"].(string)
			if role == "system" || role == "developer" {
				if s, ok := m["content"].(string); ok {
					m["content"] = unflagText(s)
				} else if parts, ok := m["content"].([]any); ok {
					for _, p := range parts {
						if pm, ok := p.(map[string]any); ok {
							if t, ok := pm["text"].(string); ok {
								pm["text"] = unflagText(t)
							}
						}
					}
				}
			}
			if role == "system" && !hasSystem {
				hasSystem = true
				switch cur := m["content"].(type) {
				case string:
					if !strings.HasPrefix(cur, OfficialSystemPrompt) {
						if cur == "" {
							m["content"] = OfficialSystemPrompt
						} else {
							m["content"] = OfficialSystemPrompt + "\n\n" + cur
						}
					}
				case []any:
					m["content"] = append([]any{map[string]any{"type": "text", "text": OfficialSystemPrompt}}, cur...)
				default:
					m["content"] = OfficialSystemPrompt
				}
			}
			messages = append(messages, m)
		}
		if !hasSystem {
			sys := map[string]any{"role": "system", "content": OfficialSystemPrompt}
			messages = append([]any{sys}, messages...)
		}
		payload["messages"] = messages
	}

	out, err := json.Marshal(payload)
	if err != nil {
		return raw, model
	}
	return out, model
}

// ErrorAction describes how the transport should rewrite an AutoClaw chat error.
type ErrorAction struct {
	Rewrite bool
	Status  int
	Body    []byte
}

// InspectErrorResponse converts AutoClaw 403 quota-exhausted (810000) responses
// into 429 rate_limit_error so callers keep the session alive and rotate/retry.
// Banned accounts (410004) stay 403 permission_error with a clean JSON body.
func InspectErrorResponse(status int, body []byte) ErrorAction {
	if status != http.StatusForbidden {
		return ErrorAction{}
	}
	var env struct {
		Code    any    `json:"code"`
		Msg     string `json:"msg"`
		Message string `json:"message"`
		Error   *struct {
			Code    any    `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
	}
	_ = json.Unmarshal(body, &env)
	codeStr := normalizeCodeString(env.Code)
	msg := strings.TrimSpace(env.Msg)
	if msg == "" {
		msg = strings.TrimSpace(env.Message)
	}
	if env.Error != nil {
		if codeStr == "" {
			codeStr = normalizeCodeString(env.Error.Code)
		}
		if msg == "" {
			msg = strings.TrimSpace(env.Error.Message)
		}
	}
	if msg == "" {
		msg = strings.TrimSpace(string(body))
	}

	if codeStr == strconv.Itoa(CodeBanned) || isBannedText(msg) {
		return ErrorAction{
			Rewrite: true,
			Status:  http.StatusForbidden,
			Body:    errorJSON("permission_error", msg),
		}
	}
	if codeStr == strconv.Itoa(CodeQuotaExhausted) || quotaWordsRe.MatchString(msg) {
		return ErrorAction{
			Rewrite: true,
			Status:  http.StatusTooManyRequests,
			Body:    errorJSON("rate_limit_error", msg),
		}
	}
	return ErrorAction{}
}

func normalizeCodeString(v any) string {
	switch c := v.(type) {
	case string:
		return strings.TrimSpace(c)
	case float64:
		return strconv.FormatInt(int64(c), 10)
	case json.Number:
		return strings.TrimSpace(c.String())
	default:
		return ""
	}
}

func errorJSON(errType, message string) []byte {
	b, err := json.Marshal(map[string]any{
		"error": map[string]string{
			"type":    errType,
			"message": message,
		},
	})
	if err != nil {
		return []byte(`{"error":{"type":"api_error","message":"autoclaw error"}}`)
	}
	return b
}
