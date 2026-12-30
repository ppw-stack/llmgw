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

// TestMiniMaxCodePreset verifies the built-in MiniMax Code preset exposes the
// expected endpoints, label, and default models.
func TestMiniMaxCodePreset(t *testing.T) {
	t.Parallel()
	wantModels := []string{
		"MiniMax-M4", "MiniMax-M3.1-Flash-Preview", "MiniMax-M3",
		"MiniMax-M2.7", "MiniMax-M2.7-highspeed", "DeepSeek-Flash",
	}
	p, ok := Lookup("minimax-code")
	if !ok {
		t.Fatal("missing minimax-code preset")
	}
	if p.Label() != "MiniMax Code" || p.DefaultName != "minimax-code" {
		t.Fatalf("minimax-code label/name = %q / %q", p.Label(), p.DefaultName)
	}
	// The gateway appends /chat/completions to the OpenAI base and
	// /v1/messages to the Anthropic base, so the OpenAI base is the /v1
	// path and the Anthropic base is one segment above it.
	if p.OpenAIBaseURL != "https://agent.minimax.cn/mavis/api/v1/llm/v1" {
		t.Fatalf("minimax-code openai base url = %q", p.OpenAIBaseURL)
	}
	if p.AnthropicBaseURL != "https://agent.minimax.cn/mavis/api/v1/llm" {
		t.Fatalf("minimax-code anthropic base url = %q", p.AnthropicBaseURL)
	}
	if p.SessionHeader != "X-Mavis-Session-Id" {
		t.Fatalf("minimax-code session header = %q", p.SessionHeader)
	}
	for k, want := range map[string]string{
		"User-Agent":       "MiniMaxAgent",
		"X-Mavis-Agent-Id": "main",
		"accept-encoding":  "identity",
	} {
		if got := p.Headers[k]; got != want {
			t.Errorf("minimax-code header %q = %q, want %q", k, got, want)
		}
	}
	if !p.StripClientHeaders {
		t.Error("minimax-code must strip third-party client fingerprint headers")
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
			t.Errorf("minimax-code preset is missing model %q", want)
		}
	}
	// MiniMax Code reports its plan windows and credits through its own
	// signed account API; the quota URL is the M Plan console host that
	// identifies the site.
	if p.Quota == nil {
		t.Fatal("minimax-code preset has no quota declaration")
	}
	if p.Quota.Kind != "minimax-code" || p.Quota.URL != "https://www.minimaxi.com" {
		t.Fatalf("minimax-code quota = %+v", p.Quota)
	}
}

func TestLookupReturnsCopy(t *testing.T) {
	t.Parallel()
	p, ok := Lookup("minimax-code")
	if !ok {
		t.Fatal("expected the minimax-code preset to exist")
	}
	p.Models[0] = "mutated"
	again, _ := Lookup("minimax-code")
	if again.Models[0] == "mutated" {
		t.Fatal("Lookup must not expose the catalog's slice")
	}
	if _, ok := Lookup("nope"); ok {
		t.Fatal("unknown preset must not be found")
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
	// Other presets stay untouched until opted in explicitly. WorkBuddy,
	// MiniMax Code, Loomy, AtomCode, and AutoClaw CN are the ones that pin fixed headers.
	optedIn := map[string]bool{"workbuddy": true, "minimax-code": true, "loomy": true, "atomcode": true, "autoclaw-cn": true}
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
	p, _ := Lookup("minimax-code")
	if p.Label() != "MiniMax Code" {
		t.Fatalf("label = %q", p.Label())
	}
	if strings.Contains(p.Label(), "（）") {
		t.Fatalf("empty variant must not add parentheses: %q", p.Label())
	}
}

func TestQuotaDeclarations(t *testing.T) {
	t.Parallel()
	p, ok := Lookup("minimax-code")
	if !ok {
		t.Fatal("missing preset minimax-code")
	}
	if p.Quota == nil {
		t.Fatal("preset minimax-code has no quota declaration")
	}
	if p.Quota.Kind != "minimax-code" || p.Quota.URL != "https://www.minimaxi.com" {
		t.Fatalf("preset minimax-code quota = %+v", p.Quota)
	}
	u, err := url.Parse(p.Quota.URL)
	if err != nil || u.Scheme != "https" || u.Host == "" {
		t.Fatalf("preset minimax-code: invalid quota url %q", p.Quota.URL)
	}
}

func TestLookupReturnsCopyOfQuota(t *testing.T) {
	t.Parallel()
	p, ok := Lookup("minimax-code")
	if !ok || p.Quota == nil {
		t.Fatal("expected the minimax-code preset with a quota declaration")
	}
	p.Quota.URL = "https://evil.test/usage"
	again, _ := Lookup("minimax-code")
	if again.Quota == nil || again.Quota.URL != "https://www.minimaxi.com" {
		t.Fatalf("the catalog was mutated: %+v", again.Quota)
	}
}
