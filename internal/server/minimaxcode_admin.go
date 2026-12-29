package server

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"net/url"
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
	expiresAt       time.Time
	errMsg          string
	cancel          context.CancelFunc
	finishedAt      time.Time
}

type miniMaxCodeManager struct {
	mu      sync.Mutex
	locks   map[int64]*sync.Mutex
	logins  map[string]*miniMaxCodeLoginAttempt
	byInst  map[int64]string
	lastErr map[int64]string
}

func newMiniMaxCodeManager() *miniMaxCodeManager {
	return &miniMaxCodeManager{
		locks:   make(map[int64]*sync.Mutex),
		logins:  make(map[string]*miniMaxCodeLoginAttempt),
		byInst:  make(map[int64]string),
		lastErr: make(map[int64]string),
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
	if loginID, ok := m.byInst[instanceID]; ok {
		if a, exists := m.logins[loginID]; exists && a.status == "pending" && a.cancel != nil {
			a.cancel()
		}
		delete(m.logins, loginID)
		delete(m.byInst, instanceID)
	}
}

func (m *miniMaxCodeManager) cancelLogin(instanceID int64, loginID string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	a, ok := m.logins[loginID]
	if !ok || a.instanceID != instanceID {
		return
	}
	if a.cancel != nil {
		a.cancel()
	}
	delete(m.logins, loginID)
	if m.byInst[instanceID] == loginID {
		delete(m.byInst, instanceID)
	}
}

func (m *miniMaxCodeManager) shutdown() {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, a := range m.logins {
		if a.cancel != nil {
			a.cancel()
		}
	}
	m.logins = make(map[string]*miniMaxCodeLoginAttempt)
	m.byInst = make(map[int64]string)
}

func (m *miniMaxCodeManager) latestLogin(instanceID int64) *miniMaxCodeLoginView {
	m.mu.Lock()
	defer m.mu.Unlock()
	loginID, ok := m.byInst[instanceID]
	if !ok {
		return nil
	}
	a, ok := m.logins[loginID]
	if !ok {
		return nil
	}
	if a.status == "done" {
		return nil
	}
	if a.status == "error" && !a.finishedAt.IsZero() && time.Since(a.finishedAt) > 10*time.Minute {
		delete(m.logins, loginID)
		delete(m.byInst, instanceID)
		return nil
	}
	return &miniMaxCodeLoginView{
		ID:              a.id,
		Status:          a.status,
		VerificationURL: a.verificationURL,
		UserCode:        a.userCode,
		ExpiresAt:       formatOptionalTime(a.expiresAt),
		Error:           a.errMsg,
	}
}

type miniMaxCodeLoginView struct {
	ID              string `json:"id"`
	Status          string `json:"status"`
	VerificationURL string `json:"verification_url,omitempty"`
	UserCode        string `json:"user_code,omitempty"`
	ExpiresAt       string `json:"expires_at,omitempty"`
	Error           string `json:"error,omitempty"`
}

type miniMaxCodeAuthView struct {
	Status     string                `json:"status"`
	UserID     string                `json:"user_id,omitempty"`
	Name       string                `json:"name,omitempty"`
	Email      string                `json:"email,omitempty"`
	ExpiresAt  string                `json:"expires_at,omitempty"`
	LoggedInAt string                `json:"logged_in_at,omitempty"`
	Error      string                `json:"error,omitempty"`
	HasLegacy  bool                  `json:"has_legacy_key,omitempty"`
	Login      *miniMaxCodeLoginView `json:"login,omitempty"`
}

func newLoginID() string {
	var b [8]byte
	_, _ = rand.Read(b[:])
	return hex.EncodeToString(b[:])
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

func (s *Server) decryptMiniMaxCodeAuth(rec store.InstanceRecord) (*minimaxcode.StoredAuth, error) {
	if strings.TrimSpace(rec.EncryptedMiniMaxCodeAuth) == "" {
		return nil, nil
	}
	plain, err := s.box.Decrypt(rec.EncryptedMiniMaxCodeAuth)
	if err != nil {
		return nil, fmt.Errorf("decrypt MiniMax Code auth: %w", err)
	}
	auth, err := minimaxcode.DecodeStoredAuth(plain)
	if err != nil {
		return nil, err
	}
	return auth, nil
}

func (s *Server) saveMiniMaxCodeAuth(instanceID int64, auth *minimaxcode.StoredAuth) error {
	if auth == nil {
		return s.store.SetInstanceMiniMaxCodeAuth(instanceID, "")
	}
	encoded, err := minimaxcode.EncodeStoredAuth(auth)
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
		if tok, err := s.resolveMiniMaxCodeAccessToken(ctx, *existing); err == nil {
			access = tok
		}
		if c, cf, err := s.miniMaxCodeContext(ctx, *existing, presetModelsTimeout); err == nil {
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
		Status: "logged_out",
	}
	if s.miniMaxCode != nil {
		view.Login = s.miniMaxCode.latestLogin(rec.ID)
	}
	auth, err := s.decryptMiniMaxCodeAuth(rec)
	if err != nil {
		view.Error = "无法解密登录凭证"
		return view
	}
	if auth != nil {
		view.UserID = firstNonEmpty(auth.UserID, auth.Subject)
		view.Name = auth.Name
		view.Email = auth.Email
		view.ExpiresAt = formatOptionalTime(auth.ExpiresAt)
		view.LoggedInAt = formatOptionalTime(auth.LoggedInAt)
		if auth.SessionDead {
			view.Status = "expired"
			view.Error = firstNonEmpty(auth.LastError, "登录已过期，请重新登录")
		} else if strings.TrimSpace(auth.AccessToken) != "" {
			view.Status = "logged_in"
			if auth.LastError != "" {
				view.Error = auth.LastError
			}
		}
	}
	if view.Status != "logged_in" && strings.TrimSpace(rec.EncryptedKey) != "" {
		view.HasLegacy = true
	}
	if view.Login != nil && view.Login.Status == "pending" && view.Status != "logged_in" {
		view.Status = "pending"
	}
	if view.Error == "" && s.miniMaxCode != nil {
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
	default:
		writeAdminError(w, http.StatusNotFound, "not found")
	}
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

// miniMaxCodeContext attaches the instance's proxy and a deadline to ctx.
func (s *Server) miniMaxCodeContext(parent context.Context, rec store.InstanceRecord, timeout time.Duration) (context.Context, context.CancelFunc, error) {
	if timeout <= 0 {
		timeout = 20 * time.Second
	}
	ctx, cancel := context.WithTimeout(parent, timeout)
	if strings.TrimSpace(rec.EncryptedProxyURL) == "" {
		return ctx, cancel, nil
	}
	plain, err := s.box.Decrypt(rec.EncryptedProxyURL)
	if err != nil {
		cancel()
		return nil, nil, fmt.Errorf("decrypt proxy URL: %w", err)
	}
	parsed, err := url.Parse(strings.TrimSpace(plain))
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
	ctx, cancel, err := s.miniMaxCodeContext(r.Context(), *rec, 30*time.Second)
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

	s.miniMaxCode.cancelInstance(instanceID)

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
		expiresAt:       device.ExpiresAt,
		cancel:          pollCancel,
	}
	s.miniMaxCode.mu.Lock()
	s.miniMaxCode.logins[attempt.id] = attempt
	s.miniMaxCode.byInst[instanceID] = attempt.id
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

	reqCtx, cancel, err := s.miniMaxCodeContext(ctx, rec, miniMaxCodeLoginTimeout)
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

	auth := &minimaxcode.StoredAuth{
		AccessToken:  tok.AccessToken,
		RefreshToken: tok.RefreshToken,
		ExpiresAt:    tok.ExpiresAt,
		Subject:      tok.Subject,
		AccountID:    tok.AccountID,
		LoggedInAt:   time.Now().UTC(),
	}
	// Best-effort identity lookup so the console can display the user's info.
	idCtx, idCancel, idErr := s.miniMaxCodeContext(context.Background(), rec, 10*time.Second)
	if idErr == nil {
		if ident, err := client.Identity(idCtx, site, tok.AccessToken); err == nil {
			auth.UserID = firstNonEmpty(ident.RealUserID, tok.Subject)
			auth.Name = ident.Name
			auth.Email = ident.Email
		}
		idCancel()
	}

	mu := s.miniMaxCode.instanceLock(instanceID)
	mu.Lock()
	defer mu.Unlock()

	if err := s.saveMiniMaxCodeAuth(instanceID, auth); err != nil {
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

func (s *Server) finishMiniMaxCodeAttempt(attempt *miniMaxCodeLoginAttempt, status, errMsg string) {
	s.miniMaxCode.mu.Lock()
	defer s.miniMaxCode.mu.Unlock()
	cur, ok := s.miniMaxCode.logins[attempt.id]
	if !ok {
		return
	}
	cur.status = status
	cur.errMsg = errMsg
	cur.finishedAt = time.Now()
	if status == "done" {
		delete(s.miniMaxCode.logins, attempt.id)
		if s.miniMaxCode.byInst[attempt.instanceID] == attempt.id {
			delete(s.miniMaxCode.byInst, attempt.instanceID)
		}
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
	err = s.saveMiniMaxCodeAuth(instanceID, nil)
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

// refreshMiniMaxCodeInstance performs a single-flight token refresh for one
// instance. When force is false it only refreshes if the token is within
// miniMaxCodeRefreshLead of expiring.
func (s *Server) refreshMiniMaxCodeInstance(parent context.Context, instanceID int64, force bool) (*minimaxcode.StoredAuth, error) {
	return s.refreshMiniMaxCodeInstanceWithLead(parent, instanceID, force, miniMaxCodeRefreshLead)
}

func (s *Server) refreshMiniMaxCodeInstanceWithLead(parent context.Context, instanceID int64, force bool, lead time.Duration) (*minimaxcode.StoredAuth, error) {
	mu := s.miniMaxCode.instanceLock(instanceID)
	mu.Lock()
	defer mu.Unlock()

	rec, site, err := s.miniMaxCodeInstanceRecord(instanceID)
	if err != nil {
		return nil, err
	}
	auth, err := s.decryptMiniMaxCodeAuth(*rec)
	if err != nil {
		return nil, err
	}
	if auth == nil || strings.TrimSpace(auth.RefreshToken) == "" {
		return nil, errors.New("not signed in to MiniMax Code")
	}
	if auth.SessionDead {
		return nil, errors.New("MiniMax Code session expired; please sign in again")
	}
	if !force && !minimaxcode.NeedsRefresh(auth, lead, time.Now()) {
		return auth, nil
	}

	ctx, cancel, err := s.miniMaxCodeContext(parent, *rec, 30*time.Second)
	if err != nil {
		return nil, fmt.Errorf("prepare MiniMax Code refresh: %w", err)
	}
	defer cancel()

	client := s.miniMaxCodeClient()
	tok, err := client.RefreshToken(ctx, site, auth.RefreshToken)
	if err != nil {
		if minimaxcode.IsSignedOut(err) {
			auth.SessionDead = true
			auth.LastError = "登录已过期（invalid_grant），请重新登录"
			if saveErr := s.saveMiniMaxCodeAuth(instanceID, auth); saveErr != nil {
				s.log.Error("save dead MiniMax Code session", "instance", rec.Name, "err", saveErr)
			}
			_ = s.reloadTopology()
			return nil, errors.New(auth.LastError)
		}
		// Keep existing auth intact on transient errors or cross-host redirects.
		return nil, fmt.Errorf("refresh MiniMax Code token: %w", err)
	}

	auth.AccessToken = tok.AccessToken
	auth.RefreshToken = tok.RefreshToken
	auth.ExpiresAt = tok.ExpiresAt
	auth.Subject = firstNonEmpty(tok.Subject, auth.Subject)
	auth.AccountID = firstNonEmpty(tok.AccountID, auth.AccountID)
	auth.SessionDead = false
	auth.LastError = ""
	if err := s.saveMiniMaxCodeAuth(instanceID, auth); err != nil {
		return nil, fmt.Errorf("save refreshed MiniMax Code auth: %w", err)
	}
	if err := s.reloadTopology(); err != nil {
		s.log.Error("reload topology after MiniMax Code refresh", "instance", rec.Name, "err", err)
	}
	s.quota.Invalidate(instanceID)
	return auth, nil
}

// resolveMiniMaxCodeAccessToken returns the active access token for a
// minimax-code instance: it prefers the OAuth session (refreshing ahead of
// expiry when needed) and falls back to the legacy EncryptedKey.
func (s *Server) resolveMiniMaxCodeAccessToken(ctx context.Context, rec store.InstanceRecord) (string, error) {
	if strings.TrimSpace(rec.EncryptedMiniMaxCodeAuth) != "" {
		auth, err := s.decryptMiniMaxCodeAuth(rec)
		if err != nil {
			return "", err
		}
		if auth != nil {
			if auth.SessionDead {
				return "", errors.New("MiniMax Code session expired; please sign in again")
			}
			if minimaxcode.NeedsRefresh(auth, miniMaxCodePreCallLead, time.Now()) {
				if refreshed, rerr := s.refreshMiniMaxCodeInstanceWithLead(ctx, rec.ID, false, miniMaxCodePreCallLead); rerr == nil && refreshed != nil {
					auth = refreshed
				} else if rerr != nil {
					s.log.Warn("MiniMax Code pre-call token refresh failed", "instance", rec.Name, "err", rerr)
				}
			}
			if strings.TrimSpace(auth.AccessToken) != "" {
				return strings.TrimSpace(auth.AccessToken), nil
			}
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
// tokens and runs daily check-in for instances that enable it.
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
		auth, err := s.decryptMiniMaxCodeAuth(rec)
		if err != nil || !minimaxcode.NeedsRefresh(auth, miniMaxCodeRefreshLead, time.Now()) {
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

// adminMiniMaxCodeCheckin is the manual check-in endpoint.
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
	result, err := s.runMiniMaxCodeCheckin(r.Context(), *rec, true)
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

// runMiniMaxCodeCheckin performs the check-in for one instance. When update is
// true it records the China-time day on success.
func (s *Server) runMiniMaxCodeCheckin(parent context.Context, rec store.InstanceRecord, update bool) (minimaxcode.CheckinResult, error) {
	site, ok := miniMaxCodeSite(rec.Preset)
	if !ok {
		return minimaxcode.CheckinResult{}, errors.New("not a minimax-code preset instance")
	}
	access, err := s.resolveMiniMaxCodeAccessToken(parent, rec)
	if err != nil {
		return minimaxcode.CheckinResult{}, err
	}
	ctx, cancel, err := s.miniMaxCodeContext(parent, rec, 20*time.Second)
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
		if !rec.MiniMaxCodeLastCheckinDate.IsZero() && workBuddyCheckinDay(rec.MiniMaxCodeLastCheckinDate) == today {
			continue
		}
		if _, err := s.runMiniMaxCodeCheckin(parent, rec, true); err != nil {
			s.log.Warn("MiniMax Code daily check-in failed", "instance", rec.Name, "err", err)
		}
	}
}
