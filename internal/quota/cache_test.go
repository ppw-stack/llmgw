package quota

import (
	"context"
	"net/http"
	"sync"
	"testing"
	"time"
)

// An in-flight query must not write its stale report back after the entry has
// been invalidated, otherwise the console keeps showing the result of the old
// proxy or credentials for a whole TTL.
func TestInvalidateWinsOverInFlightReport(t *testing.T) {
	t.Parallel()

	now := time.UnixMilli(1795417200000)
	// The upstream blocks until the test releases it, so the report is
	// guaranteed to be in flight while Invalidate runs.
	released := make(chan struct{})
	release := make(chan struct{})
	var upstreamHit sync.WaitGroup
	upstreamHit.Add(1)
	client, _ := miniMaxCodeServer(t, func(w http.ResponseWriter, r *http.Request) {
		upstreamHit.Done()
		select {
		case <-release:
		case <-released:
		case <-time.After(5 * time.Second):
		}
		encodeJSON(t, w, map[string]any{
			"model_remains": []map[string]any{{
				"model_name":                         "general",
				"current_interval_status":            1,
				"current_interval_remaining_percent": 58,
				"current_interval_end_time":          now.UnixMilli(),
			}},
			"base_resp": map[string]any{"status_code": 0},
		})
	})

	svc := NewServiceWithClient(client, time.Minute)
	target := Target{
		ID:       9,
		Name:     "minimax-code-inflight",
		PresetID: "minimax-code",
		APIKey:   "sk-test-placeholder",
	}

	done := make(chan Report, 1)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	t.Cleanup(cancel)
	go func() {
		done <- svc.Report(ctx, target)
	}()

	// Wait for the upstream request to be in flight.
	upstreamHit.Wait()

	// Invalidate runs while the query is in flight. It may wait for the
	// per-instance lock, so the upstream is released from another goroutine
	// to let the in-flight query finish.
	go func() {
		time.Sleep(50 * time.Millisecond)
		close(released)
	}()
	svc.Invalidate(target.ID)

	<-done

	// The invalidated entry must not come back.
	if _, ok := svc.cache.get(target.ID, svc.ttl); ok {
		t.Fatal("the invalidated report was written back by the in-flight query")
	}
}
