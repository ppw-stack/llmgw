package server

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/pw/llmgw/internal/config"
	"github.com/pw/llmgw/internal/netproxy"
	"github.com/pw/llmgw/internal/preset"
	"github.com/pw/llmgw/internal/quota"
	"github.com/pw/llmgw/internal/store"
)

const (
	magpieQuotaTTL     = 60 * time.Second
	magpieQuotaTimeout = 10 * time.Second
)

var errMagpieInstanceNotFound = errors.New("instance not found")

// magpieQuotaCache keeps the last quota report of each magpie gateway for a
// short while. The console polls once a minute, so the cache mainly prevents
// several open consoles from hammering the gateway at the same time.
type magpieQuotaCache struct {
	mu    sync.Mutex
	items map[int64]magpieCachedReport
	locks map[int64]*sync.Mutex
}

type magpieCachedReport struct {
	report quota.MagpieReport
	at     time.Time
}

func newMagpieQuotaCache() *magpieQuotaCache {
	return &magpieQuotaCache{
		items: map[int64]magpieCachedReport{},
		locks: map[int64]*sync.Mutex{},
	}
}

func (c *magpieQuotaCache) get(id int64) (quota.MagpieReport, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	item, ok := c.items[id]
	if !ok || time.Since(item.at) > magpieQuotaTTL {
		return quota.MagpieReport{}, false
	}
	return item.report, true
}

func (c *magpieQuotaCache) set(id int64, report quota.MagpieReport) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.items[id] = magpieCachedReport{report: report, at: time.Now()}
}

// delete drops one cached report. It takes the per-instance lock so an
// in-flight query cannot write its stale result back after the entry is
// dropped.
func (c *magpieQuotaCache) delete(id int64) {
	unlock := c.lock(id)
	defer unlock()
	c.mu.Lock()
	defer c.mu.Unlock()
	delete(c.items, id)
}

// lock serialises the upstream query of one instance.
func (c *magpieQuotaCache) lock(id int64) func() {
	c.mu.Lock()
	mu, ok := c.locks[id]
	if !ok {
		mu = &sync.Mutex{}
		c.locks[id] = mu
	}
	c.mu.Unlock()
	mu.Lock()
	return mu.Unlock
}

type magpieQuotaTarget struct {
	ID           int64
	Name         string
	Preset       string
	APIKey       string
	ProxyURL     string
	Endpoints    []config.Endpoint
	AllowPrivate bool
	Err          string
}

type magpieQuotaResponse struct {
	Reports []quota.MagpieReport `json:"reports"`
}

// adminMagpieQuotas answers the account quotas of the magpie gateways.
//
// By default it reads every instance that uses the magpie preset. The
// optional instance query parameter selects one concrete instance, which
// lets the console read a custom endpoint that predates the preset.
func (s *Server) adminMagpieQuotas(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeAdminError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	instanceParam := strings.TrimSpace(r.URL.Query().Get("instance"))
	refresh := r.URL.Query().Get("refresh") == "1"

	targets, err := s.magpieQuotaTargets(r.Context(), instanceParam)
	if err != nil {
		status := http.StatusBadRequest
		if errors.Is(err, errMagpieInstanceNotFound) {
			status = http.StatusNotFound
		}
		writeAdminError(w, status, err.Error())
		return
	}

	client := s.connectivityTestClient()
	defer client.CloseIdleConnections()

	reports := make([]quota.MagpieReport, len(targets))
	var wg sync.WaitGroup
	for i, target := range targets {
		if refresh {
			s.magpieQuota.delete(target.ID)
		}
		wg.Add(1)
		go func(i int, target magpieQuotaTarget) {
			defer wg.Done()
			reports[i] = s.magpieQuotaReport(r.Context(), client, target)
		}(i, target)
	}
	wg.Wait()

	writeJSON(w, http.StatusOK, magpieQuotaResponse{Reports: reports})
}

func (s *Server) magpieQuotaTargets(ctx context.Context, instanceParam string) ([]magpieQuotaTarget, error) {
	records, err := s.store.ListInstanceRecords()
	if err != nil {
		return nil, fmt.Errorf("list instances: %w", err)
	}

	selected := make([]store.InstanceRecord, 0, len(records))
	if instanceParam != "" {
		id, err := strconv.ParseInt(instanceParam, 10, 64)
		if err != nil {
			return nil, fmt.Errorf("instance must be a number: %w", err)
		}
		found := false
		for _, rec := range records {
			if rec.ID == id {
				selected = append(selected, rec)
				found = true
				break
			}
		}
		if !found {
			return nil, fmt.Errorf("%w: %d", errMagpieInstanceNotFound, id)
		}
	} else {
		for _, rec := range records {
			if isMagpiePreset(rec.Preset) {
				selected = append(selected, rec)
			}
		}
	}

	targets := make([]magpieQuotaTarget, 0, len(selected))
	for _, rec := range selected {
		target := magpieQuotaTarget{
			ID:           rec.ID,
			Name:         rec.Name,
			Preset:       rec.Preset,
			AllowPrivate: rec.AllowPrivateUpstream,
		}
		if rec.EncryptedKey != "" {
			key, err := s.box.Decrypt(rec.EncryptedKey)
			if err != nil {
				target.Err = "无法解密上游 API Key"
			} else {
				target.APIKey = key
			}
		}
		if rec.EncryptedProxyURL != "" {
			proxyURL, err := s.box.Decrypt(rec.EncryptedProxyURL)
			if err != nil {
				// The console sees a generic message; the real reason has to
				// reach the server log.
				s.log.ErrorContext(ctx, "decrypt proxy url for magpie quota",
					"method", http.MethodGet, "path", "/admin/api/magpie/quotas",
					"request_id", requestIDFromContext(ctx),
					"instance_id", rec.ID, "instance", rec.Name, "err", err)
				target.Err = "无法解密代理配置"
			} else {
				target.ProxyURL = proxyURL
			}
		}
		endpoints, err := resolveTestEndpoints(rec.Preset, rec.Endpoints, rec.AllowPrivateUpstream)
		if err != nil {
			target.Err = strings.TrimPrefix(err.Error(), "instance-test: ")
		} else {
			target.Endpoints = endpoints
		}
		targets = append(targets, target)
	}
	return targets, nil
}

func isMagpiePreset(presetID string) bool {
	pr, ok := preset.Lookup(presetID)
	return ok && pr.Family == "magpie"
}

func (s *Server) magpieQuotaReport(parent context.Context, client *http.Client, target magpieQuotaTarget) quota.MagpieReport {
	report := quota.MagpieReport{
		InstanceID: target.ID,
		Instance:   target.Name,
		Preset:     target.Preset,
		Supported:  true,
		Accounts:   []quota.MagpieAccount{},
	}
	if target.Err != "" {
		report.Error = target.Err
		return report
	}
	if strings.TrimSpace(target.APIKey) == "" {
		report.Error = "未配置上游 API Key"
		return report
	}
	if cached, ok := s.magpieQuota.get(target.ID); ok {
		return cached
	}

	unlock := s.magpieQuota.lock(target.ID)
	defer unlock()

	// The target was built before the per-instance lock was taken. An
	// instance update or delete may have invalidated the cache in between, so
	// re-read it here. Otherwise this query would fetch with stale credentials
	// and write the stale result back into the cache.
	current, err := s.magpieQuotaTargets(parent, strconv.FormatInt(target.ID, 10))
	if err != nil {
		report.Error = err.Error()
		return report
	}
	if len(current) == 0 {
		report.Error = errMagpieInstanceNotFound.Error()
		return report
	}
	target = current[0]
	report.InstanceID = target.ID
	report.Instance = target.Name
	report.Preset = target.Preset
	if target.Err != "" {
		report.Error = target.Err
		return report
	}
	if strings.TrimSpace(target.APIKey) == "" {
		report.Error = "未配置上游 API Key"
		return report
	}

	// Another caller may have filled the cache while this one waited.
	if cached, ok := s.magpieQuota.get(target.ID); ok {
		return cached
	}

	endpoint, err := quota.MagpieQuotaEndpoint(target.Endpoints)
	if err != nil {
		report.Error = err.Error()
		s.magpieQuota.set(target.ID, report)
		return report
	}

	ctx, cancel := context.WithTimeout(parent, magpieQuotaTimeout)
	defer cancel()
	if target.AllowPrivate {
		ctx = context.WithValue(ctx, instanceTestAllowPrivateKey{}, true)
	}
	var proxyURL *url.URL
	if strings.TrimSpace(target.ProxyURL) != "" {
		parsed, err := url.Parse(strings.TrimSpace(target.ProxyURL))
		if err != nil {
			report.Error = "代理地址格式无效"
			report.FetchedAt = time.Now().UTC().Format(time.RFC3339)
			s.magpieQuota.set(target.ID, report)
			return report
		}
		proxyURL = parsed
		ctx = netproxy.WithURL(ctx, proxyURL)
	}

	accounts, err := quota.FetchMagpie(ctx, client, endpoint, target.APIKey)
	report.FetchedAt = time.Now().UTC().Format(time.RFC3339)
	if err != nil {
		if errors.Is(err, context.Canceled) {
			// A caller that went away must not leave a cancellation error in
			// the cache for the next poll.
			report.Error = "查询 magpie 额度已取消"
			return report
		}
		report.Error = describeMagpieError(err, proxyURL)
	} else {
		report.Accounts = accounts
	}
	s.magpieQuota.set(target.ID, report)
	return report
}

func describeMagpieError(err error, proxyURL *url.URL) string {
	var httpErr *quota.HTTPError
	if errors.As(err, &httpErr) {
		switch httpErr.Status {
		case http.StatusUnauthorized:
			return "magpie 网关 Key 无效"
		case http.StatusForbidden:
			return "magpie 拒绝访问"
		case http.StatusNotFound:
			return "该地址没有 magpie 额度接口"
		}
		return fmt.Sprintf("magpie 返回 %d：%s", httpErr.Status, httpErr.Detail)
	}
	if errors.Is(err, context.Canceled) {
		return "查询 magpie 额度已取消"
	}
	if errors.Is(err, context.DeadlineExceeded) || os.IsTimeout(err) {
		return "查询 magpie 额度超时"
	}
	return netproxy.SanitizeError(err, proxyURL)
}
