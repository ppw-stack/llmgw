package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/pw/llmgw/internal/autoclaw"
	"github.com/pw/llmgw/internal/config"
	"github.com/pw/llmgw/internal/discovery"
	"github.com/pw/llmgw/internal/netproxy"
	"github.com/pw/llmgw/internal/preset"
	"github.com/pw/llmgw/internal/store"
)

const (
	autoClawSMSSessionTTL = 5 * time.Minute
	autoClawRequestLimit  = 20 * time.Second
)

type autoClawPendingSMS struct {
	instanceID int64
	phone      string
	deviceID   string
	proxyURL   string
	expiresAt  time.Time
}

type autoClawManager struct {
	mu      sync.Mutex
	pending map[string]autoClawPendingSMS
	locks   map[int64]*sync.Mutex
}

func newAutoClawManager() *autoClawManager {
	return &autoClawManager{
		pending: make(map[string]autoClawPendingSMS),
		locks:   make(map[int64]*sync.Mutex),
	}
}

func (m *autoClawManager) instanceLock(instanceID int64) *sync.Mutex {
	m.mu.Lock()
	defer m.mu.Unlock()
	l, ok := m.locks[instanceID]
	if !ok {
		l = &sync.Mutex{}
		m.locks[instanceID] = l
	}
	return l
}

func (m *autoClawManager) put(challengeID string, p autoClawPendingSMS) {
	m.mu.Lock()
	defer m.mu.Unlock()
	now := time.Now()
	for k, v := range m.pending {
		if now.After(v.expiresAt) {
			delete(m.pending, k)
		}
	}
	m.pending[challengeID] = p
}

func (m *autoClawManager) take(instanceID int64, challengeID string) (autoClawPendingSMS, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	p, ok := m.pending[challengeID]
	if !ok || p.instanceID != instanceID || time.Now().After(p.expiresAt) {
		delete(m.pending, challengeID)
		return autoClawPendingSMS{}, false
	}
	delete(m.pending, challengeID)
	return p, true
}

// autoClawAccountView is the redacted console view of one AutoClaw CN account.
type autoClawAccountView struct {
	UID                string                   `json:"uid"`
	DisplayName        string                   `json:"display_name,omitempty"`
	PhoneMask          string                   `json:"phone_mask,omitempty"`
	SignedInAt         string                   `json:"signed_in_at,omitempty"`
	ExpiresAt          string                   `json:"expires_at,omitempty"`
	HasRefreshToken    bool                     `json:"has_refresh_token"`
	ProxyURL           string                   `json:"proxy_url,omitempty"`
	ProxyHasAuth       bool                     `json:"proxy_has_auth,omitempty"`
	SessionDead        bool                     `json:"session_dead,omitempty"`
	DeadReason         string                   `json:"dead_reason,omitempty"`
	Wallets            *autoclaw.WalletSnapshot `json:"wallets,omitempty"`
	LastCheckinDate    string                   `json:"last_checkin_date,omitempty"`
	LastCheckinOutcome string                   `json:"last_checkin_outcome,omitempty"`
	LastCheckinMessage string                   `json:"last_checkin_message,omitempty"`
}

type autoClawAuthView struct {
	LoggedIn bool                  `json:"logged_in"`
	Accounts []autoClawAccountView `json:"accounts"`
}

func (s *Server) newAutoClawClient() *autoclaw.Client {
	c := &autoclaw.Client{
		HTTP:       s.autoclawHTTP,
		ResolveURL: s.autoclawResolveURL,
	}
	if c.HTTP == nil {
		c.HTTP = &http.Client{
			Timeout:   autoclaw.DefaultTimeout,
			Transport: netproxy.NewTransport(),
		}
	}
	return c
}

func autoClawProxyContext(ctx context.Context, rawProxy string) (context.Context, error) {
	p := strings.TrimSpace(rawProxy)
	if p == "" {
		return ctx, nil
	}
	u, err := url.Parse(p)
	if err != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https" && u.Scheme != "socks5" && u.Scheme != "socks5h") {
		return ctx, fmt.Errorf("invalid proxy URL")
	}
	return netproxy.WithURL(ctx, u), nil
}

func (s *Server) decryptAutoClawAccounts(rec store.InstanceRecord) ([]autoclaw.StoredAuth, error) {
	if strings.TrimSpace(rec.EncryptedAutoClawAuth) == "" {
		return []autoclaw.StoredAuth{}, nil
	}
	plain, err := s.box.Decrypt(rec.EncryptedAutoClawAuth)
	if err != nil {
		return nil, fmt.Errorf("decrypt autoclaw auth: %w", err)
	}
	return autoclaw.DecodeStoredAccounts([]byte(plain))
}

func (s *Server) saveAutoClawAccounts(rec store.InstanceRecord, accounts []autoclaw.StoredAuth) error {
	plain, err := autoclaw.EncodeStoredAccounts(accounts)
	if err != nil {
		return err
	}
	enc, err := s.box.Encrypt(string(plain))
	if err != nil {
		return fmt.Errorf("encrypt autoclaw auth: %w", err)
	}
	if err := s.store.SetInstanceAutoClawAuth(rec.ID, enc); err != nil {
		return fmt.Errorf("store autoclaw auth: %w", err)
	}
	if err := s.reloadTopology(); err != nil {
		return fmt.Errorf("reload topology after autoclaw auth update: %w", err)
	}
	s.quota.Invalidate(rec.ID)
	return nil
}

func (s *Server) autoClawAuthView(rec store.InstanceRecord) *autoClawAuthView {
	accounts, err := s.decryptAutoClawAccounts(rec)
	if err != nil {
		s.log.Error("decrypt autoclaw auth view", "instance", rec.Name, "err", err)
		return &autoClawAuthView{Accounts: []autoClawAccountView{}}
	}
	views := make([]autoClawAccountView, 0, len(accounts))
	loggedIn := false
	for _, a := range accounts {
		if autoclaw.BareToken(a.AccessToken) != "" && !a.SessionDead {
			loggedIn = true
		}
		redactedProxy, hasAuth := config.RedactProxyURL(a.ProxyURL)
		views = append(views, autoClawAccountView{
			UID:                a.AccountKey(),
			DisplayName:        a.Label(),
			PhoneMask:          a.PhoneMask,
			SignedInAt:         a.SignedInAt,
			ExpiresAt:          a.ExpiresAt,
			HasRefreshToken:    autoclaw.BareToken(a.RefreshToken) != "",
			ProxyURL:           redactedProxy,
			ProxyHasAuth:       hasAuth,
			SessionDead:        a.SessionDead,
			DeadReason:         a.DeadReason,
			Wallets:            a.Wallets,
			LastCheckinDate:    a.LastCheckinDate,
			LastCheckinOutcome: a.LastCheckinOutcome,
			LastCheckinMessage: a.LastCheckinMessage,
		})
	}
	return &autoClawAuthView{
		LoggedIn: loggedIn,
		Accounts: views,
	}
}

func (s *Server) adminAutoClaw(w http.ResponseWriter, r *http.Request, id *adminIdentity, instanceID int64, action string) {
	if r.Method != http.MethodPost {
		writeAdminError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	rec, err := s.findInstanceRecord(instanceID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeAdminError(w, http.StatusNotFound, "instance not found")
			return
		}
		writeAdminError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if rec.Preset != "autoclaw-cn" {
		writeAdminError(w, http.StatusBadRequest, "autoclaw operations are only available on autoclaw-cn preset instances")
		return
	}
	switch action {
	case "sms/send":
		s.adminAutoClawSMSSend(w, r, *rec)
	case "sms/verify":
		s.adminAutoClawSMSVerify(w, r, id, *rec)
	case "token":
		s.adminAutoClawTokenLogin(w, r, id, *rec)
	case "accounts/checkin":
		s.adminAutoClawCheckin(w, r, id, *rec)
	case "accounts/refresh":
		s.adminAutoClawRefresh(w, r, id, *rec)
	case "accounts/proxy":
		s.adminAutoClawProxy(w, r, id, *rec)
	case "accounts/delete":
		s.adminAutoClawDelete(w, r, id, *rec)
	default:
		writeAdminError(w, http.StatusNotFound, "unknown autoclaw action")
	}
}

func decodeAutoClawJSON(r *http.Request, dst any) error {
	dec := json.NewDecoder(io.LimitReader(r.Body, 1<<20))
	if err := dec.Decode(dst); err != nil {
		return fmt.Errorf("invalid JSON body: %w", err)
	}
	return nil
}

func (s *Server) adminAutoClawSMSSend(w http.ResponseWriter, r *http.Request, rec store.InstanceRecord) {
	var in struct {
		Phone    string `json:"phone"`
		ProxyURL string `json:"proxy_url"`
	}
	if err := decodeAutoClawJSON(r, &in); err != nil {
		writeAdminError(w, http.StatusBadRequest, err.Error())
		return
	}
	phone, ok := autoclaw.NormalizePhone(in.Phone)
	if !ok {
		writeAdminError(w, http.StatusBadRequest, "请输入 11 位中国大陆手机号（不带 +86）")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), autoClawRequestLimit)
	defer cancel()
	ctx, err := autoClawProxyContext(ctx, in.ProxyURL)
	if err != nil {
		writeAdminError(w, http.StatusBadRequest, "代理地址无效，仅支持 http/https/socks5")
		return
	}
	res, err := s.newAutoClawClient().SendSMSCode(ctx, phone)
	if err != nil {
		writeAdminError(w, http.StatusBadGateway, "发送验证码失败: "+err.Error())
		return
	}
	challengeID := autoclaw.RandomUUID()
	s.autoclaw.put(challengeID, autoClawPendingSMS{
		instanceID: rec.ID,
		phone:      phone,
		deviceID:   res.DeviceID,
		proxyURL:   strings.TrimSpace(in.ProxyURL),
		expiresAt:  time.Now().Add(autoClawSMSSessionTTL),
	})
	writeJSON(w, http.StatusOK, map[string]any{
		"challenge_id": challengeID,
		"phone_mask":   res.PhoneMask,
		"expires_in":   int(autoClawSMSSessionTTL.Seconds()),
	})
}

func (s *Server) adminAutoClawSMSVerify(w http.ResponseWriter, r *http.Request, id *adminIdentity, rec store.InstanceRecord) {
	var in struct {
		ChallengeID string `json:"challenge_id"`
		Code        string `json:"code"`
	}
	if err := decodeAutoClawJSON(r, &in); err != nil {
		writeAdminError(w, http.StatusBadRequest, err.Error())
		return
	}
	pending, ok := s.autoclaw.take(rec.ID, strings.TrimSpace(in.ChallengeID))
	if !ok {
		writeAdminError(w, http.StatusBadRequest, "验证码会话已过期或无效，请重新发送")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), autoClawRequestLimit)
	defer cancel()
	ctx, err := autoClawProxyContext(ctx, pending.proxyURL)
	if err != nil {
		writeAdminError(w, http.StatusBadRequest, "代理地址无效")
		return
	}
	client := s.newAutoClawClient()
	bundle, err := client.LoginSMSCode(ctx, pending.phone, pending.deviceID, in.Code)
	if err != nil {
		writeAdminError(w, http.StatusBadGateway, "登录失败: "+err.Error())
		return
	}
	phoneMask := autoclaw.MaskPhone(pending.phone)
	profile, _ := client.FetchUserProfile(ctx, bundle.AccessToken, pending.deviceID)
	displayName := profile.DisplayName(phoneMask)
	uid := bundle.UserID
	if uid == "" && profile != nil {
		uid = profile.UserID
	}
	if uid == "" {
		uid = phoneMask
	}
	wallets, _ := client.QueryWallets(ctx, bundle.AccessToken)
	if wallets != nil {
		if exp, expErr := client.QueryExpiring(ctx, bundle.AccessToken); expErr != nil {
			s.log.Warn("query autoclaw expiring points after sms login failed", "instance", rec.Name, "uid", uid, "err", expErr)
		} else if exp != nil && exp.Amount > 0 {
			wallets.ExpiringAt = exp.ExpiresAt.UTC().Format(time.RFC3339)
			wallets.ExpiringAmount = exp.Amount
		}
	}

	acct := autoclaw.StoredAuth{
		UID:          uid,
		DisplayName:  displayName,
		PhoneMask:    phoneMask,
		DeviceID:     pending.deviceID,
		AccessToken:  bundle.AccessToken,
		RefreshToken: bundle.RefreshToken,
		ExpiresAt:    bundle.ExpiresAt.UTC().Format(time.RFC3339),
		SignedInAt:   time.Now().UTC().Format(time.RFC3339),
		ProxyURL:     pending.proxyURL,
		Wallets:      wallets,
	}
	if err := s.upsertAutoClawAccount(rec.ID, acct); err != nil {
		s.log.Error("save autoclaw account after sms login", "request_id", requestID(r), "instance", rec.Name, "err", err)
		writeAdminError(w, http.StatusInternalServerError, "保存账号失败")
		return
	}
	s.audit(r, id.Username, "instance.autoclaw.login", rec.Name, "success")
	updated, err := s.findInstanceRecord(rec.ID)
	if err != nil {
		writeAdminError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, s.autoClawAuthView(*updated))
}

func (s *Server) adminAutoClawTokenLogin(w http.ResponseWriter, r *http.Request, id *adminIdentity, rec store.InstanceRecord) {
	var in struct {
		AccessToken  string `json:"access_token"`
		RefreshToken string `json:"refresh_token"`
		ProxyURL     string `json:"proxy_url"`
	}
	if err := decodeAutoClawJSON(r, &in); err != nil {
		writeAdminError(w, http.StatusBadRequest, err.Error())
		return
	}
	at := autoclaw.BareToken(in.AccessToken)
	if at == "" {
		writeAdminError(w, http.StatusBadRequest, "请输入有效的 access_token")
		return
	}
	rt := autoclaw.BareToken(in.RefreshToken)
	ctx, cancel := context.WithTimeout(r.Context(), autoClawRequestLimit)
	defer cancel()
	ctx, err := autoClawProxyContext(ctx, in.ProxyURL)
	if err != nil {
		writeAdminError(w, http.StatusBadRequest, "代理地址无效，仅支持 http/https/socks5")
		return
	}
	client := s.newAutoClawClient()
	if err := client.ProbeToken(ctx, at); err != nil {
		writeAdminError(w, http.StatusUnauthorized, "access_token 验证失败: "+err.Error())
		return
	}
	deviceID := autoclaw.JWTStringClaim(at, "device_id")
	if deviceID == "" {
		deviceID = autoclaw.NewDeviceID()
	}
	profile, _ := client.FetchUserProfile(ctx, at, deviceID)
	uid := autoclaw.JWTStringClaim(at, "user_id")
	if uid == "" {
		uid = autoclaw.JWTStringClaim(at, "sub")
	}
	if uid == "" && profile != nil {
		uid = profile.UserID
	}
	phoneMask := ""
	if profile != nil && profile.Phone != "" {
		phoneMask = profile.Phone
	}
	displayName := profile.DisplayName(uid)
	if displayName == "" {
		if len(at) >= 8 {
			displayName = "token-" + at[len(at)-8:]
		} else {
			displayName = "autoclaw-account"
		}
	}
	if uid == "" {
		uid = displayName
	}
	var expires time.Time
	if exp, ok := autoclaw.JWTExpiresAt(at); ok {
		expires = exp.Add(-autoclaw.ExpirySkew)
	} else {
		expires = time.Now().Add(autoclaw.FallbackExpiresIn - autoclaw.ExpirySkew)
	}
	wallets, _ := client.QueryWallets(ctx, at)
	if wallets != nil {
		if exp, expErr := client.QueryExpiring(ctx, at); expErr != nil {
			s.log.Warn("query autoclaw expiring points after token login failed", "instance", rec.Name, "uid", uid, "err", expErr)
		} else if exp != nil && exp.Amount > 0 {
			wallets.ExpiringAt = exp.ExpiresAt.UTC().Format(time.RFC3339)
			wallets.ExpiringAmount = exp.Amount
		}
	}

	acct := autoclaw.StoredAuth{
		UID:          uid,
		DisplayName:  displayName,
		PhoneMask:    phoneMask,
		DeviceID:     deviceID,
		AccessToken:  at,
		RefreshToken: rt,
		ExpiresAt:    expires.UTC().Format(time.RFC3339),
		SignedInAt:   time.Now().UTC().Format(time.RFC3339),
		ProxyURL:     strings.TrimSpace(in.ProxyURL),
		Wallets:      wallets,
	}
	if err := s.upsertAutoClawAccount(rec.ID, acct); err != nil {
		s.log.Error("save autoclaw account after token login", "request_id", requestID(r), "instance", rec.Name, "err", err)
		writeAdminError(w, http.StatusInternalServerError, "保存账号失败")
		return
	}
	s.audit(r, id.Username, "instance.autoclaw.token", rec.Name, "success")
	updated, err := s.findInstanceRecord(rec.ID)
	if err != nil {
		writeAdminError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, s.autoClawAuthView(*updated))
}

func (s *Server) upsertAutoClawAccount(instanceID int64, acct autoclaw.StoredAuth) error {
	mu := s.autoclaw.instanceLock(instanceID)
	mu.Lock()
	defer mu.Unlock()
	rec, err := s.findInstanceRecord(instanceID)
	if err != nil {
		return err
	}
	accounts, err := s.decryptAutoClawAccounts(*rec)
	if err != nil {
		return err
	}
	key := acct.AccountKey()
	replaced := false
	for i := range accounts {
		if accounts[i].AccountKey() == key {
			if acct.ProxyURL == "" && accounts[i].ProxyURL != "" {
				acct.ProxyURL = accounts[i].ProxyURL
			}
			accounts[i] = acct
			replaced = true
			break
		}
	}
	if !replaced {
		accounts = append(accounts, acct)
	}
	return s.saveAutoClawAccounts(*rec, accounts)
}

func (s *Server) adminAutoClawCheckin(w http.ResponseWriter, r *http.Request, id *adminIdentity, rec store.InstanceRecord) {
	var in struct {
		UID string `json:"uid"`
	}
	if err := decodeAutoClawJSON(r, &in); err != nil {
		writeAdminError(w, http.StatusBadRequest, err.Error())
		return
	}
	uid := strings.TrimSpace(in.UID)
	if uid == "" {
		writeAdminError(w, http.StatusBadRequest, "uid is required")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), autoClawRequestLimit)
	defer cancel()
	res, err := s.runAutoClawAccountCheckin(ctx, rec.ID, uid)
	if err != nil {
		writeAdminError(w, http.StatusBadGateway, err.Error())
		return
	}
	s.audit(r, id.Username, "instance.autoclaw.checkin", rec.Name, res.Outcome)
	updated, err := s.findInstanceRecord(rec.ID)
	if err != nil {
		writeAdminError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"result":        res,
		"autoclaw_auth": s.autoClawAuthView(*updated),
	})
}

func (s *Server) runAutoClawAccountCheckin(ctx context.Context, instanceID int64, uid string) (autoclaw.CheckinResult, error) {
	mu := s.autoclaw.instanceLock(instanceID)
	mu.Lock()
	defer mu.Unlock()
	rec, err := s.findInstanceRecord(instanceID)
	if err != nil {
		return autoclaw.CheckinResult{}, err
	}
	accounts, err := s.decryptAutoClawAccounts(*rec)
	if err != nil {
		return autoclaw.CheckinResult{}, err
	}
	idx := -1
	for i := range accounts {
		if accounts[i].AccountKey() == uid {
			idx = i
			break
		}
	}
	if idx < 0 {
		return autoclaw.CheckinResult{}, errors.New("account not found")
	}
	pCtx, err := autoClawProxyContext(ctx, accounts[idx].ProxyURL)
	if err != nil {
		return autoclaw.CheckinResult{}, err
	}
	client := s.newAutoClawClient()
	res, ciErr := client.Checkin(pCtx, accounts[idx].AccessToken)
	accounts[idx].LastCheckinDate = res.Date
	accounts[idx].LastCheckinOutcome = res.Outcome
	accounts[idx].LastCheckinMessage = res.Message
	if wallets, wErr := client.QueryWallets(pCtx, accounts[idx].AccessToken); wErr == nil {
		if exp, expErr := client.QueryExpiring(pCtx, accounts[idx].AccessToken); expErr != nil {
			s.log.Warn("query autoclaw expiring points after checkin failed", "instance", rec.Name, "uid", accounts[idx].AccountKey(), "err", expErr)
		} else if exp != nil && exp.Amount > 0 {
			wallets.ExpiringAt = exp.ExpiresAt.UTC().Format(time.RFC3339)
			wallets.ExpiringAmount = exp.Amount
		}
		accounts[idx].Wallets = wallets
	}
	if ciErr != nil {
		var apiErr *autoclaw.APIError
		if errors.As(ciErr, &apiErr) && apiErr.SignedOut {
			accounts[idx].SessionDead = true
			accounts[idx].DeadReason = apiErr.Message
		}
	}
	if saveErr := s.saveAutoClawAccounts(*rec, accounts); saveErr != nil {
		return autoclaw.CheckinResult{}, saveErr
	}
	if ciErr != nil {
		return res, ciErr
	}
	return res, nil
}

func (s *Server) adminAutoClawRefresh(w http.ResponseWriter, r *http.Request, id *adminIdentity, rec store.InstanceRecord) {
	var in struct {
		UID string `json:"uid"`
	}
	if err := decodeAutoClawJSON(r, &in); err != nil {
		writeAdminError(w, http.StatusBadRequest, err.Error())
		return
	}
	uid := strings.TrimSpace(in.UID)
	if uid == "" {
		writeAdminError(w, http.StatusBadRequest, "uid is required")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), autoClawRequestLimit)
	defer cancel()
	if err := s.refreshAutoClawAccount(ctx, rec.ID, uid); err != nil {
		writeAdminError(w, http.StatusBadGateway, err.Error())
		return
	}
	s.audit(r, id.Username, "instance.autoclaw.refresh", rec.Name, "success")
	updated, err := s.findInstanceRecord(rec.ID)
	if err != nil {
		writeAdminError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, s.autoClawAuthView(*updated))
}

func (s *Server) refreshAutoClawAccount(ctx context.Context, instanceID int64, uid string) error {
	mu := s.autoclaw.instanceLock(instanceID)
	mu.Lock()
	defer mu.Unlock()
	rec, err := s.findInstanceRecord(instanceID)
	if err != nil {
		return err
	}
	accounts, err := s.decryptAutoClawAccounts(*rec)
	if err != nil {
		return err
	}
	idx := -1
	for i := range accounts {
		if accounts[i].AccountKey() == uid {
			idx = i
			break
		}
	}
	if idx < 0 {
		return errors.New("account not found")
	}
	acct := accounts[idx]
	pCtx, err := autoClawProxyContext(ctx, acct.ProxyURL)
	if err != nil {
		return err
	}
	client := s.newAutoClawClient()
	bundle, err := client.RefreshToken(pCtx, acct.RefreshToken, acct.DeviceID)
	if err != nil {
		var apiErr *autoclaw.APIError
		if errors.As(err, &apiErr) && apiErr.SignedOut {
			accounts[idx].SessionDead = true
			accounts[idx].DeadReason = apiErr.Message
			_ = s.saveAutoClawAccounts(*rec, accounts)
		}
		return err
	}
	accounts[idx].AccessToken = bundle.AccessToken
	if bundle.RefreshToken != "" {
		accounts[idx].RefreshToken = bundle.RefreshToken
	}
	accounts[idx].ExpiresAt = bundle.ExpiresAt.UTC().Format(time.RFC3339)
	accounts[idx].SessionDead = false
	accounts[idx].DeadReason = ""
	if wallets, wErr := client.QueryWallets(pCtx, bundle.AccessToken); wErr == nil {
		if exp, expErr := client.QueryExpiring(pCtx, bundle.AccessToken); expErr != nil {
			s.log.Warn("query autoclaw expiring points after refresh failed", "instance", rec.Name, "uid", accounts[idx].AccountKey(), "err", expErr)
		} else if exp != nil && exp.Amount > 0 {
			wallets.ExpiringAt = exp.ExpiresAt.UTC().Format(time.RFC3339)
			wallets.ExpiringAmount = exp.Amount
		}
		accounts[idx].Wallets = wallets
	}
	return s.saveAutoClawAccounts(*rec, accounts)
}

func (s *Server) adminAutoClawProxy(w http.ResponseWriter, r *http.Request, id *adminIdentity, rec store.InstanceRecord) {
	var in struct {
		UID      string `json:"uid"`
		ProxyURL string `json:"proxy_url"`
	}
	if err := decodeAutoClawJSON(r, &in); err != nil {
		writeAdminError(w, http.StatusBadRequest, err.Error())
		return
	}
	uid := strings.TrimSpace(in.UID)
	if uid == "" {
		writeAdminError(w, http.StatusBadRequest, "uid is required")
		return
	}
	if _, err := autoClawProxyContext(r.Context(), in.ProxyURL); err != nil {
		writeAdminError(w, http.StatusBadRequest, "代理地址无效，仅支持 http/https/socks5")
		return
	}
	mu := s.autoclaw.instanceLock(rec.ID)
	mu.Lock()
	defer mu.Unlock()
	latest, err := s.findInstanceRecord(rec.ID)
	if err != nil {
		writeAdminError(w, http.StatusInternalServerError, err.Error())
		return
	}
	accounts, err := s.decryptAutoClawAccounts(*latest)
	if err != nil {
		writeAdminError(w, http.StatusInternalServerError, err.Error())
		return
	}
	found := false
	for i := range accounts {
		if accounts[i].AccountKey() == uid {
			accounts[i].ProxyURL = strings.TrimSpace(in.ProxyURL)
			found = true
			break
		}
	}
	if !found {
		writeAdminError(w, http.StatusNotFound, "account not found")
		return
	}
	if err := s.saveAutoClawAccounts(*latest, accounts); err != nil {
		writeAdminError(w, http.StatusInternalServerError, err.Error())
		return
	}
	s.audit(r, id.Username, "instance.autoclaw.proxy", latest.Name, "success")
	updated, err := s.findInstanceRecord(rec.ID)
	if err != nil {
		writeAdminError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, s.autoClawAuthView(*updated))
}

func (s *Server) adminAutoClawDelete(w http.ResponseWriter, r *http.Request, id *adminIdentity, rec store.InstanceRecord) {
	var in struct {
		UID string `json:"uid"`
	}
	if err := decodeAutoClawJSON(r, &in); err != nil {
		writeAdminError(w, http.StatusBadRequest, err.Error())
		return
	}
	uid := strings.TrimSpace(in.UID)
	if uid == "" {
		writeAdminError(w, http.StatusBadRequest, "uid is required")
		return
	}
	mu := s.autoclaw.instanceLock(rec.ID)
	mu.Lock()
	defer mu.Unlock()
	latest, err := s.findInstanceRecord(rec.ID)
	if err != nil {
		writeAdminError(w, http.StatusInternalServerError, err.Error())
		return
	}
	accounts, err := s.decryptAutoClawAccounts(*latest)
	if err != nil {
		writeAdminError(w, http.StatusInternalServerError, err.Error())
		return
	}
	kept := make([]autoclaw.StoredAuth, 0, len(accounts))
	for _, a := range accounts {
		if a.AccountKey() == uid {
			continue
		}
		kept = append(kept, a)
	}
	if err := s.saveAutoClawAccounts(*latest, kept); err != nil {
		writeAdminError(w, http.StatusInternalServerError, err.Error())
		return
	}
	s.audit(r, id.Username, "instance.autoclaw.delete", latest.Name, "success")
	updated, err := s.findInstanceRecord(rec.ID)
	if err != nil {
		writeAdminError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, s.autoClawAuthView(*updated))
}

func (s *Server) adminAutoClawPresetModels(w http.ResponseWriter, r *http.Request, existing *store.InstanceRecord, pr preset.Preset) {
	suggested, err := config.PresetModels(pr.ID)
	if err != nil {
		s.log.Error("load autoclaw suggested models", "request_id", requestID(r), "preset", pr.ID, "err", err)
		writeAdminError(w, http.StatusInternalServerError, "failed to load preset models")
		return
	}
	view := presetModelsView{
		Models:    []discovery.Candidate{},
		Suggested: suggested,
	}
	if existing == nil {
		view.Warning = "请先保存接入点并登录账号，再从上游拉取模型"
		writeJSON(w, http.StatusOK, view)
		return
	}
	accounts, err := s.decryptAutoClawAccounts(*existing)
	if err != nil || len(accounts) == 0 {
		view.Warning = "请先登录账号，再从上游拉取模型"
		writeJSON(w, http.StatusOK, view)
		return
	}
	for _, acct := range accounts {
		if acct.SessionDead || autoclaw.BareToken(acct.AccessToken) == "" {
			continue
		}
		ctx, cancel := context.WithTimeout(r.Context(), 8*time.Second)
		pCtx, err := autoClawProxyContext(ctx, acct.ProxyURL)
		if err != nil {
			cancel()
			continue
		}
		infos, err := s.newAutoClawClient().FetchModels(pCtx, acct.AccessToken)
		cancel()
		if err != nil || len(infos) == 0 {
			continue
		}
		models := make([]discovery.Candidate, 0, len(infos))
		for _, info := range infos {
			models = append(models, discovery.Candidate{ID: info.ID})
		}
		view.Models = models
		writeJSON(w, http.StatusOK, view)
		return
	}
	view.Warning = "未能从上游拉取实时模型列表，已提供内置推荐列表"
	writeJSON(w, http.StatusOK, view)
}

func (s *Server) testAutoClawInstance(r *http.Request, rec store.InstanceRecord) instanceTestResponse {
	parent := r.Context()
	res := endpointTestResult{
		Protocol: "openai",
		BaseURL:  presetOpenAIBaseURL(rec),
	}
	accounts, err := s.decryptAutoClawAccounts(rec)
	if err != nil {
		res.Status = "error"
		res.Message = fmt.Sprintf("读取 AutoClaw 账号池失败：%v", err)
		return instanceTestResponse{OK: false, Endpoints: []endpointTestResult{res}}
	}
	var chosen *autoclaw.StoredAuth
	for i := range accounts {
		if !accounts[i].SessionDead && autoclaw.BareToken(accounts[i].AccessToken) != "" {
			chosen = &accounts[i]
			break
		}
	}
	if chosen == nil {
		res.Status = "auth_error"
		res.Message = "暂无可用 AutoClaw 登录账号，请先在「管理账号」中登录"
		return instanceTestResponse{OK: false, Endpoints: []endpointTestResult{res}}
	}
	ctx, cancel := context.WithTimeout(parent, instanceTestTimeout)
	defer cancel()
	pCtx, err := autoClawProxyContext(ctx, chosen.ProxyURL)
	if err != nil {
		res.Status = "error"
		res.Message = fmt.Sprintf("代理配置无效：%v", err)
		return instanceTestResponse{OK: false, Endpoints: []endpointTestResult{res}}
	}
	start := time.Now()
	infos, err := s.newAutoClawClient().FetchModels(pCtx, chosen.AccessToken)
	res.LatencyMS = time.Since(start).Milliseconds()
	if err != nil {
		// FromContext returns (nil, false) when no explicit proxy is attached;
		// the boolean is not an error, so there is nothing to log.
		var proxyURL *url.URL
		if u, viaProxy := netproxy.FromContext(pCtx); viaProxy {
			proxyURL = u
		}
		sanitized := netproxy.SanitizeError(err, proxyURL)
		s.log.Warn("autoclaw instance test fetch models failed",
			"request_id", requestID(r),
			"method", r.Method,
			"path", r.URL.Path,
			"instance_id", rec.ID,
			"ctx_err", pCtx.Err(),
			"err", sanitized)
		var apiErr *autoclaw.APIError
		if errors.As(err, &apiErr) && (apiErr.Status == http.StatusUnauthorized || apiErr.Status == http.StatusForbidden || apiErr.SignedOut) {
			res.Status = "auth_error"
			res.Message = "账号凭证已失效，请刷新或重新登录 AutoClaw 账号"
		} else {
			res.Status = "error"
			res.Message = "获取 AutoClaw 模型列表失败"
		}
		return instanceTestResponse{OK: false, Endpoints: []endpointTestResult{res}}
	}
	res.OK = true
	res.Status = "ok"
	res.HTTPStatus = http.StatusOK
	res.ModelCount = len(infos)
	if len(infos) > 0 {
		res.Message = fmt.Sprintf("连接正常（返回 %d 个模型）", len(infos))
	} else {
		res.Message = "连接正常"
	}
	return instanceTestResponse{OK: true, Endpoints: []endpointTestResult{res}}
}

func (s *Server) refreshAutoClawOnce(ctx context.Context) {
	records, err := s.store.ListInstanceRecords()
	if err != nil {
		return
	}
	now := time.Now()
	for _, rec := range records {
		if rec.Preset != "autoclaw-cn" {
			continue
		}
		accounts, err := s.decryptAutoClawAccounts(rec)
		if err != nil {
			continue
		}
		for _, acct := range accounts {
			if acct.SessionDead || autoclaw.BareToken(acct.RefreshToken) == "" {
				continue
			}
			exp, err := time.Parse(time.RFC3339, acct.ExpiresAt)
			if err != nil || now.Before(exp.Add(-5*time.Minute)) {
				continue
			}
			if rErr := s.refreshAutoClawAccount(ctx, rec.ID, acct.AccountKey()); rErr != nil {
				s.log.Warn("autoclaw scheduled token refresh failed", "instance", rec.Name, "uid", acct.AccountKey(), "err", rErr)
			}
		}
	}
}

func (s *Server) checkinAutoClawOnce(ctx context.Context) {
	records, err := s.store.ListInstanceRecords()
	if err != nil {
		return
	}
	for _, rec := range records {
		if rec.Preset != "autoclaw-cn" || !rec.AutoClawAutoCheckin {
			continue
		}
		s.checkinAutoClawInstance(ctx, rec.ID)
	}
}

func (s *Server) checkinAutoClawInstance(ctx context.Context, instanceID int64) {
	rec, err := s.findInstanceRecord(instanceID)
	if err != nil || rec.Preset != "autoclaw-cn" {
		return
	}
	accounts, err := s.decryptAutoClawAccounts(*rec)
	if err != nil {
		return
	}
	today := autoclaw.BusinessDate(time.Now())
	for _, acct := range accounts {
		if acct.SessionDead || autoclaw.BareToken(acct.AccessToken) == "" {
			continue
		}
		if acct.LastCheckinDate == today && (acct.LastCheckinOutcome == autoclaw.OutcomeClaimed || acct.LastCheckinOutcome == autoclaw.OutcomeDone || acct.LastCheckinOutcome == autoclaw.OutcomeInactive) {
			continue
		}
		if _, err := s.runAutoClawAccountCheckin(ctx, rec.ID, acct.AccountKey()); err != nil {
			s.log.Warn("autoclaw scheduled checkin failed", "instance", rec.Name, "uid", acct.AccountKey(), "err", err)
		}
	}
}
