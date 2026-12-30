// Package atomcode implements the AtomGit AtomCode (CodingPlan) protocol:
// atomcode-signing-v1 request signing, AtomGit OAuth broker, CodingPlan
// status/models/claim REST APIs, multi-account pool storage, local CLI
// auth.toml import, and background client-version tracking.
package atomcode

import (
	"crypto/hkdf"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"
)

// MasterKeyHex is the community-documented signing master key used by the
// AtomCode client and gateway (overridable via SignParams.MasterKeyHex or
// ATOMCODE_MASTER_KEY_HEX when upstream rotates it).
const MasterKeyHex = "e97250f05303162c8ecd68c688b2f55c1d81e508d243d88466472e7f54637123"

// SigningInfo is the HKDF info label expected by atomcode-signing-v1.
const SigningInfo = "atomcode-signing-v1"

// GatewayBaseURL is the official OpenAI-compatible AtomGit LLM gateway root.
const GatewayBaseURL = "https://llm-api.atomgit.com/v1"

// PlatformBaseURL is the official AtomGit OAuth broker base URL.
const PlatformBaseURL = "https://acs.atomgit.com"

// CodingPlanAPIURL is the official AtomGit CodingPlan REST API base URL.
const CodingPlanAPIURL = "https://api.gitcode.com/api/v5"

// SignParams describes a single request to sign with atomcode-signing-v1.
type SignParams struct {
	Method        string
	Path          string
	Body          []byte
	OAuthToken    string
	UserID        string
	ClientVersion string
	Timestamp     int64
	Nonce         []byte
	MasterKeyHex  string
}

// NewNonce generates a fresh 16-byte random nonce.
func NewNonce() ([]byte, error) {
	nonce := make([]byte, 16)
	if _, err := rand.Read(nonce); err != nil {
		return nil, fmt.Errorf("generate atomcode nonce: %w", err)
	}
	return nonce, nil
}

// SignRequest computes the five X-AtomCode-* signature headers for one request.
// The body bytes must be the exact payload sent over the wire.
func SignRequest(p SignParams) (map[string]string, error) {
	if p.Method == "" {
		return nil, errors.New("atomcode signing requires an HTTP method")
	}
	if p.Path == "" || !strings.HasPrefix(p.Path, "/") {
		return nil, errors.New("atomcode signing requires an absolute request path starting with /")
	}
	if p.OAuthToken == "" {
		return nil, errors.New("atomcode signing requires an oauth token")
	}
	if p.UserID == "" {
		return nil, errors.New("atomcode signing requires the account user id")
	}
	if p.ClientVersion == "" {
		return nil, errors.New("atomcode signing requires a client version")
	}

	masterHex := p.MasterKeyHex
	if masterHex == "" {
		masterHex = MasterKeyHex
	}
	masterKey, err := hex.DecodeString(masterHex)
	if err != nil {
		return nil, fmt.Errorf("decode atomcode master key hex: %w", err)
	}
	if len(masterKey) != 32 {
		return nil, fmt.Errorf("invalid atomcode master key length: got %d, want 32", len(masterKey))
	}

	ts := p.Timestamp
	if ts <= 0 {
		ts = time.Now().Unix()
	}
	nonce := p.Nonce
	if len(nonce) == 0 {
		nonce, err = NewNonce()
		if err != nil {
			return nil, err
		}
	}

	var timeBucket [8]byte
	binary.LittleEndian.PutUint64(timeBucket[:], uint64(ts/3600))
	tokenSum := sha256.Sum256([]byte(p.OAuthToken))
	verSum := sha256.Sum256([]byte(p.ClientVersion))

	salt := make([]byte, 0, len(p.UserID)+1+8+32+32)
	salt = append(salt, p.UserID...)
	salt = append(salt, 1)
	salt = append(salt, timeBucket[:]...)
	salt = append(salt, tokenSum[:]...)
	salt = append(salt, verSum[:]...)

	signingKey, err := hkdf.Key(sha256.New, masterKey, salt, SigningInfo, 32)
	if err != nil {
		return nil, fmt.Errorf("derive atomcode signing key: %w", err)
	}

	bodySum := sha256.Sum256(p.Body)
	nonceHex := hex.EncodeToString(nonce)
	tsStr := strconv.FormatInt(ts, 10)
	canonical := strings.Join([]string{
		"v1",
		strings.ToUpper(p.Method),
		p.Path,
		tsStr,
		nonceHex,
		hex.EncodeToString(bodySum[:]),
	}, "\n")

	mac := hmac.New(sha256.New, signingKey)
	mac.Write([]byte(canonical))
	sig := hex.EncodeToString(mac.Sum(nil))

	return map[string]string{
		"X-AtomCode-Sig":   "v1:" + sig,
		"X-AtomCode-Ts":    tsStr,
		"X-AtomCode-Nonce": nonceHex,
		"X-AtomCode-Alg":   "1",
		"X-AtomCode-Ver":   p.ClientVersion,
	}, nil
}

// UserAgent returns the User-Agent header expected by all AtomCode endpoints.
func UserAgent(clientVersion string) string {
	v := strings.TrimSpace(clientVersion)
	if v == "" {
		v = DefaultClientVersion
	}
	return "atomcode/" + v
}
