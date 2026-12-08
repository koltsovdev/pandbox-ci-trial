package workspace

import (
	"context"
	"fmt"
	"github.com/koltsovdev/pandbox/internal/diagnostics"
	"log/slog"
	"time"
)

func (m *Manager) observeIntegration(ownerID string, owner *ownerProjection, stage, outcome string, err error) {
	status := CodexConnectionStatus{}
	if owner.snapshot.Integrations != nil {
		status = owner.snapshot.Integrations.Codex
	}
	signature := fmt.Sprint(outcome, "/", status.Generation, "/", status.InstanceID, "/", status.RecoveryReason, "/", status.State, "/", diagnostics.ConnectionReason(status.Reason), "/", owner.snapshot.SourceHealth["integrations"])
	emit, suppressed, previous := m.connectionDiagnostics.Allow(ownerID+":"+stage, signature+"/"+diagnostics.ErrorSignature(err))
	if !emit {
		return
	}
	attrs := []slog.Attr{slog.String("event", "codex_workspace_refresh"), slog.String("runtime_incarnation", diagnostics.ID(status.InstanceID)), slog.String("recovery_reason", diagnostics.ID(status.RecoveryReason)), slog.String("owner_id", diagnostics.ID(ownerID)), slog.String("stage", stage), slog.String("outcome", outcome), slog.String("previous_observation", previous), slog.Uint64("suppressed_count", suppressed), slog.String("state", diagnostics.ConnectionState(status.State)), slog.String("reason_code", diagnostics.ConnectionReason(status.Reason)), slog.String("connection_generation", diagnostics.ID(status.Generation)), slog.Int64("runtime_auth_revision", status.RuntimeRevision), slog.Int64("persisted_connection_revision", status.Revision), slog.Int64("credential_revision", status.CredentialRevision), slog.Uint64("workspace_sequence", owner.sequence), slog.String("source_health", owner.snapshot.SourceHealth["integrations"]), slog.Time("last_observed_at", owner.snapshot.SourceObservedAt["integrations"])}
	if owner.integrations != nil {
		attrs = append(attrs, slog.Time("started_at", owner.integrations.started), slog.Time("completed_at", time.Now()), slog.Duration("duration_ms", time.Since(owner.integrations.started)))
	}
	level := slog.LevelInfo
	if err != nil {
		level = slog.LevelWarn
		attrs = append(attrs, diagnostics.ErrorAttrs(err)...)
	}
	slog.Default().LogAttrs(context.Background(), level, "Workspace integration observation", attrs...)
}
