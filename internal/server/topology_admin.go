package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/pw/llmgw/internal/config"
	"github.com/pw/llmgw/internal/discovery"
	"github.com/pw/llmgw/internal/health"
	"github.com/pw/llmgw/internal/modelmeta"
	"github.com/pw/llmgw/internal/netproxy"
	"github.com/pw/llmgw/internal/preset"
	"github.com/pw/llmgw/internal/router"
	"github.com/pw/llmgw/internal/store"
)

// endpointInput is one protocol entrance of an instance.
type endpointInput struct {
	Protocol string `json:"protocol"`
	BaseURL  string `json:"base_url"`
}

// instanceInput is the write form of an instance.
type instanceInput struct {
	Name            string                `json:"name"`
	Preset          *string               `json:"preset"`
	APIKey          *string               `json:"api_key"`
	QuotaCredential *quotaCredentialInput `json:"quota_credential"`
	Endpoints       []endpointInput       `json:"endpoints"`
	Models          []string              `json:"models"`
	MaxFails        *int                  `json:"max_fails"`
	CooldownSecs    *int                  `json:"cooldown_secs"`
	TimeoutSecs     *int                  `json:"timeout_secs"`
	// AllowPrivateUpstream opts an instance into loopback/private endpoints.
	AllowPrivateUpstream bool `json:"allow_private_upstream"`
	// SessionHeader is the header the upstream needs for session affinity.
	SessionHeader *string `json:"session_header"`
	// FailoverStatuses are extra upstream status codes treated as retryable.
	FailoverStatuses []int `json:"failover_statuses"`
	// ProxyURL is the optional outbound proxy URL. On update, nil preserves the
	// stored proxy, "" clears it, and a non-empty value replaces it.
	ProxyURL *string `json:"proxy_url"`
	// MagpieWeb is the management page configuration of a magpie gateway. On
	// update, nil preserves the stored configuration, an object clears or
	// replaces it (both fields empty clears it).
	MagpieWeb *magpieWebInput `json:"magpie_web"`
	// WorkBuddyAutoCheckin enables daily check-in for the accounts of a
	// workbuddy preset instance. Nil keeps the stored value on update.
	WorkBuddyAutoCheckin *bool `json:"workbuddy_auto_checkin"`
	// WorkBuddyAutoTravel enables automatic Buddy (猫猫) travel dispatch.
	// Nil keeps the stored value on update.
	WorkBuddyAutoTravel *bool `json:"workbuddy_auto_travel"`
	// MiniMaxCodeAutoCheckin enables daily check-in for a minimax-code preset
	// instance. Nil keeps the stored value on update.
	MiniMaxCodeAutoCheckin *bool `json:"minimax_code_auto_checkin"`
	// TraeAutoCheckin enables daily check-in for a trae-cn preset instance.
	// Nil keeps the stored value on update.
	TraeAutoCheckin *bool `json:"trae_auto_checkin"`
	// LoomyAutoCheckin enables daily website check-in for a loomy preset
	// instance. Nil keeps the stored value on update.
	LoomyAutoCheckin *bool `json:"loomy_auto_checkin"`
	// AtomCodeAutoCheckin enables daily CodingPlan check-in/re-claim for an
	// atomcode preset instance. Nil keeps the stored value on update.
	AtomCodeAutoCheckin *bool `json:"atomcode_auto_checkin"`
	// AutoClawAutoCheckin enables daily check-in card claiming for an
	// autoclaw-cn preset instance. Nil keeps the stored value on update.
	AutoClawAutoCheckin *bool `json:"autoclaw_auto_checkin"`
}

// magpieWebInput is the write form of the magpie management page
// configuration. The key is only written, never read back.
type magpieWebInput struct {
	URL string `json:"url"`
	Key string `json:"key"`
}

// magpieWebView is the read form of the magpie management page: the address
// is safe to show, the key stays masked.
type magpieWebView struct {
	URL     string `json:"url"`
	KeyHint string `json:"key_hint,omitempty"`
}

// quotaCredentialInput is the write form of the extra credential some
// vendors need to read the subscription quota. The secret is only written,
// never read back.
type quotaCredentialInput struct {
	AccessKeyID     string `json:"access_key_id"`
	SecretAccessKey string `json:"secret_access_key"`
}

// quotaCredentialView is the read form of the quota credential: the access
// key id identifies the credential, the secret stays masked.
type quotaCredentialView struct {
	AccessKeyID string `json:"access_key_id,omitempty"`
	SecretHint  string `json:"secret_hint,omitempty"`
}

// instanceView is the read form of an instance.
type instanceView struct {
	ID              int64                `json:"id"`
	Name            string               `json:"name"`
	Preset          string               `json:"preset,omitempty"`
	PresetName      string               `json:"preset_name,omitempty"`
	Source          string               `json:"source"`
	DocsURL         string               `json:"docs_url,omitempty"`
	KeyHint         string               `json:"key_hint"`
	QuotaCredential *quotaCredentialView `json:"quota_credential,omitempty"`
	Endpoints       []endpointView       `json:"endpoints"`
	Models          []string             `json:"models"`
	MaxFails        int                  `json:"max_fails"`
	CooldownSecs    int                  `json:"cooldown_secs"`
	TimeoutSecs     int                  `json:"timeout_secs"`
	// AllowPrivateUpstream is the instance's loopback/private opt-in.
	AllowPrivateUpstream bool `json:"allow_private_upstream"`
	// SessionHeader mirrors the instance field.
	SessionHeader string `json:"session_header,omitempty"`
	// FailoverStatuses mirrors the instance field.
	FailoverStatuses []int `json:"failover_statuses"`
	// ProxyURL is the redacted proxy URL safe for display.
	ProxyURL string `json:"proxy_url,omitempty"`
	// ProxyHasAuth reports whether the stored proxy URL carries a password.
	ProxyHasAuth bool `json:"proxy_has_auth,omitempty"`
	// MagpieWeb describes the configured management page of a magpie
	// gateway, when the instance has one.
	MagpieWeb *magpieWebView `json:"magpie_web,omitempty"`
	// WorkBuddy is the login state of a workbuddy preset instance.
	WorkBuddy *workBuddyAuthView `json:"workbuddy_auth,omitempty"`
	// WorkBuddyAutoCheckin reports whether daily check-in is enabled.
	WorkBuddyAutoCheckin bool `json:"workbuddy_auto_checkin"`
	// WorkBuddyAutoTravel reports whether automatic Buddy travel is enabled.
	WorkBuddyAutoTravel bool `json:"workbuddy_auto_travel"`
	// MiniMaxCode is the OAuth login state of a minimax-code preset instance.
	MiniMaxCode *miniMaxCodeAuthView `json:"minimax_code_auth,omitempty"`
	// MiniMaxCodeAutoCheckin reports whether daily MiniMax Code check-in is enabled.
	MiniMaxCodeAutoCheckin bool `json:"minimax_code_auto_checkin"`
	// MiniMaxCodeLastCheckinDate is the last successful check-in day.
	MiniMaxCodeLastCheckinDate string `json:"minimax_code_last_checkin_date,omitempty"`
	// Trae is the login state of a trae-cn preset instance.
	Trae *traeAuthView `json:"trae_auth,omitempty"`
	// TraeAutoCheckin reports whether daily Trae CN check-in is enabled.
	TraeAutoCheckin bool `json:"trae_auto_checkin"`
	// TraeLastCheckinDate is the last settled Trae CN check-in day.
	TraeLastCheckinDate string `json:"trae_last_checkin_date,omitempty"`
	// Loomy is the multi-account pool state of a loomy preset instance.
	Loomy *loomyAuthView `json:"loomy_auth,omitempty"`
	// LoomyAutoCheckin reports whether daily Loomy website check-in is enabled.
	LoomyAutoCheckin bool `json:"loomy_auto_checkin"`
	// AtomCode is the multi-account pool state of an atomcode preset instance.
	AtomCode *atomCodeAuthView `json:"atomcode_auth,omitempty"`
	// AtomCodeAutoCheckin reports whether daily AtomCode check-in is enabled.
	AtomCodeAutoCheckin bool `json:"atomcode_auto_checkin"`
	// AtomCodeLastCheckinDate is the last settled AtomCode check-in day.
	AtomCodeLastCheckinDate string `json:"atomcode_last_checkin_date,omitempty"`
	// AutoClaw is the multi-account pool state of an autoclaw-cn preset instance.
	AutoClaw *autoClawAuthView `json:"autoclaw_auth,omitempty"`
	// AutoClawAutoCheckin reports whether daily AutoClaw CN check-in is enabled.
	AutoClawAutoCheckin bool `json:"autoclaw_auto_checkin"`
	// Breaker reports the live circuit-breaker state of this instance.
	Breaker   *health.Status `json:"breaker,omitempty"`
	CreatedAt string         `json:"created_at"`
	UpdatedAt string         `json:"updated_at"`
}

type endpointView struct {
	Protocol string `json:"protocol"`
	BaseURL  string `json:"base_url"`
}

// modelInstanceInput binds a model to one concrete upstream model of an
// instance.
type modelInstanceInput struct {
	Instance string            `json:"instance"`
	Upstream string            `json:"upstream"`
	Priority int               `json:"priority"`
	Windows  []timeWindowInput `json:"windows"`
}

// timeWindowInput is one time range of a candidate.
type timeWindowInput struct {
	Start    string `json:"start"`
	End      string `json:"end"`
	Priority *int   `json:"priority"`
	Only     bool   `json:"only"`
}

// modelInput is the write form of a model.
type modelInput struct {
	Name      string               `json:"name"`
	Strategy  string               `json:"strategy"`
	Metadata  modelmeta.Metadata   `json:"metadata,omitempty"`
	Instances []modelInstanceInput `json:"instances"`
}

// modelView is the read form of a model.
type modelView struct {
	ID        int64                `json:"id"`
	Name      string               `json:"name"`
	Strategy  string               `json:"strategy"`
	Metadata  modelmeta.Metadata   `json:"metadata,omitempty"`
	Instances []modelInstanceInput `json:"instances"`
	// Timezone is the timezone the time windows are evaluated in.
	Timezone string `json:"timezone"`
	// ServerTime is the moment the effective candidates were computed.
	ServerTime string `json:"server_time"`
	// Effective lists the candidates in the order they are tried right now.
	Effective []effectiveCandidate `json:"effective_candidates"`
	CreatedAt string               `json:"created_at"`
	UpdatedAt string               `json:"updated_at"`
}

// effectiveCandidate is the routing state of one candidate at the moment the
// model view was built.
type effectiveCandidate struct {
	Instance string `json:"instance"`
	// Upstream is the model name the candidate sends to the instance.
	Upstream string `json:"upstream"`
	// Priority is the priority that applies right now.
	Priority int `json:"priority"`
	// BasePriority is the priority the candidate is configured with.
	BasePriority int `json:"base_priority"`
	// Active reports whether the candidate may serve the model right now.
	Active bool `json:"active"`
	// Window describes the time window that is active right now.
	Window string `json:"window,omitempty"`
	// QuotaDegraded reports whether the instance is demoted due to exhausted quota.
	QuotaDegraded bool `json:"quota_degraded,omitempty"`
	// QuotaUsedPct is the peak cached quota usage percentage when known.
	QuotaUsedPct *float64 `json:"quota_used_pct,omitempty"`
}

func (s *Server) adminInstances(w http.ResponseWriter, r *http.Request, id *adminIdentity, rawID string) {
	if rawID == "" {
		switch r.Method {
		case http.MethodGet:
			s.listInstances(w, r)
		case http.MethodPost:
			s.createInstance(w, r, id)
		default:
			writeAdminError(w, http.StatusMethodNotAllowed, "method not allowed")
		}
		return
	}
	if rawID == "test" {
		s.adminTestInstanceDraft(w, r)
		return
	}
	if strings.HasSuffix(rawID, "/test") {
		instanceID, ok := parseID(strings.TrimSuffix(rawID, "/test"))
		if !ok {
			writeAdminError(w, http.StatusBadRequest, "invalid instance id")
			return
		}
		s.adminTestSavedInstance(w, r, instanceID)
		return
	}
	if strings.HasSuffix(rawID, "/reset-breaker") {
		instanceID, ok := parseID(strings.TrimSuffix(rawID, "/reset-breaker"))
		if !ok {
			writeAdminError(w, http.StatusBadRequest, "invalid instance id")
			return
		}
		s.adminResetInstanceBreaker(w, r, id, instanceID)
		return
	}
	if idx := strings.Index(rawID, "/workbuddy/"); idx > 0 {
		instanceID, ok := parseID(rawID[:idx])
		if !ok {
			writeAdminError(w, http.StatusBadRequest, "invalid instance id")
			return
		}
		s.adminWorkBuddy(w, r, id, instanceID, rawID[idx+len("/workbuddy/"):])
		return
	}
	if idx := strings.Index(rawID, "/minimax-code/"); idx > 0 {
		instanceID, ok := parseID(rawID[:idx])
		if !ok {
			writeAdminError(w, http.StatusBadRequest, "invalid instance id")
			return
		}
		s.adminMiniMaxCode(w, r, id, instanceID, rawID[idx+len("/minimax-code/"):])
		return
	}
	if idx := strings.Index(rawID, "/loomy/"); idx > 0 {
		instanceID, ok := parseID(rawID[:idx])
		if !ok {
			writeAdminError(w, http.StatusBadRequest, "invalid instance id")
			return
		}
		s.adminLoomy(w, r, id, instanceID, rawID[idx+len("/loomy/"):])
		return
	}
	if idx := strings.Index(rawID, "/autoclaw/"); idx > 0 {
		instanceID, ok := parseID(rawID[:idx])
		if !ok {
			writeAdminError(w, http.StatusBadRequest, "invalid instance id")
			return
		}
		s.adminAutoClaw(w, r, id, instanceID, rawID[idx+len("/autoclaw/"):])
		return
	}
	if idx := strings.Index(rawID, "/trae/"); idx > 0 {
		instanceID, ok := parseID(rawID[:idx])
		if !ok {
			writeAdminError(w, http.StatusBadRequest, "invalid instance id")
			return
		}
		s.adminTrae(w, r, id, instanceID, rawID[idx+len("/trae/"):])
		return
	}
	if idx := strings.Index(rawID, "/atomcode/"); idx > 0 {
		instanceID, ok := parseID(rawID[:idx])
		if !ok {
			writeAdminError(w, http.StatusBadRequest, "invalid instance id")
			return
		}
		s.adminAtomCode(w, r, id, instanceID, rawID[idx+len("/atomcode/"):])
		return
	}
	instanceID, ok := parseID(rawID)
	if !ok {
		writeAdminError(w, http.StatusBadRequest, "invalid instance id")
		return
	}
	switch r.Method {
	case http.MethodPut:
		s.updateInstance(w, r, id, instanceID)
	case http.MethodDelete:
		s.deleteInstance(w, r, id, instanceID)
	default:
		writeAdminError(w, http.StatusMethodNotAllowed, "method not allowed")
	}
}

func (s *Server) adminModels(w http.ResponseWriter, r *http.Request, id *adminIdentity, rawID string) {
	if rawID == "" {
		switch r.Method {
		case http.MethodGet:
			s.listModels(w, r)
		case http.MethodPost:
			s.createModel(w, r, id)
		default:
			writeAdminError(w, http.StatusMethodNotAllowed, "method not allowed")
		}
		return
	}
	modelID, ok := parseID(rawID)
	if !ok {
		writeAdminError(w, http.StatusBadRequest, "invalid model id")
		return
	}
	switch r.Method {
	case http.MethodPut:
		s.updateModel(w, r, id, modelID)
	case http.MethodDelete:
		s.deleteModel(w, r, id, modelID)
	default:
		writeAdminError(w, http.StatusMethodNotAllowed, "method not allowed")
	}
}

func (s *Server) adminInstancePresets(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeAdminError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	writeJSON(w, http.StatusOK, preset.All())
}

// presetModelsTimeout bounds one model-list query made from the console.
const presetModelsTimeout = 10 * time.Second

// presetModelsEndpoint is a variable so tests can point the handler at a local
// server without reaching a real provider.
var presetModelsEndpoint = config.PresetModelsEndpoint

type presetModelsInput struct {
	// InstanceID reuses a saved instance's stored API key, endpoints and
	// proxy. It lets the console refresh the model list without asking the
	// operator to paste the key again.
	InstanceID *int64 `json:"instance_id,omitempty"`
	Preset     string `json:"preset"`
	APIKey     string `json:"api_key"`
	ProxyURL   string `json:"proxy_url"`
	// Endpoints carry the operator-supplied address of a self-hosted preset.
	// They are ignored for a preset with compiled URLs.
	Endpoints []endpointInput `json:"endpoints,omitempty"`
	// AllowPrivateUpstream lets a self-hosted preset on loopback or a private
	// network answer the model-list query.
	AllowPrivateUpstream bool `json:"allow_private_upstream,omitempty"`
}

type presetModelsView struct {
	Models    []discovery.Candidate `json:"models"`
	Suggested []string              `json:"suggested"`
	Warning   string                `json:"warning,omitempty"`
}

// presetModelsEndpointFor resolves the model-list endpoint of one preset. A
// compiled preset uses its catalog URL; a self-hosted preset uses the
// endpoints the console submitted, after the same validation an instance
// goes through.
func presetModelsEndpointFor(pr preset.Preset, endpoints []endpointInput, allowPrivate bool) (string, string, error) {
	if !pr.SelfHosted {
		return presetModelsEndpoint(pr.ID)
	}
	raw := make([]config.Endpoint, 0, len(endpoints))
	for _, ep := range endpoints {
		raw = append(raw, config.Endpoint{
			Protocol: strings.TrimSpace(ep.Protocol),
			BaseURL:  strings.TrimSpace(ep.BaseURL),
		})
	}
	resolved, err := resolveTestEndpoints(pr.ID, raw, allowPrivate)
	if err != nil {
		return "", "", fmt.Errorf("resolve preset %q endpoints: %w", pr.ID, err)
	}
	return config.PresetModelsEndpointFromEndpoints(resolved)
}

// adminPresetModels queries the model list of a built-in preset. When
// instance_id is supplied and no new key is sent, the instance's stored key,
// endpoints and proxy are reused so a saved access point can refresh its
// candidates without re-entering the secret.
//
// The query goes through the connectivity-test client, so the address guard
// of an instance test applies: a host whose name looks public but resolves to
// a loopback or private address is refused unless allow_private_upstream is
// set, exactly like the host name itself.
func (s *Server) adminPresetModels(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeAdminError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	var in presetModelsInput
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&in); err != nil {
		writeAdminError(w, http.StatusBadRequest, "invalid JSON body")
		return
	}

	var existing *store.InstanceRecord
	if in.InstanceID != nil {
		rec, err := s.findInstanceRecord(*in.InstanceID)
		if err != nil {
			writeAdminError(w, http.StatusInternalServerError, err.Error())
			return
		}
		if rec == nil {
			writeAdminError(w, http.StatusNotFound, "instance not found")
			return
		}
		existing = rec
	}

	presetID := strings.TrimSpace(in.Preset)
	apiKey := strings.TrimSpace(in.APIKey)
	usingStoredKey := apiKey == "" && existing != nil
	if existing != nil && presetID == "" {
		presetID = existing.Preset
	}
	if usingStoredKey {
		// A stored key is bound to the saved instance: always query the
		// preset it was created for, even if the caller sent another one.
		presetID = existing.Preset
	}
	pr, ok := preset.Lookup(presetID)
	if !ok {
		writeAdminError(w, http.StatusBadRequest, "unknown preset")
		return
	}
	if pr.ID == "workbuddy" {
		// WorkBuddy has no static API key; its model list uses the stored
		// account-pool token instead of the usual /models query.
		s.adminWorkBuddyPresetModels(w, r, existing, pr)
		return
	}
	if pr.ID == "trae-cn" {
		// Trae CN has no static API key; query batch_get_detail_param using
		// the instance's account-pool OAuth token.
		s.adminTraePresetModels(w, r, existing, pr)
		return
	}
	if pr.ID == "loomy" {
		s.adminLoomyPresetModels(w, r, existing, pr)
		return
	}
	if pr.ID == "atomcode" {
		s.adminAtomCodePresetModels(w, r, existing, pr)
		return
	}
	if pr.ID == "autoclaw-cn" {
		s.adminAutoClawPresetModels(w, r, existing, pr)
		return
	}
	if isMiniMaxCodePreset(pr.ID) {
		// MiniMax Code exposes its live model config at /mavis/api/v1/models
		// using the OAuth access token (or unauthenticated fallback).
		s.adminMiniMaxCodePresetModels(w, r, existing, pr)
		return
	}
	if usingStoredKey {
		decrypted, err := s.decryptOptional(existing.EncryptedKey)
		if err != nil {
			s.log.Error("decrypt instance key for preset model list",
				"request_id", requestID(r), "instance", existing.Name, "err", err)
			writeAdminError(w, http.StatusInternalServerError, "cannot decrypt stored API key")
			return
		}
		apiKey = strings.TrimSpace(decrypted)
	}
	if apiKey == "" {
		writeAdminError(w, http.StatusBadRequest, "an upstream API key is required")
		return
	}

	rawProxy := strings.TrimSpace(in.ProxyURL)
	rawEndpoints := in.Endpoints
	allowPrivate := in.AllowPrivateUpstream
	if usingStoredKey {
		// Reusing a stored key must not let the caller pick where that
		// credential is sent: query the endpoints, proxy and private-address
		// policy saved on the instance instead.
		decryptedProxy, err := s.decryptOptional(existing.EncryptedProxyURL)
		if err != nil {
			s.log.Error("decrypt proxy url for preset model list",
				"request_id", requestID(r), "instance", existing.Name, "err", err)
			writeAdminError(w, http.StatusInternalServerError, "cannot decrypt stored proxy url")
			return
		}
		rawProxy = strings.TrimSpace(decryptedProxy)
		rawEndpoints = make([]endpointInput, 0, len(existing.Endpoints))
		for _, ep := range existing.Endpoints {
			rawEndpoints = append(rawEndpoints, endpointInput{
				Protocol: ep.Protocol,
				BaseURL:  ep.BaseURL,
			})
		}
		allowPrivate = existing.AllowPrivateUpstream
	}
	var proxyURL *url.URL
	if rawProxy != "" {
		normalizedProxy, err := config.NormalizeProxyURL("preset-models", "proxy_url", rawProxy)
		if err != nil {
			writeAdminError(w, http.StatusBadRequest, err.Error())
			return
		}
		parsed, err := url.Parse(normalizedProxy)
		if err != nil {
			writeAdminError(w, http.StatusBadRequest, "invalid proxy_url")
			return
		}
		proxyURL = parsed
	}

	suggested, err := config.PresetModels(pr.ID)
	if err != nil {
		s.log.Error("load preset suggested models", "method", r.Method, "path", r.URL.Path,
			"request_id", requestID(r), "preset", pr.ID, "err", err)
		writeAdminError(w, http.StatusInternalServerError, "failed to load preset models")
		return
	}
	endpoint, protocol, err := presetModelsEndpointFor(pr, rawEndpoints, allowPrivate)
	if err != nil {
		s.log.Error("resolve preset model list endpoint", "method", r.Method, "path", r.URL.Path,
			"request_id", requestID(r), "preset", pr.ID, "err", err)
		writeAdminError(w, http.StatusBadRequest, "invalid preset endpoints or private upstream not allowed")
		return
	}

	view := presetModelsView{
		Models:    []discovery.Candidate{},
		Suggested: suggested,
		Warning:   presetModelsWarning(pr),
	}
	ctx, cancel := context.WithTimeout(r.Context(), presetModelsTimeout)
	defer cancel()
	if proxyURL != nil {
		ctx = netproxy.WithURL(ctx, proxyURL)
	}
	if allowPrivate {
		ctx = context.WithValue(ctx, instanceTestAllowPrivateKey{}, true)
	}
	client := *s.connectivityTestClient()
	client.CheckRedirect = nil
	defer client.CloseIdleConnections()
	models, err := discovery.FetchWithHeaders(ctx, &client, endpoint, protocol, apiKey, pr.Headers)
	if err != nil {
		s.log.Warn("query preset model list", "method", r.Method, "path", r.URL.Path,
			"request_id", requestID(r), "preset", pr.ID, "err", netproxy.SanitizeError(err, proxyURL))
		view.Warning = joinWarnings(view.Warning, presetModelsFallbackWarning(pr, true))
		writeJSON(w, http.StatusOK, view)
		return
	}
	if len(models) == 0 {
		view.Warning = joinWarnings(view.Warning, presetModelsFallbackWarning(pr, false))
	} else {
		view.Models = models
	}
	writeJSON(w, http.StatusOK, view)
}

// presetModelsFallbackWarning explains what the operator should do when the
// upstream model list could not be used.
func presetModelsFallbackWarning(pr preset.Preset, queryFailed bool) string {
	if pr.DynamicModels {
		if queryFailed {
			return "上游模型列表查询失败，请手动填写模型名"
		}
		return "上游未返回可用的聊天模型，请手动填写模型名"
	}
	if queryFailed {
		return "上游模型列表查询失败，已回退到预设建议"
	}
	return "上游未返回可用的聊天模型，已回退到预设建议"
}

// presetModelsWarning explains why an upstream model list is not authoritative
// for the subscription the preset represents.
func presetModelsWarning(pr preset.Preset) string {
	switch pr.Family {
	case "magpie":
		return "模型列表由 magpie 当前配置的供应商决定；请以实际调用为准"
	default:
		return ""
	}
}

func joinWarnings(existing, extra string) string {
	if existing == "" {
		return extra
	}
	if extra == "" {
		return existing
	}
	return existing + "；" + extra
}

// ---- instances ----

func (s *Server) listInstances(w http.ResponseWriter, r *http.Request) {
	records, err := s.store.ListInstanceRecords()
	if err != nil {
		writeAdminError(w, http.StatusInternalServerError, err.Error())
		return
	}
	views := make([]instanceView, 0, len(records))
	for _, rec := range records {
		views = append(views, s.instanceView(r, rec))
	}
	writeJSON(w, http.StatusOK, views)
}

func (s *Server) instanceView(r *http.Request, rec store.InstanceRecord) instanceView {
	view := instanceView{
		ID:                         rec.ID,
		Name:                       rec.Name,
		Preset:                     rec.Preset,
		Source:                     "custom",
		KeyHint:                    s.keyHint(rec.EncryptedKey),
		Models:                     append([]string{}, rec.Models...),
		MaxFails:                   rec.MaxFails,
		CooldownSecs:               rec.CooldownSecs,
		TimeoutSecs:                rec.TimeoutSecs,
		AllowPrivateUpstream:       rec.AllowPrivateUpstream,
		WorkBuddyAutoCheckin:       rec.WorkBuddyAutoCheckin,
		WorkBuddyAutoTravel:        rec.WorkBuddyAutoTravel,
		MiniMaxCodeAutoCheckin:     rec.MiniMaxCodeAutoCheckin,
		MiniMaxCodeLastCheckinDate: miniMaxCodeCheckinDay(rec.MiniMaxCodeLastCheckinDate),
		TraeAutoCheckin:            rec.TraeAutoCheckin,
		TraeLastCheckinDate:        miniMaxCodeCheckinDay(rec.TraeLastCheckinDate),
		LoomyAutoCheckin:           rec.LoomyAutoCheckin,
		AtomCodeAutoCheckin:        rec.AtomCodeAutoCheckin,
		AtomCodeLastCheckinDate:    miniMaxCodeCheckinDay(rec.AtomCodeLastCheckinDate),
		AutoClawAutoCheckin:        rec.AutoClawAutoCheckin,
		SessionHeader:              rec.SessionHeader,
		FailoverStatuses:           append([]int{}, rec.FailoverStatuses...),
		CreatedAt:                  rec.CreatedAt.UTC().Format("2006-01-02T15:04:05Z"),
		UpdatedAt:                  rec.UpdatedAt.UTC().Format("2006-01-02T15:04:05Z"),
	}
	if rec.EncryptedQuotaCredential != "" {
		credential, err := s.quotaCredentialView(rec.EncryptedQuotaCredential)
		if err != nil {
			// A broken or foreign credential must not hide the whole
			// instance list: log it with the request and instance context
			// and degrade to an empty credential.
			s.log.Error("read quota credential", "method", r.Method, "path", r.URL.Path, "request_id", requestID(r), "instance", rec.Name, "err", err)
		} else {
			view.QuotaCredential = credential
		}
	}
	if rec.EncryptedProxyURL != "" {
		plain, err := s.box.Decrypt(rec.EncryptedProxyURL)
		if err != nil {
			s.log.Error("read proxy url", "method", r.Method, "path", r.URL.Path, "request_id", requestID(r), "instance", rec.Name, "err", err)
		} else {
			view.ProxyURL, view.ProxyHasAuth = config.RedactProxyURL(plain)
		}
	}
	if rec.EncryptedMagpieWeb != "" {
		web, err := s.decryptMagpieWeb(rec.EncryptedMagpieWeb)
		if err != nil {
			s.log.Error("read magpie web", "method", r.Method, "path", r.URL.Path, "request_id", requestID(r), "instance", rec.Name, "err", err)
		} else {
			view.MagpieWeb = &magpieWebView{URL: web.URL, KeyHint: secretHint(web.Key)}
		}
	}
	for _, ep := range rec.Endpoints {
		view.Endpoints = append(view.Endpoints, endpointView{Protocol: ep.Protocol, BaseURL: ep.BaseURL})
	}
	if view.Endpoints == nil {
		view.Endpoints = []endpointView{}
	}
	if rec.Preset != "" {
		view.Source = "builtin"
		if pr, ok := preset.Lookup(rec.Preset); ok {
			view.PresetName = pr.Label()
			view.DocsURL = pr.DocsURL
			if view.SessionHeader == "" {
				view.SessionHeader = pr.SessionHeader
			}
		}
	}
	if rec.Preset == "workbuddy" {
		view.WorkBuddy = s.workBuddyAuthView(rec)
	}
	if rec.Preset == "trae-cn" {
		view.Trae = s.traeAuthViewFor(rec)
	}
	if rec.Preset == "loomy" {
		view.Loomy = s.loomyAuthView(rec)
	}
	if rec.Preset == "atomcode" {
		view.AtomCode = s.atomCodeAuthViewFor(rec)
	}
	if rec.Preset == "autoclaw-cn" {
		view.AutoClaw = s.autoClawAuthView(rec)
	}
	if isMiniMaxCodePreset(rec.Preset) {
		view.MiniMaxCode = s.miniMaxCodeAuthView(rec)
	}
	if s.forwarder != nil {
		st := s.forwarder.BreakerStatus(rec.Name)
		view.Breaker = &st
	}
	return view
}

func (s *Server) adminResetInstanceBreaker(w http.ResponseWriter, r *http.Request, id *adminIdentity, instanceID int64) {
	if r.Method != http.MethodPost {
		writeAdminError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	rec, err := s.findInstanceRecord(instanceID)
	if err != nil {
		// Internal storage details stay in the server log; the client only
		// gets a generic failure message.
		s.log.Error("find instance for breaker reset",
			"request_id", requestID(r), "instance_id", instanceID, "err", err)
		writeAdminError(w, http.StatusInternalServerError, "internal error")
		return
	}
	if rec == nil {
		writeAdminError(w, http.StatusNotFound, "instance not found")
		return
	}
	if s.forwarder != nil {
		s.forwarder.ResetBreaker(rec.Name)
	}
	s.audit(r, id.Username, "instance.reset_breaker", rec.Name, "success")
	writeJSON(w, http.StatusOK, s.instanceView(r, *rec))
}

func isMiniMaxCodePreset(presetID string) bool {
	return presetID == "minimax-code"
}

// parseAutoCheckin applies an optional auto check-in toggle (nil keeps
// current) and rejects enabling it on presets other than wantPreset.
func parseAutoCheckin(input *bool, current bool, presetID, wantPreset, fieldName string) (bool, error) {
	enabled := current
	if input != nil {
		enabled = *input
	}
	if enabled && presetID != wantPreset {
		return false, fmt.Errorf("%s is only supported on %s preset instances", fieldName, wantPreset)
	}
	return enabled, nil
}

// resolveMiniMaxCodeAutoCheckin applies the requested auto check-in toggle
// (nil keeps the current value) and rejects it on unsupported presets.
func resolveMiniMaxCodeAutoCheckin(input *bool, current bool, presetID string) (bool, error) {
	return parseAutoCheckin(input, current, presetID, "minimax-code", "minimax_code_auto_checkin")
}

func (s *Server) createInstance(w http.ResponseWriter, r *http.Request, id *adminIdentity) {
	var in instanceInput
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&in); err != nil {
		writeAdminError(w, http.StatusBadRequest, "invalid JSON body")
		return
	}
	instance, err := in.toInstance("")
	if err != nil {
		writeAdminError(w, http.StatusBadRequest, err.Error())
		return
	}
	if strings.TrimSpace(in.APIKeyString()) == "" && instance.Preset != "workbuddy" && instance.Preset != "trae-cn" && instance.Preset != "loomy" && instance.Preset != "atomcode" && instance.Preset != "autoclaw-cn" && !isMiniMaxCodePreset(instance.Preset) {
		writeAdminError(w, http.StatusBadRequest, "an upstream API key is required")
		return
	}
	autoCheckin := false
	if in.WorkBuddyAutoCheckin != nil {
		autoCheckin = *in.WorkBuddyAutoCheckin
	}
	if autoCheckin && instance.Preset != "workbuddy" {
		writeAdminError(w, http.StatusBadRequest, "workbuddy_auto_checkin is only supported on workbuddy preset instances")
		return
	}
	autoTravel := false
	if in.WorkBuddyAutoTravel != nil {
		autoTravel = *in.WorkBuddyAutoTravel
	}
	if autoTravel && instance.Preset != "workbuddy" {
		writeAdminError(w, http.StatusBadRequest, "workbuddy_auto_travel is only supported on workbuddy preset instances")
		return
	}
	mmAutoCheckin, err := resolveMiniMaxCodeAutoCheckin(in.MiniMaxCodeAutoCheckin, false, instance.Preset)
	if err != nil {
		writeAdminError(w, http.StatusBadRequest, err.Error())
		return
	}
	traeAutoCheckin := false
	if in.TraeAutoCheckin != nil {
		traeAutoCheckin = *in.TraeAutoCheckin
	}
	if traeAutoCheckin && instance.Preset != "trae-cn" {
		writeAdminError(w, http.StatusBadRequest, "trae_auto_checkin is only supported on trae-cn preset instances")
		return
	}
	loomyAutoCheckin := false
	if in.LoomyAutoCheckin != nil {
		loomyAutoCheckin = *in.LoomyAutoCheckin
	}
	if loomyAutoCheckin && instance.Preset != "loomy" {
		writeAdminError(w, http.StatusBadRequest, "loomy_auto_checkin is only supported on loomy preset instances")
		return
	}
	atomCodeAutoCheckin, err := parseAutoCheckin(in.AtomCodeAutoCheckin, false, instance.Preset, "atomcode", "atomcode_auto_checkin")
	if err != nil {
		writeAdminError(w, http.StatusBadRequest, err.Error())
		return
	}
	autoClawAutoCheckin := false
	if in.AutoClawAutoCheckin != nil {
		autoClawAutoCheckin = *in.AutoClawAutoCheckin
	}
	if autoClawAutoCheckin && instance.Preset != "autoclaw-cn" {
		writeAdminError(w, http.StatusBadRequest, "autoclaw_auto_checkin is only supported on autoclaw-cn preset instances")
		return
	}

	records, err := s.store.ListInstanceRecords()
	if err != nil {
		writeAdminError(w, http.StatusInternalServerError, err.Error())
		return
	}
	for _, rec := range records {
		if rec.Name == instance.Name {
			writeAdminError(w, http.StatusConflict, "instance name already exists")
			return
		}
	}
	instances, models, err := s.store.Topology(s.box)
	if err != nil {
		writeAdminError(w, http.StatusInternalServerError, err.Error())
		return
	}
	instances = append(instances, instance)
	if err := s.validateTopology(instances, models); err != nil {
		writeAdminError(w, http.StatusBadRequest, err.Error())
		return
	}

	encrypted, err := s.encryptKey(instance.APIKey)
	if err != nil {
		writeAdminError(w, http.StatusInternalServerError, err.Error())
		return
	}
	encryptedCredential, err := s.encryptQuotaCredential(instance.QuotaCredential)
	if err != nil {
		writeAdminError(w, http.StatusInternalServerError, err.Error())
		return
	}
	encryptedProxyURL, err := s.encryptKey(instance.ProxyURL)
	if err != nil {
		writeAdminError(w, http.StatusInternalServerError, err.Error())
		return
	}
	encryptedMagpieWeb, err := s.encryptMagpieWeb(instance.MagpieWeb)
	if err != nil {
		writeAdminError(w, http.StatusInternalServerError, err.Error())
		return
	}
	rec, err := s.store.CreateInstance(store.InstanceSpec{
		Name:                     instance.Name,
		Preset:                   instance.Preset,
		EncryptedKey:             encrypted,
		EncryptedQuotaCredential: encryptedCredential,
		Endpoints:                instance.Endpoints,
		Models:                   instance.Models,
		MaxFails:                 instance.MaxFails,
		CooldownSecs:             instance.CooldownSecs,
		TimeoutSecs:              instance.TimeoutSecs,
		AllowPrivateUpstream:     instance.AllowPrivateUpstream,
		SessionHeader:            instance.SessionHeader,
		FailoverStatuses:         instance.FailoverStatuses,
		EncryptedProxyURL:        encryptedProxyURL,
		EncryptedMagpieWeb:       encryptedMagpieWeb,
		WorkBuddyAutoCheckin:     autoCheckin,
		WorkBuddyAutoTravel:      autoTravel,
		MiniMaxCodeAutoCheckin:   mmAutoCheckin,
		TraeAutoCheckin:          traeAutoCheckin,
		LoomyAutoCheckin:         loomyAutoCheckin,
		AtomCodeAutoCheckin:      atomCodeAutoCheckin,
		AutoClawAutoCheckin:      autoClawAutoCheckin,
	})
	if err != nil {
		writeAdminError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if err := s.reloadTopology(); err != nil {
		s.log.Error("reload topology after instance create", "method", r.Method, "path", r.URL.Path, "request_id", requestID(r), "err", err)
		writeAdminError(w, http.StatusInternalServerError, "instance saved but routing reload failed: "+err.Error())
		return
	}
	s.audit(r, id.Username, "instance.create", instance.Name, "success")
	if autoCheckin {
		instanceID := rec.ID
		s.workbuddy.spawn(func(ctx context.Context) {
			s.checkinWorkBuddyInstance(ctx, instanceID)
		})
	}
	if autoTravel {
		instanceID := rec.ID
		s.workbuddy.spawn(func(ctx context.Context) {
			s.autoTravelWorkBuddyInstance(ctx, instanceID)
		})
	}
	if mmAutoCheckin {
		instanceID := rec.ID
		s.workbuddy.spawn(func(ctx context.Context) {
			s.checkinMiniMaxCodeInstance(ctx, instanceID)
		})
	}
	writeJSON(w, http.StatusCreated, s.instanceView(r, *rec))
}

func (s *Server) updateInstance(w http.ResponseWriter, r *http.Request, id *adminIdentity, instanceID int64) {
	var in instanceInput
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&in); err != nil {
		writeAdminError(w, http.StatusBadRequest, "invalid JSON body")
		return
	}
	records, err := s.store.ListInstanceRecords()
	if err != nil {
		writeAdminError(w, http.StatusInternalServerError, err.Error())
		return
	}
	var existing *store.InstanceRecord
	for i := range records {
		if records[i].ID == instanceID {
			existing = &records[i]
			continue
		}
		if records[i].Name == strings.TrimSpace(in.Name) {
			writeAdminError(w, http.StatusConflict, "instance name already exists")
			return
		}
	}
	if existing == nil {
		writeAdminError(w, http.StatusNotFound, "instance not found")
		return
	}
	if in.Preset != nil && strings.TrimSpace(*in.Preset) != existing.Preset {
		writeAdminError(w, http.StatusBadRequest,
			"preset cannot be changed; delete this instance and create a new one")
		return
	}

	// An omitted or empty api_key means "keep the stored key".
	encrypted := existing.EncryptedKey
	if in.APIKey != nil && strings.TrimSpace(*in.APIKey) != "" {
		encrypted, err = s.encryptKey(strings.TrimSpace(*in.APIKey))
		if err != nil {
			writeAdminError(w, http.StatusInternalServerError, err.Error())
			return
		}
	}

	presetID := existing.Preset
	instance, err := in.toInstance(presetID)
	if err != nil {
		writeAdminError(w, http.StatusBadRequest, err.Error())
		return
	}
	autoCheckin := existing.WorkBuddyAutoCheckin
	if in.WorkBuddyAutoCheckin != nil {
		autoCheckin = *in.WorkBuddyAutoCheckin
	}
	if autoCheckin && instance.Preset != "workbuddy" {
		writeAdminError(w, http.StatusBadRequest, "workbuddy_auto_checkin is only supported on workbuddy preset instances")
		return
	}
	autoTravel := existing.WorkBuddyAutoTravel
	if in.WorkBuddyAutoTravel != nil {
		autoTravel = *in.WorkBuddyAutoTravel
	}
	if autoTravel && instance.Preset != "workbuddy" {
		writeAdminError(w, http.StatusBadRequest, "workbuddy_auto_travel is only supported on workbuddy preset instances")
		return
	}
	mmAutoCheckin, err := resolveMiniMaxCodeAutoCheckin(in.MiniMaxCodeAutoCheckin, existing.MiniMaxCodeAutoCheckin, instance.Preset)
	if err != nil {
		writeAdminError(w, http.StatusBadRequest, err.Error())
		return
	}
	traeAutoCheckin := existing.TraeAutoCheckin
	if in.TraeAutoCheckin != nil {
		traeAutoCheckin = *in.TraeAutoCheckin
	}
	if traeAutoCheckin && instance.Preset != "trae-cn" {
		writeAdminError(w, http.StatusBadRequest, "trae_auto_checkin is only supported on trae-cn preset instances")
		return
	}
	loomyAutoCheckin := existing.LoomyAutoCheckin
	if in.LoomyAutoCheckin != nil {
		loomyAutoCheckin = *in.LoomyAutoCheckin
	}
	if loomyAutoCheckin && instance.Preset != "loomy" {
		writeAdminError(w, http.StatusBadRequest, "loomy_auto_checkin is only supported on loomy preset instances")
		return
	}
	atomCodeAutoCheckin, err := parseAutoCheckin(in.AtomCodeAutoCheckin, existing.AtomCodeAutoCheckin, instance.Preset, "atomcode", "atomcode_auto_checkin")
	if err != nil {
		writeAdminError(w, http.StatusBadRequest, err.Error())
		return
	}
	autoClawAutoCheckin := existing.AutoClawAutoCheckin
	if in.AutoClawAutoCheckin != nil {
		autoClawAutoCheckin = *in.AutoClawAutoCheckin
	}
	if autoClawAutoCheckin && instance.Preset != "autoclaw-cn" {
		writeAdminError(w, http.StatusBadRequest, "autoclaw_auto_checkin is only supported on autoclaw-cn preset instances")
		return
	}
	// The quota credential is only replaced when the request carries one;
	// an omitted field keeps the stored credential.
	encryptedCredential := existing.EncryptedQuotaCredential
	if in.QuotaCredential != nil {
		encryptedCredential, err = s.encryptQuotaCredential(instance.QuotaCredential)
		if err != nil {
			writeAdminError(w, http.StatusInternalServerError, err.Error())
			return
		}
	}
	// ProxyURL follows the same preservation rule: omitted keeps the stored
	// proxy (so edits that do not touch it never lose its password), an empty
	// string clears it, and a non-empty value replaces it.
	encryptedProxyURL := existing.EncryptedProxyURL
	if in.ProxyURL != nil {
		encryptedProxyURL, err = s.encryptKey(instance.ProxyURL)
		if err != nil {
			writeAdminError(w, http.StatusInternalServerError, err.Error())
			return
		}
	} else if existing.EncryptedProxyURL != "" {
		plain, derr := s.box.Decrypt(existing.EncryptedProxyURL)
		if derr != nil {
			// The stored proxy cannot be read back, so the instance would
			// be saved without it and only fail on the topology reload.
			// Fail here instead, like store.Topology does for the same
			// field.
			s.log.Error("decrypt proxy url", "method", r.Method, "path", r.URL.Path,
				"request_id", requestID(r), "instance", existing.Name, "err", derr)
			writeAdminError(w, http.StatusInternalServerError, "cannot decrypt the stored proxy url; fix or clear the proxy of this instance first")
			return
		}
		instance.ProxyURL = plain
	}
	// The magpie management page follows the same rule as the quota
	// credential: an omitted field keeps the stored configuration, so an
	// edit that does not touch it never loses the key. A submitted object
	// replaces it; both fields empty clears it. The page only exists on the
	// magpie preset, so an instance that is no longer on it never keeps a
	// page (and its key) that the console can no longer show or clear.
	encryptedMagpieWeb := ""
	if instance.Preset == "magpie" {
		encryptedMagpieWeb = existing.EncryptedMagpieWeb
	}
	if in.MagpieWeb != nil {
		encryptedMagpieWeb, err = s.encryptMagpieWeb(instance.MagpieWeb)
		if err != nil {
			writeAdminError(w, http.StatusInternalServerError, err.Error())
			return
		}
	} else if encryptedMagpieWeb != "" {
		plain, derr := s.decryptMagpieWeb(existing.EncryptedMagpieWeb)
		if derr != nil {
			s.log.Error("decrypt magpie web", "method", r.Method, "path", r.URL.Path,
				"request_id", requestID(r), "instance", existing.Name, "err", derr)
			writeAdminError(w, http.StatusInternalServerError, "cannot decrypt the stored magpie web configuration; fix or clear it first")
			return
		}
		instance.MagpieWeb = plain
	}
	instances, models, err := s.store.Topology(s.box)
	if err != nil {
		writeAdminError(w, http.StatusInternalServerError, err.Error())
		return
	}
	replaced := make([]config.Instance, 0, len(instances))
	for _, cur := range instances {
		if cur.Name == existing.Name {
			replaced = append(replaced, instance)
			continue
		}
		replaced = append(replaced, cur)
	}
	if err := s.validateTopology(replaced, models); err != nil {
		writeAdminError(w, http.StatusBadRequest, err.Error())
		return
	}

	if err := s.store.UpdateInstance(instanceID, store.InstanceSpec{
		Name:                          instance.Name,
		Preset:                        instance.Preset,
		EncryptedKey:                  encrypted,
		EncryptedQuotaCredential:      encryptedCredential,
		Endpoints:                     instance.Endpoints,
		Models:                        instance.Models,
		MaxFails:                      instance.MaxFails,
		CooldownSecs:                  instance.CooldownSecs,
		TimeoutSecs:                   instance.TimeoutSecs,
		AllowPrivateUpstream:          instance.AllowPrivateUpstream,
		SessionHeader:                 instance.SessionHeader,
		FailoverStatuses:              instance.FailoverStatuses,
		EncryptedProxyURL:             encryptedProxyURL,
		EncryptedMagpieWeb:            encryptedMagpieWeb,
		EncryptedWorkBuddyAuth:        existing.EncryptedWorkBuddyAuth,
		EncryptedWorkBuddyDeviceToken: existing.EncryptedWorkBuddyDeviceToken,
		WorkBuddyAutoCheckin:          autoCheckin,
		WorkBuddyAutoTravel:           autoTravel,
		EncryptedMiniMaxCodeAuth:      existing.EncryptedMiniMaxCodeAuth,
		MiniMaxCodeAutoCheckin:        mmAutoCheckin,
		MiniMaxCodeLastCheckinDate:    existing.MiniMaxCodeLastCheckinDate,
		EncryptedTraeAuth:             existing.EncryptedTraeAuth,
		TraeAutoCheckin:               traeAutoCheckin,
		TraeLastCheckinDate:           existing.TraeLastCheckinDate,
		EncryptedLoomyAuth:            existing.EncryptedLoomyAuth,
		LoomyAutoCheckin:              loomyAutoCheckin,
		EncryptedAtomCodeAuth:         existing.EncryptedAtomCodeAuth,
		AtomCodeAutoCheckin:           atomCodeAutoCheckin,
		AtomCodeLastCheckinDate:       existing.AtomCodeLastCheckinDate,
		EncryptedAutoClawAuth:         existing.EncryptedAutoClawAuth,
		AutoClawAutoCheckin:           autoClawAutoCheckin,
	}); err != nil {
		status := http.StatusInternalServerError
		if errors.Is(err, store.ErrNotFound) {
			status = http.StatusNotFound
		}
		writeAdminError(w, status, err.Error())
		return
	}
	if err := s.reloadTopology(); err != nil {
		s.log.Error("reload topology after instance update", "method", r.Method, "path", r.URL.Path, "request_id", requestID(r), "err", err)
		writeAdminError(w, http.StatusInternalServerError, "instance saved but routing reload failed: "+err.Error())
		return
	}
	s.quota.Invalidate(instanceID)
	s.magpieQuota.delete(instanceID)
	s.magpieWeb.delete(instanceID)
	s.audit(r, id.Username, "instance.update", instance.Name, "success")
	if autoCheckin {
		s.workbuddy.spawn(func(ctx context.Context) {
			s.checkinWorkBuddyInstance(ctx, instanceID)
		})
	}
	if autoTravel {
		s.workbuddy.spawn(func(ctx context.Context) {
			s.autoTravelWorkBuddyInstance(ctx, instanceID)
		})
	}
	if mmAutoCheckin {
		s.workbuddy.spawn(func(ctx context.Context) {
			s.checkinMiniMaxCodeInstance(ctx, instanceID)
		})
	}
	if loomyAutoCheckin {
		s.workbuddy.spawn(func(ctx context.Context) {
			s.checkinLoomyInstance(ctx, instanceID)
		})
	}
	if autoClawAutoCheckin {
		s.workbuddy.spawn(func(ctx context.Context) {
			s.checkinAutoClawInstance(ctx, instanceID)
		})
	}
	writeJSON(w, http.StatusOK, s.instanceView(r, store.InstanceRecord{
		ID: instanceID,
		InstanceSpec: store.InstanceSpec{
			Name:                          instance.Name,
			Preset:                        instance.Preset,
			EncryptedKey:                  encrypted,
			EncryptedQuotaCredential:      encryptedCredential,
			Endpoints:                     instance.Endpoints,
			Models:                        instance.Models,
			MaxFails:                      instance.MaxFails,
			CooldownSecs:                  instance.CooldownSecs,
			TimeoutSecs:                   instance.TimeoutSecs,
			AllowPrivateUpstream:          instance.AllowPrivateUpstream,
			SessionHeader:                 instance.SessionHeader,
			FailoverStatuses:              instance.FailoverStatuses,
			EncryptedProxyURL:             encryptedProxyURL,
			EncryptedMagpieWeb:            encryptedMagpieWeb,
			EncryptedWorkBuddyAuth:        existing.EncryptedWorkBuddyAuth,
			EncryptedWorkBuddyDeviceToken: existing.EncryptedWorkBuddyDeviceToken,
			WorkBuddyAutoCheckin:          autoCheckin,
			WorkBuddyAutoTravel:           autoTravel,
			MiniMaxCodeAutoCheckin:        mmAutoCheckin,
			MiniMaxCodeLastCheckinDate:    existing.MiniMaxCodeLastCheckinDate,
			EncryptedTraeAuth:             existing.EncryptedTraeAuth,
			TraeAutoCheckin:               traeAutoCheckin,
			TraeLastCheckinDate:           existing.TraeLastCheckinDate,
			EncryptedLoomyAuth:            existing.EncryptedLoomyAuth,
			LoomyAutoCheckin:              loomyAutoCheckin,
			EncryptedAtomCodeAuth:         existing.EncryptedAtomCodeAuth,
			AtomCodeAutoCheckin:           atomCodeAutoCheckin,
			AtomCodeLastCheckinDate:       existing.AtomCodeLastCheckinDate,
		},
		CreatedAt: existing.CreatedAt,
		UpdatedAt: time.Now().UTC(),
	}))
}

func (s *Server) deleteInstance(w http.ResponseWriter, r *http.Request, id *adminIdentity, instanceID int64) {
	s.workbuddy.cancelInstanceAttempts(instanceID)
	s.trae.cancelPending(instanceID)
	s.miniMaxCode.cancelInstance(instanceID)
	if err := s.store.DeleteInstance(instanceID); err != nil {
		status := http.StatusInternalServerError
		if errors.Is(err, store.ErrNotFound) {
			status = http.StatusNotFound
		} else if strings.Contains(err.Error(), "still used by") {
			status = http.StatusConflict
		}
		writeAdminError(w, status, err.Error())
		return
	}
	if err := s.reloadTopology(); err != nil {
		s.log.Error("reload topology after instance delete", "method", r.Method, "path", r.URL.Path, "request_id", requestID(r), "err", err)
		writeAdminError(w, http.StatusInternalServerError, "instance deleted but routing reload failed: "+err.Error())
		return
	}
	s.magpieQuota.delete(instanceID)
	s.magpieWeb.delete(instanceID)
	s.audit(r, id.Username, "instance.delete", strconv.FormatInt(instanceID, 10), "success")
	w.WriteHeader(http.StatusNoContent)
}

// ---- models ----

func (s *Server) listModels(w http.ResponseWriter, r *http.Request) {
	records, err := s.store.ListModelRecords()
	if err != nil {
		writeAdminError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, s.modelViews(records))
}

func (s *Server) modelViews(records []store.ModelRecord) []modelView {
	now := time.Now()
	views := make([]modelView, 0, len(records))
	for _, rec := range records {
		views = append(views, modelView{
			ID:         rec.ID,
			Name:       rec.Name,
			Strategy:   rec.Strategy,
			Metadata:   rec.Metadata,
			Instances:  modelInstanceViews(rec.Instances),
			Timezone:   s.scheduleTimezone(),
			ServerTime: now.UTC().Format(time.RFC3339),
			Effective:  s.effectiveCandidates(rec.Name, now),
			CreatedAt:  rec.CreatedAt.UTC().Format("2006-01-02T15:04:05Z"),
			UpdatedAt:  rec.UpdatedAt.UTC().Format("2006-01-02T15:04:05Z"),
		})
	}
	return views
}

// effectiveCandidates describes the current routing state of one model.
func (s *Server) effectiveCandidates(model string, now time.Time) []effectiveCandidate {
	previews := s.router.PreviewModel(model, now)
	if len(previews) == 0 {
		return []effectiveCandidate{}
	}
	out := make([]effectiveCandidate, 0, len(previews))
	for _, p := range previews {
		out = append(out, effectiveCandidate{
			Instance:      p.Instance,
			Upstream:      p.Upstream,
			Priority:      p.Priority,
			BasePriority:  p.BasePriority,
			Active:        p.Active,
			Window:        p.Window,
			QuotaDegraded: p.QuotaDegraded,
			QuotaUsedPct:  p.QuotaUsedPct,
		})
	}
	return out
}

// scheduleTimezone returns the timezone the time windows are evaluated in.
func (s *Server) scheduleTimezone() string {
	snap := s.router.Snapshot()
	if snap == nil || snap.Location == nil {
		return config.DefaultTimezone
	}
	return snap.Location.String()
}

func modelInstanceViews(instances []store.ModelInstanceSpec) []modelInstanceInput {
	out := make([]modelInstanceInput, 0, len(instances))
	for _, mi := range instances {
		out = append(out, modelInstanceInput{
			Instance: mi.Instance,
			Upstream: mi.Upstream,
			Priority: mi.Priority,
			Windows:  timeWindowViews(mi.Windows),
		})
	}
	return out
}

func timeWindowViews(windows []config.TimeWindow) []timeWindowInput {
	out := make([]timeWindowInput, 0, len(windows))
	for _, w := range windows {
		out = append(out, timeWindowInput{
			Start:    w.Start,
			End:      w.End,
			Priority: w.Priority,
			Only:     w.Only,
		})
	}
	return out
}

func (s *Server) createModel(w http.ResponseWriter, r *http.Request, id *adminIdentity) {
	var in modelInput
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&in); err != nil {
		writeAdminError(w, http.StatusBadRequest, "invalid JSON body")
		return
	}
	model, err := in.toModel()
	if err != nil {
		writeAdminError(w, http.StatusBadRequest, err.Error())
		return
	}
	records, err := s.store.ListModelRecords()
	if err != nil {
		writeAdminError(w, http.StatusInternalServerError, err.Error())
		return
	}
	for _, rec := range records {
		if rec.Name == model.Name {
			writeAdminError(w, http.StatusConflict, "model name already exists")
			return
		}
	}
	instances, models, err := s.store.Topology(s.box)
	if err != nil {
		writeAdminError(w, http.StatusInternalServerError, err.Error())
		return
	}
	models = append(models, model)
	if err := s.validateTopology(instances, models); err != nil {
		writeAdminError(w, http.StatusBadRequest, err.Error())
		return
	}

	rec, err := s.store.CreateModel(store.ModelSpec{
		Name:      model.Name,
		Strategy:  model.Strategy,
		Metadata:  model.Metadata,
		Instances: modelInstanceSpecs(model.Instances),
	})
	if err != nil {
		writeAdminError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if err := s.reloadTopology(); err != nil {
		s.log.Error("reload topology after model create", "method", r.Method, "path", r.URL.Path, "request_id", requestID(r), "err", err)
		writeAdminError(w, http.StatusInternalServerError, "model saved but routing reload failed: "+err.Error())
		return
	}
	s.audit(r, id.Username, "model.create", model.Name, "success")
	writeJSON(w, http.StatusCreated, s.modelViews([]store.ModelRecord{*rec})[0])
}

func (s *Server) updateModel(w http.ResponseWriter, r *http.Request, id *adminIdentity, modelID int64) {
	var in modelInput
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&in); err != nil {
		writeAdminError(w, http.StatusBadRequest, "invalid JSON body")
		return
	}
	records, err := s.store.ListModelRecords()
	if err != nil {
		writeAdminError(w, http.StatusInternalServerError, err.Error())
		return
	}
	var existing *store.ModelRecord
	for i := range records {
		if records[i].ID == modelID {
			existing = &records[i]
			continue
		}
		if records[i].Name == strings.TrimSpace(in.Name) {
			writeAdminError(w, http.StatusConflict, "model name already exists")
			return
		}
	}
	if existing == nil {
		writeAdminError(w, http.StatusNotFound, "model not found")
		return
	}
	model, err := in.toModel()
	if err != nil {
		writeAdminError(w, http.StatusBadRequest, err.Error())
		return
	}
	instances, models, err := s.store.Topology(s.box)
	if err != nil {
		writeAdminError(w, http.StatusInternalServerError, err.Error())
		return
	}
	replaced := make([]config.Model, 0, len(models))
	for _, cur := range models {
		if cur.Name == existing.Name {
			replaced = append(replaced, model)
			continue
		}
		replaced = append(replaced, cur)
	}
	if err := s.validateTopology(instances, replaced); err != nil {
		writeAdminError(w, http.StatusBadRequest, err.Error())
		return
	}

	if err := s.store.UpdateModel(modelID, store.ModelSpec{
		Name:      model.Name,
		Strategy:  model.Strategy,
		Metadata:  model.Metadata,
		Instances: modelInstanceSpecs(model.Instances),
	}); err != nil {
		status := http.StatusInternalServerError
		if errors.Is(err, store.ErrNotFound) {
			status = http.StatusNotFound
		}
		writeAdminError(w, status, err.Error())
		return
	}
	if err := s.reloadTopology(); err != nil {
		s.log.Error("reload topology after model update", "method", r.Method, "path", r.URL.Path, "request_id", requestID(r), "err", err)
		writeAdminError(w, http.StatusInternalServerError, "model saved but routing reload failed: "+err.Error())
		return
	}
	s.audit(r, id.Username, "model.update", model.Name, "success")
	writeJSON(w, http.StatusOK, s.modelViews([]store.ModelRecord{{
		ID: modelID,
		ModelSpec: store.ModelSpec{
			Name:      model.Name,
			Strategy:  model.Strategy,
			Metadata:  model.Metadata,
			Instances: modelInstanceSpecs(model.Instances),
		},
		CreatedAt: existing.CreatedAt,
		UpdatedAt: time.Now().UTC(),
	}})[0])
}

func (s *Server) deleteModel(w http.ResponseWriter, r *http.Request, id *adminIdentity, modelID int64) {
	if err := s.store.DeleteModel(modelID); err != nil {
		status := http.StatusInternalServerError
		if errors.Is(err, store.ErrNotFound) {
			status = http.StatusNotFound
		}
		writeAdminError(w, status, err.Error())
		return
	}
	if err := s.reloadTopology(); err != nil {
		s.log.Error("reload topology after model delete", "method", r.Method, "path", r.URL.Path, "request_id", requestID(r), "err", err)
		writeAdminError(w, http.StatusInternalServerError, "model deleted but routing reload failed: "+err.Error())
		return
	}
	s.audit(r, id.Username, "model.delete", strconv.FormatInt(modelID, 10), "success")
	w.WriteHeader(http.StatusNoContent)
}

// ---- shared helpers ----

// APIKeyString returns the submitted upstream key, if any.
func (in instanceInput) APIKeyString() string {
	if in.APIKey == nil {
		return ""
	}
	return *in.APIKey
}

// toInstance validates one instance input. An empty preset keeps the stored
// one.
func (in instanceInput) toInstance(presetID string) (config.Instance, error) {
	if in.Preset != nil {
		presetID = strings.TrimSpace(*in.Preset)
	}
	instance := config.Instance{
		Name:                 strings.TrimSpace(in.Name),
		Preset:               presetID,
		APIKey:               strings.TrimSpace(in.APIKeyString()),
		AllowPrivateUpstream: in.AllowPrivateUpstream,
		// Copy at the input boundary: NormalizeInstance de-duplicates and
		// sorts in place, which must not reach the decoded request body.
		FailoverStatuses: append([]int(nil), in.FailoverStatuses...),
	}
	if in.SessionHeader != nil {
		instance.SessionHeader = strings.TrimSpace(*in.SessionHeader)
	}
	if in.ProxyURL != nil {
		instance.ProxyURL = strings.TrimSpace(*in.ProxyURL)
	}
	if in.MagpieWeb != nil {
		instance.MagpieWeb = config.MagpieWeb{
			URL: strings.TrimSpace(in.MagpieWeb.URL),
			Key: strings.TrimSpace(in.MagpieWeb.Key),
		}
	}
	if in.QuotaCredential != nil {
		instance.QuotaCredential = config.QuotaCredential{
			AccessKeyID:     strings.TrimSpace(in.QuotaCredential.AccessKeyID),
			SecretAccessKey: strings.TrimSpace(in.QuotaCredential.SecretAccessKey),
		}
	}
	for _, ep := range in.Endpoints {
		instance.Endpoints = append(instance.Endpoints, config.Endpoint{
			Protocol: strings.TrimSpace(ep.Protocol),
			BaseURL:  strings.TrimSpace(ep.BaseURL),
		})
	}
	for _, name := range in.Models {
		instance.Models = append(instance.Models, strings.TrimSpace(name))
	}
	if in.MaxFails != nil {
		instance.MaxFails = *in.MaxFails
	}
	if in.CooldownSecs != nil {
		instance.CooldownSecs = *in.CooldownSecs
	}
	if in.TimeoutSecs != nil {
		instance.TimeoutSecs = *in.TimeoutSecs
	}
	if err := config.NormalizeInstance(&instance); err != nil {
		return config.Instance{}, err
	}
	return instance, nil
}

// toModel validates one model input.
func (in modelInput) toModel() (config.Model, error) {
	model := config.Model{
		Name:     strings.TrimSpace(in.Name),
		Strategy: strings.TrimSpace(in.Strategy),
		Metadata: in.Metadata,
	}
	for _, mi := range in.Instances {
		model.Instances = append(model.Instances, config.ModelInstance{
			Name:     strings.TrimSpace(mi.Instance),
			Upstream: strings.TrimSpace(mi.Upstream),
			Priority: mi.Priority,
			Windows:  toTimeWindows(mi.Windows),
		})
	}
	if err := config.NormalizeModel(&model); err != nil {
		return config.Model{}, err
	}
	return model, nil
}

// toTimeWindows converts the submitted windows into their configuration form.
func toTimeWindows(in []timeWindowInput) []config.TimeWindow {
	if len(in) == 0 {
		return nil
	}
	out := make([]config.TimeWindow, 0, len(in))
	for _, w := range in {
		out = append(out, config.TimeWindow{
			Start:    strings.TrimSpace(w.Start),
			End:      strings.TrimSpace(w.End),
			Priority: w.Priority,
			Only:     w.Only,
		})
	}
	return out
}

func modelInstanceSpecs(instances []config.ModelInstance) []store.ModelInstanceSpec {
	out := make([]store.ModelInstanceSpec, 0, len(instances))
	for _, mi := range instances {
		out = append(out, store.ModelInstanceSpec{
			Instance: mi.Name,
			Upstream: mi.Upstream,
			Priority: mi.Priority,
			Windows:  mi.Windows,
		})
	}
	return out
}

// validateTopology checks that a prospective topology can be routed.
func (s *Server) validateTopology(instances []config.Instance, models []config.Model) error {
	snap := s.router.Snapshot()
	if snap == nil {
		return errors.New("router is not ready")
	}
	cfg := *snap.Config
	cfg.Instances = instances
	cfg.Models = models
	_, err := router.Build(&cfg)
	return err
}

// reloadTopology rebuilds the routing table from the database.
func (s *Server) reloadTopology() error {
	instances, models, err := s.store.Topology(s.box)
	if err != nil {
		return err
	}
	snap := s.router.Snapshot()
	if snap == nil {
		return errors.New("router is not ready")
	}
	cfg := *snap.Config
	cfg.Instances = instances
	cfg.Models = models
	if err := s.router.Reload(&cfg); err != nil {
		return fmt.Errorf("reload router topology: %w", err)
	}
	s.syncWorkBuddyDeviceTokens()
	return nil
}

func (s *Server) keyHint(enc string) string {
	if enc == "" {
		return ""
	}
	plain, err := s.box.Decrypt(enc)
	if err != nil || len(plain) < 4 {
		return "****"
	}
	return "****" + plain[len(plain)-4:]
}

func (s *Server) encryptKey(key string) (string, error) {
	if strings.TrimSpace(key) == "" {
		return "", nil
	}
	return s.box.Encrypt(strings.TrimSpace(key))
}

// encryptQuotaCredential encrypts the extra credential of an instance.
func (s *Server) encryptQuotaCredential(cred config.QuotaCredential) (string, error) {
	if cred.Empty() {
		return "", nil
	}
	raw, err := json.Marshal(cred)
	if err != nil {
		return "", fmt.Errorf("encode quota credential: %w", err)
	}
	encrypted, err := s.box.Encrypt(string(raw))
	if err != nil {
		return "", fmt.Errorf("encrypt quota credential: %w", err)
	}
	return encrypted, nil
}

// encryptMagpieWeb encrypts the management page configuration of a magpie
// gateway for storage.
func (s *Server) encryptMagpieWeb(web config.MagpieWeb) (string, error) {
	if web.Empty() {
		return "", nil
	}
	raw, err := json.Marshal(web)
	if err != nil {
		return "", fmt.Errorf("encode magpie web: %w", err)
	}
	encrypted, err := s.box.Encrypt(string(raw))
	if err != nil {
		return "", fmt.Errorf("encrypt magpie web: %w", err)
	}
	return encrypted, nil
}

// decryptMagpieWeb reads the management page configuration of an instance
// back from its stored form.
func (s *Server) decryptMagpieWeb(encrypted string) (config.MagpieWeb, error) {
	raw, err := s.box.Decrypt(encrypted)
	if err != nil {
		return config.MagpieWeb{}, fmt.Errorf("decrypt magpie web: %w", err)
	}
	var web config.MagpieWeb
	if err := json.Unmarshal([]byte(raw), &web); err != nil {
		return config.MagpieWeb{}, fmt.Errorf("decode magpie web: %w", err)
	}
	return web, nil
}

// quotaCredentialView masks the secret of the quota credential. The access key
// id stays visible: it identifies the credential without granting access.
func (s *Server) quotaCredentialView(encrypted string) (*quotaCredentialView, error) {
	raw, err := s.box.Decrypt(encrypted)
	if err != nil {
		return nil, fmt.Errorf("decrypt quota credential: %w", err)
	}
	var cred config.QuotaCredential
	if err := json.Unmarshal([]byte(raw), &cred); err != nil {
		return nil, fmt.Errorf("decode quota credential: %w", err)
	}
	return &quotaCredentialView{
		AccessKeyID: cred.AccessKeyID,
		SecretHint:  secretHint(cred.SecretAccessKey),
	}, nil
}

// secretHint masks a secret the way the upstream key hint does.
func secretHint(secret string) string {
	if len(secret) < 4 {
		return "****"
	}
	return "****" + secret[len(secret)-4:]
}

// providerCompatView is the legacy aggregated read model of /providers.
type providerCompatView struct {
	ID               int64    `json:"id"`
	Name             string   `json:"name"`
	Preset           string   `json:"preset"`
	PresetName       string   `json:"preset_name,omitempty"`
	Source           string   `json:"source"`
	DocsURL          string   `json:"docs_url,omitempty"`
	KeyHint          string   `json:"key_hint"`
	Models           []string `json:"models"`
	OpenAIBaseURL    string   `json:"openai_base_url"`
	AnthropicBaseURL string   `json:"anthropic_base_url"`
}

// adminProviders keeps the legacy read-only view of the upstream topology so
// existing scripts keep working. New clients use /instances and /models.
func (s *Server) adminProviders(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeAdminError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	records, err := s.store.ListInstanceRecords()
	if err != nil {
		writeAdminError(w, http.StatusInternalServerError, err.Error())
		return
	}
	models, err := s.store.ListModelRecords()
	if err != nil {
		writeAdminError(w, http.StatusInternalServerError, err.Error())
		return
	}
	views := make([]providerCompatView, 0, len(records))
	for _, rec := range records {
		view := providerCompatView{
			ID:      rec.ID,
			Name:    rec.Name,
			Preset:  rec.Preset,
			Source:  "custom",
			KeyHint: s.keyHint(rec.EncryptedKey),
			Models:  []string{},
		}
		for _, ep := range rec.Endpoints {
			switch ep.Protocol {
			case config.ProtocolOpenAI:
				view.OpenAIBaseURL = ep.BaseURL
			case config.ProtocolAnthropic:
				view.AnthropicBaseURL = ep.BaseURL
			}
		}
		for _, m := range models {
			for _, mi := range m.Instances {
				if mi.Instance == rec.Name {
					view.Models = append(view.Models, m.Name)
					break
				}
			}
		}
		if rec.Preset != "" {
			view.Source = "builtin"
			if pr, ok := preset.Lookup(rec.Preset); ok {
				view.PresetName = pr.Label()
				view.DocsURL = pr.DocsURL
			}
		}
		views = append(views, view)
	}
	writeJSON(w, http.StatusOK, views)
}
