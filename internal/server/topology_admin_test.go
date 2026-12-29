package server

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/pw/llmgw/internal/config"
)

func itoa(id int64) string { return strconv.FormatInt(id, 10) }

// testAPIKey returns the upstream key used by the admin API tests. The
// environment variable injects a real key; the fallback is an obviously
// synthetic placeholder so no credential is stored in the repository.
func testAPIKey(env, suffix string) string {
	if v := strings.TrimSpace(os.Getenv(env)); v != "" {
		return v
	}
	return "sk-test-placeholder-" + suffix
}

// expectedKeyHint mirrors the hint the admin API returns for a stored key.
func expectedKeyHint(key string) string {
	if len(key) < 4 {
		return "****"
	}
	return "****" + key[len(key)-4:]
}

func instanceBody(name, apiKey string) string {
	return `{"name":"` + name + `","api_key":"` + apiKey + `",
	  "allow_private_upstream":true,
	  "models":["gpt-upstream"],
	  "endpoints":[{"protocol":"openai","base_url":"http://127.0.0.1:9/v1"}]}`
}

func decodeInstance(t *testing.T, resp *http.Response) instanceView {
	t.Helper()
	defer resp.Body.Close()
	var view instanceView
	if err := json.NewDecoder(resp.Body).Decode(&view); err != nil {
		t.Fatal(err)
	}
	return view
}

func decodeModel(t *testing.T, resp *http.Response) modelView {
	t.Helper()
	defer resp.Body.Close()
	var view modelView
	if err := json.NewDecoder(resp.Body).Decode(&view); err != nil {
		t.Fatal(err)
	}
	return view
}

func TestInstanceCRUD(t *testing.T) {
	t.Parallel()
	gw, _, _ := setup(t, nil, func(w http.ResponseWriter, r *http.Request) {}, []string{"k"})
	apiKey := testAPIKey("TEST_INSTANCE_API_KEY", "1234")

	// Create
	resp := adminRequest(t, http.MethodPost, gw.URL+"/admin/api/instances",
		instanceBody("ui-instance", apiKey))
	if resp.StatusCode != http.StatusCreated {
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		t.Fatalf("create = %d %s", resp.StatusCode, body)
	}
	created := decodeInstance(t, resp)
	if created.KeyHint != expectedKeyHint(apiKey) {
		t.Fatalf("key hint = %q", created.KeyHint)
	}
	if created.Source != "custom" {
		t.Fatalf("source = %q", created.Source)
	}
	if len(created.Endpoints) != 1 || created.Endpoints[0].Protocol != "openai" {
		t.Fatalf("endpoints = %+v", created.Endpoints)
	}
	if created.MaxFails != 3 || created.CooldownSecs != 30 {
		t.Fatalf("breaker defaults = %+v", created)
	}
	if created.ID == 0 {
		t.Fatal("missing id")
	}

	// List
	listResp := adminRequest(t, http.MethodGet, gw.URL+"/admin/api/instances", "")
	defer listResp.Body.Close()
	var list []instanceView
	if err := json.NewDecoder(listResp.Body).Decode(&list); err != nil {
		t.Fatal(err)
	}
	if len(list) != 2 {
		t.Fatalf("list = %+v", list)
	}

	// Update without api_key preserves the stored key.
	update := `{"name":"ui-instance",
	  "allow_private_upstream":true,
	  "models":["gpt-upstream"],
	  "endpoints":[{"protocol":"openai","base_url":"http://127.0.0.1:9/v2"}],
	  "max_fails":5,"cooldown_secs":15}`
	resp = adminRequest(t, http.MethodPut, gw.URL+"/admin/api/instances/"+itoa(created.ID), update)
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		t.Fatalf("update = %d %s", resp.StatusCode, body)
	}
	updated := decodeInstance(t, resp)
	if updated.KeyHint != expectedKeyHint(apiKey) {
		t.Fatalf("keys were dropped on update: %q", updated.KeyHint)
	}
	if updated.MaxFails != 5 || updated.CooldownSecs != 15 {
		t.Fatalf("breaker params = %+v", updated)
	}
	if len(updated.Endpoints) != 1 || updated.Endpoints[0].BaseURL != "http://127.0.0.1:9/v2" {
		t.Fatalf("endpoints = %+v", updated.Endpoints)
	}

	// Duplicate name is rejected.
	resp = adminRequest(t, http.MethodPost, gw.URL+"/admin/api/instances",
		instanceBody("ui-instance", apiKey))
	resp.Body.Close()
	if resp.StatusCode != http.StatusConflict {
		t.Fatalf("duplicate name = %d", resp.StatusCode)
	}

	// Delete
	resp = adminRequest(t, http.MethodDelete, gw.URL+"/admin/api/instances/"+itoa(created.ID), "")
	resp.Body.Close()
	if resp.StatusCode != http.StatusNoContent {
		t.Fatalf("delete = %d", resp.StatusCode)
	}
}

// TestInstanceUpdateReadsAnOmittedPrivateOptInAsOff: the admin API reads an
// omitted allow_private_upstream as "off". That is the reason the console
// sends the current value on every save: without it, editing an instance
// would silently close the gate. Both halves of the contract are pinned here.
func TestInstanceUpdateReadsAnOmittedPrivateOptInAsOff(t *testing.T) {
	t.Parallel()
	gw, _, _ := setup(t, nil, func(w http.ResponseWriter, r *http.Request) {}, []string{"k"})
	apiKey := testAPIKey("TEST_INSTANCE_API_KEY", "1234")

	resp := adminRequest(t, http.MethodPost, gw.URL+"/admin/api/instances",
		instanceBody("private-instance", apiKey))
	if resp.StatusCode != http.StatusCreated {
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		t.Fatalf("create = %d %s", resp.StatusCode, body)
	}
	created := decodeInstance(t, resp)
	if !created.AllowPrivateUpstream {
		t.Fatalf("the created instance should allow private upstreams: %+v", created)
	}

	// A save that carries the field leaves the gate open.
	keep := `{"name":"private-instance","allow_private_upstream":true,
	  "models":["gpt-upstream"],
	  "endpoints":[{"protocol":"openai","base_url":"http://127.0.0.1:9/v1"}]}`
	resp = adminRequest(t, http.MethodPut, gw.URL+"/admin/api/instances/"+itoa(created.ID), keep)
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		t.Fatalf("update = %d %s", resp.StatusCode, body)
	}
	if updated := decodeInstance(t, resp); !updated.AllowPrivateUpstream {
		t.Fatalf("the update closed the gate: %+v", updated)
	}

	// A save without the field closes it: an omitted flag means "off".
	drop := `{"name":"private-instance",
	  "models":["gpt-upstream"],
	  "endpoints":[{"protocol":"openai","base_url":"https://example.com/v1"}]}`
	resp = adminRequest(t, http.MethodPut, gw.URL+"/admin/api/instances/"+itoa(created.ID), drop)
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		t.Fatalf("update = %d %s", resp.StatusCode, body)
	}
	if updated := decodeInstance(t, resp); updated.AllowPrivateUpstream {
		t.Fatalf("an omitted flag must close the gate: %+v", updated)
	}
}

func TestModelCRUD(t *testing.T) {
	t.Parallel()
	gw, _, _ := setup(t, nil, func(w http.ResponseWriter, r *http.Request) {}, []string{"k"})
	apiKey := testAPIKey("TEST_MODEL_API_KEY", "4321")

	resp := adminRequest(t, http.MethodPost, gw.URL+"/admin/api/instances",
		instanceBody("backup", apiKey))
	if resp.StatusCode != http.StatusCreated {
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		t.Fatalf("create instance = %d %s", resp.StatusCode, body)
	}
	instance := decodeInstance(t, resp)

	// A model may list several instances; the order is the priority.
	resp = adminRequest(t, http.MethodPost, gw.URL+"/admin/api/models",
		`{"name":"ui-model","strategy":"failover",
		  "instances":[{"instance":"test","upstream":"gpt-upstream","priority":0},{"instance":"backup","upstream":"gpt-upstream","priority":1}]}`)
	if resp.StatusCode != http.StatusCreated {
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		t.Fatalf("create model = %d %s", resp.StatusCode, body)
	}
	created := decodeModel(t, resp)
	if created.Name != "ui-model" {
		t.Fatalf("model = %+v", created)
	}
	if len(created.Instances) != 2 {
		t.Fatalf("candidates = %+v", created.Instances)
	}
	if created.Instances[0].Instance != "test" || created.Instances[1].Instance != "backup" {
		t.Fatalf("candidates not ordered: %+v", created.Instances)
	}
	if created.Instances[0].Upstream != "gpt-upstream" {
		t.Fatalf("candidate upstream = %+v", created.Instances[0])
	}

	// The model is routed right away: the primary instance stays first.
	listResp := adminRequest(t, http.MethodGet, gw.URL+"/admin/api/models", "")
	defer listResp.Body.Close()
	var list []modelView
	if err := json.NewDecoder(listResp.Body).Decode(&list); err != nil {
		t.Fatal(err)
	}
	if len(list) != 3 {
		t.Fatalf("models = %+v", list)
	}

	// A model that references an unknown instance is rejected.
	resp = adminRequest(t, http.MethodPost, gw.URL+"/admin/api/models",
		`{"name":"ghost-model","instances":[{"instance":"ghost","upstream":"gpt-upstream"}]}`)
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("unknown instance = %d %s", resp.StatusCode, body)
	}

	// An instance that still serves a model cannot be deleted.
	resp = adminRequest(t, http.MethodDelete, gw.URL+"/admin/api/instances/"+itoa(instance.ID), "")
	body, _ = io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusConflict {
		t.Fatalf("delete instance in use = %d %s", resp.StatusCode, body)
	}

	// Delete the model, then the instance.
	resp = adminRequest(t, http.MethodDelete, gw.URL+"/admin/api/models/"+itoa(created.ID), "")
	resp.Body.Close()
	if resp.StatusCode != http.StatusNoContent {
		t.Fatalf("delete model = %d", resp.StatusCode)
	}
	resp = adminRequest(t, http.MethodDelete, gw.URL+"/admin/api/instances/"+itoa(instance.ID), "")
	resp.Body.Close()
	if resp.StatusCode != http.StatusNoContent {
		t.Fatalf("delete instance = %d", resp.StatusCode)
	}
}

func TestDuplicateModelNameIsRejected(t *testing.T) {
	t.Parallel()
	gw, _, _ := setup(t, nil, func(w http.ResponseWriter, r *http.Request) {}, []string{"k"})
	resp := adminRequest(t, http.MethodPost, gw.URL+"/admin/api/models",
		`{"name":"gpt-test","instances":[{"instance":"test","upstream":"gpt-upstream"}]}`)
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusConflict {
		t.Fatalf("duplicate model = %d %s", resp.StatusCode, body)
	}
}

func TestPresetInstanceCRUD(t *testing.T) {
	gw, _, _ := setup(t, nil, func(w http.ResponseWriter, r *http.Request) {}, []string{"k"})

	// The catalog is served to the console.
	resp := adminRequest(t, http.MethodGet, gw.URL+"/admin/api/provider-presets", "")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("presets = %d", resp.StatusCode)
	}
	var presets []struct {
		ID               string   `json:"id"`
		OpenAIBaseURL    string   `json:"openai_base_url"`
		AnthropicBaseURL string   `json:"anthropic_base_url"`
		Models           []string `json:"models"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&presets); err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if len(presets) == 0 || presets[0].ID != "minimax-code" {
		t.Fatalf("presets = %+v", presets)
	}
	if presets[0].OpenAIBaseURL != "https://agent.minimax.cn/mavis/api/v1/llm/v1" ||
		presets[0].AnthropicBaseURL != "https://agent.minimax.cn/mavis/api/v1/llm" {
		t.Fatalf("preset urls = %+v", presets[0])
	}

	// The other providers are part of the catalog as well.
	byID := map[string]int{}
	for i, p := range presets {
		byID[p.ID] = i
	}
	for _, id := range []string{"magpie", "workbuddy"} {
		if _, ok := byID[id]; !ok {
			t.Fatalf("preset %q missing from the catalog: %+v", id, presets)
		}
	}

	// Create with only a key: the endpoints come from the preset.
	presetKey := testAPIKey("TEST_PRESET_API_KEY", "9999")
	resp = adminRequest(t, http.MethodPost, gw.URL+"/admin/api/instances",
		`{"name":"minimax","preset":"minimax-code","api_key":"`+presetKey+`",
		  "models":["MiniMax-M4"]}`)
	if resp.StatusCode != http.StatusCreated {
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		t.Fatalf("create preset = %d %s", resp.StatusCode, body)
	}
	created := decodeInstance(t, resp)
	if created.Source != "builtin" || created.Preset != "minimax-code" {
		t.Fatalf("created = %+v", created)
	}
	if created.PresetName == "" || created.DocsURL == "" {
		t.Fatalf("missing preset metadata: %+v", created)
	}
	if len(created.Endpoints) != 2 {
		t.Fatalf("resolved endpoints = %+v", created.Endpoints)
	}
	if created.Endpoints[0].BaseURL != "https://agent.minimax.cn/mavis/api/v1/llm/v1" ||
		created.Endpoints[1].BaseURL != "https://agent.minimax.cn/mavis/api/v1/llm" {
		t.Fatalf("resolved endpoints = %+v", created.Endpoints)
	}

	// The preset cannot be swapped.
	resp = adminRequest(t, http.MethodPut, gw.URL+"/admin/api/instances/"+itoa(created.ID),
		`{"name":"minimax","preset":""}`)
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest || !strings.Contains(string(body), "preset cannot be changed") {
		t.Fatalf("preset switch = %d %s", resp.StatusCode, body)
	}

	// A preset instance may not carry custom endpoints.
	resp = adminRequest(t, http.MethodPost, gw.URL+"/admin/api/instances",
		`{"name":"bad","preset":"minimax-code","api_key":"k",
		  "models":["MiniMax-M4"],
		  "endpoints":[{"protocol":"openai","base_url":"https://example.com/v1"}]}`)
	body, _ = io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest || !strings.Contains(string(body), "supplies its own endpoints") {
		t.Fatalf("preset endpoint = %d %s", resp.StatusCode, body)
	}
}

// TestPresetWithoutVariantNamesThePreset checks that a preset without a
// variant is shown by its family name alone.
func TestPresetWithoutVariantNamesThePreset(t *testing.T) {
	t.Parallel()
	gw, _, _ := setup(t, nil, func(w http.ResponseWriter, r *http.Request) {}, []string{"k"})

	apiKey := testAPIKey("TEST_MINIMAX_API_KEY", "8888")
	resp := adminRequest(t, http.MethodPost, gw.URL+"/admin/api/instances",
		`{"name":"minimax-code","preset":"minimax-code","api_key":"`+apiKey+`",
		  "models":["MiniMax-M4"]}`)
	if resp.StatusCode != http.StatusCreated {
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		t.Fatalf("create preset = %d %s", resp.StatusCode, body)
	}
	created := decodeInstance(t, resp)
	if created.PresetName != "MiniMax Code" {
		t.Fatalf("preset name = %q", created.PresetName)
	}
	if len(created.Endpoints) != 2 ||
		created.Endpoints[0].BaseURL != "https://agent.minimax.cn/mavis/api/v1/llm/v1" ||
		created.Endpoints[1].BaseURL != "https://agent.minimax.cn/mavis/api/v1/llm" {
		t.Fatalf("resolved endpoints = %+v", created.Endpoints)
	}
}

// TestProviderCompatView keeps the legacy read model working.
func TestProviderCompatView(t *testing.T) {
	gw, _, _ := setup(t, nil, func(w http.ResponseWriter, r *http.Request) {}, []string{"k"})
	resp := adminRequest(t, http.MethodGet, gw.URL+"/admin/api/providers", "")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("providers = %d", resp.StatusCode)
	}
	var list []providerCompatView
	if err := json.NewDecoder(resp.Body).Decode(&list); err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if len(list) != 1 || list[0].Name != "test" {
		t.Fatalf("providers = %+v", list)
	}
	if len(list[0].Models) != 2 {
		t.Fatalf("models = %+v", list[0].Models)
	}
	if list[0].OpenAIBaseURL == "" {
		t.Fatalf("base url = %+v", list[0])
	}
}

func TestInstanceRequiresModels(t *testing.T) {
	t.Parallel()
	gw, _, _ := setup(t, nil, func(w http.ResponseWriter, r *http.Request) {}, []string{"k"})
	resp := adminRequest(t, http.MethodPost, gw.URL+"/admin/api/instances",
		`{"name":"no-models","api_key":"k",
		  "allow_private_upstream":true,
		  "endpoints":[{"protocol":"openai","base_url":"http://127.0.0.1:9/v1"}]}`)
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest || !strings.Contains(string(body), "supported model") {
		t.Fatalf("missing models = %d %s", resp.StatusCode, body)
	}
}

// usePresetModelsServer points the discovery handler at a local stub. The
// handler dials it with the connectivity-test client, which does not guard
// private addresses in tests unless the test turns the guard on.
func usePresetModelsServer(t *testing.T, status int, payload, apiKey string) {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got := r.Header.Get("Authorization"); got != "Bearer "+apiKey {
			t.Errorf("authorization = %q", got)
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = io.WriteString(w, payload)
	}))
	oldEndpoint := presetModelsEndpoint
	presetModelsEndpoint = func(string) (string, string, error) {
		return srv.URL + "/models", config.ProtocolOpenAI, nil
	}
	t.Cleanup(func() {
		presetModelsEndpoint = oldEndpoint
		srv.Close()
	})
}

func TestPresetModelsValidation(t *testing.T) {
	gw, _, _ := setup(t, nil, func(w http.ResponseWriter, r *http.Request) {}, []string{"k"})

	req, err := http.NewRequest(http.MethodPost, gw.URL+"/admin/api/preset-models",
		strings.NewReader(`{"preset":"magpie","api_key":"k"}`))
	if err != nil {
		t.Fatal(err)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("unauthenticated = %d", resp.StatusCode)
	}

	resp = adminRequest(t, http.MethodPost, gw.URL+"/admin/api/preset-models",
		`{"preset":"nope","api_key":"k"}`)
	resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("unknown preset = %d", resp.StatusCode)
	}

	resp = adminRequest(t, http.MethodPost, gw.URL+"/admin/api/preset-models",
		`{"preset":"magpie"}`)
	resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("missing key = %d", resp.StatusCode)
	}

	resp = adminRequest(t, http.MethodGet, gw.URL+"/admin/api/preset-models", "")
	resp.Body.Close()
	if resp.StatusCode != http.StatusMethodNotAllowed {
		t.Fatalf("GET = %d", resp.StatusCode)
	}
}

func TestPresetModelsQuery(t *testing.T) {
	gw, _, _ := setup(t, nil, func(w http.ResponseWriter, r *http.Request) {}, []string{"k"})
	apiKey := testAPIKey("TEST_MAGPIE_API_KEY", "magpie")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got := r.Header.Get("Authorization"); got != "Bearer "+apiKey {
			t.Errorf("authorization = %q", got)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"data":[
			{"id":"glm-5.3","api":{"chat-completions":{}}},
			{"id":"gpt-6-luna","api":{"responses":{}}}
		]}`)
	}))
	t.Cleanup(srv.Close)

	resp := adminRequest(t, http.MethodPost, gw.URL+"/admin/api/preset-models",
		fmt.Sprintf(`{"preset":"magpie","api_key":%q,"allow_private_upstream":true,"endpoints":[{"protocol":"openai","base_url":%q}]}`, apiKey, srv.URL+"/v1"))
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d", resp.StatusCode)
	}
	var view presetModelsView
	if err := json.NewDecoder(resp.Body).Decode(&view); err != nil {
		t.Fatal(err)
	}
	if len(view.Models) != 1 || view.Models[0].ID != "glm-5.3" {
		t.Fatalf("models = %+v", view.Models)
	}
	if len(view.Models[0].Protocols) != 1 || view.Models[0].Protocols[0] != config.ProtocolOpenAI {
		t.Fatalf("protocols = %+v", view.Models[0].Protocols)
	}
	if !strings.Contains(view.Warning, "magpie") {
		t.Fatalf("warning = %q", view.Warning)
	}
}

func TestPresetModelsReusesSavedInstanceKey(t *testing.T) {
	gw, _, _ := setup(t, nil, func(w http.ResponseWriter, r *http.Request) {}, []string{"k"})
	apiKey := testAPIKey("TEST_MAGPIE_API_KEY", "magpie")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got := r.Header.Get("Authorization"); got != "Bearer "+apiKey {
			t.Errorf("authorization = %q", got)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"data":[
			{"id":"glm-5.3","api":{"chat-completions":{}}}
		]}`)
	}))
	t.Cleanup(srv.Close)

	resp := adminRequest(t, http.MethodPost, gw.URL+"/admin/api/instances",
		fmt.Sprintf(`{"name":"saved-magpie","preset":"magpie","api_key":%q,"models":["glm-5.3"],"allow_private_upstream":true,"endpoints":[{"protocol":"openai","base_url":%q}]}`, apiKey, srv.URL+"/v1"))
	if resp.StatusCode != http.StatusCreated {
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		t.Fatalf("create = %d %s", resp.StatusCode, body)
	}
	created := decodeInstance(t, resp)

	// No key and no preset: the handler must fall back to the saved instance.
	resp = adminRequest(t, http.MethodPost, gw.URL+"/admin/api/preset-models",
		`{"instance_id":`+itoa(created.ID)+`}`)
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		t.Fatalf("preset models = %d %s", resp.StatusCode, body)
	}
	var view presetModelsView
	if err := json.NewDecoder(resp.Body).Decode(&view); err != nil {
		t.Fatal(err)
	}
	if len(view.Models) != 1 || view.Models[0].ID != "glm-5.3" {
		t.Fatalf("models = %+v", view.Models)
	}
}

func TestPresetModelsStoredKeyUsesSavedEndpoints(t *testing.T) {
	gw, _, _ := setup(t, nil, func(w http.ResponseWriter, r *http.Request) {}, []string{"k"})

	apiKey := testAPIKey("TEST_MAGPIE_API_KEY", "magpie-key")
	var savedHits, callerHits atomic.Int32
	saved := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		savedHits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"data":[{"id":"deepseek/deepseek-chat"}]}`)
	}))
	t.Cleanup(saved.Close)
	caller := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		callerHits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"data":[{"id":"attacker/model"}]}`)
	}))
	t.Cleanup(caller.Close)

	base := saved.URL + "/v1"
	createBody := `{"name":"saved-magpie","preset":"magpie","api_key":"` + apiKey + `",
	  "allow_private_upstream":true,
	  "endpoints":[{"protocol":"openai","base_url":"` + base + `"}],
	  "models":["deepseek/deepseek-chat"]}`
	resp := adminRequest(t, http.MethodPost, gw.URL+"/admin/api/instances", createBody)
	if resp.StatusCode != http.StatusCreated {
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		t.Fatalf("create magpie = %d %s", resp.StatusCode, body)
	}
	created := decodeInstance(t, resp)

	// The stored key must only be sent to the endpoints saved on the
	// instance, never to ones supplied by this request.
	body := fmt.Sprintf(`{"instance_id":%d,"allow_private_upstream":true,
		"endpoints":[{"protocol":"openai","base_url":"%s/v1"}]}`, created.ID, caller.URL)
	resp = adminRequest(t, http.MethodPost, gw.URL+"/admin/api/preset-models", body)
	defer resp.Body.Close()
	var view presetModelsView
	if err := json.NewDecoder(resp.Body).Decode(&view); err != nil {
		t.Fatal(err)
	}
	if len(view.Models) != 1 || view.Models[0].ID != "deepseek/deepseek-chat" {
		t.Fatalf("models = %+v", view.Models)
	}
	if savedHits.Load() != 1 {
		t.Fatalf("saved endpoint hits = %d, want 1", savedHits.Load())
	}
	if callerHits.Load() != 0 {
		t.Fatalf("stored key was sent to a caller-supplied endpoint %d time(s)", callerHits.Load())
	}
}

func TestPresetModelsWarnsAboutPlanScope(t *testing.T) {
	gw, _, _ := setup(t, nil, func(w http.ResponseWriter, r *http.Request) {}, []string{"k"})
	apiKey := testAPIKey("TEST_MAGPIE_API_KEY", "magpie")
	usePresetModelsServer(t, http.StatusOK,
		`{"data":[{"id":"deepseek/deepseek-chat"}]}`, apiKey)

	resp := adminRequest(t, http.MethodPost, gw.URL+"/admin/api/preset-models",
		fmt.Sprintf(`{"preset":"magpie","api_key":%q,"allow_private_upstream":true}`, apiKey))
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		t.Fatalf("status = %d %s", resp.StatusCode, body)
	}
	var view presetModelsView
	if err := json.NewDecoder(resp.Body).Decode(&view); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(view.Warning, "magpie") {
		t.Fatalf("warning = %q", view.Warning)
	}
}

func TestPresetModelsFailureFallsBack(t *testing.T) {
	gw, _, _ := setup(t, nil, func(w http.ResponseWriter, r *http.Request) {}, []string{"k"})
	apiKey := testAPIKey("TEST_MAGPIE_API_KEY", "magpie")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = io.WriteString(w, `{"error":"invalid key"}`)
	}))
	t.Cleanup(srv.Close)

	resp := adminRequest(t, http.MethodPost, gw.URL+"/admin/api/preset-models",
		fmt.Sprintf(`{"preset":"magpie","api_key":%q,"allow_private_upstream":true,"endpoints":[{"protocol":"openai","base_url":%q}]}`, apiKey, srv.URL+"/v1"))
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d", resp.StatusCode)
	}
	var view presetModelsView
	if err := json.NewDecoder(resp.Body).Decode(&view); err != nil {
		t.Fatal(err)
	}
	if len(view.Models) != 0 {
		t.Fatalf("models = %+v", view.Models)
	}
	if !strings.Contains(view.Warning, "查询失败") {
		t.Fatalf("warning = %q", view.Warning)
	}
}

func TestModelRejectsAnUndeclaredUpstream(t *testing.T) {
	t.Parallel()
	gw, _, _ := setup(t, nil, func(w http.ResponseWriter, r *http.Request) {}, []string{"k"})
	resp := adminRequest(t, http.MethodPost, gw.URL+"/admin/api/models",
		`{"name":"bad-model","instances":[{"instance":"test","upstream":"not-declared"}]}`)
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest ||
		!strings.Contains(string(body), "does not declare upstream model") {
		t.Fatalf("undeclared upstream = %d %s", resp.StatusCode, body)
	}
}

// TestMagpiePresetInstance checks the self-hosted preset end to end: the
// operator supplies the deployment address, the instance keeps it, and the
// model-list query targets that address instead of the compiled loopback one.
func TestMagpiePresetInstance(t *testing.T) {
	t.Parallel()
	gw, _, _ := setup(t, nil, func(w http.ResponseWriter, r *http.Request) {}, []string{"k"})

	apiKey := testAPIKey("TEST_MAGPIE_API_KEY", "magpie-key")
	var gotPath string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		if got := r.Header.Get("Authorization"); got != "Bearer "+apiKey {
			t.Errorf("authorization = %q", got)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"data":[
			{"id":"deepseek/deepseek-chat"},
			{"id":"group/coding"}
		]}`)
	}))
	defer srv.Close()

	base := srv.URL + "/v1"
	createBody := `{"name":"magpie","preset":"magpie","api_key":"` + apiKey + `",
	  "allow_private_upstream":true,
	  "endpoints":[{"protocol":"openai","base_url":"` + base + `"}],
	  "models":["deepseek/deepseek-chat"]}`
	resp := adminRequest(t, http.MethodPost, gw.URL+"/admin/api/instances", createBody)
	if resp.StatusCode != http.StatusCreated {
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		t.Fatalf("create magpie = %d %s", resp.StatusCode, body)
	}
	created := decodeInstance(t, resp)
	if created.Source != "builtin" || created.Preset != "magpie" {
		t.Fatalf("created = %+v", created)
	}
	if len(created.Endpoints) != 1 || created.Endpoints[0].BaseURL != base {
		t.Fatalf("endpoints = %+v", created.Endpoints)
	}

	// The model list is fetched from the submitted address.
	resp = adminRequest(t, http.MethodPost, gw.URL+"/admin/api/preset-models",
		`{"preset":"magpie","api_key":"`+apiKey+`","allow_private_upstream":true,
		  "endpoints":[{"protocol":"openai","base_url":"`+base+`"}]}`)
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("preset models = %d", resp.StatusCode)
	}
	var view presetModelsView
	if err := json.NewDecoder(resp.Body).Decode(&view); err != nil {
		t.Fatal(err)
	}
	if gotPath != "/v1/models" {
		t.Fatalf("model list path = %q", gotPath)
	}
	if len(view.Models) != 2 || view.Models[0].ID != "deepseek/deepseek-chat" {
		t.Fatalf("models = %+v", view.Models)
	}
	if !strings.Contains(view.Warning, "magpie") {
		t.Fatalf("warning = %q", view.Warning)
	}
}

// TestMagpiePresetRequiresPrivateOptIn keeps the admin API from silently
// accepting the compiled loopback default.
func TestMagpiePresetRequiresPrivateOptIn(t *testing.T) {
	t.Parallel()
	gw, _, _ := setup(t, nil, func(w http.ResponseWriter, r *http.Request) {}, []string{"k"})
	resp := adminRequest(t, http.MethodPost, gw.URL+"/admin/api/instances",
		`{"name":"magpie","preset":"magpie","api_key":"k",
		  "models":["deepseek/deepseek-chat"]}`)
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest ||
		!strings.Contains(string(body), "allow_private_upstream") {
		t.Fatalf("create without opt-in = %d %s", resp.StatusCode, body)
	}
}

// TestPresetModelsRefusesPrivateDNSWithoutOptIn covers the host whose name
// reads as public but resolves to loopback. The spelling check lets it
// through; only the dial can tell, so the model-list query must use the same
// guarded client as an instance test.
func TestPresetModelsRefusesPrivateDNSWithoutOptIn(t *testing.T) {
	// The stub replaces the process resolver, so this test must not run in
	// parallel with anything that resolves a name.
	privateDNSStub(t)
	gw, _, _, srv := setupConfigServer(t, nil, func(w http.ResponseWriter, r *http.Request) {}, []string{"k"}, nil)
	srv.forwarder.SetBlockPrivate(true)

	apiKey := testAPIKey("TEST_MAGPIE_API_KEY", "magpie-key")
	var hits atomic.Int32
	magpie := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"data":[{"id":"deepseek/deepseek-chat"}]}`)
	}))
	t.Cleanup(magpie.Close)
	_, port, err := net.SplitHostPort(strings.TrimPrefix(magpie.URL, "http://"))
	if err != nil {
		t.Fatal(err)
	}
	body := fmt.Sprintf(`{"preset":"magpie","api_key":"%s","allow_private_upstream":%t,
		"endpoints":[{"protocol":"openai","base_url":"http://magpie.lan:%s/v1"}]}`, apiKey, false, port)

	refused := adminRequest(t, http.MethodPost, gw.URL+"/admin/api/preset-models", body)
	defer refused.Body.Close()
	var view presetModelsView
	if err := json.NewDecoder(refused.Body).Decode(&view); err != nil {
		t.Fatal(err)
	}
	if refused.StatusCode != http.StatusOK || len(view.Models) != 0 {
		t.Fatalf("private host without opt-in: status = %d, models = %+v", refused.StatusCode, view.Models)
	}
	if !strings.Contains(view.Warning, "查询失败") {
		t.Fatalf("warning = %q", view.Warning)
	}
	if hits.Load() != 0 {
		t.Fatalf("the gateway reached a loopback address %d time(s) without opt-in", hits.Load())
	}

	// The explicit opt-in lifts the guard for this one query.
	body = fmt.Sprintf(`{"preset":"magpie","api_key":"%s","allow_private_upstream":%t,
		"endpoints":[{"protocol":"openai","base_url":"http://magpie.lan:%s/v1"}]}`, apiKey, true, port)
	allowed := adminRequest(t, http.MethodPost, gw.URL+"/admin/api/preset-models", body)
	defer allowed.Body.Close()
	view = presetModelsView{}
	if err := json.NewDecoder(allowed.Body).Decode(&view); err != nil {
		t.Fatal(err)
	}
	if len(view.Models) != 1 || view.Models[0].ID != "deepseek/deepseek-chat" {
		t.Fatalf("models = %+v, warning = %q", view.Models, view.Warning)
	}
	if hits.Load() != 1 {
		t.Fatalf("calls with opt-in = %d, want 1", hits.Load())
	}
}

// privateDNSStub resolves every name to 127.0.0.1 through a DNS server on
// loopback, and restores the process resolver when the test ends.
func privateDNSStub(t *testing.T) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go serveDNS(conn)
		}
	}()
	old := net.DefaultResolver
	net.DefaultResolver = &net.Resolver{
		PreferGo: true,
		Dial: func(ctx context.Context, _, _ string) (net.Conn, error) {
			var d net.Dialer
			return d.DialContext(ctx, "tcp", ln.Addr().String())
		},
	}
	t.Cleanup(func() {
		net.DefaultResolver = old
		_ = ln.Close()
	})
}

// serveDNS answers the length-prefixed queries of a DNS-over-TCP connection:
// an A lookup gets 127.0.0.1, every other type is answered without records.
func serveDNS(conn net.Conn) {
	defer conn.Close()
	for {
		var framed [2]byte
		if _, err := io.ReadFull(conn, framed[:]); err != nil {
			return
		}
		query := make([]byte, binary.BigEndian.Uint16(framed[:]))
		if _, err := io.ReadFull(conn, query); err != nil {
			return
		}
		if len(query) < 14 {
			return
		}
		// The question ends after the root label, QTYPE and QCLASS. The
		// records a client adds behind it (EDNS) are not echoed.
		end := 12
		for end < len(query) && query[end] != 0 {
			end += int(query[end]) + 1
		}
		if end+5 > len(query) {
			return
		}
		end += 5
		response := append([]byte(nil), query[:end]...)
		response[2], response[3] = 0x81, 0x80                 // response, recursion desired and available
		response[7] = 0                                       // ANCOUNT
		response[9] = 0                                       // NSCOUNT
		response[11] = 0                                      // ARCOUNT
		if binary.BigEndian.Uint16(query[end-4:end-2]) == 1 { // A
			response[7] = 1
			response = append(response,
				0xc0, 0x0c, // the name of the question
				0x00, 0x01, // type A
				0x00, 0x01, // class IN
				0x00, 0x00, 0x00, 0x3c, // TTL 60s
				0x00, 0x04, // RDLENGTH
				127, 0, 0, 1)
		}
		binary.BigEndian.PutUint16(framed[:], uint16(len(response)))
		if _, err := conn.Write(framed[:]); err != nil {
			return
		}
		if _, err := conn.Write(response); err != nil {
			return
		}
	}
}
