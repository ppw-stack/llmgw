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

	"github.com/pw/llmgw/internal/config"
	"github.com/pw/llmgw/internal/discovery"
	"github.com/pw/llmgw/internal/loomy"
	"github.com/pw/llmgw/internal/netproxy"
	"github.com/pw/llmgw/internal/preset"
	"github.com/pw/llmgw/internal/store"
)

const (
	loomySMSSessionTTL = 5 * time.Minute
	loomyRequestLimit  = 20 * time.Second
)

type loomyPendingSMS struct {
	instanceID int64
	phone      string
	msgID      string
	webSession string
	proxyURL   string
	expiresAt  time.Time
}

type loomyManager struct {
	mu      sync.Mutex
	pending map[string]loomyPendingSMS
}

func newLoomyManager() *loomyManager {
	return &loomyManager{pending: make(map[string]loomyPendingSMS)}
}

func (m *loomyManager) put(challengeID string, p loomyPendingSMS) {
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

func (m *loomyManager) take(instanceID int64, challengeID string) (loomyPendingSMS, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	p, ok := m.pending[challengeID]
	if !ok || p.instanceID != instanceID || time.Now().After(p.expiresAt) {
		delete(m.pending, challengeID)
		return loomyPendingSMS{}, false
	}
	delete(m.pending, challengeID)
	return p, true
}

// loomyAccountView is the redacted console view of one Loomy pool account.
type loomyAccountView struct {
	UID                string                `json:"uid"`
	PhoneMask          string                `json:"phone_mask"`
	SignedInAt         string                `json:"signed_in_at,omitempty"`
	ExpiresAt          string                `json:"expires_at,omitempty"`
	HasWebSession      bool                  `json:"has_web_session"`
	ProxyURL           string                `json:"proxy_url,omitempty"`
	ProxyHasAuth       bool                  `json:"proxy_has_auth,omitempty"`
	SessionDead        bool                  `json:"session_dead,omitempty"`
	DeadReason         string                `json:"dead_reason,omitempty"`
	Points             *loomy.PointsSnapshot `json:"points,omitempty"`
	LastCheckinDate    string                `json:"last_checkin_date,omitempty"`
	LastCheckinOutcome string                `json:"last_checkin_outcome,omitempty"`
	LastCheckinMessage string                `json:"last_checkin_message,omitempty"`
}

type loomyAuthView struct {
	LoggedIn bool               `json:"logged_in"`
	Accounts []loomyAccountView `json:"accounts"`
}

func (s *Server) decryptLoomyAccounts(rec store.InstanceRecord) ([]loomy.StoredAuth, error) {
	if strings.TrimSpace(rec.EncryptedLoomyAuth) == "" {
		return []loomy.StoredAuth{}, nil
	}
	plain, err := s.box.Decrypt(rec.EncryptedLoomyAuth)
	if err != nil {
		return nil, fmt.Errorf("decrypt loomy auth: %w", err)
	}
	return loomy.DecodeStoredAccounts(plain)
}

func (s *Server) saveLoomyAccounts(rec store.InstanceRecord, accounts []loomy.StoredAuth) error {
	plain, err := loomy.EncodeStoredAccounts(accounts)
	if err != nil {
		return err
	}
	enc, err := s.box.Encrypt(plain)
	if err != nil {
		return fmt.Errorf("encrypt loomy auth: %w", err)
	}
	if err := s.store.SetInstanceLoomyAuth(rec.ID, enc); err != nil {
		return fmt.Errorf("store loomy auth: %w", err)
	}
	if err := s.reloadTopology(); err != nil {
		return fmt.Errorf("reload topology after loomy auth update: %w", err)
	}
	s.quota.Invalidate(rec.ID)
	return nil
}

func (s *Server) loomyAuthView(rec store.InstanceRecord) *loomyAuthView {
	accounts, err := s.decryptLoomyAccounts(rec)
	if err != nil {
		return &loomyAuthView{LoggedIn: false, Accounts: []loomyAccountView{}}
	}
	views := make([]loomyAccountView, 0, len(accounts))
	for _, a := range accounts {
		redactedProxy, hasAuth := config.RedactProxyURL(a.ProxyURL)
		signedIn := ""
		if !a.SignedInAt.IsZero() {
			signedIn = a.SignedInAt.UTC().Format(time.RFC3339)
		}
		expiresAt := ""
		if !a.ExpiresAt.IsZero() {
			expiresAt = a.ExpiresAt.UTC().Format(time.RFC3339)
		}
		views = append(views, loomyAccountView{
			UID:                a.UID,
			PhoneMask:          a.PhoneMask,
			SignedInAt:         signedIn,
			ExpiresAt:          expiresAt,
			HasWebSession:      loomy.WebSessionOf(a.WebSession) != "",
			ProxyURL:           redactedProxy,
			ProxyHasAuth:       hasAuth,
			SessionDead:        a.SessionDead,
			DeadReason:         a.DeadReason,
			Points:             a.Points,
			LastCheckinDate:    a.LastCheckinDate,
			LastCheckinOutcome: a.LastCheckinOutcome,
			LastCheckinMessage: a.LastCheckinMessage,
		})
	}
	return &loomyAuthView{
		LoggedIn: len(views) > 0,
		Accounts: views,
	}
}

func (s *Server) loomyClient() *loomy.Client {
	c := loomy.NewClient()
	if s.loomyHTTP != nil {
		c.HTTP = s.loomyHTTP
	}
	c.ResolveURL = s.loomyResolveURL
	return c
}

func (s *Server) loomyContext(parent context.Context, instanceProxyEnc, accountProxy string) (context.Context, context.CancelFunc, error) {
	ctx, cancel := context.WithTimeout(parent, loomyRequestLimit)
	rawProxy := strings.TrimSpace(accountProxy)
	if rawProxy == "" && strings.TrimSpace(instanceProxyEnc) != "" {
		plain, err := s.box.Decrypt(instanceProxyEnc)
		if err != nil {
			cancel()
			return nil, nil, fmt.Errorf("decrypt instance proxy URL: %w", err)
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

func (s *Server) adminLoomy(w http.ResponseWriter, r *http.Request, id *adminIdentity, instanceID int64, action string) {
	rec, err := s.findInstanceRecord(instanceID)
	if err != nil {
		s.log.Error("find instance for loomy action", "request_id", requestID(r), "instance_id", instanceID, "err", err)
		writeAdminError(w, http.StatusInternalServerError, "internal error")
		return
	}
	if rec == nil {
		writeAdminError(w, http.StatusNotFound, "instance not found")
		return
	}
	if rec.Preset != "loomy" {
		writeAdminError(w, http.StatusBadRequest, "action is only supported on loomy preset instances")
		return
	}

	switch {
	case action == "sms/send" && r.Method == http.MethodPost:
		s.adminLoomySMSSend(w, r, id, *rec)
	case action == "sms/verify" && r.Method == http.MethodPost:
		s.adminLoomySMSVerify(w, r, id, *rec)
	case action == "refresh" && r.Method == http.MethodPost:
		s.adminLoomyRefresh(w, r, id, *rec)
	case action == "checkin" && r.Method == http.MethodPost:
		s.adminLoomyCheckin(w, r, id, *rec)
	case strings.HasPrefix(action, "accounts/") && strings.HasSuffix(action, "/web-session") && r.Method == http.MethodPut:
		uid := strings.TrimSuffix(strings.TrimPrefix(action, "accounts/"), "/web-session")
		s.adminLoomySetWebSession(w, r, id, *rec, uid)
	case strings.HasPrefix(action, "accounts/") && strings.HasSuffix(action, "/proxy") && r.Method == http.MethodPut:
		uid := strings.TrimSuffix(strings.TrimPrefix(action, "accounts/"), "/proxy")
		s.adminLoomySetAccountProxy(w, r, id, *rec, uid)
	case strings.HasPrefix(action, "accounts/") && r.Method == http.MethodDelete:
		uid := strings.TrimPrefix(action, "accounts/")
		s.adminLoomyDeleteAccount(w, r, id, *rec, uid)
	default:
		writeAdminError(w, http.StatusNotFound, "unknown loomy action")
	}
}

// validLoomyProxyURL reports whether proxyURL is an http/https/socks5/socks5h
// URL with a non-empty host. It mirrors the validation applied when setting an
// account proxy so values accepted at SMS sign-in cannot bypass it.
func validLoomyProxyURL(proxyURL string) bool {
	u, err := url.Parse(proxyURL)
	if err != nil {
		return false
	}
	return (u.Scheme == "http" || u.Scheme == "https" || u.Scheme == "socks5" || u.Scheme == "socks5h") && u.Host != ""
}

func (s *Server) adminLoomySMSSend(w http.ResponseWriter, r *http.Request, id *adminIdentity, rec store.InstanceRecord) {
	var in struct {
		Phone      string `json:"phone"`
		WebSession string `json:"web_session"`
		ProxyURL   string `json:"proxy_url"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<16)).Decode(&in); err != nil {
		writeAdminError(w, http.StatusBadRequest, "invalid JSON body")
		return
	}
	phone, ok := loomy.NormalizePhone(in.Phone)
	if !ok {
		writeAdminError(w, http.StatusBadRequest, "请填写 11 位中国大陆手机号")
		return
	}
	webSession := ""
	if strings.TrimSpace(in.WebSession) != "" {
		webSession = loomy.WebSessionOf(in.WebSession)
		if webSession == "" {
			writeAdminError(w, http.StatusBadRequest, "loomy_web_session 格式无效，请仅填入 Cookie 的值")
			return
		}
	}
	proxyURL := strings.TrimSpace(in.ProxyURL)
	if proxyURL != "" && !validLoomyProxyURL(proxyURL) {
		writeAdminError(w, http.StatusBadRequest, "代理地址无效（支持 http / https / socks5 / socks5h）")
		return
	}
	ctx, cancel, err := s.loomyContext(r.Context(), rec.EncryptedProxyURL, proxyURL)
	if err != nil {
		writeAdminError(w, http.StatusBadRequest, "代理配置无效")
		return
	}
	defer cancel()

	sent, err := s.loomyClient().SendMsgCode(ctx, phone)
	if err != nil {
		s.log.Warn("loomy sms send failed", "request_id", requestID(r), "instance", rec.Name, "err", err)
		writeAdminError(w, http.StatusBadGateway, err.Error())
		return
	}
	challengeID := loomy.RandomUUID()
	s.loomy.put(challengeID, loomyPendingSMS{
		instanceID: rec.ID,
		phone:      phone,
		msgID:      sent.MsgID,
		webSession: webSession,
		proxyURL:   proxyURL,
		expiresAt:  time.Now().Add(loomySMSSessionTTL),
	})
	s.audit(r, id.Username, "instance.loomy_sms_send", rec.Name, sent.PhoneMask)
	writeJSON(w, http.StatusOK, map[string]any{
		"challenge_id": challengeID,
		"phone_mask":   sent.PhoneMask,
		"expires_in":   int(loomySMSSessionTTL.Seconds()),
	})
}

func (s *Server) adminLoomySMSVerify(w http.ResponseWriter, r *http.Request, id *adminIdentity, rec store.InstanceRecord) {
	var in struct {
		ChallengeID string `json:"challenge_id"`
		Code        string `json:"code"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<16)).Decode(&in); err != nil {
		writeAdminError(w, http.StatusBadRequest, "invalid JSON body")
		return
	}
	pending, ok := s.loomy.take(rec.ID, strings.TrimSpace(in.ChallengeID))
	if !ok {
		writeAdminError(w, http.StatusBadRequest, "验证码会话已过期，请重新发送验证码")
		return
	}
	ctx, cancel, err := s.loomyContext(r.Context(), rec.EncryptedProxyURL, pending.proxyURL)
	if err != nil {
		writeAdminError(w, http.StatusBadRequest, "代理配置无效")
		return
	}
	defer cancel()

	client := s.loomyClient()
	res, err := client.CheckCode(ctx, pending.phone, pending.msgID, in.Code)
	if err != nil {
		s.log.Warn("loomy sms verify failed", "request_id", requestID(r), "instance", rec.Name, "err", err)
		writeAdminError(w, http.StatusBadGateway, err.Error())
		return
	}
	uid := res.UserID
	if uid == "" {
		uid = res.PhoneMask
	}
	pts, ptsErr := client.QueryPoints(ctx, res.Session)
	if ptsErr != nil {
		s.log.Warn("loomy initial points query failed", "instance", rec.Name, "uid", uid, "err", ptsErr)
	}

	accounts, err := s.decryptLoomyAccounts(rec)
	if err != nil {
		writeAdminError(w, http.StatusInternalServerError, "无法读取已保存的 Loomy 账号")
		return
	}
	updated := false
	for i := range accounts {
		if accounts[i].UID == uid || (accounts[i].PhoneMask != "" && accounts[i].PhoneMask == res.PhoneMask) {
			accounts[i].UID = uid
			accounts[i].PhoneMask = res.PhoneMask
			accounts[i].Session = res.Session
			accounts[i].SignedInAt = res.SignedInAt
			accounts[i].ExpiresAt = res.ExpiresAt
			accounts[i].DeviceID = res.DeviceID
			accounts[i].SessionDead = false
			accounts[i].DeadReason = ""
			if pending.webSession != "" {
				accounts[i].WebSession = pending.webSession
			}
			if pending.proxyURL != "" {
				accounts[i].ProxyURL = pending.proxyURL
			}
			if pts != nil {
				accounts[i].Points = pts
			}
			updated = true
			break
		}
	}
	if !updated {
		accounts = append(accounts, loomy.StoredAuth{
			UID:        uid,
			PhoneMask:  res.PhoneMask,
			Session:    res.Session,
			SignedInAt: res.SignedInAt,
			ExpiresAt:  res.ExpiresAt,
			DeviceID:   res.DeviceID,
			WebSession: pending.webSession,
			ProxyURL:   pending.proxyURL,
			Points:     pts,
		})
	}
	if err := s.saveLoomyAccounts(rec, accounts); err != nil {
		s.log.Error("save loomy accounts failed", "request_id", requestID(r), "instance", rec.Name, "err", err)
		writeAdminError(w, http.StatusInternalServerError, "保存 Loomy 账号失败")
		return
	}
	s.audit(r, id.Username, "instance.loomy_login", rec.Name, res.PhoneMask)
	fresh, _ := s.findInstanceRecord(rec.ID)
	if fresh != nil {
		writeJSON(w, http.StatusOK, s.loomyAuthView(*fresh))
		return
	}
	writeJSON(w, http.StatusOK, s.loomyAuthView(rec))
}

func (s *Server) adminLoomyRefresh(w http.ResponseWriter, r *http.Request, id *adminIdentity, rec store.InstanceRecord) {
	if _, err := s.refreshLoomyInstance(r.Context(), rec.ID); err != nil {
		s.log.Warn("loomy refresh failed", "request_id", requestID(r), "instance", rec.Name, "err", err)
		writeAdminError(w, http.StatusBadGateway, err.Error())
		return
	}
	s.audit(r, id.Username, "instance.loomy_refresh", rec.Name, "ok")
	fresh, _ := s.findInstanceRecord(rec.ID)
	if fresh != nil {
		writeJSON(w, http.StatusOK, s.loomyAuthView(*fresh))
		return
	}
	writeJSON(w, http.StatusOK, s.loomyAuthView(rec))
}

func (s *Server) refreshLoomyInstance(parent context.Context, instanceID int64) ([]loomy.StoredAuth, error) {
	rec, err := s.findInstanceRecord(instanceID)
	if err != nil {
		return nil, err
	}
	if rec == nil || rec.Preset != "loomy" {
		return nil, errors.New("not a loomy instance")
	}
	accounts, err := s.decryptLoomyAccounts(*rec)
	if err != nil {
		return nil, err
	}
	if len(accounts) == 0 {
		return accounts, nil
	}
	client := s.loomyClient()
	changed := false
	for i := range accounts {
		ctx, cancel, err := s.loomyContext(parent, rec.EncryptedProxyURL, accounts[i].ProxyURL)
		if err != nil {
			s.log.Warn("loomy refresh proxy error", "instance", rec.Name, "uid", accounts[i].UID, "err", err)
			continue
		}
		pts, err := client.QueryPoints(ctx, accounts[i].Session)
		cancel()
		if err != nil {
			if errors.Is(err, loomy.ErrSessionExpired) {
				if !accounts[i].SessionDead || accounts[i].DeadReason != err.Error() {
					accounts[i].SessionDead = true
					accounts[i].DeadReason = err.Error()
					changed = true
				}
			} else {
				s.log.Warn("loomy points refresh error", "instance", rec.Name, "uid", accounts[i].UID, "err", err)
			}
			continue
		}
		accounts[i].Points = pts
		if accounts[i].SessionDead {
			accounts[i].SessionDead = false
			accounts[i].DeadReason = ""
		}
		changed = true
	}
	if changed {
		if err := s.saveLoomyAccounts(*rec, accounts); err != nil {
			return nil, err
		}
	}
	return accounts, nil
}

func (s *Server) adminLoomyCheckin(w http.ResponseWriter, r *http.Request, id *adminIdentity, rec store.InstanceRecord) {
	var in struct {
		UID string `json:"uid"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<16)).Decode(&in); err != nil {
		writeAdminError(w, http.StatusBadRequest, "invalid JSON body")
		return
	}

	results, err := s.runLoomyCheckin(r.Context(), rec, strings.TrimSpace(in.UID), false)
	if err != nil {
		writeAdminError(w, http.StatusBadGateway, err.Error())
		return
	}
	s.audit(r, id.Username, "instance.loomy_checkin", rec.Name, fmt.Sprintf("%d accounts", len(results)))
	fresh, _ := s.findInstanceRecord(rec.ID)
	view := s.loomyAuthView(rec)
	if fresh != nil {
		view = s.loomyAuthView(*fresh)
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"results": results,
		"auth":    view,
	})
}

func (s *Server) runLoomyCheckin(parent context.Context, rec store.InstanceRecord, targetUID string, skipAlreadyDone bool) ([]loomy.CheckinResult, error) {
	accounts, err := s.decryptLoomyAccounts(rec)
	if err != nil {
		return nil, err
	}
	now := time.Now()
	today := loomy.BusinessDate(now)
	client := s.loomyClient()
	var results []loomy.CheckinResult
	changed := false
	for i := range accounts {
		if targetUID != "" && accounts[i].UID != targetUID {
			continue
		}
		if skipAlreadyDone && accounts[i].LastCheckinDate == today && accounts[i].LastCheckinOutcome == "done" {
			continue
		}
		ctx, cancel, err := s.loomyContext(parent, rec.EncryptedProxyURL, accounts[i].ProxyURL)
		if err != nil {
			res := loomy.CheckinResult{Outcome: "failed", Date: today, Message: "代理配置无效"}
			results = append(results, res)
			continue
		}
		res := client.CheckinWithSession(ctx, accounts[i].Session, accounts[i].WebSession, now)
		cancel()
		accounts[i].LastCheckinDate = res.Date
		accounts[i].LastCheckinOutcome = res.Outcome
		accounts[i].LastCheckinMessage = res.Message
		changed = true
		results = append(results, res)
	}
	if changed {
		if err := s.saveLoomyAccounts(rec, accounts); err != nil {
			return nil, err
		}
	}
	return results, nil
}

func (s *Server) adminLoomySetWebSession(w http.ResponseWriter, r *http.Request, id *adminIdentity, rec store.InstanceRecord, uid string) {
	uid, _ = url.PathUnescape(uid)
	var in struct {
		WebSession string `json:"web_session"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<16)).Decode(&in); err != nil {
		writeAdminError(w, http.StatusBadRequest, "invalid JSON body")
		return
	}
	raw := strings.TrimSpace(in.WebSession)
	cleaned := ""
	if raw != "" {
		cleaned = loomy.WebSessionOf(raw)
		if cleaned == "" {
			writeAdminError(w, http.StatusBadRequest, "loomy_web_session 格式无效，请仅填入 Cookie 的值")
			return
		}
	}
	accounts, err := s.decryptLoomyAccounts(rec)
	if err != nil {
		writeAdminError(w, http.StatusInternalServerError, "无法读取 Loomy 账号")
		return
	}
	found := false
	for i := range accounts {
		if accounts[i].UID == uid {
			accounts[i].WebSession = cleaned
			found = true
			break
		}
	}
	if !found {
		writeAdminError(w, http.StatusNotFound, "account not found")
		return
	}
	if err := s.saveLoomyAccounts(rec, accounts); err != nil {
		s.log.Error("save loomy accounts failed", "request_id", requestID(r), "instance", rec.Name, "err", err)
		writeAdminError(w, http.StatusInternalServerError, "保存 Loomy 账号失败")
		return
	}
	s.audit(r, id.Username, "instance.loomy_web_session", rec.Name, uid)
	fresh, _ := s.findInstanceRecord(rec.ID)
	if fresh != nil {
		writeJSON(w, http.StatusOK, s.loomyAuthView(*fresh))
		return
	}
	writeJSON(w, http.StatusOK, s.loomyAuthView(rec))
}

func (s *Server) adminLoomySetAccountProxy(w http.ResponseWriter, r *http.Request, id *adminIdentity, rec store.InstanceRecord, uid string) {
	uid, _ = url.PathUnescape(uid)
	var in struct {
		ProxyURL string `json:"proxy_url"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<16)).Decode(&in); err != nil {
		writeAdminError(w, http.StatusBadRequest, "invalid JSON body")
		return
	}
	proxyURL := strings.TrimSpace(in.ProxyURL)
	if proxyURL != "" && !validLoomyProxyURL(proxyURL) {
		writeAdminError(w, http.StatusBadRequest, "代理地址无效（支持 http / https / socks5 / socks5h）")
		return
	}
	accounts, err := s.decryptLoomyAccounts(rec)
	if err != nil {
		writeAdminError(w, http.StatusInternalServerError, "无法读取 Loomy 账号")
		return
	}
	found := false
	for i := range accounts {
		if accounts[i].UID == uid {
			accounts[i].ProxyURL = proxyURL
			found = true
			break
		}
	}
	if !found {
		writeAdminError(w, http.StatusNotFound, "account not found")
		return
	}
	if err := s.saveLoomyAccounts(rec, accounts); err != nil {
		s.log.Error("save loomy accounts failed", "request_id", requestID(r), "instance", rec.Name, "err", err)
		writeAdminError(w, http.StatusInternalServerError, "保存 Loomy 账号失败")
		return
	}
	s.audit(r, id.Username, "instance.loomy_proxy", rec.Name, uid)
	fresh, _ := s.findInstanceRecord(rec.ID)
	if fresh != nil {
		writeJSON(w, http.StatusOK, s.loomyAuthView(*fresh))
		return
	}
	writeJSON(w, http.StatusOK, s.loomyAuthView(rec))
}

func (s *Server) adminLoomyDeleteAccount(w http.ResponseWriter, r *http.Request, id *adminIdentity, rec store.InstanceRecord, uid string) {
	uid, _ = url.PathUnescape(uid)
	accounts, err := s.decryptLoomyAccounts(rec)
	if err != nil {
		writeAdminError(w, http.StatusInternalServerError, "无法读取 Loomy 账号")
		return
	}
	filtered := make([]loomy.StoredAuth, 0, len(accounts))
	removed := false
	for _, a := range accounts {
		if a.UID == uid {
			removed = true
			continue
		}
		filtered = append(filtered, a)
	}
	if !removed {
		writeAdminError(w, http.StatusNotFound, "account not found")
		return
	}
	if err := s.saveLoomyAccounts(rec, filtered); err != nil {
		s.log.Error("save loomy accounts failed", "request_id", requestID(r), "instance", rec.Name, "err", err)
		writeAdminError(w, http.StatusInternalServerError, "保存 Loomy 账号失败")
		return
	}
	s.audit(r, id.Username, "instance.loomy_logout_account", rec.Name, uid)
	fresh, _ := s.findInstanceRecord(rec.ID)
	if fresh != nil {
		writeJSON(w, http.StatusOK, s.loomyAuthView(*fresh))
		return
	}
	writeJSON(w, http.StatusOK, s.loomyAuthView(rec))
}

func (s *Server) testLoomyInstance(parent context.Context, rec store.InstanceRecord) instanceTestResponse {
	res := endpointTestResult{
		Protocol: "openai",
		BaseURL:  presetOpenAIBaseURL(rec),
	}
	accounts, err := s.decryptLoomyAccounts(rec)
	if err != nil {
		res.Status = "error"
		res.Message = fmt.Sprintf("读取 Loomy 账号池失败：%v", err)
		return instanceTestResponse{OK: false, Endpoints: []endpointTestResult{res}}
	}
	var chosen *loomy.StoredAuth
	for i := range accounts {
		if !accounts[i].SessionDead && accounts[i].Session != "" {
			chosen = &accounts[i]
			break
		}
	}
	if chosen == nil {
		res.Status = "auth_error"
		res.Message = "暂无可用 Loomy 登录账号，请先在「管理账号」中完成短信登录"
		return instanceTestResponse{OK: false, Endpoints: []endpointTestResult{res}}
	}
	ctx, cancel, err := s.loomyContext(parent, rec.EncryptedProxyURL, chosen.ProxyURL)
	if err != nil {
		res.Status = "error"
		res.Message = fmt.Sprintf("代理配置无效：%v", err)
		return instanceTestResponse{OK: false, Endpoints: []endpointTestResult{res}}
	}
	defer cancel()
	endpoint := loomy.DefaultGatewayBaseURL + "/api/v1/models"
	if s.loomyResolveURL != nil {
		endpoint = s.loomyResolveURL(endpoint)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		res.Status = "error"
		res.Message = err.Error()
		return instanceTestResponse{OK: false, Endpoints: []endpointTestResult{res}}
	}
	req.Header.Set("token", chosen.Session)
	req.Header.Set("Authorization", "Bearer "+chosen.Session)
	req.Header.Set("Accept", "application/json")

	start := time.Now()
	resp, err := s.loomyClient().HTTP.Do(req)
	res.LatencyMS = time.Since(start).Milliseconds()
	if err != nil {
		res.Status = "error"
		res.Message = err.Error()
		return instanceTestResponse{OK: false, Endpoints: []endpointTestResult{res}}
	}
	defer resp.Body.Close()
	res.HTTPStatus = resp.StatusCode
	body, err := io.ReadAll(io.LimitReader(resp.Body, instanceTestMaxResponseBytes))
	if err != nil {
		res.Status = "error"
		res.Message = err.Error()
		return instanceTestResponse{OK: false, Endpoints: []endpointTestResult{res}}
	}
	switch {
	case resp.StatusCode >= 200 && resp.StatusCode < 300:
		res.OK = true
		res.Status = "ok"
		if count := countModelsInBody(body); count > 0 {
			res.ModelCount = count
			res.Message = fmt.Sprintf("连接正常（返回 %d 个模型）", count)
		} else {
			res.Message = "连接正常"
		}
	case resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden:
		res.Status = "auth_error"
		res.Message = fmt.Sprintf("账号凭证已失效（HTTP %d），请重新登录 Loomy 账号", resp.StatusCode)
	default:
		res.Status = "error"
		res.Message = fmt.Sprintf("上游返回 HTTP %d", resp.StatusCode)
	}
	return instanceTestResponse{OK: res.OK, Endpoints: []endpointTestResult{res}}
}

// adminLoomyPresetModels answers POST /admin/api/preset-models for the loomy
// preset, returning presetModelsView with discovery.Candidate items.
func (s *Server) adminLoomyPresetModels(w http.ResponseWriter, r *http.Request, existing *store.InstanceRecord, pr preset.Preset) {
	suggested, err := config.PresetModels(pr.ID)
	if err != nil {
		s.log.Error("load loomy suggested models", "request_id", requestID(r), "preset", pr.ID, "err", err)
		writeAdminError(w, http.StatusInternalServerError, "failed to load preset models")
		return
	}
	view := presetModelsView{
		Models:    []discovery.Candidate{},
		Suggested: suggested,
	}
	if existing == nil {
		view.Warning = "请先保存接入点并完成短信登录，再从上游拉取模型"
		writeJSON(w, http.StatusOK, view)
		return
	}
	accounts, err := s.decryptLoomyAccounts(*existing)
	if err != nil {
		s.log.Error("read loomy auth for model list", "request_id", requestID(r), "instance", existing.Name, "err", err)
		writeAdminError(w, http.StatusInternalServerError, "cannot read Loomy login state")
		return
	}
	if len(accounts) == 0 {
		view.Warning = "请先完成短信登录，再从上游拉取模型"
		writeJSON(w, http.StatusOK, view)
		return
	}
	var chosen loomy.StoredAuth
	for _, a := range accounts {
		if !a.SessionDead && a.Session != "" {
			chosen = a
			break
		}
	}
	if chosen.Session == "" {
		chosen = accounts[0]
	}
	ctx, cancel, err := s.loomyContext(r.Context(), existing.EncryptedProxyURL, chosen.ProxyURL)
	if err != nil {
		view.Warning = "代理配置无效，已回退到内置推荐模型列表"
		writeJSON(w, http.StatusOK, view)
		return
	}
	defer cancel()

	endpoint := loomy.DefaultGatewayBaseURL + "/api/v1/models"
	if s.loomyResolveURL != nil {
		endpoint = s.loomyResolveURL(endpoint)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		view.Warning = "构造模型列表请求失败"
		writeJSON(w, http.StatusOK, view)
		return
	}
	req.Header.Set("token", chosen.Session)
	req.Header.Set("Authorization", "Bearer "+chosen.Session)
	req.Header.Set("Accept", "application/json")
	req.Header.Set("X-Loomy-Client", loomy.ClientHeader)

	hc := s.loomyClient().HTTP
	resp, err := hc.Do(req)
	if err != nil {
		view.Warning = "上游模型列表请求失败，已回退到内置推荐模型列表"
		writeJSON(w, http.StatusOK, view)
		return
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil || resp.StatusCode != http.StatusOK {
		view.Warning = fmt.Sprintf("上游模型列表返回 HTTP %d，已回退到内置推荐模型列表", resp.StatusCode)
		writeJSON(w, http.StatusOK, view)
		return
	}
	models, err := loomy.ParseChatModels(body)
	if err != nil {
		view.Warning = err.Error()
		writeJSON(w, http.StatusOK, view)
		return
	}
	candidates := make([]discovery.Candidate, 0, len(models))
	for _, m := range models {
		candidates = append(candidates, discovery.Candidate{
			ID:        m.ID,
			Protocols: []string{config.ProtocolOpenAI},
		})
	}
	view.Models = candidates
	writeJSON(w, http.StatusOK, view)
}

func (s *Server) checkinLoomyOnce(parent context.Context) {
	records, err := s.store.ListInstanceRecords()
	if err != nil {
		s.log.Warn("loomy check-in: list instances failed", "err", err)
		return
	}
	for _, rec := range records {
		if parent.Err() != nil {
			return
		}
		if rec.Preset != "loomy" || !rec.LoomyAutoCheckin || rec.EncryptedLoomyAuth == "" {
			continue
		}
		if _, err := s.runLoomyCheckin(parent, rec, "", true); err != nil {
			s.log.Warn("loomy daily check-in failed", "instance", rec.Name, "err", err)
		}
	}
}

func (s *Server) checkinLoomyInstance(parent context.Context, instanceID int64) {
	rec, err := s.findInstanceRecord(instanceID)
	if err != nil || rec == nil || rec.Preset != "loomy" || !rec.LoomyAutoCheckin {
		return
	}
	if _, err := s.runLoomyCheckin(parent, *rec, "", true); err != nil {
		s.log.Warn("loomy auto check-in failed", "instance", rec.Name, "err", err)
	}
}

func (s *Server) refreshLoomyOnce(parent context.Context) {
	records, err := s.store.ListInstanceRecords()
	if err != nil {
		return
	}
	for _, rec := range records {
		if parent.Err() != nil {
			return
		}
		if rec.Preset != "loomy" || rec.EncryptedLoomyAuth == "" {
			continue
		}
		if _, err := s.refreshLoomyInstance(parent, rec.ID); err != nil {
			s.log.Warn("loomy points refresh failed", "instance", rec.Name, "err", err)
		}
	}
}
