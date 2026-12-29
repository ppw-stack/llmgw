package workbuddy

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"time"

	"github.com/pw/llmgw/internal/config"
)

const (
	feederPollTick       = 15 * time.Second
	feederRequestTimeout = 15 * time.Second
)

func (m *DeviceTokenManager) runFeederLoop(ctx context.Context) {
	ticker := time.NewTicker(feederPollTick)
	defer ticker.Stop()

	for {
		m.feederTick(ctx)
		select {
		case <-ctx.Done():
			return
		case <-m.wakeCh:
		case <-ticker.C:
		}
	}
}

type feederDueInstance struct {
	name     string
	cfg      DeviceTokenConfig
	profiles []string
}

func (m *DeviceTokenManager) feederTick(ctx context.Context) {
	now := m.now()
	var due []feederDueInstance

	m.mu.Lock()
	for name, st := range m.instances {
		if st.config.FeederURL == "" || st.feederRun.running {
			continue
		}
		if !st.feederRun.nextAttempt.IsZero() && now.Before(st.feederRun.nextAttempt) {
			continue
		}
		st.feederRun.running = true
		st.feederRun.lastAttempt = now
		st.feederRun.nextAttempt = now.Add(DeviceTokenFeederRetryDelay)

		seen := make(map[string]struct{})
		var profiles []string
		for _, p := range st.accountProfiles {
			if p == "" {
				continue
			}
			if _, ok := seen[p]; !ok {
				seen[p] = struct{}{}
				profiles = append(profiles, p)
			}
		}
		sort.Strings(profiles)
		due = append(due, feederDueInstance{name: name, cfg: st.config, profiles: profiles})
	}
	m.mu.Unlock()

	for _, item := range due {
		if ctx.Err() != nil {
			m.mu.Lock()
			if st := m.instances[item.name]; st != nil {
				st.feederRun.running = false
			}
			m.mu.Unlock()
			continue
		}
		m.refreshInstanceFeeder(ctx, item)
	}
}

func (m *DeviceTokenManager) refreshInstanceFeeder(ctx context.Context, item feederDueInstance) {
	client := newFeederHTTPClient(item.cfg.AllowPrivateFeeder)
	fetched := make(map[string]*cachedDeviceToken)
	var firstErr error

	// Always refresh the default instance slot first.
	defaultTarget := item.cfg.FeederURL + "/token"
	if item.cfg.FeederDefaultProfile != "" {
		defaultTarget = item.cfg.FeederURL + "/token/" + url.PathEscape(item.cfg.FeederDefaultProfile)
	}
	if tok, err := fetchTokenFromFeeder(ctx, client, defaultTarget, item.cfg.FeederAPIKey); err != nil {
		firstErr = err
	} else {
		ts := m.now()
		fetched[defaultTokenSlotKey] = &cachedDeviceToken{
			token:     tok,
			updatedAt: ts,
			expiresAt: ts.Add(DeviceTokenFeederTokenTTL),
		}
	}

	// Refresh every per-account profile slot.
	for _, profile := range item.profiles {
		if ctx.Err() != nil {
			break
		}
		if profile == item.cfg.FeederDefaultProfile && fetched[defaultTokenSlotKey] != nil {
			fetched[profile] = fetched[defaultTokenSlotKey]
			continue
		}
		target := item.cfg.FeederURL + "/token/" + url.PathEscape(profile)
		tok, err := fetchTokenFromFeeder(ctx, client, target, item.cfg.FeederAPIKey)
		if err != nil {
			if firstErr == nil {
				firstErr = fmt.Errorf("profile %s: %w", profile, err)
			}
			continue
		}
		ts := m.now()
		fetched[profile] = &cachedDeviceToken{
			token:     tok,
			updatedAt: ts,
			expiresAt: ts.Add(DeviceTokenFeederTokenTTL),
		}
	}

	done := m.now()
	m.mu.Lock()
	if st := m.instances[item.name]; st != nil {
		st.feederRun.running = false
		for slot, entry := range fetched {
			st.feederTokens[slot] = entry
		}
		if len(fetched) > 0 && firstErr == nil {
			st.feederRun.lastSuccess = done
			st.feederRun.lastError = ""
			st.feederRun.nextAttempt = done.Add(item.cfg.feederInterval())
		} else {
			if firstErr != nil {
				st.feederRun.lastError = conciseErrorText(firstErr.Error(), 300)
			} else {
				st.feederRun.lastError = "Feeder 未返回可用令牌"
			}
			if len(fetched) > 0 {
				st.feederRun.lastSuccess = done
			}
			st.feederRun.nextAttempt = done.Add(DeviceTokenFeederRetryDelay)
		}
	}
	m.mu.Unlock()

	if firstErr != nil && ctx.Err() == nil {
		m.log.Warn("WorkBuddy HTTP Feeder refresh failed",
			"instance", item.name, "err", conciseErrorText(firstErr.Error(), 240))
	}
}

func newFeederHTTPClient(allowPrivate bool) *http.Client {
	dialer := &net.Dialer{Timeout: 8 * time.Second, KeepAlive: 30 * time.Second}
	tr := &http.Transport{
		Proxy:                 http.ProxyFromEnvironment,
		MaxIdleConns:          8,
		IdleConnTimeout:       60 * time.Second,
		ResponseHeaderTimeout: feederRequestTimeout,
		DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			if allowPrivate {
				return dialer.DialContext(ctx, network, addr)
			}
			host, port, err := net.SplitHostPort(addr)
			if err != nil {
				return nil, err
			}
			ips, err := net.DefaultResolver.LookupNetIP(ctx, "ip", host)
			if err != nil {
				return nil, err
			}
			for _, ip := range ips {
				if config.BlockedAddress(ip) {
					continue
				}
				return dialer.DialContext(ctx, network, net.JoinHostPort(ip.String(), port))
			}
			return nil, fmt.Errorf("feeder host %q resolves only to private or reserved addresses", host)
		},
	}
	return &http.Client{
		Timeout:   feederRequestTimeout,
		Transport: tr,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
}

func fetchTokenFromFeeder(ctx context.Context, client *http.Client, targetURL, apiKey string) (string, error) {
	reqCtx, cancel := context.WithTimeout(ctx, feederRequestTimeout)
	defer cancel()

	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, targetURL, nil)
	if err != nil {
		return "", fmt.Errorf("build feeder request: %w", err)
	}
	req.Header.Set("Accept", "application/json, text/plain;q=0.9")
	if key := strings.TrimSpace(apiKey); key != "" {
		req.Header.Set("Authorization", "Bearer "+key)
		req.Header.Set("X-Feeder-Key", key)
	}
	resp, err := client.Do(req)
	if err != nil {
		return "", fmt.Errorf("request feeder: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode >= 300 && resp.StatusCode < 400 {
		return "", fmt.Errorf("feeder returned redirect HTTP %d (redirects are disabled)", resp.StatusCode)
	}
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("feeder returned HTTP %d", resp.StatusCode)
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, DefaultDeviceTokenMaxLen+4096))
	if err != nil {
		return "", fmt.Errorf("read feeder response: %w", err)
	}
	tok, err := CleanDeviceToken(string(raw))
	if err != nil {
		return "", fmt.Errorf("invalid token from feeder: %w", err)
	}
	return tok, nil
}
