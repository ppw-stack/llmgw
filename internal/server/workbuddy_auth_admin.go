package server

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/pw/llmgw/internal/config"
	"github.com/pw/llmgw/internal/discovery"
	"github.com/pw/llmgw/internal/netproxy"
	"github.com/pw/llmgw/internal/preset"
	"github.com/pw/llmgw/internal/store"
	"github.com/pw/llmgw/internal/workbuddy"
)

// workBuddyRefreshInterval is how often the background refresher scans
// WorkBuddy instances for tokens that need a refresh.
const workBuddyRefreshInterval = 5 * time.Minute

var (
	errWorkBuddyNotLoggedIn    = errors.New("WorkBuddy is not logged in")
	errWorkBuddySessionExpired = errors.New("WorkBuddy login has expired; log in again")
	errNotWorkBuddyInstance    = errors.New("WorkBuddy login is only available on a workbuddy preset instance")
)

// workBuddyLoginAttempt is one pending browser login started from the console.
// Multiple attempts may exist for the same instance so several accounts can be
// logged in concurrently.
type workBuddyLoginAttempt struct {
	ID                 string
	InstanceID         int64
	AuthURL            string
	State              string
	StartedAt          time.Time
	ExpiresAt          time.Time
	Fingerprint        workbuddy.Fingerprint
	ProxyURL           string
	DeviceTokenProfile string
	done               bool
	err                string
	cancel             context.CancelFunc
}

// workBuddyAutomationTimeout bounds a single background check-in or travel
// pass kicked off after creating or updating an instance.
const workBuddyAutomationTimeout = 2 * time.Minute

// workBuddyManager tracks pending login attempts, the per-instance locks that
// serialize token refreshes, and background automation tasks.
type workBuddyManager struct {
	mu                 sync.Mutex
	attempts           map[string]*workBuddyLoginAttempt
	locks              map[int64]*sync.Mutex
	verifying          map[string]bool
	knownInstanceNames map[string]struct{}
	transport          *workBuddyScopedTransport
	httpClient         *http.Client
	now                func() time.Time
	ctx                context.Context
	cancel             context.CancelFunc
	wg                 sync.WaitGroup
}

const maxWorkBuddyScopedTransports = 64

type workBuddyTransportEntry struct {
	tr       *http.Transport
	lastUsed time.Time
}

// workBuddyScopedTransport dispatches WorkBuddy control-plane requests to a
// dedicated *http.Transport per (proxyURL, account) pair. Go's standard HTTP/2
// ClientConnPool keys connections only by host:port and ignores dynamic Proxy
// functions; isolating the Transport prevents different proxies and different
// accounts from sharing one TLS/HTTP2 connection.
type workBuddyScopedTransport struct {
	mu      sync.Mutex
	entries map[string]*workBuddyTransportEntry
}

func newWorkBuddyScopedTransport() *workBuddyScopedTransport {
	return &workBuddyScopedTransport{
		entries: make(map[string]*workBuddyTransportEntry),
	}
}

func (t *workBuddyScopedTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	proxyURL, _ := netproxy.FromContext(req.Context())
	scope := strings.TrimSpace(req.Header.Get("X-User-Id"))
	if scope == "" {
		scope = strings.TrimSpace(req.Header.Get("X-Device-Id"))
	}
	if scope == "" {
		scope = strings.TrimSpace(workbuddy.FingerprintFromContext(req.Context()).DeviceID)
	}
	return t.transportFor(proxyURL, scope).RoundTrip(req)
}

func (t *workBuddyScopedTransport) transportFor(proxyURL *url.URL, scope string) *http.Transport {
	proxyKey := ""
	if proxyURL != nil {
		proxyKey = proxyURL.String()
	}
	key := proxyKey + "|" + scope
	now := time.Now()

	t.mu.Lock()
	defer t.mu.Unlock()
	if entry, ok := t.entries[key]; ok {
		entry.lastUsed = now
		return entry.tr
	}
	if len(t.entries) >= maxWorkBuddyScopedTransports {
		var oldestKey string
		var oldestTime time.Time
		for k, entry := range t.entries {
			if oldestKey == "" || entry.lastUsed.Before(oldestTime) {
				oldestKey = k
				oldestTime = entry.lastUsed
			}
		}
		if oldestKey != "" {
			t.entries[oldestKey].tr.CloseIdleConnections()
			delete(t.entries, oldestKey)
		}
	}
	dialer := &net.Dialer{Timeout: 10 * time.Second, KeepAlive: 30 * time.Second}
	tr := workbuddy.NewNodeTLSTransport(workbuddy.NodeTLSTransportOptions{
		ProxyURL:   proxyURL,
		DirectDial: dialer.DialContext,
		ProxyDial: func(ctx context.Context, network, addr string) (net.Conn, error) {
			return netproxy.DialProxySafe(ctx, dialer, network, addr)
		},
		MaxIdleConns:          8,
		MaxIdleConnsPerHost:   4,
		IdleConnTimeout:       90 * time.Second,
		ExpectContinueTimeout: time.Second,
		ResponseHeaderTimeout: 30 * time.Second,
	})
	t.entries[key] = &workBuddyTransportEntry{tr: tr, lastUsed: now}
	return tr
}

func (t *workBuddyScopedTransport) closeIdleConnections() {
	t.mu.Lock()
	defer t.mu.Unlock()
	for _, entry := range t.entries {
		entry.tr.CloseIdleConnections()
	}
}

func newWorkBuddyManager() *workBuddyManager {
	ctx, cancel := context.WithCancel(context.Background())
	tr := newWorkBuddyScopedTransport()
	return &workBuddyManager{
		attempts:  make(map[string]*workBuddyLoginAttempt),
		locks:     make(map[int64]*sync.Mutex),
		verifying: make(map[string]bool),
		transport: tr,
		httpClient: &http.Client{
			Timeout:   30 * time.Second,
			Transport: tr,
		},
		now:    time.Now,
		ctx:    ctx,
		cancel: cancel,
	}
}

// spawn runs a bounded background task tied to the manager's lifecycle so
// server shutdown can cancel it and wait for it to finish.
func (m *workBuddyManager) spawn(fn func(context.Context)) {
	m.spawnWithTimeout(workBuddyAutomationTimeout, fn)
}

// spawnLong runs a longer background task (such as downloading the official
// Turing SDK) tied to the manager's shutdown lifecycle.
func (m *workBuddyManager) spawnLong(fn func(context.Context)) {
	m.spawnWithTimeout(10*time.Minute, fn)
}

func (m *workBuddyManager) spawnWithTimeout(timeout time.Duration, fn func(context.Context)) {
	m.mu.Lock()
	if m.ctx.Err() != nil {
		m.mu.Unlock()
		return
	}
	base := m.ctx
	m.wg.Add(1)
	m.mu.Unlock()
	go func() {
		defer m.wg.Done()
		ctx, cancel := context.WithTimeout(base, timeout)
		defer cancel()
		fn(ctx)
	}()
}

// shutdown cancels all spawned automation tasks and waits for them to exit.
func (m *workBuddyManager) shutdown() {
	m.mu.Lock()
	cancel := m.cancel
	tr := m.transport
	if cancel != nil {
		cancel()
	}
	m.mu.Unlock()
	m.wg.Wait()
	if tr != nil {
		tr.closeIdleConnections()
	}
}

func (m *workBuddyManager) instanceLock(id int64) *sync.Mutex {
	m.mu.Lock()
	defer m.mu.Unlock()
	lock := m.locks[id]
	if lock == nil {
		lock = &sync.Mutex{}
		m.locks[id] = lock
	}
	return lock
}

// cancelLogin cancels one pending login attempt.
func (m *workBuddyManager) cancelLogin(loginID string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if attempt := m.attempts[loginID]; attempt != nil {
		if attempt.cancel != nil {
			attempt.cancel()
		}
		delete(m.attempts, loginID)
	}
}

// cancelInstanceAttempts cancels every pending login attempt of an instance.
func (m *workBuddyManager) cancelInstanceAttempts(instanceID int64) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for id, attempt := range m.attempts {
		if attempt.InstanceID != instanceID {
			continue
		}
		if attempt.cancel != nil {
			attempt.cancel()
		}
		delete(m.attempts, id)
	}
}

// forgetFinished drops finished (failed) login attempts of an instance.
func (m *workBuddyManager) forgetFinished(instanceID int64) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for id, attempt := range m.attempts {
		if attempt.InstanceID == instanceID && attempt.done {
			delete(m.attempts, id)
		}
	}
}

// workBuddyAuthView is the login state surfaced in the instance view.
type workBuddyAuthView struct {
	// Status is idle / pending / authenticated / expired / error.
	Status      string                           `json:"status"`
	Accounts    []workBuddyAccountAuthView       `json:"accounts"`
	Logins      []workBuddyLoginView             `json:"logins,omitempty"`
	DeviceToken *workbuddy.DeviceTokenStatusView `json:"device_token,omitempty"`
	Error       string                           `json:"error,omitempty"`
}

type workBuddyAccountAuthView struct {
	UID                string                   `json:"uid"`
	Nickname           string                   `json:"nickname,omitempty"`
	Type               string                   `json:"type,omitempty"`
	EnterpriseID       string                   `json:"enterprise_id,omitempty"`
	ExpiresAt          string                   `json:"expires_at,omitempty"`
	RefreshExpiresAt   string                   `json:"refresh_expires_at,omitempty"`
	DeviceID           string                   `json:"device_id,omitempty"`
	DeviceTokenProfile string                   `json:"device_token_profile,omitempty"`
	DeviceTokenReady   bool                     `json:"device_token_ready,omitempty"`
	DeviceTokenStale   bool                     `json:"device_token_stale,omitempty"`
	DeviceTokenSource  string                   `json:"device_token_source,omitempty"`
	ProxyURL           string                   `json:"proxy_url,omitempty"`
	ProxyHasAuth       bool                     `json:"proxy_has_auth,omitempty"`
	SessionDead        bool                     `json:"session_dead,omitempty"`
	SessionDeadAt      string                   `json:"session_dead_at,omitempty"`
	SessionDeadReason  string                   `json:"session_dead_reason,omitempty"`
	LastCheckinDate    string                   `json:"last_checkin_date,omitempty"`
	LastCheckinAt      string                   `json:"last_checkin_at,omitempty"`
	LastCheckinStatus  string                   `json:"last_checkin_status,omitempty"`
	CheckinStatus      *workbuddy.CheckinStatus `json:"checkin_status,omitempty"`
	TravelStatus       *workbuddy.TravelStatus  `json:"travel_status,omitempty"`
	Credits            *workbuddy.CreditsInfo   `json:"credits,omitempty"`
	Expired            bool                     `json:"expired,omitempty"`
}

type workBuddyLoginView struct {
	LoginID      string `json:"login_id"`
	AuthURL      string `json:"auth_url,omitempty"`
	Status       string `json:"status"`
	Error        string `json:"error,omitempty"`
	ExpiresAt    string `json:"expires_at,omitempty"`
	ProxyURL     string `json:"proxy_url,omitempty"`
	ProxyHasAuth bool   `json:"proxy_has_auth,omitempty"`
}

func (s *Server) workBuddyInstanceRecord(instanceID int64) (*store.InstanceRecord, error) {
	rec, err := s.store.GetInstanceRecord(instanceID)
	if err != nil {
		return nil, err
	}
	if rec.Preset != "workbuddy" {
		return nil, errNotWorkBuddyInstance
	}
	return rec, nil
}

// workBuddyProxyURL returns the decrypted outbound proxy of an instance, or
// nil when it has none or the stored value cannot be read.
func (s *Server) workBuddyProxyURL(rec store.InstanceRecord) *url.URL {
	if rec.EncryptedProxyURL == "" {
		return nil
	}
	plain, err := s.box.Decrypt(rec.EncryptedProxyURL)
	if err != nil {
		s.log.Warn("decrypt proxy url for WorkBuddy", "instance", rec.Name, "err", err)
		return nil
	}
	parsed, err := url.Parse(plain)
	if err != nil {
		s.log.Warn("parse proxy url for WorkBuddy", "instance", rec.Name, "err", err)
		return nil
	}
	return parsed
}

func (s *Server) workBuddyContext(ctx context.Context, rec store.InstanceRecord) context.Context {
	return netproxy.WithURL(ctx, s.workBuddyProxyURL(rec))
}

// workBuddyAccountProxyURL returns the per-account proxy URL when configured,
// otherwise falling back to the instance-level proxy URL.
func (s *Server) workBuddyAccountProxyURL(rec store.InstanceRecord, rawAccountProxy string) *url.URL {
	trimmed := strings.TrimSpace(rawAccountProxy)
	if trimmed != "" {
		parsed, err := url.Parse(trimmed)
		if err == nil {
			return parsed
		}
		s.log.Warn("parse account proxy url for WorkBuddy", "instance", rec.Name, "err", err)
	}
	return s.workBuddyProxyURL(rec)
}

func (s *Server) workBuddyAccountContext(ctx context.Context, rec store.InstanceRecord, account workbuddy.StoredAuth) context.Context {
	ctx = netproxy.WithURL(ctx, s.workBuddyAccountProxyURL(rec, account.ProxyURL))
	ctx = workbuddy.WithFingerprint(ctx, account.Fingerprint())
	return s.withWorkBuddyDeviceTokenContext(ctx, rec.Name, account.Account.UID, account.DeviceTokenProfile)
}

func (s *Server) withWorkBuddyDeviceTokenContext(ctx context.Context, instanceName, uid, profile string) context.Context {
	if s.deviceTokens == nil {
		return ctx
	}
	if platform := s.deviceTokens.ResolveClientPlatform(instanceName); platform != "" {
		ctx = workbuddy.WithClientPlatform(ctx, platform)
	}
	if tok, _ := s.deviceTokens.ResolveDeviceToken(instanceName, uid, profile); tok != "" {
		ctx = workbuddy.WithDeviceToken(ctx, tok)
	}
	return ctx
}

func (s *Server) workBuddyClient(rec store.InstanceRecord) (*workbuddy.Client, error) {
	for _, ep := range rec.Endpoints {
		if ep.Protocol == config.ProtocolOpenAI && ep.BaseURL != "" {
			return workbuddy.NewClient(ep.BaseURL, s.workbuddy.httpClient)
		}
	}
	return nil, fmt.Errorf("instance %q has no OpenAI endpoint", rec.Name)
}

func (s *Server) decryptWorkBuddyAccounts(rec store.InstanceRecord) ([]workbuddy.StoredAuth, error) {
	if rec.EncryptedWorkBuddyAuth == "" {
		return nil, nil
	}
	plain, err := s.box.Decrypt(rec.EncryptedWorkBuddyAuth)
	if err != nil {
		return nil, fmt.Errorf("decrypt WorkBuddy auth: %w", err)
	}
	return workbuddy.DecodeStoredAccounts(plain)
}

func (s *Server) saveWorkBuddyAccounts(rec store.InstanceRecord, accounts []workbuddy.StoredAuth) error {
	if err := s.writeWorkBuddyAccounts(rec, accounts); err != nil {
		return err
	}
	if err := s.reloadTopology(); err != nil {
		return fmt.Errorf("reload topology after WorkBuddy auth update: %w", err)
	}
	return nil
}

// writeWorkBuddyAccounts persists the encrypted account pool without touching
// the routing topology. Used when only display metadata (credits) changes.
func (s *Server) writeWorkBuddyAccounts(rec store.InstanceRecord, accounts []workbuddy.StoredAuth) error {
	raw, err := workbuddy.EncodeStoredAccounts(accounts)
	if err != nil {
		return err
	}
	encrypted := ""
	if raw != "" {
		encrypted, err = s.box.Encrypt(raw)
		if err != nil {
			return fmt.Errorf("encrypt WorkBuddy auth: %w", err)
		}
	}
	if err := s.store.SetInstanceWorkBuddyAuth(rec.ID, encrypted); err != nil {
		return fmt.Errorf("store WorkBuddy auth: %w", err)
	}
	return nil
}

func formatOptionalTime(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return t.UTC().Format(time.RFC3339)
}

// adminWorkBuddyPresetModels answers POST /admin/api/preset-models for the
// workbuddy preset. WorkBuddy has no static API key and no OpenAI-style
// /models route, so the query uses a stored logged-in account token against
// /v2/enterprises/personal/models. Without a saved logged-in instance it
// falls back to the preset suggestions together with a warning.
func (s *Server) testWorkBuddyInstance(parent context.Context, rec store.InstanceRecord) instanceTestResponse {
	res := endpointTestResult{
		Protocol: "openai",
		BaseURL:  presetOpenAIBaseURL(rec),
	}
	accounts, err := s.decryptWorkBuddyAccounts(rec)
	if err != nil {
		res.Status = "error"
		res.Message = fmt.Sprintf("读取 WorkBuddy 账号池失败：%v", err)
		return instanceTestResponse{OK: false, Endpoints: []endpointTestResult{res}}
	}
	now := s.workbuddy.now()
	var chosen *workbuddy.StoredAuth
	for i := range accounts {
		if accounts[i].AccessToken == "" || accounts[i].SessionDead {
			continue
		}
		if !accounts[i].RefreshExpiresAt.IsZero() && !now.Before(accounts[i].RefreshExpiresAt) {
			continue
		}
		chosen = &accounts[i]
		break
	}
	if chosen == nil {
		for i := range accounts {
			if accounts[i].AccessToken != "" && !accounts[i].SessionDead {
				chosen = &accounts[i]
				break
			}
		}
	}
	if chosen == nil || chosen.AccessToken == "" {
		res.Status = "auth_error"
		res.Message = "暂无可用 WorkBuddy 登录账号，请先在「管理账号」中登录"
		return instanceTestResponse{OK: false, Endpoints: []endpointTestResult{res}}
	}
	client, err := s.workBuddyClient(rec)
	if err != nil {
		sanitized := netproxy.SanitizeError(err, s.workBuddyAccountProxyURL(rec, chosen.ProxyURL))
		s.log.Warn("workbuddy client init failed", "instance_id", rec.ID, "err", sanitized)
		res.Status = "error"
		res.Message = sanitized
		return instanceTestResponse{OK: false, Endpoints: []endpointTestResult{res}}
	}
	ctx, cancel := context.WithTimeout(s.workBuddyAccountContext(parent, rec, *chosen), instanceTestTimeout)
	defer cancel()
	start := time.Now()
	models, err := client.ListModels(ctx, chosen.AccessToken, chosen.Account.UID, chosen.Domain)
	res.LatencyMS = time.Since(start).Milliseconds()
	if err != nil {
		sanitized := netproxy.SanitizeError(err, s.workBuddyAccountProxyURL(rec, chosen.ProxyURL))
		var apiErr *workbuddy.APIError
		if workbuddy.IsUnauthorized(err) || (errors.As(err, &apiErr) && apiErr.Status == http.StatusForbidden) {
			res.Status = "auth_error"
			res.Message = "账号凭证已失效，请刷新或重新登录 WorkBuddy 账号"
		} else {
			res.Status = "error"
			res.Message = sanitized
		}
		return instanceTestResponse{OK: false, Endpoints: []endpointTestResult{res}}
	}
	res.OK = true
	res.Status = "ok"
	res.HTTPStatus = http.StatusOK
	res.ModelCount = len(models)
	if len(models) > 0 {
		res.Message = fmt.Sprintf("连接正常（返回 %d 个模型）", len(models))
	} else {
		res.Message = "连接正常"
	}
	return instanceTestResponse{OK: true, Endpoints: []endpointTestResult{res}}
}

func (s *Server) adminWorkBuddyPresetModels(w http.ResponseWriter, r *http.Request, existing *store.InstanceRecord, pr preset.Preset) {
	suggested, err := config.PresetModels(pr.ID)
	if err != nil {
		s.log.Error("load preset suggested models", "method", r.Method, "path", r.URL.Path,
			"request_id", requestID(r), "preset", pr.ID, "err", err)
		writeAdminError(w, http.StatusInternalServerError, "failed to load preset models")
		return
	}
	view := presetModelsView{
		Models:    []discovery.Candidate{},
		Suggested: suggested,
		Warning:   presetModelsWarning(pr),
	}
	if existing == nil {
		view.Warning = joinWarnings(view.Warning, "请先保存接入点并登录 WorkBuddy 账号，再从上游拉取模型")
		writeJSON(w, http.StatusOK, view)
		return
	}
	accounts, err := s.decryptWorkBuddyAccounts(*existing)
	if err != nil {
		s.log.Error("read WorkBuddy auth for model list",
			"request_id", requestID(r), "instance", existing.Name, "err", err)
		writeAdminError(w, http.StatusInternalServerError, "cannot read WorkBuddy login state")
		return
	}
	now := s.workbuddy.now()
	var chosen *workbuddy.StoredAuth
	for i := range accounts {
		if accounts[i].AccessToken == "" || accounts[i].SessionDead {
			continue
		}
		if !accounts[i].RefreshExpiresAt.IsZero() && !now.Before(accounts[i].RefreshExpiresAt) {
			continue
		}
		chosen = &accounts[i]
		break
	}
	if chosen == nil && len(accounts) > 0 {
		for i := range accounts {
			if accounts[i].AccessToken != "" && !accounts[i].SessionDead {
				chosen = &accounts[i]
				break
			}
		}
	}
	if chosen == nil || chosen.AccessToken == "" {
		view.Warning = joinWarnings(view.Warning, "WorkBuddy 尚未登录，请先在接入点卡片上登录账号")
		writeJSON(w, http.StatusOK, view)
		return
	}
	client, err := s.workBuddyClient(*existing)
	if err != nil {
		writeAdminError(w, http.StatusBadRequest, err.Error())
		return
	}
	ctx, cancel := context.WithTimeout(s.workBuddyAccountContext(r.Context(), *existing, *chosen), presetModelsTimeout)
	defer cancel()
	models, err := client.ListModels(ctx, chosen.AccessToken, chosen.Account.UID, chosen.Domain)
	if err != nil {
		s.log.Warn("query WorkBuddy model list", "method", r.Method, "path", r.URL.Path,
			"request_id", requestID(r), "preset", pr.ID,
			"err", netproxy.SanitizeError(err, s.workBuddyAccountProxyURL(*existing, chosen.ProxyURL)))
		view.Warning = joinWarnings(view.Warning, presetModelsFallbackWarning(pr, true))
		writeJSON(w, http.StatusOK, view)
		return
	}
	seen := make(map[string]bool, len(models))
	for _, model := range models {
		id := strings.TrimSpace(model.ID)
		if id == "" || model.Disabled || seen[id] || workbuddyModelIsMedia(model.Tags) {
			continue
		}
		seen[id] = true
		view.Models = append(view.Models, discovery.Candidate{
			ID:        id,
			Protocols: []string{config.ProtocolOpenAI},
		})
	}
	if len(view.Models) == 0 {
		view.Warning = joinWarnings(view.Warning, presetModelsFallbackWarning(pr, false))
	}
	writeJSON(w, http.StatusOK, view)
}

func workbuddyModelIsMedia(tags []string) bool {
	for _, tag := range tags {
		switch strings.ToLower(tag) {
		case "text-to-image", "image-to-image", "text-to-video", "image-to-video":
			return true
		}
	}
	return false
}

// workBuddyAuthView builds the read view of one instance's login state.
func (s *Server) workBuddyAuthView(rec store.InstanceRecord) *workBuddyAuthView {
	if rec.Preset != "workbuddy" {
		return nil
	}
	view := &workBuddyAuthView{Accounts: []workBuddyAccountAuthView{}}
	accounts, err := s.decryptWorkBuddyAccounts(rec)
	readErr := err
	now := s.workbuddy.now()
	if err != nil {
		s.log.Error("read WorkBuddy auth", "instance", rec.Name, "err", err)
	} else {
		for _, auth := range accounts {
			expired := !auth.RefreshExpiresAt.IsZero() && !now.Before(auth.RefreshExpiresAt)
			redactedProxy, proxyHasAuth := config.RedactProxyURL(auth.ProxyURL)
			var dtReady, dtStale bool
			dtSource := "none"
			if s.deviceTokens != nil {
				acctUID := strings.TrimSpace(auth.Account.UID)
				if acctUID == "" {
					acctUID = workbuddy.AccountKey(auth)
				}
				dt := s.deviceTokens.AccountStatus(rec.Name, acctUID, auth.DeviceTokenProfile)
				dtReady = dt.Ready
				dtStale = dt.Stale
				dtSource = dt.Source
			}
			view.Accounts = append(view.Accounts, workBuddyAccountAuthView{
				UID:                auth.Account.UID,
				Nickname:           auth.Account.Nickname,
				Type:               auth.Account.Type,
				EnterpriseID:       auth.Account.EnterpriseID,
				ExpiresAt:          formatOptionalTime(auth.ExpiresAt),
				RefreshExpiresAt:   formatOptionalTime(auth.RefreshExpiresAt),
				DeviceID:           auth.DeviceID,
				DeviceTokenProfile: auth.DeviceTokenProfile,
				DeviceTokenReady:   dtReady,
				DeviceTokenStale:   dtStale,
				DeviceTokenSource:  dtSource,
				ProxyURL:           redactedProxy,
				ProxyHasAuth:       proxyHasAuth,
				SessionDead:        auth.SessionDead,
				SessionDeadAt:      auth.SessionDeadAt,
				SessionDeadReason:  auth.SessionDeadReason,
				LastCheckinDate:    auth.LastCheckinDate,
				LastCheckinAt:      auth.LastCheckinAt,
				LastCheckinStatus:  auth.LastCheckinStatus,
				CheckinStatus:      auth.CheckinStatus,
				TravelStatus:       auth.TravelStatus,
				Credits:            auth.Credits,
				Expired:            expired,
			})
		}
	}

	s.workbuddy.mu.Lock()
	for _, attempt := range s.workbuddy.attempts {
		if attempt.InstanceID != rec.ID {
			continue
		}
		status := "pending"
		authURL := attempt.AuthURL
		errMsg := ""
		if attempt.done {
			status = "error"
			authURL = ""
			errMsg = attempt.err
		}
		redactedProxy, proxyHasAuth := config.RedactProxyURL(attempt.ProxyURL)
		view.Logins = append(view.Logins, workBuddyLoginView{
			LoginID:      attempt.ID,
			AuthURL:      authURL,
			Status:       status,
			Error:        errMsg,
			ExpiresAt:    formatOptionalTime(attempt.ExpiresAt),
			ProxyURL:     redactedProxy,
			ProxyHasAuth: proxyHasAuth,
		})
	}
	s.workbuddy.mu.Unlock()
	sort.Slice(view.Logins, func(i, j int) bool { return view.Logins[i].LoginID < view.Logins[j].LoginID })

	hasPending := false
	hasValid := false
	hasExpired := false
	hasDead := false
	for _, login := range view.Logins {
		if login.Status == "pending" {
			hasPending = true
		}
	}
	for _, account := range view.Accounts {
		switch {
		case account.SessionDead:
			hasDead = true
		case account.Expired:
			hasExpired = true
		default:
			hasValid = true
		}
	}
	switch {
	case readErr != nil:
		view.Status = "error"
		view.Error = "无法读取 WorkBuddy 登录状态"
	case hasPending:
		view.Status = "pending"
	case hasValid:
		view.Status = "authenticated"
	case hasDead:
		view.Status = "expired"
		view.Error = "登录会话已失效，请重新登录"
	case hasExpired:
		view.Status = "expired"
		view.Error = "登录已过期，请重新登录"
	default:
		view.Status = "idle"
	}
	view.DeviceToken = s.workBuddyDeviceTokenStatusFor(rec, accounts)
	return view
}

// adminWorkBuddy routes the per-instance WorkBuddy operations.
func (s *Server) adminWorkBuddy(w http.ResponseWriter, r *http.Request, id *adminIdentity, instanceID int64, action string) {
	switch {
	case action == "login":
		switch r.Method {
		case http.MethodGet:
			rec, err := s.workBuddyInstanceRecord(instanceID)
			if err != nil {
				s.writeWorkBuddyError(w, err)
				return
			}
			writeJSON(w, http.StatusOK, s.workBuddyAuthView(*rec))
		case http.MethodPost:
			s.startWorkBuddyLogin(w, r, id, instanceID)
		case http.MethodDelete:
			rec, err := s.workBuddyInstanceRecord(instanceID)
			if err != nil {
				s.writeWorkBuddyError(w, err)
				return
			}
			s.workbuddy.cancelInstanceAttempts(instanceID)
			s.audit(r, id.Username, "instance.workbuddy_login_cancel", rec.Name, "success")
			writeJSON(w, http.StatusOK, s.workBuddyAuthView(*rec))
		default:
			writeAdminError(w, http.StatusMethodNotAllowed, "method not allowed")
		}
	case strings.HasPrefix(action, "login/"):
		if r.Method != http.MethodDelete {
			writeAdminError(w, http.StatusMethodNotAllowed, "method not allowed")
			return
		}
		loginID := strings.TrimSpace(strings.TrimPrefix(action, "login/"))
		if loginID == "" {
			writeAdminError(w, http.StatusBadRequest, "login id is required")
			return
		}
		s.cancelWorkBuddyLogin(w, r, id, instanceID, loginID)
	case action == "logout":
		if r.Method != http.MethodPost {
			writeAdminError(w, http.StatusMethodNotAllowed, "method not allowed")
			return
		}
		s.adminWorkBuddyLogout(w, r, id, instanceID)
	case action == "device-token":
		switch r.Method {
		case http.MethodGet:
			s.adminWorkBuddyDeviceTokenStatus(w, r, instanceID)
		case http.MethodPut:
			s.adminWorkBuddyDeviceTokenPush(w, r, id, instanceID, "")
		case http.MethodDelete:
			s.adminWorkBuddyDeviceTokenClear(w, r, id, instanceID, "")
		default:
			writeAdminError(w, http.StatusMethodNotAllowed, "method not allowed")
		}
	case action == "device-token/config":
		if r.Method != http.MethodPut {
			writeAdminError(w, http.StatusMethodNotAllowed, "method not allowed")
			return
		}
		s.adminWorkBuddyDeviceTokenConfig(w, r, id, instanceID)
	case action == "device-token/refresh":
		if r.Method != http.MethodPost {
			writeAdminError(w, http.StatusMethodNotAllowed, "method not allowed")
			return
		}
		s.adminWorkBuddyDeviceTokenRefresh(w, r, id, instanceID)
	case action == "device-token/bootstrap":
		if r.Method != http.MethodPost {
			writeAdminError(w, http.StatusMethodNotAllowed, "method not allowed")
			return
		}
		s.adminWorkBuddyDeviceTokenBootstrap(w, r, id, instanceID)
	case strings.HasPrefix(action, "accounts/"):
		rest := strings.TrimPrefix(action, "accounts/")
		if strings.HasSuffix(rest, "/proxy") {
			if r.Method != http.MethodPut && r.Method != http.MethodPatch {
				writeAdminError(w, http.StatusMethodNotAllowed, "method not allowed")
				return
			}
			uid := strings.TrimSpace(strings.TrimSuffix(rest, "/proxy"))
			if uid == "" {
				writeAdminError(w, http.StatusBadRequest, "account id is required")
				return
			}
			s.adminWorkBuddySetAccountProxy(w, r, id, instanceID, uid)
			return
		}
		if strings.HasSuffix(rest, "/device-token") {
			uid := strings.TrimSpace(strings.TrimSuffix(rest, "/device-token"))
			if uid == "" {
				writeAdminError(w, http.StatusBadRequest, "account id is required")
				return
			}
			switch r.Method {
			case http.MethodPut:
				s.adminWorkBuddyDeviceTokenPush(w, r, id, instanceID, uid)
			case http.MethodDelete:
				s.adminWorkBuddyDeviceTokenClear(w, r, id, instanceID, uid)
			default:
				writeAdminError(w, http.StatusMethodNotAllowed, "method not allowed")
			}
			return
		}
		if strings.HasSuffix(rest, "/device-token-profile") {
			if r.Method != http.MethodPut && r.Method != http.MethodPatch {
				writeAdminError(w, http.StatusMethodNotAllowed, "method not allowed")
				return
			}
			uid := strings.TrimSpace(strings.TrimSuffix(rest, "/device-token-profile"))
			if uid == "" {
				writeAdminError(w, http.StatusBadRequest, "account id is required")
				return
			}
			s.adminWorkBuddySetAccountProfile(w, r, id, instanceID, uid)
			return
		}
		if r.Method != http.MethodDelete {
			writeAdminError(w, http.StatusMethodNotAllowed, "method not allowed")
			return
		}
		uid := strings.TrimSpace(rest)
		if uid == "" {
			writeAdminError(w, http.StatusBadRequest, "account id is required")
			return
		}
		s.adminWorkBuddyLogoutAccount(w, r, id, instanceID, uid)
	case action == "refresh":
		if r.Method != http.MethodPost {
			writeAdminError(w, http.StatusMethodNotAllowed, "method not allowed")
			return
		}
		s.adminWorkBuddyRefresh(w, r, id, instanceID)
	default:
		writeAdminError(w, http.StatusNotFound, "unknown WorkBuddy action")
	}
}

type workBuddyProxyInput struct {
	ProxyURL           string `json:"proxy_url"`
	DeviceTokenProfile string `json:"device_token_profile"`
}

func (s *Server) startWorkBuddyLogin(w http.ResponseWriter, r *http.Request, id *adminIdentity, instanceID int64) {
	rec, err := s.workBuddyInstanceRecord(instanceID)
	if err != nil {
		s.writeWorkBuddyError(w, err)
		return
	}
	client, err := s.workBuddyClient(*rec)
	if err != nil {
		writeAdminError(w, http.StatusBadRequest, err.Error())
		return
	}
	var in workBuddyProxyInput
	if r.Body != nil {
		if derr := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10)).Decode(&in); derr != nil && !errors.Is(derr, io.EOF) {
			writeAdminError(w, http.StatusBadRequest, "invalid JSON body")
			return
		}
	}
	normalizedProxy, err := config.NormalizeProxyURL(rec.Name, "proxy_url", in.ProxyURL)
	if err != nil {
		writeAdminError(w, http.StatusBadRequest, err.Error())
		return
	}
	loginProfile := strings.TrimSpace(in.DeviceTokenProfile)
	if loginProfile != "" && workbuddy.SanitizeDeviceTokenKey(loginProfile) == "" {
		writeAdminError(w, http.StatusBadRequest, "device_token_profile must contain only [A-Za-z0-9._-] without '..'")
		return
	}
	s.workbuddy.forgetFinished(instanceID)

	effectiveProxy := s.workBuddyAccountProxyURL(*rec, normalizedProxy)
	fingerprint, err := workbuddy.NewFingerprint()
	if err != nil {
		s.log.Error("generate WorkBuddy fingerprint", "instance", rec.Name, "err", err)
		writeAdminError(w, http.StatusInternalServerError, "failed to generate WorkBuddy device fingerprint")
		return
	}
	startBase := s.withWorkBuddyDeviceTokenContext(
		workbuddy.WithFingerprint(netproxy.WithURL(r.Context(), effectiveProxy), fingerprint),
		rec.Name, "", loginProfile)
	startCtx, cancelStart := context.WithTimeout(startBase, 15*time.Second)
	state, err := client.StartAuthWithFingerprint(startCtx, fingerprint)
	cancelStart()
	if err != nil {
		s.log.Warn("start WorkBuddy login failed", "instance", rec.Name, "err", err)
		writeAdminError(w, http.StatusBadGateway, "failed to start WorkBuddy login: "+netproxy.SanitizeError(err, effectiveProxy))
		return
	}

	pollBase := s.withWorkBuddyDeviceTokenContext(
		workbuddy.WithFingerprint(netproxy.WithURL(context.Background(), effectiveProxy), fingerprint),
		rec.Name, "", loginProfile)
	pollCtx, cancelPoll := context.WithTimeout(pollBase, workbuddy.LoginTimeout)
	attempt := &workBuddyLoginAttempt{
		ID:                 newLoginAttemptID(),
		InstanceID:         instanceID,
		AuthURL:            state.AuthURL,
		State:              state.State,
		StartedAt:          s.workbuddy.now(),
		ExpiresAt:          s.workbuddy.now().Add(workbuddy.LoginTimeout),
		Fingerprint:        fingerprint,
		ProxyURL:           normalizedProxy,
		DeviceTokenProfile: loginProfile,
		cancel:             cancelPoll,
	}
	s.workbuddy.mu.Lock()
	s.workbuddy.attempts[attempt.ID] = attempt
	s.workbuddy.mu.Unlock()

	go s.pollWorkBuddyLogin(pollCtx, cancelPoll, *rec, attempt, client)

	s.audit(r, id.Username, "instance.workbuddy_login_start", rec.Name, "success")
	redactedProxy, proxyHasAuth := config.RedactProxyURL(normalizedProxy)
	writeJSON(w, http.StatusAccepted, map[string]any{
		"login_id":       attempt.ID,
		"auth_url":       attempt.AuthURL,
		"expires_in":     int(workbuddy.LoginTimeout / time.Second),
		"proxy_url":      redactedProxy,
		"proxy_has_auth": proxyHasAuth,
	})
}

func (s *Server) cancelWorkBuddyLogin(w http.ResponseWriter, r *http.Request, id *adminIdentity, instanceID int64, loginID string) {
	rec, err := s.workBuddyInstanceRecord(instanceID)
	if err != nil {
		s.writeWorkBuddyError(w, err)
		return
	}
	s.workbuddy.cancelLogin(loginID)
	s.audit(r, id.Username, "instance.workbuddy_login_cancel", rec.Name, "success")
	writeJSON(w, http.StatusOK, s.workBuddyAuthView(*rec))
}

func (s *Server) pollWorkBuddyLogin(
	ctx context.Context,
	cancel context.CancelFunc,
	rec store.InstanceRecord,
	attempt *workBuddyLoginAttempt,
	client *workbuddy.Client,
) {
	defer cancel()
	var account *workbuddy.Account
	token, err := client.WaitToken(ctx, attempt.State)
	if err == nil {
		account, err = client.WaitAccount(ctx, token.AccessToken)
	}
	if err == nil {
		lock := s.workbuddy.instanceLock(rec.ID)
		lock.Lock()
		func() {
			defer lock.Unlock()
			latest, getErr := s.store.GetInstanceRecord(rec.ID)
			if getErr != nil {
				err = getErr
				return
			}
			accounts, decodeErr := s.decryptWorkBuddyAccounts(*latest)
			if decodeErr != nil {
				err = decodeErr
				return
			}
			auth := workbuddy.NewStoredAuth(token, account, s.workbuddy.now())
			auth.DeviceNonce = attempt.Fingerprint.DeviceNonce
			auth.DeviceID = attempt.Fingerprint.DeviceID
			auth.DeviceName = attempt.Fingerprint.DeviceName
			auth.ProxyURL = attempt.ProxyURL
			auth.DeviceTokenProfile = attempt.DeviceTokenProfile
			for _, existing := range accounts {
				if existing.Account.UID != "" && existing.Account.UID == auth.Account.UID {
					if auth.ProxyURL == "" {
						auth.ProxyURL = existing.ProxyURL
					}
					if auth.DeviceTokenProfile == "" {
						auth.DeviceTokenProfile = existing.DeviceTokenProfile
					}
					auth.LastCheckinDate = existing.LastCheckinDate
					auth.LastCheckinAt = existing.LastCheckinAt
					auth.LastCheckinStatus = existing.LastCheckinStatus
					auth.CheckinStatus = existing.CheckinStatus
					auth.TravelStatus = existing.TravelStatus
					auth.Credits = existing.Credits
					break
				}
			}
			accounts = workbuddy.UpsertStoredAccount(accounts, auth)
			err = s.saveWorkBuddyAccounts(*latest, accounts)
		}()
	}

	s.workbuddy.mu.Lock()
	if cur := s.workbuddy.attempts[attempt.ID]; cur == attempt {
		if err == nil {
			delete(s.workbuddy.attempts, attempt.ID)
		} else {
			attempt.done = true
			attempt.cancel = nil
			if errors.Is(err, context.Canceled) {
				attempt.err = "登录已取消"
			} else {
				attempt.err = s.workBuddyErrorMessage(err, rec, attempt.ProxyURL)
			}
		}
	}
	s.workbuddy.mu.Unlock()

	if err != nil {
		if errors.Is(err, context.Canceled) {
			s.log.Info("WorkBuddy login canceled", "instance", rec.Name)
			return
		}
		s.log.Warn("WorkBuddy login failed", "instance", rec.Name, "err", err)
		_ = s.store.Audit(store.AuditEntry{
			TS: time.Now(), Actor: "system", Action: "instance.workbuddy_login", Target: rec.Name, Result: "failure",
		})
		return
	}
	s.log.Info("WorkBuddy login succeeded", "instance", rec.Name, "uid", accountUID(account))
	_ = s.store.Audit(store.AuditEntry{
		TS: time.Now(), Actor: "system", Action: "instance.workbuddy_login", Target: rec.Name, Result: "success",
	})
	go s.refreshWorkBuddyCheckinStatusInstance(context.Background(), rec.ID)
	go s.refreshWorkBuddyCreditsInstance(context.Background(), rec.ID)
}

func accountUID(account *workbuddy.Account) string {
	if account == nil {
		return ""
	}
	return account.UID
}

func (s *Server) workBuddyErrorMessage(err error, rec store.InstanceRecord, accountProxy string) string {
	proxyURL := s.workBuddyAccountProxyURL(rec, accountProxy)
	if errors.Is(err, context.DeadlineExceeded) {
		return "登录超时，请重新发起登录"
	}
	if errors.Is(err, context.Canceled) {
		return "登录已取消"
	}
	return netproxy.SanitizeError(err, proxyURL)
}

func (s *Server) writeWorkBuddyError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, store.ErrNotFound):
		writeAdminError(w, http.StatusNotFound, "instance not found")
	case errors.Is(err, errNotWorkBuddyInstance):
		writeAdminError(w, http.StatusBadRequest, err.Error())
	default:
		writeAdminError(w, http.StatusInternalServerError, "internal error")
	}
}

// adminWorkBuddyLogout revokes every stored account and clears the auth blob.
func (s *Server) adminWorkBuddyLogout(w http.ResponseWriter, r *http.Request, id *adminIdentity, instanceID int64) {
	rec, err := s.workBuddyInstanceRecord(instanceID)
	if err != nil {
		s.writeWorkBuddyError(w, err)
		return
	}
	s.workbuddy.cancelInstanceAttempts(instanceID)
	lock := s.workbuddy.instanceLock(instanceID)
	lock.Lock()
	defer lock.Unlock()

	accounts, err := s.decryptWorkBuddyAccounts(*rec)
	if err != nil {
		s.log.Warn("decrypt WorkBuddy auth before logout", "instance", rec.Name, "err", err)
	}
	if len(accounts) > 0 {
		if client, cerr := s.workBuddyClient(*rec); cerr == nil {
			for _, account := range accounts {
				if account.RefreshToken == "" {
					continue
				}
				ctx, cancel := context.WithTimeout(s.workBuddyAccountContext(r.Context(), *rec, account), 15*time.Second)
				if lerr := client.Logout(ctx, account.RefreshToken); lerr != nil {
					s.log.Warn("WorkBuddy server logout failed, continuing local cleanup",
						"instance", rec.Name, "uid", account.Account.UID, "err", lerr)
				}
				cancel()
			}
		}
	}
	if err := s.saveWorkBuddyAccounts(*rec, nil); err != nil {
		s.log.Error("clear WorkBuddy auth", "instance", rec.Name, "err", err)
		writeAdminError(w, http.StatusInternalServerError, "failed to clear WorkBuddy login")
		return
	}
	if s.deviceTokens != nil {
		for _, acct := range accounts {
			if acct.Account.UID != "" {
				s.deviceTokens.ClearPush(rec.Name, acct.Account.UID)
			}
		}
	}
	s.audit(r, id.Username, "instance.workbuddy_logout", rec.Name, "success")
	rec.EncryptedWorkBuddyAuth = ""
	writeJSON(w, http.StatusOK, s.workBuddyAuthView(*rec))
}

// adminWorkBuddyLogoutAccount revokes and removes one WorkBuddy account.
func (s *Server) adminWorkBuddyLogoutAccount(w http.ResponseWriter, r *http.Request, id *adminIdentity, instanceID int64, accountID string) {
	rec, err := s.workBuddyInstanceRecord(instanceID)
	if err != nil {
		s.writeWorkBuddyError(w, err)
		return
	}
	lock := s.workbuddy.instanceLock(instanceID)
	lock.Lock()
	defer lock.Unlock()
	accounts, err := s.decryptWorkBuddyAccounts(*rec)
	if err != nil {
		s.log.Error("decrypt WorkBuddy auth before account logout", "instance", rec.Name, "err", err)
		writeAdminError(w, http.StatusInternalServerError, "cannot read WorkBuddy login state")
		return
	}
	var target *workbuddy.StoredAuth
	for i := range accounts {
		if accounts[i].Account.UID == accountID || workbuddy.AccountKey(accounts[i]) == accountID {
			target = &accounts[i]
			break
		}
	}
	if target == nil {
		writeAdminError(w, http.StatusNotFound, "WorkBuddy account not found")
		return
	}
	if target.RefreshToken != "" {
		if client, cerr := s.workBuddyClient(*rec); cerr == nil {
			ctx, cancel := context.WithTimeout(s.workBuddyAccountContext(r.Context(), *rec, *target), 10*time.Second)
			if lerr := client.Logout(ctx, target.RefreshToken); lerr != nil {
				s.log.Warn("WorkBuddy server logout failed, continuing local cleanup",
					"instance", rec.Name, "uid", target.Account.UID, "err", lerr)
			}
			cancel()
		}
	}
	remaining := workbuddy.RemoveStoredAccount(accounts, workbuddy.AccountKey(*target))
	if err := s.saveWorkBuddyAccounts(*rec, remaining); err != nil {
		s.log.Error("save WorkBuddy accounts after logout", "instance", rec.Name, "err", err)
		writeAdminError(w, http.StatusInternalServerError, "failed to update WorkBuddy login state")
		return
	}
	if s.deviceTokens != nil {
		if target.Account.UID != "" {
			s.deviceTokens.ClearPush(rec.Name, target.Account.UID)
		}
		s.deviceTokens.ClearPush(rec.Name, workbuddy.AccountKey(*target))
	}
	s.audit(r, id.Username, "instance.workbuddy_logout", rec.Name, "success")
	if updated, gerr := s.store.GetInstanceRecord(instanceID); gerr == nil {
		rec = updated
	} else {
		rec.EncryptedWorkBuddyAuth = ""
	}
	writeJSON(w, http.StatusOK, s.workBuddyAuthView(*rec))
}

// adminWorkBuddySetAccountProxy updates or clears one WorkBuddy account's
// dedicated outbound proxy URL.
func (s *Server) adminWorkBuddySetAccountProxy(w http.ResponseWriter, r *http.Request, id *adminIdentity, instanceID int64, accountID string) {
	rec, err := s.workBuddyInstanceRecord(instanceID)
	if err != nil {
		s.writeWorkBuddyError(w, err)
		return
	}
	var in workBuddyProxyInput
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10)).Decode(&in); err != nil {
		writeAdminError(w, http.StatusBadRequest, "invalid JSON body")
		return
	}
	normalizedProxy, err := config.NormalizeProxyURL(rec.Name, "proxy_url", in.ProxyURL)
	if err != nil {
		writeAdminError(w, http.StatusBadRequest, err.Error())
		return
	}

	lock := s.workbuddy.instanceLock(instanceID)
	lock.Lock()
	defer lock.Unlock()

	rec, err = s.workBuddyInstanceRecord(instanceID)
	if err != nil {
		s.writeWorkBuddyError(w, err)
		return
	}
	accounts, err := s.decryptWorkBuddyAccounts(*rec)
	if err != nil {
		s.log.Error("decrypt WorkBuddy auth before proxy update", "instance", rec.Name, "err", err)
		writeAdminError(w, http.StatusInternalServerError, "cannot read WorkBuddy login state")
		return
	}
	found := false
	for i := range accounts {
		if accounts[i].Account.UID == accountID || workbuddy.AccountKey(accounts[i]) == accountID {
			accounts[i].ProxyURL = normalizedProxy
			found = true
			break
		}
	}
	if !found {
		writeAdminError(w, http.StatusNotFound, "WorkBuddy account not found")
		return
	}
	if err := s.saveWorkBuddyAccounts(*rec, accounts); err != nil {
		s.log.Error("save WorkBuddy accounts after proxy update", "instance", rec.Name, "err", err)
		writeAdminError(w, http.StatusInternalServerError, "failed to update WorkBuddy account proxy")
		return
	}
	s.audit(r, id.Username, "instance.workbuddy_account_proxy", rec.Name, "success")
	if updated, gerr := s.store.GetInstanceRecord(instanceID); gerr == nil {
		rec = updated
	}
	writeJSON(w, http.StatusOK, s.workBuddyAuthView(*rec))
}

// adminWorkBuddyRefresh forces one token refresh for every stored account.
func (s *Server) adminWorkBuddyRefresh(w http.ResponseWriter, r *http.Request, id *adminIdentity, instanceID int64) {
	rec, err := s.workBuddyInstanceRecord(instanceID)
	if err != nil {
		s.writeWorkBuddyError(w, err)
		return
	}
	accounts, err := s.refreshWorkBuddyInstance(r.Context(), instanceID, true)
	if err != nil {
		proxyURL := s.workBuddyProxyURL(*rec)
		s.log.Warn("refresh WorkBuddy token failed", "instance", rec.Name, "err", err)
		switch {
		case errors.Is(err, errWorkBuddyNotLoggedIn), errors.Is(err, errWorkBuddySessionExpired):
			writeAdminError(w, http.StatusBadRequest, err.Error())
		default:
			writeAdminError(w, http.StatusBadGateway,
				"failed to refresh WorkBuddy token: "+netproxy.SanitizeError(err, proxyURL))
		}
		return
	}
	if len(accounts) == 0 {
		writeAdminError(w, http.StatusBadRequest, errWorkBuddyNotLoggedIn.Error())
		return
	}
	if updated, gerr := s.store.GetInstanceRecord(instanceID); gerr == nil {
		rec = updated
	}
	s.audit(r, id.Username, "instance.workbuddy_refresh", rec.Name, "success")
	go s.refreshWorkBuddyCheckinStatusInstance(context.Background(), instanceID)
	go s.refreshWorkBuddyCreditsInstance(context.Background(), instanceID)
	writeJSON(w, http.StatusOK, s.workBuddyAuthView(*rec))
}

// refreshWorkBuddyInstance refreshes the stored accounts of one instance.
// With force false it only refreshes accounts whose access token is inside the
// refresh lead window.
func (s *Server) refreshWorkBuddyInstance(parent context.Context, instanceID int64, force bool) ([]workbuddy.StoredAuth, error) {
	lock := s.workbuddy.instanceLock(instanceID)
	lock.Lock()
	defer lock.Unlock()

	rec, err := s.workBuddyInstanceRecord(instanceID)
	if err != nil {
		return nil, err
	}
	accounts, err := s.decryptWorkBuddyAccounts(*rec)
	if err != nil {
		return nil, err
	}
	if len(accounts) == 0 {
		return nil, errWorkBuddyNotLoggedIn
	}
	client, err := s.workBuddyClient(*rec)
	if err != nil {
		return nil, err
	}
	now := s.workbuddy.now()
	var firstErr error
	changed := false
	refreshed := 0
	for i := range accounts {
		account := &accounts[i]
		if !force && (account.SessionDead || !account.NeedsRefresh(now, workbuddy.RefreshLead)) {
			continue
		}
		if account.RefreshExpired(now) {
			if firstErr == nil {
				firstErr = errWorkBuddySessionExpired
			}
			continue
		}
		accountProxy := s.workBuddyAccountProxyURL(*rec, account.ProxyURL)
		ctx, cancel := context.WithTimeout(s.workBuddyAccountContext(parent, *rec, *account), 30*time.Second)
		token, rerr := client.RefreshWithAccount(ctx, account.RefreshToken, account.AccessToken, account.Account.UID)
		if rerr != nil {
			cancel()
			sanitized := netproxy.SanitizeError(rerr, accountProxy)
			if workbuddy.IsUnauthorized(rerr) {
				account.SessionDead = true
				account.SessionDeadAt = now.UTC().Format(time.RFC3339)
				account.SessionDeadReason = compactWorkBuddyError(sanitized)
				changed = true
			}
			if firstErr == nil {
				firstErr = fmt.Errorf("refresh WorkBuddy account %s: %w", account.Account.UID, rerr)
			}
			continue
		}
		nextAccount, aerr := client.Account(ctx, token.AccessToken)
		cancel()
		if aerr != nil {
			s.log.Warn("fetch WorkBuddy account after refresh failed; keeping stored account",
				"instance", rec.Name, "uid", account.Account.UID,
				"err", netproxy.SanitizeError(aerr, accountProxy))
		}
		next := workbuddy.NewStoredAuth(token, nextAccount, s.workbuddy.now())
		if nextAccount == nil {
			next.Account = account.Account
		}
		if next.Account.UID == "" {
			next.Account.UID = account.Account.UID
		}
		if next.Domain == "" {
			next.Domain = account.Domain
		}
		if token.RefreshToken == "" {
			next.RefreshToken = account.RefreshToken
			next.RefreshExpiresAt = account.RefreshExpiresAt
		}
		next.DeviceNonce = account.DeviceNonce
		next.DeviceID = account.DeviceID
		next.DeviceName = account.DeviceName
		next.ProxyURL = account.ProxyURL
		next.LastCheckinDate = account.LastCheckinDate
		next.LastCheckinAt = account.LastCheckinAt
		next.LastCheckinStatus = account.LastCheckinStatus
		next.CheckinStatus = account.CheckinStatus
		next.TravelStatus = account.TravelStatus
		next.Credits = account.Credits
		*account = next
		changed = true
		refreshed++
	}
	if changed {
		if err := s.saveWorkBuddyAccounts(*rec, accounts); err != nil {
			return nil, err
		}
		if refreshed > 0 {
			s.log.Info("refreshed WorkBuddy sessions", "instance", rec.Name, "accounts", refreshed)
		}
	}
	if firstErr != nil {
		return accounts, firstErr
	}
	return accounts, nil
}

// handleWorkBuddyAccountUnauthorized is invoked asynchronously by the data
// plane when a multi-account request receives HTTP 401 from upstream.
func (s *Server) handleWorkBuddyAccountUnauthorized(ctx context.Context, instanceName, uid string) {
	if instanceName == "" || uid == "" || ctx.Err() != nil {
		return
	}
	records, err := s.store.ListInstanceRecords()
	if err != nil {
		s.log.Warn("WorkBuddy 401 handler: list instances failed", "instance", instanceName, "err", err)
		return
	}
	for _, rec := range records {
		if rec.Name == instanceName && rec.Preset == "workbuddy" {
			s.spawnWorkBuddyUnauthorizedCheck(rec.ID, uid, "HTTP 401")
			return
		}
	}
}

func (s *Server) spawnWorkBuddyUnauthorizedCheck(instanceID int64, uid, triggerReason string) {
	if instanceID <= 0 || strings.TrimSpace(uid) == "" {
		return
	}
	key := fmt.Sprintf("%d:%s", instanceID, uid)
	s.workbuddy.mu.Lock()
	if s.workbuddy.verifying[key] {
		s.workbuddy.mu.Unlock()
		return
	}
	s.workbuddy.verifying[key] = true
	s.workbuddy.mu.Unlock()

	s.workbuddy.spawn(func(ctx context.Context) {
		defer func() {
			s.workbuddy.mu.Lock()
			delete(s.workbuddy.verifying, key)
			s.workbuddy.mu.Unlock()
		}()
		s.verifyWorkBuddyAccountUnauthorized(ctx, instanceID, uid, triggerReason)
	})
}

// verifyWorkBuddyAccountUnauthorized tries one token refresh for an account
// that just received HTTP 401. If refresh succeeds, the new token replaces the
// dead one and reloads routing; if refresh fails with 401 / 12153 (or the
// refresh token is expired), the account is marked SessionDead so routing and
// background jobs stop hammering it until re-login.
func (s *Server) verifyWorkBuddyAccountUnauthorized(parent context.Context, instanceID int64, uid, triggerReason string) {
	lock := s.workbuddy.instanceLock(instanceID)
	lock.Lock()
	defer lock.Unlock()

	rec, err := s.workBuddyInstanceRecord(instanceID)
	if err != nil || rec.EncryptedWorkBuddyAuth == "" {
		return
	}
	accounts, err := s.decryptWorkBuddyAccounts(*rec)
	if err != nil {
		s.log.Warn("WorkBuddy 401 verify: decrypt auth failed", "instance", rec.Name, "err", err)
		return
	}
	idx := -1
	for i := range accounts {
		if accounts[i].Account.UID == uid || workbuddy.AccountKey(accounts[i]) == uid {
			idx = i
			break
		}
	}
	if idx < 0 || accounts[idx].SessionDead {
		return
	}
	account := &accounts[idx]
	now := s.workbuddy.now()

	if account.RefreshExpired(now) {
		account.SessionDead = true
		account.SessionDeadAt = now.UTC().Format(time.RFC3339)
		account.SessionDeadReason = compactWorkBuddyError(triggerReason)
		if err := s.saveWorkBuddyAccounts(*rec, accounts); err != nil {
			s.log.Warn("WorkBuddy 401 verify: save dead session failed",
				"instance", rec.Name, "uid", account.Account.UID, "err", err)
			return
		}
		s.log.Warn("WorkBuddy account session marked dead (refresh token unavailable/expired)",
			"instance", rec.Name, "uid", account.Account.UID, "reason", account.SessionDeadReason)
		return
	}

	client, err := s.workBuddyClient(*rec)
	if err != nil {
		s.log.Warn("WorkBuddy 401 verify: build client failed", "instance", rec.Name, "err", err)
		return
	}
	accountProxy := s.workBuddyAccountProxyURL(*rec, account.ProxyURL)
	ctx, cancel := context.WithTimeout(s.workBuddyAccountContext(parent, *rec, *account), 20*time.Second)
	token, rerr := client.Refresh(ctx, account.RefreshToken)
	if rerr != nil {
		cancel()
		sanitized := netproxy.SanitizeError(rerr, accountProxy)
		if workbuddy.IsUnauthorized(rerr) {
			account.SessionDead = true
			account.SessionDeadAt = now.UTC().Format(time.RFC3339)
			account.SessionDeadReason = compactWorkBuddyError(sanitized)
			if serr := s.saveWorkBuddyAccounts(*rec, accounts); serr != nil {
				s.log.Warn("WorkBuddy 401 verify: save dead session failed",
					"instance", rec.Name, "uid", account.Account.UID, "err", serr)
				return
			}
			s.log.Warn("WorkBuddy account session revoked; marked dead until re-login",
				"instance", rec.Name, "uid", account.Account.UID, "reason", account.SessionDeadReason)
			return
		}
		s.log.Warn("WorkBuddy 401 verify: refresh failed with transient error",
			"instance", rec.Name, "uid", account.Account.UID, "err", sanitized)
		return
	}
	nextAccount, aerr := client.Account(ctx, token.AccessToken)
	cancel()
	if aerr != nil {
		s.log.Warn("WorkBuddy 401 verify: fetch account after refresh failed; keeping stored account",
			"instance", rec.Name, "uid", account.Account.UID,
			"err", netproxy.SanitizeError(aerr, accountProxy))
	}
	next := workbuddy.NewStoredAuth(token, nextAccount, s.workbuddy.now())
	if nextAccount == nil {
		next.Account = account.Account
	}
	if next.Account.UID == "" {
		next.Account.UID = account.Account.UID
	}
	if next.Domain == "" {
		next.Domain = account.Domain
	}
	if token.RefreshToken == "" {
		next.RefreshToken = account.RefreshToken
		next.RefreshExpiresAt = account.RefreshExpiresAt
	}
	next.DeviceNonce = account.DeviceNonce
	next.DeviceID = account.DeviceID
	next.DeviceName = account.DeviceName
	next.ProxyURL = account.ProxyURL
	next.LastCheckinDate = account.LastCheckinDate
	next.LastCheckinAt = account.LastCheckinAt
	next.LastCheckinStatus = account.LastCheckinStatus
	next.CheckinStatus = account.CheckinStatus
	next.TravelStatus = account.TravelStatus
	next.Credits = account.Credits
	*account = next
	if serr := s.saveWorkBuddyAccounts(*rec, accounts); serr != nil {
		s.log.Warn("WorkBuddy 401 verify: save refreshed session failed",
			"instance", rec.Name, "uid", account.Account.UID, "err", serr)
		return
	}
	s.log.Info("recovered WorkBuddy account session via refresh after HTTP 401",
		"instance", rec.Name, "uid", account.Account.UID)
}

func compactWorkBuddyError(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "HTTP 401"
	}
	lower := strings.ToLower(trimmed)
	if strings.Contains(lower, "<html") {
		if strings.Contains(lower, "401") {
			return "HTTP 401 Authorization Required"
		}
		return "upstream HTML error response"
	}
	trimmed = strings.Join(strings.Fields(trimmed), " ")
	runes := []rune(trimmed)
	if len(runes) > 180 {
		return string(runes[:180]) + "…"
	}
	return trimmed
}

// StartWorkBuddyRefresh periodically refreshes WorkBuddy tokens that are close
// to expiry. It blocks until ctx is done, mirroring StartQuotaRefresh.
func (s *Server) StartWorkBuddyRefresh(ctx context.Context) {
	defer s.workbuddy.shutdown()
	s.refreshWorkBuddyOnce(ctx)
	ticker := time.NewTicker(workBuddyRefreshInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			s.refreshWorkBuddyOnce(ctx)
		}
	}
}

func (s *Server) refreshWorkBuddyOnce(parent context.Context) {
	records, err := s.store.ListInstanceRecords()
	if err != nil {
		s.log.Warn("background WorkBuddy refresh: list instances failed", "err", err)
		return
	}
	for _, rec := range records {
		if rec.Preset != "workbuddy" || rec.EncryptedWorkBuddyAuth == "" {
			continue
		}
		if parent.Err() != nil {
			return
		}
		if _, err := s.refreshWorkBuddyInstance(parent, rec.ID, false); err != nil {
			if errors.Is(err, errWorkBuddyNotLoggedIn) || errors.Is(err, errWorkBuddySessionExpired) {
				continue
			}
			s.log.Warn("background WorkBuddy token refresh failed", "instance", rec.Name, "err", err)
		}
	}
	s.checkinWorkBuddyOnce(parent)
	s.autoTravelWorkBuddyOnce(parent)
	s.refreshWorkBuddyCheckinStatusOnce(parent)
	s.refreshWorkBuddyCreditsOnce(parent)
	s.checkinMiniMaxCodeOnce(parent)
	s.refreshTraeOnce(parent)
	s.checkinTraeOnce(parent)
	s.refreshLoomyOnce(parent)
	s.checkinLoomyOnce(parent)
	s.refreshAtomCodeOnce(parent)
	s.checkinAtomCodeOnce(parent)
	s.refreshAutoClawOnce(parent)
	s.checkinAutoClawOnce(parent)
}

// workBuddyCheckinDay returns the WorkBuddy check-in day (China time) for now.
func workBuddyCheckinDay(now time.Time) string {
	loc, err := time.LoadLocation("Asia/Shanghai")
	if err != nil {
		loc = time.FixedZone("CST", 8*3600)
	}
	return now.In(loc).Format("2006-01-02")
}

func (s *Server) checkinWorkBuddyOnce(parent context.Context) {
	records, err := s.store.ListInstanceRecords()
	if err != nil {
		s.log.Warn("WorkBuddy check-in: list instances failed", "err", err)
		return
	}
	for _, rec := range records {
		if parent.Err() != nil {
			return
		}
		if rec.Preset != "workbuddy" || !rec.WorkBuddyAutoCheckin || rec.EncryptedWorkBuddyAuth == "" {
			continue
		}
		s.checkinWorkBuddyInstance(parent, rec.ID)
	}
}

// checkinWorkBuddyInstance runs one daily check-in pass for every logged-in
// account of an instance whose auto check-in toggle is enabled.
func (s *Server) checkinWorkBuddyInstance(parent context.Context, instanceID int64) {
	lock := s.workbuddy.instanceLock(instanceID)
	lock.Lock()
	defer lock.Unlock()

	rec, err := s.workBuddyInstanceRecord(instanceID)
	if err != nil {
		return
	}
	if !rec.WorkBuddyAutoCheckin || rec.EncryptedWorkBuddyAuth == "" {
		return
	}
	accounts, err := s.decryptWorkBuddyAccounts(*rec)
	if err != nil {
		s.log.Warn("WorkBuddy check-in: decrypt auth failed", "instance", rec.Name, "err", err)
		return
	}
	if len(accounts) == 0 {
		return
	}
	client, err := s.workBuddyClient(*rec)
	if err != nil {
		s.log.Warn("WorkBuddy check-in: build client failed", "instance", rec.Name, "err", err)
		return
	}
	today := workBuddyCheckinDay(s.workbuddy.now())
	changed := false
	for i := range accounts {
		account := &accounts[i]
		if account.AccessToken == "" || account.SessionDead || account.LastCheckinDate == today {
			continue
		}
		if parent.Err() != nil {
			break
		}
		accountProxy := s.workBuddyAccountProxyURL(*rec, account.ProxyURL)
		ctx, cancel := context.WithTimeout(s.workBuddyAccountContext(parent, *rec, *account), 20*time.Second)
		result, cerr := client.Checkin(ctx, account.AccessToken, account.Account.UID,
			account.Account.EnterpriseID, account.Domain)
		cancel()
		if cerr != nil {
			sanitized := netproxy.SanitizeError(cerr, accountProxy)
			s.log.Warn("WorkBuddy daily check-in failed",
				"instance", rec.Name, "uid", account.Account.UID, "err", sanitized)
			if workbuddy.IsUnauthorized(cerr) {
				s.spawnWorkBuddyUnauthorizedCheck(rec.ID, account.Account.UID, sanitized)
			}
			continue
		}
		account.LastCheckinDate = today
		account.LastCheckinAt = s.workbuddy.now().UTC().Format(time.RFC3339)
		if result != nil {
			account.LastCheckinStatus = result.Status
		}
		changed = true
		if result != nil && result.Settled() {
			s.log.Info("WorkBuddy daily check-in finished",
				"instance", rec.Name, "uid", account.Account.UID, "status", result.Status,
				"credit", result.Credit, "daily_credit", result.DailyCredit,
				"streak_days", result.StreakDays)
		} else if result != nil {
			s.log.Warn("WorkBuddy daily check-in returned unknown business code",
				"instance", rec.Name, "uid", account.Account.UID,
				"code", result.Code, "status", result.Status, "msg", result.Msg)
		}
	}
	if !changed {
		return
	}
	if err := s.saveWorkBuddyAccounts(*rec, accounts); err != nil {
		s.log.Warn("WorkBuddy check-in: save auth failed", "instance", rec.Name, "err", err)
	}
}

func (s *Server) autoTravelWorkBuddyOnce(parent context.Context) {
	records, err := s.store.ListInstanceRecords()
	if err != nil {
		s.log.Warn("WorkBuddy auto travel: list instances failed", "err", err)
		return
	}
	for _, rec := range records {
		if parent.Err() != nil {
			return
		}
		if rec.Preset != "workbuddy" || !rec.WorkBuddyAutoTravel || rec.EncryptedWorkBuddyAuth == "" {
			continue
		}
		s.autoTravelWorkBuddyInstance(parent, rec.ID)
	}
}

// autoTravelWorkBuddyInstance dispatches and claims the Buddy (猫猫) travel
// activity for every account of one instance when auto travel is enabled.
func (s *Server) autoTravelWorkBuddyInstance(parent context.Context, instanceID int64) {
	lock := s.workbuddy.instanceLock(instanceID)
	lock.Lock()
	defer lock.Unlock()

	rec, err := s.workBuddyInstanceRecord(instanceID)
	if err != nil || !rec.WorkBuddyAutoTravel || rec.EncryptedWorkBuddyAuth == "" {
		return
	}
	accounts, err := s.decryptWorkBuddyAccounts(*rec)
	if err != nil {
		s.log.Warn("WorkBuddy auto travel: decrypt auth failed", "instance", rec.Name, "err", err)
		return
	}
	if len(accounts) == 0 {
		return
	}
	client, err := s.workBuddyClient(*rec)
	if err != nil {
		s.log.Warn("WorkBuddy auto travel: build client failed", "instance", rec.Name, "err", err)
		return
	}

	var location *workbuddy.TravelLocation
	changed := false
	for i := range accounts {
		account := &accounts[i]
		if account.AccessToken == "" || account.SessionDead || parent.Err() != nil {
			if parent.Err() != nil {
				break
			}
			continue
		}
		accountProxy := s.workBuddyAccountProxyURL(*rec, account.ProxyURL)
		ctx, cancel := context.WithTimeout(s.workBuddyAccountContext(parent, *rec, *account), 20*time.Second)
		status, serr := client.TravelStatus(ctx, account.AccessToken, account.Account.UID,
			account.Account.EnterpriseID, account.Domain)
		cancel()
		if serr != nil {
			sanitized := netproxy.SanitizeError(serr, accountProxy)
			s.log.Warn("WorkBuddy travel status failed",
				"instance", rec.Name, "uid", account.Account.UID, "err", sanitized)
			if workbuddy.IsUnauthorized(serr) {
				s.spawnWorkBuddyUnauthorizedCheck(rec.ID, account.Account.UID, sanitized)
			}
			continue
		}
		account.TravelStatus = status
		changed = true

		if status.State == "arrived" {
			ctx, cancel = context.WithTimeout(s.workBuddyAccountContext(parent, *rec, *account), 20*time.Second)
			claimErr := client.ClaimTravelReward(ctx, account.AccessToken, account.Account.UID,
				account.Account.EnterpriseID, account.Domain)
			cancel()
			if claimErr != nil {
				s.log.Warn("WorkBuddy travel claim failed",
					"instance", rec.Name, "uid", account.Account.UID,
					"err", netproxy.SanitizeError(claimErr, accountProxy))
				continue
			}
			s.log.Info("WorkBuddy travel reward claimed", "instance", rec.Name,
				"uid", account.Account.UID, "reward_credit", status.RewardCredit,
				"reward_type", status.RewardType, "reward_energy", status.RewardEnergy)
			ctx, cancel = context.WithTimeout(s.workBuddyAccountContext(parent, *rec, *account), 20*time.Second)
			fresh, ferr := client.TravelStatus(ctx, account.AccessToken, account.Account.UID,
				account.Account.EnterpriseID, account.Domain)
			cancel()
			if ferr != nil {
				s.log.Warn("WorkBuddy travel status after claim failed",
					"instance", rec.Name, "uid", account.Account.UID,
					"err", netproxy.SanitizeError(ferr, accountProxy))
				continue
			}
			status = fresh
			account.TravelStatus = fresh
		}

		if status.State != "idle" || status.DailyLimitReached {
			continue
		}
		if location == nil {
			ctx, cancel = context.WithTimeout(s.workBuddyAccountContext(parent, *rec, *account), 20*time.Second)
			cfg, cfgErr := client.TravelConfig(ctx, account.AccessToken, account.Account.UID,
				account.Account.EnterpriseID, account.Domain)
			cancel()
			if cfgErr != nil {
				s.log.Warn("WorkBuddy travel config failed",
					"instance", rec.Name, "uid", account.Account.UID,
					"err", netproxy.SanitizeError(cfgErr, accountProxy))
				continue
			}
			location = pickWorkBuddyTravelLocation(cfg, s.workbuddy.now())
			if location == nil {
				s.log.Warn("WorkBuddy auto travel: no available location", "instance", rec.Name)
				continue
			}
		}
		ctx, cancel = context.WithTimeout(s.workBuddyAccountContext(parent, *rec, *account), 20*time.Second)
		departErr := client.DepartTravel(ctx, account.AccessToken, account.Account.UID,
			account.Account.EnterpriseID, account.Domain, location.ID)
		cancel()
		if departErr != nil {
			s.log.Warn("WorkBuddy travel depart failed",
				"instance", rec.Name, "uid", account.Account.UID,
				"location_id", location.ID, "err", netproxy.SanitizeError(departErr, accountProxy))
			continue
		}
		s.log.Info("WorkBuddy buddy departed for travel", "instance", rec.Name,
			"uid", account.Account.UID, "location_id", location.ID, "location", location.Code)
		ctx, cancel = context.WithTimeout(s.workBuddyAccountContext(parent, *rec, *account), 20*time.Second)
		if fresh, ferr := client.TravelStatus(ctx, account.AccessToken, account.Account.UID,
			account.Account.EnterpriseID, account.Domain); ferr == nil {
			account.TravelStatus = fresh
		}
		cancel()
	}
	if !changed {
		return
	}
	if err := s.writeWorkBuddyAccounts(*rec, accounts); err != nil {
		s.log.Warn("WorkBuddy auto travel: save auth failed", "instance", rec.Name, "err", err)
	}
}

// pickWorkBuddyTravelLocation selects the first unexpired destination ordered
// by sort then id.
func pickWorkBuddyTravelLocation(cfg *workbuddy.TravelConfig, now time.Time) *workbuddy.TravelLocation {
	if cfg == nil {
		return nil
	}
	loc, err := time.LoadLocation("Asia/Shanghai")
	if err != nil {
		loc = time.FixedZone("CST", 8*3600)
	}
	locations := append([]workbuddy.TravelLocation(nil), cfg.Locations...)
	sort.Slice(locations, func(i, j int) bool {
		if locations[i].Sort != locations[j].Sort {
			return locations[i].Sort < locations[j].Sort
		}
		return locations[i].ID < locations[j].ID
	})
	for i := range locations {
		item := locations[i]
		if item.ID <= 0 {
			continue
		}
		if expiry := strings.TrimSpace(item.ExpireAt); expiry != "" {
			if deadline, parseErr := time.ParseInLocation("2006-01-02 15:04:05", expiry, loc); parseErr == nil {
				if !now.Before(deadline) {
					continue
				}
			} else if deadline, parseErr = time.Parse(time.RFC3339, expiry); parseErr == nil {
				if !now.Before(deadline) {
					continue
				}
			}
		}
		chosen := item
		return &chosen
	}
	return nil
}

func (s *Server) refreshWorkBuddyCheckinStatusOnce(parent context.Context) {
	records, err := s.store.ListInstanceRecords()
	if err != nil {
		s.log.Warn("WorkBuddy check-in status: list instances failed", "err", err)
		return
	}
	for _, rec := range records {
		if parent.Err() != nil {
			return
		}
		if rec.Preset != "workbuddy" || rec.EncryptedWorkBuddyAuth == "" {
			continue
		}
		s.refreshWorkBuddyCheckinStatusInstance(parent, rec.ID)
	}
}

// refreshWorkBuddyCheckinStatusInstance refreshes checkin-activity-status for
// every logged-in account of one instance (streaks, milestones, tiers).
func (s *Server) refreshWorkBuddyCheckinStatusInstance(parent context.Context, instanceID int64) {
	lock := s.workbuddy.instanceLock(instanceID)
	lock.Lock()
	defer lock.Unlock()

	rec, err := s.workBuddyInstanceRecord(instanceID)
	if err != nil || rec.EncryptedWorkBuddyAuth == "" {
		return
	}
	accounts, err := s.decryptWorkBuddyAccounts(*rec)
	if err != nil {
		s.log.Warn("WorkBuddy check-in status: decrypt auth failed", "instance", rec.Name, "err", err)
		return
	}
	if len(accounts) == 0 {
		return
	}
	client, err := s.workBuddyClient(*rec)
	if err != nil {
		s.log.Warn("WorkBuddy check-in status: build client failed", "instance", rec.Name, "err", err)
		return
	}
	changed := false
	for i := range accounts {
		account := &accounts[i]
		if account.AccessToken == "" || account.SessionDead || parent.Err() != nil {
			if parent.Err() != nil {
				break
			}
			continue
		}
		accountProxy := s.workBuddyAccountProxyURL(*rec, account.ProxyURL)
		ctx, cancel := context.WithTimeout(s.workBuddyAccountContext(parent, *rec, *account), 20*time.Second)
		status, cerr := client.CheckinStatus(ctx, account.AccessToken, account.Account.UID,
			account.Account.EnterpriseID, account.Domain)
		cancel()
		if cerr != nil {
			sanitized := netproxy.SanitizeError(cerr, accountProxy)
			s.log.Warn("refresh WorkBuddy check-in status failed",
				"instance", rec.Name, "uid", account.Account.UID, "err", sanitized)
			if workbuddy.IsUnauthorized(cerr) {
				s.spawnWorkBuddyUnauthorizedCheck(rec.ID, account.Account.UID, sanitized)
			}
			continue
		}
		account.CheckinStatus = status
		changed = true
	}
	if !changed {
		return
	}
	if err := s.writeWorkBuddyAccounts(*rec, accounts); err != nil {
		s.log.Warn("WorkBuddy check-in status: save auth failed", "instance", rec.Name, "err", err)
	}
}

func (s *Server) refreshWorkBuddyCreditsOnce(parent context.Context) {
	records, err := s.store.ListInstanceRecords()
	if err != nil {
		s.log.Warn("WorkBuddy credits: list instances failed", "err", err)
		return
	}
	for _, rec := range records {
		if parent.Err() != nil {
			return
		}
		if rec.Preset != "workbuddy" || rec.EncryptedWorkBuddyAuth == "" {
			continue
		}
		s.refreshWorkBuddyCreditsInstance(parent, rec.ID)
	}
}

// refreshWorkBuddyCreditsInstance refreshes the credit (积分) snapshot of every
// logged-in account in one instance. Display metadata does not affect routing,
// so the encrypted blob is rewritten without reloading the topology.
func (s *Server) refreshWorkBuddyCreditsInstance(parent context.Context, instanceID int64) {
	lock := s.workbuddy.instanceLock(instanceID)
	lock.Lock()
	defer lock.Unlock()

	rec, err := s.workBuddyInstanceRecord(instanceID)
	if err != nil || rec.EncryptedWorkBuddyAuth == "" {
		return
	}
	accounts, err := s.decryptWorkBuddyAccounts(*rec)
	if err != nil {
		s.log.Warn("WorkBuddy credits: decrypt auth failed", "instance", rec.Name, "err", err)
		return
	}
	if len(accounts) == 0 {
		return
	}
	client, err := s.workBuddyClient(*rec)
	if err != nil {
		s.log.Warn("WorkBuddy credits: build client failed", "instance", rec.Name, "err", err)
		return
	}
	changed := false
	for i := range accounts {
		account := &accounts[i]
		if account.AccessToken == "" || account.SessionDead || parent.Err() != nil {
			if parent.Err() != nil {
				break
			}
			continue
		}
		accountProxy := s.workBuddyAccountProxyURL(*rec, account.ProxyURL)
		ctx, cancel := context.WithTimeout(s.workBuddyAccountContext(parent, *rec, *account), 20*time.Second)
		credits, cerr := client.Credits(ctx, account.AccessToken, account.Account.UID,
			account.Account.EnterpriseID, account.Domain)
		cancel()
		if cerr != nil {
			sanitized := netproxy.SanitizeError(cerr, accountProxy)
			s.log.Warn("refresh WorkBuddy credits failed",
				"instance", rec.Name, "uid", account.Account.UID, "err", sanitized)
			if workbuddy.IsUnauthorized(cerr) {
				s.spawnWorkBuddyUnauthorizedCheck(rec.ID, account.Account.UID, sanitized)
			}
			continue
		}
		if account.Account.EnterpriseID == "" {
			pkgCtx, pkgCancel := context.WithTimeout(s.workBuddyAccountContext(parent, *rec, *account), 20*time.Second)
			packages, perr := client.CreditPackages(pkgCtx, account.AccessToken,
				account.Account.UID, account.Domain)
			pkgCancel()
			if perr != nil {
				s.log.Warn("refresh WorkBuddy credit packages failed",
					"instance", rec.Name, "uid", account.Account.UID,
					"err", netproxy.SanitizeError(perr, accountProxy))
			} else {
				credits.ExpiringPackages = packages
				if len(packages) > 0 && packages[0].ExpiresAt != "" {
					credits.EarliestExpiry = packages[0].ExpiresAt
				}
			}
		}
		account.Credits = credits
		changed = true
	}
	if !changed {
		return
	}
	if err := s.saveWorkBuddyAccounts(*rec, accounts); err != nil {
		s.log.Warn("WorkBuddy credits: save auth failed", "instance", rec.Name, "err", err)
	}
}

func newLoginAttemptID() string {
	buf := make([]byte, 12)
	if _, err := rand.Read(buf); err != nil {
		return fmt.Sprintf("wb-%d", time.Now().UnixNano())
	}
	return hex.EncodeToString(buf)
}
