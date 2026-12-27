package router

import (
	"testing"

	"github.com/pw/llmgw/internal/config"
	"github.com/pw/llmgw/internal/modelmeta"
)

func TestModelInfosExpandsMetadataPerProtocol(t *testing.T) {
	t.Parallel()
	cfg := &config.Config{
		Instances: []config.Instance{
			{
				Name:      "openai-only",
				APIKey:    "k1",
				Endpoints: []config.Endpoint{{Protocol: config.ProtocolOpenAI, BaseURL: "https://a/v1"}},
				Models:    []string{"shared"},
			},
			{
				Name:      "anthropic-only",
				APIKey:    "k2",
				Endpoints: []config.Endpoint{{Protocol: config.ProtocolAnthropic, BaseURL: "https://b/anthropic"}},
				Models:    []string{"claude-only"},
			},
		},
		Models: []config.Model{
			{
				Name: "shared",
				Metadata: modelmeta.Metadata{
					ContextLength:   1000,
					MaxOutputTokens: 100,
					Capabilities:    []string{"tools"},
					Protocols: map[string]modelmeta.Override{
						"openai": {MaxOutputTokens: 200},
					},
				},
				Instances: []config.ModelInstance{{Name: "openai-only", Upstream: "shared"}},
			},
			{
				Name:      "claude-only",
				Instances: []config.ModelInstance{{Name: "anthropic-only", Upstream: "claude-only"}},
			},
		},
	}
	r := New()
	if err := r.Reload(cfg); err != nil {
		t.Fatal(err)
	}

	openai := r.ModelInfos(config.ProtocolOpenAI)
	if len(openai) != 2 || openai[0].Name != "claude-only" || openai[1].Name != "shared" {
		t.Fatalf("openai infos = %+v", openai)
	}
	if openai[1].Metadata.MaxOutputTokens != 200 {
		t.Fatalf("openai override = %+v", openai[1].Metadata)
	}
	if openai[1].Metadata.Protocols != nil {
		t.Fatal("expanded metadata must not carry the protocol map")
	}

	anthropic := r.ModelInfos(config.ProtocolAnthropic)
	if len(anthropic) != 2 || anthropic[0].Name != "claude-only" || anthropic[1].Name != "shared" {
		t.Fatalf("anthropic infos = %+v", anthropic)
	}
	if !anthropic[0].Metadata.IsZero() {
		t.Fatalf("unexpected metadata = %+v", anthropic[0].Metadata)
	}
	if anthropic[1].Metadata.MaxOutputTokens != 100 {
		t.Fatalf("anthropic base metadata = %+v", anthropic[1].Metadata)
	}

	if got := r.ModelList(config.ProtocolOpenAI); len(got) != 2 || got[0] != "claude-only" || got[1] != "shared" {
		t.Fatalf("model list = %v", got)
	}
}
