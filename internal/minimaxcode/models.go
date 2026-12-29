package minimaxcode

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// ModelInfo describes one model returned by MiniMax Code's live model config.
type ModelInfo struct {
	ID   string
	Name string
}

// Region returns the query-string region code expected by MiniMax Code's
// /mavis/api/v1/models endpoint.
func (s Site) Region() string {
	if s.ID == "minimax-code-global" {
		return "en"
	}
	return "cn"
}

// ListModels queries MiniMax Code's live model list (/mavis/api/v1/models).
// It sends the access token when provided, and if the gateway refuses it with
// 401/403 it retries once unauthenticated, matching the desktop client.
func (c *Client) ListModels(ctx context.Context, site Site, access string) ([]ModelInfo, error) {
	access = strings.TrimSpace(access)
	models, status, err := c.fetchModelsOnce(ctx, site, access)
	if err == nil {
		return models, nil
	}
	if access != "" && (status == http.StatusUnauthorized || status == http.StatusForbidden) {
		models, _, retryErr := c.fetchModelsOnce(ctx, site, "")
		if retryErr == nil {
			return models, nil
		}
		return nil, retryErr
	}
	return nil, err
}

func (c *Client) fetchModelsOnce(ctx context.Context, site Site, access string) ([]ModelInfo, int, error) {
	reqCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()

	u, err := url.Parse(site.LLM + "/mavis/api/v1/models")
	if err != nil {
		return nil, 0, fmt.Errorf("parse minimax code models url: %w", err)
	}
	q := u.Query()
	q.Set("region", site.Region())
	q.Set("buildEnv", "prod")
	u.RawQuery = q.Encode()

	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, c.resolve(u.String()), nil)
	if err != nil {
		return nil, 0, fmt.Errorf("build minimax code models request: %w", err)
	}
	req.Header.Set("Accept", "application/json")
	if access != "" {
		req.Header.Set("Authorization", "Bearer "+access)
	}

	resp, err := c.noCrossHostClient(site).Do(req)
	if err != nil {
		return nil, 0, fmt.Errorf("query minimax code models: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return nil, resp.StatusCode, fmt.Errorf("minimax code models: HTTP %d", resp.StatusCode)
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 2<<20))
	if err != nil {
		return nil, resp.StatusCode, fmt.Errorf("read minimax code models: %w", err)
	}
	models, perr := parseModelList(raw)
	if perr != nil {
		return nil, resp.StatusCode, perr
	}
	return models, resp.StatusCode, nil
}

func parseModelList(raw []byte) ([]ModelInfo, error) {
	var body struct {
		Providers []struct {
			ProviderID string `json:"providerId"`
			Config     struct {
				Models     map[string]map[string]any `json:"models"`
				ModelOrder []string                  `json:"model_order"`
			} `json:"config"`
		} `json:"providers"`
	}
	if err := json.Unmarshal(raw, &body); err != nil {
		return nil, fmt.Errorf("decode minimax code models response: %w", err)
	}
	var chosen map[string]map[string]any
	var order []string
	for _, p := range body.Providers {
		if p.ProviderID == "minimax" && len(p.Config.Models) > 0 {
			chosen = p.Config.Models
			order = p.Config.ModelOrder
			break
		}
	}
	if len(chosen) == 0 {
		return nil, nil
	}
	seen := make(map[string]bool, len(chosen))
	out := make([]ModelInfo, 0, len(chosen))
	add := func(id string) {
		id = strings.TrimSpace(id)
		if id == "" || seen[id] {
			return
		}
		d, ok := chosen[id]
		if !ok || d == nil {
			return
		}
		seen[id] = true
		name, _ := d["name"].(string)
		name = strings.TrimSpace(name)
		if name == "" {
			name = id
		}
		out = append(out, ModelInfo{ID: id, Name: name})
	}
	for _, id := range order {
		add(id)
	}
	for id := range chosen {
		add(id)
	}
	return out, nil
}
