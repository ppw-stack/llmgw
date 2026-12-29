package workbuddy

import (
	"context"
	"crypto/subtle"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/pw/llmgw/internal/preset"
)

const (
	// DefaultDeviceTokenMaxLen bounds X-Device-Token values at 64 KiB.
	// Real 5.13.x v3 tokens can reach 22-30 KiB depending on host software
	// inventory, so a 4 KiB cap would reject valid tokens.
	DefaultDeviceTokenMaxLen = 65536
	// DeviceTokenStaleAfter marks tokens older than 5 minutes as stale
	// (official SDK tokens expire after ~10 minutes and refresh every 5).
	DeviceTokenStaleAfter = 5 * time.Minute
	// DeviceTokenDefaultPushTTL is the default lifetime for pushed tokens when
	// the caller does not specify ttl_seconds.
	DeviceTokenDefaultPushTTL = 10 * time.Minute
	// DeviceTokenMaxPushTTL caps the TTL of memory-pushed tokens.
	DeviceTokenMaxPushTTL = 24 * time.Hour
	// DeviceTokenMaxPushedUIDs caps per-account pushed slots per instance.
	DeviceTokenMaxPushedUIDs = 2048

	// DeviceTokenDefaultSDKInterval is the default refresh cadence for the
	// built-in managed Turing SDK runner (4 minutes, leaving 1 minute margin).
	DeviceTokenDefaultSDKInterval = 4 * time.Minute
	// DeviceTokenMinSDKInterval is the minimum allowed SDK refresh interval.
	DeviceTokenMinSDKInterval = 60 * time.Second
	// DeviceTokenMaxSDKInterval is the maximum allowed SDK refresh interval.
	DeviceTokenMaxSDKInterval = 10 * time.Minute
	// DeviceTokenSDKTokenTTL bounds how long a token minted by the built-in
	// SDK remains usable if background refreshes stop succeeding.
	DeviceTokenSDKTokenTTL = 15 * time.Minute
	// DeviceTokenSDKRetryDelay is the retry backoff after a failed SDK run.
	DeviceTokenSDKRetryDelay = time.Minute

	// DeviceTokenDefaultFeederInterval is the default HTTP Feeder poll cadence.
	DeviceTokenDefaultFeederInterval = 2 * time.Minute
	// DeviceTokenMinFeederInterval is the minimum allowed HTTP Feeder cadence.
	DeviceTokenMinFeederInterval = 15 * time.Second
	// DeviceTokenMaxFeederInterval is the maximum allowed HTTP Feeder cadence.
	DeviceTokenMaxFeederInterval = 10 * time.Minute
	// DeviceTokenFeederTokenTTL bounds how long a token fetched from an HTTP
	// Feeder stays valid in memory if the feeder becomes unreachable.
	DeviceTokenFeederTokenTTL = 15 * time.Minute
	// DeviceTokenFeederRetryDelay is the retry backoff after a failed poll.
	DeviceTokenFeederRetryDelay = 30 * time.Second

	// defaultTokenSlotKey is the internal map key for the instance-wide
	// default SDK/Feeder token slot (non-profile).
	defaultTokenSlotKey = ""
)

var (
	// ErrDeviceTokenTooLarge is returned when a device token exceeds
	// DefaultDeviceTokenMaxLen bytes.
	ErrDeviceTokenTooLarge = errors.New("device token exceeds 64 KiB limit")
	// ErrDeviceTokenInvalid is returned when a device token is empty or
	// contains whitespace/control characters unsafe for HTTP headers.
	ErrDeviceTokenInvalid = errors.New("device token must be single-line visible ASCII")
	// ErrTooManyPushedAccounts is returned when an instance exceeds
	// DeviceTokenMaxPushedUIDs per-account pushed slots.
	ErrTooManyPushedAccounts = errors.New("too many per-account pushed device tokens")
)

// DeviceTokenConfig holds the persisted per-instance X-Device-Token
// acquisition configuration. It is stored encrypted at rest because
// FeederAPIKey is a secret.
type DeviceTokenConfig struct {
	// SDKEnabled enables the built-in managed Turing SDK runner, which
	// downloads and runs the official SDK inside <dataDir>/turing-sdk/.
	SDKEnabled bool `json:"sdk_enabled,omitempty"`
	// SDKIntervalSecs overrides the SDK refresh cadence (60..600s, default 240).
	SDKIntervalSecs int `json:"sdk_interval_secs,omitempty"`
	// ClientPlatform optionally overrides X-Client-Platform ("windows" or
	// "macos"). Empty chooses automatically ("macos" on native macOS SDK,
	// otherwise "windows").
	ClientPlatform string `json:"client_platform,omitempty"`

	// FeederURL points at an optional external HTTP Feeder compatible with
	// turing-feeder (GET /token and GET /token/<profile>).
	FeederURL string `json:"feeder_url,omitempty"`
	// FeederAPIKey is the optional bearer / X-Feeder-Key secret sent to FeederURL.
	FeederAPIKey string `json:"feeder_api_key,omitempty"`
	// FeederDefaultProfile selects the profile fetched for the instance
	// default slot when FeederURL is configured. Empty fetches GET /token.
	FeederDefaultProfile string `json:"feeder_default_profile,omitempty"`
	// FeederIntervalSecs overrides the HTTP Feeder poll cadence (15..600s,
	// default 120).
	FeederIntervalSecs int `json:"feeder_interval_secs,omitempty"`
	// AllowPrivateFeeder permits FeederURL to resolve to loopback or private
	// network addresses (for example a Docker sidecar or localhost service).
	AllowPrivateFeeder bool `json:"allow_private_feeder,omitempty"`

	// PushToken is an optional per-instance bearer secret that authenticates
	// remote native pushers (llmgw workbuddy-pusher on macOS/Windows) to call
	// PUT /admin/api/instances/{id}/workbuddy/device-token without admin
	// credentials. Stored encrypted at rest.
	PushToken string `json:"push_token,omitempty"`
}

// Empty reports whether no automated source or push token is configured.
func (c DeviceTokenConfig) Empty() bool {
	return !c.SDKEnabled &&
		strings.TrimSpace(c.FeederURL) == "" &&
		strings.TrimSpace(c.FeederAPIKey) == "" &&
		strings.TrimSpace(c.FeederDefaultProfile) == "" &&
		strings.TrimSpace(c.ClientPlatform) == "" &&
		strings.TrimSpace(c.PushToken) == "" &&
		c.SDKIntervalSecs == 0 &&
		c.FeederIntervalSecs == 0 &&
		!c.AllowPrivateFeeder
}

// NormalizeAndValidate trims fields, checks bounds, and returns a normalized
// copy of c.
func (c DeviceTokenConfig) NormalizeAndValidate() (DeviceTokenConfig, error) {
	out := c
	out.ClientPlatform = strings.ToLower(strings.TrimSpace(out.ClientPlatform))
	switch out.ClientPlatform {
	case "", "windows", "macos":
	default:
		return DeviceTokenConfig{}, fmt.Errorf("client_platform must be empty, \"windows\", or \"macos\"")
	}
	if out.SDKIntervalSecs != 0 {
		d := time.Duration(out.SDKIntervalSecs) * time.Second
		if d < DeviceTokenMinSDKInterval || d > DeviceTokenMaxSDKInterval {
			return DeviceTokenConfig{}, fmt.Errorf("sdk_interval_secs must be between %d and %d",
				int(DeviceTokenMinSDKInterval/time.Second), int(DeviceTokenMaxSDKInterval/time.Second))
		}
	}
	out.FeederURL = strings.TrimRight(strings.TrimSpace(out.FeederURL), "/")
	if out.FeederURL != "" {
		u, err := url.Parse(out.FeederURL)
		if err != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") {
			return DeviceTokenConfig{}, fmt.Errorf("feeder_url must be a valid http or https URL")
		}
		if u.User != nil {
			return DeviceTokenConfig{}, fmt.Errorf("feeder_url must not embed credentials; use feeder_api_key instead")
		}
	}
	out.FeederAPIKey = strings.TrimSpace(out.FeederAPIKey)
	out.PushToken = strings.TrimSpace(out.PushToken)
	out.FeederDefaultProfile = strings.TrimSpace(out.FeederDefaultProfile)
	if out.FeederDefaultProfile != "" && SanitizeDeviceTokenKey(out.FeederDefaultProfile) == "" {
		return DeviceTokenConfig{}, fmt.Errorf("feeder_default_profile must contain only [A-Za-z0-9._-] without '..'")
	}
	if out.FeederIntervalSecs != 0 {
		d := time.Duration(out.FeederIntervalSecs) * time.Second
		if d < DeviceTokenMinFeederInterval || d > DeviceTokenMaxFeederInterval {
			return DeviceTokenConfig{}, fmt.Errorf("feeder_interval_secs must be between %d and %d",
				int(DeviceTokenMinFeederInterval/time.Second), int(DeviceTokenMaxFeederInterval/time.Second))
		}
	}
	return out, nil
}

func (c DeviceTokenConfig) sdkInterval() time.Duration {
	if c.SDKIntervalSecs > 0 {
		return time.Duration(c.SDKIntervalSecs) * time.Second
	}
	return DeviceTokenDefaultSDKInterval
}

func (c DeviceTokenConfig) feederInterval() time.Duration {
	if c.FeederIntervalSecs > 0 {
		return time.Duration(c.FeederIntervalSecs) * time.Second
	}
	return DeviceTokenDefaultFeederInterval
}

// DeviceTokenResolver is consulted on the hot request path (control-plane and
// data-plane) to resolve X-Device-Token and X-Client-Platform without blocking
// on network or subprocess I/O.
type DeviceTokenResolver interface {
	ResolveDeviceToken(instanceName, uid, profile string) (token string, source string)
	ResolveClientPlatform(instanceName string) string
}

// CleanDeviceToken normalizes and validates a raw token string. It accepts
// either plain text ("v3:...") or a JSON object containing "token" or
// "device_token".
func CleanDeviceToken(raw string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", ErrDeviceTokenInvalid
	}
	if strings.HasPrefix(trimmed, "{") {
		var obj struct {
			Token       string `json:"token"`
			DeviceToken string `json:"device_token"`
		}
		if err := json.Unmarshal([]byte(trimmed), &obj); err != nil {
			return "", fmt.Errorf("%w: invalid JSON payload", ErrDeviceTokenInvalid)
		}
		if s := strings.TrimSpace(obj.Token); s != "" {
			trimmed = s
		} else if s := strings.TrimSpace(obj.DeviceToken); s != "" {
			trimmed = s
		} else {
			return "", ErrDeviceTokenInvalid
		}
	}
	if len(trimmed) > DefaultDeviceTokenMaxLen {
		return "", ErrDeviceTokenTooLarge
	}
	if !ValidDeviceToken(trimmed) {
		return "", ErrDeviceTokenInvalid
	}
	return trimmed, nil
}

// ValidDeviceToken reports whether tok is safe to send in an HTTP header:
// non-empty and consisting exclusively of visible ASCII (0x21..0x7e).
func ValidDeviceToken(tok string) bool {
	if tok == "" {
		return false
	}
	for i := 0; i < len(tok); i++ {
		if tok[i] < 0x21 || tok[i] > 0x7e {
			return false
		}
	}
	return true
}

// SanitizeDeviceTokenKey validates a UID or Feeder/Wine profile identifier so
// it can safely be used in URL path segments and managed directory names.
func SanitizeDeviceTokenKey(key string) string {
	key = strings.TrimSpace(key)
	if key == "" || len(key) > 128 || strings.Contains(key, "..") || key == "." {
		return ""
	}
	for i := 0; i < len(key); i++ {
		c := key[i]
		if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') ||
			(c >= '0' && c <= '9') || c == '_' || c == '-' || c == '.' {
			continue
		}
		return ""
	}
	return key
}

// MaskDeviceToken returns a redacted prefix of tok (at most 4 visible chars).
func MaskDeviceToken(tok string) string {
	if tok == "" {
		return ""
	}
	if len(tok) <= 4 {
		return "…"
	}
	return tok[:4] + "…"
}

type cachedDeviceToken struct {
	token     string
	platform  string // optional "macos" or "windows" advertised by pusher
	updatedAt time.Time
	expiresAt time.Time // zero means no hard expiration
}

func (e *cachedDeviceToken) validAt(now time.Time) bool {
	if e == nil || e.token == "" {
		return false
	}
	if !e.expiresAt.IsZero() && !now.Before(e.expiresAt) {
		return false
	}
	return true
}

func (e *cachedDeviceToken) staleAt(now time.Time) bool {
	if e == nil || e.updatedAt.IsZero() {
		return false
	}
	return now.Sub(e.updatedAt) > DeviceTokenStaleAfter
}

type runnerRuntimeState struct {
	lastAttempt time.Time
	lastSuccess time.Time
	nextAttempt time.Time
	lastError   string
	running     bool
}

type deviceTokenInstanceState struct {
	config          DeviceTokenConfig
	accountProfiles map[string]string // uid -> profile

	pushGlobal *cachedDeviceToken
	pushByUID  map[string]*cachedDeviceToken

	sdkTokens    map[string]*cachedDeviceToken // "" (default) or profile -> token
	sdkRun       runnerRuntimeState
	feederTokens map[string]*cachedDeviceToken // "" (default) or profile -> token
	feederRun    runnerRuntimeState
}

// DeviceTokenConfigView is the redacted configuration returned by the admin API.
type DeviceTokenConfigView struct {
	SDKEnabled           bool   `json:"sdk_enabled"`
	SDKIntervalSecs      int    `json:"sdk_interval_secs"`
	ClientPlatform       string `json:"client_platform,omitempty"`
	EffectivePlatform    string `json:"effective_platform"`
	FeederURL            string `json:"feeder_url,omitempty"`
	FeederHasKey         bool   `json:"feeder_has_key"`
	FeederDefaultProfile string `json:"feeder_default_profile,omitempty"`
	FeederIntervalSecs   int    `json:"feeder_interval_secs"`
	AllowPrivateFeeder   bool   `json:"allow_private_feeder"`
	HasPushToken         bool   `json:"has_push_token"`
}

// DeviceTokenRunnerStatus describes the redacted state of a background token
// producer (built-in SDK runner or HTTP Feeder).
type DeviceTokenRunnerStatus struct {
	Enabled       bool   `json:"enabled"`
	Running       bool   `json:"running,omitempty"`
	LastAttemptAt string `json:"last_attempt_at,omitempty"`
	LastSuccessAt string `json:"last_success_at,omitempty"`
	NextAttemptAt string `json:"next_attempt_at,omitempty"`
	LastError     string `json:"last_error,omitempty"`
}

// ManagedSDKInfo records metadata of the downloaded Turing SDK bundle stored
// under <dataDir>/turing-sdk/manifest.json.
type ManagedSDKInfo struct {
	Installed      bool   `json:"installed"`
	Platform       string `json:"platform,omitempty"`
	WorkBuddyVer   string `json:"workbuddy_version,omitempty"`
	NodeVersion    string `json:"node_version,omitempty"`
	Variant        string `json:"variant,omitempty"`
	InstalledAt    string `json:"installed_at,omitempty"`
	WorkBuddySHA   string `json:"workbuddy_sha256,omitempty"`
	NodeSHA        string `json:"node_sha256,omitempty"`
	UsesWine       bool   `json:"uses_wine,omitempty"`
	PumpCompiled   bool   `json:"pump_compiled,omitempty"`
	SDKDir         string `json:"-"`
	NodeBinaryPath string `json:"-"`
	PumpNodePath   string `json:"-"`
}

// BootstrapStatusView reports the current download/initialization status of
// the managed Turing SDK.
type BootstrapStatusView struct {
	State       string          `json:"state"` // idle / downloading_sdk / extracting_sdk / downloading_node / initializing / ready / error
	Message     string          `json:"message,omitempty"`
	Error       string          `json:"error,omitempty"`
	UpdatedAt   string          `json:"updated_at,omitempty"`
	Supported   bool            `json:"supported"`
	HostOS      string          `json:"host_os"`
	HostArch    string          `json:"host_arch"`
	MissingDeps []string        `json:"missing_deps,omitempty"`
	ManagedSDK  *ManagedSDKInfo `json:"managed_sdk,omitempty"`
}

// AccountDeviceTokenStatus is the redacted per-account X-Device-Token status.
type AccountDeviceTokenStatus struct {
	UID         string `json:"uid"`
	Profile     string `json:"profile,omitempty"`
	Ready       bool   `json:"ready"`
	Stale       bool   `json:"stale,omitempty"`
	Source      string `json:"source"` // push_account / feeder_profile / sdk_profile / push_global / sdk / feeder / none
	Isolated    bool   `json:"isolated,omitempty"`
	TokenPrefix string `json:"token_prefix,omitempty"`
	TokenLen    int    `json:"token_len,omitempty"`
	UpdatedAt   string `json:"updated_at,omitempty"`
	ExpiresAt   string `json:"expires_at,omitempty"`
}

// DeviceTokenStatusView is the redacted instance-level X-Device-Token status.
type DeviceTokenStatusView struct {
	Mode           string                     `json:"mode"`   // sdk / feeder / push_global / push_account / none
	Source         string                     `json:"source"` // sdk / feeder / push / none
	Ready          bool                       `json:"ready"`
	Stale          bool                       `json:"stale,omitempty"`
	TokenPrefix    string                     `json:"token_prefix,omitempty"`
	TokenLen       int                        `json:"token_len,omitempty"`
	UpdatedAt      string                     `json:"updated_at,omitempty"`
	ExpiresAt      string                     `json:"expires_at,omitempty"`
	PushedAccounts int                        `json:"pushed_accounts"`
	Config         DeviceTokenConfigView      `json:"config"`
	SDK            *DeviceTokenRunnerStatus   `json:"sdk,omitempty"`
	Feeder         *DeviceTokenRunnerStatus   `json:"feeder,omitempty"`
	Bootstrap      BootstrapStatusView        `json:"bootstrap"`
	Accounts       []AccountDeviceTokenStatus `json:"accounts,omitempty"`
}

// DeviceTokenManager manages X-Device-Token acquisition, caching, and
// resolution for every WorkBuddy instance.
type DeviceTokenManager struct {
	dataDir string
	log     *slog.Logger
	now     func() time.Time

	mu        sync.RWMutex
	instances map[string]*deviceTokenInstanceState

	// bootstrap holds the global state of the managed SDK under
	// <dataDir>/turing-sdk/.
	bootstrapMu    sync.RWMutex
	bootstrapState string
	bootstrapMsg   string
	bootstrapErr   string
	bootstrapAt    time.Time
	managedSDK     *ManagedSDKInfo
	bootstrapSem   chan struct{}

	// wakeCh signals background SDK/Feeder runners that configuration changed
	// or an immediate refresh was requested.
	wakeCh chan struct{}

	// Overridable fields for tests.
	downloadClient        *http.Client
	updateFeedBaseURL     string
	allowedDownloadPrefix string
	nodeDistBaseURL       string
	hostOS                string
	hostArch              string
	sdkExecFn             func(ctx context.Context, req sdkExecRequest) (string, error)
}

// NewDeviceTokenManager creates a DeviceTokenManager storing downloaded SDK
// assets under filepath.Join(dataDir, "turing-sdk").
func NewDeviceTokenManager(dataDir string, log *slog.Logger) *DeviceTokenManager {
	if log == nil {
		log = slog.Default()
	}
	m := &DeviceTokenManager{
		dataDir:               strings.TrimSpace(dataDir),
		log:                   log,
		now:                   time.Now,
		instances:             make(map[string]*deviceTokenInstanceState),
		bootstrapState:        "idle",
		bootstrapSem:          make(chan struct{}, 1),
		wakeCh:                make(chan struct{}, 1),
		downloadClient:        &http.Client{Timeout: 5 * time.Minute},
		updateFeedBaseURL:     officialWorkBuddyUpdateURL,
		allowedDownloadPrefix: officialWorkBuddyDownloadPrefix,
		nodeDistBaseURL:       officialNodeDistBaseURL,
		hostOS:                runtime.GOOS,
		hostArch:              runtime.GOARCH,
	}
	if info, err := m.loadManagedSDKManifest(); err == nil && info != nil && info.Installed {
		m.managedSDK = info
		m.bootstrapState = "ready"
	}
	return m
}

func (m *DeviceTokenManager) managedRootDir() string {
	base := m.dataDir
	if base == "" {
		base = "."
	}
	return filepath.Join(base, "turing-sdk")
}

func (m *DeviceTokenManager) wake() {
	select {
	case m.wakeCh <- struct{}{}:
	default:
	}
}

func (m *DeviceTokenManager) ensureInstanceLocked(instanceName string) *deviceTokenInstanceState {
	st := m.instances[instanceName]
	if st == nil {
		st = &deviceTokenInstanceState{
			accountProfiles: make(map[string]string),
			pushByUID:       make(map[string]*cachedDeviceToken),
			sdkTokens:       make(map[string]*cachedDeviceToken),
			feederTokens:    make(map[string]*cachedDeviceToken),
		}
		m.instances[instanceName] = st
	}
	return st
}

// ConfigureInstance installs or updates one instance's X-Device-Token
// configuration and account profile bindings. It takes effect immediately.
func (m *DeviceTokenManager) ConfigureInstance(instanceName string, cfg DeviceTokenConfig, accountProfiles map[string]string) {
	if m == nil || strings.TrimSpace(instanceName) == "" {
		return
	}
	m.mu.Lock()
	st := m.ensureInstanceLocked(instanceName)
	prev := st.config
	st.config = cfg

	nextProfiles := make(map[string]string, len(accountProfiles))
	for uid, profile := range accountProfiles {
		u := strings.TrimSpace(uid)
		p := SanitizeDeviceTokenKey(profile)
		if u != "" && p != "" {
			nextProfiles[u] = p
		}
	}
	profilesChanged := len(nextProfiles) != len(st.accountProfiles)
	if !profilesChanged {
		for k, v := range nextProfiles {
			if st.accountProfiles[k] != v {
				profilesChanged = true
				break
			}
		}
	}
	st.accountProfiles = nextProfiles

	sdkChanged := prev.SDKEnabled != cfg.SDKEnabled || prev.SDKIntervalSecs != cfg.SDKIntervalSecs
	feederChanged := prev.FeederURL != cfg.FeederURL ||
		prev.FeederAPIKey != cfg.FeederAPIKey ||
		prev.FeederDefaultProfile != cfg.FeederDefaultProfile ||
		prev.FeederIntervalSecs != cfg.FeederIntervalSecs ||
		prev.AllowPrivateFeeder != cfg.AllowPrivateFeeder

	if sdkChanged || (cfg.SDKEnabled && profilesChanged) {
		st.sdkRun.nextAttempt = time.Time{}
		st.sdkRun.lastError = ""
		if !cfg.SDKEnabled {
			st.sdkTokens = make(map[string]*cachedDeviceToken)
		}
	}
	if feederChanged || (cfg.FeederURL != "" && profilesChanged) {
		st.feederRun.nextAttempt = time.Time{}
		st.feederRun.lastError = ""
		if cfg.FeederURL == "" {
			st.feederTokens = make(map[string]*cachedDeviceToken)
		}
	}
	m.mu.Unlock()

	if cfg.SDKEnabled || cfg.FeederURL != "" {
		m.wake()
	}
}

// RemoveInstance deletes all in-memory token state for an instance.
func (m *DeviceTokenManager) RemoveInstance(instanceName string) {
	if m == nil {
		return
	}
	m.mu.Lock()
	delete(m.instances, instanceName)
	m.mu.Unlock()
}

// Push stores a validated X-Device-Token in memory for either the whole
// instance (uid == "") or one account (uid != ""). ttl == 0 means no hard
// expiration (still marked stale after DeviceTokenStaleAfter).
func (m *DeviceTokenManager) Push(instanceName, uid, rawToken string, ttl time.Duration) error {
	return m.PushWithPlatform(instanceName, uid, rawToken, ttl, "")
}

// PushWithPlatform stores a validated X-Device-Token along with an optional
// client platform hint ("macos" or "windows") so the gateway can align
// X-Client-Platform / x-stainless-os / x-stainless-arch with the pushing host.
func (m *DeviceTokenManager) PushWithPlatform(instanceName, uid, rawToken string, ttl time.Duration, platform string) error {
	if m == nil {
		return errors.New("device token manager is nil")
	}
	instanceName = strings.TrimSpace(instanceName)
	if instanceName == "" {
		return errors.New("instance name is required")
	}
	if ttl < 0 || ttl > DeviceTokenMaxPushTTL {
		return fmt.Errorf("ttl_seconds must be between 0 and %d", int(DeviceTokenMaxPushTTL/time.Second))
	}
	platform = strings.ToLower(strings.TrimSpace(platform))
	switch platform {
	case "", "windows", "macos":
	default:
		return errors.New("platform must be empty, \"windows\", or \"macos\"")
	}
	tok, err := CleanDeviceToken(rawToken)
	if err != nil {
		return err
	}
	uid = strings.TrimSpace(uid)
	if uid != "" && SanitizeDeviceTokenKey(uid) == "" {
		return errors.New("invalid account uid")
	}
	now := m.now()
	var exp time.Time
	if ttl > 0 {
		exp = now.Add(ttl)
	}
	entry := &cachedDeviceToken{token: tok, platform: platform, updatedAt: now, expiresAt: exp}

	m.mu.Lock()
	defer m.mu.Unlock()
	st := m.ensureInstanceLocked(instanceName)
	if uid == "" {
		st.pushGlobal = entry
		return nil
	}
	// Prune expired entries before enforcing the per-instance cap.
	for k, v := range st.pushByUID {
		if !v.validAt(now) {
			delete(st.pushByUID, k)
		}
	}
	if _, exists := st.pushByUID[uid]; !exists && len(st.pushByUID) >= DeviceTokenMaxPushedUIDs {
		return ErrTooManyPushedAccounts
	}
	st.pushByUID[uid] = entry
	return nil
}

// ClearPush removes one pushed token (uid == "" clears the instance global
// pushed slot).
func (m *DeviceTokenManager) ClearPush(instanceName, uid string) {
	if m == nil {
		return
	}
	uid = strings.TrimSpace(uid)
	m.mu.Lock()
	defer m.mu.Unlock()
	st := m.instances[instanceName]
	if st == nil {
		return
	}
	if uid == "" {
		st.pushGlobal = nil
	} else {
		delete(st.pushByUID, uid)
	}
}

// ClearAllPush removes both the global and every per-account pushed token of
// an instance.
func (m *DeviceTokenManager) ClearAllPush(instanceName string) {
	if m == nil {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	st := m.instances[instanceName]
	if st == nil {
		return
	}
	st.pushGlobal = nil
	st.pushByUID = make(map[string]*cachedDeviceToken)
}

// TriggerRefresh schedules an immediate refresh for an instance's built-in SDK
// runner and HTTP Feeder and prunes expired pushed entries.
func (m *DeviceTokenManager) TriggerRefresh(instanceName string) {
	if m == nil {
		return
	}
	now := m.now()
	m.mu.Lock()
	if st := m.instances[instanceName]; st != nil {
		if !st.pushGlobal.validAt(now) {
			st.pushGlobal = nil
		}
		for k, v := range st.pushByUID {
			if !v.validAt(now) {
				delete(st.pushByUID, k)
			}
		}
		st.sdkRun.nextAttempt = time.Time{}
		st.feederRun.nextAttempt = time.Time{}
	}
	m.mu.Unlock()
	m.wake()
}

// VerifyPushToken reports whether candidate matches the configured per-instance
// PushToken in constant time. Returns false if no push token is configured.
func (m *DeviceTokenManager) VerifyPushToken(instanceName, candidate string) bool {
	if m == nil {
		return false
	}
	candidate = strings.TrimSpace(candidate)
	if candidate == "" {
		return false
	}
	m.mu.RLock()
	st := m.instances[instanceName]
	var want string
	if st != nil {
		want = st.config.PushToken
	}
	m.mu.RUnlock()
	if want == "" {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(want), []byte(candidate)) == 1
}

// ResolveClientPlatform returns the X-Client-Platform header value to send for
// one WorkBuddy instance.
func (m *DeviceTokenManager) ResolveClientPlatform(instanceName string) string {
	if m == nil {
		return preset.WorkBuddyClientPlatform
	}
	now := m.now()
	m.mu.RLock()
	defer m.mu.RUnlock()
	st := m.instances[instanceName]
	var cfg DeviceTokenConfig
	if st != nil {
		cfg = st.config
	}
	return m.effectivePlatformLocked(st, cfg, now)
}

// ResolveDeviceToken returns the X-Device-Token and source tag for one
// outbound request. It never performs network or subprocess I/O.
//
// Resolution priority (highest to lowest):
//  1. Per-account memory push (uid != "")
//  2. Per-account dedicated profile (profile != ""; strict no-fallback to global)
//     - HTTP Feeder profile cache (when FeederURL is configured)
//     - Built-in Wine SDK per-profile cache (when SDKEnabled on Linux/Wine)
//  3. Instance global memory push
//  4. Instance built-in managed SDK default slot
//  5. Instance default HTTP Feeder slot
func (m *DeviceTokenManager) ResolveDeviceToken(instanceName, uid, profile string) (string, string) {
	entry, source := m.resolveEntry(instanceName, uid, profile, m.now())
	if entry == nil {
		return "", ""
	}
	return entry.token, source
}

func (m *DeviceTokenManager) resolveEntry(instanceName, uid, profile string, now time.Time) (*cachedDeviceToken, string) {
	if m == nil {
		return nil, ""
	}
	uid = strings.TrimSpace(uid)
	profile = SanitizeDeviceTokenKey(profile)

	m.mu.RLock()
	defer m.mu.RUnlock()
	st := m.instances[instanceName]
	if st == nil {
		return nil, ""
	}

	// 1. Per-account pushed token always wins for that account.
	if uid != "" {
		if e := st.pushByUID[uid]; e.validAt(now) {
			return e, "push_account"
		}
	}

	// 2. Per-account dedicated profile: strict isolation (never fall back to
	// global shared token when a profile was explicitly assigned).
	if profile != "" {
		if st.config.FeederURL != "" {
			if e := st.feederTokens[profile]; e.validAt(now) {
				return e, "feeder_profile"
			}
		}
		return nil, ""
	}

	// 3. Instance global pushed token.
	if st.pushGlobal.validAt(now) {
		return st.pushGlobal, "push_global"
	}

	// 4. Built-in managed SDK default slot.
	if st.config.SDKEnabled {
		if e := st.sdkTokens[defaultTokenSlotKey]; e.validAt(now) {
			return e, "sdk"
		}
	}

	// 5. Default HTTP Feeder slot.
	if st.config.FeederURL != "" {
		if e := st.feederTokens[defaultTokenSlotKey]; e.validAt(now) {
			return e, "feeder"
		}
	}
	return nil, ""
}

// Status builds a redacted snapshot of one instance's X-Device-Token state.
func (m *DeviceTokenManager) Status(instanceName string, accounts []StoredAuth) DeviceTokenStatusView {
	now := m.now()
	var view DeviceTokenStatusView
	view.Mode = "none"
	view.Source = "none"
	view.Bootstrap = m.BootstrapStatus()

	m.mu.RLock()
	st := m.instances[instanceName]
	var cfg DeviceTokenConfig
	if st != nil {
		cfg = st.config
	}
	view.Config = DeviceTokenConfigView{
		SDKEnabled:           cfg.SDKEnabled,
		SDKIntervalSecs:      int(cfg.sdkInterval() / time.Second),
		ClientPlatform:       cfg.ClientPlatform,
		EffectivePlatform:    m.effectivePlatformLocked(st, cfg, now),
		FeederURL:            cfg.FeederURL,
		FeederHasKey:         cfg.FeederAPIKey != "",
		FeederDefaultProfile: cfg.FeederDefaultProfile,
		FeederIntervalSecs:   int(cfg.feederInterval() / time.Second),
		AllowPrivateFeeder:   cfg.AllowPrivateFeeder,
		HasPushToken:         cfg.PushToken != "",
	}

	if st != nil {
		for _, e := range st.pushByUID {
			if e.validAt(now) {
				view.PushedAccounts++
			}
		}
		if cfg.SDKEnabled || !st.sdkRun.lastAttempt.IsZero() {
			view.SDK = formatRunnerStatus(cfg.SDKEnabled, st.sdkRun)
		}
		if cfg.FeederURL != "" || !st.feederRun.lastAttempt.IsZero() {
			view.Feeder = formatRunnerStatus(cfg.FeederURL != "", st.feederRun)
		}

		// Determine instance-level summary.
		var chosen *cachedDeviceToken
		switch {
		case st.pushGlobal.validAt(now):
			view.Mode, view.Source, view.Ready = "push_global", "push", true
			chosen = st.pushGlobal
		case cfg.SDKEnabled && st.sdkTokens[defaultTokenSlotKey].validAt(now):
			view.Mode, view.Source, view.Ready = "sdk", "sdk", true
			chosen = st.sdkTokens[defaultTokenSlotKey]
		case cfg.FeederURL != "" && st.feederTokens[defaultTokenSlotKey].validAt(now):
			view.Mode, view.Source, view.Ready = "feeder", "feeder", true
			chosen = st.feederTokens[defaultTokenSlotKey]
		case view.PushedAccounts > 0:
			view.Mode, view.Source, view.Ready = "push_account", "push", true
		case cfg.SDKEnabled:
			view.Mode, view.Source = "sdk", "sdk"
		case cfg.FeederURL != "":
			view.Mode, view.Source = "feeder", "feeder"
		}
		if chosen != nil {
			view.TokenPrefix = MaskDeviceToken(chosen.token)
			view.TokenLen = len(chosen.token)
			view.Stale = chosen.staleAt(now)
			view.UpdatedAt = formatOptionalRFC3339(chosen.updatedAt)
			view.ExpiresAt = formatOptionalRFC3339(chosen.expiresAt)
		}
	}
	m.mu.RUnlock()

	if len(accounts) > 0 {
		view.Accounts = make([]AccountDeviceTokenStatus, 0, len(accounts))
		for _, acct := range accounts {
			uid := strings.TrimSpace(acct.Account.UID)
			if uid == "" {
				uid = AccountKey(acct)
			}
			view.Accounts = append(view.Accounts, m.accountStatusAt(instanceName, uid, acct.DeviceTokenProfile, now))
		}
	}
	return view
}

// AccountStatus returns the redacted X-Device-Token status for one account.
func (m *DeviceTokenManager) AccountStatus(instanceName, uid, profile string) AccountDeviceTokenStatus {
	return m.accountStatusAt(instanceName, uid, profile, m.now())
}

func (m *DeviceTokenManager) accountStatusAt(instanceName, uid, profile string, now time.Time) AccountDeviceTokenStatus {
	entry, source := m.resolveEntry(instanceName, uid, profile, now)
	st := AccountDeviceTokenStatus{
		UID:      uid,
		Profile:  SanitizeDeviceTokenKey(profile),
		Source:   source,
		Isolated: source == "push_account" || source == "feeder_profile" || source == "sdk_profile" || SanitizeDeviceTokenKey(profile) != "",
	}
	if st.Source == "" {
		st.Source = "none"
	}
	if entry != nil {
		st.Ready = true
		st.Stale = entry.staleAt(now)
		st.TokenPrefix = MaskDeviceToken(entry.token)
		st.TokenLen = len(entry.token)
		st.UpdatedAt = formatOptionalRFC3339(entry.updatedAt)
		st.ExpiresAt = formatOptionalRFC3339(entry.expiresAt)
	}
	return st
}

func (m *DeviceTokenManager) effectivePlatformLocked(st *deviceTokenInstanceState, cfg DeviceTokenConfig, now time.Time) string {
	if cfg.ClientPlatform != "" {
		return cfg.ClientPlatform
	}
	if st != nil && st.pushGlobal.validAt(now) && st.pushGlobal.platform != "" {
		return st.pushGlobal.platform
	}
	if cfg.SDKEnabled && m.hostOS == "darwin" {
		return "macos"
	}
	return preset.WorkBuddyClientPlatform
}

// InspectV3Token inspects the unencrypted 9-byte outer header of a v3: Turing
// Shield device token without decrypting any payload. When first byte is 0x00
// (online state), it returns the millisecond issuance timestamp; when 0x01
// (offline downgraded state), it reports downgraded=true.
func InspectV3Token(tok string) (issuedAt time.Time, downgraded bool) {
	if !strings.HasPrefix(tok, "v3:") {
		return time.Time{}, false
	}
	payload, _, _ := strings.Cut(tok[3:], "#")
	if len(payload) < 12 {
		return time.Time{}, false
	}
	raw, err := base64.StdEncoding.DecodeString(payload)
	if err != nil {
		raw, err = base64.RawStdEncoding.DecodeString(payload)
		if err != nil {
			return time.Time{}, false
		}
	}
	if len(raw) < 9 {
		return time.Time{}, false
	}
	switch raw[0] {
	case 0x00:
		ms := int64(binary.BigEndian.Uint64(raw[1:9]))
		if ms >= 1577836800000 && ms <= 4102444800000 {
			return time.UnixMilli(ms).UTC(), false
		}
	case 0x01:
		if len(raw) >= 1+256+16 {
			return time.Time{}, true
		}
	}
	return time.Time{}, false
}

func formatRunnerStatus(enabled bool, r runnerRuntimeState) *DeviceTokenRunnerStatus {
	return &DeviceTokenRunnerStatus{
		Enabled:       enabled,
		Running:       r.running,
		LastAttemptAt: formatOptionalRFC3339(r.lastAttempt),
		LastSuccessAt: formatOptionalRFC3339(r.lastSuccess),
		NextAttemptAt: formatOptionalRFC3339(r.nextAttempt),
		LastError:     r.lastError,
	}
}

func formatOptionalRFC3339(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return t.UTC().Format(time.RFC3339)
}

// Run starts the background SDK and HTTP Feeder loops and blocks until ctx is
// canceled.
func (m *DeviceTokenManager) Run(ctx context.Context) {
	if m == nil {
		return
	}
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		m.runSDKLoop(ctx)
	}()
	go func() {
		defer wg.Done()
		m.runFeederLoop(ctx)
	}()
	wg.Wait()
}

// DecodeDeviceTokenConfig parses the JSON form of DeviceTokenConfig.
func DecodeDeviceTokenConfig(raw string) (DeviceTokenConfig, error) {
	if strings.TrimSpace(raw) == "" {
		return DeviceTokenConfig{}, nil
	}
	var cfg DeviceTokenConfig
	if err := json.Unmarshal([]byte(raw), &cfg); err != nil {
		return DeviceTokenConfig{}, fmt.Errorf("decode WorkBuddy device token config: %w", err)
	}
	return cfg, nil
}

// EncodeDeviceTokenConfig serializes DeviceTokenConfig to JSON.
func EncodeDeviceTokenConfig(cfg DeviceTokenConfig) (string, error) {
	if cfg.Empty() {
		return "", nil
	}
	raw, err := json.Marshal(cfg)
	if err != nil {
		return "", fmt.Errorf("encode WorkBuddy device token config: %w", err)
	}
	return string(raw), nil
}

// conciseErrorText keeps an error message single-line and bounded so logs and
// UI badges stay readable and never dump large outputs.
func conciseErrorText(s string, maxLen int) string {
	s = strings.TrimSpace(strings.ReplaceAll(strings.ReplaceAll(s, "\r", " "), "\n", " "))
	if maxLen > 0 && len(s) > maxLen {
		return s[:maxLen] + "…"
	}
	return s
}

func fileExistsRegular(path string) bool {
	info, err := os.Stat(path)
	return err == nil && info.Mode().IsRegular()
}
