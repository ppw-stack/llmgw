package transport

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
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
	"github.com/pw/llmgw/internal/config"
	"github.com/pw/llmgw/internal/health"
	"github.com/pw/llmgw/internal/ingress"
	"github.com/pw/llmgw/internal/netproxy"
	"github.com/pw/llmgw/internal/observ"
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
func (f *Forwarder) clientFor(instance string, proxyURL *url.URL, cred config.AccountCredential) *http.Client {
	proxyKey := ""
	if proxyURL != nil {
		proxyKey = proxyURL.String()
	}
	// Isolate by account for every credential, including token-only accounts
	// whose target.Accounts are built from an API key. Relying on the UID
	// alone would silently share one transport (and one HTTP/2 connection)
	// across distinct token-only accounts.
	acctKey := accountIdentity(cred)
	if proxyKey == "" && acctKey == "" {
		return f.client
	}
	key := instance + "|" + proxyKey + "|" + acctKey
	if cred.Token != "" {
		// Token fingerprint makes the key robust when two accounts share a
		// UID but carry different tokens (e.g. same user re-logged into two
		// instances with refreshed credentials).
		sum := sha256.Sum256([]byte(cred.Token))
		key += "|tok:" + hex.EncodeToString(sum[:8])
	}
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
	client := f.newScopedClient(proxyURL)
	f.scopedClients[key] = &scopedClientEntry{client: client, lastUsed: now}
	return client
}

func (f *Forwarder) newScopedClient(proxyURL *url.URL) *http.Client {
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
	}
	if baseTr, ok := f.client.Transport.(*http.Transport); ok && baseTr.TLSClientConfig != nil {
		tr.TLSClientConfig = baseTr.TLSClientConfig.Clone()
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
	req, err := http.NewRequestWithContext(reqCtx, http.MethodPost, upURL, bytes.NewReader(payload))
	if err != nil {
		return nil, fmt.Errorf("create upstream account request: %w", err)
	}
	f.applyUpstreamHeaders(req, r, in, target, cred, crossProtocol)
	return f.clientFor(target.Instance, proxyURL, cred).Do(req)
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

// applyUpstreamHeaders populates an outbound upstream request's headers for
// both direct forwarding and cross-protocol / stream-aggregated forwarding.
func (f *Forwarder) applyUpstreamHeaders(
	req *http.Request,
	r *http.Request,
	in Request,
	target router.Target,
	cred config.AccountCredential,
	crossProtocol bool,
) {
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
			req.Header.Set("x-api-key", cred.Token)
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
	if target.ConversationHeaders {
		// These headers carry the conversation trace that the upstream relies on
		// for correlation. A client-supplied value must not override the
		// deterministic generation: always set them so a spoofed or stale value
		// cannot break the trace.
		seed := accountStickyKey(r, in, target)
		if seed == "" {
			seed = "req:" + in.RequestID
		}
		req.Header.Set("X-Conversation-ID", deterministicUUIDv4("conv:"+seed))
		req.Header.Set("X-Conversation-Request-ID", newUUIDv4())
		req.Header.Set("X-Conversation-Message-ID", newUUIDv4())
		reqID := newUUIDv4()
		req.Header.Set("X-Request-ID", reqID)
		req.Header.Set("X-Root-Request-ID", reqID)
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
}

func deterministicUUIDv4(seed string) string {
	sum := sha256.Sum256([]byte(seed))
	return formatUUIDv4(sum[:16])
}

func newUUIDv4() string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		sum := sha256.Sum256([]byte(strconv.FormatInt(time.Now().UnixNano(), 10)))
		return formatUUIDv4(sum[:16])
	}
	return formatUUIDv4(b[:])
}

func formatUUIDv4(raw []byte) string {
	var b [16]byte
	copy(b[:], raw)
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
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
