//go:build e2e

package httpapi

import (
	"context"
	"time"

	"github.com/koltsovdev/pandbox/internal/execution"
)

// The HTTP fixture constructs services directly rather than running cmd/pandbox.
// Wire the same manager wake/deadline inputs used by its recovery loop, so the
// external consumer exercises durable scheduling without a client retry timer.
func startProviderRecoveryE2E(parent context.Context, service *execution.Service) func() {
	ctx, cancel := context.WithCancel(parent)
	done := make(chan struct{})
	wake := make(chan struct{}, 1)
	service.SetRecoveryNotifier(func() {
		select {
		case wake <- struct{}{}:
		default:
		}
	})
	go func() {
		defer close(done)
		timer := time.NewTimer(service.NextProviderWake(ctx))
		defer timer.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-wake:
			case <-timer.C:
			}
			attempt, stop := context.WithTimeout(ctx, 30*time.Second)
			_ = service.Reconcile(attempt)
			timer.Reset(service.NextProviderWake(attempt))
			stop()
		}
	}()
	return func() { service.SetRecoveryNotifier(nil); cancel(); <-done }
}
