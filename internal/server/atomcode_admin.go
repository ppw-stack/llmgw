package server

import (
	"context"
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

	"github.com/pw/llmgw/internal/atomcode"
	"github.com/pw/llmgw/internal/netproxy"
	"github.com/pw/llmgw/internal/preset"
	"github.com/pw/llmgw/internal/store"
)

// atomCodeAccountView is the sanitized representation of one AtomCode account
// returned to the management console (tokens are never exposed).
type atomCodeAccountView struct {
	UID                string                  `json:"uid"`
	Email              string                  `json:"email,omitempty"`
	Name               string                  `json:"name,omitempty"`
	AccountID          string                  `json:"account_id,omitempty"`
	Source             string                  `json:"source,omitempty"`
	Status             string                  `json:"status"`
	ExpiresAt          int64                   `json:"expires_at,omitempty"`
	ProxyURL           string                  `json:"proxy_url,omitempty"`
	LastError          string                  `json:"last_error,omitempty"`
	LastCheckinDate    string                  `json:"last_checkin_date,omitempty"`
	LastCheckinStatus  string                  `json:"last_checkin_status,omitempty"`
	LastCheckinMessage string                  `json:"last_checkin_message,omitempty"`
	Quota              *atomcode.QuotaSnapshot `json:"quota,omitempty"`
}

// atomCodeAuthView summarizes the multi-account pool and any pending browser
// OAuth session for an atomcode instance.
type atomCodeAuthView struct {
	Status     string                `json:"status"`
	LoginURL   string                `json:"login_url,omitempty"`
	LoginState string                `json:"login_state,omitempty"`
	Error      string                `json:"error,omitempty"`
	Accounts   []atomCodeAccountView `json:"accounts"`
}

type atomCodePendingLogin struct {
	LoginURL  string
	State     string
	StartedAt time.Time
	Cancel    context.CancelFunc
	Error     string
}

type atomCodeManager struct {
	mu         sync.Mutex
	pending    map[int64]*atomCodePendingLogin
	instMu     map[int64]*sync.Mutex
	transports map[string]*http.Transport
}

func newAtomCodeManager() *atomCodeManager {
	return &atomCodeManager{
		pending:    make(map[int64]*atomCodePendingLogin),
		instMu:     make(map[int64]*sync.Mutex),
		transports: make(map[string]*http.Transport),
	}
}

func (m *atomCodeManager) transportFor(proxyURL string) *http.Transport {
	key := strings.TrimSpace(proxyURL)
	m.mu.Lock()
	defer m.mu.Unlock()
	if tr, ok := m.transports[key]; ok {
		return tr
	}
	tr := netproxy.NewTransport()
	if key != "" {
		if pu, err := url.Parse(key); err == nil {
			tr.Proxy = http.ProxyURL(pu)
		}
	}
	m.transports[key] = tr
	return tr
}

func (m *atomCodeManager) lockInstance(id int64) *sync.Mutex {
	m.mu.Lock()
	defer m.mu.Unlock()
	mu, ok := m.instMu[id]
	if !ok {
		mu = &sync.Mutex{}
		m.instMu[id] = mu
	}
	return mu
}

func (m *atomCodeManager) getPending(id int64) *atomCodePendingLogin {
	m.mu.Lock()
	defer m.mu.Unlock()
	p := m.pending[id]
	if p == nil {
		return nil
	}
	cp := *p
	return &cp
}

func (m *atomCodeManager) setPending(id int64, p *atomCodePendingLogin) {
	m.mu.Lock()
	if old := m.pending[id]; old != nil && old.Cancel != nil {
		old.Cancel()
	}
	if p == nil {
		delete(m.pending, id)
	} else {
		m.pending[id] = p
	}
	m.mu.Unlock()
}

func (m *atomCodeManager) setPendingError(id int64, state, errMsg string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if p := m.pending[id]; p != nil && p.State == state {
		p.Error = errMsg
	}
}

func (m *atomCodeManager) clearPendingIfState(id int64, state string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if p := m.pending[id]; p != nil && p.State == state {
		delete(m.pending, id)
	}
}

func (s *Server) atomCodeClient(proxyURL string) *atomcode.Client {
	hc := s.atomCodeHTTP
	if hc == nil {
		tr := s.atomCode.transportFor(proxyURL)
		hc = &http.Client{
			Timeout:   20 * time.Second,
			Transport: tr,
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return http.ErrUseLastResponse
			},
		}
	}
	c := atomcode.NewClient(hc)
	if s.atomCodePlatformURL != "" {
		c.PlatformBaseURL = s.atomCodePlatformURL
	}
	if s.atomCodeCodingPlanURL != "" {
		c.CodingPlanAPIURL = s.atomCodeCodingPlanURL
	}
	return c
}

func (s *Server) loadAtomCodePool(rec store.InstanceRecord) (atomcode.AccountPool, error) {
	if rec.EncryptedAtomCodeAuth == "" {
		return atomcode.AccountPool{}, nil
	}
	plain, err := s.box.Decrypt(rec.EncryptedAtomCodeAuth)
	if err != nil {
		return atomcode.AccountPool{}, fmt.Errorf("decrypt atomcode auth: %w", err)
	}
	return atomcode.DecodePool([]byte(plain))
}

func (s *Server) saveAtomCodePool(id int64, pool atomcode.AccountPool) error {
	raw, err := atomcode.EncodePool(pool)
	if err != nil {
		return fmt.Errorf("encode atomcode pool: %w", err)
	}
	enc, err := s.box.Encrypt(string(raw))
	if err != nil {
		return fmt.Errorf("encrypt atomcode pool: %w", err)
	}
	if err := s.store.SetInstanceAtomCodeAuth(id, enc); err != nil {
		return err
	}
	return nil
}

func (s *Server) atomCodeAuthViewFor(rec store.InstanceRecord) *atomCodeAuthView {
	view := &atomCodeAuthView{
		Status:   "none",
		Accounts: []atomCodeAccountView{},
	}
	pool, err := s.loadAtomCodePool(rec)
	if err != nil {
		view.Status = "error"
		view.Error = err.Error()
		return view
	}
	active := 0
	for _, a := range pool.Accounts {
		st := a.Status
		if st == "" {
			st = "active"
		}
		if st == "active" {
			active++
		}
		view.Accounts = append(view.Accounts, atomCodeAccountView{
			UID:                a.UID,
			Email:              a.Email,
			Name:               a.Name,
			AccountID:          a.AccountID,
			Source:             a.Source,
			Status:             st,
			ExpiresAt:          a.ExpiresAt,
			ProxyURL:           redactProxyURL(a.ProxyURL),
			LastError:          a.LastError,
			LastCheckinDate:    a.LastCheckinDate,
			LastCheckinStatus:  a.LastCheckinStatus,
			LastCheckinMessage: a.LastCheckinMessage,
			Quota:              a.LastQuota,
		})
	}
	sort.Slice(view.Accounts, func(i, j int) bool {
		return view.Accounts[i].UID < view.Accounts[j].UID
	})
	if active > 0 {
		view.Status = "ready"
	} else if len(pool.Accounts) > 0 {
		view.Status = "expired"
	}
	if p := s.atomCode.getPending(rec.ID); p != nil {
		view.Status = "pending"
		view.LoginURL = p.LoginURL
		view.LoginState = p.State
		if p.Error != "" {
			view.Error = p.Error
		}
	}
	return view
}

func redactProxyURL(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return ""
	}
	u, err := url.Parse(trimmed)
	if err != nil {
		return trimmed
	}
	if u.User != nil {
		u.User = url.User("***")
	}
	return u.String()
}

func (s *Server) adminAtomCode(w http.ResponseWriter, r *http.Request, _ *adminIdentity, instanceID int64, action string) {
	rec, err := s.store.GetInstanceRecord(instanceID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeAdminError(w, http.StatusNotFound, "instance not found")
			return
		}
		writeAdminError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if rec.Preset != "atomcode" {
		writeAdminError(w, http.StatusBadRequest, "instance is not an atomcode preset")
		return
	}
	switch action {
	case "auth":
		if r.Method != http.MethodGet {
			writeAdminError(w, http.StatusMethodNotAllowed, "method not allowed")
			return
		}
		writeJSON(w, http.StatusOK, s.atomCodeAuthViewFor(*rec))
	case "login":
		if r.Method != http.MethodPost {
			writeAdminError(w, http.StatusMethodNotAllowed, "method not allowed")
			return
		}
		s.adminAtomCodeLogin(w, r, *rec)
	case "login/cancel":
		if r.Method != http.MethodPost {
			writeAdminError(w, http.StatusMethodNotAllowed, "method not allowed")
			return
		}
		s.atomCode.setPending(rec.ID, nil)
		writeJSON(w, http.StatusOK, s.atomCodeAuthViewFor(*rec))
	case "checkin":
		if r.Method != http.MethodPost {
			writeAdminError(w, http.StatusMethodNotAllowed, "method not allowed")
			return
		}
		s.adminAtomCodeCheckin(w, r, *rec)
	case "refresh":
		if r.Method != http.MethodPost {
			writeAdminError(w, http.StatusMethodNotAllowed, "method not allowed")
			return
		}
		s.adminAtomCodeRefresh(w, r, *rec)
	case "accounts/delete":
		if r.Method != http.MethodPost {
			writeAdminError(w, http.StatusMethodNotAllowed, "method not allowed")
			return
		}
		s.adminAtomCodeDeleteAccount(w, r, *rec)
	case "accounts/proxy":
		if r.Method != http.MethodPost {
			writeAdminError(w, http.StatusMethodNotAllowed, "method not allowed")
			return
		}
		s.adminAtomCodeUpdateProxy(w, r, *rec)
	default:
		writeAdminError(w, http.StatusNotFound, "unknown atomcode action")
	}
}

func (s *Server) adminAtomCodeLogin(w http.ResponseWriter, r *http.Request, rec store.InstanceRecord) {
	var body struct {
		ProxyURL string `json:"proxy_url"`
	}
	if r.Body != nil {
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096)).Decode(&body); err != nil && !errors.Is(err, io.EOF) {
			writeAdminError(w, http.StatusBadRequest, "invalid request body: "+err.Error())
			return
		}
	}
	proxyURL := strings.TrimSpace(body.ProxyURL)
	if proxyURL != "" {
		if err := validateAtomCodeProxy(proxyURL); err != nil {
			writeAdminError(w, http.StatusBadRequest, err.Error())
			return
		}
	}

	client := s.atomCodeClient(proxyURL)
	ctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
	defer cancel()
	sess, err := client.StartLogin(ctx)
	if err != nil {
		writeAdminError(w, http.StatusBadGateway, "start atomcode login: "+err.Error())
		return
	}

	parentCtx := s.shutdownCtx
	if parentCtx == nil {
		parentCtx = context.Background()
	}
	pollCtx, pollCancel := context.WithTimeout(parentCtx, 9*time.Minute)
	s.atomCode.setPending(rec.ID, &atomCodePendingLogin{
		LoginURL:  sess.LoginURL,
		State:     sess.State,
		StartedAt: time.Now(),
		Cancel:    pollCancel,
	})
	go s.pollAtomCodeLogin(pollCtx, rec.ID, sess.State, proxyURL)

	writeJSON(w, http.StatusOK, s.atomCodeAuthViewFor(rec))
}

func (s *Server) pollAtomCodeLogin(ctx context.Context, instanceID int64, state, proxyURL string) {
	defer s.atomCode.clearPendingIfState(instanceID, state)
	client := s.atomCodeClient(proxyURL)
	ticker := time.NewTicker(2500 * time.Millisecond)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			checkCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
			valid, err := client.CheckLogin(checkCtx, state)
			cancel()
			if err != nil {
				s.log.Warn("atomcode login check failed", "instance_id", instanceID, "err", err)
				continue
			}
			if !valid {
				continue
			}
			tokCtx, tokCancel := context.WithTimeout(ctx, 15*time.Second)
			tok, err := client.TokenFor(tokCtx, state)
			tokCancel()
			if err != nil {
				s.log.Warn("atomcode token exchange failed", "instance_id", instanceID, "err", err)
				s.atomCode.setPendingError(instanceID, state, err.Error())
				return
			}
			expiresAt := time.Now().Add(7 * 24 * time.Hour).Unix()
			if tok.ExpiresIn > 0 {
				expiresAt = time.Now().Unix() + tok.ExpiresIn
			}
			uid := tok.User.IDString()
			accountID := tok.User.Email
			if accountID == "" {
				accountID = tok.User.Username
			}
			if accountID == "" {
				accountID = uid
			}
			name := tok.User.Name
			if name == "" {
				name = tok.User.Username
			}
			acct := atomcode.Account{
				UID:          uid,
				AccessToken:  tok.AccessToken,
				RefreshToken: tok.RefreshToken,
				ExpiresAt:    expiresAt,
				Email:        tok.User.Email,
				Name:         name,
				AccountID:    accountID,
				Source:       "atomcode-browser",
				ProxyURL:     proxyURL,
				Status:       "active",
			}

			mu := s.atomCode.lockInstance(instanceID)
			mu.Lock()
			rec, err := s.store.GetInstanceRecord(instanceID)
			if err != nil {
				s.log.Error("get instance record after atomcode login", "instance_id", instanceID, "uid", uid, "err", err)
			} else {
				pool, pErr := s.loadAtomCodePool(*rec)
				if pErr != nil {
					s.log.Error("load atomcode pool after login", "instance_id", instanceID, "uid", uid, "err", pErr)
				} else {
					pool.Upsert(acct)
					if sErr := s.saveAtomCodePool(instanceID, pool); sErr != nil {
						s.log.Error("save atomcode pool after login", "instance_id", instanceID, "uid", uid, "err", sErr)
					} else if err := s.reloadTopology(); err != nil {
						s.log.Warn("reload topology after atomcode login", "instance_id", instanceID, "uid", uid, "err", err)
					}
				}
			}
			mu.Unlock()

			// Best-effort initial CodingPlan claim & quota snapshot.
			go func() {
				claimCtx, claimCancel := context.WithTimeout(ctx, 25*time.Second)
				defer claimCancel()
				if _, cErr := client.ClaimCodingPlan(claimCtx, tok.AccessToken); cErr != nil {
					s.log.Warn("atomcode initial claim failed", "instance_id", instanceID, "uid", uid, "err", cErr)
				}
				if status, sErr := client.FetchStatus(claimCtx, tok.AccessToken); sErr == nil {
					snap := atomcode.QuotaFromStatus(status, time.Now())
					s.updateAtomCodeQuotaSnapshot(instanceID, uid, &snap)
				}
			}()
			return
		}
	}
}

func (s *Server) updateAtomCodeQuotaSnapshot(instanceID int64, uid string, snap *atomcode.QuotaSnapshot) {
	mu := s.atomCode.lockInstance(instanceID)
	mu.Lock()
	defer mu.Unlock()
	rec, err := s.store.GetInstanceRecord(instanceID)
	if err != nil {
		return
	}
	pool, err := s.loadAtomCodePool(*rec)
	if err != nil {
		return
	}
	if acct := pool.Find(uid); acct != nil {
		acct.LastQuota = snap
		if err := s.saveAtomCodePool(instanceID, pool); err != nil {
			s.log.Warn("save atomcode pool after quota snapshot", "instance_id", instanceID, "uid", uid, "err", err)
		}
	}
}

func (s *Server) adminAtomCodeCheckin(w http.ResponseWriter, r *http.Request, rec store.InstanceRecord) {
	var body struct {
		UID string `json:"uid"`
	}
	if r.Body != nil {
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096)).Decode(&body); err != nil && !errors.Is(err, io.EOF) {
			writeAdminError(w, http.StatusBadRequest, "invalid request body: "+err.Error())
			return
		}
	}
	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()
	results, err := s.runAtomCodeCheckin(ctx, rec.ID, strings.TrimSpace(body.UID))
	if err != nil {
		writeAdminError(w, http.StatusInternalServerError, err.Error())
		return
	}
	latest, err := s.store.GetInstanceRecord(rec.ID)
	if err != nil {
		writeAdminError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"results": results,
		"auth":    s.atomCodeAuthViewFor(*latest),
	})
}

type atomCodeCheckinResult struct {
	UID     string `json:"uid"`
	Claimed bool   `json:"claimed"`
	Status  string `json:"status"`
	Message string `json:"message,omitempty"`
}

func (s *Server) runAtomCodeCheckin(ctx context.Context, instanceID int64, targetUID string) ([]atomCodeCheckinResult, error) {
	type candidate struct {
		uid         string
		accessToken string
		proxyURL    string
	}
	type outcome struct {
		result  atomCodeCheckinResult
		expired bool
		snap    *atomcode.QuotaSnapshot
	}

	mu := s.atomCode.lockInstance(instanceID)
	mu.Lock()
	rec, err := s.store.GetInstanceRecord(instanceID)
	if err != nil {
		mu.Unlock()
		return nil, fmt.Errorf("get instance record: %w", err)
	}
	pool, err := s.loadAtomCodePool(*rec)
	if err != nil {
		mu.Unlock()
		return nil, fmt.Errorf("load atomcode pool: %w", err)
	}
	var candidates []candidate
	for _, acct := range pool.Accounts {
		if targetUID != "" && acct.UID != targetUID {
			continue
		}
		if acct.AccessToken == "" || acct.Status == "expired" {
			continue
		}
		candidates = append(candidates, candidate{
			uid:         acct.UID,
			accessToken: acct.AccessToken,
			proxyURL:    acct.ProxyURL,
		})
	}
	mu.Unlock()

	if len(candidates) == 0 {
		return nil, nil
	}

	today := time.Now().In(time.FixedZone("Asia/Shanghai", 8*3600)).Format("2006-01-02")
	outcomes := make([]outcome, 0, len(candidates))
	for _, cand := range candidates {
		client := s.atomCodeClient(cand.proxyURL)
		res, err := client.ClaimCodingPlan(ctx, cand.accessToken)
		if err != nil {
			var he *atomcode.HTTPError
			expired := errors.As(err, &he) && he.Expired
			outcomes = append(outcomes, outcome{
				expired: expired,
				result: atomCodeCheckinResult{
					UID:     cand.uid,
					Claimed: false,
					Status:  "failed",
					Message: err.Error(),
				},
			})
			continue
		}
		if res.Claimed {
			st := "claimed"
			if res.Duplicate {
				st = "already_claimed"
			}
			msg := res.PlanName
			if msg == "" {
				msg = res.Message
			}
			var snap *atomcode.QuotaSnapshot
			if status, sErr := client.FetchStatus(ctx, cand.accessToken); sErr == nil {
				sVal := atomcode.QuotaFromStatus(status, time.Now())
				snap = &sVal
			} else {
				s.log.Warn("atomcode fetch status after checkin failed",
					"request_id", requestIDFromContext(ctx),
					"ctx_err", ctx.Err(),
					"instance_id", instanceID,
					"uid", cand.uid,
					"err", sErr,
				)
			}
			outcomes = append(outcomes, outcome{
				snap: snap,
				result: atomCodeCheckinResult{
					UID:     cand.uid,
					Claimed: true,
					Status:  st,
					Message: msg,
				},
			})
		} else {
			outcomes = append(outcomes, outcome{
				result: atomCodeCheckinResult{
					UID:     cand.uid,
					Claimed: false,
					Status:  "failed",
					Message: res.Message,
				},
			})
		}
	}

	mu.Lock()
	defer mu.Unlock()
	rec, err = s.store.GetInstanceRecord(instanceID)
	if err != nil {
		return nil, fmt.Errorf("reload instance record after checkin: %w", err)
	}
	pool, err = s.loadAtomCodePool(*rec)
	if err != nil {
		return nil, fmt.Errorf("reload atomcode pool after checkin: %w", err)
	}
	results := make([]atomCodeCheckinResult, 0, len(outcomes))
	changed := false
	for _, out := range outcomes {
		results = append(results, out.result)
		acct := pool.Find(out.result.UID)
		if acct == nil {
			continue
		}
		changed = true
		acct.LastCheckinDate = today
		acct.LastCheckinStatus = out.result.Status
		acct.LastCheckinMessage = out.result.Message
		if out.result.Claimed {
			acct.Status = "active"
			acct.LastError = ""
			if out.snap != nil {
				acct.LastQuota = out.snap
			}
		} else if out.expired {
			acct.Status = "expired"
		}
	}
	if changed {
		if err := s.saveAtomCodePool(instanceID, pool); err != nil {
			return nil, fmt.Errorf("save atomcode pool after checkin: %w", err)
		}
	}
	return results, nil
}

type atomCodeAccountRequest struct {
	UID      string `json:"uid"`
	ProxyURL string `json:"proxy_url"`
}

func parseAtomCodeAccountRequest(w http.ResponseWriter, r *http.Request) (atomCodeAccountRequest, error) {
	var body atomCodeAccountRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096)).Decode(&body); err != nil {
		return atomCodeAccountRequest{}, errors.New("uid is required")
	}
	body.UID = strings.TrimSpace(body.UID)
	if body.UID == "" {
		return atomCodeAccountRequest{}, errors.New("uid is required")
	}
	body.ProxyURL = strings.TrimSpace(body.ProxyURL)
	return body, nil
}

func parseAtomCodeUID(w http.ResponseWriter, r *http.Request) (string, error) {
	req, err := parseAtomCodeAccountRequest(w, r)
	if err != nil {
		return "", err
	}
	return req.UID, nil
}

const (
	// atomCodeRefreshLead is how far before expiry background refresh renews tokens.
	atomCodeRefreshLead = 10 * time.Minute
	// atomCodeDefaultTokenTTL bounds refresh frequency when the upstream token
	// response omits expires_in.
	atomCodeDefaultTokenTTL = 1 * time.Hour
)

func atomCodeNeedsRefresh(acct atomcode.Account, now time.Time) bool {
	if acct.RefreshToken == "" || acct.Status == "expired" {
		return false
	}
	if acct.ExpiresAt > 0 {
		return now.Add(atomCodeRefreshLead).Unix() >= acct.ExpiresAt
	}
	return true
}

func (s *Server) adminAtomCodeRefresh(w http.ResponseWriter, r *http.Request, rec store.InstanceRecord) {
	uid, err := parseAtomCodeUID(w, r)
	if err != nil {
		writeAdminError(w, http.StatusBadRequest, err.Error())
		return
	}
	logAttrs := []any{"method", r.Method, "path", r.URL.Path, "request_id", requestID(r)}
	statusCode, err := s.refreshAtomCodeAccount(r.Context(), rec.ID, uid, true, logAttrs...)
	if err != nil {
		writeAdminError(w, statusCode, err.Error())
		return
	}
	updated, err := s.store.GetInstanceRecord(rec.ID)
	if err != nil {
		writeAdminError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, s.atomCodeAuthViewFor(*updated))
}

// refreshAtomCodeAccount renews one AtomCode account's access/refresh tokens
// while releasing the per-instance lock across upstream network calls.
// When force is false it skips accounts that are not yet close to expiry.
func (s *Server) refreshAtomCodeAccount(parent context.Context, instanceID int64, uid string, force bool, logAttrs ...any) (int, error) {
	mu := s.atomCode.lockInstance(instanceID)
	mu.Lock()
	latest, err := s.store.GetInstanceRecord(instanceID)
	if err != nil {
		mu.Unlock()
		return http.StatusInternalServerError, fmt.Errorf("get instance record: %w", err)
	}
	pool, err := s.loadAtomCodePool(*latest)
	if err != nil {
		mu.Unlock()
		return http.StatusInternalServerError, fmt.Errorf("load atomcode pool: %w", err)
	}
	acct := pool.Find(uid)
	if acct == nil {
		mu.Unlock()
		return http.StatusNotFound, errors.New("account not found")
	}
	if !force && !atomCodeNeedsRefresh(*acct, time.Now()) {
		mu.Unlock()
		return http.StatusOK, nil
	}
	refreshToken := acct.RefreshToken
	proxyURL := acct.ProxyURL
	mu.Unlock()

	client := s.atomCodeClient(proxyURL)
	ctx, cancel := context.WithTimeout(parent, 15*time.Second)
	defer cancel()
	tok, refreshErr := client.RefreshTokens(ctx, refreshToken)
	var snap *atomcode.QuotaSnapshot
	if refreshErr == nil {
		if status, sErr := client.FetchStatus(ctx, tok.AccessToken); sErr == nil {
			q := atomcode.QuotaFromStatus(status, time.Now())
			snap = &q
		} else {
			attrs := append([]any{"instance_id", instanceID, "uid", uid, "err", sErr}, logAttrs...)
			s.log.Warn("fetch atomcode status after refresh failed", attrs...)
		}
	}

	mu.Lock()
	latest, err = s.store.GetInstanceRecord(instanceID)
	if err != nil {
		mu.Unlock()
		return http.StatusInternalServerError, fmt.Errorf("get instance record: %w", err)
	}
	pool, err = s.loadAtomCodePool(*latest)
	if err != nil {
		mu.Unlock()
		return http.StatusInternalServerError, fmt.Errorf("load atomcode pool: %w", err)
	}
	acct = pool.Find(uid)
	if acct == nil {
		mu.Unlock()
		return http.StatusNotFound, errors.New("account not found")
	}
	if refreshErr != nil {
		var he *atomcode.HTTPError
		if errors.Is(refreshErr, atomcode.ErrAuthExpired) || (errors.As(refreshErr, &he) && he.Expired) {
			acct.Status = "expired"
		}
		acct.LastError = refreshErr.Error()
		if sErr := s.saveAtomCodePool(instanceID, pool); sErr != nil {
			attrs := append([]any{"instance_id", instanceID, "uid", uid, "err", sErr}, logAttrs...)
			s.log.Warn("save atomcode pool after failed refresh", attrs...)
		}
		mu.Unlock()
		return http.StatusBadGateway, fmt.Errorf("refresh atomcode token: %w", refreshErr)
	}
	acct.AccessToken = tok.AccessToken
	acct.RefreshToken = tok.RefreshToken
	if tok.ExpiresIn > 0 {
		acct.ExpiresAt = time.Now().Add(time.Duration(tok.ExpiresIn) * time.Second).Unix()
	} else {
		acct.ExpiresAt = time.Now().Add(atomCodeDefaultTokenTTL).Unix()
	}
	acct.Status = "active"
	acct.LastError = ""
	if snap != nil {
		acct.LastQuota = snap
	}
	if err := s.saveAtomCodePool(instanceID, pool); err != nil {
		mu.Unlock()
		return http.StatusInternalServerError, fmt.Errorf("save atomcode pool: %w", err)
	}
	mu.Unlock()

	if err := s.reloadTopology(); err != nil {
		attrs := append([]any{"instance_id", instanceID, "uid", uid, "err", err}, logAttrs...)
		s.log.Warn("reload topology after atomcode refresh", attrs...)
	}
	return http.StatusOK, nil
}

func (s *Server) refreshAtomCodeOnce(parent context.Context) {
	records, err := s.store.ListInstanceRecords()
	if err != nil {
		s.log.Warn("background AtomCode refresh: list instances failed", "err", err)
		return
	}
	now := time.Now()
	for _, rec := range records {
		if parent.Err() != nil {
			return
		}
		if rec.Preset != "atomcode" || rec.EncryptedAtomCodeAuth == "" {
			continue
		}
		pool, err := s.loadAtomCodePool(rec)
		if err != nil {
			s.log.Warn("background AtomCode refresh: load pool failed", "instance", rec.Name, "err", err)
			continue
		}
		for _, acct := range pool.Accounts {
			if parent.Err() != nil {
				return
			}
			if !atomCodeNeedsRefresh(acct, now) {
				continue
			}
			if _, rErr := s.refreshAtomCodeAccount(parent, rec.ID, acct.UID, false); rErr != nil {
				s.log.Warn("background AtomCode token refresh failed", "instance", rec.Name, "uid", acct.UID, "err", rErr)
			}
		}
	}
}

func (s *Server) adminAtomCodeDeleteAccount(w http.ResponseWriter, r *http.Request, rec store.InstanceRecord) {
	uid, err := parseAtomCodeUID(w, r)
	if err != nil {
		writeAdminError(w, http.StatusBadRequest, err.Error())
		return
	}
	mu := s.atomCode.lockInstance(rec.ID)
	mu.Lock()
	defer mu.Unlock()
	latest, err := s.store.GetInstanceRecord(rec.ID)
	if err != nil {
		writeAdminError(w, http.StatusInternalServerError, err.Error())
		return
	}
	pool, err := s.loadAtomCodePool(*latest)
	if err != nil {
		writeAdminError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if !pool.Remove(uid) {
		writeAdminError(w, http.StatusNotFound, "account not found")
		return
	}
	if err := s.saveAtomCodePool(rec.ID, pool); err != nil {
		writeAdminError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if err := s.reloadTopology(); err != nil {
		s.log.Warn("reload topology after atomcode account delete", "instance_id", rec.ID, "uid", uid, "method", r.Method, "path", r.URL.Path, "err", err)
	}
	updated, err := s.store.GetInstanceRecord(rec.ID)
	if err != nil {
		writeAdminError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, s.atomCodeAuthViewFor(*updated))
}

func (s *Server) adminAtomCodeUpdateProxy(w http.ResponseWriter, r *http.Request, rec store.InstanceRecord) {
	reqBody, err := parseAtomCodeAccountRequest(w, r)
	if err != nil {
		writeAdminError(w, http.StatusBadRequest, err.Error())
		return
	}
	proxyURL := reqBody.ProxyURL
	if proxyURL != "" {
		if err := validateAtomCodeProxy(proxyURL); err != nil {
			writeAdminError(w, http.StatusBadRequest, err.Error())
			return
		}
	}
	mu := s.atomCode.lockInstance(rec.ID)
	mu.Lock()
	defer mu.Unlock()
	latest, err := s.store.GetInstanceRecord(rec.ID)
	if err != nil {
		writeAdminError(w, http.StatusInternalServerError, err.Error())
		return
	}
	pool, err := s.loadAtomCodePool(*latest)
	if err != nil {
		writeAdminError(w, http.StatusInternalServerError, err.Error())
		return
	}
	acct := pool.Find(reqBody.UID)
	if acct == nil {
		writeAdminError(w, http.StatusNotFound, "account not found")
		return
	}
	acct.ProxyURL = proxyURL
	if err := s.saveAtomCodePool(rec.ID, pool); err != nil {
		writeAdminError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if err := s.reloadTopology(); err != nil {
		s.log.Warn("reload topology after atomcode proxy update", "instance_id", rec.ID, "uid", reqBody.UID, "method", r.Method, "path", r.URL.Path, "err", err)
	}
	updated, err := s.store.GetInstanceRecord(rec.ID)
	if err != nil {
		writeAdminError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, s.atomCodeAuthViewFor(*updated))
}

func validateAtomCodeProxy(raw string) error {
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https" && u.Scheme != "socks5" && u.Scheme != "socks5h") || u.Host == "" {
		return errors.New("proxy_url must be a valid http(s)/socks5(h) URL")
	}
	return nil
}

func (s *Server) adminAtomCodePresetModels(w http.ResponseWriter, r *http.Request, existing *store.InstanceRecord, pr preset.Preset) {
	if existing == nil {
		writeJSON(w, http.StatusOK, map[string]any{"models": pr.Models, "source": "builtin"})
		return
	}
	pool, err := s.loadAtomCodePool(*existing)
	if err != nil {
		writeJSON(w, http.StatusOK, map[string]any{"models": pr.Models, "source": "builtin"})
		return
	}
	active := pool.ActiveAccounts()
	if len(active) == 0 {
		writeJSON(w, http.StatusOK, map[string]any{"models": pr.Models, "source": "builtin"})
		return
	}
	acct := active[0]
	client := s.atomCodeClient(acct.ProxyURL)
	ctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
	defer cancel()
	status, err := client.FetchStatus(ctx, acct.AccessToken)
	if err != nil {
		writeJSON(w, http.StatusOK, map[string]any{"models": pr.Models, "source": "builtin"})
		return
	}
	tier := ""
	if plan := atomcode.PlanOf(status); plan != nil {
		tier, _ = plan["plan_name"].(string)
	}
	rows, err := client.FetchModels(ctx, acct.AccessToken, atomcode.PlanTier(tier))
	if err != nil || len(rows) == 0 {
		writeJSON(w, http.StatusOK, map[string]any{"models": pr.Models, "source": "builtin"})
		return
	}
	models := make([]string, 0, len(rows))
	for _, row := range rows {
		models = append(models, row.ID)
	}
	writeJSON(w, http.StatusOK, map[string]any{"models": models, "source": "live"})
}

func (s *Server) testAtomCodeInstance(r *http.Request, rec store.InstanceRecord) instanceTestResponse {
	parent := r.Context()
	baseURL := ""
	for _, ep := range rec.Endpoints {
		if ep.Protocol == "openai" && ep.BaseURL != "" {
			baseURL = ep.BaseURL
			break
		}
	}
	if baseURL == "" {
		if pr, ok := preset.Lookup(rec.Preset); ok {
			baseURL = strings.TrimRight(pr.OpenAIBaseURL, "/")
		}
	}
	res := endpointTestResult{
		Protocol: "openai",
		BaseURL:  baseURL,
	}
	pool, err := s.loadAtomCodePool(rec)
	if err != nil {
		res.Status = "error"
		res.Message = fmt.Sprintf("读取 AtomCode 账号池失败：%v", err)
		return instanceTestResponse{OK: false, Endpoints: []endpointTestResult{res}}
	}
	active := pool.ActiveAccounts()
	if len(active) == 0 {
		res.Status = "auth_error"
		res.Message = "暂无可用 AtomCode 登录账号，请先在「管理账号」中登录"
		return instanceTestResponse{OK: false, Endpoints: []endpointTestResult{res}}
	}
	acct := active[0]
	client := s.atomCodeClient(acct.ProxyURL)
	ctx, cancel := context.WithTimeout(parent, instanceTestTimeout)
	defer cancel()

	start := time.Now()
	status, err := client.FetchStatus(ctx, acct.AccessToken)
	res.LatencyMS = time.Since(start).Milliseconds()
	if err != nil {
		var he *atomcode.HTTPError
		if errors.As(err, &he) {
			res.HTTPStatus = he.Status
			if he.Expired || he.Status == http.StatusUnauthorized || he.Status == http.StatusForbidden {
				res.Status = "auth_error"
				res.Message = fmt.Sprintf("账号凭证已失效（HTTP %d），请刷新或重新登录 AtomCode 账号", he.Status)
				return instanceTestResponse{OK: false, Endpoints: []endpointTestResult{res}}
			}
			res.Status = "error"
			res.Message = fmt.Sprintf("上游返回 HTTP %d", he.Status)
			return instanceTestResponse{OK: false, Endpoints: []endpointTestResult{res}}
		}
		res.Status = "error"
		res.Message = err.Error()
		return instanceTestResponse{OK: false, Endpoints: []endpointTestResult{res}}
	}

	res.OK = true
	res.Status = "ok"
	res.HTTPStatus = http.StatusOK
	tier := ""
	if plan := atomcode.PlanOf(status); plan != nil {
		tier, _ = plan["plan_name"].(string)
	}
	if rows, mErr := client.FetchModels(ctx, acct.AccessToken, atomcode.PlanTier(tier)); mErr != nil {
		s.log.Warn("fetch atomcode models failed",
			"request_id", requestID(r),
			"method", r.Method,
			"path", r.URL.Path,
			"instance_id", rec.ID,
			"ctx_err", ctx.Err(),
			"err", mErr)
		res.Message = fmt.Sprintf("连接正常（使用账号 %s）", atomCodeAccountLabel(acct))
	} else if len(rows) > 0 {
		res.ModelCount = len(rows)
		res.Message = fmt.Sprintf("连接正常（使用账号 %s，返回 %d 个模型）", atomCodeAccountLabel(acct), len(rows))
	} else {
		res.Message = fmt.Sprintf("连接正常（使用账号 %s）", atomCodeAccountLabel(acct))
	}
	return instanceTestResponse{OK: true, Endpoints: []endpointTestResult{res}}
}

func atomCodeAccountLabel(acct atomcode.Account) string {
	if s := strings.TrimSpace(acct.Email); s != "" {
		return s
	}
	if s := strings.TrimSpace(acct.Name); s != "" {
		return s
	}
	return acct.UID
}

func (s *Server) checkinAtomCodeOnce(parent context.Context) {
	records, err := s.store.ListInstanceRecords()
	if err != nil {
		s.log.Warn("list instances for atomcode auto checkin", "err", err)
		return
	}
	now := time.Now().In(time.FixedZone("Asia/Shanghai", 8*3600))
	today := now.Format("2006-01-02")
	for _, rec := range records {
		if rec.Preset != "atomcode" || !rec.AtomCodeAutoCheckin || rec.EncryptedAtomCodeAuth == "" {
			continue
		}
		if miniMaxCodeCheckinDay(rec.AtomCodeLastCheckinDate) == today {
			continue
		}
		ctx, cancel := context.WithTimeout(parent, 30*time.Second)
		results, err := s.runAtomCodeCheckin(ctx, rec.ID, "")
		cancel()
		if err != nil {
			s.log.Warn("atomcode auto checkin failed", "instance", rec.Name, "err", err)
			continue
		}
		allSettled := len(results) > 0
		for _, res := range results {
			if !res.Claimed && res.Status == "failed" {
				allSettled = false
			}
		}
		if allSettled {
			if err := s.store.SetInstanceAtomCodeLastCheckinDate(rec.ID, now); err != nil {
				s.log.Warn("record atomcode last checkin date", "instance", rec.Name, "err", err)
			}
		}
	}
}
