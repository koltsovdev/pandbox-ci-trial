package diagnostics

import (
	"context"
	"sync"
	"time"
)

const unchangedObservationWindow = 30 * time.Second
const maximumObservationKeys = 128

// Window bounds diagnostic memory and coalesces unchanged background observations.
// It never controls a business operation or its retry schedule.
type Window struct {
	// Configure before first use. Zero values retain the background defaults.
	QuietPeriod time.Duration
	MaxKeys     int
	mu          sync.Mutex
	entries     map[string]observation
}
type observation struct {
	signature  string
	at         time.Time
	suppressed uint64
}

func (w *Window) Allow(key, signature string) (bool, uint64, string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.entries == nil {
		w.entries = map[string]observation{}
	}
	previous, ok := w.entries[key]
	quietPeriod := w.QuietPeriod
	if quietPeriod <= 0 {
		quietPeriod = unchangedObservationWindow
	}
	maximumKeys := w.MaxKeys
	if maximumKeys <= 0 {
		maximumKeys = maximumObservationKeys
	}
	if ok && previous.signature == signature && time.Since(previous.at) < quietPeriod {
		previous.suppressed++
		w.entries[key] = previous
		return false, 0, previous.signature
	}
	if !ok && len(w.entries) >= maximumKeys {
		for id := range w.entries {
			delete(w.entries, id)
			break
		}
	}
	w.entries[key] = observation{signature: signature, at: time.Now()}
	return true, previous.suppressed, previous.signature
}

// ConnectionReason accepts protocol reason codes, never arbitrary provider text.
func ConnectionReason(value string) string {
	switch value {
	case "owner_recovering", "owner_recovery_blocked", "owner_instance_superseded", "credential_invalid", "refresh_unconfirmed", "refresh_rejected", "access_expired", "account_changed", "owner_stopped", "projection_publication_timeout", "verification_timeout", "", "owner_unavailable", "verification_stale", "owner_generation_mismatch", "owner_status_unsupported", "owner_status_invalid", "owner_runtime_incompatible", "owner_missing", "connection_metadata_invalid", "migration_required", "disconnecting", "preparing_sign_in_environment", "owner_starting", "installing_codex", "waiting_for_sign_in", "login_finalization_pending", "owner_check_pending", "authorization_required_after_update", "authorization_rejected", "provider_rate_limited", "verification_unavailable", "awaiting_login", "awaiting_verification", "verification_pending", "status_unavailable", "not_connected", "auth_file_missing", "account_unavailable", "credential_publication_failed":
		return value
	default:
		return "unrecognized_reason"
	}
}
func ConnectionState(value string) string {
	switch value {
	case "connected", "checking", "unavailable", "reconnect_required", "not_connected":
		return value
	default:
		return "unrecognized_state"
	}
}

type requestIDKey struct{}

type failureObserverKey struct{}

// WithFailureObserver marks a boundary whose caller exports and coalesces the
// structured error. Transport hooks still collect metadata, without a second
// unbounded error event. Unobserved callers retain their ordinary logging.
func WithFailureObserver(ctx context.Context) context.Context {
	return context.WithValue(ctx, failureObserverKey{}, true)
}
func HasFailureObserver(ctx context.Context) bool {
	value, _ := ctx.Value(failureObserverKey{}).(bool)
	return value
}

func WithRequestID(ctx context.Context, id string) context.Context {
	return context.WithValue(ctx, requestIDKey{}, id)
}
func RequestID(ctx context.Context) string {
	value, _ := ctx.Value(requestIDKey{}).(string)
	return value
}

type ownerIDKey struct{}

func WithOwnerID(ctx context.Context, id string) context.Context {
	return context.WithValue(ctx, ownerIDKey{}, id)
}
func OwnerID(ctx context.Context) string { value, _ := ctx.Value(ownerIDKey{}).(string); return value }
