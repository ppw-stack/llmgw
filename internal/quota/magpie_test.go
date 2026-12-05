package quota

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/pw/llmgw/internal/config"
)

// testMagpieKey is the synthetic upstream key used by the quota tests. It is
// intentionally not shaped like a real credential.
const testMagpieKey = "test-only-magpie-key"

func TestMagpieQuotaEndpoint(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name      string
		endpoints []config.Endpoint
		want      string
	}{
		{
			name: "openai base already ends with v1",
			endpoints: []config.Endpoint{
				{Protocol: config.ProtocolOpenAI, BaseURL: "http://magpie:3425/v1"},
			},
			want: "http://magpie:3425/v1/magpie/quotas",
		},
		{
			name: "anthropic base has no v1",
			endpoints: []config.Endpoint{
				{Protocol: config.ProtocolAnthropic, BaseURL: "http://magpie:3425"},
			},
			want: "http://magpie:3425/v1/magpie/quotas",
		},
		{
			name: "openai wins over anthropic",
			endpoints: []config.Endpoint{
				{Protocol: config.ProtocolAnthropic, BaseURL: "http://anthropic.example"},
				{Protocol: config.ProtocolOpenAI, BaseURL: "https://openai.example/v1/"},
			},
			want: "https://openai.example/v1/magpie/quotas",
		},
	}

	for _, tt := range tests {
		tt := tt
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got, err := MagpieQuotaEndpoint(tt.endpoints)
			if err != nil {
				t.Fatalf("endpoint: %v", err)
			}
			if got != tt.want {
				t.Fatalf("endpoint = %q, want %q", got, tt.want)
			}
		})
	}

	if _, err := MagpieQuotaEndpoint(nil); err == nil {
		t.Fatal("expected an error for an empty endpoint list")
	}
}

func TestFetchMagpie(t *testing.T) {
	t.Parallel()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/magpie/quotas" {
			t.Errorf("path = %q", r.URL.Path)
		}
		if got := r.Header.Get("Authorization"); got != "Bearer "+testMagpieKey {
			t.Errorf("authorization = %q", got)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"data":[
			{
				"provider":"zcode","name":"ZCode","kind":"subscription",
				"plan":"ZCode Start Plan","user":"lwbmzq25",
				"readAt":"2026-12-06T01:16:48+08:00","until":"2026-12-10T15:59:59Z","renew":"off",
				"windows":[
					{"name":"GLM-5.3-Flash","used":0.06594,"remaining":99.93406,
					 "resetsAt":"2026-12-06T15:59:59Z","display":"3297 / 5000000",
					 "limit":5000000,"amount":3297,"holdsWhy":"low",
					 "holds":{"tokens":10695109,"cost":14.39,"used":13.1,
					   "since":"2026-11-30T16:00:00Z",
					   "routed":{"calls":153,"tokens":1401465,"cacheRead":9371264,"cost":1.88}}}
				]
			},
			{
				"provider":"autoclaw-cn","name":"AutoClaw","user":"152****2850",
				"balance":"10,500 积分",
				"windows":[
					{"name":"每日签到","used":0,"remaining":100,"display":"今日已签 ✓ +200","text":true}
				]
			}
		]}`)
	}))
	t.Cleanup(srv.Close)

	accounts, err := FetchMagpie(context.Background(), srv.Client(), srv.URL+"/v1/magpie/quotas", testMagpieKey)
	if err != nil {
		t.Fatalf("fetch: %v", err)
	}
	if len(accounts) != 2 {
		t.Fatalf("accounts = %+v", accounts)
	}
	first := accounts[0]
	if first.Provider != "zcode" || first.Plan != "ZCode Start Plan" || first.ReadAt == "" {
		t.Fatalf("account = %+v", first)
	}
	if len(first.Windows) != 1 {
		t.Fatalf("windows = %+v", first.Windows)
	}
	window := first.Windows[0]
	if window.Used == nil || *window.Used != 0.06594 {
		t.Fatalf("used = %v", window.Used)
	}
	if window.Limit == nil || *window.Limit != 5000000 {
		t.Fatalf("limit = %v", window.Limit)
	}
	if window.Display != "3297 / 5000000" || window.ResetsAt != "2026-12-06T15:59:59Z" {
		t.Fatalf("window = %+v", window)
	}
	if window.Holds == nil || window.Holds.Routed == nil {
		t.Fatalf("holds = %+v", window.Holds)
	}
	if window.Holds.Routed.Calls == nil || *window.Holds.Routed.Calls != 153 {
		t.Fatalf("holds routed = %+v", window.Holds.Routed)
	}

	textWindow := accounts[1].Windows[0]
	if !textWindow.Text || textWindow.Display != "今日已签 ✓ +200" {
		t.Fatalf("text window = %+v", textWindow)
	}
	if accounts[1].Balance != "10,500 积分" {
		t.Fatalf("balance = %q", accounts[1].Balance)
	}
}

func TestFetchMagpieHTTPErrorSanitizesKey(t *testing.T) {
	t.Parallel()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = io.WriteString(w, `{"error":"bad key `+testMagpieKey+`"}`)
	}))
	t.Cleanup(srv.Close)

	_, err := FetchMagpie(context.Background(), srv.Client(), srv.URL, testMagpieKey)
	if err == nil {
		t.Fatal("expected an error")
	}
	var httpErr *HTTPError
	if !errors.As(err, &httpErr) {
		t.Fatalf("error type = %T: %v", err, err)
	}
	if httpErr.Status != http.StatusUnauthorized {
		t.Fatalf("status = %d", httpErr.Status)
	}
	if strings.Contains(httpErr.Detail, testMagpieKey) {
		t.Fatalf("detail leaks the key: %q", httpErr.Detail)
	}
}

func TestFetchMagpieRejectsShapeAndOversizedBody(t *testing.T) {
	t.Parallel()

	empty := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, `{}`)
	}))
	t.Cleanup(empty.Close)
	if _, err := FetchMagpie(context.Background(), empty.Client(), empty.URL, "sk"); err == nil {
		t.Fatal("expected an error for a response without data")
	}

	large := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, strings.Repeat("x", maxMagpieQuotaBody+1))
	}))
	t.Cleanup(large.Close)
	if _, err := FetchMagpie(context.Background(), large.Client(), large.URL, "sk"); err == nil {
		t.Fatal("expected an error for an oversized response")
	}
}
