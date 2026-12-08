package integrations

import (
	"context"
	"log/slog"
	"sync"
	"time"

	"github.com/koltsovdev/pandbox/internal/diagnostics"
)

const (
	codexHealthConnected       = "connected"
	codexHealthUnavailable     = "unavailable"
	codexHealthTransitionEvent = "codex_connection_health_transition"
	codexHealthStatusFailure   = "status_unavailable"
)

// Only one Codex connection is configured per installation. Keep its outage
// while the same generation is checking, recovering, or awaiting sign-in.
// After a manager restart the last durable unavailable status can seed it.
type codexHealthDiagnostics struct {
	mu           sync.Mutex
	ownerID      string
	generation   string
	revision     int64
	outageReason *string
}

type codexHealthTransition struct {
	level          slog.Level
	previousState  string
	previousReason string
}

func (d *codexHealthDiagnostics) observe(ownerID string, previous, current CodexConnectionStatus, confirmsHealth bool) (codexHealthTransition, bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if ownerID != d.ownerID || current.Generation != d.generation {
		d.startGeneration(ownerID, previous, current)
	}
	if current.Revision <= d.revision {
		return codexHealthTransition{}, false
	}
	d.revision = current.Revision
	if !confirmsHealth {
		return codexHealthTransition{}, false
	}
	switch current.State {
	case codexHealthUnavailable:
		if d.outageReason == nil {
			d.outageReason = &current.Reason
			return codexHealthTransition{slog.LevelWarn, previous.State, previous.Reason}, true
		}
	case codexHealthConnected:
		if d.outageReason != nil {
			transition := codexHealthTransition{slog.LevelInfo, codexHealthUnavailable, *d.outageReason}
			d.outageReason = nil
			return transition, true
		}
	case "":
		// Leaving the configured connection, including an explicit Disconnect.
		d.outageReason = nil
	}
	return codexHealthTransition{}, false
}

func (d *codexHealthDiagnostics) startGeneration(ownerID string, previous, current CodexConnectionStatus) {
	d.ownerID, d.generation = ownerID, current.Generation
	d.revision, d.outageReason = 0, nil
	if previous.Generation == current.Generation && previous.State == codexHealthUnavailable {
		d.outageReason = &previous.Reason
	}
}

func committedCodexHealth(m codexConnectionMetadata) CodexConnectionStatus {
	status := CodexConnectionStatus{Generation: m.Generation, Revision: m.Revision, InstanceID: m.RuntimeIncarnation}
	if m.Phase == connectionRecovering && m.Acceptance == codexAcceptanceAccepted {
		return codexConnectionReadStatus(m, time.Time{})
	}
	if m.Phase == connectionActive && m.Health != nil {
		// Use the stored observation before any read-time freshness calculation.
		status = m.Health.Status
		status.Generation, status.InstanceID = m.Generation, m.RuntimeIncarnation
		status.RuntimeRevision, status.Revision = status.Revision, m.Revision
	}
	return status
}

// This runs immediately after a successful CAS, before notifying status readers.
func (s *Service) logCodexHealthTransition(ctx context.Context, ownerID string, update codexConnectionUpdate) {
	confirmedAt := time.Now().UTC()
	previous := committedCodexHealth(normalizeCodexConnection(update.previous.Metadata))
	status := committedCodexHealth(update.next)
	// A probe replaces the Health pointer. Other writes, such as a manager
	// claiming the record, can copy a verification without confirming it again.
	confirmsHealth := update.previous.Metadata.Health != update.next.Health || previous.State != status.State ||
		previous.Reason != status.Reason || previous.RecoveryReason != status.RecoveryReason
	if confirmsHealth && status.State == codexHealthConnected {
		status = codexConnectionReadStatus(update.next, confirmedAt)
	}
	if transition, emit := s.codexHealthDiagnostics.observe(ownerID, previous, status, confirmsHealth); emit {
		attrs := transition.logAttrs(ownerID, status, update, confirmedAt)
		s.logger.LogAttrs(ctx, transition.level, "Codex connection health changed", attrs...)
	}
}

func (transition codexHealthTransition) logAttrs(ownerID string, status CodexConnectionStatus, update codexConnectionUpdate, confirmedAt time.Time) []slog.Attr {
	attrs := append(ConnectionLogAttrs(status),
		slog.String("event", codexHealthTransitionEvent),
		slog.String("owner_id", diagnostics.ID(ownerID)),
		slog.String("operation_id", diagnostics.ID(update.next.OperationID)),
		slog.String("previous_reason_code", diagnostics.ConnectionReason(transition.previousReason)),
		slog.Time("confirmed_at", confirmedAt),
	)
	if transition.previousState != "" {
		attrs = append(attrs, slog.String("previous_state", diagnostics.ConnectionState(transition.previousState)))
	}
	if transition.level == slog.LevelWarn {
		if update.healthFailure != nil {
			attrs = append(attrs, connectionErrorAttrs(update.healthFailure)...)
		} else {
			attrs = append(attrs, slog.String("failure_class", codexHealthStatusFailure))
		}
	}
	return attrs
}
