package server

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"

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
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if calls != nil {
			calls.Add(1)
		}
		if k := r.URL.Query().Get("k"); k != "" {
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
