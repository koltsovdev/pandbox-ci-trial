package httpapi

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"testing/synctest"
	"time"

	"github.com/koltsovdev/pandbox/internal/session"
)

type provisioningWait func(context.Context, string, func(session.Record) bool) (session.Record, bool, error)

// Service startup and workspace startup are sequential production operations.
// Bound each independently, inside the caller's absolute scenario deadline.
// Retries and heartbeat writes do not extend either phase deadline.
func waitPreparedMongoReadiness(ctx context.Context, wait provisioningWait, id string) (session.Record, error) {
	phases := []struct {
		name  string
		ready func(session.Record) bool
	}{
		{"mongo_service", func(r session.Record) bool {
			for _, service := range r.Lifecycle.Provision.Spec.ServiceSteps {
				if service.ID == "mongo" && service.Ready {
					return true
				}
			}
			return false
		}},
		{"workspace_runtime", func(r session.Record) bool { return r.Status == session.StateReady }},
	}
	var record session.Record
	for _, phase := range phases {
		phaseCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
		started := time.Now()
		observed, done, err := wait(phaseCtx, id, func(r session.Record) bool {
			return r.Status == session.StateFailed || phase.ready(r)
		})
		contextErr := phaseCtx.Err()
		cancel()
		if err != nil || !done || observed.Status == session.StateFailed {
			return observed, fmt.Errorf("phase=%s elapsed=%s status=%s step=%s retry=%s done=%v wait_error=%v context_error=%v", phase.name, time.Since(started), observed.Status, observed.Lifecycle.Provision.Step, observed.Lifecycle.Retry.Reason, done, err, contextErr)
		}
		record = observed
	}
	return record, nil
}

func TestPreparedMongoReadinessBudgets(t *testing.T) {
	for _, tc := range []struct {
		name                    string
		serviceAt, readyAt      time.Duration
		parentBudget, wantAfter time.Duration
		fail                    bool
		wantError               bool
	}{
		{"slow_service_does_not_consume_runtime_budget", 18 * time.Second, 23 * time.Second, 45 * time.Second, 23 * time.Second, false, false},
		{"service_stall_is_bounded", 21 * time.Second, 24 * time.Second, 45 * time.Second, 20 * time.Second, false, true},
		{"runtime_stall_is_bounded_despite_retries", 2 * time.Second, 30 * time.Second, 45 * time.Second, 22 * time.Second, false, true},
		{"parent_deadline_is_preserved", 8 * time.Second, 15 * time.Second, 12 * time.Second, 12 * time.Second, false, true},
		{"terminal_failure_is_immediate", 3 * time.Second, 4 * time.Second, 45 * time.Second, 3 * time.Second, true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				started := time.Now()
				ctx, cancel := context.WithTimeout(t.Context(), tc.parentBudget)
				defer cancel()
				wait := func(ctx context.Context, _ string, predicate func(session.Record) bool) (session.Record, bool, error) {
					ticker := time.NewTicker(time.Second)
					defer ticker.Stop()
					for {
						elapsed := time.Since(started)
						r := session.Record{Status: session.StateProvisioning}
						// New retry revisions are not confirmed service/runtime readiness.
						r.Lifecycle.Revision = int64(elapsed / time.Second)
						if elapsed >= tc.serviceAt {
							r.Lifecycle.Provision.Spec.ServiceSteps = []session.FrozenServiceStep{{ID: "mongo", Ready: true}}
							if tc.fail {
								r.Status = session.StateFailed
							}
						}
						if !tc.fail && elapsed >= tc.readyAt {
							r.Status = session.StateReady
						}
						if ctx.Err() != nil {
							return r, false, nil
						}
						if predicate(r) {
							return r, true, nil
						}
						select {
						case <-ctx.Done():
							return r, false, nil
						case <-ticker.C:
						}
					}
				}
				record, err := waitPreparedMongoReadiness(ctx, wait, "fixture")
				if (err != nil) != tc.wantError {
					t.Fatalf("readiness error=%v, want error=%v", err, tc.wantError)
				}
				if !tc.wantError && record.Status != session.StateReady {
					t.Fatalf("accepted non-ready record: %s", record.Status)
				}
				if elapsed := time.Since(started); elapsed != tc.wantAfter {
					t.Fatalf("elapsed=%s, want %s", elapsed, tc.wantAfter)
				}
			})
		})
	}
}

func TestPreparedMongoReadinessPreservesCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	calls := 0
	wait := func(ctx context.Context, _ string, _ func(session.Record) bool) (session.Record, bool, error) {
		calls++
		if !errors.Is(ctx.Err(), context.Canceled) {
			t.Fatalf("cancellation was detached: %v", ctx.Err())
		}
		return session.Record{}, false, nil
	}
	if _, err := waitPreparedMongoReadiness(ctx, wait, "fixture"); err == nil || calls != 1 {
		t.Fatalf("canceled readiness: error=%v calls=%d", err, calls)
	}
}
