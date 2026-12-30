package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/pw/llmgw/internal/config"
	"github.com/pw/llmgw/internal/ingress"
	"github.com/pw/llmgw/internal/netproxy"
	"github.com/pw/llmgw/internal/preset"
	"github.com/pw/llmgw/internal/router"
	"github.com/pw/llmgw/internal/store"
	"github.com/pw/llmgw/internal/transport"
)

const (
	instanceTestTimeout          = 10 * time.Second
	instanceTestMaxResponseBytes = 1 << 20
)

type instanceTestAllowPrivateKey struct{}

type instanceTestInput struct {
	InstanceID           *int64          `json:"instance_id,omitempty"`
	Preset               string          `json:"preset,omitempty"`
	APIKey               *string         `json:"api_key,omitempty"`
	Endpoints            []endpointInput `json:"endpoints,omitempty"`
	AllowPrivateUpstream bool            `json:"allow_private_upstream"`
	ProxyURL             *string         `json:"proxy_url,omitempty"`
}

type endpointTestResult struct {
	Protocol   string `json:"protocol"`
	BaseURL    string `json:"base_url"`
	Status     string `json:"status"` // ok | reachable | auth_error | error
	OK         bool   `json:"ok"`
	HTTPStatus int    `json:"http_status,omitempty"`
	LatencyMS  int64  `json:"latency_ms"`
	ModelCount int    `json:"model_count,omitempty"`
	Message    string `json:"message"`
}

type instanceTestResponse struct {
	OK        bool                 `json:"ok"`
	Endpoints []endpointTestResult `json:"endpoints"`
}

type modelTestInput struct {
	Model string `json:"model"`
}

type modelTestResponse struct {
	Model      string `json:"model"`
	Protocol   string `json:"protocol"`
	OK         bool   `json:"ok"`
	Status     string `json:"status"` // ok | auth_error | error
	HTTPStatus int    `json:"http_status,omitempty"`
	LatencyMS  int64  `json:"latency_ms"`
	Message    string `json:"message"`
}

// adminTestInstanceModel sends a minimal chat/messages probe for one configured
// model on a saved instance through the gateway forwarder so built-in presets,
// account pools, signing, proxies, and protocol adapters all apply identically
// to real traffic.
func (s *Server) adminTestInstanceModel(w http.ResponseWriter, r *http.Request, instanceID int64) {
	if r.Method != http.MethodPost {
		writeAdminError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	var in modelTestInput
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<16)).Decode(&in); err != nil {
		writeAdminError(w, http.StatusBadRequest, "invalid JSON body")
		return
	}
	model := strings.TrimSpace(in.Model)
	if model == "" {
		writeAdminError(w, http.StatusBadRequest, "model is required")
		return
	}
	rec, err := s.findInstanceRecord(instanceID)
	if err != nil {
		writeAdminError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if rec == nil {
		writeAdminError(w, http.StatusNotFound, "instance not found")
		return
	}

	snap := s.router.Snapshot()
	if snap == nil {
		writeAdminError(w, http.StatusServiceUnavailable, "router snapshot unavailable")
		return
	}
	var target *router.Target
	if cands := snap.ByModel[model]; len(cands) > 0 {
		for i := range cands {
			if cands[i].Instance == rec.Name {
				cp := cands[i]
				target = &cp
				break
			}
		}
	}
	if target == nil {
		for _, cands := range snap.ByModel {
			for i := range cands {
				if cands[i].Instance == rec.Name && (cands[i].Model == model || cands[i].UpstreamModel == model) {
					cp := cands[i]
					target = &cp
					break
				}
			}
			if target != nil {
				break
			}
		}
	}
	if target == nil {
		// Fall back to building a single-candidate target directly from the
		// stored instance so models declared on the instance card can be
		// probed even before they are exposed in a public model route.
		built, buildErr := s.buildDirectInstanceTarget(rec.Name, model, snap.Config)
		if buildErr != nil {
			writeJSON(w, http.StatusOK, modelTestResponse{
				Model:   model,
				OK:      false,
				Status:  "error",
				Message: buildErr.Error(),
			})
			return
		}
		target = built
	}

	protocol := target.Protocol
	if protocol == "" {
		protocol = config.ProtocolOpenAI
	}
	stream := target.StreamOnly
	payloadMap := map[string]any{
		"model":      target.Model,
		"max_tokens": 16,
		"messages": []map[string]string{
			{"role": "user", "content": "hi"},
		},
	}
	if stream {
		payloadMap["stream"] = true
	}
	rawBody, err := json.Marshal(payloadMap)
	if err != nil {
		writeAdminError(w, http.StatusInternalServerError, fmt.Sprintf("marshal probe payload: %v", err))
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), 20*time.Second)
	defer cancel()
	reqPath := "/openai/v1/chat/completions"
	if protocol == config.ProtocolAnthropic {
		reqPath = "/anthropic/v1/messages"
	}
	probeReq := httptest.NewRequest(http.MethodPost, reqPath, bytes.NewReader(rawBody)).WithContext(ctx)
	probeReq.Header.Set("Content-Type", "application/json")
	probeRec := httptest.NewRecorder()

	start := time.Now()
	s.forwarder.Forward(probeRec, probeReq, transport.Request{
		Protocol:  protocol,
		Endpoint:  transport.EndpointDefault,
		Meta:      ingress.Meta{Model: target.Model, Stream: stream, RawBody: rawBody},
		Targets:   []router.Target{*target},
		RequestID: requestID(r),
	})
	latencyMS := time.Since(start).Milliseconds()

	res := modelTestResponse{
		Model:      model,
		Protocol:   protocol,
		HTTPStatus: probeRec.Code,
		LatencyMS:  latencyMS,
	}
	respBody := probeRec.Body.Bytes()
	switch {
	case probeRec.Code >= 200 && probeRec.Code < 300:
		res.OK = true
		res.Status = "ok"
		res.Message = "模型响应正常"
	case probeRec.Code == http.StatusUnauthorized || probeRec.Code == http.StatusForbidden:
		res.Status = "auth_error"
		if isAccountPoolPreset(rec.Preset) || isMiniMaxCodePreset(rec.Preset) {
			res.Message = fmt.Sprintf("账号凭证失效或无权限（HTTP %d），请刷新或重新登录账号", probeRec.Code)
		} else {
			res.Message = fmt.Sprintf("鉴权失败（HTTP %d），请检查 API Key", probeRec.Code)
		}
	default:
		res.Status = "error"
		if msg := extractProbeErrorMessage(respBody); msg != "" {
			res.Message = msg
		} else {
			res.Message = fmt.Sprintf("上游返回 HTTP %d", probeRec.Code)
		}
	}
	writeJSON(w, http.StatusOK, res)
}

func (s *Server) buildDirectInstanceTarget(instanceName, model string, baseCfg *config.Config) (*router.Target, error) {
	instances, _, err := s.store.Topology(s.box)
	if err != nil {
		return nil, fmt.Errorf("读取实例配置失败：%w", err)
	}
	var inst *config.Instance
	for i := range instances {
		if instances[i].Name == instanceName {
			inst = &instances[i]
			break
		}
	}
	if inst == nil {
		return nil, errors.New("未找到对应接入点配置")
	}
	var tmpCfg config.Config
	if baseCfg != nil {
		tmpCfg = *baseCfg
	}
	tmpCfg.Instances = []config.Instance{*inst}
	tmpCfg.Models = []config.Model{{
		Name: model,
		Instances: []config.ModelInstance{{
			Name:     inst.Name,
			Upstream: model,
		}},
	}}
	tmpSnap, err := router.Build(&tmpCfg)
	if err != nil {
		return nil, fmt.Errorf("构建测试路由失败：%w", err)
	}
	cands := tmpSnap.ByModel[model]
	if len(cands) == 0 {
		return nil, errors.New("无法为该模型构建测试路由")
	}
	cp := cands[0]
	return &cp, nil
}

func extractProbeErrorMessage(body []byte) string {
	trimmed := bytes.TrimSpace(body)
	if len(trimmed) == 0 {
		return ""
	}
	var obj struct {
		Error struct {
			Message string `json:"message"`
		} `json:"error"`
		Message string `json:"message"`
	}
	if err := json.Unmarshal(trimmed, &obj); err == nil {
		if msg := strings.TrimSpace(obj.Error.Message); msg != "" {
			return msg
		}
		if msg := strings.TrimSpace(obj.Message); msg != "" {
			return msg
		}
	}
	return ""
}

// adminTestSavedInstance probes every protocol endpoint of a stored instance
// using its decrypted API key and optional proxy configuration.
func (s *Server) adminTestSavedInstance(w http.ResponseWriter, r *http.Request, instanceID int64) {
	if r.Method != http.MethodPost {
		writeAdminError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	rec, err := s.findInstanceRecord(instanceID)
	if err != nil {
		writeAdminError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if rec == nil {
		writeAdminError(w, http.StatusNotFound, "instance not found")
		return
	}
	if isAccountPoolPreset(rec.Preset) {
		writeJSON(w, http.StatusOK, s.testAccountPoolInstance(r.Context(), *rec))
		return
	}

	var apiKey string
	if isMiniMaxCodePreset(rec.Preset) {
		apiKey, err = s.resolveMiniMaxCodeAccessToken(r.Context(), *rec, true)
	} else {
		apiKey, err = s.decryptOptional(rec.EncryptedKey)
	}
	if err != nil {
		s.log.Error("decrypt instance key for connectivity test",
			"request_id", requestID(r), "instance", rec.Name, "err", err)
		writeAdminError(w, http.StatusInternalServerError, "cannot resolve stored credential")
		return
	}
	rawProxy, err := s.decryptOptional(rec.EncryptedProxyURL)
	if err != nil {
		s.log.Error("decrypt proxy url for connectivity test",
			"request_id", requestID(r), "instance", rec.Name, "err", err)
		writeAdminError(w, http.StatusInternalServerError, "cannot decrypt stored proxy url")
		return
	}
	proxyURL, err := parseOptionalProxyURL("instance-test", rawProxy)
	if err != nil {
		writeAdminError(w, http.StatusBadRequest, err.Error())
		return
	}

	endpoints, err := resolveTestEndpoints(rec.Preset, rec.Endpoints, rec.AllowPrivateUpstream)
	if err != nil {
		writeAdminError(w, http.StatusBadRequest, err.Error())
		return
	}

	resp := s.runInstanceConnectivityTest(r.Context(), rec.Preset, endpoints, apiKey, proxyURL, rec.AllowPrivateUpstream)
	writeJSON(w, http.StatusOK, resp)
}

// adminTestInstanceDraft probes an unsaved instance form payload. When
// instance_id is supplied (editing an existing instance), omitted API key or
// omitted proxy_url falls back to the stored credentials so the user can test
// without re-entering secrets.
func (s *Server) adminTestInstanceDraft(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeAdminError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	var in instanceTestInput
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
	if existing != nil && presetID == "" {
		presetID = existing.Preset
	}
	if isAccountPoolPreset(presetID) || isMiniMaxCodePreset(presetID) {
		if existing != nil && isAccountPoolPreset(existing.Preset) {
			writeJSON(w, http.StatusOK, s.testAccountPoolInstance(r.Context(), *existing))
			return
		}
		if existing == nil {
			baseURL := ""
			if pr, ok := preset.Lookup(presetID); ok {
				baseURL = strings.TrimRight(pr.OpenAIBaseURL, "/")
			}
			writeJSON(w, http.StatusOK, instanceTestResponse{
				OK: false,
				Endpoints: []endpointTestResult{{
					Protocol: config.ProtocolOpenAI,
					BaseURL:  baseURL,
					Status:   "auth_error",
					OK:       false,
					Message:  "该内置端点无需 API Key，请先创建实例并在「管理账号」中登录账号",
				}},
			})
			return
		}
	}

	var apiKey string
	usingStoredKey := false
	if in.APIKey != nil && strings.TrimSpace(*in.APIKey) != "" {
		apiKey = strings.TrimSpace(*in.APIKey)
	} else if existing != nil {
		var err error
		if isMiniMaxCodePreset(existing.Preset) {
			apiKey, err = s.resolveMiniMaxCodeAccessToken(r.Context(), *existing, true)
		} else {
			apiKey, err = s.decryptOptional(existing.EncryptedKey)
		}
		if err != nil {
			s.log.Error("decrypt instance key for draft connectivity test",
				"request_id", requestID(r), "instance", existing.Name, "err", err)
			writeAdminError(w, http.StatusInternalServerError, "cannot resolve stored credential")
			return
		}
		usingStoredKey = strings.TrimSpace(apiKey) != ""
	}

	var rawProxy string
	if usingStoredKey {
		var err error
		rawProxy, err = s.decryptOptional(existing.EncryptedProxyURL)
		if err != nil {
			s.log.Error("decrypt proxy url for draft connectivity test",
				"request_id", requestID(r), "instance", existing.Name, "err", err)
			writeAdminError(w, http.StatusInternalServerError, "cannot decrypt stored proxy url")
			return
		}
	} else if in.ProxyURL != nil {
		rawProxy = strings.TrimSpace(*in.ProxyURL)
	} else if existing != nil {
		var err error
		rawProxy, err = s.decryptOptional(existing.EncryptedProxyURL)
		if err != nil {
			s.log.Error("decrypt proxy url for draft connectivity test",
				"request_id", requestID(r), "instance", existing.Name, "err", err)
			writeAdminError(w, http.StatusInternalServerError, "cannot decrypt stored proxy url")
			return
		}
	}
	proxyURL, err := parseOptionalProxyURL("instance-test", rawProxy)
	if err != nil {
		writeAdminError(w, http.StatusBadRequest, err.Error())
		return
	}

	rawEndpoints := make([]config.Endpoint, 0, len(in.Endpoints))
	for _, ep := range in.Endpoints {
		rawEndpoints = append(rawEndpoints, config.Endpoint{
			Protocol: strings.ToLower(strings.TrimSpace(ep.Protocol)),
			BaseURL:  strings.TrimRight(strings.TrimSpace(ep.BaseURL), "/"),
		})
	}
	allowPrivate := in.AllowPrivateUpstream
	if usingStoredKey {
		// Reusing a stored key must not let the caller pick where that
		// credential is sent: always probe the endpoints and proxy saved on
		// the instance instead of the caller-supplied ones.
		presetID = existing.Preset
		rawEndpoints = existing.Endpoints
		allowPrivate = existing.AllowPrivateUpstream
	}
	endpoints, err := resolveTestEndpoints(presetID, rawEndpoints, allowPrivate)
	if err != nil {
		writeAdminError(w, http.StatusBadRequest, err.Error())
		return
	}

	resp := s.runInstanceConnectivityTest(r.Context(), presetID, endpoints, apiKey, proxyURL, allowPrivate)
	writeJSON(w, http.StatusOK, resp)
}

func (s *Server) findInstanceRecord(instanceID int64) (*store.InstanceRecord, error) {
	records, err := s.store.ListInstanceRecords()
	if err != nil {
		return nil, err
	}
	for i := range records {
		if records[i].ID == instanceID {
			return &records[i], nil
		}
	}
	return nil, nil
}

func (s *Server) decryptOptional(enc string) (string, error) {
	if enc == "" {
		return "", nil
	}
	return s.box.Decrypt(enc)
}

func parseOptionalProxyURL(owner, raw string) (*url.URL, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil, nil
	}
	normalized, err := config.NormalizeProxyURL(owner, "proxy_url", raw)
	if err != nil {
		return nil, err
	}
	parsed, err := url.Parse(normalized)
	if err != nil {
		return nil, fmt.Errorf("%s: invalid proxy_url: %w", owner, err)
	}
	return parsed, nil
}

func resolveTestEndpoints(presetID string, custom []config.Endpoint, allowPrivate bool) ([]config.Endpoint, error) {
	if presetID != "" {
		pr, ok := preset.Lookup(presetID)
		if !ok {
			return nil, fmt.Errorf("unknown preset %q", presetID)
		}
		// A self-hosted preset's compiled URLs are only defaults: the form
		// may carry the deployment's own address.
		if pr.SelfHosted && len(custom) > 0 {
			return validateTestEndpoints(custom, allowPrivate)
		}
		var out []config.Endpoint
		if pr.OpenAIBaseURL != "" {
			out = append(out, config.Endpoint{
				Protocol: config.ProtocolOpenAI,
				BaseURL:  strings.TrimRight(pr.OpenAIBaseURL, "/"),
			})
		}
		if pr.AnthropicBaseURL != "" {
			out = append(out, config.Endpoint{
				Protocol: config.ProtocolAnthropic,
				BaseURL:  strings.TrimRight(pr.AnthropicBaseURL, "/"),
			})
		}
		if len(out) == 0 {
			return nil, fmt.Errorf("preset %q defines no endpoints", presetID)
		}
		return validateTestEndpoints(out, allowPrivate)
	}

	return validateTestEndpoints(custom, allowPrivate)
}

// validateTestEndpoints checks the protocol, uniqueness and reachability of a
// set of endpoints before a connectivity or model-list query uses them.
func validateTestEndpoints(custom []config.Endpoint, allowPrivate bool) ([]config.Endpoint, error) {
	if len(custom) == 0 {
		return nil, fmt.Errorf("at least one endpoint is required")
	}
	seen := make(map[string]bool, len(custom))
	out := make([]config.Endpoint, 0, len(custom))
	for i, ep := range custom {
		if ep.Protocol != config.ProtocolOpenAI && ep.Protocol != config.ProtocolAnthropic {
			return nil, fmt.Errorf("endpoints[%d]: unsupported protocol %q", i, ep.Protocol)
		}
		if seen[ep.Protocol] {
			return nil, fmt.Errorf("endpoints[%d]: duplicate protocol %q", i, ep.Protocol)
		}
		seen[ep.Protocol] = true
		u, err := url.Parse(ep.BaseURL)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
			return nil, fmt.Errorf("endpoints[%d]: base_url must be a valid http(s) URL", i)
		}
		if err := config.CheckUpstreamHost("instance-test", fmt.Sprintf("endpoints[%d].base_url", i), ep.BaseURL, allowPrivate); err != nil {
			return nil, err
		}
		out = append(out, ep)
	}
	return out, nil
}

func (s *Server) connectivityTestClient() *http.Client {
	blockPrivate := s.forwarder != nil && s.forwarder.BlockPrivate()
	dialer := &net.Dialer{Timeout: instanceTestTimeout, KeepAlive: 30 * time.Second}
	tr := &http.Transport{
		Proxy:                 netproxy.ProxyFunc,
		MaxIdleConns:          8,
		IdleConnTimeout:       30 * time.Second,
		ExpectContinueTimeout: time.Second,
		ForceAttemptHTTP2:     true,
		ResponseHeaderTimeout: instanceTestTimeout,
		DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			if !blockPrivate {
				return dialer.DialContext(ctx, network, addr)
			}
			if _, viaProxy := netproxy.FromContext(ctx); viaProxy {
				return netproxy.DialProxySafe(ctx, dialer, network, addr)
			}
			host, port, err := net.SplitHostPort(addr)
			if err != nil {
				return nil, err
			}
			allowPrivate, _ := ctx.Value(instanceTestAllowPrivateKey{}).(bool)
			ips, err := net.DefaultResolver.LookupNetIP(ctx, "ip", host)
			if err != nil {
				return nil, err
			}
			var dialErrs []error
			for _, ip := range ips {
				if !allowPrivate && config.BlockedAddress(ip) {
					continue
				}
				conn, err := dialer.DialContext(ctx, network, net.JoinHostPort(ip.String(), port))
				if err == nil {
					return conn, nil
				}
				dialErrs = append(dialErrs, fmt.Errorf("%s: %w", ip, err))
			}
			if len(dialErrs) > 0 {
				return nil, fmt.Errorf("upstream host %q: all resolved addresses failed: %w", host, errors.Join(dialErrs...))
			}
			return nil, fmt.Errorf("upstream host %q resolves only to private or reserved addresses", host)
		},
	}
	return &http.Client{
		Timeout:   instanceTestTimeout,
		Transport: tr,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
}

func (s *Server) runInstanceConnectivityTest(
	ctx context.Context,
	presetID string,
	endpoints []config.Endpoint,
	apiKey string,
	proxyURL *url.URL,
	allowPrivate bool,
) instanceTestResponse {
	var extraHeaders map[string]string
	if presetID != "" {
		if pr, ok := preset.Lookup(presetID); ok {
			extraHeaders = pr.Headers
		}
	}
	client := s.connectivityTestClient()
	defer client.CloseIdleConnections()

	results := make([]endpointTestResult, len(endpoints))
	var wg sync.WaitGroup
	for i, ep := range endpoints {
		wg.Add(1)
		go func(idx int, endpoint config.Endpoint) {
			defer wg.Done()
			results[idx] = probeEndpoint(ctx, client, endpoint, apiKey, proxyURL, allowPrivate, extraHeaders)
		}(i, ep)
	}
	wg.Wait()

	allOK := len(results) > 0
	for _, r := range results {
		if !r.OK {
			allOK = false
			break
		}
	}
	return instanceTestResponse{
		OK:        allOK,
		Endpoints: results,
	}
}

func probeEndpoint(
	parent context.Context,
	client *http.Client,
	ep config.Endpoint,
	apiKey string,
	proxyURL *url.URL,
	allowPrivate bool,
	extraHeaders ...map[string]string,
) endpointTestResult {
	res := endpointTestResult{
		Protocol: ep.Protocol,
		BaseURL:  ep.BaseURL,
	}
	ctx, cancel := context.WithTimeout(parent, instanceTestTimeout)
	defer cancel()
	if allowPrivate {
		ctx = context.WithValue(ctx, instanceTestAllowPrivateKey{}, true)
	}
	if proxyURL != nil {
		ctx = netproxy.WithURL(ctx, proxyURL)
	}

	probeURL := ep.BaseURL + "/models"
	if ep.Protocol == config.ProtocolAnthropic {
		probeURL = ep.BaseURL + "/v1/models"
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, probeURL, nil)
	if err != nil {
		res.Status = "error"
		res.Message = netproxy.SanitizeError(err, proxyURL)
		return res
	}
	for _, hdrs := range extraHeaders {
		for k, v := range hdrs {
			req.Header.Set(k, v)
		}
	}
	req.Header.Set("Accept", "application/json")
	if ep.Protocol == config.ProtocolAnthropic {
		req.Header.Set("anthropic-version", "2023-06-01")
		if apiKey != "" {
			req.Header.Set("x-api-key", apiKey)
		}
	} else if apiKey != "" {
		req.Header.Set("Authorization", "Bearer "+apiKey)
	}

	start := time.Now()
	resp, err := client.Do(req)
	res.LatencyMS = time.Since(start).Milliseconds()
	if err != nil {
		res.Status = "error"
		res.Message = netproxy.SanitizeError(err, proxyURL)
		return res
	}
	defer resp.Body.Close()

	res.HTTPStatus = resp.StatusCode
	body, err := io.ReadAll(io.LimitReader(resp.Body, instanceTestMaxResponseBytes))
	if err != nil {
		res.Status = "error"
		res.Message = netproxy.SanitizeError(err, proxyURL)
		return res
	}

	switch {
	case resp.StatusCode >= 200 && resp.StatusCode < 300:
		res.Status = "ok"
		res.OK = true
		if count := countModelsInBody(body); count > 0 {
			res.ModelCount = count
			res.Message = fmt.Sprintf("连接正常（返回 %d 个模型）", count)
		} else {
			res.Message = "连接正常"
		}
	case resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden:
		res.Status = "auth_error"
		res.OK = false
		res.Message = fmt.Sprintf("鉴权失败（HTTP %d），请检查 API Key", resp.StatusCode)
	case resp.StatusCode == http.StatusNotFound || resp.StatusCode == http.StatusMethodNotAllowed:
		res.Status = "reachable"
		res.OK = true
		res.Message = fmt.Sprintf("网络可达，上游未实现 /models 接口（HTTP %d）", resp.StatusCode)
	default:
		res.Status = "error"
		res.OK = false
		res.Message = fmt.Sprintf("上游返回 HTTP %d", resp.StatusCode)
	}
	return res
}

func isAccountPoolPreset(presetID string) bool {
	switch presetID {
	case "atomcode", "workbuddy", "trae-cn", "loomy", "autoclaw-cn":
		return true
	default:
		return false
	}
}

func presetOpenAIBaseURL(rec store.InstanceRecord) string {
	for _, ep := range rec.Endpoints {
		if ep.Protocol == config.ProtocolOpenAI && ep.BaseURL != "" {
			return ep.BaseURL
		}
	}
	if pr, ok := preset.Lookup(rec.Preset); ok {
		return strings.TrimRight(pr.OpenAIBaseURL, "/")
	}
	return ""
}

func (s *Server) testAccountPoolInstance(ctx context.Context, rec store.InstanceRecord) instanceTestResponse {
	switch rec.Preset {
	case "atomcode":
		return s.testAtomCodeInstance(ctx, rec)
	case "workbuddy":
		return s.testWorkBuddyInstance(ctx, rec)
	case "trae-cn":
		return s.testTraeInstance(ctx, rec)
	case "loomy":
		return s.testLoomyInstance(ctx, rec)
	case "autoclaw-cn":
		return s.testAutoClawInstance(ctx, rec)
	default:
		return instanceTestResponse{
			OK: false,
			Endpoints: []endpointTestResult{{
				Protocol: config.ProtocolOpenAI,
				BaseURL:  presetOpenAIBaseURL(rec),
				Status:   "error",
				Message:  fmt.Sprintf("unsupported account-pool preset %q", rec.Preset),
			}},
		}
	}
}

func countModelsInBody(body []byte) int {
	if len(body) == 0 {
		return 0
	}
	var payload struct {
		Data []json.RawMessage `json:"data"`
	}
	if err := json.Unmarshal(body, &payload); err != nil {
		return 0
	}
	return len(payload.Data)
}
