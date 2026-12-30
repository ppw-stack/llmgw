package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func writeConfig(t *testing.T, body string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

const minimal = `
server:
  addr: ":0"
database:
  path: "/tmp/x.db"
providers:
  - name: p
    api_key: "k"
    models: [m]
    openai_base_url: https://example.com/v1
`

func TestLoadMinimal(t *testing.T) {
	cfg, err := Load(writeConfig(t, minimal))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Server.AdminUsername != "admin" {
		t.Fatalf("default admin username = %q", cfg.Server.AdminUsername)
	}
	if cfg.Server.SessionTTL.Value() == 0 {
		t.Fatal("session ttl not defaulted")
	}
	if len(cfg.Instances) != 1 {
		t.Fatalf("instances = %v", cfg.Instances)
	}
	if cfg.Instances[0].Name != "p" || cfg.Instances[0].APIKey != "k" {
		t.Fatalf("instance = %+v", cfg.Instances[0])
	}
	if len(cfg.Instances[0].Endpoints) != 1 {
		t.Fatalf("endpoints = %v", cfg.Instances[0].Endpoints)
	}
	if cfg.Instances[0].Endpoints[0].Protocol != ProtocolOpenAI {
		t.Fatalf("endpoint = %+v", cfg.Instances[0].Endpoints[0])
	}
	if len(cfg.Models) != 1 || cfg.Models[0].Name != "m" {
		t.Fatalf("models = %v", cfg.Models)
	}
	if len(cfg.Models[0].Instances) != 1 || cfg.Models[0].Instances[0].Name != "p" {
		t.Fatalf("model instances = %v", cfg.Models[0].Instances)
	}
}

func TestUnsetEnvInPasswordIsAnError(t *testing.T) {
	body := strings.Replace(minimal, `  addr: ":0"`,
		"  addr: \":0\"\n  admin_password: \"${LLMGW_TEST_MISSING_PASSWORD}\"", 1)
	_, err := Load(writeConfig(t, body))
	if err == nil || !strings.Contains(err.Error(), "environment variable") {
		t.Fatalf("expected env error, got %v", err)
	}
}

func TestNonHTTPSchemeRejected(t *testing.T) {
	body := strings.Replace(minimal, "https://example.com/v1", "file:///etc/passwd", 1)
	_, err := Load(writeConfig(t, body))
	if err == nil || !strings.Contains(err.Error(), "http(s)") {
		t.Fatalf("expected scheme error, got %v", err)
	}
}

func TestTrustedProxyParsing(t *testing.T) {
	body := strings.Replace(minimal, `  addr: ":0"`,
		"  addr: \":0\"\n  trusted_proxies: [\"127.0.0.1/32\", \"::1\"]", 1)
	cfg, err := Load(writeConfig(t, body))
	if err != nil {
		t.Fatal(err)
	}
	if len(cfg.Server.TrustedPrefixes) != 2 {
		t.Fatalf("trusted prefixes = %v", cfg.Server.TrustedPrefixes)
	}
}

func TestModelListForms(t *testing.T) {
	body := strings.Replace(minimal, "models: [m]", "models: glm-4.6", 1)
	cfg, err := Load(writeConfig(t, body))
	if err != nil {
		t.Fatal(err)
	}
	if len(cfg.Models) != 1 || cfg.Models[0].Name != "glm-4.6" {
		t.Fatalf("scalar model not parsed: %v", cfg.Models)
	}

	body = strings.Replace(minimal, "models: [m]", "models:\n      - glm-4.6\n      - claude-sonnet-4-5=glm-4.6", 1)
	cfg, err = Load(writeConfig(t, body))
	if err != nil {
		t.Fatal(err)
	}
	var found bool
	for _, m := range cfg.Models {
		if m.Name == "claude-sonnet-4-5" && len(m.Instances) == 1 &&
			m.Instances[0].Upstream == "glm-4.6" {
			found = true
		}
	}
	if !found {
		t.Fatalf("alias not parsed: %v", cfg.Models)
	}
}

func TestEmptyModelsRejected(t *testing.T) {
	body := strings.Replace(minimal, "    models: [m]\n", "", 1)
	_, err := Load(writeConfig(t, body))
	if err == nil || !strings.Contains(err.Error(), "models") {
		t.Fatalf("expected models error, got %v", err)
	}
}

func TestCustomInstanceRequiresEndpoint(t *testing.T) {
	body := strings.Replace(minimal, "    openai_base_url: https://example.com/v1\n", "", 1)
	_, err := Load(writeConfig(t, body))
	if err == nil || !strings.Contains(err.Error(), "endpoint") {
		t.Fatalf("expected endpoint error, got %v", err)
	}
}

// TestQuotaCredentialExpandsEnv checks that the environment variables of the
// quota credential are expanded like the other secrets.
func TestQuotaCredentialExpandsEnv(t *testing.T) {
	body := `
server:
  addr: ":0"
database:
  path: "/tmp/x.db"
instances:
  - name: mm
    preset: minimax-code
    api_key: "mm-test"
    quota_credential:
      access_key_id: "${LLMGW_TEST_VOLC_AK}"
      secret_access_key: "${LLMGW_TEST_VOLC_SK}"
    models: [MiniMax-M4]
`
	t.Setenv("LLMGW_TEST_VOLC_AK", "AKLT-test")
	t.Setenv("LLMGW_TEST_VOLC_SK", "sk-test")
	cfg, err := Load(writeConfig(t, body))
	if err != nil {
		t.Fatal(err)
	}
	if len(cfg.Instances) != 1 {
		t.Fatalf("instances = %v", cfg.Instances)
	}
	cred := cfg.Instances[0].QuotaCredential
	if cred.AccessKeyID != "AKLT-test" || cred.SecretAccessKey != "sk-test" {
		t.Fatalf("quota credential = %+v", cred)
	}
}

func TestPresetProvider(t *testing.T) {
	body := `
server:
  addr: ":0"
database:
  path: "/tmp/x.db"
providers:
  - name: minimax
    preset: minimax-code
    api_key: "${LLMGW_TEST_MINIMAX_KEY}"
    models: [MiniMax-M4]
`
	t.Setenv("LLMGW_TEST_MINIMAX_KEY", "sk-cp-test")
	cfg, err := Load(writeConfig(t, body))
	if err != nil {
		t.Fatal(err)
	}
	if len(cfg.Instances) != 1 {
		t.Fatalf("instances = %v", cfg.Instances)
	}
	if cfg.Instances[0].APIKey != "sk-cp-test" {
		t.Fatalf("api key = %q", cfg.Instances[0].APIKey)
	}
	if len(cfg.Instances[0].Endpoints) != 1 || cfg.Instances[0].Endpoints[0].Protocol != ProtocolAnthropic {
		t.Fatalf("preset endpoints = %v", cfg.Instances[0].Endpoints)
	}
	if len(cfg.Models) == 0 {
		t.Fatalf("preset default models missing: %v", cfg.Models)
	}
	var foundM4 bool
	for _, m := range cfg.Models {
		if m.Name == "MiniMax-M4" {
			foundM4 = true
		}
	}
	if !foundM4 {
		t.Fatalf("preset default models missing MiniMax-M4: %v", cfg.Models)
	}
	eff, err := cfg.Effective()
	if err != nil {
		t.Fatal(err)
	}
	if len(eff.Instances) != 1 || len(eff.Instances[0].Endpoints) != 1 {
		t.Fatalf("effective = %+v", eff)
	}
	if eff.Instances[0].Endpoints[0].Protocol != ProtocolAnthropic ||
		eff.Instances[0].Endpoints[0].BaseURL != "https://agent.minimax.cn/mavis/api/v1/llm" {
		t.Fatalf("effective url = %+v", eff.Instances[0].Endpoints[0])
	}
}

func TestPresetRejectsCustomURLs(t *testing.T) {
	body := `
server:
  addr: ":0"
database:
  path: "/tmp/x.db"
providers:
  - name: minimax
    preset: minimax-code
    openai_base_url: https://example.com/v1
`
	_, err := Load(writeConfig(t, body))
	if err == nil || !strings.Contains(err.Error(), "supplies its own") {
		t.Fatalf("expected preset url error, got %v", err)
	}
}

// TestSelfHostedPresetAcceptsCustomEndpoints checks that a self-hosted preset
// (magpie) lets the operator point the instance at its actual deployment
// instead of the compiled loopback default.
func TestSelfHostedPresetAcceptsCustomEndpoints(t *testing.T) {
	t.Parallel()
	body := `
server:
  addr: ":0"
database:
  path: "/tmp/x.db"
instances:
  - name: magpie
    preset: magpie
    api_key: "k"
    allow_private_upstream: true
    endpoints:
      - {protocol: openai, base_url: "http://192.168.1.10:3425/v1"}
      - {protocol: anthropic, base_url: "http://192.168.1.10:3425"}
    models: [deepseek/deepseek-chat]
models:
  - name: deepseek-chat
    instances:
      - {name: magpie, upstream: deepseek/deepseek-chat}
`
	cfg, err := Load(writeConfig(t, body))
	if err != nil {
		t.Fatal(err)
	}
	eps := cfg.Instances[0].Endpoints
	if len(eps) != 2 || eps[0].BaseURL != "http://192.168.1.10:3425/v1" ||
		eps[1].BaseURL != "http://192.168.1.10:3425" {
		t.Fatalf("endpoints = %+v", eps)
	}
}

// TestSelfHostedPresetDefaultsToLoopback checks that leaving the endpoints out
// keeps the compiled default.
func TestSelfHostedPresetDefaultsToLoopback(t *testing.T) {
	t.Parallel()
	body := `
server:
  addr: ":0"
database:
  path: "/tmp/x.db"
instances:
  - name: magpie
    preset: magpie
    api_key: "k"
    allow_private_upstream: true
    models: [deepseek/deepseek-chat]
`
	cfg, err := Load(writeConfig(t, body))
	if err != nil {
		t.Fatal(err)
	}
	eps := cfg.Instances[0].Endpoints
	if len(eps) != 2 || eps[0].BaseURL != "http://127.0.0.1:3425/v1" ||
		eps[1].BaseURL != "http://127.0.0.1:3425" {
		t.Fatalf("endpoints = %+v", eps)
	}
}

// TestSelfHostedPresetRequiresPrivateOptIn keeps the SSRF guard explicit: the
// loopback default is rejected until the instance opts in.
func TestSelfHostedPresetRequiresPrivateOptIn(t *testing.T) {
	t.Parallel()
	body := `
server:
  addr: ":0"
database:
  path: "/tmp/x.db"
instances:
  - name: magpie
    preset: magpie
    api_key: "k"
    models: [deepseek/deepseek-chat]
`
	_, err := Load(writeConfig(t, body))
	if err == nil || !strings.Contains(err.Error(), "allow_private_upstream") {
		t.Fatalf("expected private-address error, got %v", err)
	}
}

func TestPresetModelsEndpointFromEndpoints(t *testing.T) {
	t.Parallel()
	endpoint, protocol, err := PresetModelsEndpointFromEndpoints([]Endpoint{
		{Protocol: ProtocolOpenAI, BaseURL: "http://127.0.0.1:3425/v1/"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if protocol != ProtocolOpenAI || endpoint != "http://127.0.0.1:3425/v1/models" {
		t.Fatalf("openai = %q %q", protocol, endpoint)
	}

	endpoint, protocol, err = PresetModelsEndpointFromEndpoints([]Endpoint{
		{Protocol: ProtocolAnthropic, BaseURL: "http://127.0.0.1:3425/"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if protocol != ProtocolAnthropic || endpoint != "http://127.0.0.1:3425/v1/models" {
		t.Fatalf("anthropic = %q %q", protocol, endpoint)
	}

	if _, _, err := PresetModelsEndpointFromEndpoints(nil); err == nil {
		t.Fatal("expected an error for an empty endpoint list")
	}
}

func TestUnknownPresetRejected(t *testing.T) {
	body := strings.Replace(minimal,
		`    api_key: "k"`, "    preset: nope\n    api_key: \"k\"", 1)
	body = strings.Replace(body, "    openai_base_url: https://example.com/v1\n", "", 1)
	_, err := Load(writeConfig(t, body))
	if err == nil || !strings.Contains(err.Error(), "unknown preset") {
		t.Fatalf("expected preset error, got %v", err)
	}
}

func TestLegacyProviderFormIsRejectedWithHint(t *testing.T) {
	body := strings.Replace(minimal, "    api_key: \"k\"\n    models: [m]\n    openai_base_url: https://example.com/v1\n",
		"    keys: [\"k\"]\n    endpoints: []\n", 1)
	_, err := Load(writeConfig(t, body))
	if err == nil || !strings.Contains(err.Error(), "keys/endpoints form was removed") {
		t.Fatalf("expected legacy hint, got %v", err)
	}
}

func TestPricingSectionIsRejectedWithHint(t *testing.T) {
	t.Parallel()
	body := minimal + `
pricing:
  m:
    input_per_mtok: 0.3
    output_per_mtok: 1.2
`
	_, err := Load(writeConfig(t, body))
	if err == nil || !strings.Contains(err.Error(), "pricing section was removed") {
		t.Fatalf("expected pricing hint, got %v", err)
	}
}

// ---- instance + model form ----

const topologyConfig = `
server:
  addr: ":0"
database:
  path: "/tmp/x.db"
instances:
  - name: cn-a
    api_key: "k-a"
    endpoints:
      - {protocol: openai, base_url: "https://api.minimax.cn/v1"}
      - {protocol: anthropic, base_url: "https://api.minimax.cn/anthropic"}
    models: [MiniMax-M3.1-Flash]
    max_fails: 2
    cooldown_secs: 10
  - name: cn-b
    api_key: "k-b"
    endpoints:
      - {protocol: openai, base_url: "https://api.minimax.cn/v1"}
    models: [MiniMax-M3.1-Flash]
models:
  - name: MiniMax-M3.1-Flash
    instances:
      - {name: cn-a, upstream: MiniMax-M3.1-Flash, priority: 0}
      - {name: cn-b, upstream: MiniMax-M3.1-Flash, priority: 1}
`

func TestTopologyFormLoads(t *testing.T) {
	cfg, err := Load(writeConfig(t, topologyConfig))
	if err != nil {
		t.Fatal(err)
	}
	if len(cfg.Instances) != 2 || len(cfg.Models) != 1 {
		t.Fatalf("instances=%v models=%v", cfg.Instances, cfg.Models)
	}
	if cfg.Instances[0].MaxFails != 2 || cfg.Instances[0].CooldownSecs != 10 {
		t.Fatalf("breaker params = %+v", cfg.Instances[0])
	}
	if len(cfg.Models[0].Instances) != 2 {
		t.Fatalf("model instances = %v", cfg.Models[0].Instances)
	}
}

func TestModelCandidatesAreSortedByPriority(t *testing.T) {
	body := strings.Replace(topologyConfig,
		"      - {name: cn-a, upstream: MiniMax-M3.1-Flash, priority: 0}\n      - {name: cn-b, upstream: MiniMax-M3.1-Flash, priority: 1}",
		"      - {name: cn-b, upstream: MiniMax-M3.1-Flash, priority: 1}\n      - {name: cn-a, upstream: MiniMax-M3.1-Flash, priority: 0}", 1)
	cfg, err := Load(writeConfig(t, body))
	if err != nil {
		t.Fatal(err)
	}
	cands := cfg.Models[0].Instances
	if cands[0].Name != "cn-a" || cands[1].Name != "cn-b" {
		t.Fatalf("candidates not sorted by priority: %v", cands)
	}
}

func TestModelNameMustBeUnique(t *testing.T) {
	body := topologyConfig + `
  - name: MiniMax-M3.1-Flash
    instances:
      - {name: cn-a, upstream: MiniMax-M3.1-Flash}
`
	_, err := Load(writeConfig(t, body))
	if err == nil || !strings.Contains(err.Error(), "duplicate model") {
		t.Fatalf("expected duplicate model error, got %v", err)
	}
}

func TestModelMustReferenceAnExistingInstance(t *testing.T) {
	body := strings.Replace(topologyConfig, "{name: cn-b, upstream: MiniMax-M3.1-Flash, priority: 1}", "{name: nope, upstream: MiniMax-M3.1-Flash, priority: 1}", 1)
	_, err := Load(writeConfig(t, body))
	if err == nil || !strings.Contains(err.Error(), "does not exist") {
		t.Fatalf("expected unknown instance error, got %v", err)
	}
}

func TestModelCannotListTheSameInstanceTwice(t *testing.T) {
	body := strings.Replace(topologyConfig, "{name: cn-b, upstream: MiniMax-M3.1-Flash, priority: 1}", "{name: cn-a, upstream: MiniMax-M3.1-Flash, priority: 1}", 1)
	_, err := Load(writeConfig(t, body))
	if err == nil || !strings.Contains(err.Error(), "listed twice") {
		t.Fatalf("expected duplicate instance error, got %v", err)
	}
}

func TestUnsupportedStrategyRejected(t *testing.T) {
	for _, valid := range []string{StrategyFailover, StrategyRoundRobin, StrategyLeastUsed, StrategySticky} {
		body := strings.Replace(topologyConfig, "  - name: MiniMax-M3.1-Flash",
			"  - name: MiniMax-M3.1-Flash\n    strategy: "+valid, 1)
		if _, err := Load(writeConfig(t, body)); err != nil {
			t.Fatalf("strategy %q should be supported, got %v", valid, err)
		}
	}
	body := strings.Replace(topologyConfig, "  - name: MiniMax-M3.1-Flash",
		"  - name: MiniMax-M3.1-Flash\n    strategy: weighted_random", 1)
	_, err := Load(writeConfig(t, body))
	if err == nil || !strings.Contains(err.Error(), "not supported") {
		t.Fatalf("expected strategy error, got %v", err)
	}
}

func TestInstanceNameMustBeUnique(t *testing.T) {
	body := strings.Replace(topologyConfig, "models:\n  - name: MiniMax-M3.1-Flash",
		"  - name: cn-a\n    api_key: \"k-c\"\n    models: [MiniMax-M3.1-Flash]\n    endpoints:\n"+
			"      - {protocol: openai, base_url: \"https://example.com/v1\"}\n"+
			"models:\n  - name: MiniMax-M3.1-Flash", 1)
	_, err := Load(writeConfig(t, body))
	if err == nil || !strings.Contains(err.Error(), "duplicate instance") {
		t.Fatalf("expected duplicate instance error, got %v", err)
	}
}

func TestInstanceRequiresModels(t *testing.T) {
	body := strings.Replace(topologyConfig, "    models: [MiniMax-M3.1-Flash]\n    max_fails: 2",
		"    max_fails: 2", 1)
	_, err := Load(writeConfig(t, body))
	if err == nil || !strings.Contains(err.Error(), "at least one supported model") {
		t.Fatalf("expected models error, got %v", err)
	}
}

func TestInstanceModelsAreSortedAndDeduplicated(t *testing.T) {
	body := `
server:
  addr: ":0"
database:
  path: "/tmp/x.db"
instances:
  - name: only
    api_key: "k"
    endpoints:
      - {protocol: openai, base_url: "https://example.com/v1"}
    models: [z-model, a-model, z-model]
`
	cfg, err := Load(writeConfig(t, body))
	if err != nil {
		t.Fatal(err)
	}
	got := cfg.Instances[0].Models
	if len(got) != 2 || got[0] != "a-model" || got[1] != "z-model" {
		t.Fatalf("models = %v", got)
	}
}

func TestModelUpstreamMustBeDeclaredByEveryCandidate(t *testing.T) {
	body := strings.Replace(topologyConfig, "    models: [MiniMax-M3.1-Flash]\nmodels:",
		"    models: [other-model]\nmodels:", 1)
	_, err := Load(writeConfig(t, body))
	if err == nil || !strings.Contains(err.Error(), "does not declare upstream model") {
		t.Fatalf("expected declaration error, got %v", err)
	}
}

func TestDeclaredUpstreamMatchesAlias(t *testing.T) {
	// The declaration is matched against the upstream name, not the public
	// model name, because that is what the vendor receives.
	body := `
server:
  addr: ":0"
database:
  path: "/tmp/x.db"
instances:
  - name: glm
    api_key: "k"
    endpoints:
      - {protocol: openai, base_url: "https://example.com/v1"}
    models: [glm-4.6]
models:
  - name: claude-sonnet-4-5
    instances:
      - {name: glm, upstream: glm-4.6}
`
	if _, err := Load(writeConfig(t, body)); err != nil {
		t.Fatalf("upstream alias should match the declaration: %v", err)
	}

	body = strings.Replace(body, "models: [glm-4.6]", "models: [claude-sonnet-4-5]", 1)
	_, err := Load(writeConfig(t, body))
	if err == nil || !strings.Contains(err.Error(), "does not declare upstream model") {
		t.Fatalf("public name must not satisfy the declaration: %v", err)
	}
}

func TestCandidatesMayUseDifferentUpstreams(t *testing.T) {
	t.Parallel()
	body := `
server:
  addr: ":0"
database:
  path: "/tmp/x.db"
instances:
  - name: a
    api_key: "k"
    endpoints:
      - {protocol: openai, base_url: "https://a/v1"}
    models: [glm-4.6]
  - name: b
    api_key: "k"
    endpoints:
      - {protocol: openai, base_url: "https://b/v1"}
    models: [glm-5.3-flash]
models:
  - name: glm-5.3-flash
    instances:
      - {name: a, upstream: glm-4.6, priority: 0}
      - {name: b, upstream: glm-5.3-flash, priority: 1}
`
	cfg, err := Load(writeConfig(t, body))
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	eff, err := cfg.Effective()
	if err != nil {
		t.Fatalf("effective: %v", err)
	}
	cands := eff.Models[0].Instances
	if len(cands) != 2 || cands[0].Upstream != "glm-4.6" || cands[1].Upstream != "glm-5.3-flash" {
		t.Fatalf("candidates = %+v", cands)
	}
}

func TestCandidateUpstreamIsRequired(t *testing.T) {
	t.Parallel()
	body := `
server:
  addr: ":0"
database:
  path: "/tmp/x.db"
instances:
  - name: a
    api_key: "k"
    endpoints:
      - {protocol: openai, base_url: "https://a/v1"}
    models: [u]
models:
  - name: m
    instances:
      - {name: a}
`
	_, err := Load(writeConfig(t, body))
	if err == nil || !strings.Contains(err.Error(), "upstream model is required") {
		t.Fatalf("expected a required-upstream error, got %v", err)
	}
}

func TestInstanceEndpointProtocolMustBeKnown(t *testing.T) {
	body := strings.Replace(topologyConfig, "{protocol: openai, base_url: \"https://api.minimax.cn/v1\"}",
		"{protocol: grpc, base_url: \"https://api.minimax.cn/v1\"}", 1)
	_, err := Load(writeConfig(t, body))
	if err == nil || !strings.Contains(err.Error(), "unknown protocol") {
		t.Fatalf("expected protocol error, got %v", err)
	}
}

func TestPresetInstanceExpandsEndpoints(t *testing.T) {
	body := `
server:
  addr: ":0"
database:
  path: "/tmp/x.db"
instances:
  - name: mm
    preset: minimax-code
    api_key: "k"
    models: [MiniMax-M4]
models:
  - name: MiniMax-M4
    instances:
      - {name: mm, upstream: MiniMax-M4}
`
	cfg, err := Load(writeConfig(t, body))
	if err != nil {
		t.Fatal(err)
	}
	if len(cfg.Instances[0].Endpoints) != 1 {
		t.Fatalf("preset endpoints = %v", cfg.Instances[0].Endpoints)
	}
	if cfg.Instances[0].Endpoints[0].Protocol != ProtocolAnthropic ||
		cfg.Instances[0].Endpoints[0].BaseURL != "https://agent.minimax.cn/mavis/api/v1/llm" {
		t.Fatalf("preset url = %+v", cfg.Instances[0].Endpoints[0])
	}
}

func TestWorkBuddyPresetInstanceExpandsEndpoint(t *testing.T) {
	body := `
server:
  addr: ":0"
database:
  path: "/tmp/x.db"
instances:
  - name: wb
    preset: workbuddy
    api_key: "k"
    models: [hy4.1-flash]
models:
  - name: hy4-flash
    instances:
      - {name: wb, upstream: hy4.1-flash}
`
	cfg, err := Load(writeConfig(t, body))
	if err != nil {
		t.Fatal(err)
	}
	if len(cfg.Instances[0].Endpoints) != 1 {
		t.Fatalf("preset endpoints = %v", cfg.Instances[0].Endpoints)
	}
	ep := cfg.Instances[0].Endpoints[0]
	if ep.Protocol != ProtocolOpenAI || ep.BaseURL != "https://www.workbuddy.cn/v2" {
		t.Fatalf("preset endpoint = %+v", ep)
	}
}

func TestPresetInstanceRejectsCustomEndpoints(t *testing.T) {
	body := `
server:
  addr: ":0"
database:
  path: "/tmp/x.db"
instances:
  - name: mm
    preset: minimax-code
    api_key: "k"
    endpoints:
      - {protocol: openai, base_url: "https://example.com/v1"}
    models: [MiniMax-M4]
models:
  - name: MiniMax-M4
    instances:
      - {name: mm, upstream: MiniMax-M4}
`
	_, err := Load(writeConfig(t, body))
	if err == nil || !strings.Contains(err.Error(), "supplies its own endpoints") {
		t.Fatalf("expected preset endpoint error, got %v", err)
	}
}

func TestPresetModelsEndpoint(t *testing.T) {
	t.Parallel()
	cases := map[string]struct {
		url      string
		protocol string
	}{
		"minimax-code": {url: "https://agent.minimax.cn/mavis/api/v1/llm/v1/models", protocol: ProtocolAnthropic},
		"workbuddy":    {url: "https://www.workbuddy.cn/v2/models", protocol: ProtocolOpenAI},
	}
	for id, want := range cases {
		got, protocol, err := PresetModelsEndpoint(id)
		if err != nil {
			t.Fatalf("preset %q: %v", id, err)
		}
		if got != want.url {
			t.Fatalf("preset %q endpoint = %q, want %q", id, got, want.url)
		}
		if protocol != want.protocol {
			t.Fatalf("preset %q protocol = %q, want %q", id, protocol, want.protocol)
		}
	}
	if _, _, err := PresetModelsEndpoint("missing"); err == nil {
		t.Fatal("expected an error for an unknown preset")
	}
}

// TestLegacyProviderExpandsToInstanceAndModel proves the old configuration
// form keeps working and produces the same routing shape.
func TestLegacyProviderExpandsToInstanceAndModel(t *testing.T) {
	cfg, err := Load(writeConfig(t, minimal))
	if err != nil {
		t.Fatal(err)
	}
	eff, err := cfg.Effective()
	if err != nil {
		t.Fatal(err)
	}
	if len(eff.Instances) != 1 || len(eff.Models) != 1 {
		t.Fatalf("effective = %+v", eff)
	}
	if eff.Models[0].Name != "m" || eff.Models[0].Instances[0].Upstream != "m" {
		t.Fatalf("model = %+v", eff.Models[0])
	}
	if len(eff.Models[0].Instances) != 1 || eff.Models[0].Instances[0].Instance != "p" {
		t.Fatalf("candidates = %+v", eff.Models[0].Instances)
	}
}

// TestEmptyTopologyIsAccepted: a configuration without any upstream is
// legal. The gateway starts with an empty routing table and the operator
// adds the instances in the console.
func TestEmptyTopologyIsAccepted(t *testing.T) {
	t.Parallel()
	body := `
server:
  addr: ":0"
database:
  path: "/tmp/x.db"
`
	cfg, err := Load(writeConfig(t, body))
	if err != nil {
		t.Fatalf("an empty topology must load: %v", err)
	}
	if len(cfg.Instances) != 0 || len(cfg.Models) != 0 {
		t.Fatalf("topology = %+v / %+v", cfg.Instances, cfg.Models)
	}
	eff, err := cfg.Effective()
	if err != nil {
		t.Fatalf("effective: %v", err)
	}
	if len(eff.Instances) != 0 || len(eff.Models) != 0 {
		t.Fatalf("effective = %+v", eff)
	}
}

// TestModelWithoutInstanceIsRejected: dropping the empty topology does not
// weaken the checks. A model that points at an instance nobody declared is
// still a configuration error.
func TestModelWithoutInstanceIsRejected(t *testing.T) {
	t.Parallel()
	body := `
server:
  addr: ":0"
database:
  path: "/tmp/x.db"
models:
  - name: m
    instances:
      - name: missing
        upstream: m
`
	_, err := Load(writeConfig(t, body))
	if err == nil || !strings.Contains(err.Error(), "does not exist") {
		t.Fatalf("expected instance error, got %v", err)
	}
}

// TestAdminEnabledDefaultsToOpen: a config file that predates the option
// keeps the management surface open.
func TestAdminEnabledDefaultsToOpen(t *testing.T) {
	t.Parallel()
	cfg, err := Load(writeConfig(t, minimal))
	if err != nil {
		t.Fatal(err)
	}
	if !cfg.Server.AdminIsEnabled() {
		t.Fatal("the management surface should be open by default")
	}
}

// TestAdminEnabledCanBeClosed: admin_enabled: false is the emergency switch
// that shuts the console down.
func TestAdminEnabledCanBeClosed(t *testing.T) {
	t.Parallel()
	body := strings.Replace(minimal, `  addr: ":0"`,
		"  addr: \":0\"\n  admin_enabled: false", 1)
	cfg, err := Load(writeConfig(t, body))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Server.AdminIsEnabled() {
		t.Fatal("admin_enabled: false should close the management surface")
	}

	body = strings.Replace(minimal, `  addr: ":0"`,
		"  addr: \":0\"\n  admin_enabled: true", 1)
	cfg, err = Load(writeConfig(t, body))
	if err != nil {
		t.Fatal(err)
	}
	if !cfg.Server.AdminIsEnabled() {
		t.Fatal("admin_enabled: true should open the management surface")
	}
}

// TestFailoverStatusesAreSortedAndDeduplicated locks the shape of the extra
// retryable status codes: duplicates collapse and the list is ordered, so the
// routing table and the API view are stable.
func TestFailoverStatusesAreSortedAndDeduplicated(t *testing.T) {
	t.Parallel()
	body := `
server:
  addr: ":0"
database:
  path: "/tmp/x.db"
instances:
  - name: mm
    api_key: "k"
    endpoints:
      - {protocol: openai, base_url: https://example.com/v1}
    models: [m]
    failover_statuses: [500, 402, 402, 429]
models:
  - name: m
    instances:
      - {name: mm, upstream: m}
`
	cfg, err := Load(writeConfig(t, body))
	if err != nil {
		t.Fatal(err)
	}
	got := cfg.Instances[0].FailoverStatuses
	want := []int{402, 429, 500}
	if len(got) != len(want) {
		t.Fatalf("failover statuses = %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("failover statuses = %v, want %v", got, want)
		}
	}
}

// TestFailoverStatusesRejectNonErrorCodes: a 2xx or 3xx never describes a
// failed attempt, so accepting one would be a configuration mistake.
func TestFailoverStatusesRejectNonErrorCodes(t *testing.T) {
	t.Parallel()
	for _, code := range []string{"200", "302", "600"} {
		body := strings.Replace(`
instances:
  - name: mm
    api_key: "k"
    endpoints:
      - {protocol: openai, base_url: https://example.com/v1}
    models: [m]
    failover_statuses: [CODE]
models:
  - name: m
    instances:
      - {name: mm, upstream: m}
`, "CODE", code, 1)
		if _, err := Load(writeConfig(t, minimalServer+body)); err == nil {
			t.Fatalf("failover_statuses: [%s] should be rejected", code)
		}
	}
}

// TestSessionHeaderMustBeAValidHeaderName rejects names net/http would not
// accept, so a typo fails at load time instead of at the first upstream call.
func TestSessionHeaderMustBeAValidHeaderName(t *testing.T) {
	t.Parallel()
	body := `
instances:
  - name: oc
    api_key: "k"
    session_header: "bad header"
    endpoints:
      - {protocol: openai, base_url: https://example.com/v1}
    models: [m]
models:
  - name: m
    instances:
      - {name: oc, upstream: m}
`
	if _, err := Load(writeConfig(t, minimalServer+body)); err == nil {
		t.Fatal("session_header with a space should be rejected")
	}
}

// TestPresetSuppliesSessionHeader: MiniMax Code requires the header on every
// call, so the preset ships the name instead of every deployment typing it.
func TestPresetSuppliesSessionHeader(t *testing.T) {
	t.Parallel()
	body := `
instances:
  - name: mm
    preset: minimax-code
    api_key: "k"
    models: [MiniMax-M4]
models:
  - name: MiniMax-M4
    instances:
      - {name: mm, upstream: MiniMax-M4}
`
	cfg, err := Load(writeConfig(t, minimalServer+body))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Instances[0].SessionHeader != "X-Mavis-Session-Id" {
		t.Fatalf("session header = %q, want X-Mavis-Session-Id", cfg.Instances[0].SessionHeader)
	}
}

// minimalServer is the smallest valid server/database preamble for tests that
// only care about the instance block.
const minimalServer = `
server:
  addr: ":0"
database:
  path: "/tmp/x.db"
`
