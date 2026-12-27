package transport

import (
	"bytes"
	"context"
	"encoding/hex"
	"errors"
	"io"
	"net/http"
	"sync"
	"time"

	"github.com/pw/llmgw/internal/config"
	"github.com/pw/llmgw/internal/ingress"
	"github.com/pw/llmgw/internal/netproxy"
	"github.com/pw/llmgw/internal/observ"
	"github.com/pw/llmgw/internal/protocol"
	"github.com/pw/llmgw/internal/router"
	"github.com/tidwall/sjson"
)

const noResponsesCacheTTL = 10 * time.Minute

type noResponsesCache struct {
	mu      sync.Mutex
	entries map[string]time.Time
}

func (c *noResponsesCache) has(instance string, now time.Time) bool {
	if instance == "" {
		return false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	exp, ok := c.entries[instance]
	if !ok {
		return false
	}
	if !now.Before(exp) {
		delete(c.entries, instance)
		return false
	}
	return true
}

func (c *noResponsesCache) mark(instance string, now time.Time) {
	if instance == "" {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.entries == nil {
		c.entries = make(map[string]time.Time)
	}
	c.entries[instance] = now.Add(noResponsesCacheTTL)
}

func isResponsesFallbackStatus(status int) bool {
	return status == http.StatusNotFound ||
		status == http.StatusMethodNotAllowed ||
		status == http.StatusNotImplemented
}

func usageFromIR(ingressProtocol string, u protocol.IRUsage) usageAcc {
	if !u.Seen {
		return usageAcc{}
	}
	prompt := u.TotalInputTokens()
	if ingressProtocol == config.ProtocolAnthropic {
		prompt = u.NonCachedInputTokens
	}
	return usageAcc{
		prompt:     prompt,
		completion: u.OutputTokens,
		cacheRead:  u.CacheReadTokens,
		cacheWrite: u.CacheWriteTokens,
		seen:       true,
	}
}

func translatedUpstreamURL(target router.Target) string {
	if target.Protocol == config.ProtocolAnthropic {
		return target.BaseURL + "/v1/messages"
	}
	return target.BaseURL + "/chat/completions"
}

// attemptLocalCountTokens handles /anthropic/v1/messages/count_tokens locally
// when the selected candidate does not expose a native Anthropic endpoint.
func (f *Forwarder) attemptLocalCountTokens(w http.ResponseWriter, in Request, target router.Target, start time.Time) attemptOutcome {
	n, err := protocol.EstimateAnthropicInputTokens(in.Meta.RawBody)
	if err != nil {
		ingress.WriteError(w, in.Protocol, http.StatusBadRequest, "invalid_request_error", err.Error())
		f.record(in, target, http.StatusBadRequest, start, 0, usageAcc{}, "invalid_request")
		return attemptOutcome{handled: true}
	}
	raw, err := protocol.EncodeCountTokensResponse(n)
	if err != nil {
		ingress.WriteError(w, in.Protocol, http.StatusInternalServerError, "api_error", "failed to encode count_tokens response")
		f.record(in, target, http.StatusInternalServerError, start, 0, usageAcc{}, "encode_error")
		return attemptOutcome{handled: true}
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Request-Id", in.RequestID)
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(raw)
	f.record(in, target, http.StatusOK, start, 0, usageAcc{}, "")
	return attemptOutcome{handled: true}
}

// attemptTranslated executes a cross-protocol request (Anthropic <-> OpenAI
// Chat, OpenAI Responses -> Chat/Anthropic) or a StreamOnly non-streaming
// aggregation. Following Magpie's design, translated calls always request a
// streaming upstream response and either translate SSE frames live or
// aggregate them with truncation detection before returning JSON.
func (f *Forwarder) attemptTranslated(
	w http.ResponseWriter,
	r *http.Request,
	in Request,
	target router.Target,
	start time.Time,
	hasFallback bool,
) attemptOutcome {
	ingressWire, ok := protocol.IngressWire(in.Protocol, in.Endpoint)
	if !ok {
		ingress.WriteError(w, in.Protocol, http.StatusBadRequest, "invalid_request_error",
			"protocol translation is not supported for this endpoint")
		return attemptOutcome{handled: true}
	}
	targetWire, ok := protocol.UpstreamWire(target.Protocol)
	if !ok {
		ingress.WriteError(w, in.Protocol, http.StatusBadGateway, "api_error",
			"unsupported upstream protocol for translation")
		return attemptOutcome{handled: true}
	}

	timeout := target.Timeout
	if timeout <= 0 {
		timeout = f.timeout
	}
	ctx := r.Context()
	if target.AllowPrivate {
		ctx = context.WithValue(ctx, allowPrivateKey{}, true)
	}
	if target.ProxyURL != nil {
		ctx = netproxy.WithURL(ctx, target.ProxyURL)
	}
	if !in.Meta.Stream {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, timeout)
		defer cancel()
	}

	sameWire := ingressWire == targetWire
	var (
		body     []byte
		err      error
		injected bool
	)
	if sameWire {
		// Same-protocol StreamOnly non-streaming aggregation (for example
		// OpenAI Chat stream=false targeting WorkBuddy): preserve all client
		// fields verbatim while toggling stream=true.
		body, err = sjson.SetBytes(in.Meta.RawBody, "model", target.UpstreamModel)
		if err == nil {
			body, err = sjson.SetBytes(body, "stream", true)
		}
		if err == nil && targetWire == protocol.WireOpenAIChat {
			if b, serr := sjson.SetBytes(body, "stream_options.include_usage", true); serr == nil {
				body = b
				injected = true
			}
		}
	} else {
		body, err = protocol.TranslateRequest(ingressWire, targetWire, in.Meta.RawBody, target.UpstreamModel, true)
		if err == nil && targetWire == protocol.WireOpenAIChat {
			injected = true
		}
	}
	if err != nil {
		if errors.Is(err, protocol.ErrUnsupportedFeature) {
			ingress.WriteError(w, in.Protocol, http.StatusBadRequest, "invalid_request_error", err.Error())
		} else {
			ingress.WriteError(w, in.Protocol, http.StatusBadRequest, "invalid_request_error",
				"failed to translate request: "+err.Error())
		}
		f.record(in, target, http.StatusBadRequest, start, 0, usageAcc{estimated: true}, "translate_request_error")
		return attemptOutcome{handled: true}
	}

	upURL := translatedUpstreamURL(target)
	crossProtocol := in.Protocol != target.Protocol

	send := func(payload []byte, cred config.AccountCredential) (*http.Response, error) {
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, upURL, bytes.NewReader(payload))
		if err != nil {
			return nil, err
		}
		copyRequestHeaders(req.Header, r.Header)
		if crossProtocol {
			// Strip protocol-specific headers that belong only to the ingress protocol.
			req.Header.Del("Anthropic-Beta")
			req.Header.Del("Anthropic-Dangerous-Direct-Browser-Access")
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
		}
		if target.SessionHeader != "" {
			value, err := sessionHeaderValue(r, in, target)
			if err != nil {
				f.log.Warn("derive upstream session header failed; falling back to a per-request value",
					"method", r.Method, "path", r.URL.Path,
					"request_id", in.RequestID, "instance", target.Instance, "err", err)
				value = "ses_" + hex.EncodeToString(byteSeed("request:"+in.RequestID))
			}
			req.Header.Set(target.SessionHeader, value)
		}
		return f.client.Do(req)
	}

	var (
		resp     *http.Response
		lastErr  error
		credUsed config.AccountCredential
	)
	rawAccounts := targetAccounts(target)
	accounts := orderAccountsByExpiry(rawAccounts, func(n int) int {
		return f.nextAccountIndex(target.Instance, n)
	})
	stickyKey := accountStickyKey(r, in, target)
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
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 32<<10))
		resp.Body.Close()
		if bytes.Contains(raw, []byte("stream_options")) {
			if stripped, serr := sjson.DeleteBytes(body, "stream_options"); serr == nil {
				body = stripped
				injected = false
				resp, lastErr = send(body, credUsed)
			} else {
				resp = &http.Response{
					StatusCode: http.StatusBadRequest,
					Header:     http.Header{"Content-Type": []string{"application/json"}},
					Body:       io.NopCloser(bytes.NewReader(raw)),
				}
			}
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
			f.record(in, target, status, start, 0, usageAcc{estimated: true}, code)
			return attemptOutcome{handled: true}
		}
		f.log.Warn("upstream translated request failed",
			"request_id", in.RequestID, "instance", target.Instance,
			"endpoint", target.Endpoint, "err", netproxy.SanitizeError(lastErr, target.ProxyURL), "class", code)
		observ.UpstreamErrors.WithLabelValues(target.Instance, code).Inc()
		f.record(in, target, status, start, 0, usageAcc{estimated: true}, code)
		f.recordFailureAndAlert(target, code, status)
		return attemptOutcome{retryable: true, status: status, code: code, translated: !sameWire}
	}
	defer resp.Body.Close()

	if hasFallback && shouldFailover(resp.StatusCode, target.FailoverStatuses) {
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, maxUpstreamResponse+1))
		code := responseCode(resp.StatusCode)
		f.record(in, target, resp.StatusCode, start, 0, usageAcc{estimated: true}, code)
		f.recordFailureAndAlert(target, code, resp.StatusCode)
		return attemptOutcome{
			retryable:  true,
			status:     resp.StatusCode,
			code:       code,
			body:       raw,
			header:     resp.Header,
			translated: !sameWire,
		}
	}

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		raw, err := io.ReadAll(io.LimitReader(resp.Body, maxUpstreamResponse+1))
		if err != nil {
			status, code := classifyError(err)
			ingress.WriteError(w, in.Protocol, status, errorType(status), "failed to read upstream error response")
			f.record(in, target, status, start, 0, usageAcc{estimated: true}, code)
			return attemptOutcome{handled: true}
		}
		if sameWire {
			writeRaw(w, resp, raw, in.RequestID)
		} else {
			msg := protocol.ExtractUpstreamErrorMessage(raw)
			w.Header().Set("Cache-Control", "no-store")
			w.Header().Set("X-Request-Id", in.RequestID)
			ingress.WriteError(w, in.Protocol, resp.StatusCode, errorType(resp.StatusCode), msg)
		}
		f.record(in, target, resp.StatusCode, start, 0, usageAcc{estimated: true}, responseCode(resp.StatusCode))
		if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
			f.notifyAuthError(target, resp.StatusCode)
		}
		if shouldFailover(resp.StatusCode, target.FailoverStatuses) {
			f.recordFailureAndAlert(target, responseCode(resp.StatusCode), resp.StatusCode)
		}
		return attemptOutcome{handled: true}
	}

	if in.Meta.Stream {
		w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("X-Accel-Buffering", "no")
		w.Header().Set("X-Request-Id", in.RequestID)
		w.WriteHeader(resp.StatusCode)

		var ttft time.Duration
		irUsage, written, ended, streamErr := protocol.StreamTranslate(
			ctx, w, resp.Body, targetWire, ingressWire, in.Meta.Model, timeout,
			func() { ttft = time.Since(start) },
		)
		if streamErr != nil {
			ctxErr := ""
			if err := ctx.Err(); err != nil {
				ctxErr = err.Error()
			}
			_, hasDeadline := ctx.Deadline()
			f.log.Debug("translated stream interrupted",
				"method", r.Method,
				"path", r.URL.Path,
				"request_id", in.RequestID,
				"instance", target.Instance,
				"ctx_err", ctxErr,
				"has_deadline", hasDeadline,
				"err", streamErr.Error())
		}
		acc := usageFromIR(in.Protocol, irUsage)
		if !acc.seen {
			acc.prompt = estimateTokens(len(body))
			acc.completion = estimateTokens(int(written))
			acc.estimated = true
		}
		errCode := ""
		if !ended && streamErr != nil {
			errCode = "stream_interrupted"
		}
		f.record(in, target, resp.StatusCode, start, ttft, acc, errCode)
		f.breaker.RecordSuccess(target.Instance)
		return attemptOutcome{handled: true}
	}

	// Non-streaming client: aggregate upstream SSE stream and verify clean
	// completion before writing HTTP 200 to the client.
	irResp, aggErr := protocol.AggregateStream(ctx, resp.Body, targetWire, in.Meta.Model, timeout)
	if aggErr != nil {
		if errors.Is(aggErr, protocol.ErrResponseTooLarge) {
			f.log.Warn("upstream aggregated stream exceeded size limit",
				"method", r.Method, "path", r.URL.Path,
				"request_id", in.RequestID, "instance", target.Instance)
			f.record(in, target, http.StatusBadGateway, start, 0, usageAcc{estimated: true}, "upstream_response_too_large")
			f.recordFailureAndAlert(target, "upstream_response_too_large", http.StatusBadGateway)
			if hasFallback {
				return attemptOutcome{
					retryable:  true,
					status:     http.StatusBadGateway,
					code:       "upstream_response_too_large",
					translated: true,
				}
			}
			ingress.WriteError(w, in.Protocol, http.StatusBadGateway, "api_error",
				"upstream stream response exceeded size limit")
			return attemptOutcome{handled: true}
		}
		if errors.Is(aggErr, protocol.ErrTruncatedStream) {
			f.log.Warn("upstream stream truncated before completion",
				"request_id", in.RequestID, "instance", target.Instance)
			f.record(in, target, http.StatusBadGateway, start, 0, usageAcc{estimated: true}, "upstream_stream_truncated")
			f.recordFailureAndAlert(target, "upstream_stream_truncated", http.StatusBadGateway)
			if hasFallback {
				return attemptOutcome{
					retryable:  true,
					status:     http.StatusBadGateway,
					code:       "upstream_stream_truncated",
					translated: true,
				}
			}
			ingress.WriteError(w, in.Protocol, http.StatusBadGateway, "api_error",
				"upstream stream ended unexpectedly before completion")
			return attemptOutcome{handled: true}
		}
		var streamEventErr *protocol.StreamEventError
		if errors.As(aggErr, &streamEventErr) {
			f.record(in, target, http.StatusBadGateway, start, 0, usageAcc{estimated: true}, "upstream_stream_error")
			f.recordFailureAndAlert(target, "upstream_stream_error", http.StatusBadGateway)
			if hasFallback {
				return attemptOutcome{
					retryable:  true,
					status:     http.StatusBadGateway,
					code:       "upstream_stream_error",
					translated: true,
				}
			}
			ingress.WriteError(w, in.Protocol, http.StatusBadGateway, "api_error", streamEventErr.Message)
			return attemptOutcome{handled: true}
		}
		status, code := classifyError(aggErr)
		if code == "client_canceled" {
			f.record(in, target, status, start, 0, usageAcc{estimated: true}, code)
			return attemptOutcome{handled: true}
		}
		f.record(in, target, status, start, 0, usageAcc{estimated: true}, code)
		f.recordFailureAndAlert(target, code, status)
		if hasFallback {
			return attemptOutcome{retryable: true, status: status, code: code, translated: true}
		}
		ingress.WriteError(w, in.Protocol, status, errorType(status), upstreamMessage(status, code))
		return attemptOutcome{handled: true}
	}

	encoded, err := protocol.EncodeResponse(ingressWire, irResp, in.Meta.Model)
	if err != nil {
		ingress.WriteError(w, in.Protocol, http.StatusInternalServerError, "api_error", "failed to encode translated response")
		f.record(in, target, http.StatusInternalServerError, start, 0, usageAcc{estimated: true}, "encode_error")
		return attemptOutcome{handled: true}
	}
	acc := usageFromIR(in.Protocol, irResp.Usage)
	if !acc.seen {
		acc.prompt = estimateTokens(len(body))
		acc.completion = estimateTokens(len(encoded))
		acc.estimated = true
	}

	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Request-Id", in.RequestID)
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(encoded)
	f.record(in, target, http.StatusOK, start, 0, acc, "")
	f.breaker.RecordSuccess(target.Instance)
	return attemptOutcome{handled: true}
}
