package observability

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/koltsovdev/pandbox/internal/agents"
	"github.com/koltsovdev/pandbox/internal/diagnostics"
	appRuntime "github.com/koltsovdev/pandbox/internal/runtime"
	"github.com/koltsovdev/pandbox/internal/session"
	"golang.org/x/sync/errgroup"
)

// DiagnosticCollectionInterval is the Manager's periodic runtime diagnostics cadence.
const DiagnosticCollectionInterval = 30 * time.Second

const (
	defaultInventoryTimeout  = 5 * time.Second
	defaultRuntimeTimeout    = 5 * time.Second
	defaultCollectorWorkers  = 4
	diagnosticBudgetInterval = 30 * time.Second
	diagnosticFreshness      = 90 * time.Second
	periodicPerInterval      = 15
	retentionGapsPerInterval = 10
)

type Runtime interface {
	appRuntime.SandboxRuntime
	appRuntime.AgentRuntime
}

type Collector struct {
	inventoryWindow diagnostics.Window
	budgetMu        sync.Mutex
	budgetUntil     time.Time
	periodicUsed    int
	gapsUsed        int
	failureMu       sync.Mutex
	failures        map[string]collectorFailure
	sessions        interface {
		SessionByID(context.Context, string) (session.Record, error)
	}
	runtime          Runtime
	recorder         *Recorder
	logger           *slog.Logger
	inventoryTimeout time.Duration
	runtimeTimeout   time.Duration
	workers          int
	collectMu        sync.Mutex
	knownRuntimes    map[string]knownRuntime
	cursors          cursorFile
	pidHistory       *PIDHistory
	now              func() time.Time
}

type collectorFailure struct {
	reason     string
	at         time.Time
	suppressed uint64
}
type knownRuntime struct {
	sessionID   string
	incarnation string
}

type collectionResult struct {
	sandbox     appRuntime.Sandbox
	incarnation string
	confirmed   uint64
	oldEvents   int64
}

type diagnosticsResponse struct {
	appRuntime.AgentMessage
	Audit struct {
		EarliestSequence uint64  `json:"earliest_sequence"`
		LatestSequence   uint64  `json:"latest_sequence"`
		ThroughSequence  uint64  `json:"through_sequence"`
		NextSequence     uint64  `json:"next_sequence"`
		HasMore          bool    `json:"has_more"`
		Events           []Event `json:"events"`
	} `json:"audit"`
	Metrics RuntimeMetrics `json:"metrics"`
}

func (r *diagnosticsResponse) AgentEnvelope() appRuntime.AgentMessage { return r.AgentMessage }

func NewCollector(runtime Runtime, recorder *Recorder, logger *slog.Logger) (*Collector, error) {
	if runtime == nil || recorder == nil || logger == nil {
		return nil, errors.New("diagnostic collector dependencies are required")
	}
	return &Collector{
		runtime: runtime, recorder: recorder, logger: logger,
		inventoryTimeout: defaultInventoryTimeout,
		runtimeTimeout:   defaultRuntimeTimeout,
		workers:          defaultCollectorWorkers,
		knownRuntimes:    make(map[string]knownRuntime),
		failures:         make(map[string]collectorFailure),
		now:              time.Now,
	}, nil
}

func (c *Collector) SetSessions(repository interface {
	SessionByID(context.Context, string) (session.Record, error)
}) {
	c.sessions = repository
}

func (c *Collector) SetPIDHistory(history *PIDHistory) { c.pidHistory = history }

func (c *Collector) Collect(ctx context.Context) error {
	// Collection passes share the confirmed container-to-incarnation mapping.
	// Serialize them so a slow manual collection cannot race the periodic loop
	// and incorrectly retire a runtime observed by the other pass.
	c.collectMu.Lock()
	defer c.collectMu.Unlock()
	defer func() { c.recorder.reportTelemetryLoss(c.now()) }()

	inventoryStarted := time.Now()
	inventoryCtx, cancelInventory := context.WithTimeout(ctx, c.inventoryTimeout)
	sandboxes, err := c.runtime.ListManaged(inventoryCtx)
	cancelInventory()
	c.observeInventory(ctx, inventoryStarted, err)
	if err != nil {
		c.recorder.ObserveCollectionFailure()
		return diagnostics.At("runtime_inventory", "inventory_failed", inventoryStarted, err, slog.String("collection_type", "inventory"))
	}
	seen := map[string]struct{}{}
	candidates := make([]appRuntime.Sandbox, 0, len(sandboxes))
	inventory := make(map[string]appRuntime.Sandbox, len(sandboxes))
	for _, sandbox := range sandboxes {
		if sandbox.ContainerID != "" {
			inventory[sandbox.ContainerID] = sandbox
		}
		if !supportsDiagnostics(sandbox) {
			if known, wasKnown := c.knownRuntimes[sandbox.ContainerID]; wasKnown {
				c.removeKnownRuntime(sandbox, known, "runtime_unsupported")
			}
			continue
		}
		known, wasKnown := c.knownRuntimes[sandbox.ContainerID]
		if !sandbox.Running {
			if wasKnown {
				c.removeKnownRuntime(sandbox, known, "container_stopped")
			}
			continue
		}
		if wasKnown && known.sessionID != sandbox.SessionID {
			c.removeKnownRuntime(sandbox, known, "container_identity_changed")
			wasKnown = false
		}
		if wasKnown && known.sessionID == sandbox.SessionID {
			// A transient handshake failure must not turn a running container into
			// a false container_missing event or erase its last good metrics.
			seen[known.incarnation] = struct{}{}
		}
		candidates = append(candidates, sandbox)
	}
	for containerID, known := range c.knownRuntimes {
		if _, present := inventory[containerID]; present {
			continue
		}
		delete(c.knownRuntimes, containerID)
		if c.recorder.RemoveRuntime(known.incarnation) {
			c.recorder.Record(Event{Action: "runtime_unavailable", SandboxID: known.sessionID, ResourceType: "runtime", ResourceID: known.incarnation, RuntimeIncarnation: known.incarnation, Reason: "container_missing", Outcome: "lost"})
		}
	}

	for container := range c.cursors.byContainer {
		if _, present := inventory[container]; !present {
			c.cursors.update(container, auditCursor{})
		}
	}
	results := make(chan collectionResult, len(candidates))
	var group errgroup.Group
	group.SetLimit(c.workers)
	for _, sandbox := range candidates {
		sandbox := sandbox
		group.Go(func() error {
			collected, collectErr := c.collectRuntime(ctx, sandbox)
			results <- collected
			return collectErr
		})
	}
	result := group.Wait()
	close(results)
	var oldEvents int64
	for collected := range results {
		// A successful authenticated handshake confirms the incarnation even
		// when the following diagnostics request fails. Retaining that mapping
		// prevents a transport error from masquerading as container loss.
		if collected.incarnation == "" {
			continue
		}
		oldEvents += collected.oldEvents
		c.cursors.update(collected.sandbox.ContainerID, auditCursor{collected.incarnation, collected.confirmed})
		previous, hadPrevious := c.knownRuntimes[collected.sandbox.ContainerID]
		if hadPrevious && previous.incarnation != collected.incarnation {
			delete(seen, previous.incarnation)
			if c.recorder.RemoveRuntime(previous.incarnation) {
				c.recorder.Record(Event{Action: "runtime_unavailable", SandboxID: previous.sessionID, ResourceType: "runtime", ResourceID: previous.incarnation, RuntimeIncarnation: previous.incarnation, Reason: "runtime_replaced", Outcome: "lost"})
			}
		}
		c.knownRuntimes[collected.sandbox.ContainerID] = knownRuntime{sessionID: collected.sandbox.SessionID, incarnation: collected.incarnation}
		seen[collected.incarnation] = struct{}{}
	}
	diagnostics.CountTraffic("runtime_bridge_stats", "diagnostic_passes", 1)
	diagnostics.CountTraffic("runtime_bridge_stats", "diagnostic_events_over_5m", oldEvents)
	if ctx.Err() == nil {
		if err := c.cursors.save(c.recorder.installationID); err != nil {
			c.logger.Warn("Cannot save diagnostic cursors", "error", err)
		}
	}
	for _, incarnation := range c.recorder.RetainRuntimes(seen) {
		c.recorder.Record(Event{Action: "runtime_unavailable", ResourceType: "runtime", ResourceID: incarnation, RuntimeIncarnation: incarnation, Reason: "container_missing", Outcome: "lost"})
	}
	return result
}

func supportsDiagnostics(sandbox appRuntime.Sandbox) bool {
	return sandbox.ContainerID != "" && sandbox.SessionID != "" &&
		(sandbox.Role == appRuntime.RoleWorkspace || sandbox.Role == appRuntime.RoleLogin) &&
		appRuntime.ObserveRuntimeCompatibility(sandbox.Role, sandbox.RuntimeProtocol, sandbox.RuntimeContract, nil).State == appRuntime.CompatibilityCompatible
}

func (c *Collector) removeKnownRuntime(sandbox appRuntime.Sandbox, known knownRuntime, reason string) {
	delete(c.knownRuntimes, sandbox.ContainerID)
	if c.recorder.RemoveRuntime(known.incarnation) {
		c.recorder.Record(Event{Action: "runtime_unavailable", SandboxID: known.sessionID, ResourceType: "runtime", ResourceID: known.incarnation, RuntimeIncarnation: known.incarnation, Reason: reason, Outcome: "lost"})
	}
}

type telemetryAdmission uint8

const (
	telemetryAdmit telemetryAdmission = iota
	telemetrySkip
	telemetryBudgetShed
)

// Periodic samples and periodic-only retention notices are best-effort. An old
// Manager cursor must not replay the journal's sample history at drain speed.
func (c *Collector) admitTelemetry(event *Event) telemetryAdmission {
	periodic := event.Action == "diagnostic_snapshot_part" && event.Reason == "periodic"
	// Missing legacy counts are ambiguous. Preserve them along with mixed
	// and critical loss evidence, regardless of age or remaining budget.
	retentionGap := event.periodicRetentionGap()
	if !periodic && !retentionGap {
		return telemetryAdmit
	}
	now := c.now()
	at := event.OccurredAt
	if periodic {
		if !event.Liveness.validSnapshotPart() {
			return telemetrySkip
		}
		if event.Liveness.PartIndex != 0 {
			return telemetrySkip
		}
		if event.Liveness.CapturedAt != nil {
			at = *event.Liveness.CapturedAt
		}
		// Existing agents can still write multipart snapshots. Keep their
		// searchable projection without publishing an incomplete attachment.
		if event.Liveness.PartCount != 1 || len(event.Liveness.SnapshotData) > snapshotBase64Bytes {
			event.Liveness.PartCount = 0
			event.Liveness.SnapshotData = ""
			event.Liveness.Checksum = ""
		}
	}
	if at.IsZero() || at.Before(now.Add(-diagnosticFreshness)) {
		return telemetrySkip
	}
	c.budgetMu.Lock()
	defer c.budgetMu.Unlock()
	if !now.Before(c.budgetUntil) {
		c.budgetUntil = now.Add(diagnosticBudgetInterval)
		c.periodicUsed, c.gapsUsed = 0, 0
	}
	used, limit := &c.periodicUsed, periodicPerInterval
	if retentionGap {
		used, limit = &c.gapsUsed, retentionGapsPerInterval
	}
	if *used >= limit {
		return telemetryBudgetShed
	}
	(*used)++
	return telemetryAdmit
}

func (c *Collector) collectRuntime(parent context.Context, sandbox appRuntime.Sandbox) (result collectionResult, resultErr error) {
	result.sandbox = sandbox
	started := time.Now()
	stage := "agent_connect"
	defer func() {
		if resultErr != nil {
			resultErr = diagnostics.At(stage, stage+"_failed", started, resultErr, slog.String("sandbox_id", sandbox.SessionID), slog.String("container_id", sandbox.ContainerID), slog.String("collection_type", "runtime_diagnostics"), slog.Int64("budget_ms", c.runtimeTimeout.Milliseconds()))
		}
		if result.incarnation != "" {
			sandbox.RuntimeIncarnation = result.incarnation
		}
		c.observeCollection(parent, sandbox, started, resultErr)
	}()
	ctx, cancel := context.WithTimeout(appRuntime.ControlContext(parent), c.runtimeTimeout)
	defer cancel()
	bridge, err := c.runtime.OpenAgent(ctx, sandbox)
	if err != nil {
		c.recorder.ObserveCollectionFailure()
		return result, err
	}
	defer bridge.Close()
	stage = "agent_identity"
	identity := bridge.Identity()
	if appRuntime.ObserveRuntimeCompatibility(identity.Role, identity.Protocol, identity.Contract, nil).State != appRuntime.CompatibilityCompatible ||
		identity.SessionID != sandbox.SessionID || identity.Role != sandbox.Role || identity.Incarnation == "" {
		c.recorder.ObserveCollectionFailure()
		return result, fmt.Errorf("runtime agent identity mismatch: %+v", identity)
	}
	var frozen session.Record
	if c.sessions != nil && sandbox.Role == appRuntime.RoleWorkspace {
		frozen, _ = c.sessions.SessionByID(ctx, sandbox.SessionID)
	}
	stage = "diagnostics_request"
	incarnation := identity.Incarnation
	result.incarnation = incarnation
	if saved := c.cursors.byContainer[sandbox.ContainerID]; saved.Incarnation == incarnation {
		result.confirmed = saved.Sequence
		c.recorder.AdvanceSequence(incarnation, saved.Sequence)
	}
	cursor := c.recorder.LastSequence(incarnation)
	cutoff := c.now().Add(-5 * time.Minute)
	var through uint64
	var latestMetrics RuntimeMetrics
	for {
		requestID := appRuntime.NewRequestID("runtime-diagnostics")
		request := map[string]any{
			"type": "runtime.diagnostics", "request_id": requestID,
			"runtime_incarnation": incarnation, "after_sequence": cursor,
		}
		if through > 0 {
			request["through_sequence"] = through
		}
		var response diagnosticsResponse
		collectErr := callDiagnostics(ctx, bridge, request, requestID, &response)
		// A replacement journal can start over even under the same identity.
		// Retry only the initial request, never an unrelated transport failure.
		var agentErr *appRuntime.AgentError
		if through == 0 && cursor > 0 && ((errors.As(collectErr, &agentErr) && agentErr.Code == "invalid_cursor") ||
			(collectErr == nil && response.Audit.LatestSequence < cursor)) {
			c.recorder.resetSequence(incarnation)
			cursor, result.confirmed = 0, 0
			continue
		}
		if collectErr != nil {
			c.recorder.ObserveCollectionFailure()
			return result, collectErr
		}
		if through == 0 {
			through = response.Audit.ThroughSequence
			if through == 0 {
				through = response.Audit.LatestSequence
			}
		}
		if response.Audit.EarliestSequence > cursor+1 {
			c.recorder.ObserveReplayGap()
			c.recorder.Record(Event{Action: "audit_replay_gap", SandboxID: sandbox.SessionID, ResourceType: "runtime", ResourceID: incarnation, RuntimeIncarnation: incarnation, Reason: "retention_exhausted", Outcome: "detected"})
		}
		for _, event := range response.Audit.Events {
			if event.RuntimeIncarnation == "" {
				event.RuntimeIncarnation = incarnation
			}
			if event.Sequence > c.recorder.LastSequence(event.RuntimeIncarnation) {
				if admission := c.admitTelemetry(&event); admission != telemetryAdmit {
					c.recorder.skipTelemetry(event, admission)
					continue
				}
			}
			event.InstallationID = ""
			event.SandboxID = sandbox.SessionID
			event.ImageID = sandbox.ImageID
			event.RuntimeContract = sandbox.RuntimeContract
			event.ArtifactKey, event.Platform, event.CodexVersion = "", "", ""
			event.AdapterContract, event.MetadataProvider, event.CapabilityEvidence = "", "", ""
			event.ProfileID = frozen.ProfileID
			if frozen.Environment != nil {
				event.ArtifactKey = frozen.Environment.WorkspaceBuildKey
				event.Platform = frozen.Environment.Platform
			}
			for _, tool := range frozen.Tools {
				if tool.Name == agents.Codex {
					event.CodexVersion = tool.Version
					event.AdapterContract = tool.AdapterContract
					event.MetadataProvider = tool.MetadataProvider
					event.CapabilityEvidence = tool.CapabilityEvidence
				}
			}
			if accepted, err := c.recorder.RecordAgentDurable(event); err != nil {
				return result, fmt.Errorf("durable diagnostic acceptance: %w", err)
			} else if accepted && !event.OccurredAt.IsZero() && event.OccurredAt.Before(cutoff) {
				result.oldEvents++
			}
		}
		c.recorder.ReplaceRuntime(incarnation, response.Metrics)
		latestMetrics = response.Metrics
		next := response.Audit.NextSequence
		if next == 0 {
			next = response.Audit.LatestSequence
			if count := len(response.Audit.Events); count > 0 {
				next = response.Audit.Events[count-1].Sequence
			}
		}
		if next < cursor {
			c.recorder.ObserveCollectionFailure()
			return result, errors.New("runtime diagnostics cursor moved backwards")
		}
		// Never persist the recorder's per-event progress on a partial page.
		result.confirmed = next
		c.recorder.AdvanceSequence(incarnation, next)
		if !response.Audit.HasMore {
			if c.pidHistory != nil {
				c.pidHistory.Observe(sandbox, incarnation, latestMetrics, c.now().UTC())
			}
			return result, nil
		}
		if next == cursor {
			c.recorder.ObserveCollectionFailure()
			return result, errors.New("runtime diagnostics page made no progress")
		}
		cursor = next
	}
}

func callDiagnostics(ctx context.Context, bridge appRuntime.AgentBridge, request map[string]any, requestID string, response *diagnosticsResponse) error {
	if err := bridge.Send(ctx, request); err != nil {
		return err
	}
	for {
		var raw json.RawMessage
		if err := bridge.Receive(ctx, &raw); err != nil {
			return err
		}
		var envelope appRuntime.AgentMessage
		if err := json.Unmarshal(raw, &envelope); err != nil {
			return fmt.Errorf("decode runtime diagnostics envelope: %w", err)
		}
		if !appRuntime.IsAgentReply(requestID, envelope) {
			continue
		}
		if envelope.Type == "error" {
			return &appRuntime.AgentError{Code: envelope.Code, Message: envelope.Message, Retryable: envelope.Retryable, Acceptance: envelope.Acceptance}
		}
		if err := json.Unmarshal(raw, response); err != nil {
			return fmt.Errorf("decode runtime diagnostics response: %w", err)
		}
		return nil
	}
}

func (c *Collector) Run(ctx context.Context, interval time.Duration) {
	_ = c.Collect(ctx)
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			_ = c.Collect(ctx)
		}
	}
}
