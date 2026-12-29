package preset

import (
	"net/url"
	"strings"
	"testing"
)

func TestCatalogIsConsistent(t *testing.T) {
	t.Parallel()
	seen := map[string]bool{}
	for _, p := range All() {
		if p.ID == "" || p.FamilyName == "" || p.DefaultName == "" {
			t.Fatalf("incomplete preset: %+v", p)
		}
		if seen[p.ID] {
			t.Fatalf("duplicate preset id %q", p.ID)
		}
		seen[p.ID] = true
		bases := 0
		for _, raw := range []string{p.OpenAIBaseURL, p.AnthropicBaseURL} {
			if raw == "" {
				continue
			}
			bases++
			u, err := url.Parse(raw)
			if err != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") {
				t.Fatalf("preset %q: invalid base url %q", p.ID, raw)
			}
		}
		if bases == 0 {
			t.Fatalf("preset %q has no base url", p.ID)
		}
		if p.Models == nil {
			t.Fatalf("preset %q: models must be an empty slice, not nil", p.ID)
		}
		if p.DynamicModels {
			if len(p.Models) != 0 {
				t.Fatalf("preset %q is dynamic but ships default models: %v", p.ID, p.Models)
			}
			continue
		}
		if len(p.Models) == 0 {
			t.Fatalf("preset %q has no default models", p.ID)
		}
	}
}

func TestMiniMaxVariants(t *testing.T) {
	t.Parallel()
	global, ok := Lookup("minimax-mplan-global")
	if !ok || global.OpenAIBaseURL != "https://api.minimax.io/v1" {
		t.Fatalf("global preset = %+v", global)
	}
	cn, ok := Lookup("minimax-mplan-cn")
	if !ok {
		t.Fatal("missing minimax-mplan-cn preset")
	}
	if cn.OpenAIBaseURL != "https://api.minimax.cn/v1" ||
		cn.AnthropicBaseURL != "https://api.minimax.cn/anthropic" {
		t.Fatalf("cn preset urls = %+v", cn)
	}
	if cn.DefaultName != "minimax-cn" || cn.VariantName != "国内" {
		t.Fatalf("cn preset = %+v", cn)
	}
	if len(cn.Models) == 0 || cn.Models[0] != "MiniMax-M3.1-Flash" {
		t.Fatalf("cn preset models = %v", cn.Models)
	}
}

// TestMiniMaxCodePreset verifies the built-in MiniMax Code presets expose the
// expected endpoints, labels, and default models for both regions.
func TestMiniMaxCodePreset(t *testing.T) {
	t.Parallel()
	cases := []struct {
		id        string
		name      string
		variant   string
		openai    string
		anthropic string
		platform  string
	}{
		{
			id:        "minimax-code",
			name:      "minimax-code",
			variant:   "国内",
			openai:    "https://agent.minimax.cn/mavis/api/v1/llm/v1",
			anthropic: "https://agent.minimax.cn/mavis/api/v1/llm",
			platform:  "https://www.minimaxi.com",
		},
		{
			id:        "minimax-code-global",
			name:      "minimax-code-global",
			variant:   "国际",
			openai:    "https://agent.minimax.io/mavis/api/v1/llm/v1",
			anthropic: "https://agent.minimax.io/mavis/api/v1/llm",
			platform:  "https://platform.minimax.io",
		},
	}
	wantModels := []string{
		"MiniMax-M4", "MiniMax-M3.1-Flash-Preview", "MiniMax-M3",
		"MiniMax-M2.7", "MiniMax-M2.7-highspeed", "DeepSeek-Flash",
	}
	for _, tc := range cases {
		p, ok := Lookup(tc.id)
		if !ok {
			t.Fatalf("missing %q preset", tc.id)
		}
		if p.Label() != "MiniMax Code（"+tc.variant+"）" || p.DefaultName != tc.name {
			t.Fatalf("%s label/name = %q / %q", tc.id, p.Label(), p.DefaultName)
		}
		// The gateway appends /chat/completions to the OpenAI base and
		// /v1/messages to the Anthropic base, so the OpenAI base is the /v1
		// path and the Anthropic base is one segment above it.
		if p.OpenAIBaseURL != tc.openai {
			t.Fatalf("%s openai base url = %q", tc.id, p.OpenAIBaseURL)
		}
		if p.AnthropicBaseURL != tc.anthropic {
			t.Fatalf("%s anthropic base url = %q", tc.id, p.AnthropicBaseURL)
		}
		if p.SessionHeader != "X-Mavis-Session-Id" {
			t.Fatalf("%s session header = %q", tc.id, p.SessionHeader)
		}
		for k, want := range map[string]string{
			"User-Agent":       "MiniMaxAgent",
			"X-Mavis-Agent-Id": "main",
			"accept-encoding":  "identity",
		} {
			if got := p.Headers[k]; got != want {
				t.Errorf("%s header %q = %q, want %q", tc.id, k, got, want)
			}
		}
		if !p.StripClientHeaders {
			t.Errorf("%s must strip third-party client fingerprint headers", tc.id)
		}
		for _, want := range wantModels {
			found := false
			for _, model := range p.Models {
				if model == want {
					found = true
					break
				}
			}
			if !found {
				t.Errorf("%s preset is missing model %q", tc.id, want)
			}
		}
		// MiniMax Code reports its plan windows and credits through its own
		// signed account API; the quota URL is the M Plan console host that
		// identifies the site.
		if p.Quota == nil {
			t.Fatalf("%s preset has no quota declaration", tc.id)
		}
		if p.Quota.Kind != "minimax-code" || p.Quota.URL != tc.platform {
			t.Fatalf("%s quota = %+v", tc.id, p.Quota)
		}
	}
}

func TestLookupReturnsCopy(t *testing.T) {
	t.Parallel()
	p, ok := Lookup("minimax-mplan-global")
	if !ok {
		t.Fatal("expected the MiniMax preset to exist")
	}
	p.Models[0] = "mutated"
	again, _ := Lookup("minimax-mplan-global")
	if again.Models[0] == "mutated" {
		t.Fatal("Lookup must not expose the catalog's slice")
	}
	if _, ok := Lookup("nope"); ok {
		t.Fatal("unknown preset must not be found")
	}
}

func TestOpenCodeGoPreset(t *testing.T) {
	t.Parallel()
	p, ok := Lookup("opencode-go")
	if !ok {
		t.Fatal("missing opencode-go preset")
	}
	// The gateway appends /chat/completions to the OpenAI base and
	// /v1/messages to the Anthropic one.
	if p.OpenAIBaseURL != "https://opencode.ai/inference/go/openai/v1" {
		t.Fatalf("openai base url = %q", p.OpenAIBaseURL)
	}
	if p.AnthropicBaseURL != "https://opencode.ai/inference/go/anthropic" {
		t.Fatalf("anthropic base url = %q", p.AnthropicBaseURL)
	}
	if p.Label() != "OpenCode Go" {
		t.Fatalf("label = %q", p.Label())
	}
	if len(p.Models) == 0 {
		t.Fatal("no default models")
	}
}

func TestArkCodingPlanPreset(t *testing.T) {
	t.Parallel()
	p, ok := Lookup("ark-coding-plan-cn")
	if !ok {
		t.Fatal("missing ark-coding-plan-cn preset")
	}
	// The Coding Plan bases are the ones that draw from the subscription.
	if p.OpenAIBaseURL != "https://ark.cn-beijing.volces.com/api/coding/v3" {
		t.Fatalf("openai base url = %q", p.OpenAIBaseURL)
	}
	if p.AnthropicBaseURL != "https://ark.cn-beijing.volces.com/api/coding" {
		t.Fatalf("anthropic base url = %q", p.AnthropicBaseURL)
	}
	if p.Label() != "火山方舟（Coding Plan）" {
		t.Fatalf("label = %q", p.Label())
	}
	if p.DefaultName != "ark-coding" {
		t.Fatalf("default name = %q", p.DefaultName)
	}
	if len(p.Models) == 0 {
		t.Fatal("no default models")
	}
}

func TestMagpiePreset(t *testing.T) {
	t.Parallel()
	p, ok := Lookup("magpie")
	if !ok {
		t.Fatal("missing magpie preset")
	}
	if p.Label() != "Magpie" || p.DefaultName != "magpie" {
		t.Fatalf("magpie label/name = %q / %q", p.Label(), p.DefaultName)
	}
	// The local listener is the default; the console lets the operator
	// replace it with a LAN or public address.
	if p.OpenAIBaseURL != "http://127.0.0.1:3425/v1" {
		t.Fatalf("openai base url = %q", p.OpenAIBaseURL)
	}
	if p.AnthropicBaseURL != "http://127.0.0.1:3425" {
		t.Fatalf("anthropic base url = %q", p.AnthropicBaseURL)
	}
	if !p.SelfHosted || !p.PrivateUpstream || !p.DynamicModels {
		t.Fatalf("magpie flags = %+v", p)
	}
	if len(p.Models) != 0 {
		t.Fatalf("magpie must not ship compiled-in models: %v", p.Models)
	}
}

func TestWorkBuddyPreset(t *testing.T) {
	t.Parallel()
	p, ok := Lookup("workbuddy")
	if !ok {
		t.Fatal("missing workbuddy preset")
	}
	if p.Label() != "WorkBuddy" || p.DefaultName != "workbuddy" {
		t.Fatalf("workbuddy label/name = %q / %q", p.Label(), p.DefaultName)
	}
	// The gateway appends /chat/completions to the OpenAI base, which yields
	// the WorkBuddy product gateway chat path /v2/chat/completions.
	if p.OpenAIBaseURL != "https://www.workbuddy.cn/v2" {
		t.Fatalf("openai base url = %q", p.OpenAIBaseURL)
	}
	if p.AnthropicBaseURL != "" {
		t.Fatalf("workbuddy must not declare an anthropic base url: %q", p.AnthropicBaseURL)
	}
	for _, want := range []string{
		"deepseek-v4.1-flash",
		"glm-5.3-flash",
		"hy4.1-flash",
		"kimi-k3.1-pro",
	} {
		found := false
		for _, model := range p.Models {
			if model == want {
				found = true
				break
			}
		}
		if !found {
			t.Errorf("workbuddy preset is missing model %q", want)
		}
	}
	if got := p.ModelMultipliers["hy4.1-flash"]; got != "0.00" {
		t.Errorf("hy4.1-flash multiplier = %q, want 0.00", got)
	}
	if got := p.ModelMultipliers["kimi-k3.1-pro"]; got != "0.97" {
		t.Errorf("kimi-k3.1-pro multiplier = %q, want 0.97", got)
	}
	if len(p.ModelMultipliers) < 20 {
		t.Errorf("workbuddy multipliers = %d entries", len(p.ModelMultipliers))
	}
	if !p.StripClientHeaders {
		t.Error("workbuddy preset must strip third-party client fingerprint headers")
	}
	if !p.ConversationHeaders {
		t.Error("workbuddy preset must inject conversation trace headers")
	}
	for k, want := range map[string]string{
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
	} {
		if got := p.Headers[k]; got != want {
			t.Errorf("workbuddy header %q = %q, want %q", k, got, want)
		}
	}
	// Returned copies must not leak mutations into the catalog.
	p.ModelMultipliers["hy4.1-flash"] = "9.99"
	p.Headers["User-Agent"] = "mutated"
	again, ok := Lookup("workbuddy")
	if !ok || again.ModelMultipliers["hy4.1-flash"] != "0.00" {
		t.Fatalf("workbuddy preset catalog was mutated: %v", again.ModelMultipliers["hy4.1-flash"])
	}
	if again.Headers["User-Agent"] != WorkBuddyChatUserAgent {
		t.Fatalf("workbuddy preset headers were mutated: %q", again.Headers["User-Agent"])
	}
	// Other presets stay untouched until opted in explicitly. WorkBuddy and
	// the two MiniMax Code presets are the ones that pin fixed headers.
	optedIn := map[string]bool{"workbuddy": true, "minimax-code": true, "minimax-code-global": true, "loomy": true}
	for _, other := range All() {
		if optedIn[other.ID] {
			continue
		}
		if len(other.Headers) > 0 || other.StripClientHeaders || other.ConversationHeaders {
			t.Errorf("preset %q unexpectedly sets fixed headers/strip/conversation policy", other.ID)
		}
	}
}

func TestLabelsOmitEmptyVariant(t *testing.T) {
	t.Parallel()
	global, _ := Lookup("minimax-mplan-global")
	if global.Label() != "MiniMax 编码套餐（国际）" {
		t.Fatalf("label = %q", global.Label())
	}
	goPreset, _ := Lookup("opencode-go")
	if strings.Contains(goPreset.Label(), "（）") {
		t.Fatalf("empty variant must not add parentheses: %q", goPreset.Label())
	}
}

func TestQuotaDeclarations(t *testing.T) {
	t.Parallel()
	cases := []struct {
		id   string
		kind string
		url  string
	}{
		{"opencode-go", "opencode-go", "https://opencode.ai/zen/go/v1/usage"},
		{"minimax-mplan-cn", "minimax", "https://api.minimax.cn/v1/token_plan/remains"},
		{"minimax-mplan-global", "minimax", "https://www.minimax.io/v1/token_plan/remains"},
	}
	for _, tc := range cases {
		p, ok := Lookup(tc.id)
		if !ok {
			t.Fatalf("missing preset %q", tc.id)
		}
		if p.Quota == nil {
			t.Fatalf("preset %q has no quota declaration", tc.id)
		}
		if p.Quota.Kind != tc.kind || p.Quota.URL != tc.url {
			t.Fatalf("preset %q quota = %+v", tc.id, p.Quota)
		}
		u, err := url.Parse(p.Quota.URL)
		if err != nil || u.Scheme != "https" || u.Host == "" {
			t.Fatalf("preset %q: invalid quota url %q", tc.id, p.Quota.URL)
		}
	}
	// Ark publishes the plan windows on its account control plane, which
	// needs a signed request instead of a plain URL.
	ark, _ := Lookup("ark-coding-plan-cn")
	if ark.Quota == nil {
		t.Fatal("the ark preset has no quota declaration")
	}
	if ark.Quota.Kind != "ark" || ark.Quota.URL != "" {
		t.Fatalf("ark quota = %+v", ark.Quota)
	}
}

func TestLookupReturnsCopyOfQuota(t *testing.T) {
	t.Parallel()
	p, ok := Lookup("opencode-go")
	if !ok || p.Quota == nil {
		t.Fatal("expected the opencode-go preset with a quota declaration")
	}
	p.Quota.URL = "https://evil.test/usage"
	again, _ := Lookup("opencode-go")
	if again.Quota == nil || again.Quota.URL != "https://opencode.ai/zen/go/v1/usage" {
		t.Fatalf("the catalog was mutated: %+v", again.Quota)
	}
}
