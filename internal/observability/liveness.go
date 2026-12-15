package observability

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log/slog"
	"time"

	runtimeagent "github.com/koltsovdev/pandbox/runtime-agent"
)

const maxDiagnosticSnapshotParts = 4096

var snapshotBase64Bytes = base64.StdEncoding.EncodedLen(runtimeagent.PeriodicSnapshotBytes)

// All metadata is explicit. Provider observations never become supervisor facts.
type LivenessEvidence struct {
	ManagerGeneration   uint64 `json:"manager_generation,omitempty"`
	ManagerRevision     uint64 `json:"manager_revision,omitempty"`
	RequestedGeneration uint64 `json:"requested_generation,omitempty"`
	RequestedRevision   uint64 `json:"requested_revision,omitempty"`
	RemainingMillis     *int64 `json:"remaining_ms,omitempty"`

	PolicyRevision string     `json:"policy_revision,omitempty"`
	AcceptedAt     *time.Time `json:"accepted_at,omitempty"`
	Authority      string     `json:"authority"`
	Phase          string     `json:"phase,omitempty"`
	Boundary       string     `json:"boundary,omitempty"`
	Capability     string     `json:"capability,omitempty"`
	DiagnosticID   string     `json:"diagnostic_id,omitempty"`
	RequestID      string     `json:"request_id,omitempty"`
	ThreadID       string     `json:"thread_id,omitempty"`
	TurnID         string     `json:"turn_id,omitempty"`
	CellID         string     `json:"cell_id,omitempty"`
	OuterCallID    string     `json:"outer_call_id,omitempty"`
	NestedCallID   string     `json:"nested_call_id,omitempty"`
	ParentThreadID string     `json:"parent_thread_id,omitempty"`
	ChildThreadID  string     `json:"child_thread_id,omitempty"`
	ChildTurnID    string     `json:"child_turn_id,omitempty"`
	EdgeID         string     `json:"edge_id,omitempty"`
	RolloutID      string     `json:"rollout_id,omitempty"`
	Transport      string     `json:"transport,omitempty"`
	SourceSequence uint64     `json:"source_sequence,omitempty"`
	SourceOffset   int64      `json:"source_offset,omitempty"`
	DroppedCount   int64      `json:"dropped_count,omitempty"`
	UnreadBytes    int64      `json:"unread_bytes,omitempty"`
	DurationMillis int64      `json:"elapsed_ms,omitempty"`
	DeadlineAt     *time.Time `json:"deadline_at,omitempty"`
	LastProgressAt *time.Time `json:"last_progress_at,omitempty"`
	SnapshotID     string     `json:"snapshot_id,omitempty"`
	PartIndex      int        `json:"part_index,omitempty"`
	PartCount      int        `json:"part_count,omitempty"`
	Checksum       string     `json:"checksum,omitempty"`
	SnapshotData   string     `json:"snapshot_data,omitempty"`

	// CapturedAt is the source time of a snapshot. The Recorder logs it next
	// to collected_at (Manager receipt) so a replayed journal cannot be read
	// as fresh evidence.
	CapturedAt *time.Time `json:"captured_at,omitempty"`
	// Projection is validated against projectionFields; see projection.go.
	Projection                   map[string]json.RawMessage `json:"projection,omitempty"`
	ProjectionUnavailable        []string                   `json:"projection_unavailable,omitempty"`
	EngineScope                  string                     `json:"engine_scope,omitempty"`
	EngineHostBootID             string                     `json:"engine_host_boot_id,omitempty"`
	RuntimeStateVolumeFilesystem string                     `json:"runtime_state_volume_filesystem,omitempty"`
	// An explicitly uncovered source interval (sampler gap or retention
	// eviction). UncoveredInterval is "bounded" with From/Until, or
	// "unavailable" when the interval could not be determined.
	UncoveredInterval    string     `json:"uncovered_interval,omitempty"`
	UncoveredFrom        *time.Time `json:"uncovered_from,omitempty"`
	UncoveredUntil       *time.Time `json:"uncovered_until,omitempty"`
	DroppedPeriodicCount int64      `json:"dropped_periodic_count,omitempty"`
}

func (e *LivenessEvidence) Attrs() []slog.Attr {
	if e == nil {
		return nil
	}
	attrs := []slog.Attr{}
	for key, value := range map[string]uint64{"manager_generation": e.ManagerGeneration, "manager_revision": e.ManagerRevision, "requested_generation": e.RequestedGeneration, "requested_revision": e.RequestedRevision} {
		if value > 0 {
			attrs = append(attrs, slog.Uint64(key, value))
		}
	}
	if e.RemainingMillis != nil {
		attrs = append(attrs, slog.Int64("remaining_ms", *e.RemainingMillis))
	}
	for key, value := range map[string]string{"child_thread_id": e.ChildThreadID, "child_turn_id": e.ChildTurnID, "edge_id": e.EdgeID, "rollout_id": e.RolloutID} {
		if value != "" {
			attrs = append(attrs, slog.String(key, clean(value)))
		}
	}
	for key, value := range map[string]string{"policy_revision": e.PolicyRevision, "observation_authority": e.Authority, "phase": e.Phase, "pending_boundary": e.Boundary, "capability": e.Capability, "diagnostic_id": e.DiagnosticID, "provider_request_id": e.RequestID, "thread_id": e.ThreadID, "turn_id": e.TurnID, "cell_id": e.CellID, "outer_call_id": e.OuterCallID, "nested_call_id": e.NestedCallID, "parent_thread_id": e.ParentThreadID, "provider_transport": e.Transport, "snapshot_id": e.SnapshotID, "checksum": e.Checksum} {
		attrs = append(attrs, slog.String(key, clean(value)))
	}
	attrs = append(attrs, slog.Uint64("source_sequence", e.SourceSequence), slog.Int64("source_offset", max(e.SourceOffset, 0)), slog.Int64("elapsed_ms", max(e.DurationMillis, 0)))
	if e.DroppedCount > 0 {
		attrs = append(attrs, slog.Int64("dropped_count", e.DroppedCount))
	}
	if e.UnreadBytes > 0 {
		attrs = append(attrs, slog.Int64("unread_bytes", e.UnreadBytes))
	}
	if e.AcceptedAt != nil {
		attrs = append(attrs, slog.Time("accepted_at", *e.AcceptedAt))
	}
	if e.DeadlineAt != nil {
		attrs = append(attrs, slog.Time("deadline_at", *e.DeadlineAt))
	}
	if e.LastProgressAt != nil {
		attrs = append(attrs, slog.Time("last_progress_at", *e.LastProgressAt))
	}
	for key, value := range map[string]string{"engine_scope": e.EngineScope, "engine_host_boot_id": e.EngineHostBootID, "runtime_state_volume_filesystem": e.RuntimeStateVolumeFilesystem, "uncovered_interval": e.UncoveredInterval} {
		if value = clean(value); value != "" {
			attrs = append(attrs, slog.String(key, value))
		}
	}
	if e.UncoveredFrom != nil && e.UncoveredUntil != nil && !e.UncoveredUntil.Before(*e.UncoveredFrom) {
		attrs = append(attrs, slog.Time("uncovered_from", *e.UncoveredFrom), slog.Time("uncovered_until", *e.UncoveredUntil), slog.Int64("uncovered_ms", e.UncoveredUntil.Sub(*e.UncoveredFrom).Milliseconds()))
	}
	if e.DroppedPeriodicCount > 0 {
		attrs = append(attrs, slog.Int64("dropped_periodic_count", e.DroppedPeriodicCount))
	}
	attrs = append(attrs, projectionAttrs(e.Projection, e.ProjectionUnavailable)...)
	if e.validSnapshotPart() && len(e.SnapshotData) <= snapshotBase64Bytes {
		attrs = append(attrs, slog.Int("part_index", e.PartIndex), slog.Int("part_count", e.PartCount), slog.String("snapshot_data", e.SnapshotData))
	}
	return attrs
}
func (e *LivenessEvidence) validSnapshotPart() bool {
	return e != nil && e.PartCount > 0 && e.PartCount <= maxDiagnosticSnapshotParts &&
		e.PartIndex >= 0 && e.PartIndex < e.PartCount
}

func eventID(e Event) string {
	// Repeatable across lost ACKs and manager restarts, independent of wall clocks.
	sum := sha256.Sum256([]byte(fmt.Sprintf("%s\x00%s\x00%d\x00%s\x00%s\x00%d", e.InstallationID, e.RuntimeIncarnation, e.Sequence, e.Action, e.ResourceID, e.OccurredAt.UnixNano())))
	return hex.EncodeToString(sum[:])
}
