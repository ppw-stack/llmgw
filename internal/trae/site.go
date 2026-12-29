// Package trae implements the Trae CN (trae.cn) internal endpoint client:
// browser OAuth loopback sign-in, ECDSA P-256 device-bound token renewal,
// model catalog discovery, v5 AES-256-GCM encrypted chat bridge (with v3
// fallback), credits quota lookup, and daily check-in.
package trae

// PresetID is the built-in preset identifier for Trae CN.
const PresetID = "trae-cn"

// Hosts and paths for Trae CN personal accounts.
const (
	DefaultWebHost     = "https://www.trae.cn"
	DefaultAuthHost    = "https://api.trae.cn"
	DefaultAPIHost     = "https://trae-api-cn.mchost.guru"
	DefaultBillingHost = "https://api5-normal.mchost.guru"

	DeviceExchangePath   = "/trae/api/v3/oauth/ExchangeToken"
	CloudIDEExchangePath = "/cloudide/api/v3/trae/oauth/ExchangeToken"

	BatchDetailParamPath = "/api/ide/v1/batch_get_detail_param"
	DetailParamPath      = "/api/ide/v1/get_detail_param"

	V5GeneratePath = "/api/agent/v5/generate"
	V5StopPath     = "/api/agent/v5/stop"
	V3ChatPath     = "/api/agent/v3/llm_utils_chat"

	CreditsUsagePath  = "/trae/api/v2/pay/ide_user_ent_usage"
	CheckinStatusPath = "/trae/api/v2/ug/checkin_credits/status"
	CheckinClaimPath  = "/trae/api/v2/ug/checkin_credits/claim"
)

// Client identity constants matching Trae CN's official desktop clients.
const (
	IDEClientID  = "ono9krqynydwx5"
	SOLOClientID = "en1oxy7wnw8j9n"
	AppID        = "6eefa01c-1036-4c7e-9ca5-d891f63bfcd8"
	DeviceBrand  = "All Series"

	PluginVersion     = "1.0.0"
	AuthIDEVersion    = "3.3.65"
	ClientVersion     = "0.1.69"
	ClientVersionCode = "20260917"
	IDEVersion        = "3.4.30"
	IDEVersionCode    = "20261201"
	V5Version         = "3.4.44"
	V5VersionCode     = "20261222"
)

// DeviceExchangeClient identifies one client identity accepted by
// /trae/api/v3/oauth/ExchangeToken.
type DeviceExchangeClient struct {
	ClientID string
	Platform string
	Version  string
}

// DeviceExchangeClients lists the client identities tried in order during
// device-bound token renewal.
var DeviceExchangeClients = []DeviceExchangeClient{
	{ClientID: SOLOClientID, Platform: "SOLO_PC", Version: "0.1.64"},
	{ClientID: IDEClientID, Platform: "IDE_PC", Version: "3.3.99"},
}

// ChatFunctions is the ordered list of agent functions probed for models.
var ChatFunctions = []string{
	"chat_v3",
	"solo_work_lite",
	"solo_agent",
	"solo_agent_lite",
	"solo_coder",
	"builder_v3",
	"builder",
}

// FallbackModels are the default Trae CN models exposed when live model
// discovery fails or before sign-in completes.
var FallbackModels = []string{
	"GLM-5.2",
	"GLM-5",
	"Kimi-K2.6",
	"Qwen-3.7-Plus",
	"DeepSeek-V4-Pro",
	"DeepSeek-V4-Flash",
}

// Site configures the target hosts for Trae CN. Fields may be overridden in
// tests to point at an httptest.Server.
type Site struct {
	WebHost     string
	AuthHost    string
	APIHost     string
	BillingHost string
}

// DefaultSite returns the production Trae CN site endpoints.
func DefaultSite() Site {
	return Site{
		WebHost:     DefaultWebHost,
		AuthHost:    DefaultAuthHost,
		APIHost:     DefaultAPIHost,
		BillingHost: DefaultBillingHost,
	}
}
