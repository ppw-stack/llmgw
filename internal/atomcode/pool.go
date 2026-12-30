package atomcode

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strings"
)

// QuotaWindowSnapshot is a persisted summary of one rate-limit window.
type QuotaWindowSnapshot struct {
	Name        string  `json:"name"`
	Unit        string  `json:"unit"`
	SpanSeconds int64   `json:"span_seconds"`
	UsedPct     float64 `json:"used_pct"`
	Amount      float64 `json:"amount,omitempty"`
	Limit       float64 `json:"limit,omitempty"`
	ResetsAt    string  `json:"resets_at,omitempty"`
	ResetSecs   int64   `json:"reset_secs,omitempty"`
}

// QuotaSnapshot summarizes the last known CodingPlan quota for one account.
type QuotaSnapshot struct {
	Plan      string                `json:"plan,omitempty"`
	ExpiresAt string                `json:"expires_at,omitempty"`
	Windows   []QuotaWindowSnapshot `json:"windows,omitempty"`
	UpdatedAt int64                 `json:"updated_at,omitempty"`
}

// Account represents a single logged-in AtomCode account inside an instance pool.
type Account struct {
	UID                string         `json:"uid"`
	AccessToken        string         `json:"access_token"`
	RefreshToken       string         `json:"refresh_token,omitempty"`
	ExpiresAt          int64          `json:"expires_at,omitempty"`
	Email              string         `json:"email,omitempty"`
	Name               string         `json:"name,omitempty"`
	AccountID          string         `json:"account_id,omitempty"`
	Source             string         `json:"source,omitempty"`
	ProxyURL           string         `json:"proxy_url,omitempty"`
	Status             string         `json:"status,omitempty"`
	SessionID          string         `json:"session_id,omitempty"`
	LastError          string         `json:"last_error,omitempty"`
	LastCheckinDate    string         `json:"last_checkin_date,omitempty"`
	LastCheckinStatus  string         `json:"last_checkin_status,omitempty"`
	LastCheckinMessage string         `json:"last_checkin_message,omitempty"`
	LastQuota          *QuotaSnapshot `json:"last_quota,omitempty"`
}

// EnsureSessionID returns a stable UUID-shaped session id for this account.
func (a Account) EnsureSessionID() string {
	if s := strings.TrimSpace(a.SessionID); s != "" {
		return s
	}
	return StableSessionID(a.UID)
}

// StableSessionID derives a deterministic UUID v4-formatted string from a uid.
func StableSessionID(uid string) string {
	sum := sha256.Sum256([]byte("atomcode-session:" + uid))
	b := sum[:16]
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	h := hex.EncodeToString(b)
	return fmt.Sprintf("%s-%s-%s-%s-%s", h[0:8], h[8:12], h[12:16], h[16:20], h[20:32])
}

// AccountPool stores multiple AtomCode accounts for one gateway instance.
type AccountPool struct {
	Accounts []Account `json:"accounts"`
}

// EncodePool serializes an AccountPool to JSON.
func EncodePool(pool AccountPool) ([]byte, error) {
	return json.Marshal(pool)
}

// DecodePool deserializes an AccountPool JSON payload.
func DecodePool(raw []byte) (AccountPool, error) {
	if len(strings.TrimSpace(string(raw))) == 0 {
		return AccountPool{}, nil
	}
	var pool AccountPool
	if err := json.Unmarshal(raw, &pool); err != nil {
		return AccountPool{}, fmt.Errorf("decode atomcode account pool: %w", err)
	}
	return pool, nil
}

// Upsert inserts or updates an account by UID, preserving existing proxy URL
// and checkin metadata when omitted on the incoming value.
func (p *AccountPool) Upsert(acct Account) {
	for i := range p.Accounts {
		if p.Accounts[i].UID == acct.UID {
			if acct.ProxyURL == "" {
				acct.ProxyURL = p.Accounts[i].ProxyURL
			}
			if acct.SessionID == "" {
				acct.SessionID = p.Accounts[i].SessionID
			}
			if acct.LastCheckinDate == "" {
				acct.LastCheckinDate = p.Accounts[i].LastCheckinDate
				acct.LastCheckinStatus = p.Accounts[i].LastCheckinStatus
				acct.LastCheckinMessage = p.Accounts[i].LastCheckinMessage
			}
			if acct.LastQuota == nil {
				acct.LastQuota = p.Accounts[i].LastQuota
			}
			if acct.Source == "" {
				acct.Source = p.Accounts[i].Source
			}
			p.Accounts[i] = acct
			return
		}
	}
	if acct.SessionID == "" {
		acct.SessionID = StableSessionID(acct.UID)
	}
	p.Accounts = append(p.Accounts, acct)
}

// Remove deletes the account matching uid and returns whether it existed.
func (p *AccountPool) Remove(uid string) bool {
	for i := range p.Accounts {
		if p.Accounts[i].UID == uid {
			p.Accounts = append(p.Accounts[:i], p.Accounts[i+1:]...)
			return true
		}
	}
	return false
}

// Find returns a pointer to the account with the given uid, or nil.
func (p *AccountPool) Find(uid string) *Account {
	for i := range p.Accounts {
		if p.Accounts[i].UID == uid {
			return &p.Accounts[i]
		}
	}
	return nil
}

// ActiveAccounts returns all non-expired accounts that have an access token and UID.
func (p AccountPool) ActiveAccounts() []Account {
	out := make([]Account, 0, len(p.Accounts))
	for _, a := range p.Accounts {
		if strings.TrimSpace(a.AccessToken) != "" && strings.TrimSpace(a.UID) != "" && a.Status != "expired" {
			out = append(out, a)
		}
	}
	return out
}
