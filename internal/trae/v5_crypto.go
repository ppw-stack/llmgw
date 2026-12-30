package trae

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	_ "embed"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"time"
)

//go:embed v5_template.json
var v5TemplateBytes []byte

// baseKeyHex is the Trae CN 3.4.44 client AES-256-GCM base key.
const baseKeyHex = "6195f24ca4d430f8a4833de7db8dac37d148a084e7464a351ffa68585c16b955"

var baseKey = mustDecodeBaseKey()

func mustDecodeBaseKey() []byte {
	k, err := hex.DecodeString(baseKeyHex)
	if err != nil || len(k) != 32 {
		panic("trae: invalid embedded v5 base key")
	}
	return k
}

// SealedPayload holds an AES-256-GCM encrypted Trae CN v5 body and its headers.
type SealedPayload struct {
	Body string // base64(nonce || ciphertext || tag)
	Pin  string // hex(salt)
	At   string // unix seconds used as AAD
}

// SealV5 encrypts plain JSON with AES-256-GCM using baseKey XORed with an
// 8-byte salt in its first 8 bytes, a 12-byte nonce, and unix seconds as AAD.
func SealV5(plain []byte, salt, nonce []byte, at int64) (SealedPayload, error) {
	if len(salt) == 0 {
		salt = make([]byte, 8)
		if _, err := rand.Read(salt); err != nil {
			return SealedPayload{}, fmt.Errorf("generate v5 salt: %w", err)
		}
	}
	if len(salt) != 8 {
		return SealedPayload{}, errors.New("v5 salt must be 8 bytes")
	}
	if len(nonce) == 0 {
		nonce = make([]byte, 12)
		if _, err := rand.Read(nonce); err != nil {
			return SealedPayload{}, fmt.Errorf("generate v5 nonce: %w", err)
		}
	}
	if len(nonce) != 12 {
		return SealedPayload{}, errors.New("v5 nonce must be 12 bytes")
	}
	if at <= 0 {
		at = time.Now().Unix()
	}

	key := make([]byte, len(baseKey))
	copy(key, baseKey)
	for i := 0; i < 8; i++ {
		key[i] ^= salt[i]
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return SealedPayload{}, fmt.Errorf("init v5 aes cipher: %w", err)
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return SealedPayload{}, fmt.Errorf("init v5 gcm: %w", err)
	}
	atStr := strconv.FormatInt(at, 10)
	sealed := gcm.Seal(nonce, nonce, plain, []byte(atStr))
	return SealedPayload{
		Body: base64.StdEncoding.EncodeToString(sealed),
		Pin:  hex.EncodeToString(salt),
		At:   atStr,
	}, nil
}

// OpenV5 decrypts a SealedPayload (used for testing and protocol verification).
func OpenV5(sealed SealedPayload) ([]byte, error) {
	salt, err := hex.DecodeString(sealed.Pin)
	if err != nil || len(salt) != 8 {
		return nil, errors.New("invalid v5 pin hex")
	}
	raw, err := base64.StdEncoding.DecodeString(sealed.Body)
	if err != nil || len(raw) < 12+16 {
		return nil, errors.New("invalid v5 ciphertext")
	}
	key := make([]byte, len(baseKey))
	copy(key, baseKey)
	for i := 0; i < 8; i++ {
		key[i] ^= salt[i]
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, fmt.Errorf("init v5 aes cipher: %w", err)
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, fmt.Errorf("init v5 gcm: %w", err)
	}
	plain, err := gcm.Open(nil, raw[:12], raw[12:], []byte(sealed.At))
	if err != nil {
		return nil, fmt.Errorf("decrypt v5 payload: %w", err)
	}
	return plain, nil
}

func randomHex(n int) string {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		// crypto/rand failing means the entropy source is broken, which is
		// not recoverable; refuse instead of sending predictable request ids.
		panic(fmt.Sprintf("trae: crypto/rand failed: %v", err))
	}
	return hex.EncodeToString(b)
}

func setV5Headers(req *http.Request, a AuthState, sealed SealedPayload) {
	trace := randomHex(16)
	span := randomHex(8)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "*/*")
	req.Header.Set("User-Agent", "TraeClient/TTNet")
	req.Header.Set("Authorization", "Cloud-IDE-JWT "+a.AccessToken)
	req.Header.Set("x-ide-token", a.AccessToken)
	req.Header.Set("app-version", V5Version)
	req.Header.Set("package-type", "stable_cn")
	req.Header.Set("x-app-id", AppID)
	req.Header.Set("x-app-version", V5Version)
	req.Header.Set("x-app-version-code", V5VersionCode)
	req.Header.Set("x-ide-version", V5Version)
	req.Header.Set("x-ide-version-code", V5VersionCode)
	req.Header.Set("x-ide-version-type", "stable")
	req.Header.Set("x-device-id", a.DeviceID)
	req.Header.Set("x-device-brand", DeviceBrand)
	req.Header.Set("x-device-cpu", "Intel")
	req.Header.Set("x-device-type", "windows")
	req.Header.Set("x-machine-id", a.MachineID)
	req.Header.Set("x-os-version", "Windows 11 Pro")
	req.Header.Set("x-user-region", "CN")
	req.Header.Set("x-harness", "1")
	req.Header.Set("x-bridge-transport", "aha")
	req.Header.Set("x-agent-host-type", "0")
	req.Header.Set("x-lgw-req-sdk-type", "3")
	req.Header.Set("x-trae-exec-review-capability", "exec_review_v1")
	req.Header.Set("x-custom-trace-id", trace)
	req.Header.Set("traceparent", "00-"+trace+"-"+span+"-01")
	req.Header.Set("x-flow-traceparent", "04-"+trace+"-"+span+"-01")
	req.Header.Set("x-request-id", "req_"+randomHex(16))
	req.Header.Set("x-trae-request-id", "req_"+randomHex(12))
	req.Header.Set("x-lscbd-aid", "787976")
	req.Header.Set("x-ss-dp", "787976")
	req.Header.Set("x-lscbd-platform", "windows")
	req.Header.Set("x-ahanet-timeout", "86400")
	req.Header.Set("x-tt-trace-id", "00-"+trace+span+"-"+trace+span[:6]+"-01")
	req.Header.Set("referer", "https://trae-api-cn.mchost.guru/api/agent/v5/generate")
	req.Header.Set("x-request-pin", sealed.Pin)
	req.Header.Set("x-requested-at", sealed.At)
	req.Header.Set("x-requested-at-ms", strconv.FormatInt(time.Now().UnixMilli(), 10))
}

func setIDEHeaders(req *http.Request, a AuthState, ver, code string) {
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Cloud-IDE-JWT "+a.AccessToken)
	req.Header.Set("X-Cloudide-Token", a.AccessToken)
	req.Header.Set("x-ide-token", a.AccessToken)
	if a.UID != "" {
		req.Header.Set("x-uid", a.UID)
	}
	req.Header.Set("x-app-id", AppID)
	req.Header.Set("x-device-id", a.DeviceID)
	req.Header.Set("x-machine-id", a.MachineID)
	req.Header.Set("x-request-id", randomHex(16))
	req.Header.Set("x-app-version", ver)
	req.Header.Set("x-app-version-code", code)
	req.Header.Set("x-ide-version", ver)
	req.Header.Set("x-ide-version-code", code)
	req.Header.Set("x-ide-version-type", "stable")
	req.Header.Set("x-device-cpu", "AMD")
	req.Header.Set("x-device-brand", DeviceBrand)
	req.Header.Set("x-device-type", "windows")
	req.Header.Set("x-os-version", "Windows 10")
	req.Header.Set("x-system-type", "Windows")
}
