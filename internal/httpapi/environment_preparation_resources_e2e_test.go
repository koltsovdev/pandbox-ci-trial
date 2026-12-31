//go:build e2e

package httpapi

import (
	"context"
	"fmt"
	"net/http"
	"testing"
	"time"

	"github.com/koltsovdev/pandbox/internal/installation"
)

func watchPreparationReadiness(t *testing.T, ctx context.Context, baseURL string, manager *installation.Manager) func() {
	t.Helper()
	ctx, stop := context.WithCancel(ctx)
	initial := manager.Authority()
	type observation struct {
		checks int
		err    error
	}
	done := make(chan observation, 1)
	go func() {
		var result observation
		defer func() { done <- result }()
		ticker := time.NewTicker(time.Second)
		defer ticker.Stop()
		client := &http.Client{Timeout: 2 * time.Second}
		defer client.CloseIdleConnections()
		for {
			req, err := http.NewRequestWithContext(ctx, http.MethodGet, baseURL+"/ready", nil)
			if err != nil {
				result.err = err
				return
			}
			response, err := client.Do(req)
			if err != nil {
				if ctx.Err() == nil {
					result.err = err
				}
				return
			}
			_ = response.Body.Close()
			if response.StatusCode != http.StatusOK || manager.MutationContext().Err() != nil {
				result.err = fmt.Errorf("/ready=%d, lease=%v", response.StatusCode, manager.Err())
				return
			}
			result.checks++
			select {
			case <-ticker.C:
			case <-ctx.Done():
				return
			}
		}
	}()
	return func() {
		stop()
		observed := <-done
		current := manager.Authority()
		if observed.err != nil || observed.checks < 2 || manager.Err() != nil || current.Generation != initial.Generation || current.Revision <= initial.Revision {
			t.Errorf("preparation readiness and lease: checks=%d HTTP error=%v lease error=%v authority=%+v -> %+v",
				observed.checks, observed.err, manager.Err(), initial, current)
		}
		t.Logf("PANDBOX_PREPARATION_READINESS http_checks=%d lease_generation=%d lease_renewals=%d", observed.checks, current.Generation, current.Revision-initial.Revision)
	}
}
