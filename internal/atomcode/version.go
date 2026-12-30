package atomcode

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"regexp"
	"strings"
	"sync"
	"time"
)

const (
	// DefaultClientVersion is the verified fallback client version sent as
	// User-Agent, X-AtomCode-Ver, and inside the signing salt.
	DefaultClientVersion = "5.2.3"

	// CargoManifestURL points to the official AtomCode workspace Cargo.toml.
	CargoManifestURL = "https://raw.atomgit.com/atomgit_atomcode/atomcode/raw/main/Cargo.toml"

	// VersionTTL is how long a freshly fetched version is considered current.
	VersionTTL = 12 * time.Hour

	// VersionFailTTL suppresses retry storms after a failed manifest fetch.
	VersionFailTTL = 5 * time.Minute

	// VersionTimeout bounds a single background manifest fetch.
	VersionTimeout = 10 * time.Second

	// MaxMetadataBytes caps metadata responses from OAuth/CodingPlan/manifest.
	MaxMetadataBytes = 1 << 20
)

var (
	semverRe     = regexp.MustCompile(`^\d+\.\d+\.\d+(?:[-+][\w.-]+)?$`)
	cargoSecRe   = regexp.MustCompile(`^\s*\[([^\]]+)\]\s*$`)
	cargoVerRe   = regexp.MustCompile(`^\s*version\s*=\s*"([^"]+)"`)
	clientVerEnv = strings.TrimSpace(os.Getenv("ATOMCODE_CLIENT_VERSION"))
)

// ExtractVersionFromManifest reads workspace.package.version from a Cargo.toml
// document without pulling in a full TOML dependency.
func ExtractVersionFromManifest(text string) string {
	inSection := false
	for _, line := range strings.Split(text, "\n") {
		line = strings.TrimRight(line, "\r")
		if m := cargoSecRe.FindStringSubmatch(line); len(m) == 2 {
			inSection = m[1] == "workspace.package"
			continue
		}
		if !inSection {
			continue
		}
		if m := cargoVerRe.FindStringSubmatch(line); len(m) == 2 {
			v := strings.TrimSpace(m[1])
			if semverRe.MatchString(v) {
				return v
			}
			return ""
		}
	}
	return ""
}

// VersionSource caches the current AtomCode client version and refreshes it
// asynchronously in the background without ever blocking outbound requests.
type VersionSource struct {
	mu       sync.Mutex
	version  string
	cachedAt time.Time
	failedAt time.Time
	inflight bool
	closed   bool
	url      string
	client   *http.Client
	ttl      time.Duration
	failTTL  time.Duration
	ctx      context.Context
	cancel   context.CancelFunc
	wg       sync.WaitGroup
}

// NewVersionSource returns a VersionSource seeded with fallback.
func NewVersionSource(fallback string, manifestURL string, client *http.Client) *VersionSource {
	if strings.TrimSpace(fallback) == "" {
		fallback = DefaultClientVersion
	}
	if strings.TrimSpace(manifestURL) == "" {
		manifestURL = CargoManifestURL
	}
	if client == nil {
		client = &http.Client{
			Timeout: VersionTimeout,
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return http.ErrUseLastResponse
			},
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	return &VersionSource{
		version: fallback,
		url:     manifestURL,
		client:  client,
		ttl:     VersionTTL,
		failTTL: VersionFailTTL,
		ctx:     ctx,
		cancel:  cancel,
	}
}

var (
	defaultVersionOnce sync.Once
	defaultVersionSrc  *VersionSource
)

// DefaultVersionSource returns the process-wide AtomCode version tracker.
func DefaultVersionSource() *VersionSource {
	defaultVersionOnce.Do(func() {
		fallback := DefaultClientVersion
		if clientVerEnv != "" && semverRe.MatchString(clientVerEnv) {
			fallback = clientVerEnv
		}
		defaultVersionSrc = NewVersionSource(fallback, CargoManifestURL, nil)
	})
	return defaultVersionSrc
}

// CurrentVersion returns the best known version immediately and triggers a
// background refresh when the cache is stale.
func (v *VersionSource) CurrentVersion() string {
	v.mu.Lock()
	ver := v.version
	now := time.Now()
	fresh := !v.cachedAt.IsZero() && now.Sub(v.cachedAt) < v.ttl
	quiet := !v.failedAt.IsZero() && now.Sub(v.failedAt) < v.failTTL
	startRefresh := !v.closed && !fresh && !quiet && !v.inflight
	if startRefresh {
		v.inflight = true
		v.wg.Add(1)
	}
	v.mu.Unlock()

	if startRefresh {
		go v.refresh()
	}
	return ver
}

// Close cancels any in-flight version refresh and waits for it to exit.
// It is idempotent and clears cachedAt so callers can tell the cache is no
// longer being refreshed.
func (v *VersionSource) Close() {
	v.mu.Lock()
	if !v.closed {
		v.closed = true
		v.cachedAt = time.Time{}
		if v.cancel != nil {
			v.cancel()
		}
	}
	v.mu.Unlock()
	v.wg.Wait()
}

// Closed reports whether Close has been called on this version source.
func (v *VersionSource) Closed() bool {
	v.mu.Lock()
	defer v.mu.Unlock()
	return v.closed
}

func (v *VersionSource) refresh() {
	defer v.wg.Done()
	ctx, cancel := context.WithTimeout(v.ctx, VersionTimeout)
	defer cancel()

	ver, err := FetchClientVersion(ctx, v.client, v.url)
	v.mu.Lock()
	defer v.mu.Unlock()
	v.inflight = false
	if err != nil {
		v.failedAt = time.Now()
		slog.Debug("atomcode version manifest refresh failed", "url", v.url, "err", err)
		return
	}
	v.version = ver
	v.cachedAt = time.Now()
	v.failedAt = time.Time{}
}

// FetchClientVersion fetches and parses workspace.package.version from url.
func FetchClientVersion(ctx context.Context, client *http.Client, url string) (string, error) {
	if client == nil {
		client = &http.Client{Timeout: VersionTimeout}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return "", fmt.Errorf("build version manifest request: %w", err)
	}
	req.Header.Set("Accept", "text/plain")
	resp, err := client.Do(req)
	if err != nil {
		return "", fmt.Errorf("fetch version manifest: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "", fmt.Errorf("version manifest returned HTTP %d", resp.StatusCode)
	}
	raw, err := readCapped(resp.Body, MaxMetadataBytes)
	if err != nil {
		return "", fmt.Errorf("read version manifest: %w", err)
	}
	ver := ExtractVersionFromManifest(string(raw))
	if ver == "" {
		return "", fmt.Errorf("version manifest has no valid workspace.package.version")
	}
	return ver, nil
}

func readCapped(r io.Reader, max int64) ([]byte, error) {
	limited := io.LimitReader(r, max+1)
	data, err := io.ReadAll(limited)
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > max {
		return nil, fmt.Errorf("response body exceeds %d bytes", max)
	}
	return data, nil
}

// MasterKey returns the configured override master key or the built-in default.
func MasterKey() string {
	if v := strings.TrimSpace(os.Getenv("ATOMCODE_MASTER_KEY_HEX")); len(v) == 64 {
		return v
	}
	return MasterKeyHex
}
