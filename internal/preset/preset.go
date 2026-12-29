// Package preset holds the built-in provider templates ("endpoints") that
// ship with the gateway. They are compiled into the binary so a deployment
// never has to hand-fill upstream base URLs and picks up fixes by upgrading.
//
// Most presets describe a vendor with fixed public base URLs. A self-hosted
// preset (magpie) is the exception: its address depends on where the operator
// runs it, so the compiled URL is only a default the console lets them change.
package preset

// Built-in client identity pinned for WorkBuddy so third-party caller headers
// (such as another harness's User-Agent) or Go's default HTTP client header do
// not trigger upstream client-check rejections. Other presets can opt into
// Preset.Headers / Preset.StripClientHeaders on demand.
const (
	// WorkBuddyClientVersion matches the official WorkBuddy desktop release
	// whose gateway headers this preset mirrors.
	WorkBuddyClientVersion = "5.13.2"
	// WorkBuddyCLIVersion matches the bundled @genie/agent-cli version shipped
	// inside WorkBuddy desktop 5.13.2.
	WorkBuddyCLIVersion = "2.185.0"
	// WorkBuddyOpenAISDKVersion matches the openai-node SDK version bundled
	// inside WorkBuddy desktop 5.13.2's CLI runtime.
	WorkBuddyOpenAISDKVersion = "7.39.0"
	// WorkBuddyNodeVersion matches the Electron Node.js runtime version of
	// WorkBuddy desktop 5.13.2.
	WorkBuddyNodeVersion = "v22.21.1"
	// WorkBuddyClientPlatform is the default desktop platform advertised in
	// X-Client-Platform (matches desktop Windows fingerprints and win32-x64
	// SDK; overridden to "macos" when running the native macOS SDK).
	WorkBuddyClientPlatform = "windows"
	// WorkBuddyClientProduct is the domestic product identifier sent in
	// X-Client-Product by 5.11.x+ WorkBuddy desktop builds.
	WorkBuddyClientProduct = "WorkBuddy"
	// WorkBuddyUserAgent is the brand User-Agent sent to WorkBuddy control-plane
	// APIs (login, check-in, travel, credits, model list).
	WorkBuddyUserAgent = "WorkBuddy/" + WorkBuddyClientVersion
	// WorkBuddyChatUserAgent mirrors UserAgentHttpInterceptor in WorkBuddy
	// desktop 5.13.2 for /v2/chat/completions requests.
	WorkBuddyChatUserAgent = WorkBuddyUserAgent + " " + WorkBuddyUserAgent + " CLI/" + WorkBuddyCLIVersion
)

// WorkBuddyControlHeaders returns the fixed User-Agent and product headers
// sent on WorkBuddy control-plane API calls (login, check-in, travel, credits,
// and model discovery).
func WorkBuddyControlHeaders() map[string]string {
	return map[string]string{
		"User-Agent":        WorkBuddyChatUserAgent,
		"X-IDE-Type":        "WorkBuddy",
		"X-IDE-Name":        "WorkBuddy",
		"X-IDE-Version":     WorkBuddyClientVersion,
		"X-Client-Version":  WorkBuddyClientVersion,
		"X-Client-Platform": WorkBuddyClientPlatform,
		"X-Client-Product":  WorkBuddyClientProduct,
		"X-Product":         "SaaS",
		"X-Private-Data":    "true",
	}
}

// QuotaSpec describes how to ask the vendor about the subscription quota of a
// built-in endpoint.
//
// The URL is compiled into the binary on purpose: the quota query carries the
// upstream key, so it must only ever travel to a fixed vendor host. It is
// never derived from a base URL a user typed in.
type QuotaSpec struct {
	// Kind selects the reader of the response body.
	Kind string `json:"kind"`
	// URL is the full quota endpoint of the vendor. It is empty when the
	// fetcher addresses the vendor itself, like the Volcengine control
	// plane does.
	URL string `json:"url,omitempty"`
}

// Preset describes one built-in provider template. A custom provider is any
// provider that does not reference a preset.
type Preset struct {
	ID               string   `json:"id"`
	Family           string   `json:"family"`
	FamilyName       string   `json:"family_name"`
	VariantName      string   `json:"variant_name"`
	DefaultName      string   `json:"default_name"`
	DocsURL          string   `json:"docs_url"`
	OpenAIBaseURL    string   `json:"openai_base_url"`
	AnthropicBaseURL string   `json:"anthropic_base_url"`
	Models           []string `json:"models"`
	// ModelMultipliers maps upstream model ids to the vendor's billing
	// multiplier (WorkBuddy credits), stored as decimal strings. Empty for
	// presets whose vendor does not publish a per-model multiplier.
	ModelMultipliers map[string]string `json:"model_multipliers,omitempty"`
	// SessionHeader is the request header the vendor uses for session
	// affinity and requires on every call. Empty means the vendor does not
	// need one. The gateway derives a stable value when the client omits it.
	SessionHeader string `json:"session_header,omitempty"`
	// Quota is nil when the vendor does not expose a quota endpoint the
	// gateway can read with the instance key alone.
	Quota *QuotaSpec `json:"quota,omitempty"`
	// SelfHosted marks a preset whose base URLs depend on the deployment.
	// The compiled URLs are only defaults: the console asks the operator for
	// the actual endpoints and accepts any valid address. A non-self-hosted
	// preset keeps its compiled URLs and rejects custom endpoints.
	SelfHosted bool `json:"self_hosted,omitempty"`
	// PrivateUpstream marks a preset that usually lives on loopback or a
	// private network. The console pre-selects allow_private_upstream for it;
	// the backend still requires the flag to be set explicitly, so the
	// private-address guard is never bypassed silently.
	PrivateUpstream bool `json:"private_upstream,omitempty"`
	// DynamicModels marks a preset whose model list is decided by the
	// upstream. Its Models stay empty and the console fetches the list from
	// the instance endpoint.
	DynamicModels bool `json:"dynamic_models,omitempty"`
	// StreamOnly marks a vendor whose chat endpoint rejects non-streaming
	// requests (for example WorkBuddy returns 400/11101). The gateway executes
	// non-streaming client calls with stream=true upstream and aggregates the
	// SSE response before replying.
	StreamOnly bool `json:"stream_only,omitempty"`
	// NoResponses marks a vendor whose OpenAI-compatible base only implements
	// /chat/completions and does not expose /responses. Requests arriving on
	// /openai/v1/responses are translated directly to /chat/completions.
	NoResponses bool `json:"no_responses,omitempty"`
	// Headers lists fixed outbound HTTP headers (such as User-Agent and
	// vendor product headers) enforced on every request to this preset.
	// Values override any caller-supplied headers of the same name.
	Headers map[string]string `json:"-"`
	// StripClientHeaders strips client SDK and browser fingerprint headers
	// (User-Agent, X-Stainless-*, Sec-Fetch-*, Sec-Ch-Ua*, Origin, Referer,
	// Accept-Language, etc.) before applying Headers so third-party harness
	// identities are never leaked upstream.
	StripClientHeaders bool `json:"-"`
	// ConversationHeaders injects stable per-conversation X-Conversation-ID
	// and per-request X-Conversation-Request-ID / X-Conversation-Message-ID /
	// X-Request-ID / X-Root-Request-ID headers expected by desktop gateways
	// such as WorkBuddy.
	ConversationHeaders bool `json:"-"`
	// DeviceTokenHeaders enables X-Device-Token risk-control header injection
	// (and strips conflicting X-Machine-ID / X-Session-ID / caller-supplied
	// X-Device-Token headers) for presets such as WorkBuddy.
	DeviceTokenHeaders bool `json:"-"`
	// LoomyCompat enables Loomy gateway compatibility: charset=utf-8, dual
	// token/Bearer auth headers, X-Loomy-* client identity headers, chat body
	// adaptation, and business-code/body-cap response rewriting.
	LoomyCompat bool `json:"-"`
}

var all = []Preset{
	{
		ID:               "minimax-mplan-global",
		Family:           "minimax-mplan",
		FamilyName:       "MiniMax 编码套餐",
		VariantName:      "国际",
		DefaultName:      "minimax",
		DocsURL:          "https://platform.minimax.io/docs/m-plan/other-tools",
		OpenAIBaseURL:    "https://api.minimax.io/v1",
		AnthropicBaseURL: "https://api.minimax.io/anthropic",
		Models:           []string{"MiniMax-M3.1-Flash"},
		// The international quota endpoint lives on www.minimax.io, not on the
		// api.minimax.io host the inference base uses, so the URL cannot be
		// derived from the base URL.
		Quota: &QuotaSpec{Kind: "minimax", URL: "https://www.minimax.io/v1/token_plan/remains"},
	},
	{
		ID:               "minimax-mplan-cn",
		Family:           "minimax-mplan",
		FamilyName:       "MiniMax 编码套餐",
		VariantName:      "国内",
		DefaultName:      "minimax-cn",
		DocsURL:          "https://platform.minimaxi.com/docs/m-plan/other-tools",
		OpenAIBaseURL:    "https://api.minimax.cn/v1",
		AnthropicBaseURL: "https://api.minimax.cn/anthropic",
		Models:           []string{"MiniMax-M3.1-Flash"},
		Quota:            &QuotaSpec{Kind: "minimax", URL: "https://api.minimax.cn/v1/token_plan/remains"},
	},
	// MiniMax Code is MiniMax's own coding agent (desktop / web / CLI). Unlike
	// the M Plan presets, it is a separate endpoint: the chat API is served
	// under the "mavis" gateway on the agent hosts, and it authenticates with
	// the account's OAuth access token (the token issued by MiniMax Code's
	// device sign-in) rather than an M Plan API key. The two sites are
	// separate: the China site and the international site do not accept each
	// other's tokens.
	//
	// The gateway appends /chat/completions to the OpenAI base and /v1/messages
	// to the Anthropic base, so the OpenAI base is the /v1 path and the
	// Anthropic base is one segment above it.
	//
	// The suggestion list is the coding-oriented set MiniMax Code exposes:
	// M4 for planning and review, the M3.1 Flash / M3 / M2.7 family for
	// implementation, and the bundled third-party DeepSeek-Flash.
	//
	// The outbound headers mirror what MiniMax Code's own client sends:
	// the fixed MiniMaxAgent User-Agent and Mavis agent id, and
	// accept-encoding: identity so the streaming response is not buffered by
	// a transparent gzip. Session affinity uses X-Mavis-Session-Id; the
	// gateway derives a stable value when the client omits it.
	//
	// No quota declaration: MiniMax Code reports its plan windows and credits
	// through its own signed account API, which is not the plain
	// token_plan/remains endpoint the M Plan presets use.
	{
		ID:                 "minimax-code",
		Family:             "minimax-code",
		FamilyName:         "MiniMax Code",
		VariantName:        "国内",
		DefaultName:        "minimax-code",
		DocsURL:            "https://agent.minimax.cn",
		OpenAIBaseURL:      "https://agent.minimax.cn/mavis/api/v1/llm/v1",
		AnthropicBaseURL:   "https://agent.minimax.cn/mavis/api/v1/llm",
		SessionHeader:      "X-Mavis-Session-Id",
		StripClientHeaders: true,
		Headers: map[string]string{
			"User-Agent":       "MiniMaxAgent",
			"X-Mavis-Agent-Id": "main",
			"accept-encoding":  "identity",
			"x-api-key":        "sk-xxx",
		},
		Models: []string{
			"MiniMax-M4", "MiniMax-M3.1-Flash-Preview", "MiniMax-M3",
			"MiniMax-M2.7", "MiniMax-M2.7-highspeed", "DeepSeek-Flash",
		},
		Quota: &QuotaSpec{Kind: "minimax-code", URL: "https://www.minimaxi.com"},
	},
	{
		ID:                 "minimax-code-global",
		Family:             "minimax-code",
		FamilyName:         "MiniMax Code",
		VariantName:        "国际",
		DefaultName:        "minimax-code-global",
		DocsURL:            "https://agent.minimax.io",
		OpenAIBaseURL:      "https://agent.minimax.io/mavis/api/v1/llm/v1",
		AnthropicBaseURL:   "https://agent.minimax.io/mavis/api/v1/llm",
		SessionHeader:      "X-Mavis-Session-Id",
		StripClientHeaders: true,
		Headers: map[string]string{
			"User-Agent":       "MiniMaxAgent",
			"X-Mavis-Agent-Id": "main",
			"accept-encoding":  "identity",
			"x-api-key":        "sk-xxx",
		},
		Models: []string{
			"MiniMax-M4", "MiniMax-M3.1-Flash-Preview", "MiniMax-M3",
			"MiniMax-M2.7", "MiniMax-M2.7-highspeed", "DeepSeek-Flash",
		},
		Quota: &QuotaSpec{Kind: "minimax-code", URL: "https://platform.minimax.io"},
	},
	// OpenCode Go is the monthly subscription of the OpenCode console. The
	// gateway appends /chat/completions to the OpenAI base and /v1/messages
	// to the Anthropic one, so the two bases differ by one path segment.
	//
	// Go rejects requests without a stable x-opencode-session header with
	// "400 MissingSessionID". Coding agents that carry a session header of
	// their own (Claude Code, Codex, ZCode, Pi, Hermes) pass it through
	// untouched; for everything else the gateway derives one from the
	// conversation prefix so prompt caching keeps working.
	{
		ID:               "opencode-go",
		Family:           "opencode-go",
		FamilyName:       "OpenCode Go",
		DefaultName:      "opencode-go",
		DocsURL:          "https://opencode.ai/docs/console/go/",
		SessionHeader:    "x-opencode-session",
		OpenAIBaseURL:    "https://opencode.ai/inference/go/openai/v1",
		AnthropicBaseURL: "https://opencode.ai/inference/go/anthropic",
		Models: []string{
			"glm-5.3", "glm-5.3-flash", "kimi-k3", "kimi-k3.1-pro",
			"deepseek-v4-pro", "mimo-v2.6-pro", "minimax-m3.1-flash", "longcat-2.5",
		},
		// Go reports the rolling 5 hour, weekly and monthly allowances of the
		// subscription. The endpoint only accepts the Go API key itself.
		Quota: &QuotaSpec{Kind: "opencode-go", URL: "https://opencode.ai/zen/go/v1/usage"},
	},
	// Volcengine Ark Coding Plan. The subscription is only served on the
	// /api/coding bases: the regular /api/v3 base does not draw from the
	// plan and is billed separately.
	//
	// The plan windows live on the account control plane, which needs a
	// signed request with an AccessKey pair instead of the inference key,
	// so the quota entry has no URL: the fetcher addresses the control
	// plane itself.
	{
		ID:               "ark-coding-plan-cn",
		Family:           "ark",
		FamilyName:       "火山方舟",
		VariantName:      "Coding Plan",
		DefaultName:      "ark-coding",
		DocsURL:          "https://ark.volcengine.com/region:cn-beijing/docs/coding-plan-personal-plan-overview",
		OpenAIBaseURL:    "https://ark.cn-beijing.volces.com/api/coding/v3",
		AnthropicBaseURL: "https://ark.cn-beijing.volces.com/api/coding",
		Models: []string{
			"ark-code-latest", "doubao-seed-2.1-pro", "doubao-seed-evolving",
			"glm-5.3", "kimi-k3.1-pro",
		},
		Quota: &QuotaSpec{Kind: "ark"},
	},
	// Magpie is a self-hosted gateway that pools several subscriptions behind
	// one OpenAI/Anthropic-compatible address. It is not a vendor with a fixed
	// host: the default is its local listener, and a Docker or LAN deployment
	// uses a different address, so the instance endpoints stay editable.
	//
	// Its models are the `provider/model` (and `group/...`) names configured
	// inside magpie, which the gateway cannot compile in; the console fetches
	// them from /v1/models instead.
	{
		ID:               "magpie",
		Family:           "magpie",
		FamilyName:       "Magpie",
		DefaultName:      "magpie",
		DocsURL:          "https://github.com/yetone/magpie",
		OpenAIBaseURL:    "http://127.0.0.1:3425/v1",
		AnthropicBaseURL: "http://127.0.0.1:3425",
		Models:           []string{},
		SelfHosted:       true,
		PrivateUpstream:  true,
		DynamicModels:    true,
	},
	// WorkBuddy is Tencent's desktop coding agent. Its chat request goes to
	// <endpoint>/v2/chat/completions on the WorkBuddy product gateway, so the
	// compiled OpenAI base ends with /v2 and the gateway appends
	// /chat/completions as usual. WorkBuddy has no Anthropic Messages
	// entrance, hence no anthropic base.
	//
	// The instance key is the Bearer access token issued by the WorkBuddy
	// desktop login flow. Fixed WorkBuddy User-Agent and IDE product headers
	// are enforced by the transport; account identity headers (X-User-Id,
	// X-Enterprise-Id, X-Domain) are injected per account when logged in via
	// the account pool, or forwarded from the caller for manual keys.
	{
		ID:                  "workbuddy",
		Family:              "workbuddy",
		FamilyName:          "WorkBuddy",
		DefaultName:         "workbuddy",
		DocsURL:             "https://www.workbuddy.cn/docs/workbuddy/Overview",
		OpenAIBaseURL:       "https://www.workbuddy.cn/v2",
		StreamOnly:          true,
		NoResponses:         true,
		StripClientHeaders:  true,
		ConversationHeaders: true,
		DeviceTokenHeaders:  true,
		Headers: map[string]string{
			"Accept":                      "application/json",
			"User-Agent":                  WorkBuddyChatUserAgent,
			"X-IDE-Type":                  "WorkBuddy",
			"X-IDE-Name":                  "WorkBuddy",
			"X-IDE-Version":               WorkBuddyClientVersion,
			"X-Client-Version":            WorkBuddyClientVersion,
			"X-Client-Platform":           WorkBuddyClientPlatform,
			"X-Client-Product":            WorkBuddyClientProduct,
			"X-Product":                   "SaaS",
			"X-Private-Data":              "false",
			"X-Agent-Intent":              "craft",
			"X-Agent-Purpose":             "conversation",
			"X-Agent-Type":                "main",
			"X-Agent-Runtime":             "local-agent",
			"X-Agent-Core":                "agent-cli",
			"X-Feature-Module":            "local-task",
			"X-Stainless-Lang":            "js",
			"X-Stainless-Package-Version": WorkBuddyOpenAISDKVersion,
			"X-Stainless-OS":              "Windows",
			"X-Stainless-Arch":            "x64",
			"X-Stainless-Runtime":         "node",
			"X-Stainless-Runtime-Version": WorkBuddyNodeVersion,
			"X-Stainless-Retry-Count":     "0",
		},
		Models: []string{
			"deepseek-v4.1-flash",
			"glm-5.3-flash",
			"hy4.1-flash",
			"kimi-k3.1-pro",
		},
		// Official WorkBuddy credits multipliers (from the product config).
		ModelMultipliers: map[string]string{
			"fast-model":           "0.15",
			"balanced-model":       "0.50",
			"deep-model":           "1.00",
			"hy4std":               "0.29",
			"hy4.1-flash":          "0.00",
			"hy4.1-flash-paid":     "0.03",
			"deepseek-v4.1-flash":  "0.11",
			"kimi-k3.2-flash":      "0.10",
			"minimax-m4":           "0.35",
			"qwen4-max":            "0.53",
			"minimax-m4-highspeed": "0.70",
			"glm-5.4":              "0.69",
			"glm-5.3":              "0.69",
			"glm-5.3-flash":        "0.08",
			"glm-5.2":              "0.79",
			"space-bunny":          "0.08",
			"minimax-m3.1-flash":   "0.08",
			"kimi-k3.1-pro":        "0.97",
			"kimi-k3-1":            "1.62",
			"kimi-k2.8-preview":    "0.77",
			"deepseek-v4-pro":      "0.51",
			"step-5":               "0.33",
			"mimo-v2.6-pro":        "0.13",
		},
	},
	// Loomy is iFlytek's desktop agent (loomyad.xunfei.cn). It exposes an
	// OpenAI-compatible /api/v1/chat/completions endpoint and authenticates
	// with a 14-day gateway session obtained via SMS login.
	{
		ID:                 "loomy",
		Family:             "loomy",
		FamilyName:         "Loomy（讯飞）",
		DefaultName:        "loomy",
		DocsURL:            "https://loomy.xunfei.cn",
		OpenAIBaseURL:      "https://loomyad.xunfei.cn/api/v1",
		NoResponses:        true,
		StripClientHeaders: true,
		LoomyCompat:        true,
		Headers: map[string]string{
			"X-Loomy-Client": "loomy-desktop/2.0.2",
			"X-Loomy-Kernel": "pi/1.4.0",
		},
		Models: []string{
			"DeepSeek-V4.1-Flash",
			"deepseek-v4-flash-0731",
			"MiniMax-M3",
			"Kimi-k2.6",
			"qwen-3.8-max",
			"GLM-5.3-Flash",
			"qwen3.8-flash",
			"spark-x",
			"mimo-v2.5",
			"auto",
		},
		Quota: &QuotaSpec{Kind: "loomy", URL: "https://loomyad.xunfei.cn"},
	},
}

// Label is the display name of the preset: the family name, with the variant
// appended only when the family has one.
func (p Preset) Label() string {
	if p.VariantName == "" {
		return p.FamilyName
	}
	return p.FamilyName + "（" + p.VariantName + "）"
}

// All returns a copy of the preset catalog.
func All() []Preset {
	out := make([]Preset, len(all))
	for i, p := range all {
		out[i] = p
		out[i].Models = append([]string{}, p.Models...)
		out[i].ModelMultipliers = copyStringMap(p.ModelMultipliers)
		out[i].Headers = copyStringMap(p.Headers)
		out[i].Quota = copyQuota(p.Quota)
	}
	return out
}

func copyStringMap(in map[string]string) map[string]string {
	if in == nil {
		return nil
	}
	out := make(map[string]string, len(in))
	for k, v := range in {
		out[k] = v
	}
	return out
}

// copyQuota duplicates the quota declaration so a caller cannot mutate the
// catalog through the returned pointer.
func copyQuota(q *QuotaSpec) *QuotaSpec {
	if q == nil {
		return nil
	}
	c := *q
	return &c
}

// Lookup finds a preset by id.
func Lookup(id string) (Preset, bool) {
	for _, p := range all {
		if p.ID == id {
			p.Models = append([]string{}, p.Models...)
			p.ModelMultipliers = copyStringMap(p.ModelMultipliers)
			p.Headers = copyStringMap(p.Headers)
			p.Quota = copyQuota(p.Quota)
			return p, true
		}
	}
	return Preset{}, false
}
