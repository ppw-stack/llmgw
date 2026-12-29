package trae

import (
	"encoding/json"
	"fmt"
	"strings"
)

// AccountPool stores multiple Trae CN personal accounts under a single instance.
type AccountPool struct {
	Accounts []AuthState `json:"accounts"`
}

// AccountKey returns the stable identifier used to deduplicate and address an
// account within a pool (UID when known, else DeviceID).
func (a AuthState) AccountKey() string {
	if strings.TrimSpace(a.UID) != "" {
		return strings.TrimSpace(a.UID)
	}
	return strings.TrimSpace(a.DeviceID)
}

// DecodePool decodes either a multi-account AccountPool JSON object or a legacy
// single AuthState JSON object into an AccountPool.
func DecodePool(raw []byte) (AccountPool, error) {
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" {
		return AccountPool{}, nil
	}
	var probe struct {
		Accounts json.RawMessage `json:"accounts"`
	}
	if err := json.Unmarshal([]byte(trimmed), &probe); err != nil {
		return AccountPool{}, fmt.Errorf("decode trae pool: %w", err)
	}
	if len(probe.Accounts) > 0 && string(probe.Accounts) != "null" {
		var pool AccountPool
		if err := json.Unmarshal([]byte(trimmed), &pool); err != nil {
			return AccountPool{}, fmt.Errorf("decode trae accounts: %w", err)
		}
		return pool, nil
	}
	var single AuthState
	if err := json.Unmarshal([]byte(trimmed), &single); err != nil {
		return AccountPool{}, fmt.Errorf("decode legacy trae auth: %w", err)
	}
	if single.AccessToken == "" && single.RefreshToken == "" {
		return AccountPool{}, nil
	}
	return AccountPool{Accounts: []AuthState{single}}, nil
}

// Find returns the index of the account matching key (by UID or DeviceID).
func (p *AccountPool) Find(key string) (int, bool) {
	key = strings.TrimSpace(key)
	if key == "" {
		return -1, false
	}
	for i := range p.Accounts {
		if p.Accounts[i].UID == key || p.Accounts[i].DeviceID == key {
			return i, true
		}
	}
	return -1, false
}

// Upsert updates an existing account matched by UID or DeviceID, or appends a
// new account to the pool.
func (p *AccountPool) Upsert(auth AuthState) {
	key := auth.AccountKey()
	if key != "" {
		if idx, ok := p.Find(key); ok {
			// Preserve check-in metadata when re-authenticating the same account.
			if auth.LastCheckinDate == "" {
				auth.LastCheckinDate = p.Accounts[idx].LastCheckinDate
				auth.LastCheckinOutcome = p.Accounts[idx].LastCheckinOutcome
				auth.LastCheckinCredit = p.Accounts[idx].LastCheckinCredit
			}
			p.Accounts[idx] = auth
			return
		}
	}
	p.Accounts = append(p.Accounts, auth)
}

// Remove deletes the account matching key (by UID or DeviceID).
func (p *AccountPool) Remove(key string) bool {
	idx, ok := p.Find(key)
	if !ok {
		return false
	}
	p.Accounts = append(p.Accounts[:idx], p.Accounts[idx+1:]...)
	return true
}

// ActiveIndices returns indices of accounts that have a token and are not
// marked expired, ordered starting from rr % len(active).
func (p AccountPool) ActiveIndices(rr uint64) []int {
	var active []int
	for i, a := range p.Accounts {
		if a.AccessToken == "" && a.RefreshToken == "" {
			continue
		}
		if a.Status == "expired" {
			continue
		}
		active = append(active, i)
	}
	if len(active) <= 1 {
		return active
	}
	start := int(rr % uint64(len(active)))
	rotated := make([]int, len(active))
	for i := range active {
		rotated[i] = active[(start+i)%len(active)]
	}
	return rotated
}

// PublicViews returns redacted summaries of all accounts in the pool.
func (p AccountPool) PublicViews() []AuthView {
	out := make([]AuthView, 0, len(p.Accounts))
	for _, a := range p.Accounts {
		v := a.PublicView()
		if v.Status == "" {
			if v.HasToken {
				v.Status = "signed_in"
			} else {
				v.Status = "signed_out"
			}
		}
		out = append(out, v)
	}
	return out
}
