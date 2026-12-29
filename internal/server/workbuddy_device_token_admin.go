package server

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/pw/llmgw/internal/store"
	"github.com/pw/llmgw/internal/workbuddy"
)

type workBuddyDeviceTokenPushInput struct {
	Token      string `json:"token"`
	TTLSeconds *int   `json:"ttl_seconds"`
	Platform   string `json:"platform"`
}

type workBuddyDeviceTokenConfigInput struct {
	SDKEnabled           *bool   `json:"sdk_enabled"`
	SDKIntervalSecs      *int    `json:"sdk_interval_secs"`
	ClientPlatform       *string `json:"client_platform"`
	FeederURL            *string `json:"feeder_url"`
	FeederAPIKey         string  `json:"feeder_api_key"`
	ClearFeederAPIKey    bool    `json:"clear_feeder_api_key"`
	FeederDefaultProfile *string `json:"feeder_default_profile"`
	FeederIntervalSecs   *int    `json:"feeder_interval_secs"`
	AllowPrivateFeeder   *bool   `json:"allow_private_feeder"`
	PushToken            string  `json:"push_token"`
	ClearPushToken       bool    `json:"clear_push_token"`
	GeneratePushToken    bool    `json:"generate_push_token"`
}

type workBuddyDeviceTokenConfigResponse struct {
	*workbuddy.DeviceTokenStatusView
	GeneratedPushToken string `json:"generated_push_token,omitempty"`
}

type workBuddyDeviceTokenBootstrapInput struct {
	Force     bool  `json:"force"`
	EnableSDK *bool `json:"enable_sdk"`
}

type workBuddyAccountProfileInput struct {
	Profile string `json:"profile"`
}

func (s *Server) decryptWorkBuddyDeviceTokenConfig(rec store.InstanceRecord) (workbuddy.DeviceTokenConfig, error) {
	if rec.EncryptedWorkBuddyDeviceToken == "" {
		return workbuddy.DeviceTokenConfig{}, nil
	}
	plain, err := s.box.Decrypt(rec.EncryptedWorkBuddyDeviceToken)
	if err != nil {
		return workbuddy.DeviceTokenConfig{}, fmt.Errorf("decrypt WorkBuddy device token config: %w", err)
	}
	return workbuddy.DecodeDeviceTokenConfig(plain)
}

func (s *Server) saveWorkBuddyDeviceTokenConfig(rec store.InstanceRecord, cfg workbuddy.DeviceTokenConfig) error {
	raw, err := workbuddy.EncodeDeviceTokenConfig(cfg)
	if err != nil {
		return err
	}
	encrypted := ""
	if raw != "" {
		encrypted, err = s.box.Encrypt(raw)
		if err != nil {
			return fmt.Errorf("encrypt WorkBuddy device token config: %w", err)
		}
	}
	if err := s.store.SetInstanceWorkBuddyDeviceToken(rec.ID, encrypted); err != nil {
		return err
	}
	rec.EncryptedWorkBuddyDeviceToken = encrypted
	s.syncWorkBuddyDeviceTokenInstance(rec)
	return nil
}

// syncWorkBuddyDeviceTokens loads every WorkBuddy instance's persisted
// device-token configuration and account profile bindings into the live
// DeviceTokenManager.
func (s *Server) syncWorkBuddyDeviceTokens() {
	if s.deviceTokens == nil || s.store == nil {
		return
	}
	records, err := s.store.ListInstanceRecords()
	if err != nil {
		s.log.Warn("load instances for WorkBuddy device token sync failed", "err", err)
		return
	}
	active := make(map[string]struct{})
	for _, rec := range records {
		if rec.Preset != "workbuddy" {
			continue
		}
		active[rec.Name] = struct{}{}
		s.syncWorkBuddyDeviceTokenInstance(rec)
	}
	// Clean up removed/renamed instances if any exist in the manager.
	s.workbuddy.mu.Lock()
	prevNames := s.workbuddy.knownInstanceNames
	s.workbuddy.knownInstanceNames = active
	s.workbuddy.mu.Unlock()
	for name := range prevNames {
		if _, ok := active[name]; !ok {
			s.deviceTokens.RemoveInstance(name)
		}
	}
}

func (s *Server) syncWorkBuddyDeviceTokenInstance(rec store.InstanceRecord) {
	if s.deviceTokens == nil || rec.Preset != "workbuddy" {
		return
	}
	cfg, err := s.decryptWorkBuddyDeviceTokenConfig(rec)
	if err != nil {
		s.log.Warn("decrypt WorkBuddy device token config", "instance", rec.Name, "err", err)
		return
	}
	accounts, err := s.decryptWorkBuddyAccounts(rec)
	if err != nil {
		s.log.Warn("decrypt WorkBuddy accounts for device token sync", "instance", rec.Name, "err", err)
		return
	}
	profiles := make(map[string]string, len(accounts))
	for _, acct := range accounts {
		uid := strings.TrimSpace(acct.Account.UID)
		if uid == "" {
			uid = workbuddy.AccountKey(acct)
		}
		if acct.DeviceTokenProfile != "" {
			profiles[uid] = acct.DeviceTokenProfile
		}
	}
	s.deviceTokens.ConfigureInstance(rec.Name, cfg, profiles)
}

func (s *Server) workBuddyDeviceTokenStatus(rec store.InstanceRecord) *workbuddy.DeviceTokenStatusView {
	accounts, err := s.decryptWorkBuddyAccounts(rec)
	if err != nil {
		s.log.Warn("decrypt WorkBuddy accounts for device token status", "instance", rec.Name, "err", err)
	}
	return s.workBuddyDeviceTokenStatusFor(rec, accounts)
}

// workBuddyDeviceTokenStatusFor builds the status view from accounts that were
// already decrypted by the caller, avoiding a redundant AES-GCM decrypt per
// instance view.
func (s *Server) workBuddyDeviceTokenStatusFor(rec store.InstanceRecord, accounts []workbuddy.StoredAuth) *workbuddy.DeviceTokenStatusView {
	if s.deviceTokens == nil || rec.Preset != "workbuddy" {
		return nil
	}
	st := s.deviceTokens.Status(rec.Name, accounts)
	return &st
}

func (s *Server) adminWorkBuddyDeviceTokenStatus(w http.ResponseWriter, r *http.Request, instanceID int64) {
	rec, err := s.workBuddyInstanceRecord(instanceID)
	if err != nil {
		s.writeWorkBuddyError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, s.workBuddyDeviceTokenStatus(*rec))
}

func (s *Server) adminWorkBuddyDeviceTokenPush(w http.ResponseWriter, r *http.Request, id *adminIdentity, instanceID int64, accountUID string) {
	rec, err := s.workBuddyInstanceRecord(instanceID)
	if err != nil {
		s.writeWorkBuddyError(w, err)
		return
	}
	var in workBuddyDeviceTokenPushInput
	// Allow up to 128 KiB JSON body to comfortably wrap a 64 KiB token.
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 128<<10)).Decode(&in); err != nil {
		writeAdminError(w, http.StatusBadRequest, "invalid JSON body")
		return
	}
	ttl := workbuddy.DeviceTokenDefaultPushTTL
	if in.TTLSeconds != nil {
		secs := *in.TTLSeconds
		if secs < 0 || time.Duration(secs)*time.Second > workbuddy.DeviceTokenMaxPushTTL {
			writeAdminError(w, http.StatusBadRequest, "ttl_seconds must be between 0 and 86400")
			return
		}
		ttl = time.Duration(secs) * time.Second
	}

	targetUID := strings.TrimSpace(accountUID)
	if targetUID != "" {
		accounts, derr := s.decryptWorkBuddyAccounts(*rec)
		if derr != nil {
			writeAdminError(w, http.StatusInternalServerError, "cannot read WorkBuddy accounts")
			return
		}
		resolved := ""
		for _, acct := range accounts {
			if acct.Account.UID == targetUID || workbuddy.AccountKey(acct) == targetUID {
				resolved = acct.Account.UID
				if resolved == "" {
					resolved = workbuddy.AccountKey(acct)
				}
				break
			}
		}
		if resolved == "" {
			writeAdminError(w, http.StatusNotFound, "WorkBuddy account not found")
			return
		}
		targetUID = resolved
	}

	if err := s.deviceTokens.PushWithPlatform(rec.Name, targetUID, in.Token, ttl, in.Platform); err != nil {
		status := http.StatusBadRequest
		if errors.Is(err, workbuddy.ErrTooManyPushedAccounts) {
			status = http.StatusTooManyRequests
		}
		writeAdminError(w, status, err.Error())
		return
	}
	s.audit(r, id.Username, "instance.workbuddy_device_token_push", rec.Name, "success")
	writeJSON(w, http.StatusOK, s.workBuddyDeviceTokenStatus(*rec))
}

// tryHandleWorkBuddyPushToken authenticates and handles
// PUT /admin/api/instances/{id}/workbuddy/device-token and
// PUT /admin/api/instances/{id}/workbuddy/accounts/{uid}/device-token when the
// caller presents a valid per-instance PushToken in Authorization: Bearer or
// X-Push-Token. Returns true when handled; otherwise returns false so normal
// admin authentication runs.
func (s *Server) tryHandleWorkBuddyPushToken(w http.ResponseWriter, r *http.Request, path string) bool {
	if s.deviceTokens == nil || r.Method != http.MethodPut || !strings.HasPrefix(path, "/instances/") {
		return false
	}
	rest := strings.TrimPrefix(path, "/instances/")
	idx := strings.Index(rest, "/workbuddy/")
	if idx <= 0 {
		return false
	}
	instanceID, err := strconv.ParseInt(rest[:idx], 10, 64)
	if err != nil || instanceID <= 0 {
		return false
	}
	action := strings.Trim(rest[idx+len("/workbuddy/"):], "/")
	accountUID := ""
	switch {
	case action == "device-token":
	case strings.HasPrefix(action, "accounts/") && strings.HasSuffix(action, "/device-token"):
		accountUID = strings.TrimSpace(strings.TrimSuffix(strings.TrimPrefix(action, "accounts/"), "/device-token"))
		if accountUID == "" || strings.Contains(accountUID, "/") {
			return false
		}
	default:
		return false
	}

	candidate := extractPushToken(r)
	if candidate == "" {
		return false
	}
	rec, err := s.workBuddyInstanceRecord(instanceID)
	if err != nil {
		return false
	}
	if !s.deviceTokens.VerifyPushToken(rec.Name, candidate) {
		return false
	}
	s.adminWorkBuddyDeviceTokenPush(w, r, &adminIdentity{Username: "workbuddy-pusher", API: true}, instanceID, accountUID)
	return true
}

func extractPushToken(r *http.Request) string {
	if v := strings.TrimSpace(r.Header.Get("X-Push-Token")); v != "" {
		return v
	}
	authz := strings.TrimSpace(r.Header.Get("Authorization"))
	if len(authz) > 7 && strings.EqualFold(authz[:7], "Bearer ") {
		return strings.TrimSpace(authz[7:])
	}
	return ""
}

func generateWorkBuddyPushToken() (string, error) {
	var raw [24]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", fmt.Errorf("generate push token: %w", err)
	}
	return "wbt_" + base64.RawURLEncoding.EncodeToString(raw[:]), nil
}

func (s *Server) adminWorkBuddyDeviceTokenClear(w http.ResponseWriter, r *http.Request, id *adminIdentity, instanceID int64, accountUID string) {
	rec, err := s.workBuddyInstanceRecord(instanceID)
	if err != nil {
		s.writeWorkBuddyError(w, err)
		return
	}
	if accountUID != "" {
		s.deviceTokens.ClearPush(rec.Name, accountUID)
	} else if r.URL.Query().Get("all") == "1" || strings.EqualFold(r.URL.Query().Get("all"), "true") {
		s.deviceTokens.ClearAllPush(rec.Name)
	} else {
		s.deviceTokens.ClearPush(rec.Name, "")
	}
	s.audit(r, id.Username, "instance.workbuddy_device_token_clear", rec.Name, "success")
	writeJSON(w, http.StatusOK, s.workBuddyDeviceTokenStatus(*rec))
}

func (s *Server) adminWorkBuddyDeviceTokenRefresh(w http.ResponseWriter, r *http.Request, id *adminIdentity, instanceID int64) {
	rec, err := s.workBuddyInstanceRecord(instanceID)
	if err != nil {
		s.writeWorkBuddyError(w, err)
		return
	}
	s.deviceTokens.TriggerRefresh(rec.Name)
	s.audit(r, id.Username, "instance.workbuddy_device_token_refresh", rec.Name, "success")
	writeJSON(w, http.StatusOK, s.workBuddyDeviceTokenStatus(*rec))
}

func (s *Server) adminWorkBuddyDeviceTokenConfig(w http.ResponseWriter, r *http.Request, id *adminIdentity, instanceID int64) {
	rec, err := s.workBuddyInstanceRecord(instanceID)
	if err != nil {
		s.writeWorkBuddyError(w, err)
		return
	}
	var in workBuddyDeviceTokenConfigInput
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10)).Decode(&in); err != nil {
		writeAdminError(w, http.StatusBadRequest, "invalid JSON body")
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
	existing, err := s.decryptWorkBuddyDeviceTokenConfig(*rec)
	if err != nil {
		s.log.Error("decrypt existing WorkBuddy device token config", "instance", rec.Name, "err", err)
		writeAdminError(w, http.StatusInternalServerError, "cannot read existing device token configuration")
		return
	}
	apiKey := existing.FeederAPIKey
	if in.ClearFeederAPIKey {
		apiKey = ""
	} else if strings.TrimSpace(in.FeederAPIKey) != "" {
		apiKey = strings.TrimSpace(in.FeederAPIKey)
	}
	pushToken := existing.PushToken
	generatedPushToken := ""
	switch {
	case in.ClearPushToken:
		pushToken = ""
	case in.GeneratePushToken:
		gen, gerr := generateWorkBuddyPushToken()
		if gerr != nil {
			s.log.Error("generate WorkBuddy push token", "instance", rec.Name, "err", gerr)
			writeAdminError(w, http.StatusInternalServerError, "failed to generate push token")
			return
		}
		pushToken = gen
		generatedPushToken = gen
	case strings.TrimSpace(in.PushToken) != "":
		pushToken = strings.TrimSpace(in.PushToken)
	}
	// Start from the existing config and override only the fields present in
	// the request, so omitted fields keep their current values instead of being
	// reset to defaults.
	next := existing
	if in.SDKEnabled != nil {
		next.SDKEnabled = *in.SDKEnabled
	}
	if in.SDKIntervalSecs != nil {
		next.SDKIntervalSecs = *in.SDKIntervalSecs
	}
	if in.ClientPlatform != nil {
		next.ClientPlatform = *in.ClientPlatform
	}
	if in.FeederURL != nil {
		next.FeederURL = *in.FeederURL
	}
	next.FeederAPIKey = apiKey
	if in.FeederDefaultProfile != nil {
		next.FeederDefaultProfile = *in.FeederDefaultProfile
	}
	if in.FeederIntervalSecs != nil {
		next.FeederIntervalSecs = *in.FeederIntervalSecs
	}
	if in.AllowPrivateFeeder != nil {
		next.AllowPrivateFeeder = *in.AllowPrivateFeeder
	}
	next.PushToken = pushToken
	if next.SDKEnabled && !s.deviceTokens.BootstrapStatus().Supported {
		writeAdminError(w, http.StatusBadRequest,
			"当前宿主机平台不支持本地内置 Turing SDK（Linux/Wine 令牌会触发 12153 吊销）；请在 macOS 或 Windows 真机上运行 llmgw workbuddy-pusher 远程推送，或配置外部 HTTP Feeder")
		return
	}

	normalized, err := next.NormalizeAndValidate()
	if err != nil {
		writeAdminError(w, http.StatusBadRequest, err.Error())
		return
	}
	if err := s.saveWorkBuddyDeviceTokenConfig(*rec, normalized); err != nil {
		s.log.Error("save WorkBuddy device token config", "instance", rec.Name, "err", err)
		writeAdminError(w, http.StatusInternalServerError, "failed to save device token configuration")
		return
	}
	s.audit(r, id.Username, "instance.workbuddy_device_token_config", rec.Name, "success")
	writeJSON(w, http.StatusOK, workBuddyDeviceTokenConfigResponse{
		DeviceTokenStatusView: s.workBuddyDeviceTokenStatus(*rec),
		GeneratedPushToken:    generatedPushToken,
	})
}

func (s *Server) adminWorkBuddyDeviceTokenBootstrap(w http.ResponseWriter, r *http.Request, id *adminIdentity, instanceID int64) {
	rec, err := s.workBuddyInstanceRecord(instanceID)
	if err != nil {
		s.writeWorkBuddyError(w, err)
		return
	}
	var in workBuddyDeviceTokenBootstrapInput
	if r.Body != nil {
		if derr := json.NewDecoder(http.MaxBytesReader(w, r.Body, 16<<10)).Decode(&in); derr != nil && !errors.Is(derr, io.EOF) {
			writeAdminError(w, http.StatusBadRequest, "invalid JSON body")
			return
		}
	}
	enableSDK := in.EnableSDK == nil || *in.EnableSDK

	enableSDKConfig := func() {
		if !enableSDK {
			return
		}
		lock := s.workbuddy.instanceLock(instanceID)
		lock.Lock()
		latest, lerr := s.workBuddyInstanceRecord(instanceID)
		if lerr == nil {
			cfg, derr := s.decryptWorkBuddyDeviceTokenConfig(*latest)
			if derr != nil {
				s.log.Warn("decrypt WorkBuddy device token config during bootstrap", "instance", latest.Name, "err", derr)
			} else if !cfg.SDKEnabled {
				cfg.SDKEnabled = true
				if serr := s.saveWorkBuddyDeviceTokenConfig(*latest, cfg); serr != nil {
					s.log.Warn("enable SDK during bootstrap failed", "instance", latest.Name, "err", serr)
				}
			}
		}
		lock.Unlock()
	}

	syncMode := r.URL.Query().Get("sync") == "1" || strings.EqualFold(r.URL.Query().Get("sync"), "true")
	if syncMode {
		ctx, cancel := context.WithTimeout(r.Context(), 5*time.Minute)
		defer cancel()
		if _, berr := s.deviceTokens.Bootstrap(ctx, in.Force); berr != nil {
			s.audit(r, id.Username, "instance.workbuddy_device_token_bootstrap", rec.Name, "failure")
			writeAdminError(w, http.StatusBadGateway, berr.Error())
			return
		}
		enableSDKConfig()
		s.deviceTokens.TriggerRefresh(rec.Name)
		s.audit(r, id.Username, "instance.workbuddy_device_token_bootstrap", rec.Name, "success")
		writeJSON(w, http.StatusOK, s.workBuddyDeviceTokenStatus(*rec))
		return
	}

	instanceName := rec.Name
	force := in.Force
	s.workbuddy.spawnLong(func(ctx context.Context) {
		if _, berr := s.deviceTokens.Bootstrap(ctx, force); berr != nil {
			s.log.Warn("WorkBuddy official SDK bootstrap failed", "instance", instanceName, "err", berr)
			return
		}
		enableSDKConfig()
		s.deviceTokens.TriggerRefresh(instanceName)
	})
	s.audit(r, id.Username, "instance.workbuddy_device_token_bootstrap", rec.Name, "success")
	writeJSON(w, http.StatusAccepted, s.workBuddyDeviceTokenStatus(*rec))
}

func (s *Server) adminWorkBuddySetAccountProfile(w http.ResponseWriter, r *http.Request, id *adminIdentity, instanceID int64, accountID string) {
	rec, err := s.workBuddyInstanceRecord(instanceID)
	if err != nil {
		s.writeWorkBuddyError(w, err)
		return
	}
	var in workBuddyAccountProfileInput
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 16<<10)).Decode(&in); err != nil {
		writeAdminError(w, http.StatusBadRequest, "invalid JSON body")
		return
	}
	rawProfile := strings.TrimSpace(in.Profile)
	if rawProfile != "" && workbuddy.SanitizeDeviceTokenKey(rawProfile) == "" {
		writeAdminError(w, http.StatusBadRequest, "profile must contain only [A-Za-z0-9._-] without '..'")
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
		s.log.Error("decrypt WorkBuddy auth before profile update", "instance", rec.Name, "err", err)
		writeAdminError(w, http.StatusInternalServerError, "cannot read WorkBuddy login state")
		return
	}
	found := false
	for i := range accounts {
		if accounts[i].Account.UID == accountID || workbuddy.AccountKey(accounts[i]) == accountID {
			accounts[i].DeviceTokenProfile = rawProfile
			found = true
			break
		}
	}
	if !found {
		writeAdminError(w, http.StatusNotFound, "WorkBuddy account not found")
		return
	}
	if err := s.saveWorkBuddyAccounts(*rec, accounts); err != nil {
		s.log.Error("save WorkBuddy accounts after profile update", "instance", rec.Name, "err", err)
		writeAdminError(w, http.StatusInternalServerError, "failed to update WorkBuddy account profile")
		return
	}
	s.audit(r, id.Username, "instance.workbuddy_account_profile", rec.Name, "success")
	if updated, gerr := s.store.GetInstanceRecord(instanceID); gerr == nil {
		rec = updated
	}
	writeJSON(w, http.StatusOK, s.workBuddyAuthView(*rec))
}

// StartWorkBuddyDeviceTokens runs the background WorkBuddy X-Device-Token
// managers (built-in official SDK runner and external HTTP Feeder) until ctx
// is canceled.
func (s *Server) StartWorkBuddyDeviceTokens(ctx context.Context) {
	if s.deviceTokens == nil {
		return
	}
	s.syncWorkBuddyDeviceTokens()
	s.deviceTokens.Run(ctx)
}
