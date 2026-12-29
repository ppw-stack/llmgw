package workbuddy

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"time"

	"github.com/pw/llmgw/internal/preset"
)

const (
	turingChannelID   = 109144
	turingProductName = "WorkBuddy"

	sdkPollTick      = 15 * time.Second
	sdkNativeTimeout = 25 * time.Second
)

// turingRunnerCJS is executed inside an isolated native Node.js subprocess
// (macOS or Windows) to probe or mint an X-Device-Token via the official
// Turing Shield SDK. The token itself is written exclusively to
// TURING_OUT_FILE (0600) so it never appears in stdout/stderr logs.
const turingRunnerCJS = `'use strict';
const fs = require('fs');
const path = require('path');

const mode = (process.env.TURING_MODE || 'token').trim();
const sdkDir = (process.env.TURING_SDK_DIR || '').trim();
const outFile = (process.env.TURING_OUT_FILE || '').trim();
const pumpPath = (process.env.TURING_PUMP_NODE || '').trim();
const channelId = Number(process.env.TURING_CHANNEL_ID || '109144');
const productName = (process.env.TURING_PRODUCT_NAME || 'WorkBuddy').trim();
const productVersion = (process.env.TURING_PRODUCT_VERSION || '5.13.2').trim();
const timeoutMs = Number(process.env.TURING_TIMEOUT_MS || '20000');

function writeOut(obj) {
  if (!outFile) return;
  const tmp = outFile + '.tmp';
  fs.writeFileSync(tmp, JSON.stringify(obj), { mode: 0o600 });
  fs.renameSync(tmp, outFile);
}

let pumpTimer = null;
function stopPump() {
  if (pumpTimer) {
    clearInterval(pumpTimer);
    pumpTimer = null;
  }
}

const watchdog = setTimeout(() => {
  stopPump();
  try { writeOut({ ok: false, error: 'turing sdk watchdog timeout' }); } catch (_) {}
  process.exit(3);
}, Math.max(3000, timeoutMs));
if (watchdog.unref) watchdog.unref();

async function main() {
  if (!sdkDir) {
    throw new Error('TURING_SDK_DIR is empty');
  }
  if (pumpPath && fs.existsSync(pumpPath)) {
    const p = require(pumpPath);
    if (p && typeof p.pump === 'function') {
      pumpTimer = setInterval(() => {
        try { p.pump(); } catch (_) {}
      }, 10);
    }
  }

  let sdk;
  const indexPath = path.join(sdkDir, 'index.cjs');
  const nativePath = path.join(sdkDir, 'build', 'Release', 'turing_sdk.node');
  if (fs.existsSync(indexPath)) {
    sdk = require(indexPath);
  } else if (fs.existsSync(nativePath)) {
    sdk = require(nativePath);
  } else {
    throw new Error('turing_sdk.node not found in SDK directory');
  }

  if (typeof sdk.isSupported === 'function' && !sdk.isSupported()) {
    throw new Error('turing SDK reports unsupported platform');
  }

  if (mode === 'probe') {
    writeOut({ ok: true, supported: true });
    try { process.stdout.write(JSON.stringify({ ok: true, supported: true }) + '\n'); } catch (_) {}
    stopPump();
    clearTimeout(watchdog);
    process.exit(0);
  }

  if (typeof sdk.configure === 'function') {
    // 4th parameter disables system keychain writes on 5.13.x SDK builds.
    sdk.configure(channelId, productName, productVersion, false);
  }
  if (typeof sdk.fetchDeviceToken !== 'function') {
    throw new Error('turing SDK missing fetchDeviceToken()');
  }
  const res = await Promise.resolve(sdk.fetchDeviceToken({
    usingCachedMessage: false,
    includesOutdatedMessage: false,
    includesDeviceInfo: true,
    timeoutMs: Math.max(1000, timeoutMs - 2000),
  }));
  let token = '';
  if (typeof res === 'string') {
    token = res.trim();
  } else if (res && typeof res === 'object') {
    if (typeof res.token === 'string') token = res.token.trim();
    else if (typeof res.deviceToken === 'string') token = res.deviceToken.trim();
  }
  if (!token) {
    throw new Error('turing SDK returned empty token');
  }
  writeOut({ ok: true, token });
  try { process.stdout.write(JSON.stringify({ ok: true, len: token.length }) + '\n'); } catch (_) {}
  stopPump();
  clearTimeout(watchdog);
  process.exit(0);
}

main().catch((err) => {
  stopPump();
  clearTimeout(watchdog);
  const msg = err && err.message ? String(err.message) : String(err);
  try { writeOut({ ok: false, error: msg }); } catch (_) {}
  try { process.stderr.write(msg + '\n'); } catch (_) {}
  process.exit(2);
});
`

type sdkExecRequest struct {
	mode string // "probe" or "token"
	info *ManagedSDKInfo
}

type sdkRunnerOutput struct {
	OK        bool   `json:"ok"`
	Supported bool   `json:"supported,omitempty"`
	Token     string `json:"token,omitempty"`
	Error     string `json:"error,omitempty"`
}

func (m *DeviceTokenManager) runSDKLoop(ctx context.Context) {
	ticker := time.NewTicker(sdkPollTick)
	defer ticker.Stop()

	for {
		m.sdkTick(ctx)
		select {
		case <-ctx.Done():
			return
		case <-m.wakeCh:
		case <-ticker.C:
		}
	}
}

type sdkDueInstance struct {
	name string
	cfg  DeviceTokenConfig
}

func (m *DeviceTokenManager) sdkTick(ctx context.Context) {
	now := m.now()
	var due []sdkDueInstance

	m.mu.Lock()
	for name, st := range m.instances {
		if !st.config.SDKEnabled || st.sdkRun.running {
			continue
		}
		if !st.sdkRun.nextAttempt.IsZero() && now.Before(st.sdkRun.nextAttempt) {
			continue
		}
		st.sdkRun.running = true
		st.sdkRun.lastAttempt = now
		st.sdkRun.nextAttempt = now.Add(DeviceTokenSDKRetryDelay)
		due = append(due, sdkDueInstance{name: name, cfg: st.config})
	}
	m.mu.Unlock()

	for _, item := range due {
		if ctx.Err() != nil {
			m.mu.Lock()
			if st := m.instances[item.name]; st != nil {
				st.sdkRun.running = false
			}
			m.mu.Unlock()
			continue
		}
		m.refreshInstanceSDK(ctx, item)
	}
}

func (m *DeviceTokenManager) refreshInstanceSDK(ctx context.Context, item sdkDueInstance) {
	var firstErr error
	info, ok := m.ManagedSDK()
	if !ok {
		var berr error
		info, berr = m.Bootstrap(ctx, false)
		if berr != nil {
			firstErr = berr
		}
	}

	var minted *cachedDeviceToken
	if firstErr == nil {
		fctx, cancel := context.WithTimeout(ctx, sdkNativeTimeout)
		tok, err := m.runSDKExec(fctx, sdkExecRequest{
			mode: "token",
			info: info,
		})
		cancel()
		if err != nil {
			firstErr = err
		} else if clean, cerr := CleanDeviceToken(tok); cerr != nil {
			firstErr = cerr
		} else {
			ts := m.now()
			minted = &cachedDeviceToken{
				token:     clean,
				updatedAt: ts,
				expiresAt: ts.Add(DeviceTokenSDKTokenTTL),
			}
		}
	}

	done := m.now()
	m.mu.Lock()
	if st := m.instances[item.name]; st != nil {
		st.sdkRun.running = false
		if minted != nil && firstErr == nil {
			st.sdkTokens[defaultTokenSlotKey] = minted
			st.sdkRun.lastSuccess = done
			st.sdkRun.lastError = ""
			st.sdkRun.nextAttempt = done.Add(item.cfg.sdkInterval())
		} else {
			if firstErr != nil {
				st.sdkRun.lastError = conciseErrorText(firstErr.Error(), 300)
			} else {
				st.sdkRun.lastError = "SDK 未能签发令牌"
			}
			st.sdkRun.nextAttempt = done.Add(DeviceTokenSDKRetryDelay)
		}
	}
	m.mu.Unlock()

	if firstErr != nil && ctx.Err() == nil {
		m.log.Warn("WorkBuddy managed Turing SDK refresh failed",
			"instance", item.name, "err", conciseErrorText(firstErr.Error(), 240))
	} else if minted != nil {
		m.log.Info("WorkBuddy managed Turing SDK refreshed token",
			"instance", item.name, "len", len(minted.token))
	}
}

// MintNativeToken runs the installed native macOS/Windows Turing SDK once and
// returns a validated v3: X-Device-Token. Used by the standalone
// `llmgw workbuddy-pusher` command.
func (m *DeviceTokenManager) MintNativeToken(ctx context.Context) (string, error) {
	if m == nil {
		return "", errors.New("device token manager is nil")
	}
	info, ok := m.ManagedSDK()
	if !ok {
		var err error
		info, err = m.Bootstrap(ctx, false)
		if err != nil {
			return "", err
		}
	}
	fctx, cancel := context.WithTimeout(ctx, sdkNativeTimeout)
	defer cancel()
	tok, err := m.runSDKExec(fctx, sdkExecRequest{
		mode: "token",
		info: info,
	})
	if err != nil {
		return "", err
	}
	return CleanDeviceToken(tok)
}

func (m *DeviceTokenManager) runSDKExec(ctx context.Context, req sdkExecRequest) (string, error) {
	if m.sdkExecFn != nil {
		return m.sdkExecFn(ctx, req)
	}
	return m.execManagedSDK(ctx, req)
}

func (m *DeviceTokenManager) execManagedSDK(ctx context.Context, req sdkExecRequest) (string, error) {
	if req.info == nil || !req.info.Installed {
		return "", errors.New("managed Turing SDK is not installed")
	}
	runRoot := filepath.Join(m.managedRootDir(), "run")
	if err := os.MkdirAll(runRoot, 0o700); err != nil {
		return "", fmt.Errorf("create SDK run dir: %w", err)
	}
	tmpDir, err := os.MkdirTemp(runRoot, "job-*")
	if err != nil {
		return "", fmt.Errorf("create SDK job dir: %w", err)
	}
	defer func() { _ = os.RemoveAll(tmpDir) }()

	scriptPath := filepath.Join(tmpDir, "runner.cjs")
	outPath := filepath.Join(tmpDir, "out.json")
	if err := os.WriteFile(scriptPath, []byte(turingRunnerCJS), 0o600); err != nil {
		return "", fmt.Errorf("write SDK runner script: %w", err)
	}

	timeoutMs := int((sdkNativeTimeout - 3*time.Second) / time.Millisecond)
	if timeoutMs < 5000 {
		timeoutMs = 5000
	}

	cmd := exec.CommandContext(ctx, req.info.NodeBinaryPath, scriptPath)
	env := sdkMinimalNativeEnv(m.hostOS)
	env = append(env,
		"TURING_MODE="+req.mode,
		"TURING_SDK_DIR="+req.info.SDKDir,
		"TURING_OUT_FILE="+outPath,
		"TURING_CHANNEL_ID="+strconv.Itoa(turingChannelID),
		"TURING_PRODUCT_NAME="+turingProductName,
		"TURING_PRODUCT_VERSION="+preset.WorkBuddyClientVersion,
		"TURING_TIMEOUT_MS="+strconv.Itoa(timeoutMs),
	)
	if req.info.PumpNodePath != "" {
		env = append(env, "TURING_PUMP_NODE="+req.info.PumpNodePath)
	}
	cmd.Env = env
	cmd.Dir = tmpDir
	configureSubprocessGroup(cmd)

	var stderrFile *os.File
	stderrPath := filepath.Join(tmpDir, "stderr.txt")
	if f, ferr := os.OpenFile(stderrPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600); ferr == nil {
		stderrFile = f
		cmd.Stderr = f
	}
	cmd.Stdout = nil
	cmd.Stdin = nil

	if err := cmd.Start(); err != nil {
		if stderrFile != nil {
			_ = stderrFile.Close()
		}
		return "", fmt.Errorf("start Turing SDK subprocess: %w", err)
	}

	doneCh := make(chan error, 1)
	go func() {
		doneCh <- cmd.Wait()
	}()

	var waitErr error
	select {
	case waitErr = <-doneCh:
	case <-ctx.Done():
		killSubprocessGroup(cmd)
		<-doneCh
		if stderrFile != nil {
			_ = stderrFile.Close()
		}
		return "", fmt.Errorf("managed SDK subprocess timed out: %w", ctx.Err())
	}
	if stderrFile != nil {
		_ = stderrFile.Close()
	}

	if parsed, ok := readSDKRunnerOutput(outPath); ok {
		if parsed.OK {
			if req.mode == "probe" {
				if !parsed.Supported {
					return "", errors.New("managed SDK probe reported unsupported")
				}
				return "ok", nil
			}
			return parsed.Token, nil
		}
		if parsed.Error != "" {
			return "", errors.New(conciseErrorText(parsed.Error, 240))
		}
	}
	if waitErr != nil {
		stderrBytes, _ := os.ReadFile(stderrPath)
		errMsg := conciseErrorText(string(stderrBytes), 200)
		if errMsg != "" {
			return "", fmt.Errorf("managed SDK exited with error: %s", errMsg)
		}
		return "", fmt.Errorf("managed SDK exited with error: %w", waitErr)
	}
	return "", errors.New("managed SDK produced no output")
}

func readSDKRunnerOutput(outPath string) (*sdkRunnerOutput, bool) {
	rawOut, err := os.ReadFile(outPath)
	if err != nil || len(bytes.TrimSpace(rawOut)) == 0 {
		return nil, false
	}
	var parsed sdkRunnerOutput
	if err := json.Unmarshal(rawOut, &parsed); err != nil {
		return nil, false
	}
	return &parsed, true
}

func sdkMinimalNativeEnv(hostOS string) []string {
	var keys []string
	if hostOS == "windows" {
		keys = []string{
			"SystemRoot", "WINDIR", "SystemDrive", "TEMP", "TMP",
			"USERPROFILE", "LOCALAPPDATA", "APPDATA", "ProgramData",
			"ComSpec", "PATH", "PATHEXT",
		}
	} else {
		keys = []string{"PATH", "HOME", "TMPDIR", "LANG", "LC_ALL"}
	}
	env := make([]string, 0, len(keys)+8)
	for _, k := range keys {
		if v := os.Getenv(k); v != "" {
			env = append(env, k+"="+v)
		}
	}
	return env
}
