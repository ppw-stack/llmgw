package transport

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/pw/llmgw/internal/alert"
	"github.com/pw/llmgw/internal/atomcode"
	"github.com/pw/llmgw/internal/autoclaw"
	"github.com/pw/llmgw/internal/config"
	"github.com/pw/llmgw/internal/health"
	"github.com/pw/llmgw/internal/ingress"
	"github.com/pw/llmgw/internal/loomy"
	"github.com/pw/llmgw/internal/netproxy"
	"github.com/pw/llmgw/internal/observ"
	"github.com/pw/llmgw/internal/preset"
	"github.com/pw/llmgw/internal/protocol"
	"github.com/pw/llmgw/internal/router"
	"github.com/pw/llmgw/internal/store"
	"github.com/pw/llmgw/internal/workbuddy"
	"github.com/tidwall/sjson"
)

// upstreamTimeout is the fallback bound for non-streaming upstream calls and
// for the idle gap of a stream. An instance may lower it.
const upstreamTimeout = config.DefaultTimeout

const maxUpstreamResponseDefault = 64 << 20

// variable so tests can lower the limit without allocating 64 MiB.
var maxUpstreamResponse int64 = maxUpstreamResponseDefault

// Forwarder turns a resolved target into an upstream call and streams the
// response back. It does not translate between protocols. When a model has
// several candidates it tries them in priority order and moves on to the next
// one when the current upstream fails in a retryable way.
type Forwarder struct {
	router   *router.Router
	store    *store.Store
	log      *slog.Logger
	client   *http.Client
	timeout  time.Duration
	breaker  *health.Breaker
	notifier *alert.Notifier
	// accountRR rotates the starting account index of multi-account targets.
	accountRR sync.Map // instance name -> *atomic.Uint64
	// accountSticky pins a conversation/session to one account so prompt
	// caches stay warm while still respecting expiry priority.
	accountSticky accountStickyCache
	// accountQuarantine temporarily suppresses multi-account tokens that
	// returned HTTP 401 so concurrent requests do not keep hammering a dead
	// session while background refresh/revocation checks run. Keyed by token
	// fingerprint, so a refreshed or re-logged-in token takes effect at once.
	accountQuarantine accountQuarantineCache
	// onAccountUnauthorized is an optional hook called asynchronously when a
	// multi-account credential receives HTTP 401 from upstream.
	onAccountUnauthorized atomic.Pointer[func(ctx context.Context, instance, uid string)]
	// deviceTokens optionally resolves per-instance / per-account
	// X-Device-Token and X-Client-Platform headers on the hot path.
	deviceTokens atomic.Pointer[workbuddy.DeviceTokenResolver]
	// traeRoundTripper optionally handles trae-cn chat requests using the
	// instance's encrypted OAuth session and the Trae CN v5/v3 protocol bridge.
	traeRoundTripper atomic.Pointer[TraeRoundTripper]
	// scopedClients holds per-(proxy, account) HTTP clients with dedicated
	// Transports so Go's HTTP/2 ClientConnPool (which keys only by host:port)
	// never multiplexes different proxies or different upstream accounts onto
	// the same TCP/TLS/HTTP2 connection. All access to the map is guarded by
	// scopedClientsMu; both fields are instance-scoped and share the Forwarder's
	// lifecycle (entries are never closed, they are evicted by LRU).
	scopedClientsMu sync.Mutex
	scopedClients   map[string]*scopedClientEntry
	// noResponses caches OpenAI-compatible instances that returned 404/405/501
	// for /responses so subsequent Responses API calls translate directly to
	// /chat/completions without repeating the probe.
	noResponses noResponsesCache

	// blockPrivate refuses to dial loopback and private addresses, so a
	// mistyped or attacker-supplied upstream URL cannot reach the internal
	// network or a cloud metadata service. An instance marked
	// allow_private_upstream is exempt.
	blockPrivate atomic.Bool
}

// SetAlertNotifier attaches an optional asynchronous webhook notifier.
func (f *Forwarder) SetAlertNotifier(n *alert.Notifier) { f.notifier = n }

// SetAccountUnauthorizedHook registers a callback invoked asynchronously when
// an account in a multi-account pool returns HTTP 401 from upstream.
func (f *Forwarder) SetAccountUnauthorizedHook(fn func(ctx context.Context, instance, uid string)) {
	if fn == nil {
		f.onAccountUnauthorized.Store(nil)
		return
	}
	f.onAccountUnauthorized.Store(&fn)
}

// TraeRoundTripper optionally handles an OpenAI /chat/completions request for
// a trae-cn instance. When handled is false, the forwarder continues with its
// normal HTTP transport.
type TraeRoundTripper func(ctx context.Context, instance string, payload []byte) (resp *http.Response, handled bool, err error)

// SetTraeRoundTripper attaches the protocol bridge used for trae-cn instances.
func (f *Forwarder) SetTraeRoundTripper(rt TraeRoundTripper) {
	if rt == nil {
		f.traeRoundTripper.Store(nil)
		return
	}
	f.traeRoundTripper.Store(&rt)
}

// SetDeviceTokenResolver attaches an optional non-blocking resolver used to
// inject X-Device-Token and align X-Client-Platform on WorkBuddy requests.
func (f *Forwarder) SetDeviceTokenResolver(r workbuddy.DeviceTokenResolver) {
	if r == nil {
		f.deviceTokens.Store(nil)
		return
	}
	f.deviceTokens.Store(&r)
}

// BreakerStatus returns the live circuit-breaker snapshot of one instance.
func (f *Forwarder) BreakerStatus(instance string) health.Status {
	return f.breaker.Status(instance)
}

// ResetBreaker manually clears the circuit-breaker state of one instance.
func (f *Forwarder) ResetBreaker(instance string) {
	f.breaker.Reset(instance)
}

func (f *Forwarder) recordFailureAndAlert(target router.Target, reason string, status int) {
	if f.breaker.RecordFailure(target.Instance, target.MaxFails, target.Cooldown) && f.notifier != nil {
		f.notifier.Emit(alert.Event{
			Type:     alert.EventBreakerOpen,
			Severity: "warning",
			Instance: target.Instance,
			Status:   status,
			Title:    "上游接入点触发熔断",
			Message:  fmt.Sprintf("接入点 %s 连续失败达到阈值（原因：%s），已进入 %s 冷却期", target.Instance, reason, target.Cooldown),
		})
	}
}

func (f *Forwarder) notifyAuthError(target router.Target, status int) {
	if f.notifier == nil {
		return
	}
	f.notifier.Emit(alert.Event{
		Type:     alert.EventUpstreamAuthError,
		Severity: "critical",
		Instance: target.Instance,
		Status:   status,
		Title:    "上游接入点鉴权失败",
		Message:  fmt.Sprintf("接入点 %s 返回 HTTP %d，请检查上游 API Key 是否失效或无权限", target.Instance, status),
	})
}

// SetBlockPrivate turns the private-address guard on. Instances that opted in
// with allow_private_upstream still reach their local mock.
func (f *Forwarder) SetBlockPrivate(block bool) { f.blockPrivate.Store(block) }

// BlockPrivate reports whether private/loopback upstream addresses are blocked.
func (f *Forwarder) BlockPrivate() bool { return f.blockPrivate.Load() }

// allowPrivateKey marks one outgoing request as allowed to reach a private
// address. It is set only for targets whose instance opted in.
type allowPrivateKey struct{}

// New builds a Forwarder with the default upstream timeout.
func New(r *router.Router, st *store.Store, log *slog.Logger) *Forwarder {
	return NewWithTimeout(r, st, log, upstreamTimeout)
}

// NewWithTimeout builds a Forwarder with an explicit upstream timeout. Tests
// use it to shorten the timeout without touching package-level state.
func NewWithTimeout(r *router.Router, st *store.Store, log *slog.Logger, timeout time.Duration) *Forwarder {
	if timeout <= 0 {
		timeout = upstreamTimeout
	}
	fwd := &Forwarder{
		router:  r,
		store:   st,
		log:     log,
		timeout: timeout,
		breaker: health.NewBreaker(),
	}
	tr := &http.Transport{
		Proxy:                 netproxy.ProxyFunc,
		MaxIdleConns:          256,
		MaxIdleConnsPerHost:   64,
		IdleConnTimeout:       90 * time.Second,
		ExpectContinueTimeout: time.Second,
		ForceAttemptHTTP2:     true,
		ResponseHeaderTimeout: timeout,
		DialContext:           fwd.dialContext,
	}
	fwd.client = &http.Client{
		Transport: tr,
		// An upstream redirect is never part of an API call; following one
		// would replay the request (and the upstream key) somewhere else.
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	return fwd
}

// Request is one inbound request together with the candidates that may serve
// it. The first candidate is the primary upstream, the rest are fallbacks.
// dialContext resolves the upstream host and refuses private addresses unless
// the request belongs to an instance that opted in. Resolving here (instead of
// only validating the URL when it is saved) also covers a hostname that later
// starts pointing somewhere internal.
func (f *Forwarder) dialContext(ctx context.Context, network, addr string) (net.Conn, error) {
	dialer := &net.Dialer{Timeout: 30 * time.Second, KeepAlive: 30 * time.Second}
	if !f.blockPrivate.Load() {
		return dialer.DialContext(ctx, network, addr)
	}
	if _, viaProxy := netproxy.FromContext(ctx); viaProxy {
		return netproxy.DialProxySafe(ctx, dialer, network, addr)
	}
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return nil, err
	}
	allowPrivate, _ := ctx.Value(allowPrivateKey{}).(bool)
	ips, err := net.DefaultResolver.LookupNetIP(ctx, "ip", host)
	if err != nil {
		return nil, err
	}
	for _, ip := range ips {
		if !allowPrivate && config.BlockedAddress(ip) {
			continue
		}
		return dialer.DialContext(ctx, network, net.JoinHostPort(ip.String(), port))
	}
	return nil, fmt.Errorf("upstream host %q resolves only to private or reserved addresses", host)
}

// Endpoint kinds select which upstream path a data-plane request targets.
// Empty keeps the protocol default (/chat/completions or /v1/messages).
const (
	EndpointDefault                 = ""
	EndpointOpenAIResponses         = "responses"
	EndpointOpenAIImagesGenerations = "images/generations"
	EndpointOpenAIEmbeddings        = "embeddings"
	EndpointAnthropicCountTokens    = "count_tokens"
)

type Request struct {
	Protocol  string
	Endpoint  string
	Meta      ingress.Meta
	Targets   []router.Target
	APIKeyID  int64
	RequestID string
}

// attemptOutcome describes what one upstream attempt did.
type attemptOutcome struct {
	// handled is true when the attempt already wrote the response.
	handled bool
	// retryable is true when the next candidate may be tried.
	retryable bool
	// translated indicates the failed upstream spoke a different wire
	// protocol, so its raw error body must be re-wrapped in the ingress schema.
	translated bool
	status     int
	code       string
	body       []byte
	header     http.Header
}

// shouldFailover reports whether an upstream status means the request may be
// retried on the next candidate.
//
// Client errors normally describe the request, not the upstream, so they are
// not retried. Some vendors nevertheless report account-level problems on a
// 4xx: MiniMax answers 402 when the plan window is exhausted and OpenCode Go
// answers 400 when the session header is missing. An instance lists those in
// failover_statuses. They are added to the defaults instead of replacing them,
// so a misconfiguration can never turn off retrying a 429 or a 5xx.
func shouldFailover(status int, extra []int) bool {
	if status == http.StatusTooManyRequests || status >= 500 {
		return true
	}
	for _, code := range extra {
		if status == code {
			return true
		}
	}
	return false
}

// sessionHeaderAliases are client headers that already identify a
// conversation. Reusing one keeps a single upstream session per conversation
// instead of deriving a second, unrelated one.
var sessionHeaderAliases = []string{
	"x-session-id",
	"x-claude-code-session-id",
	"x-conversation-id",
}

// sessionHeaderValue returns the value to send for an upstream that requires a
// session header.
//
// A header the client already set always wins: overwriting it would split one
// conversation into two upstream sessions and throw away the prompt-cache
// locality the header exists for. Otherwise a value is derived from a stable
// fingerprint of the conversation prefix, so every turn of one conversation
// maps to the same value while different conversations diverge. A per-request
// random value would satisfy the upstream check and destroy the cache.
func sessionHeaderValue(r *http.Request, in Request, target router.Target) (string, error) {
	if v := strings.TrimSpace(r.Header.Get(target.SessionHeader)); v != "" {
		return v, nil
	}
	for _, alias := range sessionHeaderAliases {
		if v := strings.TrimSpace(r.Header.Get(alias)); v != "" {
			sum := sha256.Sum256([]byte("header:" + alias + ":" + v))
			return "ses_" + hex.EncodeToString(sum[:16]), nil
		}
	}
	prefix, err := conversationPrefix(in.Meta.RawBody)
	if err != nil {
		return "", fmt.Errorf("derive upstream session header: %w", err)
	}
	seed := fmt.Sprintf("key:%d\nprefix:", in.APIKeyID)
	return "ses_" + hex.EncodeToString(byteSeed(seed+prefix)), nil
}

func conversationPrefix(body []byte) (string, error) {
	return ingress.ConversationPrefix(body)
}

// byteSeed spreads the seed over 16 bytes so the caller can hex-encode it into
// the 32-character tail the OpenCode tooling uses.
func byteSeed(seed string) []byte {
	sum := sha256.Sum256([]byte(seed))
	return sum[:16]
}

// Forward sends the request to the first candidate and walks down the
// candidate list while the upstream fails in a retryable way.
func (f *Forwarder) Forward(w http.ResponseWriter, r *http.Request, in Request) {
	start := time.Now()
	observ.Inflight.Inc()
	defer observ.Inflight.Dec()

	if len(in.Targets) == 0 {
		ingress.WriteError(w, in.Protocol, http.StatusNotFound, "not_found_error",
			"no upstream instance serves this model")
		f.record(in, router.Target{}, http.StatusNotFound, start, 0, usageAcc{estimated: true}, "no_upstream")
		return
	}

	var last attemptOutcome
	for i := range in.Targets {
		target := in.Targets[i]
		if !f.breaker.Allow(target.Instance) {
			f.log.Warn("skip upstream instance in cooldown",
				"request_id", in.RequestID, "instance", target.Instance)
			continue
		}
		outcome := f.attempt(w, r, in, target, start, i < len(in.Targets)-1)
		if outcome.handled {
			return
		}
		last = outcome
		if !outcome.retryable {
			return
		}
		f.log.Warn("upstream attempt failed, trying the next candidate",
			"request_id", in.RequestID, "instance", target.Instance,
			"status", outcome.status, "class", outcome.code)
	}

	if last.body != nil {
		if last.translated {
			msg := protocol.ExtractUpstreamErrorMessage(last.body)
			w.Header().Set("Cache-Control", "no-store")
			w.Header().Set("X-Request-Id", in.RequestID)
			ingress.WriteError(w, in.Protocol, last.status, errorType(last.status), msg)
			return
		}
		writeRawParts(w, last.header, last.status, last.body, in.RequestID)
		return
	}
	if last.status == 0 {
		// Every candidate was skipped by the breaker.
		ingress.WriteError(w, in.Protocol, http.StatusServiceUnavailable, "overloaded_error",
			"no upstream instance is currently available")
		f.record(in, in.Targets[0], http.StatusServiceUnavailable, start, 0,
			usageAcc{estimated: true}, "upstream_unavailable")
		return
	}
	ingress.WriteError(w, in.Protocol, last.status, errorType(last.status), upstreamMessage(last.status, last.code))
}

// attempt performs one upstream call. It writes to w only when the outcome is
// final: either a success, or a failure that must not be retried.
func (f *Forwarder) attempt(w http.ResponseWriter, r *http.Request, in Request, target router.Target,
	start time.Time, hasFallback bool) attemptOutcome {

	if in.Endpoint == EndpointAnthropicCountTokens && target.Protocol != config.ProtocolAnthropic {
		return f.attemptLocalCountTokens(w, in, target, start)
	}
	needsTranslate := in.Protocol != target.Protocol ||
		(in.Endpoint == EndpointOpenAIResponses && (target.NoResponses || f.noResponses.has(target.Instance, time.Now())))
	needsStreamAgg := in.Protocol == target.Protocol && !in.Meta.Stream && target.StreamOnly && in.Endpoint == EndpointDefault
	if needsTranslate || needsStreamAgg {
		return f.attemptTranslated(w, r, in, target, start, hasFallback)
	}

	timeout := target.Timeout
	if timeout <= 0 {
		timeout = f.timeout
	}
	ctx := r.Context()
	if target.AllowPrivate {
		ctx = context.WithValue(ctx, allowPrivateKey{}, true)
	}
	if !in.Meta.Stream {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, timeout)
		defer cancel()
	}

	body, err := sjson.SetBytes(in.Meta.RawBody, "model", target.UpstreamModel)
	if err != nil {
		ingress.WriteError(w, in.Protocol, http.StatusBadRequest, "invalid_request_error", "cannot rewrite model field")
		return attemptOutcome{handled: true}
	}

	// OpenAI Chat Completions streaming does not report usage unless asked to.
	// Responses API always reports usage in response.completed and rejects
	// stream_options, so never inject it there.
	injected := false
	if in.Protocol == config.ProtocolOpenAI && in.Endpoint == EndpointDefault && in.Meta.Stream {
		if b, err := sjson.SetBytes(body, "stream_options.include_usage", true); err == nil {
			body = b
			injected = true
		}
	}

	upstreamURL := upstreamURL(target, in.Endpoint)

	send := func(payload []byte, cred config.AccountCredential) (*http.Response, error) {
		return f.sendAccountRequest(ctx, r, in, target, upstreamURL, payload, cred, false)
	}

	var (
		resp     *http.Response
		lastErr  error
		credUsed config.AccountCredential
	)
	accounts, stickyKey, allUnavailable := f.selectAccounts(r, in, target)
	if allUnavailable {
		return f.handleAllAccountsUnavailable(w, in, target, start, hasFallback, false)
	}
	total := len(accounts)
	if total == 0 {
		total = 1
	}
	for n := 0; n < total; n++ {
		cred := config.AccountCredential{}
		if len(accounts) > 0 {
			cred = accounts[n]
		}
		credUsed = cred
		resp, lastErr = send(body, cred)
		if lastErr != nil {
			break
		}
		if resp.StatusCode == http.StatusUnauthorized && len(target.Accounts) > 0 {
			f.quarantineAccount(target.Instance, cred)
			f.notifyAccountUnauthorized(target.Instance, cred)
		}
		if n < total-1 && shouldTryAnotherAccount(resp.StatusCode) {
			_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 32<<10))
			resp.Body.Close()
			f.log.Warn("upstream account failed, trying the next account",
				"request_id", in.RequestID, "instance", target.Instance,
				"status", resp.StatusCode)
			continue
		}
		break
	}
	if stickyKey != "" && lastErr == nil && resp != nil &&
		(resp.StatusCode < 400 || !shouldTryAnotherAccount(resp.StatusCode)) {
		f.accountSticky.set(stickyKey, accountIdentity(credUsed), time.Now())
	}
	if lastErr == nil && resp.StatusCode == http.StatusBadRequest && injected {
		// Some OpenAI-compatible upstreams reject stream_options. Retry once
		// without the injected flag and mark usage as estimated.
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 32<<10))
		resp.Body.Close()
		if bytes.Contains(raw, []byte("stream_options")) {
			body, _ = sjson.SetBytes(in.Meta.RawBody, "model", target.UpstreamModel)
			injected = false
			resp, lastErr = send(body, credUsed)
		} else {
			resp = &http.Response{
				StatusCode: http.StatusBadRequest,
				Header:     http.Header{"Content-Type": []string{"application/json"}},
				Body:       io.NopCloser(bytes.NewReader(raw)),
			}
		}
	}

	if lastErr != nil {
		status, code := classifyError(lastErr)
		if code == "client_canceled" {
			// The client is gone; another upstream would not help.
			f.record(in, target, status, start, 0, usageAcc{estimated: true}, code)
			return attemptOutcome{handled: true}
		}
		f.log.Warn("upstream request failed",
			"request_id", in.RequestID, "instance", target.Instance,
			"endpoint", target.Endpoint, "deadline", upstreamDeadline(ctx),
			"err", netproxy.SanitizeError(lastErr, credUsed.EffectiveProxy(target.ProxyURL)), "class", code)
		observ.UpstreamErrors.WithLabelValues(target.Instance, code).Inc()
		f.record(in, target, status, start, 0, usageAcc{estimated: true}, code)
		f.recordFailureAndAlert(target, code, status)
		return attemptOutcome{retryable: true, status: status, code: code}
	}
	defer resp.Body.Close()

	// If an OpenAI-compatible upstream does not implement /responses, cache
	// that fact and fall back immediately to translating Responses -> Chat
	// Completions on the same candidate.
	if in.Endpoint == EndpointOpenAIResponses && target.Protocol == config.ProtocolOpenAI && isResponsesFallbackStatus(resp.StatusCode) {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 32<<10))
		f.noResponses.mark(target.Instance, time.Now())
		f.log.Info("upstream does not support /responses; falling back to chat translation",
			"request_id", in.RequestID, "instance", target.Instance, "status", resp.StatusCode)
		return f.attemptTranslated(w, r, in, target, start, hasFallback)
	}

	// A retryable status while a fallback is still available: keep the
	// upstream answer aside and let the caller try the next candidate.
	if hasFallback && shouldFailover(resp.StatusCode, target.FailoverStatuses) {
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, maxUpstreamResponse+1))
		code := responseCode(resp.StatusCode)
		f.record(in, target, resp.StatusCode, start, 0, usageAcc{estimated: true}, code)
		f.recordFailureAndAlert(target, code, resp.StatusCode)
		return attemptOutcome{
			retryable: true,
			status:    resp.StatusCode,
			code:      code,
			body:      raw,
			header:    resp.Header,
		}
	}

	acc := usageAcc{}
	streaming := in.Meta.Stream && resp.StatusCode >= 200 && resp.StatusCode < 300

	if !streaming {
		raw, err := io.ReadAll(io.LimitReader(resp.Body, maxUpstreamResponse+1))
		if err != nil {
			status, code := classifyError(err)
			f.log.Warn("read upstream body", "request_id", in.RequestID, "err", err.Error())
			ingress.WriteError(w, in.Protocol, status, errorType(status), "failed to read upstream response")
			f.record(in, target, status, start, 0, acc, code)
			return attemptOutcome{handled: true}
		}
		if len(raw) > int(maxUpstreamResponse) {
			ingress.WriteError(w, in.Protocol, http.StatusBadGateway, "api_error",
				"upstream response exceeded 64 MiB")
			f.record(in, target, http.StatusBadGateway, start, 0, usageAcc{estimated: true}, "upstream_response_too_large")
			return attemptOutcome{handled: true}
		}
		acc.observeBody(in.Protocol, raw)
		if !acc.seen && resp.StatusCode < 300 && !skipTokenEstimation(in.Endpoint) {
			acc.prompt = estimateTokens(len(body))
			if estimatesCompletionTokens(in.Endpoint) {
				acc.completion = estimateTokens(len(raw))
			}
			acc.estimated = true
		}
		writeRaw(w, resp, raw, in.RequestID)
		f.record(in, target, resp.StatusCode, start, 0, acc, responseCode(resp.StatusCode))
		if resp.StatusCode < 300 {
			f.breaker.RecordSuccess(target.Instance)
		} else {
			if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
				f.notifyAuthError(target, resp.StatusCode)
			}
			if shouldFailover(resp.StatusCode, target.FailoverStatuses) {
				// The last candidate failed as well: count it so the instance
				// is skipped for a while instead of failing every request.
				f.recordFailureAndAlert(target, responseCode(resp.StatusCode), resp.StatusCode)
			}
		}
		return attemptOutcome{handled: true}
	}

	// From here on the response is committed to the client: switching to
	// another upstream would deliver two streams to the same client.
	copyResponseHeaders(w.Header(), resp.Header)
	w.Header().Del("Content-Length")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Accel-Buffering", "no")
	w.Header().Set("X-Request-Id", in.RequestID)
	w.WriteHeader(resp.StatusCode)

	ttft, written, writeErr := streamSSE(w, resp.Body, in.Protocol, &acc, start, timeout)
	if writeErr != nil {
		f.log.Debug("stream interrupted", "request_id", in.RequestID, "err", writeErr.Error())
	}
	if !acc.seen && !skipTokenEstimation(in.Endpoint) {
		acc.prompt = estimateTokens(len(body))
		if estimatesCompletionTokens(in.Endpoint) {
			acc.completion = estimateTokens(int(written))
		}
		acc.estimated = true
	}
	f.record(in, target, resp.StatusCode, start, ttft, acc, responseCode(resp.StatusCode))
	f.breaker.RecordSuccess(target.Instance)
	return attemptOutcome{handled: true}
}

// streamSSE forwards upstream bytes untouched while observing usage events.
func streamSSE(w http.ResponseWriter, body io.ReadCloser, protocol string, acc *usageAcc, start time.Time, idle time.Duration) (time.Duration, int64, error) {
	flusher, _ := w.(http.Flusher)
	reader := bufio.NewReaderSize(body, 32<<10)
	var ttft time.Duration
	var written int64
	wrote := false

	// If the upstream stops sending bytes, close the body so the read returns
	// instead of holding the goroutine forever.
	var idleTimer *time.Timer
	if idle > 0 {
		idleTimer = time.AfterFunc(idle, func() { _ = body.Close() })
		defer idleTimer.Stop()
	}

	for {
		line, err := reader.ReadBytes('\n')
		if len(line) > 0 {
			if idleTimer != nil {
				idleTimer.Reset(idle)
			}
			acc.observeLine(protocol, line)
			n, werr := w.Write(line)
			written += int64(n)
			if werr != nil {
				return ttft, written, werr
			}
			if !wrote && isDataLine(line) {
				wrote = true
				ttft = time.Since(start)
			}
			if flusher != nil && len(bytes.TrimSpace(line)) == 0 {
				flusher.Flush()
			}
		}
		if err != nil {
			if errors.Is(err, io.EOF) {
				if flusher != nil {
					flusher.Flush()
				}
				return ttft, written, nil
			}
			return ttft, written, err
		}
	}
}

// estimateTokens is a deliberately rough fallback when the upstream does not
// report usage. Four bytes per token is the usual English approximation.
func estimateTokens(bytes int) int64 {
	if bytes <= 0 {
		return 0
	}
	return int64((bytes + 3) / 4)
}

func isDataLine(line []byte) bool {
	return bytes.HasPrefix(bytes.TrimSpace(line), []byte("data:"))
}

func (f *Forwarder) record(in Request, target router.Target, status int, start time.Time, ttft time.Duration, acc usageAcc, errCode string) {
	latency := time.Since(start)
	f.store.Enqueue(store.LogEntry{
		TS:               start.UTC(),
		RequestID:        in.RequestID,
		APIKeyID:         in.APIKeyID,
		IngressProtocol:  in.Protocol,
		Model:            in.Meta.Model,
		Provider:         target.Instance,
		Endpoint:         target.Endpoint,
		UpstreamModel:    target.UpstreamModel,
		Status:           status,
		LatencyMS:        latency.Milliseconds(),
		TTFTMS:           ttft.Milliseconds(),
		PromptTokens:     acc.prompt,
		CompletionTokens: acc.completion,
		CacheReadTokens:  acc.cacheRead,
		CacheWriteTokens: acc.cacheWrite,
		UsageEstimated:   acc.estimated,
		ErrorCode:        errCode,
	})
	observ.RequestsTotal.WithLabelValues(in.Protocol, strconv.Itoa(status)).Inc()
	observ.RequestDuration.WithLabelValues(in.Protocol).Observe(latency.Seconds())
	if ttft > 0 {
		observ.TTFT.WithLabelValues(in.Protocol).Observe(ttft.Seconds())
	}
	if acc.prompt > 0 {
		observ.TokensTotal.WithLabelValues(in.Protocol, "prompt").Add(float64(acc.prompt))
	}
	if acc.completion > 0 {
		observ.TokensTotal.WithLabelValues(in.Protocol, "completion").Add(float64(acc.completion))
	}
	if acc.cacheRead > 0 {
		observ.TokensTotal.WithLabelValues(in.Protocol, "cache_read").Add(float64(acc.cacheRead))
	}
	if acc.cacheWrite > 0 {
		observ.TokensTotal.WithLabelValues(in.Protocol, "cache_write").Add(float64(acc.cacheWrite))
	}
}

func skipTokenEstimation(endpoint string) bool {
	return endpoint == EndpointAnthropicCountTokens || endpoint == EndpointOpenAIImagesGenerations
}

// estimatesCompletionTokens reports whether the endpoint's response body is
// billable completion output. Embeddings return vectors rather than generated
// tokens, so only the prompt may be estimated for them.
func estimatesCompletionTokens(endpoint string) bool {
	return endpoint != EndpointOpenAIEmbeddings
}

func upstreamURL(t router.Target, endpoint string) string {
	switch endpoint {
	case EndpointOpenAIResponses:
		return t.BaseURL + "/responses"
	case EndpointOpenAIImagesGenerations:
		return t.BaseURL + "/images/generations"
	case EndpointOpenAIEmbeddings:
		return t.BaseURL + "/embeddings"
	case EndpointAnthropicCountTokens:
		return t.BaseURL + "/v1/messages/count_tokens"
	}
	switch t.Protocol {
	case config.ProtocolAnthropic:
		return t.BaseURL + "/v1/messages"
	default:
		return t.BaseURL + "/chat/completions"
	}
}

// upstreamDeadline returns the request's deadline for audit logs, or an empty
// string when the caller did not bound the request with context.WithTimeout.
func upstreamDeadline(ctx context.Context) string {
	if deadline, ok := ctx.Deadline(); ok {
		return deadline.UTC().Format(time.RFC3339Nano)
	}
	return ""
}

// targetAccounts returns every credential the forwarder may use for one
// target. Multi-account instances populate Accounts (token + identity);
// single-key targets fall back to Keys / Key with no identity metadata.
func targetAccounts(target router.Target) []config.AccountCredential {
	if len(target.Accounts) > 0 {
		return target.Accounts
	}
	keys := target.Keys
	if len(keys) == 0 && target.Key != "" {
		keys = []string{target.Key}
	}
	if len(keys) == 0 {
		return nil
	}
	out := make([]config.AccountCredential, 0, len(keys))
	for _, key := range keys {
		out = append(out, config.AccountCredential{Token: key})
	}
	return out
}

// orderAccountsByExpiry orders attempts so the account whose remaining credits
// expire soonest is tried first. Accounts sharing the earliest expiry (within
// one minute) rotate; accounts without expiry info keep the round-robin order
// and serve as fallbacks.
func orderAccountsByExpiry(accounts []config.AccountCredential, rotate func(int) int) []config.AccountCredential {
	if len(accounts) <= 1 {
		return accounts
	}
	earliestIdx := -1
	for i := range accounts {
		exp := accounts[i].CreditsExpireAt
		if exp.IsZero() {
			continue
		}
		if earliestIdx < 0 || exp.Before(accounts[earliestIdx].CreditsExpireAt) {
			earliestIdx = i
		}
	}
	if earliestIdx < 0 {
		start := rotate(len(accounts))
		if start <= 0 {
			return accounts
		}
		out := make([]config.AccountCredential, 0, len(accounts))
		out = append(out, accounts[start:]...)
		out = append(out, accounts[:start]...)
		return out
	}
	earliest := accounts[earliestIdx].CreditsExpireAt
	group := make([]config.AccountCredential, 0, len(accounts))
	rest := make([]config.AccountCredential, 0, len(accounts))
	for _, cred := range accounts {
		exp := cred.CreditsExpireAt
		if !exp.IsZero() && !exp.Before(earliest) && exp.Sub(earliest) <= time.Minute {
			group = append(group, cred)
		} else {
			rest = append(rest, cred)
		}
	}
	sort.SliceStable(rest, func(i, j int) bool {
		a, b := rest[i].CreditsExpireAt, rest[j].CreditsExpireAt
		if a.IsZero() != b.IsZero() {
			return !a.IsZero()
		}
		if a.IsZero() {
			return false
		}
		return a.Before(b)
	})
	ordered := make([]config.AccountCredential, 0, len(accounts))
	start := rotate(len(group))
	for i := 0; i < len(group); i++ {
		ordered = append(ordered, group[(start+i)%len(group)])
	}
	ordered = append(ordered, rest...)
	return ordered
}

const accountStickyTTL = 30 * time.Minute

type accountStickyEntry struct {
	identity  string
	expiresAt time.Time
}

type accountStickyCache struct {
	mu      sync.Mutex
	entries map[string]accountStickyEntry
	sets    uint64
}

func (c *accountStickyCache) get(key string, now time.Time) string {
	if key == "" {
		return ""
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	entry, ok := c.entries[key]
	if !ok {
		return ""
	}
	if !now.Before(entry.expiresAt) {
		delete(c.entries, key)
		return ""
	}
	return entry.identity
}

func (c *accountStickyCache) set(key, identity string, now time.Time) {
	if key == "" || identity == "" {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.entries == nil {
		c.entries = make(map[string]accountStickyEntry)
	}
	c.entries[key] = accountStickyEntry{identity: identity, expiresAt: now.Add(accountStickyTTL)}
	c.sets++
	if c.sets%256 == 0 {
		for k, entry := range c.entries {
			if !now.Before(entry.expiresAt) {
				delete(c.entries, k)
			}
		}
	}
}

func accountIdentity(cred config.AccountCredential) string {
	if uid := strings.TrimSpace(cred.UID); uid != "" {
		return "uid:" + uid
	}
	if cred.Token == "" {
		return ""
	}
	sum := sha256.Sum256([]byte(cred.Token))
	return "tok:" + hex.EncodeToString(sum[:16])
}

func accountStickyKey(r *http.Request, in Request, target router.Target) string {
	for _, alias := range sessionHeaderAliases {
		if v := strings.TrimSpace(r.Header.Get(alias)); v != "" {
			sum := sha256.Sum256([]byte("header:" + alias + ":" + v))
			return target.Instance + "|h:" + hex.EncodeToString(sum[:16])
		}
	}
	prefix, err := conversationPrefix(in.Meta.RawBody)
	if err != nil {
		return ""
	}
	seed := fmt.Sprintf("key:%d\nprefix:", in.APIKeyID)
	return target.Instance + "|p:" + hex.EncodeToString(byteSeed(seed+prefix))
}

func accountInEarliestExpiryGroup(accounts []config.AccountCredential, cred config.AccountCredential) bool {
	earliest := time.Time{}
	for i := range accounts {
		exp := accounts[i].CreditsExpireAt
		if exp.IsZero() {
			continue
		}
		if earliest.IsZero() || exp.Before(earliest) {
			earliest = exp
		}
	}
	if earliest.IsZero() {
		return true
	}
	exp := cred.CreditsExpireAt
	if exp.IsZero() {
		return false
	}
	return !exp.Before(earliest) && exp.Sub(earliest) <= time.Minute
}

func moveAccountFirst(accounts []config.AccountCredential, identity string) []config.AccountCredential {
	if identity == "" || len(accounts) <= 1 {
		return accounts
	}
	idx := -1
	for i := range accounts {
		if accountIdentity(accounts[i]) == identity {
			idx = i
			break
		}
	}
	if idx <= 0 {
		return accounts
	}
	out := make([]config.AccountCredential, 0, len(accounts))
	out = append(out, accounts[idx])
	out = append(out, accounts[:idx]...)
	out = append(out, accounts[idx+1:]...)
	return out
}

const accountQuarantineTTL = 10 * time.Minute

type accountQuarantineCache struct {
	mu      sync.Mutex
	entries map[string]time.Time
}

func accountQuarantineKey(instance string, cred config.AccountCredential) string {
	if instance == "" || cred.Token == "" {
		return ""
	}
	sum := sha256.Sum256([]byte(cred.Token))
	return instance + "|tok:" + hex.EncodeToString(sum[:16])
}

func (c *accountQuarantineCache) mark(instance string, cred config.AccountCredential, now time.Time) {
	key := accountQuarantineKey(instance, cred)
	if key == "" {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.entries == nil {
		c.entries = make(map[string]time.Time)
	}
	c.entries[key] = now.Add(accountQuarantineTTL)
	if len(c.entries) > 256 {
		for k, exp := range c.entries {
			if !now.Before(exp) {
				delete(c.entries, k)
			}
		}
	}
}

func (c *accountQuarantineCache) has(instance string, cred config.AccountCredential, now time.Time) bool {
	key := accountQuarantineKey(instance, cred)
	if key == "" {
		return false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	exp, ok := c.entries[key]
	if !ok {
		return false
	}
	if !now.Before(exp) {
		delete(c.entries, key)
		return false
	}
	return true
}

func (f *Forwarder) quarantineAccount(instance string, cred config.AccountCredential) {
	f.accountQuarantine.mark(instance, cred, time.Now())
}

func (f *Forwarder) isAccountQuarantined(instance string, cred config.AccountCredential) bool {
	return f.accountQuarantine.has(instance, cred, time.Now())
}

func (f *Forwarder) notifyAccountUnauthorized(instance string, cred config.AccountCredential) {
	if cred.UID == "" {
		return
	}
	hook := f.onAccountUnauthorized.Load()
	if hook == nil || *hook == nil {
		return
	}
	fn := *hook
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	go func() {
		defer cancel()
		fn(ctx, instance, cred.UID)
	}()
}

const maxScopedClients = 128

type scopedClientEntry struct {
	client   *http.Client
	lastUsed time.Time
}

// clientFor returns an *http.Client whose Transport is isolated to the given
// (instance, proxyURL, account) pair. Go's standard http2.Transport pools
// connections solely by target host:port, ignoring dynamic Proxy functions;
// isolating the Transport per (proxy, account) guarantees distinct proxies
// actually dial their configured proxy and distinct accounts never share one
// TLS/HTTP2 connection. The instance is part of the key because the UID alone
// is only unique within one instance: accounts on different instances that
// happen to share a UID must not share a Transport.
func (f *Forwarder) clientFor(instance string, proxyURL *url.URL, cred config.AccountCredential, useNodeTLS bool) *http.Client {
	proxyKey := ""
	if proxyURL != nil {
		proxyKey = proxyURL.String()
	}
	// Isolate by account for every credential, including token-only accounts
	// whose target.Accounts are built from an API key. Relying on the UID
	// alone would silently share one transport (and one HTTP/2 connection)
	// across distinct token-only accounts.
	acctKey := accountIdentity(cred)
	if !useNodeTLS && proxyKey == "" && acctKey == "" {
		return f.client
	}
	// Key on stable account identity only: the token rotates during refresh
	// while the UID stays constant, so putting a token fingerprint in the key
	// would mint a new Transport per refresh, drop reusable HTTP/2 connections
	// and churn the LRU cache.
	tlsMode := "std"
	if useNodeTLS {
		tlsMode = "nodetls"
	}
	key := instance + "|" + proxyKey + "|" + acctKey + "|" + tlsMode
	now := time.Now()

	f.scopedClientsMu.Lock()
	defer f.scopedClientsMu.Unlock()
	if f.scopedClients == nil {
		f.scopedClients = make(map[string]*scopedClientEntry)
	}
	if entry, ok := f.scopedClients[key]; ok {
		entry.lastUsed = now
		return entry.client
	}
	if len(f.scopedClients) >= maxScopedClients {
		var oldestKey string
		var oldestTime time.Time
		for k, entry := range f.scopedClients {
			if oldestKey == "" || entry.lastUsed.Before(oldestTime) {
				oldestKey = k
				oldestTime = entry.lastUsed
			}
		}
		if oldestKey != "" {
			f.scopedClients[oldestKey].client.CloseIdleConnections()
			delete(f.scopedClients, oldestKey)
		}
	}
	client := f.newScopedClient(proxyURL, useNodeTLS)
	f.scopedClients[key] = &scopedClientEntry{client: client, lastUsed: now}
	return client
}

func (f *Forwarder) newScopedClient(proxyURL *url.URL, useNodeTLS bool) *http.Client {
	var baseTLS *tls.Config
	if baseTr, ok := f.client.Transport.(*http.Transport); ok && baseTr.TLSClientConfig != nil {
		baseTLS = baseTr.TLSClientConfig.Clone()
	}
	if useNodeTLS {
		proxyDialer := &net.Dialer{Timeout: 30 * time.Second, KeepAlive: 30 * time.Second}
		tr := workbuddy.NewNodeTLSTransport(workbuddy.NodeTLSTransportOptions{
			ProxyURL:   proxyURL,
			DirectDial: f.dialContext,
			ProxyDial: func(ctx context.Context, network, addr string) (net.Conn, error) {
				return netproxy.DialProxySafe(ctx, proxyDialer, network, addr)
			},
			BaseTLSConfig:         baseTLS,
			MaxIdleConns:          32,
			MaxIdleConnsPerHost:   16,
			IdleConnTimeout:       90 * time.Second,
			ExpectContinueTimeout: time.Second,
			ResponseHeaderTimeout: f.timeout,
		})
		return &http.Client{
			Transport:     tr,
			CheckRedirect: f.client.CheckRedirect,
		}
	}
	proxyFn := http.ProxyFromEnvironment
	if proxyURL != nil {
		fixed := *proxyURL
		proxyFn = http.ProxyURL(&fixed)
	}
	tr := &http.Transport{
		Proxy:                 proxyFn,
		MaxIdleConns:          32,
		MaxIdleConnsPerHost:   16,
		IdleConnTimeout:       90 * time.Second,
		ExpectContinueTimeout: time.Second,
		ForceAttemptHTTP2:     true,
		ResponseHeaderTimeout: f.timeout,
		DialContext:           f.dialContext,
		TLSClientConfig:       baseTLS,
	}
	return &http.Client{
		Transport:     tr,
		CheckRedirect: f.client.CheckRedirect,
	}
}

func (f *Forwarder) sendAccountRequest(
	ctx context.Context,
	r *http.Request,
	in Request,
	target router.Target,
	upURL string,
	payload []byte,
	cred config.AccountCredential,
	crossProtocol bool,
) (*http.Response, error) {
	proxyURL := cred.EffectiveProxy(target.ProxyURL)
	reqCtx := ctx
	if proxyURL != nil {
		reqCtx = netproxy.WithURL(reqCtx, proxyURL)
	}
	if rt := f.traeRoundTripper.Load(); rt != nil && *rt != nil {
		resp, handled, err := (*rt)(reqCtx, target.Instance, payload)
		if handled {
			return resp, err
		}
	}
	req, err := http.NewRequestWithContext(reqCtx, http.MethodPost, upURL, nil)
	if err != nil {
		return nil, fmt.Errorf("create upstream account request: %w", err)
	}
	trace := f.applyUpstreamHeaders(req, r, in, target, cred, crossProtocol)
	if target.DeviceTokenHeaders {
		if strings.HasSuffix(req.URL.Path, "/chat/completions") {
			payload = alignWorkBuddyChatPayload(payload, cred.UID, trace)
		}
		workbuddy.NormalizeWireHeaderCase(req.Header)
	}
	if target.LoomyCompat {
		req.Header.Del("X-User-Id")
		req.Header.Del("X-Enterprise-Id")
		req.Header.Del("X-Tenant-Id")
		req.Header.Del("X-Domain")
		req.Header.Del("X-Device-Id")
		req.Header.Del("X-Channel-Device-Id")
		req.Header.Del("X-Device-Name")
		req.Header.Set("Content-Type", "application/json;charset=utf-8")
		if cred.Token != "" {
			req.Header.Set("token", cred.Token)
			req.Header.Set("Authorization", "Bearer "+cred.Token)
		}
		req.Header.Set("traceparent", "00-"+randomHex(16)+"-"+randomHex(8)+"-01")
		req.Header.Set("TurnId", loomy.RandomUUID())
		if id := strings.TrimSpace(cred.DeviceID); id != "" {
			req.Header.Set("X-Loomy-Device-ID", id)
		}
		if strings.HasSuffix(req.URL.Path, "/chat/completions") {
			payload = loomy.AdaptChatBody(payload)
		}
	}
	if target.AtomCodeCompat {
		var signErr error
		payload, signErr = applyAtomCodeCompat(req, payload, cred, f.log)
		if signErr != nil {
			return nil, fmt.Errorf("sign atomcode request: %w", signErr)
		}
	}
	if target.AutoClawCompat {
		model := ""
		if strings.HasSuffix(req.URL.Path, "/chat/completions") {
			payload, model = autoclaw.AdaptChatBody(payload)
		}
		for k, vals := range autoclaw.ManagedChatHeaders(cred.Token, model, time.Now()) {
			req.Header.Del(k)
			for _, v := range vals {
				req.Header.Add(k, v)
			}
		}
		req.Header.Del("Authorization")
	}
	sentBytes := len(payload)
	req.Body = io.NopCloser(bytes.NewReader(payload))
	req.ContentLength = int64(sentBytes)
	req.GetBody = func() (io.ReadCloser, error) {
		return io.NopCloser(bytes.NewReader(payload)), nil
	}
	resp, err := f.clientFor(target.Instance, proxyURL, cred, target.DeviceTokenHeaders).Do(req)
	if err != nil {
		return resp, err
	}
	if target.LoomyCompat {
		return rewriteLoomyResponse(resp, sentBytes, f.log), nil
	}
	if target.AutoClawCompat {
		return rewriteAutoClawResponse(resp, f.log), nil
	}
	return resp, nil
}

// rewriteAutoClawResponse converts AutoClaw 403 quota-exhausted (810000)
// responses to 429 rate_limit_error and normalizes banned (410004) responses.
func rewriteAutoClawResponse(resp *http.Response, log *slog.Logger) *http.Response {
	if resp == nil || resp.StatusCode != http.StatusForbidden {
		return resp
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, autoclaw.MaxRefusalBytes))
	if err != nil {
		if log != nil {
			method, path := "", ""
			if resp.Request != nil {
				method = resp.Request.Method
				if resp.Request.URL != nil {
					path = resp.Request.URL.Path
				}
			}
			log.Warn("read autoclaw response body failed", "err", err, "method", method, "path", path)
		}
		return resp
	}
	if act := autoclaw.InspectErrorResponse(resp.StatusCode, raw); act.Rewrite {
		return &http.Response{
			StatusCode: act.Status,
			Status:     fmt.Sprintf("%d %s", act.Status, http.StatusText(act.Status)),
			Header:     http.Header{"Content-Type": []string{"application/json"}},
			Body:       io.NopCloser(bytes.NewReader(act.Body)),
			Request:    resp.Request,
		}
	}
	resp.Body = io.NopCloser(bytes.NewReader(raw))
	resp.ContentLength = int64(len(raw))
	resp.Header.Del("Content-Length")
	resp.Header.Del("Content-Encoding")
	return resp
}

// applyAtomCodeCompat ensures streaming Chat Completions requests include
// final usage, attaches the required AtomCode User-Agent and session id, and
// signs the exact final bytes with atomcode-signing-v1.
func applyAtomCodeCompat(req *http.Request, payload []byte, cred config.AccountCredential, log *slog.Logger) ([]byte, error) {
	if strings.HasSuffix(req.URL.Path, "/chat/completions") && len(payload) > 0 {
		var body map[string]any
		if err := json.Unmarshal(payload, &body); err != nil {
			if log != nil {
				log.Warn("atomcode: failed to decode chat completion body for stream_options patch", "method", req.Method, "path", req.URL.Path, "err", err)
			}
		} else {
			if stream, ok := body["stream"].(bool); ok && stream {
				opts, hasOpts := body["stream_options"]
				if !hasOpts {
					if patched, pErr := sjson.SetBytes(payload, "stream_options", map[string]any{"include_usage": true}); pErr != nil {
						if log != nil {
							log.Warn("atomcode: failed to set stream_options", "method", req.Method, "path", req.URL.Path, "err", pErr)
						}
					} else {
						payload = patched
					}
				} else if optsMap, ok := opts.(map[string]any); ok {
					if _, hasInc := optsMap["include_usage"]; !hasInc {
						if patched, pErr := sjson.SetBytes(payload, "stream_options.include_usage", true); pErr != nil {
							if log != nil {
								log.Warn("atomcode: failed to set stream_options.include_usage", "method", req.Method, "path", req.URL.Path, "err", pErr)
							}
						} else {
							payload = patched
						}
					}
				}
			}
		}
	}
	ver := atomcode.DefaultVersionSource().CurrentVersion()
	if strings.TrimSpace(cred.Token) != "" && strings.TrimSpace(cred.UID) != "" {
		signed, err := atomcode.SignRequest(atomcode.SignParams{
			Method:        req.Method,
			Path:          req.URL.Path,
			Body:          payload,
			OAuthToken:    cred.Token,
			UserID:        cred.UID,
			ClientVersion: ver,
			MasterKeyHex:  atomcode.MasterKey(),
		})
		if err != nil {
			return nil, err
		}
		for k, v := range signed {
			req.Header.Set(k, v)
		}
		req.Header.Set("Authorization", "Bearer "+cred.Token)
	}
	req.Header.Set("User-Agent", atomcode.UserAgent(ver))
	if req.Header.Get("x-atomcode-session-id") == "" {
		sid := strings.TrimSpace(cred.DeviceID)
		if sid == "" && cred.UID != "" {
			sid = atomcode.StableSessionID(cred.UID)
		}
		if sid != "" {
			req.Header.Set("x-atomcode-session-id", sid)
		}
	}
	return payload, nil
}

// rewindBody replays a prefix that was already read from an upstream response
// and then streams the remainder of the original body. Close propagates to the
// wrapped body so the underlying connection is not leaked.
type rewindBody struct {
	io.Reader
	src io.ReadCloser
}

func (b *rewindBody) Close() error {
	return b.src.Close()
}

// rewriteLoomyResponse converts Loomy HTTP 200 business-code refusals, bare
// proxy 401/403 responses, and ~3 MiB generic 400 errors into standard HTTP
// error responses so account failover and quarantine behave accurately.
func rewriteLoomyResponse(resp *http.Response, sentBytes int, log *slog.Logger) *http.Response {
	if resp == nil {
		return nil
	}
	logReadErr := func(err error) {
		if log == nil {
			return
		}
		method, path := "", ""
		if resp.Request != nil {
			method, path = resp.Request.Method, resp.Request.URL.Path
		}
		log.Warn("read loomy response body failed", "method", method, "path", path, "err", err)
	}
	ct := strings.ToLower(resp.Header.Get("Content-Type"))
	if resp.StatusCode == http.StatusOK {
		if !strings.Contains(ct, "json") || strings.Contains(ct, "event-stream") {
			return resp
		}
		raw, err := io.ReadAll(io.LimitReader(resp.Body, loomy.MaxBusinessRefusalBytes+1))
		if err != nil {
			logReadErr(err)
			return resp
		}
		if len(raw) <= loomy.MaxBusinessRefusalBytes {
			resp.Body.Close()
			if act := loomy.InspectBusiness200(raw); act.Rewrite {
				return &http.Response{
					StatusCode: act.Status,
					Status:     fmt.Sprintf("%d %s", act.Status, http.StatusText(act.Status)),
					Header:     http.Header{"Content-Type": []string{"application/json"}},
					Body:       io.NopCloser(bytes.NewReader(act.Body)),
					Request:    resp.Request,
				}
			}
			resp.Body = io.NopCloser(bytes.NewReader(raw))
			resp.ContentLength = int64(len(raw))
			resp.Header.Del("Content-Length")
			resp.Header.Del("Content-Encoding")
			return resp
		}
		// Oversized body: it cannot be a business refusal, so rewind the bytes
		// already consumed and stream the original body through untouched
		// instead of buffering it fully. The body is forwarded byte-for-byte,
		// so Content-Encoding (if the upstream response still carries it) is
		// left intact: deleting it would make clients parse encoded bytes as
		// plain text.
		resp.ContentLength = -1
		resp.Header.Del("Content-Length")
		resp.Body = &rewindBody{Reader: io.MultiReader(bytes.NewReader(raw), resp.Body), src: resp.Body}
		return resp
	}
	if resp.StatusCode == http.StatusUnauthorized ||
		resp.StatusCode == http.StatusForbidden ||
		resp.StatusCode == http.StatusBadRequest ||
		resp.StatusCode == http.StatusRequestEntityTooLarge ||
		resp.StatusCode == http.StatusUnprocessableEntity {
		raw, err := io.ReadAll(io.LimitReader(resp.Body, loomy.MaxBusinessRefusalBytes))
		if err != nil {
			logReadErr(err)
			return resp
		}
		resp.Body.Close()
		if act := loomy.InspectErrorResponse(resp.StatusCode, raw, sentBytes); act.Rewrite {
			return &http.Response{
				StatusCode: act.Status,
				Status:     fmt.Sprintf("%d %s", act.Status, http.StatusText(act.Status)),
				Header:     http.Header{"Content-Type": []string{"application/json"}},
				Body:       io.NopCloser(bytes.NewReader(act.Body)),
				Request:    resp.Request,
			}
		}
		resp.Body = io.NopCloser(bytes.NewReader(raw))
		resp.ContentLength = int64(len(raw))
		resp.Header.Del("Content-Length")
		resp.Header.Del("Content-Encoding")
	}
	return resp
}

func (f *Forwarder) selectAccounts(
	r *http.Request,
	in Request,
	target router.Target,
) (accounts []config.AccountCredential, stickyKey string, allUnavailable bool) {
	rawAccounts := targetAccounts(target)
	if len(target.Accounts) > 0 {
		active := make([]config.AccountCredential, 0, len(rawAccounts))
		for _, cred := range rawAccounts {
			if cred.SessionDead || f.isAccountQuarantined(target.Instance, cred) {
				continue
			}
			active = append(active, cred)
		}
		if len(active) == 0 {
			return nil, "", true
		}
		rawAccounts = active
	}
	accounts = orderAccountsByExpiry(rawAccounts, func(n int) int {
		return f.nextAccountIndex(target.Instance, n)
	})
	stickyKey = accountStickyKey(r, in, target)
	stickyIdentity := f.accountSticky.get(stickyKey, time.Now())
	if stickyIdentity != "" {
		for i := range rawAccounts {
			if accountIdentity(rawAccounts[i]) == stickyIdentity &&
				accountInEarliestExpiryGroup(rawAccounts, rawAccounts[i]) {
				accounts = moveAccountFirst(accounts, stickyIdentity)
				break
			}
		}
	}
	return accounts, stickyKey, false
}

func (f *Forwarder) handleAllAccountsUnavailable(
	w http.ResponseWriter,
	in Request,
	target router.Target,
	start time.Time,
	hasFallback bool,
	translated bool,
) attemptOutcome {
	const code = "upstream_accounts_unavailable"
	f.log.Warn("all upstream accounts are unavailable or require re-authentication",
		"request_id", in.RequestID, "instance", target.Instance)
	observ.UpstreamErrors.WithLabelValues(target.Instance, code).Inc()
	f.record(in, target, http.StatusServiceUnavailable, start, 0, usageAcc{estimated: true}, code)
	if hasFallback {
		return attemptOutcome{
			retryable:  true,
			status:     http.StatusServiceUnavailable,
			code:       code,
			translated: translated,
		}
	}
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Request-Id", in.RequestID)
	ingress.WriteError(w, in.Protocol, http.StatusServiceUnavailable, "api_error",
		"all upstream accounts for this instance require re-authentication")
	return attemptOutcome{handled: true}
}

// nextAccountIndex rotates the starting account of a request within a pool.
func (f *Forwarder) nextAccountIndex(instance string, n int) int {
	if n <= 1 {
		return 0
	}
	value, _ := f.accountRR.LoadOrStore(instance, new(atomic.Uint64))
	counter, ok := value.(*atomic.Uint64)
	if !ok {
		return 0
	}
	return int((counter.Add(1) - 1) % uint64(n))
}

// shouldTryAnotherAccount reports whether the status of one account's answer
// may succeed with a different account of the same instance.
func shouldTryAnotherAccount(status int) bool {
	switch status {
	case http.StatusUnauthorized, http.StatusPaymentRequired,
		http.StatusForbidden, http.StatusTooManyRequests:
		return true
	}
	return status >= 500
}

func writeRaw(w http.ResponseWriter, resp *http.Response, body []byte, requestID string) {
	writeRawParts(w, resp.Header, resp.StatusCode, body, requestID)
}

// writeRawParts forwards an upstream answer to the client untouched.
func writeRawParts(w http.ResponseWriter, header http.Header, status int, body []byte, requestID string) {
	copyResponseHeaders(w.Header(), header)
	// Prompts and completions are sensitive; keep them out of shared caches.
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Request-Id", requestID)
	w.WriteHeader(status)
	_, _ = w.Write(body)
}

var hopHeaders = map[string]bool{
	"Connection":          true,
	"Proxy-Connection":    true,
	"Keep-Alive":          true,
	"Proxy-Authenticate":  true,
	"Proxy-Authorization": true,
	"Te":                  true,
	"Trailer":             true,
	"Transfer-Encoding":   true,
	"Upgrade":             true,
}

// hopHeaders and blockedRequestHeaders are never forwarded upstream.
//
// The gateway and the admin console share one origin, so a browser sends the
// admin session cookie with every API call it makes. Forwarding Cookie would
// hand a valid console session to a third-party model vendor; the forwarded
// client IP headers would leak the caller's address and, worse, let a client
// rewrite the address the upstream sees. Everything else (vendor-specific
// session headers such as x-opencode-session, anthropic-beta, SDK telemetry)
// still passes through.
var blockedRequestHeaders = map[string]bool{
	"cookie":            true,
	"cookie2":           true,
	"set-cookie":        true,
	"authorization":     true,
	"x-api-key":         true,
	"anthropic-version": true,
	"x-forwarded-for":   true,
	"x-forwarded-host":  true,
	"x-forwarded-proto": true,
	"x-forwarded-port":  true,
	"x-real-ip":         true,
	"forwarded":         true,
	"x-request-id":      true,
	"content-length":    true,
	"host":              true,
	"accept-encoding":   true,
}

// blockedResponseHeaders are dropped from the upstream answer so an upstream
// cannot plant cookies on the gateway origin or weaken the gateway's own
// security headers.
var blockedResponseHeaders = map[string]bool{
	"set-cookie":                          true,
	"set-cookie2":                         true,
	"strict-transport-security":           true,
	"content-security-policy":             true,
	"content-security-policy-report-only": true,
	"x-frame-options":                     true,
	"x-content-type-options":              true,
	"referrer-policy":                     true,
}

// clientFingerprintHeaders are stripped when forwarding to a built-in preset
// that locks its own User-Agent and product headers. Letting third-party SDK
// or browser headers (such as a harness's User-Agent, X-Stainless-*, or
// Sec-Fetch-*) leak to a vendor gateway triggers client-check rejections.
var clientFingerprintHeaders = map[string]bool{
	"user-agent":      true,
	"origin":          true,
	"referer":         true,
	"http-referer":    true,
	"x-title":         true,
	"accept-language": true,
	"anthropic-dangerous-direct-browser-access": true,
	"x-app": true,
}

var clientFingerprintPrefixes = []string{
	"x-stainless-",
	"sec-fetch-",
	"sec-ch-ua",
}

func isClientFingerprintHeader(lower string) bool {
	if clientFingerprintHeaders[lower] {
		return true
	}
	for _, prefix := range clientFingerprintPrefixes {
		if strings.HasPrefix(lower, prefix) {
			return true
		}
	}
	return false
}

func stripClientFingerprintHeaders(h http.Header) {
	for k := range h {
		if isClientFingerprintHeader(strings.ToLower(k)) {
			delete(h, k)
		}
	}
}

type conversationTrace struct {
	seed      string
	convID    string
	convReqID string
	traceID   string
}

// applyUpstreamHeaders populates an outbound upstream request's headers for
// both direct forwarding and cross-protocol / stream-aggregated forwarding.
func (f *Forwarder) applyUpstreamHeaders(
	req *http.Request,
	r *http.Request,
	in Request,
	target router.Target,
	cred config.AccountCredential,
	crossProtocol bool,
) conversationTrace {
	var trace conversationTrace
	copyRequestHeaders(req.Header, r.Header)
	if crossProtocol {
		// Strip protocol-specific headers that belong only to the ingress protocol.
		req.Header.Del("Anthropic-Beta")
		req.Header.Del("Anthropic-Dangerous-Direct-Browser-Access")
	}
	if target.StripClientHeaders {
		stripClientFingerprintHeaders(req.Header)
	}
	for k, v := range target.Headers {
		req.Header.Set(k, v)
	}
	if target.StripClientHeaders && req.Header.Get("User-Agent") == "" {
		// Setting an empty User-Agent instructs net/http to omit the header instead
		// of falling back to "Go-http-client/1.1" when the preset does not set one.
		req.Header.Set("User-Agent", "")
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Del("Authorization")
	req.Header.Del("X-Api-Key")
	req.Header.Del("Anthropic-Version")
	if target.Protocol == config.ProtocolAnthropic {
		version := target.Version
		if version == "" {
			version = config.DefaultAnthropicVersion
		}
		req.Header.Set("anthropic-version", version)
		if cred.Token != "" {
			if placeholderKey := target.Headers["x-api-key"]; placeholderKey != "" {
				// MiniMax Code's mavis gateway expects the OAuth access token
				// in Authorization: Bearer alongside the SDK's placeholder x-api-key.
				req.Header.Set("Authorization", "Bearer "+cred.Token)
				req.Header.Set("x-api-key", placeholderKey)
			} else {
				req.Header.Set("x-api-key", cred.Token)
			}
		}
	} else if cred.Token != "" {
		req.Header.Set("Authorization", "Bearer "+cred.Token)
	}
	if cred.UID != "" {
		// Account-scoped headers follow the selected account of a
		// multi-account pool so a request never carries one account's
		// token with another account's identity.
		req.Header.Set("X-User-Id", cred.UID)
		req.Header.Del("X-Department-Info")
		if cred.EnterpriseID != "" {
			req.Header.Set("X-Enterprise-Id", cred.EnterpriseID)
			req.Header.Set("X-Tenant-Id", cred.EnterpriseID)
		} else {
			req.Header.Del("X-Enterprise-Id")
			req.Header.Del("X-Tenant-Id")
		}
		if cred.Domain != "" {
			req.Header.Set("X-Domain", cred.Domain)
		} else {
			req.Header.Del("X-Domain")
		}
		if !target.DeviceTokenHeaders {
			// Generic multi-account upstreams forward per-account device
			// identity headers. WorkBuddy 5.13.x chat never sends X-Device-Id /
			// X-Channel-Device-Id / X-Device-Name (it sends X-Device-Token
			// instead; sending random DESKTOP-* names alongside a real
			// X-Device-Token creates a direct fingerprint contradiction).
			if id := strings.TrimSpace(cred.DeviceID); id != "" {
				req.Header.Set("X-Device-Id", id)
				req.Header.Set("X-Channel-Device-Id", id)
			} else {
				req.Header.Del("X-Device-Id")
				req.Header.Del("X-Channel-Device-Id")
			}
			if name := strings.TrimSpace(cred.DeviceName); name != "" {
				req.Header.Set("X-Device-Name", workbuddy.EncodeDeviceNameHeader(name))
			} else {
				req.Header.Del("X-Device-Name")
			}
		}
	}
	if target.ConversationHeaders {
		// These headers carry the conversation trace that the upstream relies on
		// for correlation. A client-supplied value must not override the
		// deterministic generation: always set them so a spoofed or stale value
		// cannot break the trace.
		seed := accountStickyKey(r, in, target)
		if seed == "" {
			seed = "req:" + in.RequestID
		}
		convID := deterministicUUIDv7("conv:" + seed)
		convReqID := randomHex(16)
		msgID := randomHex(16)
		rootReqID := deterministicHex("root:"+seed, 16)
		traceID := deterministicHex("trace:"+seed, 16)
		parentSpanID := deterministicHex("parent:"+seed, 8)
		spanID := randomHex(8)
		trace = conversationTrace{
			seed:      seed,
			convID:    convID,
			convReqID: convReqID,
			traceID:   traceID,
		}

		req.Header.Set("X-Conversation-ID", convID)
		req.Header.Set("X-Conversation-Request-ID", convReqID)
		req.Header.Set("X-Conversation-Message-ID", msgID)
		req.Header.Set("X-Request-ID", msgID)
		req.Header.Set("X-Root-Request-ID", rootReqID)
		req.Header.Set("X-Trace-ID", traceID)
		req.Header.Set("X-B3-TraceId", traceID)
		req.Header.Set("X-B3-SpanId", spanID)
		req.Header.Set("X-B3-ParentSpanId", parentSpanID)
		req.Header.Set("X-B3-Sampled", "1")
		req.Header.Set("b3", traceID+"-"+spanID+"-1-"+parentSpanID)
		req.Header.Set("traceparent", "00-"+traceID+"-"+spanID+"-01")
		req.Header.Set("baggage", "buddyId=,buddyName="+
			",workbuddy.prompt_request_id="+traceID+
			",workbuddy.client_send_time="+strconv.FormatInt(time.Now().UnixMilli(), 10)+
			",codebuddy.session_id="+convID+
			",workbuddy.client_platform=pc"+
			",codebuddy.conversation_request_id="+convReqID+
			",x-agent-intent=craft")
	}
	if target.DeviceTokenHeaders {
		// Always strip caller-supplied risk-control or conflicting device
		// headers so spoofed or third-party headers never reach upstream.
		req.Header.Del("X-Device-Token")
		req.Header.Del("X-Device-Token-Error")
		req.Header.Del("X-Device-Id")
		req.Header.Del("X-Channel-Device-Id")
		req.Header.Del("X-Device-Name")
		req.Header.Del("X-Machine-ID")
		req.Header.Del("X-Session-ID")
		req.Header.Del("X-Requested-With")
		req.Header.Del("X-Codebuddy-Request")

		// Always send X-Domain on WorkBuddy requests, falling back to the
		// upstream target host (www.workbuddy.cn) if the stored auth lacked one.
		if strings.TrimSpace(req.Header.Get("X-Domain")) == "" {
			if host := strings.TrimSpace(req.URL.Hostname()); host != "" {
				req.Header.Set("X-Domain", host)
			}
		}

		// CN 5.13.2 personal accounts send X-Private-Data: false; enterprise
		// accounts send true.
		if cred.EnterpriseID != "" {
			req.Header.Set("X-Private-Data", "true")
		} else {
			req.Header.Set("X-Private-Data", "false")
		}
		// CN 5.13.2 chat sends X-Auth-Method and X-Userinfo for logged-in accounts.
		if cred.UID != "" {
			req.Header.Set("X-Auth-Method", "bearer")
			userinfo := map[string]string{
				"uin":          cred.UID,
				"token_source": "bearer",
			}
			if cred.EnterpriseID != "" {
				userinfo["owner_uin"] = cred.EnterpriseID
			}
			raw, err := json.Marshal(userinfo)
			if err != nil {
				f.log.Error("marshal workbuddy userinfo failed",
					"request_id", in.RequestID,
					"method", req.Method,
					"path", req.URL.Path,
					"uid", cred.UID,
					"err", err,
				)
			} else {
				req.Header.Set("X-Userinfo", base64.StdEncoding.EncodeToString(raw))
			}
		} else {
			req.Header.Del("X-Auth-Method")
			req.Header.Del("X-Userinfo")
		}
		if box := f.deviceTokens.Load(); box != nil && *box != nil {
			resolver := *box
			if platform := resolver.ResolveClientPlatform(target.Instance); platform != "" {
				req.Header.Set("X-Client-Platform", platform)
				if platform == "macos" {
					req.Header.Set("X-Stainless-OS", "MacOS")
					req.Header.Set("X-Stainless-Arch", "arm64")
				} else {
					req.Header.Set("X-Stainless-OS", "Windows")
					req.Header.Set("X-Stainless-Arch", "x64")
				}
			}
			if tok, _ := resolver.ResolveDeviceToken(target.Instance, cred.UID, cred.DeviceTokenProfile); tok != "" {
				req.Header.Set("X-Device-Token", tok)
			}
		}
	}
	if target.SessionHeader != "" {
		value, err := sessionHeaderValue(r, in, target)
		if err != nil {
			// The body was already validated before forwarding; this
			// fallback keeps the required header non-empty while making
			// the derivation failure visible in the logs.
			f.log.Warn("derive upstream session header failed; falling back to a per-request value",
				"method", r.Method, "path", r.URL.Path,
				"request_id", in.RequestID, "instance", target.Instance, "err", err)
			value = "ses_" + hex.EncodeToString(byteSeed("request:"+in.RequestID))
		}
		req.Header.Set(target.SessionHeader, value)
	}
	return trace
}

// alignWorkBuddyChatPayload fills in WorkBuddy desktop 5.13.2's standard chat
// body fields (cache_retention, reasoning_summary when reasoning is requested,
// extra_vars.harnessMetadata, prompt_cache_key, and per-turn
// conversationRequestId / traceId markers) without overwriting caller-provided
// keys.
func alignWorkBuddyChatPayload(payload []byte, uid string, trace conversationTrace) []byte {
	if len(payload) == 0 {
		return payload
	}
	var obj map[string]any
	dec := json.NewDecoder(bytes.NewReader(payload))
	dec.UseNumber()
	if err := dec.Decode(&obj); err != nil || obj == nil {
		return payload
	}
	if _, has := obj["cache_retention"]; !has {
		obj["cache_retention"] = "long"
	}
	if _, has := obj["reasoning_summary"]; !has && workBuddyReasoningRequested(obj) {
		obj["reasoning_summary"] = "auto"
	}
	if _, has := obj["prompt_cache_key"]; !has && trace.seed != "" {
		cacheSeed := "wb-cache:" + strings.TrimSpace(uid) + ":" + trace.seed
		obj["prompt_cache_key"] = deterministicUUIDv4(cacheSeed)
	}
	if _, has := obj["extra_vars"]; !has {
		ctxWinSeed := trace.seed
		if ctxWinSeed == "" {
			ctxWinSeed = trace.convReqID
		}
		metaRaw, err := json.Marshal(struct {
			SchemaVersion   int    `json:"schemaVersion"`
			HarnessVersion  string `json:"harnessVersion"`
			StepIndex       int    `json:"stepIndex"`
			ContextWindowID string `json:"contextWindowId"`
			Agent           struct {
				Depth int `json:"depth"`
			} `json:"agent"`
		}{
			SchemaVersion:   1,
			HarnessVersion:  preset.WorkBuddyCLIVersion,
			StepIndex:       0,
			ContextWindowID: deterministicUUIDv7("ctxwin:" + ctxWinSeed),
		})
		if err == nil {
			obj["extra_vars"] = map[string]any{
				"harnessMetadata": string(metaRaw),
				"initiator":       workBuddyTrailingInitiator(obj),
				"interactionType": "prompt",
			}
		}
	}
	if msgs, ok := obj["messages"].([]any); ok && len(msgs) > 0 {
		msgs = sanitizeWorkBuddySystemMessages(msgs)
		if trace.traceID != "" {
			for i, raw := range msgs {
				m, ok := raw.(map[string]any)
				if !ok {
					continue
				}
				role, _ := m["role"].(string)
				switch strings.ToLower(strings.TrimSpace(role)) {
				case "assistant", "tool":
					if v, _ := m["traceId"].(string); v == "" {
						m["traceId"] = trace.traceID
					}
					if strings.EqualFold(strings.TrimSpace(role), "tool") {
						if v, _ := m["agent"].(string); v == "" {
							m["agent"] = "cli"
						}
					}
					msgs[i] = m
				}
			}
		}
		if trace.convReqID != "" {
			for i := len(msgs) - 1; i >= 0; i-- {
				m, ok := msgs[i].(map[string]any)
				if !ok {
					continue
				}
				if role, _ := m["role"].(string); strings.EqualFold(strings.TrimSpace(role), "user") {
					if v, _ := m["conversationRequestId"].(string); v == "" {
						m["conversationRequestId"] = trace.convReqID
						m["startsNewUserRequest"] = true
						if a, _ := m["agent"].(string); a == "" {
							m["agent"] = "cli"
						}
						msgs[i] = m
					}
					break
				}
			}
		}
		obj["messages"] = msgs
	}
	out, err := json.Marshal(obj)
	if err != nil {
		return payload
	}
	return out
}

func workBuddyReasoningRequested(obj map[string]any) bool {
	for _, k := range []string{"reasoning_effort", "reasoningEffort"} {
		if _, ok := obj[k].(string); ok {
			return true
		}
	}
	if r, ok := obj["reasoning"].(map[string]any); ok {
		if _, ok := r["effort"].(string); ok {
			return true
		}
	}
	if th, ok := obj["thinking"].(map[string]any); ok {
		if typ, _ := th["type"].(string); strings.EqualFold(strings.TrimSpace(typ), "enabled") {
			return true
		}
	}
	return false
}

const (
	workBuddyClaudeCodeIdentity  = "You are Claude Code, Anthropic's official CLI for Claude."
	workBuddyNeutralIdentity     = "You are an AI coding assistant."
	workBuddyBillingHeaderPrefix = "x-anthropic-billing-header:"
)

// sanitizeWorkBuddySystemMessages removes Claude Code billing header lines and
// neutralizes the built-in Claude Code identity sentence in outbound WorkBuddy
// system/developer messages. Non-system messages and unrelated prompt text are
// left untouched.
func sanitizeWorkBuddySystemMessages(msgs []any) []any {
	out := make([]any, 0, len(msgs))
	for _, raw := range msgs {
		m, ok := raw.(map[string]any)
		if !ok {
			out = append(out, raw)
			continue
		}
		role, _ := m["role"].(string)
		r := strings.ToLower(strings.TrimSpace(role))
		if r != "system" && r != "developer" {
			out = append(out, raw)
			continue
		}
		sanitized, keep := sanitizeWorkBuddySystemMessage(m)
		if keep {
			out = append(out, sanitized)
		}
	}
	return out
}

func sanitizeWorkBuddySystemMessage(msg map[string]any) (map[string]any, bool) {
	switch c := msg["content"].(type) {
	case string:
		next, changed := sanitizeWorkBuddySystemText(c)
		if !changed {
			return msg, true
		}
		if strings.TrimSpace(next) == "" {
			return nil, false
		}
		msg["content"] = next
		return msg, true
	case []any:
		anyChanged := false
		blocks := make([]any, 0, len(c))
		for _, rawBlock := range c {
			block, ok := rawBlock.(map[string]any)
			if !ok {
				blocks = append(blocks, rawBlock)
				continue
			}
			typ, _ := block["type"].(string)
			text, hasText := block["text"].(string)
			if !strings.EqualFold(strings.TrimSpace(typ), "text") || !hasText {
				blocks = append(blocks, rawBlock)
				continue
			}
			next, changed := sanitizeWorkBuddySystemText(text)
			if changed {
				anyChanged = true
				if strings.TrimSpace(next) == "" {
					continue
				}
				block["text"] = next
			}
			blocks = append(blocks, block)
		}
		if !anyChanged {
			return msg, true
		}
		if len(blocks) == 0 {
			return nil, false
		}
		msg["content"] = blocks
		return msg, true
	default:
		return msg, true
	}
}

func sanitizeWorkBuddySystemText(text string) (string, bool) {
	lines := strings.Split(text, "\n")
	out := make([]string, 0, len(lines))
	changed := false
	prevBlank := false
	for _, line := range lines {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(strings.ToLower(trimmed), workBuddyBillingHeaderPrefix) {
			changed = true
			continue
		}
		if strings.Contains(line, workBuddyClaudeCodeIdentity) {
			line = strings.ReplaceAll(line, workBuddyClaudeCodeIdentity, workBuddyNeutralIdentity)
			changed = true
		}
		if trimmed == "" {
			if prevBlank && changed {
				continue
			}
			prevBlank = true
		} else {
			prevBlank = false
		}
		out = append(out, line)
	}
	if !changed {
		return text, false
	}
	return strings.TrimSpace(strings.Join(out, "\n")), true
}

func workBuddyTrailingInitiator(obj map[string]any) string {
	msgs, ok := obj["messages"].([]any)
	if !ok || len(msgs) == 0 {
		return "user"
	}
	last, ok := msgs[len(msgs)-1].(map[string]any)
	if !ok {
		return "user"
	}
	if role, _ := last["role"].(string); strings.EqualFold(strings.TrimSpace(role), "user") {
		return "user"
	}
	return "agent"
}

func deterministicUUIDv4(seed string) string {
	sum := sha256.Sum256([]byte(seed))
	var b [16]byte
	copy(b[:], sum[:16])
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}

func deterministicUUIDv7(seed string) string {
	sum := sha256.Sum256([]byte(seed))
	var b [16]byte
	copy(b[:], sum[:16])
	// Use a deterministic timestamp anchored in the recent epoch (2026+) derived
	// from the seed so repeated turns of the same conversation share one valid
	// UUIDv7 (matching WorkBuddy 5.13.x's 019.../01a... time-ordered IDs).
	const baseMS uint64 = 1798000000000
	offset := uint64(sum[16])<<16 | uint64(sum[17])<<8 | uint64(sum[18])
	ts := baseMS + offset
	b[0] = byte(ts >> 40)
	b[1] = byte(ts >> 32)
	b[2] = byte(ts >> 24)
	b[3] = byte(ts >> 16)
	b[4] = byte(ts >> 8)
	b[5] = byte(ts)
	b[6] = (b[6] & 0x0f) | 0x70
	b[8] = (b[8] & 0x3f) | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}

func deterministicHex(seed string, nBytes int) string {
	sum := sha256.Sum256([]byte(seed))
	if nBytes > len(sum) {
		nBytes = len(sum)
	}
	return hex.EncodeToString(sum[:nBytes])
}

func randomHex(nBytes int) string {
	buf := make([]byte, nBytes)
	if _, err := rand.Read(buf); err != nil {
		sum := sha256.Sum256([]byte(strconv.FormatInt(time.Now().UnixNano(), 10)))
		copy(buf, sum[:])
	}
	return hex.EncodeToString(buf)
}

func copyRequestHeaders(dst, src http.Header) {
	for k, vs := range src {
		if hopHeaders[k] {
			continue
		}
		lower := strings.ToLower(k)
		if blockedRequestHeaders[lower] {
			continue
		}
		for _, v := range vs {
			dst.Add(k, v)
		}
	}
}

func copyResponseHeaders(dst, src http.Header) {
	for k, vs := range src {
		if hopHeaders[k] {
			continue
		}
		lower := strings.ToLower(k)
		if lower == "content-length" || blockedResponseHeaders[lower] {
			continue
		}
		for _, v := range vs {
			dst.Add(k, v)
		}
	}
}

func classifyError(err error) (int, string) {
	if errors.Is(err, context.Canceled) {
		return 499, "client_canceled"
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return http.StatusGatewayTimeout, "upstream_timeout"
	}
	var ne net.Error
	if errors.As(err, &ne) && ne.Timeout() {
		return http.StatusGatewayTimeout, "upstream_timeout"
	}
	var ue *url.Error
	if errors.As(err, &ue) && ue.Timeout() {
		return http.StatusGatewayTimeout, "upstream_timeout"
	}
	return http.StatusBadGateway, "upstream_unreachable"
}

func errorType(status int) string {
	switch status {
	case http.StatusBadRequest:
		return "invalid_request_error"
	case http.StatusUnauthorized:
		return "authentication_error"
	case http.StatusServiceUnavailable:
		return "overloaded_error"
	default:
		return "api_error"
	}
}

func upstreamMessage(status int, code string) string {
	switch code {
	case "upstream_timeout":
		return "upstream request timed out"
	case "client_canceled":
		return "client canceled the request"
	default:
		if status == http.StatusBadGateway {
			return "upstream is unreachable"
		}
		return "upstream request failed"
	}
}

func responseCode(status int) string {
	if status >= 200 && status < 300 {
		return ""
	}
	return "upstream_" + strconv.Itoa(status)
}
