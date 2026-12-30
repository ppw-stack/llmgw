package autoclaw

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

const (
	expiringWindowSeconds = int(31 * 24 * time.Hour / time.Second)
	expiringPageSize      = 100
	expiringMaxPages      = 5
	catalogMaxBytes       = 512 * 1024
	catalogMaxModels      = 128
)

// WalletItem is one sub-wallet returned by v2/wallets.
type WalletItem struct {
	Name    string  `json:"name,omitempty"`
	Scope   string  `json:"scope,omitempty"`
	Balance float64 `json:"balance"`
}

// WalletSnapshot summarizes an account's AutoClaw credits and soonest expiry.
type WalletSnapshot struct {
	TotalBalance   float64      `json:"total_balance"`
	Wallets        []WalletItem `json:"wallets,omitempty"`
	ExpiringAt     string       `json:"expiring_at,omitempty"`
	ExpiringAmount float64      `json:"expiring_amount,omitempty"`
	FetchedAt      string       `json:"fetched_at,omitempty"`
}

// ModelInfo describes one entry from /autoclaw-proxy/proxy/autoclaw-model-config.
type ModelInfo struct {
	ID               string  `json:"id"`
	Name             string  `json:"name,omitempty"`
	CreditCostFactor float64 `json:"credit_cost_factor,omitempty"`
}

type walletResponseData struct {
	TotalBalance json.RawMessage `json:"total_balance"`
	Wallets      []struct {
		Name        string          `json:"name"`
		WalletName  string          `json:"wallet_name"`
		WalletScope string          `json:"wallet_scope"`
		Balance     json.RawMessage `json:"balance"`
	} `json:"wallets"`
}

func parseJSONNumber(raw json.RawMessage) (float64, bool) {
	s := strings.TrimSpace(string(raw))
	if s == "" || s == "null" {
		return 0, false
	}
	if strings.HasPrefix(s, `"`) && strings.HasSuffix(s, `"`) {
		unq, err := strconv.Unquote(s)
		if err != nil {
			return 0, false
		}
		s = strings.TrimSpace(unq)
		if s == "" {
			return 0, false
		}
	}
	v, err := strconv.ParseFloat(s, 64)
	if err != nil {
		return 0, false
	}
	return v, true
}

func (c *Client) readWalletEndpoint(ctx context.Context, fullURL string, headers http.Header) (*WalletSnapshot, error) {
	status, env, err := c.callEnvelope(ctx, http.MethodGet, fullURL, headers, nil)
	if err != nil {
		return nil, err
	}
	code := derefInt(env.Code)
	if env.Code == nil || code != CodeOK || len(env.Data) == 0 {
		msg := env.message()
		if code == CodeBanned || isBannedText(msg) {
			return nil, &APIError{Status: status, Code: code, Message: msg, Banned: true}
		}
		return nil, &APIError{
			Status:    status,
			Code:      code,
			Message:   msg,
			SignedOut: code == CodeSignedOut || status == http.StatusUnauthorized || status == http.StatusForbidden,
		}
	}
	var d walletResponseData
	if err := json.Unmarshal(env.Data, &d); err != nil {
		return nil, fmt.Errorf("decode autoclaw wallets: %w", err)
	}
	total, ok := parseJSONNumber(d.TotalBalance)
	if !ok {
		return nil, errors.New("autoclaw wallets missing numeric total_balance")
	}
	snap := &WalletSnapshot{
		TotalBalance: total,
		FetchedAt:    c.now().UTC().Format(time.RFC3339),
	}
	for _, w := range d.Wallets {
		bal, hasBal := parseJSONNumber(w.Balance)
		if !hasBal {
			continue
		}
		name := strings.TrimSpace(w.Name)
		if name == "" {
			name = strings.TrimSpace(w.WalletName)
		}
		snap.Wallets = append(snap.Wallets, WalletItem{
			Name:    name,
			Scope:   strings.TrimSpace(w.WalletScope),
			Balance: bal,
		})
	}
	return snap, nil
}

// QueryWallets reads the account's credits balance following the official CN
// client order: ManagedHost (2.6 headers) then CNHost (legacy biz headers),
// trying v2/wallets then v1/wallet-instances on each host.
func (c *Client) QueryWallets(ctx context.Context, accessToken string) (*WalletSnapshot, error) {
	token := BareToken(accessToken)
	if token == "" {
		return nil, errors.New("empty autoclaw access token")
	}
	routes := []struct {
		host    string
		headers func() http.Header
	}{
		{ManagedHost, func() http.Header { return IdentityHeaders(token, c.now()) }},
		{CNHost, func() http.Header { return BizHeaders(token, c.now()) }},
	}
	var lastErr error
	for _, r := range routes {
		snap, err := c.readWalletEndpoint(ctx, r.host+WalletsV2Path, r.headers())
		if err == nil {
			return snap, nil
		}
		var apiErr *APIError
		if errors.As(err, &apiErr) && apiErr.Banned {
			return nil, err
		}
		lastErr = err
		if errors.As(err, &apiErr) && apiErr.SignedOut {
			continue
		}
		// Fallback to v1 wallet-instances on the same host when v2 lacks a total.
		snapV1, errV1 := c.readWalletEndpoint(ctx, r.host+WalletsV1Path, r.headers())
		if errV1 == nil {
			return snapV1, nil
		}
		if errors.As(errV1, &apiErr) && apiErr.Banned {
			return nil, errV1
		}
	}
	if lastErr != nil {
		return nil, lastErr
	}
	return nil, errors.New("autoclaw wallets query failed")
}

// ExpiringBatch reports the soonest expiring credit batch within 31 days.
type ExpiringBatch struct {
	ExpiresAt time.Time
	Amount    float64
}

type expiringPage struct {
	Instances []struct {
		WalletID    string   `json:"wallet_id"`
		Balance     *float64 `json:"balance"`
		EffectiveAt *int64   `json:"effective_at"`
		ExpiresAt   *int64   `json:"expires_at"`
	} `json:"instances"`
	NextPageToken string `json:"next_page_token"`
}

// QueryExpiring reads /agent-assetmgr/api/v1/points/expiring-instances from
// the CN identity gateway to find the earliest batch of credits that will lapse.
func (c *Client) QueryExpiring(ctx context.Context, accessToken string) (*ExpiringBatch, error) {
	token := BareToken(accessToken)
	if token == "" {
		return nil, errors.New("empty autoclaw access token")
	}
	now := c.now()
	seen := make(map[string]struct {
		balance float64
		expires time.Time
	})
	pageToken := ""
	for page := 0; page < expiringMaxPages; page++ {
		q := url.Values{}
		q.Set("biz_app_id", Product)
		q.Set("window_seconds", strconv.Itoa(expiringWindowSeconds))
		q.Set("page_size", strconv.Itoa(expiringPageSize))
		if pageToken != "" {
			q.Set("page_token", pageToken)
		}
		var env envelopeResponse
		var lastErr error
		for _, host := range []string{ManagedHost, CNHost} {
			_, got, err := c.callEnvelope(ctx, http.MethodGet, host+ExpiringPath+"?"+q.Encode(), IdentityHeaders(token, c.now()), nil)
			if err != nil {
				lastErr = err
				continue
			}
			env = got
			lastErr = nil
			break
		}
		if lastErr != nil {
			return nil, fmt.Errorf("query autoclaw expiring points: %w", lastErr)
		}
		if env.Code == nil || *env.Code != CodeOK || len(env.Data) == 0 {
			return nil, &APIError{Code: derefInt(env.Code), Message: env.message()}
		}
		var p expiringPage
		if err := json.Unmarshal(env.Data, &p); err != nil {
			return nil, fmt.Errorf("decode autoclaw expiring points: %w", err)
		}
		for _, inst := range p.Instances {
			id := strings.TrimSpace(inst.WalletID)
			if id == "" || inst.Balance == nil || inst.EffectiveAt == nil || inst.ExpiresAt == nil {
				return nil, errors.New("autoclaw expiring instance missing required field")
			}
			if _, exists := seen[id]; !exists {
				seen[id] = struct {
					balance float64
					expires time.Time
				}{
					balance: *inst.Balance,
					expires: time.Unix(*inst.ExpiresAt, 0),
				}
			}
		}
		pageToken = strings.TrimSpace(p.NextPageToken)
		if pageToken == "" {
			break
		}
	}

	var soonest *ExpiringBatch
	for _, item := range seen {
		if item.balance <= 0 || !item.expires.After(now) {
			continue
		}
		if soonest == nil || item.expires.Before(soonest.ExpiresAt) {
			soonest = &ExpiringBatch{ExpiresAt: item.expires, Amount: item.balance}
		} else if item.expires.Equal(soonest.ExpiresAt) {
			soonest.Amount += item.balance
		}
	}
	return soonest, nil
}

// FetchModels reads the live model list from the CN managed gateway.
func (c *Client) FetchModels(ctx context.Context, accessToken string) ([]ModelInfo, error) {
	token := BareToken(accessToken)
	if token == "" {
		return nil, errors.New("empty autoclaw access token")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.resolve(ManagedHost+CatalogPath), nil)
	if err != nil {
		return nil, fmt.Errorf("build autoclaw catalog request: %w", err)
	}
	for k, vals := range CatalogHeaders(token, c.now()) {
		for _, v := range vals {
			req.Header.Add(k, v)
		}
	}
	resp, err := c.httpClient().Do(req)
	if err != nil {
		return nil, fmt.Errorf("fetch autoclaw catalog: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, &APIError{
			Status:    resp.StatusCode,
			SignedOut: resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden,
		}
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, catalogMaxBytes+1))
	if err != nil {
		return nil, fmt.Errorf("read autoclaw catalog: %w", err)
	}
	if len(raw) > catalogMaxBytes {
		return nil, errors.New("autoclaw catalog response exceeded size limit")
	}
	var payload struct {
		Models []json.RawMessage `json:"models"`
	}
	if err := json.Unmarshal(raw, &payload); err != nil {
		return nil, fmt.Errorf("decode autoclaw catalog: %w", err)
	}
	if len(payload.Models) == 0 || len(payload.Models) > catalogMaxModels {
		return nil, errors.New("autoclaw catalog returned empty or oversized model list")
	}
	seen := make(map[string]struct{}, len(payload.Models))
	out := make([]ModelInfo, 0, len(payload.Models))
	for _, entry := range payload.Models {
		var strID string
		if err := json.Unmarshal(entry, &strID); err == nil {
			id := strings.TrimSpace(strID)
			if id == "" {
				continue
			}
			if _, ok := seen[id]; ok {
				continue
			}
			seen[id] = struct{}{}
			out = append(out, ModelInfo{ID: id, Name: id})
			continue
		}
		var obj struct {
			ID               string  `json:"id"`
			Name             string  `json:"name"`
			API              string  `json:"api"`
			CreditCostFactor float64 `json:"creditCostFactor"`
		}
		if err := json.Unmarshal(entry, &obj); err != nil {
			continue
		}
		id := strings.TrimSpace(obj.ID)
		if id == "" || obj.API == "anthropic-messages" {
			continue
		}
		if _, ok := seen[id]; ok {
			continue
		}
		seen[id] = struct{}{}
		name := strings.TrimSpace(obj.Name)
		if name == "" {
			name = id
		}
		out = append(out, ModelInfo{
			ID:               id,
			Name:             name,
			CreditCostFactor: obj.CreditCostFactor,
		})
	}
	if len(out) == 0 {
		return nil, errors.New("autoclaw catalog contained no OpenAI-compatible models")
	}
	return out, nil
}
