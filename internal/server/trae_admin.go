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
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/pw/llmgw/internal/config"
	"github.com/pw/llmgw/internal/discovery"
	"github.com/pw/llmgw/internal/netproxy"
	"github.com/pw/llmgw/internal/preset"
	"github.com/pw/llmgw/internal/store"
	"github.com/pw/llmgw/internal/trae"
)

const traeLoginTimeout = 5 * time.Minute

// traeAuthView is the redacted multi-account pool view returned to the console.
type traeAuthView struct {
	Status        string          `json:"status"` // signed_out | pending | signed_in | expired
	Accounts      []trae.AuthView `json:"accounts"`
	AuthURL       string          `json:"auth_url,omitempty"`
	LoginExpireAt int64           `json:"login_expire_at,omitempty"`
	LastError     string          `json:"last_error,omitempty"`
}

type traePendingLogin struct {
	instanceID int64
	device     trae.Device
	authURL    string
	expiresAt  int64
	server     *http.Server
	cancel     context.CancelFunc
}

type traeManager struct {
	mu      sync.Mutex
	pending map[int64]*traePendingLogin
	locks   map[int64]*sync.Mutex
	rr      atomic.Uint64
	clients sync.Map // instanceID -> *trae.Client
}

func newTraeManager() *traeManager {
	return &traeManager{
		pending: make(map[int64]*traePendingLogin),
		locks:   make(map[int64]*sync.Mutex),
	}
}

// instanceLock returns the per-instance mutex that serializes account pool
// load→modify→save cycles and Trae client reuse.
func (m *traeManager) instanceLock(id int64) *sync.Mutex {
	m.mu.Lock()
	defer m.mu.Unlock()
	lock := m.locks[id]
	if lock == nil {
		lock = &sync.Mutex{}
		m.locks[id] = lock
	}
	return lock
}

func (m *traeManager) nextRR() uint64 {
	return m.rr.Add(1) - 1
}

func (m *traeManager) cancelPending(instanceID int64) {
	m.mu.Lock()
	p, ok := m.pending[instanceID]
	if ok {
		delete(m.pending, instanceID)
	}
	m.mu.Unlock()
	if ok && p != nil {
		p.cancel()
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = p.server.Shutdown(shutdownCtx)
	}
}

// cancelPendingIf cancels and removes the pending login only when it is still
// the registered entry for instanceID, so an older session's callback or
// timeout goroutine cannot tear down a newer login attempt.
func (m *traeManager) cancelPendingIf(instanceID int64, target *traePendingLogin) {
	if target == nil {
		return
	}
	m.mu.Lock()
	p, ok := m.pending[instanceID]
	if !ok || p != target {
		m.mu.Unlock()
		return
	}
	delete(m.pending, instanceID)
	m.mu.Unlock()
	p.cancel()
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	_ = p.server.Shutdown(shutdownCtx)
}

func (m *traeManager) getPending(instanceID int64) (authURL string, expiresAt int64, ok bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	p, exists := m.pending[instanceID]
	if !exists || time.Now().Unix() >= p.expiresAt {
		return "", 0, false
	}
	return p.authURL, p.expiresAt, true
}

func (m *traeManager) pendingFor(instanceID int64) (*traePendingLogin, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	p, exists := m.pending[instanceID]
	if !exists || time.Now().Unix() >= p.expiresAt {
		return nil, false
	}
	return p, true
}

func (m *traeManager) setPending(instanceID int64, p *traePendingLogin) {
	m.mu.Lock()
	prev := m.pending[instanceID]
	m.pending[instanceID] = p
	m.mu.Unlock()
	if prev != nil {
		prev.cancel()
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = prev.server.Shutdown(shutdownCtx)
	}
}

// traeClientFor returns the per-instance Trae CN client, reusing it so the
// client's mutex keeps refresh token rotation serialized per account and the
// function-name cache survives across requests.
func (s *Server) traeClientFor(rec store.InstanceRecord) *trae.Client {
	if cached, ok := s.trae.clients.Load(rec.ID); ok {
		return cached.(*trae.Client)
	}
	client := trae.NewClient()
	if s.traeHTTP != nil {
		client.HTTP = s.traeHTTP
	}
	if s.traeSite != nil {
		client.Site = *s.traeSite
	}
	cached, _ := s.trae.clients.LoadOrStore(rec.ID, client)
	return cached.(*trae.Client)
}

func (s *Server) traeContext(parent context.Context, rec store.InstanceRecord, timeout time.Duration) (context.Context, context.CancelFunc, error) {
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

func (s *Server) loadTraePool(rec store.InstanceRecord) (trae.AccountPool, error) {
	if strings.TrimSpace(rec.EncryptedTraeAuth) == "" {
		return trae.AccountPool{}, nil
	}
	plain, err := s.box.Decrypt(rec.EncryptedTraeAuth)
	if err != nil {
		return trae.AccountPool{}, fmt.Errorf("decrypt trae pool: %w", err)
	}
	return trae.DecodePool([]byte(plain))
}

func (s *Server) saveTraePool(instanceID int64, pool trae.AccountPool) error {
	raw, err := json.Marshal(pool)
	if err != nil {
		return fmt.Errorf("marshal trae pool: %w", err)
	}
	enc, err := s.box.Encrypt(string(raw))
	if err != nil {
		return fmt.Errorf("encrypt trae pool: %w", err)
	}
	if err := s.store.SetInstanceTraeAuth(instanceID, enc); err != nil {
		return err
	}
	// Keep EncryptedKey synchronized so the shared quota service reads the pool.
	if cur, err := s.store.GetInstanceRecord(instanceID); err == nil {
		spec := cur.InstanceSpec
		spec.EncryptedKey = enc
		spec.EncryptedTraeAuth = enc
		_ = s.store.UpdateInstance(instanceID, spec)
	}
	s.quota.Invalidate(instanceID)
	return nil
}

func (s *Server) traeAuthViewFor(rec store.InstanceRecord) *traeAuthView {
	view := &traeAuthView{Status: "signed_out", Accounts: []trae.AuthView{}}
	pool, err := s.loadTraePool(rec)
	if err != nil {
		view.Status = "error"
		view.LastError = "读取账号池失败"
	} else {
		view.Accounts = pool.PublicViews()
		hasActive := false
		for _, a := range view.Accounts {
			if a.HasToken && a.Status != "expired" {
				hasActive = true
				break
			}
		}
		if hasActive {
			view.Status = "signed_in"
		} else if len(view.Accounts) > 0 {
			view.Status = "expired"
		}
	}
	if authURL, exp, pending := s.trae.getPending(rec.ID); pending {
		view.Status = "pending"
		view.AuthURL = authURL
		view.LoginExpireAt = exp
	}
	return view
}

type traeAccountTargetReq struct {
	UID      string `json:"uid"`
	DeviceID string `json:"device_id"`
}

func (r traeAccountTargetReq) key() string {
	if strings.TrimSpace(r.UID) != "" {
		return strings.TrimSpace(r.UID)
	}
	return strings.TrimSpace(r.DeviceID)
}

func (s *Server) parseTraeTargetKey(r *http.Request) string {
	if q := strings.TrimSpace(r.URL.Query().Get("uid")); q != "" {
		return q
	}
	if q := strings.TrimSpace(r.URL.Query().Get("device_id")); q != "" {
		return q
	}
	var body traeAccountTargetReq
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil && !errors.Is(err, io.EOF) {
		s.log.Warn("decode trae account target failed", "err", err)
	}
	return body.key()
}

func (s *Server) adminTrae(w http.ResponseWriter, r *http.Request, id *adminIdentity, instanceID int64, sub string) {
	rec, err := s.findInstanceRecord(instanceID)
	if err != nil {
		writeAdminError(w, http.StatusNotFound, "instance not found")
		return
	}
	if rec.Preset != trae.PresetID {
		writeAdminError(w, http.StatusBadRequest, "trae operations are only supported on trae-cn preset instances")
		return
	}
	switch sub {
	case "auth":
		if r.Method != http.MethodGet {
			writeAdminError(w, http.StatusMethodNotAllowed, "method not allowed")
			return
		}
		writeJSON(w, http.StatusOK, s.traeAuthViewFor(*rec))
	case "login":
		if r.Method != http.MethodPost {
			writeAdminError(w, http.StatusMethodNotAllowed, "method not allowed")
			return
		}
		s.startTraeLogin(w, r, id, *rec)
	case "callback":
		if r.Method != http.MethodPost {
			writeAdminError(w, http.StatusMethodNotAllowed, "method not allowed")
			return
		}
		s.submitTraeCallback(w, r, id, *rec)
	case "refresh":
		if r.Method != http.MethodPost {
			writeAdminError(w, http.StatusMethodNotAllowed, "method not allowed")
			return
		}
		s.refreshTraePool(w, r, id, *rec, s.parseTraeTargetKey(r))
	case "logout", "accounts/remove":
		if r.Method != http.MethodPost {
			writeAdminError(w, http.StatusMethodNotAllowed, "method not allowed")
			return
		}
		s.removeTraeAccount(w, r, id, *rec, s.parseTraeTargetKey(r))
	case "checkin":
		if r.Method != http.MethodPost {
			writeAdminError(w, http.StatusMethodNotAllowed, "method not allowed")
			return
		}
		s.manualTraeCheckin(w, r, id, *rec, s.parseTraeTargetKey(r))
	case "models":
		if r.Method != http.MethodGet {
			writeAdminError(w, http.StatusMethodNotAllowed, "method not allowed")
			return
		}
		s.fetchTraeModels(w, r, *rec)
	default:
		writeAdminError(w, http.StatusNotFound, "unknown trae action")
	}
}

func (s *Server) completeTraeLogin(rec store.InstanceRecord, dev trae.Device, q url.Values) (trae.AuthState, string, error) {
	auth, err := trae.ParseCallbackParams(q, dev)
	if err != nil {
		return trae.AuthState{}, "登录失败", err
	}
	if auth.RefreshToken != "" {
		exCtx, exCancel, exErr := s.traeContext(context.Background(), rec, 20*time.Second)
		if exErr == nil {
			renewed, renewErr := s.traeClientFor(rec).Renew(exCtx, auth)
			exCancel()
			if renewErr == nil {
				auth = renewed
			} else if auth.AccessToken == "" {
				return trae.AuthState{}, "换取登录令牌失败", fmt.Errorf("exchange token: %w", renewErr)
			}
		}
	}
	cur, err := s.store.GetInstanceRecord(rec.ID)
	if err != nil {
		return trae.AuthState{}, "实例不存在", fmt.Errorf("get instance record: %w", err)
	}
	poolLock := s.trae.instanceLock(rec.ID)
	poolLock.Lock()
	pool, err := s.loadTraePool(*cur)
	if err != nil {
		pool = trae.AccountPool{}
	}
	pool.Upsert(auth)
	saveErr := s.saveTraePool(rec.ID, pool)
	poolLock.Unlock()
	if saveErr != nil {
		return trae.AuthState{}, "保存账号失败", fmt.Errorf("save pool: %w", saveErr)
	}
	s.log.Info("Trae CN account added to pool",
		"instance", rec.Name,
		"uid", auth.UID,
		"name", auth.Name,
		"pool_size", len(pool.Accounts),
	)
	return auth, "", nil
}

type traeCallbackReq struct {
	CallbackURL string `json:"callback_url"`
}

func (s *Server) submitTraeCallback(w http.ResponseWriter, r *http.Request, id *adminIdentity, rec store.InstanceRecord) {
	var body traeCallbackReq
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&body); err != nil {
		writeAdminError(w, http.StatusBadRequest, "invalid request body")
		return
	}
	rawURL := strings.TrimSpace(body.CallbackURL)
	if rawURL == "" {
		writeAdminError(w, http.StatusBadRequest, "回调 URL 不能为空")
		return
	}
	pending, ok := s.trae.pendingFor(rec.ID)
	if !ok {
		writeAdminError(w, http.StatusConflict, "当前没有待完成的登录会话，请先点击「添加账号」重新发起登录")
		return
	}
	q, err := trae.ParseCallbackQuery(rawURL)
	if err != nil {
		writeAdminError(w, http.StatusBadRequest, fmt.Sprintf("回调 URL 解析失败：%v", err))
		return
	}
	auth, msg, err := s.completeTraeLogin(rec, pending.device, q)
	if err != nil {
		s.log.Warn("Trae CN manual OAuth callback failed", "instance", rec.Name, "err", err)
		writeAdminError(w, http.StatusBadRequest, fmt.Sprintf("%s：%v", msg, err))
		return
	}
	s.trae.cancelPendingIf(rec.ID, pending)
	s.audit(r, id.Username, "instance.trae_login_callback", rec.Name, auth.AccountKey())
	cur, err := s.store.GetInstanceRecord(rec.ID)
	if err != nil {
		s.log.Warn("Trae CN get instance record failed", "instance", rec.Name, "err", err)
	}
	if cur == nil {
		cur = &rec
	}
	writeJSON(w, http.StatusOK, s.traeAuthViewFor(*cur))
}

func (s *Server) startTraeLogin(w http.ResponseWriter, r *http.Request, id *adminIdentity, rec store.InstanceRecord) {
	dev, err := trae.GenerateDevice()
	if err != nil {
		writeAdminError(w, http.StatusInternalServerError, "failed to generate device identity")
		return
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		writeAdminError(w, http.StatusInternalServerError, "failed to open loopback callback listener")
		return
	}
	port := ln.Addr().(*net.TCPAddr).Port
	callbackURL := fmt.Sprintf("http://127.0.0.1:%d/authorize", port)
	traceBytes := make([]byte, 12)
	_, _ = rand.Read(traceBytes)
	traceID := hex.EncodeToString(traceBytes)
	site := trae.DefaultSite()
	if s.traeSite != nil {
		site = *s.traeSite
	}
	authURL := trae.BuildAuthorizeURL(site, dev, callbackURL, traceID)
	expiresAt := time.Now().Add(traeLoginTimeout).Unix()

	loginCtx, cancel := context.WithTimeout(context.Background(), traeLoginTimeout)
	var doneOnce sync.Once
	var pending *traePendingLogin
	mux := http.NewServeMux()
	mux.HandleFunc("/authorize", func(cw http.ResponseWriter, cr *http.Request) {
		cw.Header().Set("Content-Type", "text/html; charset=utf-8")
		cw.Header().Set("Cache-Control", "no-store")
		_, msg, err := s.completeTraeLogin(rec, dev, cr.URL.Query())
		if err != nil {
			s.log.Warn("Trae CN OAuth callback failed", "instance", rec.Name, "err", err)
			_, _ = fmt.Fprintf(cw, "<html><body><h3>%s</h3><p>请返回控制台重试。</p></body></html>", msg)
			doneOnce.Do(func() { go s.trae.cancelPendingIf(rec.ID, pending) })
			return
		}
		_, _ = cw.Write([]byte("<html><body><h3>Trae CN 登录成功</h3><p>账号已加入账号池，可以关闭此页面并返回控制台。</p></body></html>"))
		doneOnce.Do(func() { go s.trae.cancelPendingIf(rec.ID, pending) })
	})

	srv := &http.Server{Handler: mux, ReadHeaderTimeout: 10 * time.Second}
	pending = &traePendingLogin{
		instanceID: rec.ID,
		device:     dev,
		authURL:    authURL,
		expiresAt:  expiresAt,
		server:     srv,
		cancel:     cancel,
	}
	s.trae.setPending(rec.ID, pending)
	go func() {
		defer ln.Close()
		if err := srv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
			s.log.Warn("Trae CN callback server stopped", "instance", rec.Name, "err", err)
		}
	}()
	go func() {
		<-loginCtx.Done()
		s.trae.cancelPendingIf(rec.ID, pending)
	}()

	s.audit(r, id.Username, "instance.trae_login_start", rec.Name, "")
	view := s.traeAuthViewFor(rec)
	view.Status = "pending"
	view.AuthURL = authURL
	view.LoginExpireAt = expiresAt
	writeJSON(w, http.StatusOK, view)
}

func (s *Server) removeTraeAccount(w http.ResponseWriter, r *http.Request, id *adminIdentity, rec store.InstanceRecord, key string) {
	if key == "" {
		s.trae.cancelPending(rec.ID)
		lock := s.trae.instanceLock(rec.ID)
		lock.Lock()
		err := s.saveTraePool(rec.ID, trae.AccountPool{})
		lock.Unlock()
		if err != nil {
			writeAdminError(w, http.StatusInternalServerError, "clear trae pool failed")
			return
		}
		s.audit(r, id.Username, "instance.trae_clear_pool", rec.Name, "")
		cur, _ := s.store.GetInstanceRecord(rec.ID)
		if cur == nil {
			cur = &rec
		}
		writeJSON(w, http.StatusOK, s.traeAuthViewFor(*cur))
		return
	}
	lock := s.trae.instanceLock(rec.ID)
	lock.Lock()
	defer lock.Unlock()
	pool, err := s.loadTraePool(rec)
	if err != nil {
		writeAdminError(w, http.StatusInternalServerError, "load trae pool failed")
		return
	}
	if !pool.Remove(key) {
		writeAdminError(w, http.StatusNotFound, "account not found in pool")
		return
	}
	if err := s.saveTraePool(rec.ID, pool); err != nil {
		writeAdminError(w, http.StatusInternalServerError, "save trae pool failed")
		return
	}
	s.audit(r, id.Username, "instance.trae_remove_account", rec.Name, key)
	cur, _ := s.store.GetInstanceRecord(rec.ID)
	if cur == nil {
		cur = &rec
	}
	writeJSON(w, http.StatusOK, s.traeAuthViewFor(*cur))
}

func (s *Server) refreshTraePool(w http.ResponseWriter, r *http.Request, id *adminIdentity, rec store.InstanceRecord, key string) {
	// Snapshot target accounts briefly under the per-instance lock so Renew
	// network calls never block chat requests or check-ins on this instance.
	lock := s.trae.instanceLock(rec.ID)
	lock.Lock()
	pool, err := s.loadTraePool(rec)
	if err != nil || len(pool.Accounts) == 0 {
		lock.Unlock()
		writeAdminError(w, http.StatusBadRequest, "trae-cn pool has no accounts")
		return
	}
	var snapshots []trae.AuthState
	if key != "" {
		idx, ok := pool.Find(key)
		if !ok {
			lock.Unlock()
			writeAdminError(w, http.StatusNotFound, "account not found in pool")
			return
		}
		snapshots = []trae.AuthState{pool.Accounts[idx]}
	} else {
		snapshots = append([]trae.AuthState(nil), pool.Accounts...)
	}
	lock.Unlock()

	ctx, cancel, err := s.traeContext(r.Context(), rec, 30*time.Second)
	if err != nil {
		writeAdminError(w, http.StatusInternalServerError, "prepare trae request failed")
		return
	}
	defer cancel()

	type renewOutcome struct {
		key     string
		updated trae.AuthState
		err     error
	}
	outcomes := make([]renewOutcome, 0, len(snapshots))
	refreshed := 0
	var lastErr error
	for _, snap := range snapshots {
		updated, err := s.traeClientFor(rec).Renew(ctx, snap)
		outcomes = append(outcomes, renewOutcome{
			key:     snap.AccountKey(),
			updated: updated,
			err:     err,
		})
		if err != nil {
			lastErr = err
			continue
		}
		refreshed++
	}

	// Re-acquire the lock briefly and reload the latest pool state before
	// writing back matched by AccountKey so concurrent updates are preserved.
	lock.Lock()
	latestRec := rec
	if cur, err := s.store.GetInstanceRecord(rec.ID); err == nil && cur != nil {
		latestRec = *cur
	}
	if latestPool, err := s.loadTraePool(latestRec); err == nil {
		for _, o := range outcomes {
			idx, ok := latestPool.Find(o.key)
			if !ok {
				continue
			}
			if o.err != nil {
				latestPool.Accounts[idx].Status = "expired"
				latestPool.Accounts[idx].LastErr = o.err.Error()
				continue
			}
			updated := o.updated
			updated.LastCheckinDate = latestPool.Accounts[idx].LastCheckinDate
			updated.LastCheckinOutcome = latestPool.Accounts[idx].LastCheckinOutcome
			updated.LastCheckinCredit = latestPool.Accounts[idx].LastCheckinCredit
			latestPool.Accounts[idx] = updated
		}
		_ = s.saveTraePool(rec.ID, latestPool)
	}
	lock.Unlock()

	if refreshed == 0 && lastErr != nil {
		writeAdminError(w, http.StatusBadGateway, "trae token renewal failed")
		return
	}
	s.audit(r, id.Username, "instance.trae_refresh", rec.Name, fmt.Sprintf("%d/%d", refreshed, len(snapshots)))
	cur, _ := s.store.GetInstanceRecord(rec.ID)
	if cur == nil {
		cur = &rec
	}
	writeJSON(w, http.StatusOK, s.traeAuthViewFor(*cur))
}

// ensureFreshAccount returns the account matching key (UID or DeviceID),
// renewing its token when needed. The pool load→renew→save cycle runs under
// the per-instance lock so concurrent requests cannot overwrite each other's
// pool writes or drift by numeric index.
func (s *Server) ensureFreshAccount(parent context.Context, rec store.InstanceRecord, key string) (trae.AuthState, error) {
	lock := s.trae.instanceLock(rec.ID)
	lock.Lock()
	defer lock.Unlock()

	pool, err := s.loadTraePool(rec)
	if err != nil {
		return trae.AuthState{}, err
	}
	idx, ok := pool.Find(key)
	if !ok {
		return trae.AuthState{}, errors.New("trae account not found in pool")
	}
	auth := pool.Accounts[idx]
	if !auth.NeedsRefresh(time.Now()) {
		return auth, nil
	}
	ctx, cancel, err := s.traeContext(parent, rec, 20*time.Second)
	if err != nil {
		return auth, err
	}
	defer cancel()
	updated, err := s.traeClientFor(rec).Renew(ctx, auth)
	if err != nil {
		pool.Accounts[idx].Status = "expired"
		pool.Accounts[idx].LastErr = err.Error()
		if saveErr := s.saveTraePool(rec.ID, pool); saveErr != nil {
			return auth, fmt.Errorf("save trae pool after renew failure: %w", saveErr)
		}
		return auth, fmt.Errorf("renew trae account: %w", err)
	}
	updated.LastCheckinDate = auth.LastCheckinDate
	updated.LastCheckinOutcome = auth.LastCheckinOutcome
	updated.LastCheckinCredit = auth.LastCheckinCredit
	pool.Accounts[idx] = updated
	if err := s.saveTraePool(rec.ID, pool); err != nil {
		return updated, err
	}
	return updated, nil
}

// setTraeAccountStatus updates one pool account's status under the
// per-instance lock, reloading the pool so the write does not clobber
// concurrent pool modifications. The account is matched by key (UID or
// DeviceID); when key is empty the caller-supplied index is used.
func (s *Server) setTraeAccountStatus(rec store.InstanceRecord, key string, idx int, status, lastErr string) {
	lock := s.trae.instanceLock(rec.ID)
	lock.Lock()
	defer lock.Unlock()
	pool, err := s.loadTraePool(rec)
	if err != nil {
		return
	}
	target := idx
	if key != "" {
		found, ok := pool.Find(key)
		if !ok {
			return
		}
		target = found
	}
	if target < 0 || target >= len(pool.Accounts) {
		return
	}
	pool.Accounts[target].Status = status
	pool.Accounts[target].LastErr = lastErr
	_ = s.saveTraePool(rec.ID, pool)
}

func (s *Server) manualTraeCheckin(w http.ResponseWriter, r *http.Request, id *adminIdentity, rec store.InstanceRecord, key string) {
	results, err := s.runTraePoolCheckin(r.Context(), rec, key, true)
	if err != nil {
		s.log.Warn("Trae CN check-in failed", "instance", rec.Name, "err", err)
		writeAdminError(w, http.StatusBadGateway, "Trae CN check-in failed")
		return
	}
	s.audit(r, id.Username, "instance.trae_checkin", rec.Name, fmt.Sprintf("%d account(s)", len(results)))
	if len(results) == 1 {
		writeJSON(w, http.StatusOK, results[0])
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"results": results})
}

// traeCheckinSettle carries one account's check-in settlement from the
// network phase to the pool write phase.
type traeCheckinSettle struct {
	key     string
	date    string
	outcome string
	credit  int
}

func (s *Server) runTraePoolCheckin(parent context.Context, rec store.InstanceRecord, key string, update bool) ([]trae.CheckinResult, error) {
	lock := s.trae.instanceLock(rec.ID)
	lock.Lock()
	pool, err := s.loadTraePool(rec)
	if err != nil {
		lock.Unlock()
		return nil, err
	}
	if len(pool.Accounts) == 0 {
		lock.Unlock()
		return nil, errors.New("trae-cn pool has no accounts")
	}
	targetKeys := make([]string, 0, len(pool.Accounts))
	if key != "" {
		idx, ok := pool.Find(key)
		if !ok {
			lock.Unlock()
			return nil, errors.New("account not found in pool")
		}
		targetKeys = append(targetKeys, pool.Accounts[idx].AccountKey())
	} else {
		for i := range pool.Accounts {
			targetKeys = append(targetKeys, pool.Accounts[i].AccountKey())
		}
	}
	lock.Unlock()

	today := workBuddyCheckinDay(time.Now())
	var results []trae.CheckinResult
	anySettled := false
	var settlements []traeCheckinSettle
	for _, targetKey := range targetKeys {
		if parent.Err() != nil {
			break
		}
		auth, err := s.ensureFreshAccount(parent, rec, targetKey)
		if err != nil {
			results = append(results, trae.CheckinResult{Outcome: "failed", Message: err.Error()})
			continue
		}
		ctx, cancel, err := s.traeContext(parent, rec, 25*time.Second)
		if err != nil {
			results = append(results, trae.CheckinResult{Outcome: "failed", Message: err.Error()})
			continue
		}
		res, err := s.traeClientFor(rec).Checkin(ctx, auth)
		cancel()
		if err != nil {
			results = append(results, trae.CheckinResult{Outcome: "failed", Message: err.Error()})
			continue
		}
		if update && (res.Outcome == "claimed" || res.Outcome == "done" || res.Outcome == "ineligible") {
			settlements = append(settlements, traeCheckinSettle{
				key:     auth.AccountKey(),
				date:    today,
				outcome: res.Outcome,
				credit:  res.Credit,
			})
			anySettled = true
		}
		results = append(results, res)
	}
	if anySettled {
		lock := s.trae.instanceLock(rec.ID)
		lock.Lock()
		pool, err := s.loadTraePool(rec)
		if err == nil {
			for _, settle := range settlements {
				idx, ok := pool.Find(settle.key)
				if !ok {
					continue
				}
				pool.Accounts[idx].LastCheckinDate = settle.date
				pool.Accounts[idx].LastCheckinOutcome = settle.outcome
				pool.Accounts[idx].LastCheckinCredit = settle.credit
			}
			_ = s.saveTraePool(rec.ID, pool)
		}
		lock.Unlock()
		_ = s.store.SetInstanceTraeLastCheckinDate(rec.ID, time.Now())
	}
	return results, nil
}

func (s *Server) adminTraePresetModels(w http.ResponseWriter, r *http.Request, existing *store.InstanceRecord, pr preset.Preset) {
	suggested, err := config.PresetModels(pr.ID)
	if err != nil {
		s.log.Error("load trae preset suggested models", "method", r.Method, "path", r.URL.Path,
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
		view.Warning = joinWarnings(view.Warning, "请先保存接入点并在卡片上添加 Trae CN 账号，再从上游拉取模型")
		writeJSON(w, http.StatusOK, view)
		return
	}
	pool, err := s.loadTraePool(*existing)
	if err != nil {
		s.log.Error("read Trae CN pool for model list", "request_id", requestID(r), "instance", existing.Name, "err", err)
		writeAdminError(w, http.StatusInternalServerError, "cannot read Trae CN account pool")
		return
	}
	indices := pool.ActiveIndices(s.trae.nextRR())
	if len(indices) == 0 {
		view.Warning = joinWarnings(view.Warning, "Trae CN 账号池暂无有效账号，请先添加账号后再拉取模型")
		writeJSON(w, http.StatusOK, view)
		return
	}
	auth, err := s.ensureFreshAccount(r.Context(), *existing, pool.Accounts[indices[0]].AccountKey())
	if err != nil {
		view.Warning = joinWarnings(view.Warning, "刷新 Trae CN 账号令牌失败，请检查账号状态")
		writeJSON(w, http.StatusOK, view)
		return
	}
	ctx, cancel, err := s.traeContext(r.Context(), *existing, 30*time.Second)
	if err != nil {
		view.Warning = joinWarnings(view.Warning, "准备 Trae CN 请求失败")
		writeJSON(w, http.StatusOK, view)
		return
	}
	defer cancel()

	models, err := s.traeClientFor(*existing).FetchModels(ctx, auth)
	if err != nil {
		s.log.Warn("Trae CN preset model sync failed", "instance", existing.Name, "err", err)
		view.Warning = joinWarnings(view.Warning, fmt.Sprintf("拉取 Trae CN 上游模型失败：%v", err))
		writeJSON(w, http.StatusOK, view)
		return
	}
	candidates := make([]discovery.Candidate, 0, len(models))
	for _, m := range models {
		candidates = append(candidates, discovery.Candidate{ID: m.ID})
	}
	view.Models = candidates
	writeJSON(w, http.StatusOK, view)
}

func (s *Server) fetchTraeModels(w http.ResponseWriter, r *http.Request, rec store.InstanceRecord) {
	pool, err := s.loadTraePool(rec)
	if err != nil {
		writeAdminError(w, http.StatusInternalServerError, "load trae pool failed")
		return
	}
	indices := pool.ActiveIndices(s.trae.nextRR())
	if len(indices) == 0 {
		writeAdminError(w, http.StatusBadRequest, "trae-cn pool has no active account")
		return
	}
	auth, err := s.ensureFreshAccount(r.Context(), rec, pool.Accounts[indices[0]].AccountKey())
	if err != nil {
		writeAdminError(w, http.StatusBadGateway, "renew trae account failed")
		return
	}
	ctx, cancel, err := s.traeContext(r.Context(), rec, 30*time.Second)
	if err != nil {
		writeAdminError(w, http.StatusInternalServerError, "prepare trae request failed")
		return
	}
	defer cancel()
	models, err := s.traeClientFor(rec).FetchModels(ctx, auth)
	if err != nil {
		s.log.Warn("Trae CN fetch models failed", "instance", rec.Name, "err", err)
		writeAdminError(w, http.StatusBadGateway, "fetch trae models failed")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"models": models})
}

func (s *Server) testTraeInstance(r *http.Request, rec store.InstanceRecord) instanceTestResponse {
	parent := r.Context()
	res := endpointTestResult{
		Protocol: "openai",
		BaseURL:  presetOpenAIBaseURL(rec),
	}
	pool, err := s.loadTraePool(rec)
	if err != nil {
		res.Status = "error"
		res.Message = fmt.Sprintf("读取 Trae CN 账号池失败：%v", err)
		return instanceTestResponse{OK: false, Endpoints: []endpointTestResult{res}}
	}
	indices := pool.ActiveIndices(s.trae.nextRR())
	if len(indices) == 0 {
		res.Status = "auth_error"
		res.Message = "暂无可用 Trae CN 登录账号，请先在「管理账号」中登录"
		return instanceTestResponse{OK: false, Endpoints: []endpointTestResult{res}}
	}
	auth, err := s.ensureFreshAccount(parent, rec, pool.Accounts[indices[0]].AccountKey())
	if err != nil {
		res.Status = "auth_error"
		res.Message = fmt.Sprintf("刷新 Trae CN 账号凭证失败：%v", err)
		return instanceTestResponse{OK: false, Endpoints: []endpointTestResult{res}}
	}
	ctx, cancel, err := s.traeContext(parent, rec, instanceTestTimeout)
	if err != nil {
		res.Status = "error"
		res.Message = fmt.Sprintf("准备 Trae CN 请求失败：%v", err)
		return instanceTestResponse{OK: false, Endpoints: []endpointTestResult{res}}
	}
	defer cancel()

	start := time.Now()
	models, err := s.traeClientFor(rec).FetchModels(ctx, auth)
	res.LatencyMS = time.Since(start).Milliseconds()
	if err != nil {
		var proxyURL *url.URL
		if u, viaProxy := netproxy.FromContext(ctx); viaProxy {
			proxyURL = u
		}
		sanitized := netproxy.SanitizeError(err, proxyURL)
		s.log.Warn("trae instance test fetch models failed",
			"request_id", requestID(r),
			"method", r.Method,
			"path", r.URL.Path,
			"instance_id", rec.ID,
			"ctx_err", ctx.Err(),
			"err", sanitized)
		var httpErr *trae.HTTPError
		if errors.As(err, &httpErr) && (httpErr.Status == http.StatusUnauthorized || httpErr.Status == http.StatusForbidden) {
			res.Status = "auth_error"
			res.Message = "账号凭证已失效，请刷新或重新登录 Trae CN 账号"
		} else {
			res.Status = "error"
			res.Message = "获取 Trae CN 模型列表失败"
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

// traeCancelBody cancels the request context when the caller closes the
// response body, so a retained streaming response stays fully readable until
// the client finishes consuming it.
type traeCancelBody struct {
	io.ReadCloser
	cancel context.CancelFunc
}

func (b *traeCancelBody) Read(p []byte) (int, error) {
	return b.ReadCloser.Read(p)
}

func (b *traeCancelBody) Close() error {
	b.cancel()
	return b.ReadCloser.Close()
}

// keepRespAlive returns resp with a body that cancels its request context on
// close, keeping the stream usable after traeRoundTrip returns.
func keepRespAlive(resp *http.Response, cancel context.CancelFunc) *http.Response {
	resp.Body = &traeCancelBody{ReadCloser: resp.Body, cancel: cancel}
	return resp
}

// traeRoundTrip implements transport.TraeRoundTripper using round-robin
// selection across the instance's multi-account pool with failover on 401/429.
func (s *Server) traeRoundTrip(ctx context.Context, instanceName string, payload []byte) (*http.Response, bool, error) {
	records, err := s.store.ListInstanceRecords()
	if err != nil {
		return nil, true, fmt.Errorf("list trae instances: %w", err)
	}
	var found *store.InstanceRecord
	for i := range records {
		if records[i].Name == instanceName {
			found = &records[i]
			break
		}
	}
	if found == nil || found.Preset != trae.PresetID {
		return nil, false, nil
	}
	pool, err := s.loadTraePool(*found)
	if err != nil {
		return nil, true, err
	}
	indices := pool.ActiveIndices(s.trae.nextRR())
	if len(indices) == 0 {
		return nil, true, errors.New("trae-cn pool has no active accounts")
	}

	keys := make([]string, 0, len(indices))
	for _, idx := range indices {
		keys = append(keys, pool.Accounts[idx].AccountKey())
	}

	var lastResp *http.Response
	var lastErr error
	for _, accountKey := range keys {
		auth, err := s.ensureFreshAccount(ctx, *found, accountKey)
		if err != nil {
			lastErr = err
			continue
		}
		reqCtx, cancel, err := s.traeContext(ctx, *found, 5*time.Minute)
		if err != nil {
			lastErr = err
			continue
		}
		resp, err := s.traeClientFor(*found).ChatRoundTrip(reqCtx, auth, payload)
		if err != nil {
			cancel()
			lastErr = err
			continue
		}
		if resp.StatusCode == http.StatusUnauthorized {
			s.setTraeAccountStatus(*found, auth.AccountKey(), -1, "expired", "HTTP 401")
			_ = resp.Body.Close()
			cancel()
			lastErr = errors.New("trae-cn account unauthorized: HTTP 401")
			continue
		}
		if resp.StatusCode == http.StatusTooManyRequests && len(keys) > 1 {
			if lastResp != nil {
				_ = lastResp.Body.Close()
			}
			lastResp = keepRespAlive(resp, cancel)
			continue
		}
		// Keep context alive until the caller closes the stream.
		return keepRespAlive(resp, cancel), true, nil
	}
	if lastResp != nil {
		return lastResp, true, nil
	}
	return nil, true, lastErr
}

// checkinTraeOnce runs daily check-in for every account not yet settled today
// across all trae-cn instances with auto check-in enabled.
func (s *Server) refreshTraeOnce(parent context.Context) {
	records, err := s.store.ListInstanceRecords()
	if err != nil {
		s.log.Warn("background Trae CN refresh: list instances failed", "err", err)
		return
	}
	now := time.Now()
	renewedAny := false
	for _, rec := range records {
		if parent.Err() != nil {
			return
		}
		if rec.Preset != trae.PresetID || rec.EncryptedTraeAuth == "" {
			continue
		}
		lock := s.trae.instanceLock(rec.ID)
		lock.Lock()
		pool, err := s.loadTraePool(rec)
		var keys []string
		if err == nil {
			for _, acct := range pool.Accounts {
				if acct.RefreshToken == "" || acct.Status == "expired" {
					continue
				}
				if !acct.NeedsRefresh(now) {
					continue
				}
				keys = append(keys, acct.AccountKey())
			}
		}
		lock.Unlock()
		if err != nil {
			s.log.Warn("background Trae CN refresh: load pool failed", "instance", rec.Name, "err", err)
			continue
		}
		if len(keys) == 0 {
			continue
		}
		for _, key := range keys {
			if parent.Err() != nil {
				return
			}
			if _, err := s.ensureFreshAccount(parent, rec, key); err != nil {
				s.log.Warn("background Trae CN token refresh failed", "instance", rec.Name, "account", key, "err", err)
				continue
			}
			renewedAny = true
		}
	}
	if renewedAny {
		if err := s.reloadTopology(); err != nil {
			s.log.Warn("reload topology after background Trae CN refresh", "err", err)
		}
	}
}

func (s *Server) checkinTraeOnce(parent context.Context) {
	records, err := s.store.ListInstanceRecords()
	if err != nil {
		s.log.Warn("Trae CN check-in: list instances failed", "err", err)
		return
	}
	today := workBuddyCheckinDay(time.Now())
	for _, rec := range records {
		if parent.Err() != nil {
			return
		}
		if rec.Preset != trae.PresetID || !rec.TraeAutoCheckin {
			continue
		}
		lock := s.trae.instanceLock(rec.ID)
		lock.Lock()
		pool, err := s.loadTraePool(rec)
		type checkinTarget struct {
			key string
			uid string
		}
		var targets []checkinTarget
		if err == nil {
			for _, acct := range pool.Accounts {
				if acct.LastCheckinDate == today {
					continue
				}
				targets = append(targets, checkinTarget{key: acct.AccountKey(), uid: acct.UID})
			}
		}
		lock.Unlock()
		if err != nil || len(targets) == 0 {
			continue
		}
		anyUpdated := false
		var settlements []traeCheckinSettle
		for _, target := range targets {
			if parent.Err() != nil {
				return
			}
			auth, err := s.ensureFreshAccount(parent, rec, target.key)
			if err != nil {
				s.log.Warn("Trae CN daily check-in refresh failed", "instance", rec.Name, "uid", target.uid, "err", err)
				continue
			}
			ctx, cancel, err := s.traeContext(parent, rec, 25*time.Second)
			if err != nil {
				continue
			}
			res, err := s.traeClientFor(rec).Checkin(ctx, auth)
			cancel()
			if err != nil {
				s.log.Warn("Trae CN daily check-in failed", "instance", rec.Name, "uid", auth.UID, "err", err)
				continue
			}
			if res.Outcome == "claimed" || res.Outcome == "done" || res.Outcome == "ineligible" {
				settlements = append(settlements, traeCheckinSettle{
					key:     auth.AccountKey(),
					date:    today,
					outcome: res.Outcome,
					credit:  res.Credit,
				})
				anyUpdated = true
			}
		}
		if anyUpdated {
			lock := s.trae.instanceLock(rec.ID)
			lock.Lock()
			pool, err := s.loadTraePool(rec)
			if err == nil {
				for _, settle := range settlements {
					idx, ok := pool.Find(settle.key)
					if !ok {
						continue
					}
					pool.Accounts[idx].LastCheckinDate = settle.date
					pool.Accounts[idx].LastCheckinOutcome = settle.outcome
					pool.Accounts[idx].LastCheckinCredit = settle.credit
				}
				_ = s.saveTraePool(rec.ID, pool)
			}
			lock.Unlock()
			_ = s.store.SetInstanceTraeLastCheckinDate(rec.ID, time.Now())
		}
	}
}
