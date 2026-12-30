package quota

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/pw/llmgw/internal/netproxy"
	"github.com/pw/llmgw/internal/preset"
)

// The kinds of quota endpoint the gateway knows how to read.
const (
	// KindMiniMaxCode identifies quota requests for the MiniMax Code endpoint.
	KindMiniMaxCode = "minimax-code"
	// KindTrae identifies quota requests for the Trae CN endpoint.
	KindTrae = "trae"
	// KindLoomy identifies quota requests for the Loomy (讯飞) endpoint.
	KindLoomy = "loomy"
	// KindAtomCode identifies quota requests for the AtomCode (AtomGit) endpoint.
	KindAtomCode = "atomcode"
	// KindAutoClawCN identifies quota requests for the AutoClaw CN endpoint.
	KindAutoClawCN = "autoclaw-cn"
)

// HTTPError is an upstream answer that is not a successful one.
type HTTPError struct {
	// Status is the HTTP status the vendor answered with.
	Status int
	// Detail is a short excerpt of the upstream body. It never contains the
	// upstream key.
	Detail string
}

func (e *HTTPError) Error() string {
	return fmt.Sprintf("quota endpoint answered %d: %s", e.Status, e.Detail)
}

// Client queries the quota endpoints of the built-in providers.
type Client struct {
	// HTTP is the client used for the queries.
	HTTP *http.Client
	// ResolveURL rewrites the quota URL before the request. Tests use it to
	// point at a local server; production leaves it nil.
	ResolveURL func(string) string
}

// NewClient returns a client with the default timeout and per-request proxy
// support.
func NewClient() *Client {
	return &Client{
		HTTP: &http.Client{
			Timeout:   10 * time.Second,
			Transport: netproxy.NewTransport(),
		},
	}
}

// Fetch asks the vendor about the allowance windows of one subscription.
//
// It returns the windows and, for vendors that also publish a credits balance
// (MiniMax Code), that balance as a separate Credits value. Credits is nil
// for vendors without one.
func (c *Client) Fetch(ctx context.Context, spec preset.QuotaSpec, apiKey string, _ Credential) ([]Window, *Credits, error) {
	switch spec.Kind {
	case KindMiniMaxCode:
		return c.fetchMiniMaxCode(ctx, spec.URL, apiKey)
	case KindTrae:
		return c.fetchTrae(ctx, spec.URL, apiKey)
	case KindLoomy:
		return c.fetchLoomy(ctx, apiKey)
	case KindAtomCode:
		return c.fetchAtomCode(ctx, spec.URL, apiKey)
	case KindAutoClawCN:
		return c.fetchAutoClawCN(ctx, apiKey)
	default:
		return nil, nil, fmt.Errorf("unknown quota kind %q", spec.Kind)
	}
}

// sanitize removes the upstream key from a message and keeps it short, so an
// error can be shown in the console without leaking the credential.
func sanitize(msg, apiKey string) string {
	if apiKey != "" {
		msg = strings.ReplaceAll(msg, apiKey, "***")
	}
	msg = strings.TrimSpace(msg)
	if len(msg) > 200 {
		msg = msg[:200] + "…"
	}
	return msg
}

// clampPercent keeps a percentage inside 0 to 100.
func clampPercent(v float64) float64 {
	if v < 0 {
		return 0
	}
	if v > 100 {
		return 100
	}
	return v
}
