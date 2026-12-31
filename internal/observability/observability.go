package observability

import (
	"context"
	"github.com/koltsovdev/pandbox/internal/diagnostics"
	"log/slog"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/koltsovdev/pandbox/internal/session"
)

var safeValue = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.:@/-]{0,255}$`)

// Event is deliberately metadata-only. It has no fields for command lines,
// environments, credentials, keystrokes, or process output. The one exception
// is Service: after a service readiness timeout it carries the runtime's
// redacted, single-line, bounded readiness output and log tail of a sidecar
// service container, which never receives owner credentials.
type Metadata struct {
	Activity          string `json:"activity"`
	PendingInputCount int    `json:"pending_input_count"`
	ObserverState     string `json:"observer_state"`
	BindingState      string `json:"binding_state"`
	ModelState        string `json:"model_state"`
	EffortState       string `json:"effort_state"`
	StatusReasonCode  string `json:"status_reason_code"`
	Model             string `json:"model"`
	Effort            string `json:"effort"`
	Binding           string `json:"binding"`
	Revision          int64  `json:"revision"`
}
type Event struct {
	Liveness            *LivenessEvidence    `json:"liveness,omitempty"`
	Stage               string               `json:"stage,omitempty"`
	Attempt             int                  `json:"attempt,omitempty"`
	PhaseDurationMillis int64                `json:"duration_ms,omitempty"`
	NextAttemptAt       *time.Time           `json:"next_attempt_at,omitempty"`
	ArtifactKey         string               `json:"artifact_key,omitempty"`
	ProfileID           string               `json:"profile_id,omitempty"`
	Platform            string               `json:"platform,omitempty"`
	CodexVersion        string               `json:"codex_version,omitempty"`
	AdapterContract     string               `json:"adapter_contract,omitempty"`
	MetadataProvider    string               `json:"metadata_provider,omitempty"`
	CapabilityEvidence  string               `json:"capability_evidence,omitempty"`
	Diagnostic          *diagnostics.Failure `json:"diagnostic,omitempty"`
	Metadata            *Metadata            `json:"metadata,omitempty"`
	ImageID             string               `json:"image_id,omitempty"`
	RuntimeContract     string               `json:"runtime_contract,omitempty"`
	Action              string               `json:"action"`
	InstallationID      string               `json:"installation_id,omitempty"`
	SandboxID           string               `json:"sandbox_id,omitempty"`
	ResourceType        string               `json:"resource_type,omitempty"`
	ResourceID          string               `json:"resource_id,omitempty"`
	RuntimeIncarnation  string               `json:"runtime_incarnation,omitempty"`
	OperationID         string               `json:"operation_id,omitempty"`
	ActorID             string               `json:"actor_id,omitempty"`
	AttachmentID        string               `json:"attachment_id,omitempty"`
	Sequence            uint64               `json:"sequence,omitempty"`
	OccurredAt          time.Time            `json:"occurred_at"`
	Reason              string               `json:"reason,omitempty"`
	Outcome             string               `json:"outcome"`

	Service *session.ServiceObservation `json:"-"`
}

// RuntimeMetrics is a bounded metadata snapshot reported by one runtime
// incarnation. Totals are monotonic for the lifetime of that incarnation.
type RuntimeMetrics struct {
	ActiveTerminals             int64  `json:"active_terminals"`
	ActiveJobs                  int64  `json:"active_jobs"`
	ActiveAttachments           int64  `json:"active_attachments"`
	Controllers                 int64  `json:"controllers"`
	SnapshotTransfers           int64  `json:"snapshot_transfers"`
	ReplayBytes                 int64  `json:"replay_bytes"`
	JournalBytes                int64  `json:"journal_bytes"`
	QueueBytes                  int64  `json:"queue_bytes"`
	QueueItems                  int64  `json:"queue_items"`
	SupervisorProcesses         int64  `json:"supervisor_processes"`
	BridgeConnections           int64  `json:"bridge_connections"`
	UnconfirmedTerminations     int64  `json:"unconfirmed_terminations"`
	ReconnectsTotal             int64  `json:"reconnects_total"`
	TakeoversTotal              int64  `json:"takeovers_total"`
	SnapshotsTotal              int64  `json:"snapshots_total"`
	SnapshotBytesTotal          int64  `json:"snapshot_bytes_total"`
	SnapshotDurationMillisTotal int64  `json:"snapshot_duration_milliseconds_total"`
	ReplayGapsTotal             int64  `json:"replay_gaps_total"`
	OutputTruncationsTotal      int64  `json:"output_truncations_total"`
	ResynchronizationsTotal     int64  `json:"resynchronizations_total"`
	AuditEventsDroppedTotal     int64  `json:"audit_events_dropped_total"`
	ControlPIDsCurrent          *int64 `json:"control_pids_current,omitempty"`
	ControlPIDsPeak             *int64 `json:"control_pids_peak,omitempty"`
	WorkloadPIDsCurrent         *int64 `json:"workloads_pids_current,omitempty"`
	WorkloadPIDsMax             *int64 `json:"workloads_pids_max,omitempty"`
	WorkloadPIDsEvents          *int64 `json:"workloads_pids_events,omitempty"`
	PIDsCurrent                 *int64 `json:"pids_current,omitempty"`
	PIDsMax                     *int64 `json:"pids_max,omitempty"`
	PIDsEventsMax               *int64 `json:"pids_events_max,omitempty"`
}

type Snapshot struct {
	CapturedAt                time.Time        `json:"captured_at"`
	Runtime                   RuntimeMetrics   `json:"runtime"`
	RuntimeIncarnations       int              `json:"runtime_incarnations"`
	AuditEventsTotal          uint64           `json:"audit_events_total"`
	DuplicateAuditEventsTotal uint64           `json:"duplicate_audit_events_total"`
	TelemetryShedTotal        uint64           `json:"telemetry_shed_total"`
	AuditReplayGapsTotal      uint64           `json:"audit_replay_gaps_total"`
	RuntimeCollectionFailures uint64           `json:"runtime_collection_failures_total"`
	Lifecycle                 LifecycleMetrics `json:"lifecycle"`
}

type LifecycleMetrics struct {
	TerminalPermissionFailures uint64 `json:"terminal_permission_failures_total"`
	ProvisioningDurationMillis uint64 `json:"provisioning_duration_milliseconds_total"`
	Queued                     uint64 `json:"queued"`
	Processing                 uint64 `json:"processing"`
	NotificationsDropped       uint64 `json:"notifications_dropped_total"`
	Retries                    uint64 `json:"retries_total"`
	CASConflicts               uint64 `json:"cas_conflicts_total"`
	Recovered                  uint64 `json:"recovered_total"`
	PhaseTransitions           uint64 `json:"phase_transitions_total"`
	PhaseDurationMillis        uint64 `json:"phase_duration_milliseconds_total"`
}

type Recorder struct {
	logger         *slog.Logger
	installationID string
	now            func() time.Time

	mu                 sync.Mutex
	latestSequence     map[string]uint64
	runtimes           map[string]RuntimeMetrics
	auditEvents        uint64
	duplicateEvents    uint64
	auditReplayGaps    uint64
	telemetryShed      uint64
	pendingTelemetry   telemetryLoss
	nextTelemetryGap   time.Time
	collectionFailures uint64
	lifecycle          LifecycleMetrics
}

func (r *Recorder) ObserveLifecycle(event session.LifecycleObservation) {
	if r == nil {
		return
	}
	reason := event.Reason
	if reason == "" {
		reason = event.Step
	}
	r.Record(Event{Stage: event.Step, Attempt: event.Attempt, PhaseDurationMillis: event.PhaseDurationMillis, NextAttemptAt: event.NextAttemptAt, Action: event.Action, SandboxID: event.SessionID, ResourceType: "session_lifecycle", ResourceID: event.SessionID, OperationID: event.OperationID, Reason: reason, Outcome: event.Outcome, Service: event.Service})
	r.mu.Lock()
	r.lifecycle.Queued = uint64(max(event.Queued, 0))
	r.lifecycle.Processing = uint64(max(event.Processing, 0))
	r.lifecycle.NotificationsDropped = event.NotificationsDropped
	switch event.Action {
	case "provisioning_failed":
		if event.Reason == "permission_denied" {
			r.lifecycle.TerminalPermissionFailures++
		}
		r.lifecycle.ProvisioningDurationMillis += uint64(max(event.PhaseDurationMillis, 0))
	case "lifecycle_retry_scheduled":
		r.lifecycle.Retries++
	case "lifecycle_cas_conflict":
		r.lifecycle.CASConflicts++
	case "lifecycle_resumed":
		r.lifecycle.Recovered++
	case "lifecycle_step_confirmed":
		r.lifecycle.PhaseTransitions++
		if event.PhaseDurationMillis > 0 {
			r.lifecycle.PhaseDurationMillis += uint64(event.PhaseDurationMillis)
		}
	}
	r.mu.Unlock()
}

func (r *Recorder) ObserveLifecycleNotificationDrops(value uint64) {
	if r == nil {
		return
	}
	r.mu.Lock()
	r.lifecycle.NotificationsDropped = value
	r.mu.Unlock()
}

func NewRecorder(logger *slog.Logger, installationID string) *Recorder {
	return &Recorder{
		logger: logger, installationID: clean(installationID), now: time.Now,
		latestSequence: map[string]uint64{}, runtimes: map[string]RuntimeMetrics{},
	}
}

// Record writes Manager audit events independently of the operational log level.
func (r *Recorder) Record(event Event) {
	if r == nil || r.logger == nil {
		return
	}
	event = r.normalize(event)
	if event.Action == "" {
		return
	}
	r.mu.Lock()
	r.auditEvents++
	r.mu.Unlock()
	r.log(event)
}

// RecordAgent deduplicates durable agent audit events independently for every
// runtime incarnation. Reconnect replay may safely deliver the same sequence.
func (r *Recorder) RecordAgent(event Event) bool {
	accepted, _ := r.RecordAgentDurable(event)
	return accepted
}

func (r *Recorder) RecordAgentDurable(event Event) (bool, error) {
	if r == nil || r.logger == nil || event.Sequence == 0 || event.RuntimeIncarnation == "" {
		return false, nil
	}
	event = r.normalize(event)
	if event.Action == "" || event.RuntimeIncarnation == "" {
		return false, nil
	}
	r.mu.Lock()
	if event.Sequence <= r.latestSequence[event.RuntimeIncarnation] {
		r.duplicateEvents++
		r.mu.Unlock()
		return false, nil
	}
	if err := r.log(event); err != nil {
		r.mu.Unlock()
		return false, err
	}
	r.latestSequence[event.RuntimeIncarnation] = event.Sequence
	r.auditEvents++
	r.mu.Unlock()
	return true, nil
}

type telemetryLoss struct {
	count       int64
	first, last time.Time
}

// Advance the cursor for suppressed telemetry so a repeated page cannot
// re-export it or charge the same budget drop twice.
func (r *Recorder) skipTelemetry(event Event, admission telemetryAdmission) {
	incarnation := clean(event.RuntimeIncarnation)
	r.mu.Lock()
	defer r.mu.Unlock()
	if incarnation == "" || event.Sequence <= r.latestSequence[incarnation] {
		return
	}
	r.latestSequence[incarnation] = event.Sequence
	if admission == telemetryBudgetShed {
		r.telemetryShed++
		if !event.periodicRetentionGap() {
			r.pendingTelemetry.add(event)
		}
	}
}

func (event Event) periodicRetentionGap() bool {
	return event.Action == "diagnostic_delivery_gap" && event.Reason == "local_capacity" &&
		event.Liveness != nil && event.Liveness.DroppedCount > 0 &&
		event.Liveness.DroppedCount == event.Liveness.DroppedPeriodicCount
}

func (loss *telemetryLoss) add(event Event) {
	loss.count++
	at := event.OccurredAt
	if event.Liveness != nil && event.Liveness.CapturedAt != nil {
		at = *event.Liveness.CapturedAt
	}
	if loss.first.IsZero() || at.Before(loss.first) {
		loss.first = at
	}
	if at.After(loss.last) {
		loss.last = at
	}
}

func (r *Recorder) reportTelemetryLoss(now time.Time) {
	r.mu.Lock()
	defer r.mu.Unlock()
	loss := r.pendingTelemetry
	if loss.count == 0 || now.Before(r.nextTelemetryGap) {
		return
	}
	r.nextTelemetryGap = now.Add(diagnosticBudgetInterval)
	event := r.normalize(Event{
		Action: "diagnostic_delivery_gap", ResourceType: "manager", OccurredAt: now,
		Reason: "manager_admission", Outcome: "dropped",
		Liveness: &LivenessEvidence{
			Authority: "trusted_manager", DroppedCount: loss.count, DroppedPeriodicCount: loss.count,
			UncoveredInterval: "bounded", UncoveredFrom: &loss.first, UncoveredUntil: &loss.last,
		},
	})
	if r.log(event) == nil {
		r.pendingTelemetry = telemetryLoss{}
		r.auditEvents++
	}
}

func (r *Recorder) LastSequence(incarnation string) uint64 {
	if r == nil {
		return 0
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.latestSequence[clean(incarnation)]
}

func (r *Recorder) resetSequence(incarnation string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.latestSequence, clean(incarnation))
}

// AdvanceSequence remembers an acknowledged audit cursor even when retention
// has already removed every event in the skipped range.
func (r *Recorder) AdvanceSequence(incarnation string, sequence uint64) {
	if r == nil || sequence == 0 {
		return
	}
	incarnation = clean(incarnation)
	if incarnation == "" {
		return
	}
	r.mu.Lock()
	if sequence > r.latestSequence[incarnation] {
		r.latestSequence[incarnation] = sequence
	}
	r.mu.Unlock()
}

func (r *Recorder) ObserveReplayGap() {
	if r == nil {
		return
	}
	r.mu.Lock()
	r.auditReplayGaps++
	r.mu.Unlock()
}

func (r *Recorder) ObserveCollectionFailure() {
	if r == nil {
		return
	}
	r.mu.Lock()
	r.collectionFailures++
	r.mu.Unlock()
}

func (r *Recorder) ReplaceRuntime(incarnation string, metrics RuntimeMetrics) {
	if r == nil {
		return
	}
	incarnation = clean(incarnation)
	if incarnation == "" {
		return
	}
	r.mu.Lock()
	r.runtimes[incarnation] = nonNegative(metrics)
	r.mu.Unlock()
}

// RemoveRuntime removes a previously observed runtime and reports whether the
// transition was new. Callers use the result to emit one loss event only.
func (r *Recorder) RemoveRuntime(incarnation string) bool {
	if r == nil {
		return false
	}
	incarnation = clean(incarnation)
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, exists := r.runtimes[incarnation]; !exists {
		return false
	}
	delete(r.runtimes, incarnation)
	return true
}

func (r *Recorder) RetainRuntimes(incarnations map[string]struct{}) []string {
	if r == nil {
		return nil
	}
	var removed []string
	r.mu.Lock()
	defer r.mu.Unlock()
	for incarnation := range r.runtimes {
		if _, ok := incarnations[incarnation]; !ok {
			delete(r.runtimes, incarnation)
			removed = append(removed, incarnation)
		}
	}
	return removed
}

func (r *Recorder) Snapshot() Snapshot {
	if r == nil {
		return Snapshot{CapturedAt: time.Now().UTC()}
	}
	result := Snapshot{CapturedAt: r.now().UTC()}
	r.mu.Lock()
	defer r.mu.Unlock()
	result.RuntimeIncarnations = len(r.runtimes)
	result.AuditEventsTotal = r.auditEvents
	result.DuplicateAuditEventsTotal = r.duplicateEvents
	result.AuditReplayGapsTotal = r.auditReplayGaps
	result.TelemetryShedTotal = r.telemetryShed
	result.RuntimeCollectionFailures = r.collectionFailures
	result.Lifecycle = r.lifecycle
	for _, metrics := range r.runtimes {
		addRuntimeMetrics(&result.Runtime, metrics)
	}
	return result
}

func (r *Recorder) normalize(event Event) Event {
	event.Action = clean(event.Action)
	event.InstallationID = clean(event.InstallationID)
	if event.InstallationID == "" {
		event.InstallationID = r.installationID
	}
	event.SandboxID = clean(event.SandboxID)
	event.ResourceType = clean(event.ResourceType)
	event.ResourceID = clean(event.ResourceID)
	event.RuntimeIncarnation = clean(event.RuntimeIncarnation)
	event.OperationID = clean(event.OperationID)
	event.ActorID = clean(event.ActorID)
	event.AttachmentID = clean(event.AttachmentID)
	event.Reason = clean(event.Reason)
	event.Outcome = clean(event.Outcome)
	if event.Outcome == "" {
		event.Outcome = "unknown"
	}
	if event.OccurredAt.IsZero() {
		event.OccurredAt = r.now().UTC()
	} else {
		event.OccurredAt = event.OccurredAt.UTC()
	}
	return event
}

func (r *Recorder) log(event Event) error {
	eventName, component := "audit", "runtime"
	if strings.HasPrefix(event.Action, "provider_") || strings.HasPrefix(event.Action, "diagnostic_") || strings.HasPrefix(event.Action, "execution_") {
		eventName = event.Action
	}
	if strings.HasPrefix(event.Action, "codex_") {
		eventName, component = event.Action, "codex_observer"
	}
	attrs := []slog.Attr{slog.String("event", eventName), slog.String("component", component), slog.String("action", event.Action), slog.String("installation_id", event.InstallationID), slog.String("sandbox_id", event.SandboxID), slog.String("resource_type", event.ResourceType), slog.String("resource_id", event.ResourceID), slog.String("runtime_incarnation", event.RuntimeIncarnation), slog.String("operation_id", event.OperationID), slog.String("actor_id", event.ActorID), slog.String("attachment_id", event.AttachmentID), slog.Uint64("sequence", event.Sequence), slog.Time("occurred_at", event.OccurredAt), slog.String("reason", event.Reason), slog.String("reason_code", event.Reason), slog.String("outcome", event.Outcome), slog.String("image_id", diagnostics.ID(event.ImageID)), slog.String("runtime_contract", diagnostics.ID(event.RuntimeContract)), slog.String("artifact_key", diagnostics.ID(event.ArtifactKey)), slog.String("profile_id", diagnostics.ID(event.ProfileID)), slog.String("platform", diagnostics.ID(event.Platform)), slog.String("codex_version", diagnostics.ID(event.CodexVersion))}
	// captured_at is the source time; collected_at is when this Manager
	// received the event. A journal replay after a restart keeps the first.
	capturedAt := event.OccurredAt
	if event.Liveness != nil && event.Liveness.CapturedAt != nil {
		capturedAt = event.Liveness.CapturedAt.UTC()
	}
	attrs = append(attrs, slog.Int("schema_version", 1), slog.Time("captured_at", capturedAt), slog.Time("collected_at", r.now().UTC()), slog.String("event_id", eventID(event)), slog.String("producer_instance", event.RuntimeIncarnation))
	if event.ResourceType == "execution" {
		attrs = append(attrs, slog.String("execution_id", event.ResourceID))
	}
	attrs = append(attrs, event.Liveness.Attrs()...)
	if event.ResourceType == "terminal" {
		attrs = append(attrs, slog.String("terminal_id", event.ResourceID))
	}
	if strings.HasPrefix(event.Action, "codex_") {
		attrs = append(attrs, slog.String("adapter_contract", diagnostics.ID(event.AdapterContract)), slog.String("metadata_provider", diagnostics.ID(event.MetadataProvider)), slog.String("capability_evidence", diagnostics.ID(event.CapabilityEvidence)))
	}
	attrs = append(attrs, slog.String("stage", diagnostics.ID(event.Stage)), slog.Int("attempt", event.Attempt), slog.Int64("duration_ms", event.PhaseDurationMillis))
	if event.NextAttemptAt != nil {
		attrs = append(attrs, slog.Time("next_attempt_at", *event.NextAttemptAt))
	}
	attrs = append(attrs, event.Diagnostic.Attrs()...)
	attrs = append(attrs, serviceAttrs(event.Service)...)
	if m := event.Metadata; m != nil {
		attrs = append(attrs, slog.Int64("agent_revision", m.Revision), slog.String("activity", diagnostics.ID(m.Activity)), slog.Int("pending_input_count", max(m.PendingInputCount, 0)), slog.String("observer_state", diagnostics.ID(m.ObserverState)), slog.String("binding_state", diagnostics.ID(m.BindingState)), slog.String("model_state", diagnostics.ID(m.ModelState)), slog.String("effort_state", diagnostics.ID(m.EffortState)), slog.String("status_reason_code", diagnostics.ID(m.StatusReasonCode)), slog.String("model", diagnostics.ID(m.Model)), slog.String("effort", diagnostics.ID(m.Effort)), slog.String("thread_id", diagnostics.ID(m.Binding)))
	}
	record := slog.NewRecord(r.now(), slog.LevelInfo, "Pandbox audit event", 0)
	record.AddAttrs(attrs...)
	return r.logger.Handler().Handle(context.Background(), record)
}

func clean(value string) string {
	value = strings.TrimSpace(value)
	if value == "" || !safeValue.MatchString(value) {
		return ""
	}
	return value
}

func nonNegative(value RuntimeMetrics) RuntimeMetrics {
	fields := []*int64{
		&value.ActiveTerminals, &value.ActiveJobs, &value.ActiveAttachments, &value.Controllers,
		&value.SnapshotTransfers, &value.ReplayBytes, &value.JournalBytes, &value.QueueBytes,
		&value.QueueItems, &value.SupervisorProcesses, &value.BridgeConnections,
		&value.UnconfirmedTerminations, &value.ReconnectsTotal, &value.TakeoversTotal,
		&value.SnapshotsTotal, &value.SnapshotBytesTotal, &value.SnapshotDurationMillisTotal,
		&value.ReplayGapsTotal, &value.OutputTruncationsTotal, &value.ResynchronizationsTotal,
		&value.AuditEventsDroppedTotal,
	}
	for _, field := range fields {
		if *field < 0 {
			*field = 0
		}
	}
	for _, field := range []**int64{
		&value.PIDsCurrent, &value.PIDsMax, &value.PIDsEventsMax,
		&value.ControlPIDsCurrent, &value.ControlPIDsPeak,
		&value.WorkloadPIDsCurrent, &value.WorkloadPIDsMax, &value.WorkloadPIDsEvents,
	} {
		if *field != nil && **field < 0 {
			zero := int64(0)
			*field = &zero
		}
	}
	return value
}

func addRuntimeMetrics(target *RuntimeMetrics, value RuntimeMetrics) {
	target.ActiveTerminals += value.ActiveTerminals
	target.ActiveJobs += value.ActiveJobs
	target.ActiveAttachments += value.ActiveAttachments
	target.Controllers += value.Controllers
	target.SnapshotTransfers += value.SnapshotTransfers
	target.ReplayBytes += value.ReplayBytes
	target.JournalBytes += value.JournalBytes
	target.QueueBytes += value.QueueBytes
	target.QueueItems += value.QueueItems
	target.SupervisorProcesses += value.SupervisorProcesses
	target.BridgeConnections += value.BridgeConnections
	target.UnconfirmedTerminations += value.UnconfirmedTerminations
	target.ReconnectsTotal += value.ReconnectsTotal
	target.TakeoversTotal += value.TakeoversTotal
	target.SnapshotsTotal += value.SnapshotsTotal
	target.SnapshotBytesTotal += value.SnapshotBytesTotal
	target.SnapshotDurationMillisTotal += value.SnapshotDurationMillisTotal
	target.ReplayGapsTotal += value.ReplayGapsTotal
	target.OutputTruncationsTotal += value.OutputTruncationsTotal
	target.ResynchronizationsTotal += value.ResynchronizationsTotal
	addOptionalMetric(&target.PIDsCurrent, value.PIDsCurrent)
	addOptionalMetric(&target.PIDsMax, value.PIDsMax)
	addOptionalMetric(&target.PIDsEventsMax, value.PIDsEventsMax)
	addOptionalMetric(&target.ControlPIDsCurrent, value.ControlPIDsCurrent)
	addOptionalMetric(&target.ControlPIDsPeak, value.ControlPIDsPeak)
	addOptionalMetric(&target.WorkloadPIDsCurrent, value.WorkloadPIDsCurrent)
	addOptionalMetric(&target.WorkloadPIDsMax, value.WorkloadPIDsMax)
	addOptionalMetric(&target.WorkloadPIDsEvents, value.WorkloadPIDsEvents)

	target.AuditEventsDroppedTotal += value.AuditEventsDroppedTotal
}

func addOptionalMetric(target **int64, value *int64) {
	if value == nil {
		return
	}
	if *target == nil {
		copy := *value
		*target = &copy
		return
	}
	**target += *value
}
