package server

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/pw/llmgw/internal/config"
	"github.com/pw/llmgw/internal/store"
)

// magpieWebPageServer stands in for the management page of a magpie gateway.
// Like the real one it trades the key in a sign-in link for a cookie whose
// name carries the port magpie listens on (3430 here, deliberately not the
// random port the test server listens on), answers only requests carrying
// that cookie, and returns the root-relative references the real page uses.
func magpieWebPageServer(t *testing.T, calls *atomic.Int64, key string) *httptest.Server {
	t.Helper()
	return magpieWebPageServerWithSignIn(t, calls, key, nil)
}

// magpieWebPageServerWithSignIn is magpieWebPageServer with a hook that runs
// on every sign-in, before it is answered; a test uses it to hold the
// sign-in back and to count the sign-ins.
func magpieWebPageServerWithSignIn(t *testing.T, calls *atomic.Int64, key string, onSignIn func()) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if calls != nil {
			calls.Add(1)
		}
		if k := r.URL.Query().Get("k"); k != "" {
			if onSignIn != nil {
				onSignIn()
			}
			if k != key {
				http.Error(w, "wrong key", http.StatusUnauthorized)
				return
			}
			http.SetCookie(w, &http.Cookie{Name: "magpie_web_3430", Value: key, Path: "/", HttpOnly: true})
			http.Redirect(w, r, "/", http.StatusSeeOther)
			return
		}
		c, err := r.Cookie("magpie_web_3430")
		if err != nil || c.Value != key {
			http.Error(w, "no cookie", http.StatusUnauthorized)
			return
		}
		switch r.URL.Path {
		case "/":
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			w.Header().Set("X-Frame-Options", "SAMEORIGIN")
			w.Header().Set("Content-Security-Policy", "frame-ancestors 'self'")
			_, _ = io.WriteString(w, `<!doctype html><html><head><link rel="manifest" href="/manifest.json">
				<script src="boot.js"></script><link rel="stylesheet" href="app.css"></head>
				<body><img src="/icons/icon-512.png"><a href="/a/ref/">artifact</a></body></html>`)
		case "/app.js":
			w.Header().Set("Content-Type", "application/javascript")
			_, _ = io.WriteString(w, `const api = (p) => fetch("/api/" + p); const m = "/manifest.json"; fetch('/api/state');`)
		case "/api/state":
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"ok":true}`)
		case "/api/plugin-pages":
			w.Header().Set("Content-Type", "application/json; charset=utf-8")
			_, _ = io.WriteString(w, `[{"url":"/_magpie/plugin/token/index.html","icon":"/_magpie/plugin/token/icon.svg","service":"_magpie/service/"}]`)
		case "/_magpie/plugin/token/index.html":
			// The bridge script names a plugin path, so rewriting the page
			// changes the bytes its policy hashes; the fixture spells that
			// hash exactly as a real policy would.
			bridge := `globalThis.__pluginBridge = true; fetch("/_magpie/plugin/token/info");`
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			w.Header().Set("Content-Security-Policy", "sandbox allow-scripts; default-src 'none'; "+
				"script-src https://llmgw.example.com/_magpie/plugin/token/ "+cspSHA256(bridge)+"; "+
				"style-src 'unsafe-inline'; connect-src 'none'; frame-ancestors 'self'")
			_, _ = io.WriteString(w, `<html><body><script>`+bridge+`</script></body></html>`)
		case "/_magpie/plugin/token/plain.html":
			// A plugin page that omits a policy of its own: the proxy has to
			// supply the sandbox instead of leaving the console origin a page
			// it no longer covers with its own policy.
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			_, _ = io.WriteString(w, `<html><body>plain</body></html>`)
		case "/manifest.json":
			w.Header().Set("Content-Type", "application/manifest+json")
			_, _ = io.WriteString(w, `{"start_url":"./"}`)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

// cspSHA256 spells the CSP hash of the content of an inline script or style,
// the way an upstream policy names the bridge script it allows.
func cspSHA256(content string) string {
	sum := sha256.Sum256([]byte(content))
	return "'sha256-" + base64.StdEncoding.EncodeToString(sum[:]) + "'"
}

// magpieTestWebKey returns the key of the stand-in management page. Set
// TEST_MAGPIE_WEB_KEY to use a real one; without it a placeholder is
// generated from the test helper, so the repository holds no credential
// literal.
func magpieTestWebKey() string {
	return testAPIKey("TEST_MAGPIE_WEB_KEY", "magpie-web")
}

// createMagpieWebInstance creates a magpie access point with a configured
// management page and returns its id.
func createMagpieWebInstance(t *testing.T, gwURL, name, apiURL, webURL, webKey string) int64 {
	t.Helper()
	body := fmt.Sprintf(`{"name":%q,"preset":"magpie","api_key":%q,
		"allow_private_upstream":true,
		"endpoints":[{"protocol":"openai","base_url":%q}],
		"models":["auto/glm-5.3-flash"],
		"magpie_web":{"url":%q,"key":%q}}`, name, magpieTestAPIKey(), apiURL, webURL, webKey)
	resp := adminRequest(t, http.MethodPost, gwURL+"/admin/api/instances", body)
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("create = %d %s", resp.StatusCode, raw)
	}
	var view struct {
		ID        int64 `json:"id"`
		MagpieWeb *struct {
			URL     string `json:"url"`
			KeyHint string `json:"key_hint"`
		} `json:"magpie_web"`
	}
	if err := json.Unmarshal(raw, &view); err != nil {
		t.Fatal(err)
	}
	if view.MagpieWeb == nil || view.MagpieWeb.URL != webURL {
		t.Fatalf("magpie_web view = %+v, want url %q", view.MagpieWeb, webURL)
	}
	if strings.Contains(string(raw), webKey) {
		t.Fatalf("create response echoes the magpie web key: %s", raw)
	}
	if !strings.HasPrefix(view.MagpieWeb.KeyHint, "****") {
		t.Fatalf("key hint = %q, want a masked hint", view.MagpieWeb.KeyHint)
	}
	return view.ID
}

func TestAdminMagpieWebProxiesPageWithKey(t *testing.T) {
	var calls atomic.Int64
	webKey := magpieTestWebKey()
	page := magpieWebPageServer(t, &calls, webKey)
	gw, _, _ := setup(t, nil, func(w http.ResponseWriter, r *http.Request) {}, []string{"k"})
	id := createMagpieWebInstance(t, gw.URL, "magpie", page.URL+"/v1", page.URL, webKey)

	resp := adminRequest(t, http.MethodGet, fmt.Sprintf("%s/admin/magpie/%d/", gw.URL, id), "")
	defer resp.Body.Close()
	body := readAll(t, resp)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("page = %d %s", resp.StatusCode, body)
	}
	if calls.Load() == 0 {
		t.Fatal("the page was never asked; the proxy did not reach magpie")
	}
	// The frame document must be framable by the console, and the upstream's
	// own restrictions must not survive.
	if got := resp.Header.Get("X-Frame-Options"); got != "" {
		t.Fatalf("X-Frame-Options = %q, want none", got)
	}
	if got := resp.Header.Get("Content-Security-Policy"); !strings.Contains(got, "frame-ancestors 'self'") {
		t.Fatalf("CSP = %q, want frame-ancestors 'self'", got)
	}
	for _, want := range []string{
		`href="/admin/magpie/` + fmt.Sprint(id) + `/manifest.json"`,
		`src="/admin/magpie/` + fmt.Sprint(id) + `/icons/icon-512.png"`,
		`href="/admin/magpie/` + fmt.Sprint(id) + `/a/ref/"`,
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("page lacks %s:\n%s", want, body)
		}
	}
	// Relative references resolve against the prefix on their own and must
	// stay relative, or the browser would ask the console for them at root.
	if !strings.Contains(body, `src="boot.js"`) || strings.Contains(body, `"/boot.js"`) {
		t.Fatalf("relative script reference was rewritten:\n%s", body)
	}
}

func TestAdminMagpieWebRewritesScripts(t *testing.T) {
	webKey := magpieTestWebKey()
	page := magpieWebPageServer(t, nil, webKey)
	gw, _, _ := setup(t, nil, func(w http.ResponseWriter, r *http.Request) {}, []string{"k"})
	id := createMagpieWebInstance(t, gw.URL, "magpie", page.URL+"/v1", page.URL, webKey)

	resp := adminRequest(t, http.MethodGet, fmt.Sprintf("%s/admin/magpie/%d/app.js", gw.URL, id), "")
	defer resp.Body.Close()
	body := readAll(t, resp)
	prefix := fmt.Sprintf("/admin/magpie/%d/", id)
	for _, want := range []string{`fetch("` + prefix + `api/"`, `"` + prefix + `manifest.json"`, `fetch('` + prefix + `api/state')`} {
		if !strings.Contains(body, want) {
			t.Fatalf("script lacks %s:\n%s", want, body)
		}
	}
}

// TestAdminMagpieWebRewritesPluginPagesAndPreservesSandbox checks a proxied
// plugin page end to end: the bridge script's root paths move under the proxy
// prefix, the upstream sandbox survives, and the policy names the rewritten
// script's hash and the console origin instead of the upstream host.
func TestAdminMagpieWebRewritesPluginPagesAndPreservesSandbox(t *testing.T) {
	webKey := magpieTestWebKey()
	page := magpieWebPageServer(t, nil, webKey)
	gw, _, _ := setup(t, nil, func(w http.ResponseWriter, r *http.Request) {}, []string{"k"})
	id := createMagpieWebInstance(t, gw.URL, "magpie", page.URL+"/v1", page.URL, webKey)
	prefix := fmt.Sprintf("/admin/magpie/%d/", id)

	resp := adminRequest(t, http.MethodGet, fmt.Sprintf("%s%sapi/plugin-pages", gw.URL, prefix), "")
	defer resp.Body.Close()
	body := readAll(t, resp)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("plugin index = %d %s", resp.StatusCode, body)
	}
	for _, want := range []string{
		`"url":"` + prefix + `_magpie/plugin/token/index.html"`,
		`"icon":"` + prefix + `_magpie/plugin/token/icon.svg"`,
		`"service":"_magpie/service/"`,
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("plugin index lacks %s:\n%s", want, body)
		}
	}

	resp = adminRequest(t, http.MethodGet, fmt.Sprintf("%s%s_magpie/plugin/token/index.html", gw.URL, prefix), "")
	defer resp.Body.Close()
	body = readAll(t, resp)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("plugin page = %d %s", resp.StatusCode, body)
	}
	// The bridge script names a plugin path; the browser checks the rewritten
	// bytes against the policy, so the fixture's hash has to follow them.
	rewrittenBridge := `globalThis.__pluginBridge = true; fetch("` + prefix + `_magpie/plugin/token/info");`
	if !strings.Contains(body, rewrittenBridge) {
		t.Fatalf("plugin bridge script was not rewritten:\n%s", body)
	}
	csp := resp.Header.Get("Content-Security-Policy")
	for _, want := range []string{
		"sandbox allow-scripts",
		"default-src 'none'",
		// The upstream names its own host; the browser loads the source from
		// the console, so the policy has to name that origin instead.
		gw.URL + prefix + "_magpie/plugin/token/",
		cspSHA256(rewrittenBridge),
		"connect-src 'none'",
		"frame-ancestors 'self'",
	} {
		if !strings.Contains(csp, want) {
			t.Fatalf("plugin CSP lacks %q: %s", want, csp)
		}
	}
	if strings.Contains(csp, "llmgw.example.com") {
		t.Fatalf("plugin CSP kept the upstream host: %s", csp)
	}
}

// TestAdminMagpieWebPluginWithoutPolicyGetsFallback checks that a plugin
// response which carries no policy of its own is served with the sandbox
// fallback: on this path the console's own policy is deliberately not applied,
// so nothing else would keep the plugin page from running unrestricted on the
// console's origin with the console session.
func TestAdminMagpieWebPluginWithoutPolicyGetsFallback(t *testing.T) {
	webKey := magpieTestWebKey()
	page := magpieWebPageServer(t, nil, webKey)
	gw, _, _ := setup(t, nil, func(w http.ResponseWriter, r *http.Request) {}, []string{"k"})
	id := createMagpieWebInstance(t, gw.URL, "magpie", page.URL+"/v1", page.URL, webKey)
	prefix := fmt.Sprintf("/admin/magpie/%d/", id)

	resp := adminRequest(t, http.MethodGet, fmt.Sprintf("%s%s_magpie/plugin/token/plain.html", gw.URL, prefix), "")
	defer resp.Body.Close()
	body := readAll(t, resp)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("plugin page = %d %s", resp.StatusCode, body)
	}
	if got := resp.Header.Get("Content-Security-Policy"); got != magpiePluginFallbackCSP {
		t.Fatalf("plugin CSP without an upstream policy = %q, want the sandbox fallback", got)
	}
}

// TestRewriteMagpieResponseReframesPluginPage checks the framing side: the
// console embeds a plugin page in an iframe, so the upstream's own
// frame-breaking header goes and a frame-ancestors naming the upstream host
// follows the source retarget to the console.
func TestRewriteMagpieResponseReframesPluginPage(t *testing.T) {
	const prefix = "/admin/magpie/7/"
	const body = `<html><body>plugin</body></html>`
	resp := &http.Response{
		StatusCode: http.StatusOK,
		Header: http.Header{
			"Content-Type":            {"text/html"},
			"X-Frame-Options":         {"DENY"},
			"Content-Security-Policy": {"sandbox allow-scripts; frame-ancestors https://magpie:3430 'self'"},
		},
		Body:    io.NopCloser(strings.NewReader(body)),
		Request: &http.Request{URL: &url.URL{Path: "/_magpie/plugin/token/index.html"}},
	}
	if err := rewriteMagpieResponse(resp, prefix, "https://console.example.com", "http://magpie:3430", slog.New(slog.DiscardHandler)); err != nil {
		t.Fatalf("rewrite: %v", err)
	}
	if got := resp.Header.Get("X-Frame-Options"); got != "" {
		t.Fatalf("plugin response kept X-Frame-Options %q; the console could not frame it", got)
	}
	csp := resp.Header.Get("Content-Security-Policy")
	for _, want := range []string{"sandbox allow-scripts", "frame-ancestors https://console.example.com 'self'"} {
		if !strings.Contains(csp, want) {
			t.Fatalf("plugin CSP lacks %q: %s", want, csp)
		}
	}
	if strings.Contains(csp, "https://magpie") {
		t.Fatalf("frame-ancestors still names the upstream: %s", csp)
	}
}

// TestRewriteMagpieResponseDropsPolicyOfNotModifiedPluginAnswer pins the 304
// path: the browser merges a 304's headers over its cached copy, so the
// upstream policy it carries would replace the adapted one the cache holds and
// make the rewritten body fail its own hashes. The proxy drops it instead.
func TestRewriteMagpieResponseDropsPolicyOfNotModifiedPluginAnswer(t *testing.T) {
	const prefix = "/admin/magpie/7/"
	resp := &http.Response{
		StatusCode: http.StatusNotModified,
		Header: http.Header{
			"Content-Security-Policy":             {"script-src " + cspSHA256(`fetch("/api/state");`)},
			"Content-Security-Policy-Report-Only": {"script-src 'none'"},
		},
		Body:    io.NopCloser(strings.NewReader("")),
		Request: &http.Request{URL: &url.URL{Path: "/_magpie/plugin/token/index.html"}},
	}
	if err := rewriteMagpieResponse(resp, prefix, "https://console.example.com", "http://magpie:3430", slog.New(slog.DiscardHandler)); err != nil {
		t.Fatalf("rewrite: %v", err)
	}
	if got := resp.Header.Get("Content-Security-Policy"); got != "" {
		t.Fatalf("304 kept an upstream CSP that would replace the cached adapted one: %q", got)
	}
	if got := resp.Header.Get("Content-Security-Policy-Report-Only"); got != "" {
		t.Fatalf("304 kept an upstream report-only CSP: %q", got)
	}
}

// TestRewriteMagpieResponsePassesThroughPartialAnswer checks that a 206 is not
// treated as a whole page: rewriting a fragment would hand the browser bytes
// that differ from what its policy hashes describe.
func TestRewriteMagpieResponsePassesThroughPartialAnswer(t *testing.T) {
	const prefix = "/admin/magpie/7/"
	const fragment = `<html><body><script>fetch("/api/state");</script></body>`
	policy := "sandbox allow-scripts; script-src " + cspSHA256(`fetch("/api/state");`)
	resp := &http.Response{
		StatusCode: http.StatusPartialContent,
		Header: http.Header{
			"Content-Type":            {"text/html"},
			"Content-Range":           {"bytes 0-99/1000"},
			"Content-Security-Policy": {policy},
		},
		Body:    io.NopCloser(strings.NewReader(fragment)),
		Request: &http.Request{URL: &url.URL{Path: "/_magpie/plugin/token/index.html"}},
	}
	if err := rewriteMagpieResponse(resp, prefix, "https://console.example.com", "http://magpie:3430", slog.New(slog.DiscardHandler)); err != nil {
		t.Fatalf("rewrite: %v", err)
	}
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read rewritten body: %v", err)
	}
	if string(body) != fragment {
		t.Fatalf("partial body was rewritten:\n%s", body)
	}
	if got := resp.Header.Get("Content-Security-Policy"); got != policy {
		t.Fatalf("partial answer's policy was rewritten: %q", got)
	}
}

// TestRewriteMagpieResponsePassesThroughEncodedAnswer checks the branch for an
// upstream that ignores the identity request: the proxy cannot read the bytes,
// so it must not rewrite them, and must leave the policy alone as well.
func TestRewriteMagpieResponsePassesThroughEncodedAnswer(t *testing.T) {
	const prefix = "/admin/magpie/7/"
	const gzipped = "\x1f\x8b\x08\x00not-really-gzip"
	policy := "sandbox allow-scripts; script-src https://magpie:3430/api/"
	resp := &http.Response{
		StatusCode: http.StatusOK,
		Header: http.Header{
			"Content-Type":            {"text/html"},
			"Content-Encoding":        {"gzip"},
			"Content-Security-Policy": {policy},
		},
		Body:    io.NopCloser(strings.NewReader(gzipped)),
		Request: &http.Request{URL: &url.URL{Path: "/_magpie/plugin/token/index.html"}},
	}
	if err := rewriteMagpieResponse(resp, prefix, "https://console.example.com", "http://magpie:3430", slog.New(slog.DiscardHandler)); err != nil {
		t.Fatalf("rewrite: %v", err)
	}
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read rewritten body: %v", err)
	}
	if string(body) != gzipped {
		t.Fatalf("encoded body was rewritten")
	}
	if got := resp.Header.Get("Content-Security-Policy"); got != policy {
		t.Fatalf("encoded answer's policy was rewritten: %q", got)
	}
}

// TestRewriteMagpieResponseTreatsIdentityAsReadable checks that an upstream
// which echoes Content-Encoding: identity is not mistaken for an encoded
// answer: identity names no encoding, and skipping the rewrite there would
// bring back the plugin page that loads with the upstream host in its policy.
func TestRewriteMagpieResponseTreatsIdentityAsReadable(t *testing.T) {
	const prefix = "/admin/magpie/7/"
	const script = `fetch("/api/state");`
	resp := &http.Response{
		StatusCode: http.StatusOK,
		Header: http.Header{
			"Content-Type":            {"text/html"},
			"Content-Encoding":        {"Identity"},
			"Content-Security-Policy": {"sandbox allow-scripts; script-src https://magpie:3430/api/ " + cspSHA256(script)},
		},
		Body:    io.NopCloser(strings.NewReader(`<html><script>` + script + `</script></html>`)),
		Request: &http.Request{URL: &url.URL{Path: "/_magpie/plugin/token/index.html"}},
	}
	if err := rewriteMagpieResponse(resp, prefix, "https://console.example.com", "http://magpie:3430", slog.New(slog.DiscardHandler)); err != nil {
		t.Fatalf("rewrite: %v", err)
	}
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read rewritten body: %v", err)
	}
	if !strings.Contains(string(body), prefix+`api/state`) {
		t.Fatalf("identity answer was not rewritten:\n%s", body)
	}
	csp := resp.Header.Get("Content-Security-Policy")
	if !strings.Contains(csp, "https://console.example.com"+prefix+"api/") {
		t.Fatalf("identity answer's policy was not retargeted: %s", csp)
	}
	if !strings.Contains(csp, cspSHA256(`fetch("`+prefix+`api/state");`)) {
		t.Fatalf("policy lacks the rewritten script's hash: %s", csp)
	}
}

// TestRewriteMagpieResponseRewritesErrorPage checks that an error page with a
// body is still a complete page: its root-relative references have to move
// under the prefix like those of a 200, or the page's own assets miss.
func TestRewriteMagpieResponseRewritesErrorPage(t *testing.T) {
	const prefix = "/admin/magpie/7/"
	resp := &http.Response{
		StatusCode: http.StatusNotFound,
		Header: http.Header{
			"Content-Type":            {"text/html"},
			"Content-Security-Policy": {"sandbox allow-scripts; img-src https://magpie:3430/icons/"},
		},
		Body:    io.NopCloser(strings.NewReader(`<html><img src="/icons/missing.svg"></html>`)),
		Request: &http.Request{URL: &url.URL{Path: "/_magpie/plugin/token/index.html"}},
	}
	if err := rewriteMagpieResponse(resp, prefix, "https://console.example.com", "http://magpie:3430", slog.New(slog.DiscardHandler)); err != nil {
		t.Fatalf("rewrite: %v", err)
	}
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read rewritten body: %v", err)
	}
	if !strings.Contains(string(body), prefix+"icons/missing.svg") {
		t.Fatalf("error page's root-relative reference was not rewritten:\n%s", body)
	}
	csp := resp.Header.Get("Content-Security-Policy")
	if !strings.Contains(csp, "https://console.example.com"+prefix+"icons/") {
		t.Fatalf("error page's policy was not retargeted: %s", csp)
	}
}

// TestRewriteMagpieResponseLogsDegradedPluginPage checks that a plugin page the
// proxy cannot adapt is announced: without the warning the only evidence on a
// deployment is a plugin that silently stopped working. A page the proxy did
// adapt must not log, or the signal drowns in noise.
func TestRewriteMagpieResponseLogsDegradedPluginPage(t *testing.T) {
	var buf bytes.Buffer
	log := slog.New(slog.NewTextHandler(&buf, nil))
	partial := &http.Response{
		StatusCode: http.StatusPartialContent,
		Header: http.Header{
			"Content-Type":  {"text/html"},
			"Content-Range": {"bytes 0-9/100"},
		},
		Body:    io.NopCloser(strings.NewReader("<html>")),
		Request: &http.Request{URL: &url.URL{Path: "/_magpie/plugin/token/index.html"}},
	}
	if err := rewriteMagpieResponse(partial, "/admin/magpie/7/", "https://console.example.com", "http://magpie:3430", log); err != nil {
		t.Fatalf("rewrite: %v", err)
	}
	got := buf.String()
	for _, want := range []string{"level=WARN", "magpie plugin page served without rewriting", "path=/_magpie/plugin/token/index.html", "status=206"} {
		if !strings.Contains(got, want) {
			t.Fatalf("log lacks %q: %s", want, got)
		}
	}
	whole := &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": {"text/html"}},
		Body:       io.NopCloser(strings.NewReader("<html></html>")),
		Request:    &http.Request{URL: &url.URL{Path: "/_magpie/plugin/token/index.html"}},
	}
	if err := rewriteMagpieResponse(whole, "/admin/magpie/7/", "https://console.example.com", "http://magpie:3430", log); err != nil {
		t.Fatalf("rewrite: %v", err)
	}
	if n := strings.Count(buf.String(), "served without rewriting"); n != 1 {
		t.Fatalf("adapted page logged the degraded warning: %s", buf.String())
	}
}

func TestRewriteMagpiePluginPolicyRetargetsOnlyMagpieSources(t *testing.T) {
	const (
		prefix   = "/admin/magpie/7/"
		console  = "https://console.example.com"
		upstream = "http://magpie:3430"
	)
	policy := "sandbox allow-scripts; default-src 'none'; " +
		"script-src https://elsewhere.example.com/_magpie/plugin/token/ 'self' 'strict-dynamic'; " +
		"connect-src http://magpie:3430/api/ https://api.example.com/api/ /plugins/ ws://magpie:3430/api/ http://magpie:3430; " +
		"frame-ancestors https://magpie:3430 'self'; " +
		"img-src data: blob: * https://cdn.example.com/icons/"
	got := rewriteMagpiePluginPolicy(policy, prefix, console, upstream, nil)
	for _, want := range []string{
		"script-src " + console + prefix + "_magpie/plugin/token/ 'self' 'strict-dynamic'",
		"connect-src " + console + prefix + "api/ https://api.example.com/api/ " + console + prefix + "plugins/ " +
			// A websocket keeps its scheme: CSP matches ws sources against
			// ws/wss only. A bare origin of magpie becomes the proxy prefix on
			// the console, not the whole console origin: a console-wide source
			// would let the plugin with the console's session read /admin/api/*.
			"wss://console.example.com" + prefix + "api/ https://console.example.com" + prefix,
		// A frame-ancestors naming the upstream host would stop the console
		// from framing the page, so it has to follow the retarget too.
		"frame-ancestors https://console.example.com 'self'",
		// Keywords, schemes, wildcards and another host's paths are not this
		// proxy's to move.
		"img-src data: blob: * https://cdn.example.com/icons/",
		"sandbox allow-scripts",
	} {
		if !strings.Contains(got, want) {
			t.Fatalf("policy lacks %q:\n%s", want, got)
		}
	}
	// The sandbox directive is the plugin's isolation: it must come through
	// untouched. CSP gives directives no order, so only presence, value and
	// "not injected twice" are asserted here.
	if n := strings.Count(got, "sandbox"); n != 1 {
		t.Fatalf("policy has %d sandbox directives, want 1:\n%s", n, got)
	}
	if !strings.Contains(got, "sandbox allow-scripts") {
		t.Fatalf("sandbox directive changed:\n%s", got)
	}
}

// TestRewriteMagpiePluginPolicyFillsOnlyMissingFrameAncestors pins the two
// halves of the framing rule: dropping the upstream X-Frame-Options must not
// leave a policy without framing protection, and an upstream that decides not
// to be framed keeps that decision. Whether the upstream sandbox is weak is
// its own call, so no sandbox is injected into a policy that has any.
func TestRewriteMagpiePluginPolicyFillsOnlyMissingFrameAncestors(t *testing.T) {
	const (
		prefix   = "/admin/magpie/7/"
		console  = "https://console.example.com"
		upstream = "http://magpie:3430"
	)
	// No frame-ancestors and no sandbox: frame-ancestors is added, sandbox is
	// not (the weak-policy tightening is a separate change).
	got := rewriteMagpiePluginPolicy("default-src 'none'", prefix, console, upstream, nil)
	if !strings.Contains(got, "frame-ancestors 'self'") {
		t.Fatalf("policy without frame-ancestors got none: %s", got)
	}
	if strings.Contains(got, "sandbox") {
		t.Fatalf("policy gained a sandbox it did not have: %s", got)
	}
	// An explicit refusal to be framed stays a refusal, and is not duplicated.
	got = rewriteMagpiePluginPolicy("frame-ancestors 'none'", prefix, console, upstream, nil)
	if n := strings.Count(got, "frame-ancestors"); n != 1 {
		t.Fatalf("policy has %d frame-ancestors directives, want 1: %s", n, got)
	}
	if !strings.Contains(got, "frame-ancestors 'none'") {
		t.Fatalf("policy lost the upstream's refusal to be framed: %s", got)
	}
}

// TestRewriteMagpiePluginSourceMapsSchemesAndHosts pins the two edge cases the
// scheme and host comparison share: a websocket source takes the console's
// scheme in both directions (CSP only matches ws sources against ws/wss), and
// a host spelled with its default port or in another case names the same
// upstream.
func TestRewriteMagpiePluginSourceMapsSchemesAndHosts(t *testing.T) {
	const prefix = "/admin/magpie/7/"
	cases := []struct {
		name              string
		directive         string
		source            string
		console, upstream string
		want              string
	}{
		{
			name:   "ws on a plain console stays ws",
			source: "ws://magpie:3430/api/", console: "http://console.example.com",
			upstream: "http://magpie:3430",
			want:     "ws://console.example.com" + prefix + "api/",
		},
		{
			name:   "ws on a tls console becomes wss",
			source: "ws://magpie:3430/api/", console: "https://console.example.com",
			upstream: "http://magpie:3430",
			want:     "wss://console.example.com" + prefix + "api/",
		},
		{
			name:   "wss on a tls console stays wss",
			source: "wss://magpie:3430/api/", console: "https://console.example.com",
			upstream: "http://magpie:3430",
			want:     "wss://console.example.com" + prefix + "api/",
		},
		{
			// wss on a plain console is aligned explicitly, not left to CSP's
			// scheme-upgrade matching: the connection the proxy serves is
			// plain, so the source names ws.
			name:   "wss on a plain console follows it down to ws",
			source: "wss://magpie:3430/api/", console: "http://console.example.com",
			upstream: "http://magpie:3430",
			want:     "ws://console.example.com" + prefix + "api/",
		},
		{
			name:   "hosts without a port match each other",
			source: "https://magpie/api/", console: "https://console.example.com",
			upstream: "https://magpie",
			want:     "https://console.example.com" + prefix + "api/",
		},
		{
			name:   "default port and case name the same host",
			source: "https://MAGPIE:443/api/", console: "https://console.example.com",
			upstream: "https://magpie",
			want:     "https://console.example.com" + prefix + "api/",
		},
		{
			name:   "bare origin with a default port",
			source: "http://magpie:80", console: "https://console.example.com",
			upstream: "http://magpie",
			want:     "https://console.example.com" + prefix,
		},
		{
			name:   "another host is left alone",
			source: "https://api.example.com/api/", console: "https://console.example.com",
			upstream: "http://magpie:3430",
			want:     "https://api.example.com/api/",
		},
		{
			// frame-ancestors matches the ancestor document's origin, so it
			// names the console and not the prefix: the console page that
			// frames the plugin lives outside the prefix.
			name:      "frame-ancestors names the console origin only",
			directive: "frame-ancestors",
			source:    "https://magpie:3430", console: "https://console.example.com",
			upstream: "http://magpie:3430",
			want:     "https://console.example.com",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := rewriteMagpiePluginSource(tc.directive, tc.source, prefix, tc.console, tc.upstream); got != tc.want {
				t.Fatalf("rewrite(%q) = %q, want %q", tc.source, got, tc.want)
			}
		})
	}
}

// TestRewriteMagpiePluginHTMLUpdatesOnlyChangedInlineScripts checks the hash
// mapping of a page with two inline scripts: only the script the rewrite
// changed loses its old hash, and every occurrence of that hash in a policy is
// replaced, not just the first.
func TestRewriteMagpiePluginHTMLUpdatesOnlyChangedInlineScripts(t *testing.T) {
	const (
		prefix = "/admin/magpie/7/"
		kept   = `globalThis.other = true;`
		moved  = `fetch("/api/state");`
	)
	body := []byte(`<html><body><script>` + kept + `</script><script>` + moved + `</script></body></html>`)
	rewritten, updates := rewriteMagpiePluginHTML(body, prefix)
	wantMoved := `fetch("` + prefix + `api/state");`
	if !strings.Contains(string(rewritten), wantMoved) {
		t.Fatalf("script was not rewritten:\n%s", rewritten)
	}
	if !strings.Contains(string(rewritten), kept) {
		t.Fatalf("a script without a served path was rewritten:\n%s", rewritten)
	}
	// The unchanged hash is kept; the changed one is replaced everywhere.
	policy := "script-src " + cspSHA256(kept) + " " + cspSHA256(moved) + " " + cspSHA256(moved)
	got := rewriteMagpiePluginPolicy(policy, prefix, "https://console.example.com", "http://magpie:3430", updates)
	if !strings.Contains(got, cspSHA256(kept)) {
		t.Fatalf("policy lost the hash of an unchanged script: %s", got)
	}
	if strings.Contains(got, cspSHA256(moved)) {
		t.Fatalf("policy kept the hash of the original script: %s", got)
	}
	if n := strings.Count(got, cspSHA256(wantMoved)); n != 2 {
		t.Fatalf("policy has %d new hashes, want both occurrences replaced: %s", n, got)
	}
}

func TestAdminMagpieWebPresentsMagpieOrigin(t *testing.T) {
	var gotOrigin atomic.Value
	page := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if k := r.URL.Query().Get("k"); k != "" {
			http.SetCookie(w, &http.Cookie{Name: "magpie_web_3430", Value: k, Path: "/", HttpOnly: true})
			http.Redirect(w, r, "/", http.StatusSeeOther)
			return
		}
		gotOrigin.Store(r.Header.Get("Origin"))
		if r.Header.Get("Cookie") == "" {
			http.Error(w, "no cookie", http.StatusUnauthorized)
			return
		}
		w.Header().Add("Set-Cookie", "magpie_web_3430=other; Path=/; HttpOnly")
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"written":true}`)
	}))
	t.Cleanup(page.Close)
	gw, _, _ := setup(t, nil, func(w http.ResponseWriter, r *http.Request) {}, []string{"k"})
	webKey := magpieTestWebKey()
	id := createMagpieWebInstance(t, gw.URL, "magpie", page.URL+"/v1", page.URL, webKey)

	req, err := http.NewRequest(http.MethodPost, fmt.Sprintf("%s/admin/magpie/%d/api/write", gw.URL, id), strings.NewReader("{}"))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+testAdminToken())
	req.Header.Set("Origin", "https://llmgw.example.com")
	req.Header.Set("Cookie", "llmgw_session=console-secret")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body := readAll(t, resp)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("write = %d %s", resp.StatusCode, body)
	}
	// magpie judges writes against its own page; the console's origin is
	// not one it trusts, so the proxy names magpie's own.
	if got := gotOrigin.Load(); got != page.URL {
		t.Fatalf("origin seen by magpie = %v, want %q", got, page.URL)
	}

	// A plugin's sandboxed local service requires the opaque origin marker.
	// Turning it into the management page's origin makes Magpie refuse it.
	pluginReq, err := http.NewRequest(http.MethodPost,
		fmt.Sprintf("%s/admin/magpie/%d/_magpie/plugin/token/_magpie/service/write", gw.URL, id),
		strings.NewReader("{}"))
	if err != nil {
		t.Fatal(err)
	}
	pluginReq.Header.Set("Authorization", "Bearer "+testAdminToken())
	pluginReq.Header.Set("Origin", "null")
	pluginResp, err := http.DefaultClient.Do(pluginReq)
	if err != nil {
		t.Fatal(err)
	}
	defer pluginResp.Body.Close()
	_ = readAll(t, pluginResp)
	if pluginResp.StatusCode != http.StatusOK {
		t.Fatalf("plugin service write = %d", pluginResp.StatusCode)
	}
	if got := gotOrigin.Load(); got != "null" {
		t.Fatalf("plugin origin seen by magpie = %v, want null", got)
	}

	// magpie's cookie must not reach the browser: the console session is the
	// only cookie on this origin, and the key stays inside the gateway.
	if got := resp.Header.Get("Set-Cookie"); got != "" {
		t.Fatalf("magpie's Set-Cookie reached the browser: %q", got)
	}
}

func TestAdminMagpieWebRefusesWithoutConsoleSession(t *testing.T) {
	webKey := magpieTestWebKey()
	page := magpieWebPageServer(t, nil, webKey)
	gw, _, _ := setup(t, nil, func(w http.ResponseWriter, r *http.Request) {}, []string{"k"})
	id := createMagpieWebInstance(t, gw.URL, "magpie", page.URL+"/v1", page.URL, webKey)

	resp, err := http.Get(fmt.Sprintf("%s/admin/magpie/%d/", gw.URL, id))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("unauthenticated page = %d, want 401", resp.StatusCode)
	}
}

func TestAdminMagpieWebWithoutConfiguration(t *testing.T) {
	gw, _, _ := setup(t, nil, func(w http.ResponseWriter, r *http.Request) {}, []string{"k"})
	id := createMagpieInstance(t, gw.URL, "magpie", magpieTestAPIKey(), "http://127.0.0.1:3425/v1")

	resp := adminRequest(t, http.MethodGet, fmt.Sprintf("%s/admin/magpie/%d/", gw.URL, id), "")
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("page without configuration = %d, want 400", resp.StatusCode)
	}
}

func TestAdminMagpieWebRejectsWrongKey(t *testing.T) {
	webKey := magpieTestWebKey()
	page := magpieWebPageServer(t, nil, webKey)
	gw, _, _ := setup(t, nil, func(w http.ResponseWriter, r *http.Request) {}, []string{"k"})
	wrongKey := webKey + "-wrong"
	id := createMagpieWebInstance(t, gw.URL, "magpie", page.URL+"/v1", page.URL, wrongKey)

	// magpie's own answer to a wrong key is its sign-in page, which would
	// only confuse the operator inside the frame; the proxy says what is
	// wrong instead, and the key never appears in the answer.
	resp := adminRequest(t, http.MethodGet, fmt.Sprintf("%s/admin/magpie/%d/", gw.URL, id), "")
	defer resp.Body.Close()
	body := readAll(t, resp)
	if resp.StatusCode != http.StatusBadGateway {
		t.Fatalf("wrong key = %d %s, want 502", resp.StatusCode, body)
	}
	if !strings.Contains(body, "MAGPIE_WEB_KEY") || strings.Contains(body, wrongKey) {
		t.Fatalf("answer should name the setting and hide the key: %s", body)
	}
	if got := resp.Header.Get("X-Frame-Options"); got != "DENY" {
		t.Fatalf("an error answer must keep the console's frame policy, got %q", got)
	}
}

func TestAdminMagpieWebUpdatePreservesKey(t *testing.T) {
	webKey := magpieTestWebKey()
	page := magpieWebPageServer(t, nil, webKey)
	gw, _, _ := setup(t, nil, func(w http.ResponseWriter, r *http.Request) {}, []string{"k"})
	id := createMagpieWebInstance(t, gw.URL, "magpie", page.URL+"/v1", page.URL, webKey)

	// An edit that omits magpie_web must keep the stored key.
	body := fmt.Sprintf(`{"name":"magpie","api_key":"","allow_private_upstream":true,
		"endpoints":[{"protocol":"openai","base_url":%q}],"models":["auto/glm-5.3-flash"]}`, page.URL+"/v1")
	resp := adminRequest(t, http.MethodPut, fmt.Sprintf("%s/admin/api/instances/%d", gw.URL, id), body)
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("update = %d %s", resp.StatusCode, raw)
	}
	if strings.Contains(string(raw), webKey) {
		t.Fatalf("update response echoes the magpie web key: %s", raw)
	}
	var view struct {
		MagpieWeb *struct {
			URL string `json:"url"`
		} `json:"magpie_web"`
	}
	if err := json.Unmarshal(raw, &view); err != nil {
		t.Fatal(err)
	}
	if view.MagpieWeb == nil || view.MagpieWeb.URL != page.URL {
		t.Fatalf("magpie_web after an unrelated edit = %+v, want url %q", view.MagpieWeb, page.URL)
	}

	// An empty object clears it.
	resp = adminRequest(t, http.MethodPut, fmt.Sprintf("%s/admin/api/instances/%d", gw.URL, id),
		fmt.Sprintf(`{"name":"magpie","api_key":"","allow_private_upstream":true,
		"endpoints":[{"protocol":"openai","base_url":%q}],"models":["auto/glm-5.3-flash"],
		"magpie_web":{"url":"","key":""}}`, page.URL+"/v1"))
	defer resp.Body.Close()
	raw, _ = io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("clear = %d %s", resp.StatusCode, raw)
	}
	if strings.Contains(string(raw), `"magpie_web"`) {
		t.Fatalf("cleared magpie_web is still echoed: %s", raw)
	}
}

// TestAdminMagpieWebStaysOnMagpiePreset checks that a management page, and
// with it the stored key, never lives on an access point outside the magpie
// preset: a preset switch is refused and leaves the stored page alone, a
// page submitted for another preset is refused and not stored, and a page
// an older row still carries is dropped by the next save.
func TestAdminMagpieWebStaysOnMagpiePreset(t *testing.T) {
	webKey := magpieTestWebKey()
	page := magpieWebPageServer(t, nil, webKey)
	gw, st, _, srv := setupConfigServer(t, nil, func(w http.ResponseWriter, r *http.Request) {}, []string{"k"}, nil)
	id := createMagpieWebInstance(t, gw.URL, "magpie", page.URL+"/v1", page.URL, webKey)
	storedMagpieWeb := func(t *testing.T, id int64) string {
		t.Helper()
		rec, err := st.GetInstanceRecord(id)
		if err != nil || rec == nil {
			t.Fatalf("instance %d not found after the save: %v", id, err)
		}
		return rec.EncryptedMagpieWeb
	}

	// The preset of a saved access point cannot change, and the refused
	// switch must leave the stored page, and its key, untouched.
	resp := adminRequest(t, http.MethodPut, fmt.Sprintf("%s/admin/api/instances/%d", gw.URL, id),
		`{"name":"magpie","preset":"opencode-go"}`)
	body := readAll(t, resp)
	if resp.StatusCode != http.StatusBadRequest || !strings.Contains(body, "preset cannot be changed") {
		t.Fatalf("preset switch = %d %s, want 400", resp.StatusCode, body)
	}
	if storedMagpieWeb(t, id) == "" {
		t.Fatal("the refused preset switch dropped the stored magpie web configuration")
	}

	// A page submitted for another preset is refused on creation.
	createOther := fmt.Sprintf(`{"name":"opencode","preset":"opencode-go","api_key":%q,"models":["glm-5.3"]`,
		magpieTestAPIKey())
	pageInput := fmt.Sprintf(`,"magpie_web":{"url":%q,"key":%q}}`, page.URL, webKey)
	records, err := st.ListInstanceRecords()
	if err != nil {
		t.Fatal(err)
	}
	before := len(records)
	resp = adminRequest(t, http.MethodPost, gw.URL+"/admin/api/instances", createOther+pageInput)
	body = readAll(t, resp)
	if resp.StatusCode != http.StatusBadRequest || !strings.Contains(body, "magpie preset") {
		t.Fatalf("create with a page outside the magpie preset = %d %s, want 400", resp.StatusCode, body)
	}
	if records, err = st.ListInstanceRecords(); err != nil {
		t.Fatal(err)
	} else if len(records) != before {
		t.Fatalf("the refused create stored an instance: %+v", records)
	}

	// ... and on save.
	resp = adminRequest(t, http.MethodPost, gw.URL+"/admin/api/instances", createOther+`}`)
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("create = %d %s", resp.StatusCode, readAll(t, resp))
	}
	other := decodeInstance(t, resp)
	otherPath := fmt.Sprintf("%s/admin/api/instances/%d", gw.URL, other.ID)
	resp = adminRequest(t, http.MethodPut, otherPath,
		fmt.Sprintf(`{"name":"opencode","api_key":"","models":["glm-5.3"],"magpie_web":{"url":%q,"key":%q}}`, page.URL, webKey))
	body = readAll(t, resp)
	if resp.StatusCode != http.StatusBadRequest || !strings.Contains(body, "magpie preset") {
		t.Fatalf("save with a page outside the magpie preset = %d %s, want 400", resp.StatusCode, body)
	}
	if storedMagpieWeb(t, other.ID) != "" {
		t.Fatal("the refused save stored the magpie web configuration")
	}

	// A row from before this rule (an import, say) may still carry a page on
	// another preset. The next save that omits magpie_web drops it instead
	// of carrying a key along that the console can neither show nor clear.
	encrypted, err := srv.encryptMagpieWeb(config.MagpieWeb{URL: page.URL, Key: webKey})
	if err != nil {
		t.Fatal(err)
	}
	legacy, err := st.GetInstanceRecord(other.ID)
	if err != nil || legacy == nil {
		t.Fatalf("instance %d not found: %v", other.ID, err)
	}
	spec := legacy.InstanceSpec
	spec.EncryptedMagpieWeb = encrypted
	if err := st.UpdateInstance(other.ID, spec); err != nil {
		t.Fatal(err)
	}
	if storedMagpieWeb(t, other.ID) == "" {
		t.Fatal("the test did not plant a stale magpie web configuration")
	}
	resp = adminRequest(t, http.MethodPut, otherPath, `{"name":"opencode","api_key":"","models":["glm-5.3"]}`)
	body = readAll(t, resp)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("update = %d %s", resp.StatusCode, body)
	}
	if strings.Contains(body, `"magpie_web"`) {
		t.Fatalf("a page outside the magpie preset is still echoed: %s", body)
	}
	if storedMagpieWeb(t, other.ID) != "" {
		t.Fatal("the save kept a stale magpie web configuration, and its key")
	}
}

// TestAdminMagpieWebSharesSignInAcrossRequests checks that the files the page
// loads at once, which all arrive while its first sign-in is still running,
// share that sign-in instead of sending one each.
func TestAdminMagpieWebSharesSignInAcrossRequests(t *testing.T) {
	webKey := magpieTestWebKey()
	var signIns atomic.Int64
	arrived := make(chan struct{}, 1)
	release := make(chan struct{})
	page := magpieWebPageServerWithSignIn(t, nil, webKey, func() {
		signIns.Add(1)
		select {
		case arrived <- struct{}{}:
		default:
		}
		<-release
	})
	gw, _, _ := setup(t, nil, func(w http.ResponseWriter, r *http.Request) {}, []string{"k"})
	id := createMagpieWebInstance(t, gw.URL, "magpie", page.URL+"/v1", page.URL, webKey)
	pageURL := fmt.Sprintf("%s/admin/magpie/%d/", gw.URL, id)

	// The console opens the page in several places at once; hold the
	// sign-in back until they are all waiting for it.
	const openers = 12
	type result struct {
		status int
		err    error
	}
	results := make(chan result, openers)
	for i := 0; i < openers; i++ {
		go func() {
			req, err := http.NewRequest(http.MethodGet, pageURL, nil)
			if err != nil {
				results <- result{err: err}
				return
			}
			req.Header.Set("Authorization", "Bearer "+testAdminToken())
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				results <- result{err: err}
				return
			}
			resp.Body.Close()
			results <- result{status: resp.StatusCode}
		}()
	}
	select {
	case <-arrived:
	case <-time.After(5 * time.Second):
		t.Fatal("no sign-in reached magpie")
	}
	// The other requests are served by their own goroutines; give them a
	// moment to reach the sign-in in progress.
	time.Sleep(100 * time.Millisecond)
	close(release)

	for i := 0; i < openers; i++ {
		got := <-results
		if got.err != nil {
			t.Fatal(got.err)
		}
		if got.status != http.StatusOK {
			t.Fatalf("page = %d, want 200", got.status)
		}
	}
	if got := signIns.Load(); got != 1 {
		t.Fatalf("magpie saw %d sign-ins for %d concurrent requests, want 1", got, openers)
	}
}

// TestMagpieWebSessionReplacedReleasesConnections checks that replacing the
// cached session of an access point (its address or key changed) releases
// the connections of the session it replaces instead of leaving them to the
// idle timeout.
func TestMagpieWebSessionReplacedReleasesConnections(t *testing.T) {
	closed := make(chan struct{}, 4)
	page := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if k := r.URL.Query().Get("k"); k != "" {
			http.SetCookie(w, &http.Cookie{Name: "magpie_web_3430", Value: k, Path: "/", HttpOnly: true})
			http.Redirect(w, r, "/", http.StatusSeeOther)
			return
		}
		http.Error(w, "no page", http.StatusNotFound)
	}))
	page.Config.ConnState = func(_ net.Conn, state http.ConnState) {
		if state == http.StateClosed {
			closed <- struct{}{}
		}
	}
	page.Start()
	t.Cleanup(page.Close)
	target, err := url.Parse(page.URL)
	if err != nil {
		t.Fatal(err)
	}
	_, _, _, srv := setupConfigServer(t, nil, func(w http.ResponseWriter, r *http.Request) {}, []string{"k"}, nil)
	ctx := context.WithValue(context.Background(), instanceTestAllowPrivateKey{}, true)

	first, err := srv.magpieWebSessionFor(ctx, 7, target, magpieTestWebKey())
	if err != nil {
		t.Fatal(err)
	}
	// The sign-in leaves its connection idle in the session's pool, which
	// is what a replacement has to let go of.
	second, err := srv.magpieWebSessionFor(ctx, 7, target, magpieTestWebKey()+"-rotated")
	if err != nil {
		t.Fatal(err)
	}
	if first.transport == second.transport {
		t.Fatal("the rotated key reused the pool of the old session")
	}
	select {
	case <-closed:
	case <-time.After(5 * time.Second):
		t.Fatal("the connection of the replaced session stayed open")
	}
}

func TestNormalizeMagpieWeb(t *testing.T) {
	pr := config.MagpieWeb{URL: "http://magpie:3430/", Key: "k"}
	cases := []struct {
		name    string
		preset  string
		web     config.MagpieWeb
		private bool
		wantErr string
		wantURL string
	}{
		{name: "ok", preset: "magpie", web: pr, private: true, wantURL: "http://magpie:3430"},
		{name: "trimmed", preset: "magpie", web: config.MagpieWeb{URL: " http://magpie:3430/ ", Key: " k "}, private: true, wantURL: "http://magpie:3430"},
		{name: "empty", preset: "", web: config.MagpieWeb{}},
		{name: "other preset", preset: "minimax-mplan-global", web: pr, wantErr: "only supported on the magpie preset"},
		{name: "missing key", preset: "magpie", web: config.MagpieWeb{URL: "http://magpie:3430"}, private: true, wantErr: "needs both url and key"},
		{name: "missing url", preset: "magpie", web: config.MagpieWeb{Key: "k"}, private: true, wantErr: "needs both url and key"},
		{name: "key whitespace", preset: "magpie", web: config.MagpieWeb{URL: "http://magpie:3430", Key: "a b"}, private: true, wantErr: "must not contain whitespace"},
		{name: "not http", preset: "magpie", web: config.MagpieWeb{URL: "ftp://magpie", Key: "k"}, private: true, wantErr: "absolute http(s) URL"},
		{name: "private not allowed", preset: "magpie", web: config.MagpieWeb{URL: "http://127.0.0.1:3430", Key: "k"}, wantErr: "private"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			inst := config.Instance{
				Name:                 "inst",
				Preset:               tc.preset,
				APIKey:               "k",
				Models:               []string{"m"},
				AllowPrivateUpstream: tc.private,
				MagpieWeb:            tc.web,
			}
			if tc.preset == "" {
				inst.Endpoints = []config.Endpoint{{Protocol: config.ProtocolOpenAI, BaseURL: "https://example.com/v1"}}
			}
			err := config.NormalizeInstance(&inst)
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("err = %v, want it to contain %q", err, tc.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if inst.MagpieWeb.URL != tc.wantURL {
				t.Fatalf("url = %q, want %q", inst.MagpieWeb.URL, tc.wantURL)
			}
		})
	}
}

func TestMagpieWebTargetRequiresMagpiePreset(t *testing.T) {
	_, _, _, srv := setupConfigServer(t, nil, func(w http.ResponseWriter, r *http.Request) {}, []string{"k"}, nil)
	encrypted, err := srv.encryptMagpieWeb(config.MagpieWeb{URL: "http://magpie:3430", Key: magpieTestWebKey()})
	if err != nil {
		t.Fatal(err)
	}
	rec := &store.InstanceRecord{InstanceSpec: store.InstanceSpec{
		Name:                 "saved",
		Preset:               "opencode-go",
		AllowPrivateUpstream: true,
		EncryptedMagpieWeb:   encrypted,
	}}
	if _, _, err := srv.magpieWebTarget(context.Background(), rec); err == nil {
		t.Fatal("a page of an instance outside the magpie preset was served")
	}
}

func TestMagpieSignInErrorHidesKey(t *testing.T) {
	key := magpieTestWebKey()
	signInURL := "http://magpie:3430/?k=" + url.QueryEscape(key)
	// net/http reports a failed request as a *url.Error whose text is the
	// full URL, and this URL carries the key.
	raw := &url.Error{
		Op:  "Get",
		URL: signInURL,
		Err: fmt.Errorf("request to %s failed", signInURL),
	}
	err := magpieSignInError(raw, key)
	if strings.Contains(err.Error(), key) {
		t.Fatalf("sign-in error leaks the key: %v", err)
	}
	if !strings.Contains(err.Error(), "request to") {
		t.Fatalf("sign-in error lost the cause: %v", err)
	}
}
