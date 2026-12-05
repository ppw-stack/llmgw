package quota

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"

	"github.com/pw/llmgw/internal/config"
)

// maxMagpieQuotaBody caps how much of a magpie quota response is read. The
// endpoint lists every account configured in the gateway, so the answer can
// grow with the deployment.
const maxMagpieQuotaBody = 1 << 20

// MagpieWindow is one allowance window of one magpie account. Magpie uses
// named windows instead of the fixed 5h/weekly/monthly shape of the built-in
// vendor quotas, and some windows are pure text (for example a daily check-in
// status) without any numeric allowance.
type MagpieWindow struct {
	Name      string       `json:"name"`
	Used      *float64     `json:"used,omitempty"`
	Remaining *float64     `json:"remaining,omitempty"`
	ResetsAt  string       `json:"resets_at,omitempty"`
	Display   string       `json:"display,omitempty"`
	Amount    *float64     `json:"amount,omitempty"`
	Limit     *float64     `json:"limit,omitempty"`
	Unit      string       `json:"unit,omitempty"`
	RunsOutAt string       `json:"runs_out_at,omitempty"`
	RunsOut   *float64     `json:"runs_out,omitempty"`
	HoldsWhy  string       `json:"holds_why,omitempty"`
	Text      bool         `json:"text,omitempty"`
	Holds     *MagpieHolds `json:"holds,omitempty"`
}

// MagpieHolds is magpie's own accounting for a window: tokens and cost the
// gateway routed while the window was open.
type MagpieHolds struct {
	Tokens *float64      `json:"tokens,omitempty"`
	Cost   *float64      `json:"cost,omitempty"`
	Used   *float64      `json:"used,omitempty"`
	Since  string        `json:"since,omitempty"`
	Routed *MagpieRouted `json:"routed,omitempty"`
}

// MagpieRouted is the routed-call summary inside MagpieHolds.
type MagpieRouted struct {
	Calls     *int64   `json:"calls,omitempty"`
	Tokens    *int64   `json:"tokens,omitempty"`
	CacheRead *int64   `json:"cache_read,omitempty"`
	Cost      *float64 `json:"cost,omitempty"`
}

// MagpieAccount is one account configured in a magpie gateway.
type MagpieAccount struct {
	Provider string         `json:"provider"`
	Name     string         `json:"name"`
	Kind     string         `json:"kind,omitempty"`
	Plan     string         `json:"plan,omitempty"`
	User     string         `json:"user,omitempty"`
	Balance  string         `json:"balance,omitempty"`
	ReadAt   string         `json:"read_at,omitempty"`
	Until    string         `json:"until,omitempty"`
	Renew    string         `json:"renew,omitempty"`
	Windows  []MagpieWindow `json:"windows"`
}

// MagpieReport is the magpie quota of one gateway instance.
type MagpieReport struct {
	InstanceID int64           `json:"instance_id"`
	Instance   string          `json:"instance"`
	Preset     string          `json:"preset,omitempty"`
	Supported  bool            `json:"supported"`
	Accounts   []MagpieAccount `json:"accounts"`
	FetchedAt  string          `json:"fetched_at,omitempty"`
	Error      string          `json:"error,omitempty"`
}

// MagpieQuotaEndpoint derives the quota URL of a magpie gateway from the
// endpoints of an instance. The OpenAI base normally ends with /v1 and the
// Anthropic base normally does not; both lead to /v1/magpie/quotas.
func MagpieQuotaEndpoint(endpoints []config.Endpoint) (string, error) {
	var base string
	for _, ep := range endpoints {
		if ep.Protocol == config.ProtocolOpenAI && ep.BaseURL != "" {
			base = ep.BaseURL
			break
		}
	}
	if base == "" {
		for _, ep := range endpoints {
			if ep.Protocol == config.ProtocolAnthropic && ep.BaseURL != "" {
				base = ep.BaseURL
				break
			}
		}
	}
	if base == "" {
		return "", fmt.Errorf("no endpoint to query magpie quota from")
	}
	base = strings.TrimRight(base, "/")
	if !strings.HasSuffix(base, "/v1") {
		base += "/v1"
	}
	return base + "/magpie/quotas", nil
}

// FetchMagpie asks a magpie gateway for the quota of every account it knows.
// The caller supplies the HTTP client so the private-address guard of the
// instance test path applies unchanged.
func FetchMagpie(ctx context.Context, client *http.Client, endpoint, apiKey string) ([]MagpieAccount, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, fmt.Errorf("build magpie quota request: %w", err)
	}
	req.Header.Set("Authorization", "Bearer "+apiKey)
	req.Header.Set("Accept", "application/json")

	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("query magpie quota endpoint: %w", err)
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(io.LimitReader(resp.Body, maxMagpieQuotaBody+1))
	if err != nil {
		return nil, fmt.Errorf("read magpie quota response: %w", err)
	}
	if len(body) > maxMagpieQuotaBody {
		return nil, fmt.Errorf("magpie quota response exceeds %d bytes", maxMagpieQuotaBody)
	}
	if resp.StatusCode != http.StatusOK {
		return nil, &HTTPError{Status: resp.StatusCode, Detail: sanitize(string(body), apiKey)}
	}

	var payload magpieQuotaInput
	if err := json.Unmarshal(body, &payload); err != nil {
		return nil, fmt.Errorf("decode magpie quota response: %w", err)
	}
	if payload.Data == nil {
		return nil, fmt.Errorf("magpie quota response has no data")
	}
	accounts := make([]MagpieAccount, 0, len(payload.Data))
	for _, item := range payload.Data {
		accounts = append(accounts, item.view())
	}
	return accounts, nil
}

// magpieQuotaInput mirrors the camelCase JSON magpie emits.
type magpieQuotaInput struct {
	Data []magpieAccountInput `json:"data"`
}

type magpieAccountInput struct {
	Provider string              `json:"provider"`
	Name     string              `json:"name"`
	Kind     string              `json:"kind"`
	Plan     string              `json:"plan"`
	User     string              `json:"user"`
	Balance  string              `json:"balance"`
	ReadAt   string              `json:"readAt"`
	Until    string              `json:"until"`
	Renew    string              `json:"renew"`
	Windows  []magpieWindowInput `json:"windows"`
}

type magpieWindowInput struct {
	Name      string            `json:"name"`
	Used      *float64          `json:"used"`
	Remaining *float64          `json:"remaining"`
	ResetsAt  string            `json:"resetsAt"`
	Display   string            `json:"display"`
	Amount    *float64          `json:"amount"`
	Limit     *float64          `json:"limit"`
	Unit      string            `json:"unit"`
	RunsOutAt string            `json:"runsOutAt"`
	RunsOut   *float64          `json:"runsOut"`
	HoldsWhy  string            `json:"holdsWhy"`
	Text      bool              `json:"text"`
	Holds     *magpieHoldsInput `json:"holds"`
}

type magpieHoldsInput struct {
	Tokens *float64           `json:"tokens"`
	Cost   *float64           `json:"cost"`
	Used   *float64           `json:"used"`
	Since  string             `json:"since"`
	Routed *magpieRoutedInput `json:"routed"`
}

type magpieRoutedInput struct {
	Calls     *int64   `json:"calls"`
	Tokens    *int64   `json:"tokens"`
	CacheRead *int64   `json:"cacheRead"`
	Cost      *float64 `json:"cost"`
}

func (in magpieAccountInput) view() MagpieAccount {
	account := MagpieAccount{
		Provider: in.Provider,
		Name:     in.Name,
		Kind:     in.Kind,
		Plan:     in.Plan,
		User:     in.User,
		Balance:  in.Balance,
		ReadAt:   in.ReadAt,
		Until:    in.Until,
		Renew:    in.Renew,
		Windows:  []MagpieWindow{},
	}
	for _, w := range in.Windows {
		account.Windows = append(account.Windows, w.view())
	}
	return account
}

func (in magpieWindowInput) view() MagpieWindow {
	window := MagpieWindow{
		Name:      in.Name,
		Used:      in.Used,
		Remaining: in.Remaining,
		ResetsAt:  in.ResetsAt,
		Display:   in.Display,
		Amount:    in.Amount,
		Limit:     in.Limit,
		Unit:      in.Unit,
		RunsOutAt: in.RunsOutAt,
		RunsOut:   in.RunsOut,
		HoldsWhy:  in.HoldsWhy,
		Text:      in.Text,
	}
	if in.Holds != nil {
		holds := &MagpieHolds{
			Tokens: in.Holds.Tokens,
			Cost:   in.Holds.Cost,
			Used:   in.Holds.Used,
			Since:  in.Holds.Since,
		}
		if in.Holds.Routed != nil {
			holds.Routed = &MagpieRouted{
				Calls:     in.Holds.Routed.Calls,
				Tokens:    in.Holds.Routed.Tokens,
				CacheRead: in.Holds.Routed.CacheRead,
				Cost:      in.Holds.Routed.Cost,
			}
		}
		window.Holds = holds
	}
	return window
}
