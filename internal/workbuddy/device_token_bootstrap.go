package workbuddy

import (
	"archive/tar"
	"archive/zip"
	"bufio"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

const (
	// officialWorkBuddyUpdateURL is Tencent's official desktop update feed.
	officialWorkBuddyUpdateURL = "https://copilot.tencent.com/v2/update"
	// officialWorkBuddyDownloadPrefix restricts downloaded installers to
	// Tencent's official WorkBuddy CDN origin.
	officialWorkBuddyDownloadPrefix = "https://download.codebuddy.cn/"
	// officialWorkBuddySeedVersion asks the update feed for the latest 5.13.x
	// release (5.0.0 stops at an intermediate 5.3.x jump on macOS).
	officialWorkBuddySeedVersion = "5.10.0"

	// officialNodeVersion matches WorkBuddy 5.13.x's Electron Node ABI (v22).
	officialNodeVersion     = "22.21.1"
	officialNodeDistBaseURL = "https://nodejs.org/dist/v" + officialNodeVersion

	managedManifestFile = "manifest.json"
	maxInstallerBytes   = 600 << 20 // 600 MiB safety cap
	maxNodeArchiveBytes = 128 << 20 // 128 MiB safety cap
)

type workBuddyUpdateFeed struct {
	Version        string `json:"version"`
	ProductVersion string `json:"productVersion"`
	URL            string `json:"url"`
	SHA256Hash     string `json:"sha256hash"`
}

type bootstrapTarget struct {
	updatePlatform string
	isZipInstaller bool
	nodeArchive    string
	nodeIsTarGz    bool
	needsSevenZ    bool
	needsClang     bool
}

func (m *DeviceTokenManager) bootstrapTarget() (bootstrapTarget, []string, bool) {
	var t bootstrapTarget
	switch m.hostOS + "/" + m.hostArch {
	case "darwin/arm64":
		t = bootstrapTarget{
			updatePlatform: "workbuddy-darwin-arm64",
			isZipInstaller: true,
			nodeArchive:    "node-v" + officialNodeVersion + "-darwin-arm64.tar.gz",
			nodeIsTarGz:    true,
			needsClang:     true,
		}
	case "darwin/amd64":
		t = bootstrapTarget{
			updatePlatform: "workbuddy-darwin-x64",
			isZipInstaller: true,
			nodeArchive:    "node-v" + officialNodeVersion + "-darwin-x64.tar.gz",
			nodeIsTarGz:    true,
			needsClang:     true,
		}
	case "windows/amd64":
		t = bootstrapTarget{
			updatePlatform: "workbuddy-win32-x64-user",
			isZipInstaller: false,
			nodeArchive:    "node-v" + officialNodeVersion + "-win-x64.zip",
			needsSevenZ:    true,
		}
	default:
		return bootstrapTarget{}, nil, false
	}

	var missing []string
	if t.needsClang {
		if _, err := exec.LookPath("clang"); err != nil {
			missing = append(missing, "clang")
		}
	}
	if t.needsSevenZ {
		if findSevenZBinary() == "" {
			missing = append(missing, "7z")
		}
	}
	return t, missing, true
}

// BootstrapStatus returns the redacted download/runtime status of the managed
// Turing SDK.
func (m *DeviceTokenManager) BootstrapStatus() BootstrapStatusView {
	_, missing, supported := m.bootstrapTarget()

	m.bootstrapMu.RLock()
	state := m.bootstrapState
	msg := m.bootstrapMsg
	errStr := m.bootstrapErr
	at := m.bootstrapAt
	var sdkCopy *ManagedSDKInfo
	if m.managedSDK != nil {
		cp := *m.managedSDK
		sdkCopy = &cp
	}
	m.bootstrapMu.RUnlock()

	return BootstrapStatusView{
		State:       state,
		Message:     msg,
		Error:       errStr,
		UpdatedAt:   formatOptionalRFC3339(at),
		Supported:   supported,
		HostOS:      m.hostOS,
		HostArch:    m.hostArch,
		MissingDeps: missing,
		ManagedSDK:  sdkCopy,
	}
}

func (m *DeviceTokenManager) setBootstrapState(state, msg, errStr string, info *ManagedSDKInfo) {
	m.bootstrapMu.Lock()
	m.bootstrapState = state
	m.bootstrapMsg = msg
	m.bootstrapErr = errStr
	m.bootstrapAt = m.now()
	if info != nil {
		cp := *info
		m.managedSDK = &cp
	}
	m.bootstrapMu.Unlock()
}

// ManagedSDK returns the currently installed managed SDK info, loading the
// manifest from disk if needed.
func (m *DeviceTokenManager) ManagedSDK() (*ManagedSDKInfo, bool) {
	m.bootstrapMu.RLock()
	if m.managedSDK != nil && m.managedSDK.Installed && m.managedSDKFilesPresent(m.managedSDK) {
		cp := *m.managedSDK
		m.bootstrapMu.RUnlock()
		return &cp, true
	}
	m.bootstrapMu.RUnlock()

	info, err := m.loadManagedSDKManifest()
	if err != nil || info == nil || !info.Installed {
		return nil, false
	}
	m.bootstrapMu.Lock()
	m.managedSDK = info
	if m.bootstrapState == "idle" {
		m.bootstrapState = "ready"
	}
	m.bootstrapMu.Unlock()
	cp := *info
	return &cp, true
}

func (m *DeviceTokenManager) managedSDKFilesPresent(info *ManagedSDKInfo) bool {
	if info == nil {
		return false
	}
	if !fileExistsRegular(filepath.Join(info.SDKDir, "build", "Release", "turing_sdk.node")) {
		return false
	}
	if !fileExistsRegular(info.NodeBinaryPath) {
		return false
	}
	if m.hostOS == "darwin" && info.PumpNodePath != "" && !fileExistsRegular(info.PumpNodePath) {
		return false
	}
	return true
}

func (m *DeviceTokenManager) loadManagedSDKManifest() (*ManagedSDKInfo, error) {
	root := m.managedRootDir()
	raw, err := os.ReadFile(filepath.Join(root, managedManifestFile))
	if err != nil {
		return nil, err
	}
	var info ManagedSDKInfo
	if err := json.Unmarshal(raw, &info); err != nil {
		return nil, fmt.Errorf("parse managed SDK manifest: %w", err)
	}
	info.SDKDir = filepath.Join(root, "native", "turing-sdk")
	if m.hostOS == "windows" {
		info.NodeBinaryPath = filepath.Join(root, "node-win", "node.exe")
	} else {
		info.NodeBinaryPath = filepath.Join(root, "node", "bin", "node")
	}
	pumpCandidate := filepath.Join(root, "pump.node")
	if fileExistsRegular(pumpCandidate) {
		info.PumpNodePath = pumpCandidate
		info.PumpCompiled = true
	}
	info.Installed = m.managedSDKFilesPresent(&info)
	return &info, nil
}

// Bootstrap downloads, verifies (SHA-256), extracts, and initializes the
// official WorkBuddy Turing SDK and Node.js runtime into <dataDir>/turing-sdk/.
// When force is false and a valid managed SDK is already installed, it returns
// immediately without re-downloading.
func (m *DeviceTokenManager) Bootstrap(ctx context.Context, force bool) (*ManagedSDKInfo, error) {
	if !force {
		if info, ok := m.ManagedSDK(); ok {
			return info, nil
		}
	}

	target, missing, supported := m.bootstrapTarget()
	if !supported {
		err := fmt.Errorf("当前运行平台 %s/%s 不支持本地内置 Turing SDK（官方仅发布 macOS/Windows 原生库，Wine 虚拟环境令牌会触发 12153 吊销）；请在 macOS 或 Windows 真机上运行 llmgw workbuddy-pusher 远程推送，或配置外部 HTTP Feeder", m.hostOS, m.hostArch)
		m.setBootstrapState("error", "", err.Error(), nil)
		return nil, err
	}
	if len(missing) > 0 {
		err := fmt.Errorf("缺少运行依赖: %s（macOS 请安装 Xcode Command Line Tools，Windows 请安装 7-Zip）", strings.Join(missing, ", "))
		m.setBootstrapState("error", "", err.Error(), nil)
		return nil, err
	}

	select {
	case m.bootstrapSem <- struct{}{}:
		defer func() { <-m.bootstrapSem }()
	case <-ctx.Done():
		return nil, ctx.Err()
	}

	// Double-check after acquiring the single-flight semaphore.
	if !force {
		if info, ok := m.ManagedSDK(); ok {
			return info, nil
		}
	}

	root := m.managedRootDir()
	if err := os.MkdirAll(root, 0o700); err != nil {
		err = fmt.Errorf("create managed SDK root: %w", err)
		m.setBootstrapState("error", "", err.Error(), nil)
		return nil, err
	}
	tmpDir, err := os.MkdirTemp(root, ".stage-*")
	if err != nil {
		err = fmt.Errorf("create staging directory: %w", err)
		m.setBootstrapState("error", "", err.Error(), nil)
		return nil, err
	}
	defer func() { _ = os.RemoveAll(tmpDir) }()

	finalSDKDir := filepath.Join(root, "native", "turing-sdk")
	var feed *workBuddyUpdateFeed
	var variant string
	if !force && fileExistsRegular(filepath.Join(finalSDKDir, "build", "Release", "turing_sdk.node")) {
		if v, verr := verifyDomesticSDKVariant(finalSDKDir); verr == nil {
			variant = v
		}
	}
	if variant == "" {
		// 1. Query Tencent's official update feed.
		m.setBootstrapState("downloading_sdk", "正在查询官方 WorkBuddy 更新源并下载安装包…", "", nil)
		feed, err = m.fetchWorkBuddyUpdateFeed(ctx, target.updatePlatform)
		if err != nil {
			m.setBootstrapState("error", "", conciseErrorText(err.Error(), 300), nil)
			return nil, err
		}

		installerExt := ".exe"
		if target.isZipInstaller {
			installerExt = ".zip"
		}
		installerPath := filepath.Join(tmpDir, "workbuddy"+installerExt)
		if err := m.downloadAndVerifySHA256(ctx, feed.URL, installerPath, feed.SHA256Hash, maxInstallerBytes); err != nil {
			err = fmt.Errorf("下载并校验官方 WorkBuddy 安装包失败: %w", err)
			m.setBootstrapState("error", "", conciseErrorText(err.Error(), 300), nil)
			return nil, err
		}

		// 2. Extract only native/turing-sdk (~2 MB) and discard the installer.
		m.setBootstrapState("extracting_sdk", "正在校验 SHA-256 并提取 native/turing-sdk…", "", nil)
		stagedSDK := filepath.Join(tmpDir, "extracted-sdk")
		if target.isZipInstaller {
			err = extractTuringSDKFromZip(installerPath, stagedSDK)
		} else {
			err = extractTuringSDKFromNSIS(ctx, installerPath, tmpDir, stagedSDK)
		}
		// Delete the large installer immediately to reclaim disk space.
		_ = os.Remove(installerPath)
		if err != nil {
			err = fmt.Errorf("提取官方 Turing SDK 失败: %w", err)
			m.setBootstrapState("error", "", conciseErrorText(err.Error(), 300), nil)
			return nil, err
		}
		variant, err = verifyDomesticSDKVariant(stagedSDK)
		if err != nil {
			m.setBootstrapState("error", "", conciseErrorText(err.Error(), 300), nil)
			return nil, err
		}

		if err := replaceDirAtomic(stagedSDK, finalSDKDir); err != nil {
			err = fmt.Errorf("安装 Turing SDK 目录失败: %w", err)
			m.setBootstrapState("error", "", conciseErrorText(err.Error(), 300), nil)
			return nil, err
		}
	}

	// 3. Download and verify official Node.js runtime (reuse existing binary on
	// non-forced retry after a later initialization failure).
	var finalNodePath string
	if target.nodeIsTarGz {
		finalNodePath = filepath.Join(root, "node", "bin", "node")
	} else {
		finalNodePath = filepath.Join(root, "node-win", "node.exe")
	}
	var nodeSHA string
	if force || !fileExistsRegular(finalNodePath) {
		m.setBootstrapState("downloading_node", "正在下载并校验官方 Node.js v"+officialNodeVersion+" 运行时…", "", nil)
		nodeSHA, err = m.fetchNodeExpectedSHA256(ctx, target.nodeArchive)
		if err != nil {
			err = fmt.Errorf("查询官方 Node.js 校验和失败: %w", err)
			m.setBootstrapState("error", "", conciseErrorText(err.Error(), 300), nil)
			return nil, err
		}
		nodeArchivePath := filepath.Join(tmpDir, target.nodeArchive)
		nodeURL := strings.TrimRight(m.nodeDistBaseURL, "/") + "/" + target.nodeArchive
		if err := m.downloadAndVerifySHA256(ctx, nodeURL, nodeArchivePath, nodeSHA, maxNodeArchiveBytes); err != nil {
			err = fmt.Errorf("下载并校验官方 Node.js 失败: %w", err)
			m.setBootstrapState("error", "", conciseErrorText(err.Error(), 300), nil)
			return nil, err
		}
		if target.nodeIsTarGz {
			err = extractSingleFileFromTarGz(nodeArchivePath, "/bin/node", finalNodePath, 0o755)
		} else {
			err = extractSingleFileFromZip(nodeArchivePath, "/node.exe", finalNodePath, 0o755)
		}
		_ = os.Remove(nodeArchivePath)
		if err != nil {
			err = fmt.Errorf("提取 Node.js 运行时失败: %w", err)
			m.setBootstrapState("error", "", conciseErrorText(err.Error(), 300), nil)
			return nil, err
		}
	}

	// 4. Compile optional/required run-loop pump.
	m.setBootstrapState("initializing", "正在初始化运行环境并探测 SDK…", "", nil)
	pumpPath := filepath.Join(root, "pump.node")
	pumpCompiled := false
	isWinBinary := m.hostOS == "windows"
	compiled, cerr := compileDeviceTokenPumpTo(ctx, tmpDir, pumpPath, m.hostOS, m.hostArch, isWinBinary)
	if cerr != nil && m.hostOS != "darwin" {
		m.log.Warn("compile run-loop pump failed", "tmp_dir", tmpDir, "err", cerr)
	}
	if compiled != "" {
		pumpCompiled = true
	} else if m.hostOS == "darwin" {
		if cerr != nil {
			err = fmt.Errorf("编译 macOS CFRunLoop 辅助模块失败，请确认本机 clang 可用: %w", cerr)
		} else {
			err = errors.New("编译 macOS CFRunLoop 辅助模块失败，请确认本机 clang 可用")
		}
		m.setBootstrapState("error", "", err.Error(), nil)
		return nil, err
	} else {
		pumpPath = ""
	}

	ver := ""
	wbSHA := ""
	if feed != nil {
		ver = strings.TrimSpace(feed.ProductVersion)
		if ver == "" {
			ver = strings.TrimSpace(feed.Version)
		}
		wbSHA = strings.ToLower(feed.SHA256Hash)
	}
	info := &ManagedSDKInfo{
		Installed:      true,
		Platform:       target.updatePlatform,
		WorkBuddyVer:   ver,
		NodeVersion:    officialNodeVersion,
		Variant:        variant,
		InstalledAt:    m.now().UTC().Format(time.RFC3339),
		WorkBuddySHA:   wbSHA,
		NodeSHA:        strings.ToLower(nodeSHA),
		PumpCompiled:   pumpCompiled,
		SDKDir:         finalSDKDir,
		NodeBinaryPath: finalNodePath,
		PumpNodePath:   pumpPath,
	}

	// Probe the freshly installed SDK before finalizing manifest.json.
	if m.sdkExecFn == nil {
		probeCtx, cancel := context.WithTimeout(ctx, sdkNativeTimeout)
		_, probeErr := m.execManagedSDK(probeCtx, sdkExecRequest{
			mode: "probe",
			info: info,
		})
		cancel()
		if probeErr != nil {
			err = fmt.Errorf("官方 SDK 安装后探活失败: %w", probeErr)
			m.setBootstrapState("error", "", conciseErrorText(err.Error(), 300), nil)
			return nil, err
		}
	}

	if err := writeJSONAtomic(filepath.Join(root, managedManifestFile), info, 0o600); err != nil {
		err = fmt.Errorf("写入 SDK 清单失败: %w", err)
		m.setBootstrapState("error", "", conciseErrorText(err.Error(), 300), nil)
		return nil, err
	}

	m.setBootstrapState("ready", "官方 Turing SDK 已就绪", "", info)
	m.wake()
	cp := *info
	return &cp, nil
}

func (m *DeviceTokenManager) fetchWorkBuddyUpdateFeed(ctx context.Context, platform string) (*workBuddyUpdateFeed, error) {
	u, err := url.Parse(m.updateFeedBaseURL)
	if err != nil {
		return nil, fmt.Errorf("invalid update feed URL: %w", err)
	}
	q := u.Query()
	q.Set("platform", platform)
	q.Set("version", officialWorkBuddySeedVersion)
	u.RawQuery = q.Encode()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return nil, fmt.Errorf("build update feed request: %w", err)
	}
	req.Header.Set("Accept", "application/json")
	resp, err := m.downloadClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("request official update feed: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("official update feed returned HTTP %d", resp.StatusCode)
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return nil, fmt.Errorf("read official update feed: %w", err)
	}
	var feed workBuddyUpdateFeed
	if err := json.Unmarshal(raw, &feed); err != nil {
		return nil, fmt.Errorf("decode official update feed: %w", err)
	}
	feed.URL = strings.TrimSpace(feed.URL)
	feed.SHA256Hash = strings.ToLower(strings.TrimSpace(feed.SHA256Hash))
	if !strings.HasPrefix(feed.URL, m.allowedDownloadPrefix) {
		return nil, fmt.Errorf("refusing installer URL outside official CDN %q", m.allowedDownloadPrefix)
	}
	if !isHexSHA256(feed.SHA256Hash) {
		return nil, errors.New("official update feed did not return a valid 64-hex SHA-256 hash")
	}
	return &feed, nil
}

func (m *DeviceTokenManager) fetchNodeExpectedSHA256(ctx context.Context, archiveName string) (string, error) {
	sumsURL := strings.TrimRight(m.nodeDistBaseURL, "/") + "/SHASUMS256.txt"
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, sumsURL, nil)
	if err != nil {
		return "", fmt.Errorf("build Node SHASUMS request: %w", err)
	}
	resp, err := m.downloadClient.Do(req)
	if err != nil {
		return "", fmt.Errorf("fetch Node SHASUMS256.txt: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("node SHASUMS256.txt returned HTTP %d", resp.StatusCode)
	}
	scanner := bufio.NewScanner(io.LimitReader(resp.Body, 1<<20))
	for scanner.Scan() {
		fields := strings.Fields(scanner.Text())
		if len(fields) >= 2 && fields[1] == archiveName {
			hash := strings.ToLower(fields[0])
			if isHexSHA256(hash) {
				return hash, nil
			}
		}
	}
	if err := scanner.Err(); err != nil {
		return "", fmt.Errorf("read Node SHASUMS256.txt: %w", err)
	}
	return "", fmt.Errorf("archive %q not found in Node SHASUMS256.txt", archiveName)
}

func (m *DeviceTokenManager) downloadAndVerifySHA256(ctx context.Context, rawURL, destPath, expectedSHA string, maxBytes int64) error {
	expectedSHA = strings.ToLower(strings.TrimSpace(expectedSHA))
	if !isHexSHA256(expectedSHA) {
		return errors.New("invalid expected SHA-256 checksum")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return fmt.Errorf("build download request: %w", err)
	}
	resp, err := m.downloadClient.Do(req)
	if err != nil {
		return fmt.Errorf("download %s: %w", rawURL, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("download returned HTTP %d", resp.StatusCode)
	}

	f, err := os.OpenFile(destPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return fmt.Errorf("create download file: %w", err)
	}
	hasher := sha256.New()
	limited := io.LimitReader(resp.Body, maxBytes+1)
	written, copyErr := io.Copy(io.MultiWriter(f, hasher), limited)
	closeErr := f.Close()
	if copyErr != nil {
		_ = os.Remove(destPath)
		return fmt.Errorf("write download file: %w", copyErr)
	}
	if closeErr != nil {
		_ = os.Remove(destPath)
		return fmt.Errorf("close download file: %w", closeErr)
	}
	if written > maxBytes {
		_ = os.Remove(destPath)
		return fmt.Errorf("download exceeded size limit (%d bytes)", maxBytes)
	}
	gotSHA := hex.EncodeToString(hasher.Sum(nil))
	if gotSHA != expectedSHA {
		_ = os.Remove(destPath)
		return fmt.Errorf("SHA-256 mismatch: expected %s, got %s", expectedSHA, gotSHA)
	}
	return nil
}

func extractTuringSDKFromZip(zipPath, destSDKDir string) error {
	zr, err := zip.OpenReader(zipPath)
	if err != nil {
		return fmt.Errorf("open zip installer: %w", err)
	}
	defer func() { _ = zr.Close() }()

	const marker = "native/turing-sdk/"
	foundNode := false
	for _, f := range zr.File {
		name := filepath.ToSlash(f.Name)
		idx := strings.Index(name, marker)
		if idx < 0 {
			continue
		}
		rel := strings.TrimPrefix(name[idx+len(marker):], "/")
		if rel == "" {
			continue
		}
		targetPath, err := safeJoinUnder(destSDKDir, rel)
		if err != nil {
			return err
		}
		if f.FileInfo().IsDir() {
			if err := os.MkdirAll(targetPath, 0o755); err != nil {
				return fmt.Errorf("create sdk subdir: %w", err)
			}
			continue
		}
		if f.Mode()&os.ModeSymlink != 0 {
			continue
		}
		if err := os.MkdirAll(filepath.Dir(targetPath), 0o755); err != nil {
			return fmt.Errorf("create sdk parent dir: %w", err)
		}
		rc, err := f.Open()
		if err != nil {
			return fmt.Errorf("open zip entry %s: %w", rel, err)
		}
		mode := os.FileMode(0o644)
		if f.Mode()&0o111 != 0 || strings.HasSuffix(rel, ".node") || strings.HasSuffix(rel, ".dylib") {
			mode = 0o755
		}
		err = writeFileFromReader(targetPath, rc, mode, 64<<20)
		_ = rc.Close()
		if err != nil {
			return err
		}
		if strings.HasSuffix(rel, "build/Release/turing_sdk.node") {
			foundNode = true
		}
	}
	if !foundNode {
		return errors.New("turing_sdk.node not found in official macOS archive")
	}
	return nil
}

func extractTuringSDKFromNSIS(ctx context.Context, exePath, tmpDir, destSDKDir string) error {
	sevenZ := findSevenZBinary()
	if sevenZ == "" {
		return errors.New("7z binary not found")
	}
	nsisOut := filepath.Join(tmpDir, "nsis")
	cmd1 := exec.CommandContext(ctx, sevenZ, "x", "-y", exePath, "-o"+nsisOut, "$PLUGINSDIR/app-64.7z")
	if out, err := cmd1.CombinedOutput(); err != nil {
		return fmt.Errorf("7z extract app-64.7z: %w (%s)", err, conciseErrorText(string(out), 200))
	}
	appArchive := filepath.Join(nsisOut, "$PLUGINSDIR", "app-64.7z")
	if !fileExistsRegular(appArchive) {
		return errors.New("$PLUGINSDIR/app-64.7z not found inside official Windows installer")
	}
	sdkStage := filepath.Join(tmpDir, "sdk-raw")
	cmd2 := exec.CommandContext(ctx, sevenZ, "x", "-y", "-r", appArchive, "-o"+sdkStage, "*turing*")
	if out, err := cmd2.CombinedOutput(); err != nil {
		return fmt.Errorf("7z extract turing sdk: %w (%s)", err, conciseErrorText(string(out), 200))
	}

	var foundNode string
	_ = filepath.WalkDir(sdkStage, func(p string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return nil
		}
		if d.Name() == "turing_sdk.node" {
			foundNode = p
			return filepath.SkipAll
		}
		return nil
	})
	if foundNode == "" {
		return errors.New("turing_sdk.node not found inside official Windows installer")
	}
	// <sdkDir>/build/Release/turing_sdk.node -> climb 3 levels.
	sdkDir := filepath.Dir(filepath.Dir(filepath.Dir(foundNode)))
	return copyDir(sdkDir, destSDKDir)
}

func extractSingleFileFromZip(zipPath, suffix, destPath string, mode os.FileMode) error {
	zr, err := zip.OpenReader(zipPath)
	if err != nil {
		return fmt.Errorf("open zip: %w", err)
	}
	defer func() { _ = zr.Close() }()
	for _, f := range zr.File {
		if f.FileInfo().IsDir() || f.Mode()&os.ModeSymlink != 0 {
			continue
		}
		name := "/" + strings.TrimPrefix(filepath.ToSlash(f.Name), "/")
		if !strings.HasSuffix(name, suffix) {
			continue
		}
		if err := os.MkdirAll(filepath.Dir(destPath), 0o755); err != nil {
			return err
		}
		rc, err := f.Open()
		if err != nil {
			return err
		}
		err = writeFileFromReader(destPath, rc, mode, maxNodeArchiveBytes)
		_ = rc.Close()
		return err
	}
	return fmt.Errorf("file matching %q not found in zip archive", suffix)
}

func extractSingleFileFromTarGz(tgzPath, suffix, destPath string, mode os.FileMode) error {
	f, err := os.Open(tgzPath)
	if err != nil {
		return fmt.Errorf("open tar.gz: %w", err)
	}
	defer func() { _ = f.Close() }()
	gz, err := gzip.NewReader(f)
	if err != nil {
		return fmt.Errorf("open gzip stream: %w", err)
	}
	defer func() { _ = gz.Close() }()
	tr := tar.NewReader(gz)
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return fmt.Errorf("read tar entry: %w", err)
		}
		if hdr.Typeflag != tar.TypeReg {
			continue
		}
		name := "/" + strings.TrimPrefix(filepath.ToSlash(hdr.Name), "/")
		if !strings.HasSuffix(name, suffix) {
			continue
		}
		if err := os.MkdirAll(filepath.Dir(destPath), 0o755); err != nil {
			return err
		}
		return writeFileFromReader(destPath, tr, mode, maxNodeArchiveBytes)
	}
	return fmt.Errorf("file matching %q not found in tar.gz archive", suffix)
}

func verifyDomesticSDKVariant(sdkDir string) (string, error) {
	candidates := []string{
		filepath.Join(sdkDir, "turing-sdk-variant.json"),
		filepath.Join(sdkDir, "build", "Release", "turing-sdk-variant.json"),
	}
	variant := "domestic"
	for _, p := range candidates {
		raw, err := os.ReadFile(p)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return "", fmt.Errorf("read SDK variant marker %s: %w", filepath.Base(p), err)
		}
		var doc struct {
			Variant string `json:"variant"`
		}
		if err := json.Unmarshal(raw, &doc); err != nil {
			return "", fmt.Errorf("parse SDK variant marker: %w", err)
		}
		v := strings.ToLower(strings.TrimSpace(doc.Variant))
		if v != "domestic" {
			return "", fmt.Errorf("unexpected SDK variant %q (expected domestic)", doc.Variant)
		}
		variant = v
	}
	return variant, nil
}

func isHexSHA256(s string) bool {
	if len(s) != 64 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if (c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') {
			continue
		}
		return false
	}
	return true
}

func safeJoinUnder(baseDir, rel string) (string, error) {
	cleaned := filepath.Clean(filepath.FromSlash(rel))
	if cleaned == "." || cleaned == ".." || filepath.IsAbs(cleaned) || strings.HasPrefix(cleaned, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("unsafe archive path %q", rel)
	}
	full := filepath.Join(baseDir, cleaned)
	absBase, err := filepath.Abs(baseDir)
	if err != nil {
		return "", err
	}
	absFull, err := filepath.Abs(full)
	if err != nil {
		return "", err
	}
	if absFull != absBase && !strings.HasPrefix(absFull, absBase+string(filepath.Separator)) {
		return "", fmt.Errorf("archive path escapes destination: %q", rel)
	}
	return full, nil
}

func writeFileFromReader(destPath string, r io.Reader, mode os.FileMode, maxBytes int64) error {
	f, err := os.OpenFile(destPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, mode)
	if err != nil {
		return err
	}
	n, copyErr := io.Copy(f, io.LimitReader(r, maxBytes+1))
	closeErr := f.Close()
	if copyErr != nil {
		_ = os.Remove(destPath)
		return copyErr
	}
	if closeErr != nil {
		_ = os.Remove(destPath)
		return closeErr
	}
	if n > maxBytes {
		_ = os.Remove(destPath)
		return fmt.Errorf("extracted file exceeds limit (%d bytes)", maxBytes)
	}
	return nil
}

func copyDir(src, dst string) error {
	return filepath.WalkDir(src, func(p string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(src, p)
		if err != nil {
			return err
		}
		target := filepath.Join(dst, rel)
		if d.IsDir() {
			return os.MkdirAll(target, 0o755)
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return nil
		}
		in, err := os.Open(p)
		if err != nil {
			return err
		}
		defer func() { _ = in.Close() }()
		if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
			return err
		}
		return writeFileFromReader(target, in, info.Mode()&0o777, 64<<20)
	})
}

func replaceDirAtomic(src, dst string) error {
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return err
	}
	backup := dst + ".old"
	_ = os.RemoveAll(backup)
	hadOld := false
	if _, err := os.Stat(dst); err == nil {
		if err := os.Rename(dst, backup); err != nil {
			return err
		}
		hadOld = true
	}
	if err := os.Rename(src, dst); err != nil {
		if hadOld {
			_ = os.Rename(backup, dst)
		}
		return err
	}
	_ = os.RemoveAll(backup)
	return nil
}

func writeJSONAtomic(path string, v any, mode os.FileMode) error {
	raw, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	raw = append(raw, '\n')
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, raw, mode); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

func findSevenZBinary() string {
	for _, name := range []string{"7z", "7zz", "7za"} {
		if p, err := exec.LookPath(name); err == nil {
			return p
		}
	}
	return ""
}
