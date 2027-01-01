package integrations

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"syscall"
	"time"

	"github.com/koltsovdev/pandbox/internal/credentials"
	"github.com/koltsovdev/pandbox/internal/diagnostics"
	appRuntime "github.com/koltsovdev/pandbox/internal/runtime"
)

// ConnectionLogAttrs is a metadata-only view; runtime and persisted revisions
// deliberately have different names. No account or credential payload is logged.
func ConnectionLogAttrs(status CodexConnectionStatus) []slog.Attr {
	attrs := []slog.Attr{slog.String("runtime_incarnation", diagnostics.ID(status.InstanceID)), slog.String("recovery_reason", diagnostics.ID(status.RecoveryReason)), slog.String("state", diagnostics.ConnectionState(status.State)), slog.String("reason_code", diagnostics.ConnectionReason(status.Reason)), slog.String("connection_generation", diagnostics.ID(status.Generation)), slog.Int64("persisted_connection_revision", status.Revision), slog.Int64("runtime_auth_revision", status.RuntimeRevision), slog.Int64("credential_revision", status.CredentialRevision), slog.Int64("fresh_for_ms", status.FreshForMS)}
	for key, value := range map[string]*time.Time{"checked_at": status.CheckedAt, "last_success_at": status.LastSuccessAt, "fresh_until": status.FreshUntil, "access_expires_at": status.AccessExpiresAt} {
		if value != nil {
			attrs = append(attrs, slog.Time(key, *value))
		}
	}
	if status.CheckedAt != nil {
		attrs = append(attrs, slog.Int64("observation_age_ms", time.Since(*status.CheckedAt).Milliseconds()))
	}
	return attrs
}
func (s *Service) connectionObservation(ctx context.Context, key, event, signature string, attrs []slog.Attr, err error) {
	s.observation(ctx, "Codex connection diagnostic", key, event, signature, attrs, err)
}

func (s *Service) observation(ctx context.Context, message, key, event, signature string, attrs []slog.Attr, err error) {
	emit, suppressed, previous := s.connectionDiagnostics.Allow(key, signature+"/"+connectionFailureSignature(err))
	if !emit {
		return
	}
	attrs = append(attrs, slog.String("http_request_id", diagnostics.RequestID(ctx)), slog.String("event", event), slog.String("previous_observation", previous), slog.Uint64("suppressed_count", suppressed))
	level := slog.LevelInfo
	if err != nil {
		level = slog.LevelWarn
		attrs = append(attrs, connectionErrorAttrs(err)...)
	}
	s.logger.LogAttrs(ctx, level, message, attrs...)
}
func (s *Service) replaceCodexConnection(ctx context.Context, ownerID string, previous storedCodexConnection, next codexConnectionMetadata) (storedCodexConnection, credentials.WriteOutcome, error) {
	return s.writeCodexConnection(ctx, ownerID, codexConnectionUpdate{previous: previous, next: next})
}

type codexConnectionUpdate struct {
	previous      storedCodexConnection
	next          codexConnectionMetadata
	healthFailure error
}

type codexConnectionWrite struct {
	result  storedCodexConnection
	outcome credentials.WriteOutcome
	err     error
	start   time.Time
}

func (s *Service) writeCodexConnection(ctx context.Context, ownerID string, update codexConnectionUpdate) (storedCodexConnection, credentials.WriteOutcome, error) {
	write := codexConnectionWrite{start: time.Now()}
	write.result, write.outcome, write.err = s.connections.replace(ctx, ownerID, update.previous, update.next)
	s.observeCodexConnectionWrite(ctx, ownerID, update, write)
	if write.err != nil && !errors.Is(write.err, credentials.ErrInvalidInput) &&
		!errors.Is(write.err, credentials.ErrNotFound) && !errors.Is(write.err, credentials.ErrWriteRejected) {
		if record, confirmed := s.confirmCodexRecoveryBlock(ownerID, update.previous.Metadata, write.result.Metadata); confirmed {
			write.result.Record = record
			write.outcome, write.err = credentials.WriteApplied, nil
			s.observeCodexConnectionWrite(ctx, ownerID, update, write)
		}
	}
	return write.result, write.outcome, write.err
}

func (s *Service) observeCodexConnectionWrite(ctx context.Context, ownerID string, update codexConnectionUpdate, write codexConnectionWrite) {
	previous, next := update.previous, update.next
	result, outcome, err, start := write.result, write.outcome, write.err, write.start
	if err == nil && outcome == credentials.WriteApplied {
		update.next = result.Metadata
		s.logCodexHealthTransition(ctx, ownerID, update)
		s.notifyWorkspace(ownerID)
	}
	label := "conflict"
	if outcome == credentials.WriteApplied {
		label = "applied"
	}
	if err != nil {
		label = "error"
	}
	attrs := []slog.Attr{slog.String("owner_id", diagnostics.ID(ownerID)), slog.String("stage", "persistence"), slog.String("operation_id", diagnostics.ID(next.OperationID)), slog.Int64("manager_generation", next.ManagerGeneration), slog.String("container_id", diagnostics.ID(next.ContainerID)), slog.String("outcome", label), slog.String("phase", string(next.Phase)), slog.String("step", string(next.Step)), slog.Time("started_at", start), slog.Time("completed_at", time.Now()), slog.Duration("duration_ms", time.Since(start)), slog.Int64("previous_persisted_connection_revision", previous.Metadata.Revision), slog.Int64("candidate_connection_revision", result.Metadata.Revision)}
	cleanupSignature := fmt.Sprint("/volumes-", len(next.DisposableVolumes))
	if next.Phase == connectionClosing {
		cleanup := "intent_retained"
		if next.Step == stepClearProjection || next.Step == stepDeleteConnection {
			cleanup = "confirmed"
		}
		attrs = append(attrs, slog.String("cleanup_outcome", cleanup), slog.Int("disposable_volume_count", len(next.DisposableVolumes)))
	}
	recoverySignature := ""
	if next.Recovery != nil {
		r := next.Recovery
		recoverySignature = fmt.Sprint("/", r.Step, "/", r.StopConfirmed, "/", r.BlockedReason)
		attrs = append(attrs, slog.String("recovery_step", diagnostics.ID(r.Step)), slog.String("recovery_trigger_reason", diagnostics.ID(r.Reason)), slog.String("predecessor_container_id", diagnostics.ID(r.Predecessor.ContainerID)), slog.String("candidate_container_id", diagnostics.ID(next.ContainerID)), slog.Bool("private_home_preserved", next.PrivateHome != nil), slog.Bool("predecessor_stop_confirmed", r.StopConfirmed), slog.String("expected_runtime_contract", appRuntime.ContractDigestForRole(appRuntime.RoleLogin)), slog.String("observed_runtime_contract", diagnostics.ID(r.Predecessor.RuntimeContract)), slog.String("candidate_image_id", diagnostics.ID(next.Image)))
	}
	if next.PrivateHome != nil {
		attrs = append(attrs, slog.String("engine_id", diagnostics.ID(next.PrivateHome.EngineID)), slog.String("volume_id", diagnostics.ID(next.PrivateHome.Volume)))
	}
	if previous.Metadata.Recovery != nil && next.Recovery == nil {
		attrs = append(attrs, slog.Bool("predecessor_retired", true), slog.String("predecessor_container_id", diagnostics.ID(previous.Metadata.Recovery.Predecessor.ContainerID)))
	}
	observed := previous.Metadata
	if outcome == credentials.WriteApplied && err == nil {
		observed = result.Metadata
	}
	status := codexConnectionReadStatus(observed, time.Now().UTC())
	attrs = append(attrs, ConnectionLogAttrs(status)...)
	s.connectionObservation(ctx, ownerID+":persist", "codex_connection_persistence", fmt.Sprint(next.Generation, "/", next.Phase, "/", next.Step, "/", label, "/", status.State, "/", diagnostics.ConnectionReason(status.Reason), recoverySignature, cleanupSignature), attrs, err)
}

const ownerReadPinnedBridgeStage = "bridge_open_pinned"

type ownerReadTrace struct {
	start, timeStage time.Time
	metadata         codexConnectionMetadata
	attributes       []slog.Attr
	stages           []ownerReadStage
	failure          error
}
type ownerReadStage struct {
	name       string
	start, end time.Time
	err        error
}

func newOwnerReadTrace(metadata codexConnectionMetadata) *ownerReadTrace {
	now := time.Now()
	return &ownerReadTrace{start: now, timeStage: now, metadata: metadata}
}
func (t *ownerReadTrace) recordStage(name string, err error) {
	now := time.Now()
	t.stages = append(t.stages, ownerReadStage{name, t.timeStage, now, err})
	t.timeStage = now
}
func (t *ownerReadTrace) stage(name string, err error) {
	t.recordStage(name, err)
	if err != nil {
		t.failure = err
	}
}
func (s *Service) logOwnerRead(ctx context.Context, t *ownerReadTrace, status CodexConnectionStatus) {
	signature := fmt.Sprint(t.metadata.Generation, "/", status.State, "/", diagnostics.ConnectionReason(status.Reason), "/", status.CredentialRevision)
	for _, stage := range t.stages {
		if stage.err != nil {
			signature += "/" + stage.name + "/" + connectionFailureSignature(stage.err)
		}
	}
	emit, suppressed, previous := s.connectionDiagnostics.Allow(t.metadata.SessionID+":owner_read", signature)
	if !emit {
		return
	}
	s.mu.Lock()
	managerGeneration := s.managerGeneration
	s.mu.Unlock()
	copy := status
	copy.RuntimeRevision = status.Revision
	copy.Revision = t.metadata.Revision
	attrs := append(ConnectionLogAttrs(copy), slog.String("http_request_id", diagnostics.RequestID(ctx)), slog.String("owner_id", diagnostics.ID(diagnostics.OwnerID(ctx))), slog.String("container_id", diagnostics.ID(t.metadata.ContainerID)), slog.Int64("manager_generation", managerGeneration), slog.Int64("connection_manager_generation", t.metadata.ManagerGeneration), slog.String("event", "codex_owner_read"), slog.String("operation_id", diagnostics.ID(t.metadata.OperationID)), slog.String("sandbox_id", diagnostics.ID(t.metadata.SessionID)), slog.String("connection_generation", diagnostics.ID(t.metadata.Generation)), slog.Uint64("suppressed_count", suppressed), slog.String("previous_observation", previous))
	attrs = append(attrs, t.attributes...)
	for _, stage := range t.stages {
		fields := append([]slog.Attr{}, attrs...)
		fields = append(fields, slog.String("stage", stage.name), slog.Time("started_at", stage.start), slog.Time("completed_at", stage.end), slog.Duration("duration_ms", stage.end.Sub(stage.start)), slog.String("outcome", "completed"))
		level := slog.LevelInfo
		if stage.err != nil {
			if t.failure != nil {
				level = slog.LevelWarn
			}
			fields = append(fields, slog.String("outcome", "failed"))
			fields = append(fields, connectionErrorAttrs(stage.err)...)
		}
		s.logger.LogAttrs(ctx, level, "Codex owner status boundary", fields...)
	}
	attrs = append(attrs, slog.String("stage", "complete"), slog.Time("started_at", t.start), slog.Time("completed_at", time.Now()), slog.Duration("duration_ms", time.Since(t.start)))
	level := slog.LevelInfo
	if t.failure != nil {
		level = slog.LevelWarn
		attrs = append(attrs, connectionErrorAttrs(t.failure)...)
	}
	s.logger.LogAttrs(ctx, level, "Codex owner status observation", attrs...)
}

func connectionErrorAttrs(err error) []slog.Attr {
	attrs := diagnostics.ErrorAttrs(err)
	classification := "operation_failed"
	switch {
	case errors.Is(err, appRuntime.ErrSandboxIdentityMismatch):
		classification = "owner_identity_mismatch"
	case errors.Is(err, errCodexOwnerResponseMismatch):
		classification = "response_request_mismatch"
	case errors.Is(err, appRuntime.ErrSandboxContainerMissing):
		classification = "owner_missing"
	case errors.Is(err, appRuntime.ErrSandboxContainerStopped):
		classification = "owner_stopped"
	case errors.Is(err, context.DeadlineExceeded):
		classification = "deadline_exceeded"
	case errors.Is(err, context.Canceled):
		classification = "canceled"
	case errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, syscall.ECONNRESET):
		classification = "runtime_transport_closed"
	}
	var incompatible *appRuntime.RuntimeIncompatibility
	if errors.As(err, &incompatible) {
		classification = "runtime_incompatible"
		reason := "unrecognized_code"
		switch incompatible.ReasonCode {
		case "unsupported_protocol", "unsupported_contract", "runtime_contract_missing":
			reason = incompatible.ReasonCode
		}
		attrs = append(attrs, slog.String("runtime_compatibility_reason", reason))
	}
	var agent *appRuntime.AgentError
	if errors.As(err, &agent) {
		classification = "runtime_rejected"
		attrs = append(attrs, slog.String("runtime_error_code", safeRuntimeErrorCode(agent.Code)), slog.Bool("retryable", agent.Retryable))
	}
	return append(attrs, slog.String("failure_class", classification))
}
func safeRuntimeErrorCode(code string) string {
	switch code {
	case "unsupported_operation", "invalid_request", "unauthorized", "unavailable", "runtime_stopping", "stale_runtime", "stale_runtime_incarnation", "runtime_identity_mismatch", "runtime_contract_mismatch", "request_canceled", "request_timeout", "operation_not_succeeded", "internal_error", "transport_eof", "invalid_authority", "stale_manager", "runtime_error":
		return code
	default:
		return "unrecognized_code"
	}
}

func connectionFailureSignature(err error) string {
	if err == nil {
		return ""
	}
	signature := diagnostics.ErrorSignature(err)
	for _, attr := range connectionErrorAttrs(err) {
		switch attr.Key {
		case "failure_class", "runtime_compatibility_reason", "runtime_error_code", "retryable":
			signature += fmt.Sprint(attr)
		}
	}
	return signature
}
