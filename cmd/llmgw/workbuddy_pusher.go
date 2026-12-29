package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/pw/llmgw/internal/workbuddy"
)

type workBuddyPusherConfig struct {
	BaseURL    string
	InstanceID int64
	PushToken  string
	AccountUID string
	Interval   time.Duration
	TTL        time.Duration
	DataDir    string
	Once       bool
	Platform   string
}

func runWorkBuddyPusher(args []string) int {
	cfg, err := parseWorkBuddyPusherFlags(args)
	if err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		fmt.Fprintf(os.Stderr, "workbuddy-pusher: %v\n", err)
		return 2
	}

	if runtime.GOOS != "darwin" && runtime.GOOS != "windows" {
		fmt.Fprintf(os.Stderr, "workbuddy-pusher: unsupported OS %s/%s — must run natively on macOS or Windows (Linux/Wine tokens trigger 12153 session revocation)\n",
			runtime.GOOS, runtime.GOARCH)
		return 1
	}

	logger := slog.New(slog.NewTextHandler(os.Stdout, &slog.HandlerOptions{Level: slog.LevelInfo}))
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	mgr := workbuddy.NewDeviceTokenManager(cfg.DataDir, logger)
	logger.Info("bootstrapping official native Turing SDK", "data_dir", cfg.DataDir, "platform", cfg.Platform)
	info, err := mgr.Bootstrap(ctx, false)
	if err != nil {
		logger.Error("bootstrap native Turing SDK failed", "err", err)
		return 1
	}
	logger.Info("native Turing SDK ready",
		"platform", info.Platform, "workbuddy_version", info.WorkBuddyVer, "pump", info.PumpCompiled)

	httpClient := &http.Client{Timeout: 20 * time.Second}

	pushOne := func() error {
		t0 := time.Now()
		tok, err := mgr.MintNativeToken(ctx)
		if err != nil {
			return fmt.Errorf("mint native X-Device-Token: %w", err)
		}
		issuedAt, downgraded := workbuddy.InspectV3Token(tok)
		if downgraded {
			logger.Warn("minted X-Device-Token is in offline downgraded state (first byte 0x01); check host network connectivity")
		}
		if err := pushWorkBuddyDeviceToken(ctx, httpClient, cfg, tok); err != nil {
			return err
		}
		issuedStr := ""
		if !issuedAt.IsZero() {
			issuedStr = issuedAt.Format(time.RFC3339)
		}
		logger.Info("pushed native X-Device-Token",
			"instance", cfg.InstanceID, "uid", cfg.AccountUID, "platform", cfg.Platform,
			"len", len(tok), "issued_at", issuedStr, "downgraded", downgraded,
			"elapsed_ms", time.Since(t0).Milliseconds())
		return nil
	}

	if err := pushOne(); err != nil {
		logger.Error("initial X-Device-Token push failed", "err", err)
		if cfg.Once {
			return 1
		}
	} else if cfg.Once {
		return 0
	}

	nextDelay := cfg.Interval
	for {
		timer := time.NewTimer(nextDelay)
		select {
		case <-ctx.Done():
			timer.Stop()
			logger.Info("workbuddy-pusher stopping")
			return 0
		case <-timer.C:
			if err := pushOne(); err != nil {
				logger.Warn("X-Device-Token push failed; retrying soon", "err", err)
				nextDelay = 30 * time.Second
			} else {
				nextDelay = cfg.Interval
			}
		}
	}
}

func parseWorkBuddyPusherFlags(args []string) (workBuddyPusherConfig, error) {
	fs := flag.NewFlagSet("workbuddy-pusher", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)

	defaultURL := strings.TrimSpace(os.Getenv("LLMGW_URL"))
	defaultInst := int64(0)
	if raw := strings.TrimSpace(os.Getenv("LLMGW_INSTANCE")); raw != "" {
		if n, err := strconv.ParseInt(raw, 10, 64); err == nil {
			defaultInst = n
		}
	}
	defaultToken := strings.TrimSpace(os.Getenv("LLMGW_PUSH_TOKEN"))
	defaultTokenFile := strings.TrimSpace(os.Getenv("LLMGW_PUSH_TOKEN_FILE"))
	defaultUID := strings.TrimSpace(os.Getenv("LLMGW_ACCOUNT_UID"))
	defaultDataDir := strings.TrimSpace(os.Getenv("LLMGW_DATA_DIR"))
	if defaultDataDir == "" {
		if home, err := os.UserHomeDir(); err == nil && home != "" {
			defaultDataDir = filepath.Join(home, ".llmgw", "turing-sdk-pusher")
		} else {
			defaultDataDir = filepath.Join(".", "turing-sdk-pusher")
		}
	}
	defaultInterval := 3 * time.Minute
	if raw := strings.TrimSpace(os.Getenv("LLMGW_PUSH_INTERVAL")); raw != "" {
		if d, err := time.ParseDuration(raw); err == nil {
			defaultInterval = d
		}
	}
	defaultTTL := 10 * time.Minute
	if raw := strings.TrimSpace(os.Getenv("LLMGW_PUSH_TTL")); raw != "" {
		if d, err := time.ParseDuration(raw); err == nil {
			defaultTTL = d
		}
	}

	var (
		rawURL    = fs.String("url", defaultURL, "llmgw gateway base URL (env: LLMGW_URL)")
		instID    = fs.Int64("instance", defaultInst, "target WorkBuddy instance ID (env: LLMGW_INSTANCE)")
		token     = fs.String("token", defaultToken, "per-instance push token (env: LLMGW_PUSH_TOKEN)")
		tokenFile = fs.String("token-file", defaultTokenFile, "file containing the push token (env: LLMGW_PUSH_TOKEN_FILE)")
		uid       = fs.String("uid", defaultUID, "optional target WorkBuddy account UID (env: LLMGW_ACCOUNT_UID)")
		interval  = fs.Duration("interval", defaultInterval, "refresh/push interval, 1m..10m (env: LLMGW_PUSH_INTERVAL)")
		ttl       = fs.Duration("ttl", defaultTTL, "pushed token TTL (env: LLMGW_PUSH_TTL)")
		dataDir   = fs.String("data-dir", defaultDataDir, "local cache dir for official Turing SDK (env: LLMGW_DATA_DIR)")
		once      = fs.Bool("once", false, "mint and push a single token then exit")
	)
	if err := fs.Parse(args); err != nil {
		return workBuddyPusherConfig{}, err
	}

	u, err := url.Parse(strings.TrimRight(strings.TrimSpace(*rawURL), "/"))
	if err != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") {
		return workBuddyPusherConfig{}, errors.New("--url must be a valid http:// or https:// gateway URL")
	}
	if *instID <= 0 {
		return workBuddyPusherConfig{}, errors.New("--instance must be a positive WorkBuddy instance ID")
	}
	pushTok := strings.TrimSpace(*token)
	if pushTok == "" && strings.TrimSpace(*tokenFile) != "" {
		raw, rerr := os.ReadFile(strings.TrimSpace(*tokenFile))
		if rerr != nil {
			return workBuddyPusherConfig{}, fmt.Errorf("read --token-file: %w", rerr)
		}
		pushTok = strings.TrimSpace(string(raw))
	}
	if pushTok == "" {
		return workBuddyPusherConfig{}, errors.New("--token or --token-file (or LLMGW_PUSH_TOKEN) is required")
	}
	if *interval < time.Minute || *interval > 10*time.Minute {
		return workBuddyPusherConfig{}, errors.New("--interval must be between 1m and 10m")
	}
	if *ttl < 0 || *ttl > workbuddy.DeviceTokenMaxPushTTL {
		return workBuddyPusherConfig{}, errors.New("--ttl must be between 0s and 24h")
	}
	cleanUID := strings.TrimSpace(*uid)
	if cleanUID != "" && workbuddy.SanitizeDeviceTokenKey(cleanUID) == "" {
		return workBuddyPusherConfig{}, errors.New("--uid contains invalid characters")
	}
	plat := "windows"
	if runtime.GOOS == "darwin" {
		plat = "macos"
	}
	return workBuddyPusherConfig{
		BaseURL:    u.String(),
		InstanceID: *instID,
		PushToken:  pushTok,
		AccountUID: cleanUID,
		Interval:   *interval,
		TTL:        *ttl,
		DataDir:    strings.TrimSpace(*dataDir),
		Once:       *once,
		Platform:   plat,
	}, nil
}

func pushWorkBuddyDeviceToken(ctx context.Context, client *http.Client, cfg workBuddyPusherConfig, deviceToken string) error {
	endpoint := fmt.Sprintf("%s/admin/api/instances/%d/workbuddy/device-token", cfg.BaseURL, cfg.InstanceID)
	if cfg.AccountUID != "" {
		endpoint = fmt.Sprintf("%s/admin/api/instances/%d/workbuddy/accounts/%s/device-token",
			cfg.BaseURL, cfg.InstanceID, url.PathEscape(cfg.AccountUID))
	}
	payload, err := json.Marshal(map[string]any{
		"token":       deviceToken,
		"ttl_seconds": int(cfg.TTL / time.Second),
		"platform":    cfg.Platform,
	})
	if err != nil {
		return fmt.Errorf("marshal push payload: %w", err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPut, endpoint, bytes.NewReader(payload))
	if err != nil {
		return fmt.Errorf("build push request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+cfg.PushToken)

	resp, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("push X-Device-Token to %s: %w", endpoint, err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 8<<10))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		msg := strings.TrimSpace(string(raw))
		if msg == "" {
			msg = resp.Status
		}
		return fmt.Errorf("gateway rejected X-Device-Token push (HTTP %d): %s", resp.StatusCode, msg)
	}
	return nil
}
