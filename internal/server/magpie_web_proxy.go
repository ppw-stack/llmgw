package server

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/sha512"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/pw/llmgw/internal/store"
)

// magpieWebPrefix is the path the management page of a magpie gateway is
// served under, followed by the instance id: /admin/magpie/{id}/. Keeping the
// id in the path lets the proxy read the destination from the stored
// instance on every request, so a changed address or key applies without a
// restart, and lets the console show one gateway per access point.
const magpieWebPrefix = "/admin/magpie/"

// magpieCookiePrefix is the prefix of the cookie magpie's web page trades
// its key for. The name carries the port magpie itself listens on, which is
// not necessarily the port of the configured address, so the proxy reads
// the exact name from magpie's own sign-in answer instead of guessing it.
const magpieCookiePrefix = "magpie_web_"

// magpieWebHandshakeTimeout bounds the one request that learns the cookie
// name of a magpie page.
const magpieWebHandshakeTimeout = 10 * time.Second

// magpieMaxRewriteBody caps how much of a text response is read to rewrite
// root-relative references. The scripts of the page are a few hundred
// kilobytes; anything far larger is not something to buffer.
const magpieMaxRewriteBody = 8 << 20

// magpieRootPrefixes are the root-relative path prefixes the magpie page
// refers to its own origin with. Under this proxy the page lives at
// /admin/magpie/{id}/, so each of them has to be answered there.
var magpieRootPrefixes = []string{"/api/", "/_magpie/", "/icons/", "/plugins/", "/manifest.json", "/a/"}

// magpiePluginPathPrefix is the root of a community plugin's sandboxed page,
// assets, and local service. These responses carry their own restrictive CSP.
const magpiePluginPathPrefix = "/_magpie/plugin/"

// magpiePluginFallbackCSP keeps a plugin response isolated when its upstream
// sent no policy of its own: a transport error, or a page or asset that omits
// the header. Without it the response would inherit nothing on this path — the
// handler drops the console's policy there so it cannot block a plugin's own
// hashed scripts — and a plugin page that forgot its policy would run with no
// restrictions at all, on the console's origin and with the console session.
const magpiePluginFallbackCSP = "sandbox allow-scripts; default-src 'none'; " +
	"style-src 'unsafe-inline'; frame-ancestors 'self'"

// magpieInlineScriptRE and magpieInlineStyleRE find the inline content of a
// plugin page. A plugin's bridge script is inline and its policy names it by
// hash, so rewriting the bytes of one invalidates that hash unless the policy
// is re-pointed at the rewritten content. A script with src has no inline
// content worth hashing; its (empty) body matches and is left alone.
var (
	magpieInlineScriptRE = regexp.MustCompile(`(?is)<script\b[^>]*>(.*?)</script\s*>`)
	magpieInlineStyleRE  = regexp.MustCompile(`(?is)<style\b[^>]*>(.*?)</style\s*>`)
)

// magpieFrameContentSecurityPolicy is the policy of the proxied magpie page.
// Unlike the console, it must be framable by the console, so it allows one
// ancestor: itself. The scripts come from the same origin through this
// proxy, so the rest of the console policy applies unchanged.
const magpieFrameContentSecurityPolicy = "default-src 'self'; script-src 'self'; " +
	"style-src 'self' 'unsafe-inline'; img-src 'self' data: blob:; font-src 'self' data:; " +
	"connect-src 'self'; frame-ancestors 'self'; base-uri 'self'; form-action 'self'"

// magpieWebSession is everything the proxy needs for one magpie page: where
// it is, the key it expects, the cookie name that key goes into, and a
// transport to reach it. The transport is kept because the page loads
// dozens of files, each of which would otherwise build a connection pool of
// its own.
type magpieWebSession struct {
	target    *url.URL
	key       string
	cookie    string
	transport http.RoundTripper
}

// magpieWebCache keeps the session of each configured magpie access point.
// An entry is reused while the stored address and key stay the same; any
// change makes the next request sign in again. At most one sign-in runs per
// access point: the requests arriving while it runs wait for its result
// instead of each signing in on their own.
type magpieWebCache struct {
	mu       sync.Mutex
	sessions map[int64]magpieWebSession
	pending  map[int64]*magpieWebPending
}

// magpieWebPending is a sign-in in progress for one access point. done is
// closed once session and err are set.
type magpieWebPending struct {
	done    chan struct{}
	session magpieWebSession
	err     error
}

func newMagpieWebCache() *magpieWebCache {
	return &magpieWebCache{
		sessions: map[int64]magpieWebSession{},
		pending:  map[int64]*magpieWebPending{},
	}
}

// delete drops the session of an instance, e.g. when it is updated or removed.
func (c *magpieWebCache) delete(id int64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if s, ok := c.sessions[id]; ok {
		closeIdleMagpieConns(s.transport)
	}
	delete(c.sessions, id)
}

// closeIdleMagpieConns releases the connections of a transport that no
// session uses any more, instead of leaving them to its idle timeout.
func closeIdleMagpieConns(transport http.RoundTripper) {
	if closer, ok := transport.(interface{ CloseIdleConnections() }); ok {
		closer.CloseIdleConnections()
	}
}

// adminMagpieWeb serves the management page of one magpie access point.
// The browser never learns the magpie key: the proxy adds it as the cookie
// the page expects, and the request is already authorised by the console
// session, so the page is reachable from the console and from nowhere else.
func (s *Server) adminMagpieWeb(w http.ResponseWriter, r *http.Request) {
	rest := strings.TrimPrefix(r.URL.Path, magpieWebPrefix)
	idText, _, _ := strings.Cut(rest, "/")
	id, ok := parseID(idText)
	if !ok {
		writeAdminError(w, http.StatusBadRequest, "invalid instance id")
		return
	}
	rec, err := s.findInstanceRecord(id)
	if err != nil {
		s.log.Error("find instance for magpie web", "request_id", requestID(r), "instance_id", id, "err", err)
		writeAdminError(w, http.StatusInternalServerError, "internal error")
		return
	}
	if rec == nil {
		writeAdminError(w, http.StatusNotFound, "instance not found")
		return
	}
	target, key, err := s.magpieWebTarget(r.Context(), rec)
	if err != nil {
		writeAdminError(w, http.StatusBadRequest, err.Error())
		return
	}
	ctx := r.Context()
	if rec.AllowPrivateUpstream {
		ctx = context.WithValue(ctx, instanceTestAllowPrivateKey{}, true)
	}
	session, err := s.magpieWebSessionFor(ctx, id, target, key)
	if err != nil {
		s.log.Warn("magpie web sign-in", "request_id", requestID(r), "instance", rec.Name, "err", err)
		writeAdminError(w, http.StatusBadGateway, "magpie 拒绝了管理页面 Key，或管理页面无法访问；请检查接入点里的地址与 MAGPIE_WEB_KEY")
		return
	}

	prefix := magpieWebPrefix + strconv.FormatInt(id, 10)
	// ingress.Normalize drops a trailing slash, so the frame document arrives
	// as the prefix itself; the page is served under prefix + "/".
	r.URL.Path = strings.TrimPrefix(r.URL.Path, prefix)
	if r.URL.Path == "" {
		r.URL.Path = "/"
	}
	// securityHeaders already marked this response "do not frame", which is
	// right for the console but wrong for the page the console frames. The
	// main frame gets the console's adapted policy. A community plugin has
	// its own stricter sandbox and script hashes: leave room for that policy
	// instead of combining it with the main frame's and blocking its scripts.
	// An error answer above keeps the strict policy.
	w.Header().Del("X-Frame-Options")
	if strings.HasPrefix(r.URL.Path, magpiePluginPathPrefix) {
		w.Header().Del("Content-Security-Policy")
	} else {
		w.Header().Set("Content-Security-Policy", magpieFrameContentSecurityPolicy)
	}
	// A plugin's policy names the sources of its scripts and service calls by
	// the origin it knows itself under. What the browser loads them from is
	// this console, so the proxy retargets those sources at the origin of
	// this request: the same host the frame document is served from.
	consoleOrigin := "http://" + r.Host
	if s.isHTTPS(r) {
		consoleOrigin = "https://" + r.Host
	}
	newMagpieWebProxy(s, session, prefix+"/", rec.AllowPrivateUpstream, consoleOrigin).ServeHTTP(w, r.WithContext(ctx))
}

// magpieWebTarget resolves the stored management page configuration of an
// instance into a proxy destination and the key magpie expects.
func (s *Server) magpieWebTarget(ctx context.Context, rec *store.InstanceRecord) (*url.URL, string, error) {
	// The page is only part of the magpie preset. Checking it here keeps a
	// record that no longer matches its preset (an import or an older row)
	// from forwarding the console with a stored key.
	if rec.Preset != "magpie" {
		return nil, "", errors.New("this access point is not on the magpie preset")
	}
	if rec.EncryptedMagpieWeb == "" {
		return nil, "", errors.New("this access point has no magpie management page configured")
	}
	web, err := s.decryptMagpieWeb(rec.EncryptedMagpieWeb)
	if err != nil {
		s.log.Error("decrypt magpie web", "request_id", requestIDFromContext(ctx), "instance", rec.Name, "err", err)
		return nil, "", errors.New("cannot read the magpie management page configuration")
	}
	if web.URL == "" || web.Key == "" {
		return nil, "", errors.New("this access point has no magpie management page configured")
	}
	target, err := url.Parse(web.URL)
	if err != nil || target.Host == "" || (target.Scheme != "http" && target.Scheme != "https") {
		return nil, "", errors.New("the magpie management page address is not an absolute http(s) URL")
	}
	return target, web.Key, nil
}

// magpieWebSessionFor returns the cached session of an access point, signing
// in again when the address or the key changed since it was made. The page
// loads dozens of files at once, and each would be a cache miss while the
// first sign-in is still running, so the requests of one access point share
// a single sign-in instead of sending one each.
func (s *Server) magpieWebSessionFor(ctx context.Context, id int64, target *url.URL, key string) (magpieWebSession, error) {
	for {
		// The cache lock is global to the access points, so neither the
		// sign-in request nor the wait for one may happen under it: one
		// slow or unreachable magpie would otherwise hold up the pages of
		// every other access point.
		s.magpieWeb.mu.Lock()
		cached, ok := s.magpieWeb.sessions[id]
		if ok && cached.key == key && cached.target.String() == target.String() {
			s.magpieWeb.mu.Unlock()
			return cached, nil
		}
		if pending, ok := s.magpieWeb.pending[id]; ok {
			s.magpieWeb.mu.Unlock()
			select {
			case <-pending.done:
			case <-ctx.Done():
				return magpieWebSession{}, fmt.Errorf("wait for magpie sign-in: %w", ctx.Err())
			}
			// The sign-in may have been for another address or key (the
			// access point changed meanwhile); look at the cache again
			// and sign in only if it still does not answer this request.
			continue
		}
		pending := &magpieWebPending{done: make(chan struct{})}
		s.magpieWeb.pending[id] = pending
		s.magpieWeb.mu.Unlock()

		pending.session, pending.err = s.magpieWebSignInInstance(ctx, id, target, key)
		close(pending.done)
		s.magpieWeb.mu.Lock()
		delete(s.magpieWeb.pending, id)
		s.magpieWeb.mu.Unlock()
		return pending.session, pending.err
	}
}

// magpieWebSignInInstance signs in to an access point and stores the
// resulting session as the one of its instance.
func (s *Server) magpieWebSignInInstance(ctx context.Context, id int64, target *url.URL, key string) (magpieWebSession, error) {
	// Every request waiting on this sign-in shares its result, so it must
	// not be cut short because the request that started it went away; the
	// timeout of the sign-in request bounds it instead.
	signInCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), magpieWebHandshakeTimeout)
	defer cancel()
	transport := s.connectivityTestClient().Transport
	cookie, err := magpieWebSignIn(signInCtx, transport, target, key)
	if err != nil {
		closeIdleMagpieConns(transport)
		return magpieWebSession{}, err
	}
	session := magpieWebSession{target: target, key: key, cookie: cookie, transport: transport}

	s.magpieWeb.mu.Lock()
	defer s.magpieWeb.mu.Unlock()
	// The pending marker makes this request the only writer for the
	// instance, so the entry found here is one this sign-in replaces: its
	// address or key no longer match, and nothing reaches its connections
	// any more. They are released now rather than at their idle timeout.
	if current, ok := s.magpieWeb.sessions[id]; ok && current.transport != transport {
		closeIdleMagpieConns(current.transport)
	}
	s.magpieWeb.sessions[id] = session
	return session, nil
}

// magpieWebSignIn learns the cookie name of a magpie page by making the one
// request the page's own sign-in link makes: the key in the query, which
// magpie trades for its cookie and a redirect. The transport is the
// connectivity-test one, so the private-address guard applies to this
// request exactly like to the proxied ones.
//
// A 401 means magpie does not know the key; it is reported as such so the
// console can tell the operator. An answer without a cookie falls back to
// the name magpie derives from its listening port, which is right whenever
// the configured address is the address magpie listens on.
func magpieWebSignIn(ctx context.Context, transport http.RoundTripper, target *url.URL, key string) (string, error) {
	signIn := *target
	signIn.Path = "/"
	signIn.RawQuery = "k=" + url.QueryEscape(key)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, signIn.String(), nil)
	if err != nil {
		return "", fmt.Errorf("build magpie sign-in request: %w", err)
	}
	client := &http.Client{
		Transport: transport,
		Timeout:   magpieWebHandshakeTimeout,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	resp, err := client.Do(req)
	if err != nil {
		return "", magpieSignInError(err, key)
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4<<10))
	if resp.StatusCode == http.StatusUnauthorized {
		return "", errors.New("magpie does not accept the configured key")
	}
	if cookies := resp.Cookies(); len(cookies) > 0 && cookies[0].Name != "" {
		return cookies[0].Name + "=" + key, nil
	}
	return magpieCookiePrefix + target.Port() + "=" + key, nil
}

// magpieSignInError makes a failed sign-in safe to log. net/http wraps a
// request failure in *url.Error, whose text is the full request URL, and this
// URL carries the key in its query. The wrapper is dropped and any remaining
// occurrence of the key is masked, so the credential never reaches a log.
func magpieSignInError(err error, key string) error {
	var urlErr *url.Error
	if errors.As(err, &urlErr) {
		err = urlErr.Err
	}
	message := err.Error()
	masked := message
	if key != "" {
		for _, secret := range []string{key, url.QueryEscape(key)} {
			masked = strings.ReplaceAll(masked, secret, "***")
		}
	}
	if masked != message {
		return fmt.Errorf("reach magpie sign-in: %s", masked)
	}
	return fmt.Errorf("reach magpie sign-in: %w", err)
}

// newMagpieWebProxy builds the reverse proxy in front of one magpie page.
//
// Every request the browser frame makes already carries the console
// session; what magpie wants instead is its own key in its own cookie, so
// the proxy swaps the cookies and presents the request as the page itself
// would: an Origin magpie trusts. The destination is reached through the
// connectivity-test transport, so the private-address guard and the
// per-instance proxy apply as for the API.
func newMagpieWebProxy(s *Server, session magpieWebSession, prefix string, allowPrivate bool, consoleOrigin string) *httputil.ReverseProxy {
	upstreamOrigin := session.target.Scheme + "://" + session.target.Host
	return &httputil.ReverseProxy{
		Transport:     session.transport,
		FlushInterval: -1, // the page polls and streams; do not hold answers back
		Rewrite: func(pr *httputil.ProxyRequest) {
			pr.SetURL(session.target)
			// The console session cookie must not leave the gateway, and
			// magpie must see the key it expects, in the cookie it reads.
			pr.Out.Header.Del("Cookie")
			pr.Out.Header.Del("Authorization")
			pr.Out.Header.Del("Referer")
			// magpie judges a write against its own page by Origin and
			// Sec-Fetch-Site. The frame is a same-origin document of the
			// console, so the browser marks the request same-origin, but
			// the Origin it sends names the console; present magpie's own.
			// A sandboxed plugin instead sends Origin: null, which its local
			// service explicitly requires; keep that opaque-origin marker.
			origin := pr.In.Header.Get("Origin")
			switch {
			case origin == "":
			case origin == "null" && strings.HasPrefix(pr.Out.URL.Path, magpiePluginPathPrefix):
				pr.Out.Header.Set("Origin", "null")
			default:
				pr.Out.Header.Set("Origin", session.target.Scheme+"://"+session.target.Host)
			}
			pr.Out.Header.Set("Cookie", session.cookie)
			// The proxy rewrites text answers, so it needs them uncompressed.
			// magpie gzips what the browser would take; asking for identity
			// keeps the bytes plain.
			pr.Out.Header.Set("Accept-Encoding", "identity")
			if allowPrivate {
				pr.Out = pr.Out.WithContext(context.WithValue(pr.Out.Context(), instanceTestAllowPrivateKey{}, true))
			}
		},
		ModifyResponse: func(resp *http.Response) error {
			return rewriteMagpieResponse(resp, prefix, consoleOrigin, upstreamOrigin, s.log)
		},
		ErrorHandler: func(w http.ResponseWriter, r *http.Request, err error) {
			s.log.Warn("magpie web proxy request", "request_id", requestID(r), "err", err)
			if strings.HasPrefix(r.URL.Path, magpiePluginPathPrefix) {
				w.Header().Set("Content-Security-Policy", magpiePluginFallbackCSP)
			}
			w.Header().Set("Content-Type", "text/plain; charset=utf-8")
			w.WriteHeader(http.StatusBadGateway)
			_, _ = io.WriteString(w, "magpie 管理页面无法访问")
		},
	}
}

// rewriteMagpieResponse adapts an answer of the magpie page to the path it is
// served under. The page refers to its own origin with root-relative paths,
// so each such reference is answered under the proxy prefix instead. Frame-
// breaking headers are dropped for the main page; sandboxed plugins retain
// their own CSP, with source paths moved under the same proxy prefix.
func rewriteMagpieResponse(resp *http.Response, prefix, consoleOrigin, upstreamOrigin string, log *slog.Logger) error {
	requestPath := ""
	if resp.Request != nil && resp.Request.URL != nil {
		requestPath = resp.Request.URL.Path
	}
	plugin := strings.HasPrefix(requestPath, magpiePluginPathPrefix)
	// The console frames this page, so the upstream's own frame-breaking
	// headers go. The main frame's policy is set by the handler. A plugin's
	// sandbox, script hashes, and source paths are essential to its security
	// and operation; preserve them and adapt only the proxied source paths.
	resp.Header.Del("X-Frame-Options")
	if !plugin {
		resp.Header.Del("Content-Security-Policy")
	}
	// No cookie of magpie's reaches the browser: the proxy holds the key,
	// and the console's own session is the only cookie on this origin.
	resp.Header.Del("Set-Cookie")
	// A redirect of the page names its own root, which the browser could
	// not reach; it is answered under the prefix instead.
	if loc := resp.Header.Get("Location"); loc != "" {
		if strings.HasPrefix(loc, "/") && !strings.HasPrefix(loc, "//") {
			resp.Header.Set("Location", prefix+strings.TrimPrefix(loc, "/"))
		} else {
			resp.Header.Del("Location")
		}
	}
	ct := resp.Header.Get("Content-Type")
	// A body this proxy cannot see is a body it must not adapt. A 304 carries
	// no body; a partial answer holds a fragment of the page; and an answer
	// that arrived encoded despite the identity request cannot be made sense
	// of here. Rewriting any of them would produce a policy for bytes the
	// browser never executes. Any other answer, an error page included, is a
	// complete page whose root-relative references move under the prefix.
	rewritable := resp.StatusCode != http.StatusNotModified &&
		isRewritableMagpieContent(ct, requestPath) &&
		resp.Header.Get("Content-Range") == ""
	// An answer that arrived encoded despite the identity request keeps bytes
	// this proxy cannot read. Touching them would corrupt the response, and a
	// policy adapted to unseen bytes would describe a page the browser never
	// executes, so such an answer passes through whole. `identity` names no
	// encoding, so an upstream that echoes it back is still readable.
	contentEncoding := strings.TrimSpace(resp.Header.Get("Content-Encoding"))
	undecodable := contentEncoding != "" && !strings.EqualFold(contentEncoding, "identity") && !resp.Uncompressed
	if undecodable {
		rewritable = false
	}
	// A plugin page this proxy cannot adapt keeps its upstream policy, whose
	// sources still name the upstream host, so it is likely to fail in the
	// browser. That is the safer failure, but it is silent: log it so the
	// degraded state shows up in the console's logs rather than as a plugin
	// that merely stopped working.
	if plugin && !rewritable && resp.StatusCode != http.StatusNotModified &&
		isRewritableMagpieContent(ct, requestPath) && log != nil {
		requestID := ""
		if resp.Request != nil {
			requestID = requestIDFromContext(resp.Request.Context())
		}
		log.Warn("magpie plugin page served without rewriting",
			"request_id", requestID,
			"path", requestPath,
			"status", resp.StatusCode,
			"content_encoding", resp.Header.Get("Content-Encoding"),
			"content_range", resp.Header.Get("Content-Range"))
	}
	// The policy of a plugin response is rewritten after its body: a hash it
	// names covers the bytes the browser receives, and rewriting an inline
	// script changes those bytes.
	var hashUpdates map[string]string
	if rewritable {
		body, err := io.ReadAll(io.LimitReader(resp.Body, magpieMaxRewriteBody+1))
		resp.Body.Close()
		if err != nil {
			return fmt.Errorf("read magpie response: %w", err)
		}
		if len(body) > magpieMaxRewriteBody {
			return errors.New("magpie response exceeds the rewrite limit")
		}
		var rewritten []byte
		if plugin && strings.HasPrefix(ct, "text/html") {
			rewritten, hashUpdates = rewriteMagpiePluginHTML(body, prefix)
		} else {
			rewritten = rewriteMagpieBody(body, prefix)
		}
		resp.Body = io.NopCloser(bytes.NewReader(rewritten))
		resp.ContentLength = int64(len(rewritten))
		resp.Header.Del("Content-Length")
		resp.Header.Del("Content-Encoding")
	}
	if plugin {
		switch {
		case resp.StatusCode == http.StatusNotModified:
			// A 304 updates the cached response headers: whatever it carries
			// replaces the cached value of that header. The upstream policy it
			// sends names the hashes of its original bytes, while the cached
			// body and policy are the rewritten ones, so forwarding it would
			// make the browser drop the hashes that match what it executes.
			// Dropping it leaves the adapted, cached policy in force.
			//
			// This holds because body and policy always come from the same 200:
			// the body rewrite injects only origin-relative prefix paths, so it
			// does not depend on the Host, and the console origin appears only
			// in the policy, in a cache partitioned by origin. A strong ETag is
			// therefore never reused across origins, and the cached body and
			// policy always agree.
			//
			// The cost is that an upstream that changes only its policy (say,
			// tightening connect-src) keeps the cached one until its body
			// changes or the cache expires: the proxy keeps no state to compare
			// against. That is accepted — a plugin update normally changes its
			// body too — but do not "fix" it by forwarding the 304 policy:
			// that brings back the hash mismatch above.
			resp.Header.Del("Content-Security-Policy")
			resp.Header.Del("Content-Security-Policy-Report-Only")
		case resp.Header.Get("Content-Range") == "" && !undecodable:
			// Hash replacement happens only for the blocks the body rewrite
			// actually changed (hashUpdates stays empty otherwise), so a
			// policy can never name a hash for content the browser did not
			// receive. This covers any complete page, error pages included.
			// A HEAD answer comes through here with no body to hash: only its
			// sources move, and a HEAD is not a cache entry for the GET that
			// follows.
			rewriteMagpiePluginPolicies(resp.Header, prefix, consoleOrigin, upstreamOrigin, hashUpdates, true)
		}
	}
	return nil
}

// rewriteMagpiePluginPolicies keeps every upstream policy, including the
// multiple policies a plugin's local service may send. What it adapts:
//
//   - Source paths the proxy serves move under the proxy prefix, and their
//     origin becomes the console's: the browser now loads them from there,
//     so a host-source naming magpie would never match.
//   - A hash of an inline script or style the body rewrite changed is
//     replaced by the hash of the rewritten content; unchanged hashes and
//     nonces are left alone. Sandbox flags and network restrictions are
//     untouched.
//
// A plugin response that carries no policy at all gets the fallback sandbox;
// without it the console origin would receive a page with no policy, now that
// the console's own policy is not applied on this path. Its caller keeps this
// to a full answer: a not-modified or partial one carries no body to protect,
// and its caller deals with the cached policy instead.
func rewriteMagpiePluginPolicies(header http.Header, prefix, consoleOrigin, upstreamOrigin string, hashUpdates map[string]string, allowFallback bool) {
	policies := header.Values("Content-Security-Policy")
	header.Del("Content-Security-Policy")
	if len(policies) == 0 {
		if allowFallback {
			header.Set("Content-Security-Policy", magpiePluginFallbackCSP)
		}
		return
	}
	for _, policy := range policies {
		header.Add("Content-Security-Policy", rewriteMagpiePluginPolicy(policy, prefix, consoleOrigin, upstreamOrigin, hashUpdates))
	}
}

// rewriteMagpiePluginPolicy rewrites the source expressions of one policy,
// leaving its directives and their order as they were.
func rewriteMagpiePluginPolicy(policy, prefix, consoleOrigin, upstreamOrigin string, hashUpdates map[string]string) string {
	directives := strings.Split(policy, ";")
	for i, directive := range directives {
		fields := strings.Fields(directive)
		if len(fields) == 0 {
			continue
		}
		for j := 1; j < len(fields); j++ {
			fields[j] = rewriteMagpiePluginSource(fields[0], fields[j], prefix, consoleOrigin, upstreamOrigin)
			fields[j] = rewriteMagpieHash(fields[j], hashUpdates)
		}
		directives[i] = strings.Join(fields, " ")
	}
	// The proxy drops the upstream's X-Frame-Options, so a policy without
	// frame-ancestors would leave the plugin page embeddable by any site: the
	// same value the fallback policy uses keeps what the upstream header said.
	// The directive is added, never replaced: an upstream that refuses to be
	// framed ('none' or a host list) keeps its decision.
	if !magpiePolicyHasDirective(directives, "frame-ancestors") {
		directives = append(directives, "frame-ancestors 'self'")
	}
	return strings.Join(directives, "; ")
}

// magpiePolicyHasDirective reports whether any directive names name. The CSP
// gives directives no order, so presence is all that matters.
func magpiePolicyHasDirective(directives []string, name string) bool {
	for _, directive := range directives {
		if fields := strings.Fields(directive); len(fields) > 0 && strings.EqualFold(fields[0], name) {
			return true
		}
	}
	return false
}

// rewriteMagpiePluginSource retargets one source expression of directive at
// the console. The paths the proxy serves (/api/, /icons/, /_magpie/, ...) are
// the ones it rewrites in the body too, so a policy naming one of them
// describes a resource the browser will ask the console for.
func rewriteMagpiePluginSource(directive, source, prefix, consoleOrigin, upstreamOrigin string) string {
	host, path := splitMagpieSource(source)
	// frame-ancestors names the document that may embed the page. What is
	// matched is that document's origin, not a path the proxied page is served
	// under: adding the prefix there would stop the console page itself, which
	// sits outside the prefix, from framing the plugin.
	frameAncestors := strings.EqualFold(directive, "frame-ancestors")
	if path == "" {
		// A bare origin names a whole site. If it is magpie itself, the
		// browser now reaches that site through the proxy prefix, so the
		// source names the prefix and not the whole console: a console-wide
		// source would let a plugin with the console's session read
		// /admin/api/*. Anything else (a keyword, a scheme, a hash, another
		// host) is left alone.
		if host == "" || !isMagpieUpstreamHost(host, upstreamOrigin) {
			return source
		}
		console := magpieConsoleOrigin(source, consoleOrigin)
		if console == "" {
			return source
		}
		if frameAncestors {
			return console
		}
		return console + prefix
	}
	if !isMagpieServedPath(path) {
		return source
	}
	// /_magpie/ is magpie's own namespace: whatever host the upstream policy
	// names it under, the browser loads it from the console. A path-only
	// source is relative to the document, which is now the console. The other
	// roots are ordinary paths, so a policy naming them on another host (an
	// API a plugin calls) keeps its host and is left alone.
	if !strings.HasPrefix(path, magpiePluginPathPrefix) && host != "" && !isMagpieUpstreamHost(host, upstreamOrigin) {
		return source
	}
	console := magpieConsoleOrigin(source, consoleOrigin)
	if console == "" {
		return source
	}
	if frameAncestors {
		return console
	}
	return console + prefix + path[1:]
}

// magpieConsoleOrigin maps the scheme of a source expression onto the console
// that will serve it. A websocket source keeps a websocket scheme — CSP only
// matches ws sources against ws and wss — chosen by whether the console itself
// is served over TLS, because that is the scheme the proxied connection uses.
func magpieConsoleOrigin(source, consoleOrigin string) string {
	if consoleOrigin == "" {
		return ""
	}
	scheme, rest, ok := strings.Cut(consoleOrigin, "://")
	if !ok {
		return consoleOrigin
	}
	if i := strings.Index(source, "://"); i > 0 {
		switch strings.ToLower(source[:i]) {
		case "ws", "wss":
			if scheme == "https" {
				return "wss://" + rest
			}
			return "ws://" + rest
		}
	}
	return consoleOrigin
}

// splitMagpieSource splits a source expression into the host part in front of
// its path (empty for a path-only source such as /api/x) and the path.
func splitMagpieSource(source string) (host, path string) {
	rest := source
	prefix := ""
	if strings.HasPrefix(rest, "//") {
		prefix, rest = "//", rest[2:]
	} else if i := strings.Index(rest, "://"); i > 0 {
		prefix, rest = rest[:i+3], rest[i+3:]
	}
	j := strings.IndexByte(rest, '/')
	if j < 0 {
		// A bare host, scheme, keyword or hash: nothing to retarget.
		return source, ""
	}
	return prefix + rest[:j], rest[j:]
}

// isMagpieServedPath reports whether a policy path names something the proxy
// answers below its prefix.
func isMagpieServedPath(path string) bool {
	for _, p := range magpieRootPrefixes {
		if strings.HasPrefix(path, p) {
			return true
		}
	}
	return false
}

// isMagpieUpstreamHost reports whether a source host names the magpie the
// request was proxied to, with or without a scheme.
func isMagpieUpstreamHost(host, upstreamOrigin string) bool {
	if host == "" {
		return false
	}
	return normalizeMagpieHost(host) == normalizeMagpieHost(upstreamOrigin)
}

// normalizeMagpieHost lowercases a source host and drops a port that is the
// default for its scheme, so `https://magpie`, `https://MAGPIE:443` and
// `//magpie` all name the same origin. Without it a policy that spells the
// default port would miss the comparison and keep a host the browser can no
// longer reach once the page is served from the console.
func normalizeMagpieHost(source string) string {
	scheme := ""
	host := strings.TrimPrefix(source, "//")
	if before, after, ok := strings.Cut(source, "://"); ok {
		scheme, host = strings.ToLower(before), after
	}
	host = strings.ToLower(host)
	name, port, err := net.SplitHostPort(host)
	if err != nil {
		return host
	}
	switch {
	case (port == "80" && (scheme == "" || scheme == "http" || scheme == "ws")) ||
		(port == "443" && (scheme == "" || scheme == "https" || scheme == "wss")):
		return name
	}
	return host
}

// rewriteMagpieHash replaces a source expression that names the hash of an
// inline script or style the body rewrite changed. The quotes are kept: a
// policy may spell its hashes either way.
func rewriteMagpieHash(source string, hashUpdates map[string]string) string {
	if len(hashUpdates) == 0 {
		return source
	}
	quote := ""
	body := source
	if len(body) >= 2 && (body[0] == '\'' || body[0] == '"') && body[len(body)-1] == body[0] {
		quote, body = body[:1], body[1:len(body)-1]
	}
	updated, ok := hashUpdates[body]
	if !ok {
		return source
	}
	return quote + updated + quote
}

// rewriteMagpiePluginHTML rewrites a plugin page like any other page, and
// reports how the inline scripts and styles it changed correspond to their
// originals. A plugin policy names its bridge script by hash; the bytes the
// browser checks are the rewritten ones, so the hash has to follow them or
// the browser refuses to run the script under a policy without
// 'unsafe-inline'.
func rewriteMagpiePluginHTML(body []byte, prefix string) ([]byte, map[string]string) {
	var hashUpdates map[string]string
	for _, re := range []*regexp.Regexp{magpieInlineScriptRE, magpieInlineStyleRE} {
		for _, m := range re.FindAllSubmatch(body, -1) {
			content := m[1]
			rewritten := rewriteMagpieBody(content, prefix)
			if bytes.Equal(content, rewritten) {
				continue
			}
			if hashUpdates == nil {
				hashUpdates = map[string]string{}
			}
			addMagpieHashUpdates(hashUpdates, content, rewritten)
		}
	}
	// The whole-body pass produces the same bytes inside those elements as
	// the content rewrite above: the replacements are local byte sequences
	// that never span an element boundary.
	return rewriteMagpieBody(body, prefix), hashUpdates
}

// addMagpieHashUpdates records the hash a rewritten element now matches, for
// every algorithm a policy may name. CSP allows base64 with or without its
// padding, so both spellings become keys.
func addMagpieHashUpdates(hashUpdates map[string]string, original, rewritten []byte) {
	sum256Old, sum256New := sha256.Sum256(original), sha256.Sum256(rewritten)
	sum384Old, sum384New := sha512.Sum384(original), sha512.Sum384(rewritten)
	sum512Old, sum512New := sha512.Sum512(original), sha512.Sum512(rewritten)
	pairs := [][2]string{
		{"sha256-" + base64.StdEncoding.EncodeToString(sum256Old[:]), "sha256-" + base64.StdEncoding.EncodeToString(sum256New[:])},
		{"sha384-" + base64.StdEncoding.EncodeToString(sum384Old[:]), "sha384-" + base64.StdEncoding.EncodeToString(sum384New[:])},
		{"sha512-" + base64.StdEncoding.EncodeToString(sum512Old[:]), "sha512-" + base64.StdEncoding.EncodeToString(sum512New[:])},
	}
	for _, pair := range pairs {
		hashUpdates[pair[0]] = pair[1]
		hashUpdates[strings.TrimRight(pair[0], "=")] = strings.TrimRight(pair[1], "=")
	}
}

func isRewritableMagpieContent(ct, requestPath string) bool {
	if strings.HasPrefix(ct, "text/html") || strings.Contains(ct, "javascript") {
		return true
	}
	// Plugin pages and panels put their iframe and icon URLs in JSON. Limit
	// JSON rewriting to those indexes: rewriting every JSON string could
	// corrupt logs or other user data that merely resembles a root path.
	return strings.HasPrefix(ct, "application/json") &&
		(requestPath == "/api/plugin-pages" || requestPath == "/api/plugin-panels")
}

// rewriteMagpieBody points the root-relative references of the page at the
// proxy prefix. The page is served from prefix, so a path such as /api/x
// becomes /admin/magpie/{id}/api/x. The references appear as quoted string
// literals in the page's scripts and as attribute values in its markup; both
// are a quote followed by the path, so one pass over each prefix covers them.
// A relative reference such as "app.css" already resolves against the
// prefix, so it is left alone.
func rewriteMagpieBody(body []byte, prefix string) []byte {
	out := body
	for _, p := range magpieRootPrefixes {
		for _, q := range []string{"\"", "'", "`"} {
			out = bytes.ReplaceAll(out, []byte(q+p), []byte(q+prefix+p[1:]))
		}
	}
	return out
}
