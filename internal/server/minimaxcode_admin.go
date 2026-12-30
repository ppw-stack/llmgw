package server

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/pw/llmgw/internal/config"
	"github.com/pw/llmgw/internal/discovery"
	"github.com/pw/llmgw/internal/minimaxcode"
	"github.com/pw/llmgw/internal/netproxy"
	"github.com/pw/llmgw/internal/preset"
	"github.com/pw/llmgw/internal/store"
)

const (
	miniMaxCodeRefreshLead     = 10 * time.Minute
	miniMaxCodePreCallLead     = 2 * time.Minute
	miniMaxCodeRefreshInterval = 2 * time.Minute
	miniMaxCodeLoginTimeout    = 15 * time.Minute
)

type miniMaxCodeLoginAttempt struct {
	id              string
	instanceID      int64
	status          string // pending | done | error
	verificationURL string
	userCode        string
	proxyURL        string
	expiresAt       time.Time
	errMsg          string
	cancel          context.CancelFunc
	finishedAt      time.Time
}

type miniMaxCodeManager struct {
	mu       sync.Mutex
	locks    map[int64]*sync.Mutex
	attempts map[string]*miniMaxCodeLoginAttempt
	lastErr  map[int64]string
}

func newMiniMaxCodeManager() *miniMaxCodeManager {
	return &miniMaxCodeManager{
		locks:    make(map[int64]*sync.Mutex),
		attempts: make(map[string]*miniMaxCodeLoginAttempt),
		lastErr:  make(map[int64]string),
	}
}

func (m *miniMaxCodeManager) instanceLock(id int64) *sync.Mutex {
	m.mu.Lock()
	defer m.mu.Unlock()
	mu, ok := m.locks[id]
	if !ok {
		mu = &sync.Mutex{}
		m.locks[id] = mu
	}
	return mu
}

func (m *miniMaxCodeManager) cancelInstance(instanceID int64) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for id, a := range m.attempts {
		if a.instanceID != instanceID {
			continue
		}
		if a.cancel != nil {
			a.cancel()
		}
		delete(m.attempts, id)
	}
}

func (m *miniMaxCodeManager) cancelLogin(instanceID int64, loginID string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	a, ok := m.attempts[loginID]
	if !ok || a.instanceID != instanceID {
		return
	}
	if a.cancel != nil {
		a.cancel()
	}
	delete(m.attempts, loginID)
}

func (m *miniMaxCodeManager) shutdown() {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, a := range m.attempts {
		if a.cancel != nil {
			a.cancel()
		}
	}
	m.attempts = make(map[string]*miniMaxCodeLoginAttempt)
}

func (m *miniMaxCodeManager) loginViews(instanceID int64) []miniMaxCodeLoginView {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []miniMaxCodeLoginView
	for id, a := range m.attempts {
		if a.instanceID != instanceID {
			continue
		}
		if a.status == "done" {
			delete(m.attempts, id)
			continue
		}
		if a.status == "error" && !a.finishedAt.IsZero() && time.Since(a.finishedAt) > 10*time.Minute {
			delete(m.attempts, id)
			continue
		}
		out = append(out, miniMaxCodeLoginView{
			ID:              a.id,
			Status:          a.status,
			VerificationURL: a.verificationURL,
			UserCode:        a.userCode,
			ProxyURL:        maskProxyURL(a.proxyURL),
			ExpiresAt:       formatOptionalTime(a.expiresAt),
			Error:           a.errMsg,
		})
	}
	sort.Slice(out, func(i, j int) bool {
		return out[i].ID < out[j].ID
	})
	return out
}

type miniMaxCodeLoginView struct {
	ID              string `json:"id"`
	Status          string `json:"status"`
	VerificationURL string `json:"verification_url,omitempty"`
	UserCode        string `json:"user_code,omitempty"`
	ProxyURL        string `json:"proxy_url,omitempty"`
	ExpiresAt       string `json:"expires_at,omitempty"`
	Error           string `json:"error,omitempty"`
}

type miniMaxCodeAccountView struct {
	ID              string                   `json:"id"`
	UserID          string                   `json:"user_id,omitempty"`
	Name            string                   `json:"name,omitempty"`
	Email           string                   `json:"email,omitempty"`
	PlanTier        string                   `json:"plan_tier,omitempty"`
	HasTokenPlan    *bool                    `json:"has_token_plan,omitempty"`
	ExpiresAt       string                   `json:"expires_at,omitempty"`
	LoggedInAt      string                   `json:"logged_in_at,omitempty"`
	LastCheckinDate string                   `json:"last_checkin_date,omitempty"`
	SessionDead     bool                     `json:"session_dead,omitempty"`
	Error           string                   `json:"error,omitempty"`
	ProxyURL        string                   `json:"proxy_url,omitempty"`
	Credits         *minimaxcode.CreditsInfo `json:"credits,omitempty"`
	CreditsUpdated  string                   `json:"credits_updated_at,omitempty"`
}

type miniMaxCodeAuthView struct {
	Status    string                   `json:"status"`
	Accounts  []miniMaxCodeAccountView `json:"accounts"`
	Logins    []miniMaxCodeLoginView   `json:"logins,omitempty"`
	Error     string                   `json:"error,omitempty"`
	HasLegacy bool                     `json:"has_legacy_key,omitempty"`
}

func newLoginID() string {
	var b [8]byte
	_, _ = rand.Read(b[:])
	return hex.EncodeToString(b[:])
}

func maskProxyURL(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	u, err := url.Parse(raw)
	if err != nil {
		return raw
	}
	return u.Redacted()
}

// miniMaxCodeCheckinDay renders the stored check-in day for the admin API.
func miniMaxCodeCheckinDay(day time.Time) string {
	if day.IsZero() {
		return ""
	}
	return workBuddyCheckinDay(day)
}

// miniMaxCodeSite returns the MiniMax Code site of an instance preset.
func miniMaxCodeSite(presetID string) (minimaxcode.Site, bool) {
	return minimaxcode.SiteByID(presetID)
}

func (s *Server) miniMaxCodeClient() *minimaxcode.Client {
	client := minimaxcode.NewClient()
	if s.miniMaxCodeHTTP != nil {
		client.HTTP = s.miniMaxCodeHTTP
	}
	client.ResolveURL = s.miniMaxCodeResolveURL
	return client
}

func (s *Server) decryptMiniMaxCodeAccounts(rec store.InstanceRecord) ([]minimaxcode.StoredAuth, error) {
	if strings.TrimSpace(rec.EncryptedMiniMaxCodeAuth) == "" {
		return nil, nil
	}
	plain, err := s.box.Decrypt(rec.EncryptedMiniMaxCodeAuth)
	if err != nil {
		return nil, fmt.Errorf("decrypt MiniMax Code auth: %w", err)
	}
	return minimaxcode.DecodeStoredAccounts(plain)
}

func (s *Server) saveMiniMaxCodeAccounts(instanceID int64, accounts []minimaxcode.StoredAuth) error {
	if len(accounts) == 0 {
		return s.store.SetInstanceMiniMaxCodeAuth(instanceID, "")
	}
	encoded, err := minimaxcode.EncodeStoredAccounts(accounts)
	if err != nil {
		return err
	}
	encrypted, err := s.box.Encrypt(encoded)
	if err != nil {
		return fmt.Errorf("encrypt MiniMax Code auth: %w", err)
	}
	return s.store.SetInstanceMiniMaxCodeAuth(instanceID, encrypted)
}

func (s *Server) adminMiniMaxCodePresetModels(w http.ResponseWriter, r *http.Request, existing *store.InstanceRecord, pr preset.Preset) {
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
	site, ok := miniMaxCodeSite(pr.ID)
	if !ok {
		writeJSON(w, http.StatusOK, view)
		return
	}
	access := ""
	ctx := r.Context()
	cancel := func() {}
	if existing != nil {
		if tok, err := s.resolveMiniMaxCodeAccessToken(ctx, *existing, true); err == nil {
			access = tok
		}
		if c, cf, err := s.miniMaxCodeContext(ctx, *existing, "", presetModelsTimeout); err == nil {
			ctx = c
			cancel = cf
		}
	}
	defer cancel()

	client := s.miniMaxCodeClient()
	models, err := client.ListModels(ctx, site, access)
	if err != nil {
		s.log.Warn("query MiniMax Code model list", "method", r.Method, "path", r.URL.Path,
			"request_id", requestID(r), "preset", pr.ID, "err", err)
		view.Warning = joinWarnings(view.Warning, presetModelsFallbackWarning(pr, true))
		writeJSON(w, http.StatusOK, view)
		return
	}
	for _, m := range models {
		view.Models = append(view.Models, discovery.Candidate{
			ID:        m.ID,
			Protocols: []string{config.ProtocolOpenAI, config.ProtocolAnthropic},
		})
	}
	if len(view.Models) == 0 {
		view.Warning = joinWarnings(view.Warning, presetModelsFallbackWarning(pr, false))
	}
	writeJSON(w, http.StatusOK, view)
}

func (s *Server) miniMaxCodeAuthView(rec store.InstanceRecord) *miniMaxCodeAuthView {
	view := &miniMaxCodeAuthView{
		Status:   "logged_out",
		Accounts: []miniMaxCodeAccountView{},
	}
	if s.miniMaxCode != nil {
		view.Logins = s.miniMaxCode.loginViews(rec.ID)
	}
	accounts, err := s.decryptMiniMaxCodeAccounts(rec)
	if err != nil {
		view.Error = "无法解密登录凭证"
		return view
	}
	liveCount := 0
	deadCount := 0
	for _, a := range accounts {
		if a.SessionDead {
			deadCount++
		} else if strings.TrimSpace(a.AccessToken) != "" {
			liveCount++
		}
		view.Accounts = append(view.Accounts, miniMaxCodeAccountView{
			ID:              a.AccountKey(),
			UserID:          firstNonEmpty(a.UserID, a.Subject),
			Name:            a.Name,
			Email:           a.Email,
			PlanTier:        a.PlanTier,
			HasTokenPlan:    a.HasTokenPlan,
			ExpiresAt:       formatOptionalTime(a.ExpiresAt),
			LoggedInAt:      formatOptionalTime(a.LoggedInAt),
			LastCheckinDate: a.LastCheckinDate,
			SessionDead:     a.SessionDead,
			Error:           a.LastError,
			ProxyURL:        maskProxyURL(a.ProxyURL),
			Credits:         a.Credits,
			CreditsUpdated:  formatOptionalTime(a.CreditsUpdatedAt),
		})
	}
	hasPending := false
	for _, l := range view.Logins {
		if l.Status == "pending" {
			hasPending = true
			break
		}
	}
	switch {
	case liveCount > 0:
		view.Status = "logged_in"
	case hasPending:
		view.Status = "pending"
	case deadCount > 0:
		view.Status = "expired"
	default:
		view.Status = "logged_out"
	}
	if liveCount == 0 && strings.TrimSpace(rec.EncryptedKey) != "" {
		view.HasLegacy = true
	}
	if s.miniMaxCode != nil {
		s.miniMaxCode.mu.Lock()
		view.Error = s.miniMaxCode.lastErr[rec.ID]
		s.miniMaxCode.mu.Unlock()
	}
	return view
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if strings.TrimSpace(v) != "" {
			return strings.TrimSpace(v)
		}
	}
	return ""
}

// adminMiniMaxCode dispatches /admin/api/instances/{id}/minimax-code/{action}.
func (s *Server) adminMiniMaxCode(w http.ResponseWriter, r *http.Request, id *adminIdentity, instanceID int64, action string) {
	switch {
	case action == "checkin":
		s.adminMiniMaxCodeCheckin(w, r, id, instanceID)
	case action == "login":
		s.startMiniMaxCodeLogin(w, r, id, instanceID)
	case strings.HasPrefix(action, "login/"):
		loginID := strings.TrimPrefix(action, "login/")
		s.cancelMiniMaxCodeLogin(w, r, id, instanceID, loginID)
	case action == "refresh":
		s.adminMiniMaxCodeRefresh(w, r, id, instanceID)
	case action == "logout":
		s.adminMiniMaxCodeLogout(w, r, id, instanceID)
	case strings.HasPrefix(action, "accounts/"):
		rest := strings.TrimPrefix(action, "accounts/")
		s.adminMiniMaxCodeAccount(w, r, id, instanceID, rest)
	default:
		writeAdminError(w, http.StatusNotFound, "not found")
	}
}

func (s *Server) adminMiniMaxCodeAccount(w http.ResponseWriter, r *http.Request, id *adminIdentity, instanceID int64, rest string) {
	parts := strings.Split(rest, "/")
	accountID, err := url.PathUnescape(parts[0])
	if err != nil || strings.TrimSpace(accountID) == "" {
		writeAdminError(w, http.StatusBadRequest, "invalid account id")
		return
	}
	if len(parts) == 1 {
		if r.Method != http.MethodDelete {
			writeAdminError(w, http.StatusMethodNotAllowed, "method not allowed")
			return
		}
		s.adminMiniMaxCodeRemoveAccount(w, r, id, instanceID, accountID)
		return
	}
	if len(parts) == 2 {
		switch parts[1] {
		case "refresh":
			s.adminMiniMaxCodeRefreshAccount(w, r, id, instanceID, accountID)
		case "checkin":
			s.adminMiniMaxCodeCheckinAccount(w, r, id, instanceID, accountID)
		case "proxy":
			s.adminMiniMaxCodeSetAccountProxy(w, r, id, instanceID, accountID)
		default:
			writeAdminError(w, http.StatusNotFound, "not found")
		}
		return
	}
	writeAdminError(w, http.StatusNotFound, "not found")
}

func (s *Server) miniMaxCodeInstanceRecord(instanceID int64) (*store.InstanceRecord, minimaxcode.Site, error) {
	rec, err := s.findInstanceRecord(instanceID)
	if err != nil {
		return nil, minimaxcode.Site{}, err
	}
	site, ok := miniMaxCodeSite(rec.Preset)
	if !ok {
		return nil, minimaxcode.Site{}, errors.New("only supported on minimax-code preset instances")
	}
	return rec, site, nil
}

// miniMaxCodeContext attaches the account (or instance) proxy and a deadline
// to ctx.
func (s *Server) miniMaxCodeContext(parent context.Context, rec store.InstanceRecord, accountProxy string, timeout time.Duration) (context.Context, context.CancelFunc, error) {
	if timeout <= 0 {
		timeout = 20 * time.Second
	}
	ctx, cancel := context.WithTimeout(parent, timeout)
	rawProxy := strings.TrimSpace(accountProxy)
	if rawProxy == "" && strings.TrimSpace(rec.EncryptedProxyURL) != "" {
		plain, err := s.box.Decrypt(rec.EncryptedProxyURL)
		if err != nil {
			cancel()
			return nil, nil, fmt.Errorf("decrypt proxy URL: %w", err)
		}
		rawProxy = strings.TrimSpace(plain)
	}
	if rawProxy == "" {
		return ctx, cancel, nil
	}
	parsed, err := url.Parse(rawProxy)
	if err != nil {
		cancel()
		return nil, nil, fmt.Errorf("parse proxy URL: %w", err)
	}
	return netproxy.WithURL(ctx, parsed), cancel, nil
}

func (s *Server) startMiniMaxCodeLogin(w http.ResponseWriter, r *http.Request, id *adminIdentity, instanceID int64) {
	if r.Method != http.MethodPost {
		writeAdminError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	rec, site, err := s.miniMaxCodeInstanceRecord(instanceID)
	if err != nil {
		status := http.StatusBadRequest
		if errors.Is(err, store.ErrNotFound) {
			status = http.StatusNotFound
		}
		writeAdminError(w, status, err.Error())
		return
	}
	var body struct {
		ProxyURL string `json:"proxy_url"`
	}
	if r.Body != nil {
		if err := json.NewDecoder(io.LimitReader(r.Body, 4096)).Decode(&body); err != nil && !errors.Is(err, io.EOF) {
			writeAdminError(w, http.StatusBadRequest, "invalid request body")
			return
		}
	}
	proxyURL := strings.TrimSpace(body.ProxyURL)
	if proxyURL != "" {
		if _, err := parseOptionalProxyURL("minimax-code-login", proxyURL); err != nil {
			writeAdminError(w, http.StatusBadRequest, err.Error())
			return
		}
	}

	ctx, cancel, err := s.miniMaxCodeContext(r.Context(), *rec, proxyURL, 30*time.Second)
	if err != nil {
		writeAdminError(w, http.StatusInternalServerError, "cannot prepare MiniMax Code request")
		return
	}
	defer cancel()

	client := s.miniMaxCodeClient()
	device, err := client.StartDevice(ctx, site)
	if err != nil {
		s.log.Warn("MiniMax Code start device login failed", "instance", rec.Name, "err", err)
		writeAdminError(w, http.StatusBadGateway, err.Error())
		return
	}

	pollCtx, pollCancel := context.WithTimeout(context.Background(), miniMaxCodeLoginTimeout)
	if !device.ExpiresAt.IsZero() {
		if d := time.Until(device.ExpiresAt); d > 0 && d < miniMaxCodeLoginTimeout {
			pollCancel()
			pollCtx, pollCancel = context.WithTimeout(context.Background(), d+10*time.Second)
		}
	}
	attempt := &miniMaxCodeLoginAttempt{
		id:              newLoginID(),
		instanceID:      instanceID,
		status:          "pending",
		verificationURL: device.VerificationURL,
		userCode:        device.UserCode,
		proxyURL:        proxyURL,
		expiresAt:       device.ExpiresAt,
		cancel:          pollCancel,
	}
	s.miniMaxCode.mu.Lock()
	s.miniMaxCode.attempts[attempt.id] = attempt
	delete(s.miniMaxCode.lastErr, instanceID)
	s.miniMaxCode.mu.Unlock()

	go s.pollMiniMaxCodeLogin(pollCtx, instanceID, site, *rec, device, attempt)

	s.audit(r, id.Username, "instance.minimax_code_login_start", rec.Name, "pending")
	writeJSON(w, http.StatusOK, s.miniMaxCodeAuthView(*rec))
}

func (s *Server) pollMiniMaxCodeLogin(ctx context.Context, instanceID int64, site minimaxcode.Site, rec store.InstanceRecord, device *minimaxcode.DeviceAuth, attempt *miniMaxCodeLoginAttempt) {
	defer func() {
		if attempt.cancel != nil {
			attempt.cancel()
		}
	}()

	reqCtx, cancel, err := s.miniMaxCodeContext(ctx, rec, attempt.proxyURL, miniMaxCodeLoginTimeout)
	if err != nil {
		s.finishMiniMaxCodeAttempt(attempt, "error", "无法读取代理配置")
		return
	}
	defer cancel()

	client := s.miniMaxCodeClient()
	tok, err := client.PollDevice(reqCtx, site, device)
	if err != nil {
		if errors.Is(err, context.Canceled) {
			return
		}
		s.log.Warn("MiniMax Code device login poll failed", "instance", rec.Name, "err", err)
		s.finishMiniMaxCodeAttempt(attempt, "error", err.Error())
		return
	}

	auth := minimaxcode.StoredAuth{
		AccessToken:  tok.AccessToken,
		RefreshToken: tok.RefreshToken,
		ExpiresAt:    tok.ExpiresAt,
		Subject:      tok.Subject,
		AccountID:    tok.AccountID,
		LoggedInAt:   time.Now().UTC(),
		ProxyURL:     attempt.proxyURL,
	}
	// Best-effort profile + credits hydration so the account card is immediately populated.
	s.hydrateMiniMaxCodeAccount(context.Background(), rec, site, client, &auth)

	mu := s.miniMaxCode.instanceLock(instanceID)
	mu.Lock()
	defer mu.Unlock()

	latest, err := s.findInstanceRecord(instanceID)
	if err != nil {
		s.finishMiniMaxCodeAttempt(attempt, "error", "接入点不存在")
		return
	}
	accounts, err := s.decryptMiniMaxCodeAccounts(*latest)
	if err != nil {
		s.log.Error("decrypt MiniMax Code auth failed", "instance", rec.Name, "err", err)
		s.finishMiniMaxCodeAttempt(attempt, "error", "无法读取已有账号")
		return
	}
	accounts = minimaxcode.UpsertAccount(accounts, auth)

	if err := s.saveMiniMaxCodeAccounts(instanceID, accounts); err != nil {
		s.log.Error("save MiniMax Code auth failed", "instance", rec.Name, "err", err)
		s.finishMiniMaxCodeAttempt(attempt, "error", "保存登录凭证失败")
		return
	}
	if err := s.reloadTopology(); err != nil {
		s.log.Error("reload topology after MiniMax Code login", "instance", rec.Name, "err", err)
	}
	s.quota.Invalidate(instanceID)
	s.finishMiniMaxCodeAttempt(attempt, "done", "")
}

func (s *Server) hydrateMiniMaxCodeAccount(parent context.Context, rec store.InstanceRecord, site minimaxcode.Site, client *minimaxcode.Client, auth *minimaxcode.StoredAuth) {
	ctx, cancel, err := s.miniMaxCodeContext(parent, rec, auth.ProxyURL, 15*time.Second)
	if err != nil {
		return
	}
	defer cancel()

	userID := auth.UserID
	if ident, err := client.Identity(ctx, site, auth.AccessToken); err == nil {
		auth.UserID = firstNonEmpty(ident.RealUserID, auth.Subject)
		auth.Name = ident.Name
		auth.Email = ident.Email
		userID = auth.UserID
	}
	if userID == "" {
		return
	}
	if mem, err := client.Membership(ctx, site, auth.AccessToken, userID); err == nil {
		auth.HasTokenPlan = mem.HasTokenPlan
		auth.PlanTier = mem.Tier
	}
	if credits, err := client.Credits(ctx, site, auth.AccessToken, userID); err == nil && credits != nil {
		auth.Credits = credits
		auth.CreditsUpdatedAt = time.Now().UTC()
	}
}

func (s *Server) finishMiniMaxCodeAttempt(attempt *miniMaxCodeLoginAttempt, status, errMsg string) {
	s.miniMaxCode.mu.Lock()
	defer s.miniMaxCode.mu.Unlock()
	cur, ok := s.miniMaxCode.attempts[attempt.id]
	if !ok {
		return
	}
	cur.status = status
	cur.errMsg = errMsg
	cur.finishedAt = time.Now()
	if status == "done" {
		delete(s.miniMaxCode.attempts, attempt.id)
		delete(s.miniMaxCode.lastErr, attempt.instanceID)
	} else if errMsg != "" {
		s.miniMaxCode.lastErr[attempt.instanceID] = errMsg
	}
}

func (s *Server) cancelMiniMaxCodeLogin(w http.ResponseWriter, r *http.Request, id *adminIdentity, instanceID int64, loginID string) {
	if r.Method != http.MethodDelete {
		writeAdminError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	rec, _, err := s.miniMaxCodeInstanceRecord(instanceID)
	if err != nil {
		status := http.StatusBadRequest
		if errors.Is(err, store.ErrNotFound) {
			status = http.StatusNotFound
		}
		writeAdminError(w, status, err.Error())
		return
	}
	s.miniMaxCode.cancelLogin(instanceID, loginID)
	s.audit(r, id.Username, "instance.minimax_code_login_cancel", rec.Name, "cancelled")
	writeJSON(w, http.StatusOK, s.miniMaxCodeAuthView(*rec))
}

func (s *Server) adminMiniMaxCodeRefresh(w http.ResponseWriter, r *http.Request, id *adminIdentity, instanceID int64) {
	if r.Method != http.MethodPost {
		writeAdminError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	rec, _, err := s.miniMaxCodeInstanceRecord(instanceID)
	if err != nil {
		status := http.StatusBadRequest
		if errors.Is(err, store.ErrNotFound) {
			status = http.StatusNotFound
		}
		writeAdminError(w, status, err.Error())
		return
	}
	if _, err := s.refreshMiniMaxCodeInstance(r.Context(), instanceID, true); err != nil {
		s.log.Warn("MiniMax Code manual refresh failed", "instance", rec.Name, "err", err)
		writeAdminError(w, http.StatusBadGateway, err.Error())
		return
	}
	updated, err := s.findInstanceRecord(instanceID)
	if err != nil {
		writeAdminError(w, http.StatusInternalServerError, "cannot reload instance")
		return
	}
	s.audit(r, id.Username, "instance.minimax_code_refresh", rec.Name, "success")
	writeJSON(w, http.StatusOK, s.miniMaxCodeAuthView(*updated))
}

func (s *Server) adminMiniMaxCodeRefreshAccount(w http.ResponseWriter, r *http.Request, id *adminIdentity, instanceID int64, accountID string) {
	if r.Method != http.MethodPost {
		writeAdminError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	rec, _, err := s.miniMaxCodeInstanceRecord(instanceID)
	if err != nil {
		status := http.StatusBadRequest
		if errors.Is(err, store.ErrNotFound) {
			status = http.StatusNotFound
		}
		writeAdminError(w, status, err.Error())
		return
	}
	if err := s.refreshMiniMaxCodeAccount(r.Context(), instanceID, accountID, true, miniMaxCodeRefreshLead); err != nil {
		s.log.Warn("MiniMax Code account refresh failed", "instance", rec.Name, "account", accountID, "err", err)
		writeAdminError(w, http.StatusBadGateway, err.Error())
		return
	}
	updated, err := s.findInstanceRecord(instanceID)
	if err != nil {
		writeAdminError(w, http.StatusInternalServerError, "cannot reload instance")
		return
	}
	s.audit(r, id.Username, "instance.minimax_code_account_refresh", rec.Name, accountID)
	writeJSON(w, http.StatusOK, s.miniMaxCodeAuthView(*updated))
}

func (s *Server) adminMiniMaxCodeSetAccountProxy(w http.ResponseWriter, r *http.Request, id *adminIdentity, instanceID int64, accountID string) {
	if r.Method != http.MethodPut {
		writeAdminError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	rec, _, err := s.miniMaxCodeInstanceRecord(instanceID)
	if err != nil {
		status := http.StatusBadRequest
		if errors.Is(err, store.ErrNotFound) {
			status = http.StatusNotFound
		}
		writeAdminError(w, status, err.Error())
		return
	}
	var body struct {
		ProxyURL string `json:"proxy_url"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 4096)).Decode(&body); err != nil {
		writeAdminError(w, http.StatusBadRequest, "invalid request body")
		return
	}
	proxyURL := strings.TrimSpace(body.ProxyURL)
	if proxyURL != "" {
		if _, err := parseOptionalProxyURL("minimax-code-account-proxy", proxyURL); err != nil {
			writeAdminError(w, http.StatusBadRequest, err.Error())
			return
		}
	}
	mu := s.miniMaxCode.instanceLock(instanceID)
	mu.Lock()
	accounts, err := s.decryptMiniMaxCodeAccounts(*rec)
	if err != nil {
		mu.Unlock()
		writeAdminError(w, http.StatusInternalServerError, "cannot read MiniMax Code accounts")
		return
	}
	found := false
	for i := range accounts {
		if accounts[i].AccountKey() == accountID {
			accounts[i].ProxyURL = proxyURL
			found = true
			break
		}
	}
	if !found {
		mu.Unlock()
		writeAdminError(w, http.StatusNotFound, "account not found")
		return
	}
	err = s.saveMiniMaxCodeAccounts(instanceID, accounts)
	mu.Unlock()
	if err != nil {
		writeAdminError(w, http.StatusInternalServerError, "cannot save MiniMax Code accounts")
		return
	}
	_ = s.reloadTopology()
	updated, err := s.findInstanceRecord(instanceID)
	if err != nil {
		writeAdminError(w, http.StatusInternalServerError, "cannot reload instance")
		return
	}
	s.audit(r, id.Username, "instance.minimax_code_account_proxy", rec.Name, accountID)
	writeJSON(w, http.StatusOK, s.miniMaxCodeAuthView(*updated))
}

func (s *Server) adminMiniMaxCodeRemoveAccount(w http.ResponseWriter, r *http.Request, id *adminIdentity, instanceID int64, accountID string) {
	rec, _, err := s.miniMaxCodeInstanceRecord(instanceID)
	if err != nil {
		status := http.StatusBadRequest
		if errors.Is(err, store.ErrNotFound) {
			status = http.StatusNotFound
		}
		writeAdminError(w, status, err.Error())
		return
	}
	mu := s.miniMaxCode.instanceLock(instanceID)
	mu.Lock()
	accounts, err := s.decryptMiniMaxCodeAccounts(*rec)
	if err != nil {
		mu.Unlock()
		writeAdminError(w, http.StatusInternalServerError, "cannot read MiniMax Code accounts")
		return
	}
	kept := make([]minimaxcode.StoredAuth, 0, len(accounts))
	removed := false
	for _, a := range accounts {
		if a.AccountKey() == accountID {
			removed = true
			continue
		}
		kept = append(kept, a)
	}
	if !removed {
		mu.Unlock()
		writeAdminError(w, http.StatusNotFound, "account not found")
		return
	}
	err = s.saveMiniMaxCodeAccounts(instanceID, kept)
	mu.Unlock()
	if err != nil {
		writeAdminError(w, http.StatusInternalServerError, "cannot save MiniMax Code accounts")
		return
	}
	if err := s.reloadTopology(); err != nil {
		s.log.Error("reload topology after MiniMax Code account removal", "instance", rec.Name, "err", err)
	}
	s.quota.Invalidate(instanceID)
	updated, err := s.findInstanceRecord(instanceID)
	if err != nil {
		writeAdminError(w, http.StatusInternalServerError, "cannot reload instance")
		return
	}
	s.audit(r, id.Username, "instance.minimax_code_account_logout", rec.Name, accountID)
	writeJSON(w, http.StatusOK, s.miniMaxCodeAuthView(*updated))
}

func (s *Server) adminMiniMaxCodeLogout(w http.ResponseWriter, r *http.Request, id *adminIdentity, instanceID int64) {
	if r.Method != http.MethodPost {
		writeAdminError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	rec, _, err := s.miniMaxCodeInstanceRecord(instanceID)
	if err != nil {
		status := http.StatusBadRequest
		if errors.Is(err, store.ErrNotFound) {
			status = http.StatusNotFound
		}
		writeAdminError(w, status, err.Error())
		return
	}
	s.miniMaxCode.cancelInstance(instanceID)
	mu := s.miniMaxCode.instanceLock(instanceID)
	mu.Lock()
	err = s.saveMiniMaxCodeAccounts(instanceID, nil)
	mu.Unlock()
	if err != nil {
		writeAdminError(w, http.StatusInternalServerError, "cannot clear MiniMax Code auth")
		return
	}
	s.miniMaxCode.mu.Lock()
	delete(s.miniMaxCode.lastErr, instanceID)
	s.miniMaxCode.mu.Unlock()
	if err := s.reloadTopology(); err != nil {
		s.log.Error("reload topology after MiniMax Code logout", "instance", rec.Name, "err", err)
	}
	s.quota.Invalidate(instanceID)
	updated, err := s.findInstanceRecord(instanceID)
	if err != nil {
		writeAdminError(w, http.StatusInternalServerError, "cannot reload instance")
		return
	}
	s.audit(r, id.Username, "instance.minimax_code_logout", rec.Name, "success")
	writeJSON(w, http.StatusOK, s.miniMaxCodeAuthView(*updated))
}

// refreshMiniMaxCodeInstance performs single-flight refreshes for all accounts
// in the instance pool.
func (s *Server) refreshMiniMaxCodeInstance(parent context.Context, instanceID int64, force bool) ([]minimaxcode.StoredAuth, error) {
	return s.refreshMiniMaxCodeInstanceWithLead(parent, instanceID, force, miniMaxCodeRefreshLead)
}

func (s *Server) refreshMiniMaxCodeInstanceWithLead(parent context.Context, instanceID int64, force bool, lead time.Duration) ([]minimaxcode.StoredAuth, error) {
	mu := s.miniMaxCode.instanceLock(instanceID)
	mu.Lock()
	defer mu.Unlock()

	rec, site, err := s.miniMaxCodeInstanceRecord(instanceID)
	if err != nil {
		return nil, err
	}
	accounts, err := s.decryptMiniMaxCodeAccounts(*rec)
	if err != nil {
		return nil, err
	}
	if len(accounts) == 0 {
		return nil, errors.New("not signed in to MiniMax Code")
	}

	changed := false
	var firstErr error
	for i := range accounts {
		a := &accounts[i]
		if a.SessionDead {
			continue
		}
		needRefresh := force || minimaxcode.NeedsRefresh(a, lead, time.Now())
		if !needRefresh {
			continue
		}
		rerr := s.refreshSingleAccountLocked(parent, *rec, site, a)
		if rerr != nil {
			if firstErr == nil {
				firstErr = rerr
			}
			if minimaxcode.IsSignedOut(rerr) || a.SessionDead {
				changed = true
			}
			continue
		}
		changed = true
	}
	if changed {
		if err := s.saveMiniMaxCodeAccounts(instanceID, accounts); err != nil {
			return nil, fmt.Errorf("save refreshed MiniMax Code accounts: %w", err)
		}
		if err := s.reloadTopology(); err != nil {
			s.log.Error("reload topology after MiniMax Code refresh", "instance", rec.Name, "err", err)
		}
		s.quota.Invalidate(instanceID)
	}
	if firstErr != nil {
		return accounts, firstErr
	}
	return accounts, nil
}

func (s *Server) refreshMiniMaxCodeAccount(parent context.Context, instanceID int64, accountID string, force bool, lead time.Duration) error {
	mu := s.miniMaxCode.instanceLock(instanceID)
	mu.Lock()
	defer mu.Unlock()

	rec, site, err := s.miniMaxCodeInstanceRecord(instanceID)
	if err != nil {
		return err
	}
	accounts, err := s.decryptMiniMaxCodeAccounts(*rec)
	if err != nil {
		return err
	}
	idx := -1
	for i := range accounts {
		if accounts[i].AccountKey() == accountID {
			idx = i
			break
		}
	}
	if idx < 0 {
		return errors.New("account not found")
	}
	a := &accounts[idx]
	if !force && !minimaxcode.NeedsRefresh(a, lead, time.Now()) {
		return nil
	}
	rerr := s.refreshSingleAccountLocked(parent, *rec, site, a)
	if saveErr := s.saveMiniMaxCodeAccounts(instanceID, accounts); saveErr != nil {
		return fmt.Errorf("save refreshed MiniMax Code account: %w", saveErr)
	}
	if err := s.reloadTopology(); err != nil {
		s.log.Error("reload topology after MiniMax Code account refresh", "instance", rec.Name, "err", err)
	}
	s.quota.Invalidate(instanceID)
	return rerr
}

func (s *Server) refreshSingleAccountLocked(parent context.Context, rec store.InstanceRecord, site minimaxcode.Site, a *minimaxcode.StoredAuth) error {
	if strings.TrimSpace(a.RefreshToken) == "" {
		return errors.New("no refresh token available")
	}
	if a.SessionDead {
		return errors.New("minimax code session expired, please sign in again")
	}
	ctx, cancel, err := s.miniMaxCodeContext(parent, rec, a.ProxyURL, 30*time.Second)
	if err != nil {
		return fmt.Errorf("prepare MiniMax Code refresh: %w", err)
	}
	defer cancel()

	client := s.miniMaxCodeClient()
	tok, err := client.RefreshToken(ctx, site, a.RefreshToken)
	if err != nil {
		if minimaxcode.IsSignedOut(err) {
			a.SessionDead = true
			a.LastError = "登录已过期（invalid_grant），请重新登录"
			return errors.New(a.LastError)
		}
		return fmt.Errorf("refresh MiniMax Code token: %w", err)
	}
	a.AccessToken = tok.AccessToken
	a.RefreshToken = tok.RefreshToken
	a.ExpiresAt = tok.ExpiresAt
	a.Subject = firstNonEmpty(tok.Subject, a.Subject)
	a.AccountID = firstNonEmpty(tok.AccountID, a.AccountID)
	a.SessionDead = false
	a.LastError = ""
	s.hydrateMiniMaxCodeAccount(parent, rec, site, client, a)
	return nil
}

// resolveMiniMaxCodeAccessToken returns the first active access token for a
// minimax-code instance (preferring OAuth pool accounts and falling back to
// the legacy EncryptedKey). When refresh is false, a token inside the renewal
// window is returned as stored without triggering an upstream refresh.
func (s *Server) resolveMiniMaxCodeAccessToken(ctx context.Context, rec store.InstanceRecord, refresh bool) (string, error) {
	if strings.TrimSpace(rec.EncryptedMiniMaxCodeAuth) != "" {
		accounts, err := s.decryptMiniMaxCodeAccounts(rec)
		if err != nil {
			return "", err
		}
		for _, a := range accounts {
			if a.SessionDead || strings.TrimSpace(a.AccessToken) == "" {
				continue
			}
			if refresh && minimaxcode.NeedsRefresh(&a, miniMaxCodePreCallLead, time.Now()) {
				if rerr := s.refreshMiniMaxCodeAccount(ctx, rec.ID, a.AccountKey(), false, miniMaxCodePreCallLead); rerr == nil {
					if latest, lerr := s.findInstanceRecord(rec.ID); lerr == nil {
						if updatedAccounts, uerr := s.decryptMiniMaxCodeAccounts(*latest); uerr == nil {
							for _, ua := range updatedAccounts {
								if ua.AccountKey() == a.AccountKey() && !ua.SessionDead && strings.TrimSpace(ua.AccessToken) != "" {
									return strings.TrimSpace(ua.AccessToken), nil
								}
							}
						}
					}
				}
			}
			return strings.TrimSpace(a.AccessToken), nil
		}
		if len(accounts) > 0 {
			return "", errors.New("minimax code session expired, please sign in again")
		}
	}
	if strings.TrimSpace(rec.EncryptedKey) == "" {
		return "", errors.New("no MiniMax Code login or access token configured")
	}
	access, err := s.box.Decrypt(rec.EncryptedKey)
	if err != nil {
		return "", fmt.Errorf("decrypt access token: %w", err)
	}
	return strings.TrimSpace(access), nil
}

// StartMiniMaxCodeRefresh periodically renews expiring MiniMax Code OAuth
// tokens and runs per-account daily check-in for instances that enable it.
func (s *Server) StartMiniMaxCodeRefresh(ctx context.Context) {
	s.refreshMiniMaxCodeOnce(ctx)
	s.checkinMiniMaxCodeOnce(ctx)
	ticker := time.NewTicker(miniMaxCodeRefreshInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			s.refreshMiniMaxCodeOnce(ctx)
			s.checkinMiniMaxCodeOnce(ctx)
		}
	}
}

func (s *Server) refreshMiniMaxCodeOnce(parent context.Context) {
	records, err := s.store.ListInstanceRecords()
	if err != nil {
		s.log.Warn("MiniMax Code refresh: list instances failed", "err", err)
		return
	}
	for _, rec := range records {
		if parent.Err() != nil {
			return
		}
		if !isMiniMaxCodePreset(rec.Preset) || strings.TrimSpace(rec.EncryptedMiniMaxCodeAuth) == "" {
			continue
		}
		if _, err := s.refreshMiniMaxCodeInstance(parent, rec.ID, false); err != nil {
			s.log.Warn("MiniMax Code background refresh failed", "instance", rec.Name, "err", err)
		}
	}
}

// checkinMiniMaxCodeInstance runs one daily check-in pass for a minimax-code
// instance whose auto check-in toggle is enabled.
func (s *Server) checkinMiniMaxCodeInstance(parent context.Context, instanceID int64) {
	rec, err := s.findInstanceRecord(instanceID)
	if err != nil {
		s.log.Warn("MiniMax Code auto check-in: instance lookup failed", "instance_id", instanceID, "err", err)
		return
	}
	if !rec.MiniMaxCodeAutoCheckin {
		return
	}
	if _, err := s.runMiniMaxCodeCheckin(parent, *rec, true); err != nil {
		s.log.Warn("MiniMax Code auto check-in failed", "instance", rec.Name, "err", err)
	}
}

// adminMiniMaxCodeCheckin checks in all accounts of an instance (or the
// legacy key when no OAuth pool is configured).
func (s *Server) adminMiniMaxCodeCheckin(w http.ResponseWriter, r *http.Request, id *adminIdentity, instanceID int64) {
	if r.Method != http.MethodPost {
		writeAdminError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	rec, err := s.findInstanceRecord(instanceID)
	if err != nil {
		writeAdminError(w, http.StatusNotFound, "instance not found")
		return
	}
	if _, ok := miniMaxCodeSite(rec.Preset); !ok {
		writeAdminError(w, http.StatusBadRequest, "check-in is only supported on minimax-code preset instances")
		return
	}
	ctx := context.WithValue(r.Context(), ctxManualCheckinKey{}, true)
	result, err := s.runMiniMaxCodeCheckin(ctx, *rec, true)
	if err != nil {
		s.log.Warn("MiniMax Code check-in failed", "method", r.Method, "path", r.URL.Path, "request_id", requestID(r), "instance", rec.Name, "err", err)
		writeAdminError(w, http.StatusBadGateway, "MiniMax Code check-in failed")
		return
	}
	s.audit(r, id.Username, "instance.minimax_code_checkin", rec.Name, result.Outcome)
	writeJSON(w, http.StatusOK, map[string]any{
		"outcome": result.Outcome,
		"credit":  result.Credit,
		"streak":  result.Streak,
		"message": result.Message,
	})
}

func (s *Server) adminMiniMaxCodeCheckinAccount(w http.ResponseWriter, r *http.Request, id *adminIdentity, instanceID int64, accountID string) {
	if r.Method != http.MethodPost {
		writeAdminError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	rec, site, err := s.miniMaxCodeInstanceRecord(instanceID)
	if err != nil {
		status := http.StatusBadRequest
		if errors.Is(err, store.ErrNotFound) {
			status = http.StatusNotFound
		}
		writeAdminError(w, status, err.Error())
		return
	}
	ctx := context.WithValue(r.Context(), ctxManualCheckinKey{}, true)
	result, err := s.runMiniMaxCodeAccountCheckin(ctx, *rec, site, accountID, true)
	if err != nil {
		s.log.Warn("MiniMax Code account check-in failed", "instance", rec.Name, "account", accountID, "err", err)
		writeAdminError(w, http.StatusBadGateway, err.Error())
		return
	}
	s.audit(r, id.Username, "instance.minimax_code_account_checkin", rec.Name, result.Outcome)
	writeJSON(w, http.StatusOK, map[string]any{
		"outcome": result.Outcome,
		"credit":  result.Credit,
		"streak":  result.Streak,
		"message": result.Message,
	})
}

func (s *Server) runMiniMaxCodeAccountCheckin(parent context.Context, rec store.InstanceRecord, site minimaxcode.Site, accountID string, update bool) (minimaxcode.CheckinResult, error) {
	accounts, err := s.decryptMiniMaxCodeAccounts(rec)
	if err != nil {
		return minimaxcode.CheckinResult{}, err
	}
	var target *minimaxcode.StoredAuth
	for i := range accounts {
		if accounts[i].AccountKey() == accountID {
			target = &accounts[i]
			break
		}
	}
	if target == nil {
		return minimaxcode.CheckinResult{}, errors.New("account not found")
	}
	if target.SessionDead {
		return minimaxcode.CheckinResult{}, errors.New("minimax code session expired, please sign in again")
	}
	if minimaxcode.NeedsRefresh(target, miniMaxCodePreCallLead, time.Now()) {
		_ = s.refreshMiniMaxCodeAccount(parent, rec.ID, accountID, false, miniMaxCodePreCallLead)
		if refreshedRec, rerr := s.findInstanceRecord(rec.ID); rerr == nil {
			if updated, uerr := s.decryptMiniMaxCodeAccounts(*refreshedRec); uerr == nil {
				for i := range updated {
					if updated[i].AccountKey() == accountID {
						target = &updated[i]
						break
					}
				}
			}
		}
	}

	ctx, cancel, err := s.miniMaxCodeContext(parent, rec, target.ProxyURL, 20*time.Second)
	if err != nil {
		return minimaxcode.CheckinResult{}, fmt.Errorf("prepare MiniMax Code request: %w", err)
	}
	defer cancel()

	client := s.miniMaxCodeClient()
	result, err := client.Checkin(ctx, site, target.AccessToken, target.UserID)
	if err != nil {
		return minimaxcode.CheckinResult{}, fmt.Errorf("minimax code check-in: %w", err)
	}
	if update && (result.Outcome == "claimed" || result.Outcome == "done") {
		today := workBuddyCheckinDay(time.Now())
		mu := s.miniMaxCode.instanceLock(rec.ID)
		mu.Lock()
		latest, lerr := s.findInstanceRecord(rec.ID)
		if lerr == nil {
			list, _ := s.decryptMiniMaxCodeAccounts(*latest)
			for i := range list {
				if list[i].AccountKey() == accountID {
					list[i].LastCheckinDate = today
					if credits, cerr := client.Credits(ctx, site, list[i].AccessToken, list[i].UserID); cerr == nil && credits != nil {
						list[i].Credits = credits
						list[i].CreditsUpdatedAt = time.Now().UTC()
					}
					break
				}
			}
			_ = s.saveMiniMaxCodeAccounts(rec.ID, list)
		}
		mu.Unlock()
		_ = s.store.SetInstanceMiniMaxCodeLastCheckinDate(rec.ID, time.Now())
		s.quota.Invalidate(rec.ID)
	}
	return result, nil
}

// runMiniMaxCodeCheckin performs the check-in for every active account in the
// pool (or the legacy EncryptedKey if no pool accounts exist).
func (s *Server) runMiniMaxCodeCheckin(parent context.Context, rec store.InstanceRecord, update bool) (minimaxcode.CheckinResult, error) {
	site, ok := miniMaxCodeSite(rec.Preset)
	if !ok {
		return minimaxcode.CheckinResult{}, errors.New("not a minimax-code preset instance")
	}
	if strings.TrimSpace(rec.EncryptedMiniMaxCodeAuth) != "" {
		accounts, err := s.decryptMiniMaxCodeAccounts(rec)
		if err != nil {
			return minimaxcode.CheckinResult{}, err
		}
		if len(accounts) > 0 {
			today := workBuddyCheckinDay(time.Now())
			var totalCredit int64
			var lastStreak int64
			outcome := "done"
			var lastErr error
			anyOK := false
			for _, a := range accounts {
				if a.SessionDead || strings.TrimSpace(a.AccessToken) == "" {
					continue
				}
				if update && a.LastCheckinDate == today && !s.isManualCheckin(parent) {
					continue
				}
				res, err := s.runMiniMaxCodeAccountCheckin(parent, rec, site, a.AccountKey(), update)
				if err != nil {
					lastErr = err
					continue
				}
				anyOK = true
				totalCredit += res.Credit
				lastStreak = res.Streak
				if res.Outcome == "claimed" {
					outcome = "claimed"
				} else if outcome != "claimed" && res.Outcome != "" {
					outcome = res.Outcome
				}
			}
			if !anyOK && lastErr != nil {
				return minimaxcode.CheckinResult{}, lastErr
			}
			return minimaxcode.CheckinResult{Outcome: outcome, Credit: totalCredit, Streak: lastStreak}, nil
		}
	}
	access, err := s.resolveMiniMaxCodeAccessToken(parent, rec, true)
	if err != nil {
		return minimaxcode.CheckinResult{}, err
	}
	ctx, cancel, err := s.miniMaxCodeContext(parent, rec, "", 20*time.Second)
	if err != nil {
		return minimaxcode.CheckinResult{}, fmt.Errorf("prepare MiniMax Code request: %w", err)
	}
	defer cancel()

	client := s.miniMaxCodeClient()
	result, err := client.Checkin(ctx, site, access, "")
	if err != nil {
		return minimaxcode.CheckinResult{}, fmt.Errorf("minimax code check-in: %w", err)
	}
	if update && (result.Outcome == "claimed" || result.Outcome == "done") {
		if err := s.store.SetInstanceMiniMaxCodeLastCheckinDate(rec.ID, time.Now()); err != nil {
			return minimaxcode.CheckinResult{}, fmt.Errorf("save MiniMax Code check-in date for instance %d: %w", rec.ID, err)
		}
	}
	return result, nil
}

func (s *Server) isManualCheckin(ctx context.Context) bool {
	return ctx.Value(ctxManualCheckinKey{}) == true
}

type ctxManualCheckinKey struct{}

// checkinMiniMaxCodeOnce runs the daily check-in for every minimax-code
// instance with auto check-in enabled that has not checked in today.
func (s *Server) checkinMiniMaxCodeOnce(parent context.Context) {
	records, err := s.store.ListInstanceRecords()
	if err != nil {
		s.log.Warn("MiniMax Code check-in: list instances failed", "err", err)
		return
	}
	today := workBuddyCheckinDay(time.Now())
	for _, rec := range records {
		if parent.Err() != nil {
			return
		}
		if !isMiniMaxCodePreset(rec.Preset) || !rec.MiniMaxCodeAutoCheckin {
			continue
		}
		if strings.TrimSpace(rec.EncryptedMiniMaxCodeAuth) != "" {
			accounts, err := s.decryptMiniMaxCodeAccounts(rec)
			if err != nil {
				continue
			}
			site, ok := miniMaxCodeSite(rec.Preset)
			if !ok {
				continue
			}
			for _, a := range accounts {
				if a.SessionDead || strings.TrimSpace(a.AccessToken) == "" || a.LastCheckinDate == today {
					continue
				}
				if _, err := s.runMiniMaxCodeAccountCheckin(parent, rec, site, a.AccountKey(), true); err != nil {
					s.log.Warn("MiniMax Code daily check-in failed", "instance", rec.Name, "account", a.AccountKey(), "err", err)
				}
			}
			continue
		}
		if !rec.MiniMaxCodeLastCheckinDate.IsZero() && workBuddyCheckinDay(rec.MiniMaxCodeLastCheckinDate) == today {
			continue
		}
		if _, err := s.runMiniMaxCodeCheckin(parent, rec, true); err != nil {
			s.log.Warn("MiniMax Code daily check-in failed", "instance", rec.Name, "err", err)
		}
	}
}
