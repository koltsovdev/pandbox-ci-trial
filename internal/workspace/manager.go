package workspace

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"log/slog"
	"maps"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/koltsovdev/pandbox/internal/diagnostics"
	"github.com/koltsovdev/pandbox/internal/mobileview"
	"github.com/koltsovdev/pandbox/internal/observability"
	"github.com/koltsovdev/pandbox/internal/session"
	"github.com/koltsovdev/pandbox/internal/terminal"
)

var ErrCapacity = errors.New("workspace stream capacity exhausted")

type Config struct {
	RefreshEvery        time.Duration
	HeartbeatEvery      time.Duration
	CoalesceEvery       time.Duration
	ActivityEvery       time.Duration
	IdleRetention       time.Duration
	Now                 func() time.Time
	ClientQueueBytes    int
	MaxConnections      int
	MaxOwnerConnections int
}

func DefaultConfig() Config {
	return Config{RefreshEvery: 60 * time.Second, HeartbeatEvery: 5 * time.Second, ClientQueueBytes: 2 << 20, MaxConnections: 64, MaxOwnerConnections: 8}
}

type Manager struct {
	connectionDiagnostics diagnostics.Window

	ctx             context.Context
	cancel          context.CancelFunc
	source          Source
	cfg             Config
	epoch           string
	mu              sync.Mutex
	owners          map[string]*ownerProjection
	connections     int
	closed          bool
	sourceReads     atomic.Uint64
	slowClients     uint64
	queueHigh       int
	maxClientFrames int64
	maxClientBytes  int64
	done            chan struct{}
	loads           sync.WaitGroup
	// activity holds conversation activity marks apart from mu: a runner
	// marks every stored save, the activity tick reads them in batches.
	activity activityMarks
	// publications counts snapshot publications, for tests.
	publications uint64
	// mobileDevices is the one stream each mobile device holds.
	mobileDevices map[string]*Subscription
	// catalogs are the accepted version refreshes devices wait for.
	catalogs        map[catalogWatchKey]*catalogWatch
	catalogsReading bool
	// settingsRevision counts the settings events since the start, for logs.
	settingsRevision int64
}

type Stats struct {
	Connections          int    `json:"connections"`
	Owners               int    `json:"owners"`
	SourceReadsTotal     uint64 `json:"source_reads_total"`
	SlowClientsTotal     uint64 `json:"slow_clients_total"`
	ClientQueueHighWater int    `json:"client_queue_high_water_bytes"`
}

type ownerProjection struct {
	sourceExpires     map[string]time.Time
	profiles          *profileLoad
	profilesDirty     bool
	preparation       *preparationLoad
	preparationDirty  bool
	loaded            bool
	detached          time.Time
	pending           map[string]struct{}
	sessionLoads      map[string]bool
	flushAt           time.Time
	bootstrapping     int
	snapshot          Snapshot
	hashes            map[string][32]byte
	sequence          uint64
	clients           map[*Subscription]struct{}
	dirty             bool
	load              *projectionLoad
	metrics           *metricsLoad
	metricsDirty      bool
	integrations      *integrationLoad
	integrationsDirty bool
	publication       *snapshotPublication

	// mobile is the mobile publication, nil while no device watches.
	mobile              *mobilePublication
	mobileClients       int
	mobileBootstrapping int
	// profilesAttempted: a profile read has finished, whatever its outcome.
	profilesAttempted bool
	// inventoryFreshUntil is the freshness deadline of the last successful
	// inventory load, read by mobile streams without the lock.
	inventoryFreshUntil inventoryFreshness

	conversationChanges map[string]struct{}
	sessionModeRetries  int
	sessionModeRead     *sessionModeRead
	// summaryChanges are sandboxes whose scoped sidebar metadata read waits
	// for the next flush; summaryRead is the one batch of them in flight.
	summaryChanges map[string]struct{}
	summaryRead    *sessionModeRead
	unread         unreadRetry
}

type snapshotPublication struct {
	snapshotID string
	boundary   uint64
	epoch      string
	frames     []Message
	deadlines  map[string]time.Time
}

type projectionLoad struct {
	// Scoped changes covered by this load still need a read if it fails.
	summaryFallback map[string]struct{}
	done            chan struct{}
	err             error
}

type metricsLoad struct{}

type integrationLoad struct{ started time.Time }

type Subscription struct {
	writtenFrames      int64
	writtenBytes       int64
	diagnosticStreamID string

	manager         *Manager
	ownerID         string
	queue           chan Frame
	statisticsReady chan struct{}
	statistics      *Frame
	mu              sync.Mutex
	initial         []Frame
	initialNext     int
	snapshot        *snapshotPublication
	snapshotNext    int
	queuedBytes     int
	closed          bool

	audience            audience
	deviceID            string
	evicted             chan struct{}
	mobileSnapshot      *mobileSnapshot
	mobileNext          int
	inventoryFreshUntil *inventoryFreshness
}

func NewManager(parent context.Context, source Source, cfg Config) (*Manager, error) {
	if parent == nil || source == nil {
		return nil, errors.New("workspace manager dependencies are required")
	}
	if cfg.HeartbeatEvery <= 0 {
		cfg.HeartbeatEvery = 5 * time.Second
	}
	if cfg.MaxOwnerConnections <= 0 {
		cfg.MaxOwnerConnections = 8
	}
	if cfg.RefreshEvery <= 0 || cfg.ClientQueueBytes <= 0 || cfg.MaxConnections <= 0 {
		return nil, errors.New("workspace manager limits must be positive")
	}
	if cfg.CoalesceEvery <= 0 {
		cfg.CoalesceEvery = 300 * time.Millisecond
	}
	if cfg.ActivityEvery <= 0 {
		cfg.ActivityEvery = 5 * time.Second
	}
	if cfg.IdleRetention <= 0 {
		cfg.IdleRetention = time.Minute
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	ctx, cancel := context.WithCancel(parent)
	m := &Manager{ctx: ctx, cancel: cancel, source: source, cfg: cfg, epoch: randomEpoch(), owners: map[string]*ownerProjection{}, done: make(chan struct{}), mobileDevices: map[string]*Subscription{}, catalogs: map[catalogWatchKey]*catalogWatch{}}
	go m.run()
	return m, nil
}

func randomEpoch() string {
	var value [18]byte
	if _, err := rand.Read(value[:]); err != nil {
		panic(err)
	}
	return base64.RawURLEncoding.EncodeToString(value[:])
}

func (m *Manager) Close() { m.cancel(); <-m.done; m.loads.Wait() }

func (m *Manager) Stats() Stats {
	m.mu.Lock()
	defer m.mu.Unlock()
	return Stats{Connections: m.connections, Owners: len(m.owners), SourceReadsTotal: m.sourceReads.Load(), SlowClientsTotal: m.slowClients, ClientQueueHighWater: m.queueHigh}
}

func (m *Manager) Invalidate(ownerID string) { m.invalidateScope(ownerID, "", CauseMutation) }

func (m *Manager) InvalidateSession(ownerID, sessionID string) {
	m.invalidateScope(ownerID, sessionID, causeTerminalScope)
}

func (m *Manager) invalidateScope(ownerID, scope, cause string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	owner := m.owners[ownerID]
	if owner == nil || !owner.detached.IsZero() {
		return
	}
	countInvalidation(cause, !owner.flushAt.IsZero())
	if owner.pending == nil {
		owner.pending = map[string]struct{}{}
	}
	owner.pending[scope] = struct{}{}
	if scope == scopeIntegrations && owner.mobile != nil {
		owner.mobile.integrationsTouched = true
	}
	if scope == "" && owner.load != nil {
		owner.dirty = true
	}
	if owner.flushAt.IsZero() {
		owner.flushAt = m.cfg.Now().Add(m.cfg.CoalesceEvery)
	}
}

func (m *Manager) run() {
	defer close(m.done)
	ticker := time.NewTicker(m.cfg.RefreshEvery)
	defer ticker.Stop()
	heartbeat := time.NewTicker(m.cfg.HeartbeatEvery)
	defer heartbeat.Stop()
	coalesce := time.NewTicker(min(m.cfg.CoalesceEvery, 100*time.Millisecond))
	defer coalesce.Stop()
	stats := time.NewTicker(time.Minute)
	defer stats.Stop()
	activity := time.NewTicker(m.cfg.ActivityEvery)
	defer activity.Stop()
	for {
		select {
		case <-m.ctx.Done():
			m.mu.Lock()
			m.closed = true
			for _, owner := range m.owners {
				for client := range owner.clients {
					client.closeLocked()
				}
			}
			m.mu.Unlock()
			return
		case <-stats.C:
			m.publishTraffic()
		case <-coalesce.C:
			m.flushInvalidations()
		case <-activity.C:
			m.refreshActivity()
		case <-ticker.C:
			m.mu.Lock()
			owners := make([]string, 0, len(m.owners))
			for id, owner := range m.owners {
				if len(owner.clients) == 0 {
					continue
				}
				owners = append(owners, id)
			}
			m.mu.Unlock()
			for _, id := range owners {
				m.startRefresh(id)
			}
		case <-heartbeat.C:
			m.mu.Lock()
			for _, owner := range m.owners {
				if len(owner.clients) > 0 {
					m.heartbeatLocked(owner)
				}
			}
			m.mu.Unlock()
		}
	}
}

func (m *Manager) startRefresh(ownerID string) {
	m.mu.Lock()
	if m.closed || m.ctx.Err() != nil {
		m.mu.Unlock()
		return
	}
	owner := m.owners[ownerID]
	if owner == nil || (len(owner.clients) == 0 && owner.bootstrapping == 0) {
		m.mu.Unlock()
		return
	}
	if len(owner.sessionLoads) > 0 {
		if owner.pending == nil {
			owner.pending = map[string]struct{}{}
		}
		owner.pending[""] = struct{}{}
		owner.flushAt = m.cfg.Now().Add(m.cfg.CoalesceEvery)
		m.mu.Unlock()
		return
	}
	m.startProfilesLocked(ownerID, owner)
	m.startPreparationLocked(ownerID, owner)
	if owner.load != nil {
		owner.dirty = true
		countCoalescedRefresh()
		m.mu.Unlock()
		return
	}
	m.startLoadLocked(ownerID, owner, triggerTimer)
	m.mu.Unlock()
}

func (m *Manager) startLoadLocked(ownerID string, owner *ownerProjection, trigger string) *projectionLoad {
	countRefresh(trigger)
	if owner.sessionModeRead != nil {
		owner.sessionModeRead.superseded = true
	}
	operation := &projectionLoad{done: make(chan struct{})}
	if owner.summaryRead != nil && !owner.summaryRead.superseded {
		owner.summaryRead.superseded = true
		operation.summaryFallback = make(map[string]struct{}, len(owner.summaryRead.ids))
		for _, id := range owner.summaryRead.ids {
			operation.summaryFallback[id] = struct{}{}
		}
	}
	owner.load = operation
	previous := cloneSnapshot(owner.snapshot)
	m.loads.Add(1)
	go func() {
		defer m.loads.Done()
		for {
			started := m.cfg.Now()
			snapshot, err := m.load(m.ctx, ownerID, previous)
			m.observeRefreshDuration("refresh_max_ms", started)
			m.mu.Lock()
			owner := m.owners[ownerID]
			if owner == nil || owner.load != operation {
				m.mu.Unlock()
				return
			}
			if err == nil {
				initial := !owner.loaded
				owner.inventoryFreshUntil.Store(m.cfg.Now().Add(inventoryFreshRefreshes * m.cfg.RefreshEvery).UnixNano())
				if !snapshot.sessionModesPending {
					owner.sessionModeRetries = 0
				} else if !owner.snapshot.sessionModesPending {
					owner.sessionModeRetries = sessionModeRetryLimit
				}
				mergeCurrentMetrics(owner.snapshot, &snapshot)
				m.publishLocked(ownerID, owner, snapshot)
				m.startMetricsLocked(ownerID, owner)
				m.startIntegrationsLocked(ownerID, owner)
				if initial {
					m.startProfilesLocked(ownerID, owner)
					m.startPreparationLocked(ownerID, owner)
				}
			} else if owner.loaded {
				m.publishHealthLocked(owner, "degraded", "projection_refresh_failed")
			}
			if !owner.dirty || (len(owner.clients) == 0 && owner.bootstrapping == 0) {
				if (err != nil || snapshot.sessionModesPending) && len(owner.clients) > 0 {
					for sessionID := range operation.summaryFallback {
						m.requeueSessionSummaryLocked(owner, sessionID)
					}
				}
				operation.err = err
				owner.load = nil
				close(operation.done)
				m.mu.Unlock()
				return
			}
			owner.dirty = false
			previous = cloneSnapshot(owner.snapshot)
			m.mu.Unlock()
		}
	}()
	return operation
}

// startMetricsLocked starts a separately tracked diagnostic refresh. PID
// history is optional and must never share the inventory deadline: terminal
// inventory can be published immediately while a finite MongoDB read remains
// alive and later publishes an ordered delta through the same owner stream.
// Only a browser or service client shows PID samples: an owner watched by
// devices alone reads none.
func (m *Manager) startMetricsLocked(ownerID string, owner *ownerProjection) {
	pidSource, ok := m.source.(PIDSource)
	if !ok || !owner.loaded || !webViewersLocked(owner) || m.closed || m.ctx.Err() != nil {
		return
	}
	if owner.metrics != nil {
		owner.metricsDirty = true
		return
	}
	sessionIDs := activeSessionIDs(owner.snapshot)
	if len(sessionIDs) == 0 {
		return
	}
	operation := &metricsLoad{}
	owner.metrics = operation
	m.loads.Add(1)
	go func() {
		defer m.loads.Done()
		type metricResult struct {
			sessionID string
			sample    *observability.PIDSample
			err       error
		}
		results := make(chan metricResult, len(sessionIDs))
		jobs := make(chan string, len(sessionIDs))
		for _, sessionID := range sessionIDs {
			jobs <- sessionID
		}
		close(jobs)
		var reads sync.WaitGroup
		workerCount := min(8, len(sessionIDs))
		for range workerCount {
			reads.Add(1)
			go func() {
				defer reads.Done()
				for sessionID := range jobs {
					if m.ctx.Err() != nil {
						results <- metricResult{sessionID: sessionID, err: m.ctx.Err()}
						continue
					}
					// Queueing never consumes a Sandbox's read budget. A slow or
					// unavailable source therefore occupies at most one bounded
					// worker for this per-read deadline and cannot permanently
					// starve later healthy Sandboxes.
					readCtx, cancel := context.WithTimeout(m.ctx, 3*time.Second)
					m.observeSourceRead()
					sample, err := pidSource.LatestPIDSample(readCtx, sessionID)
					cancel()
					results <- metricResult{sessionID: sessionID, sample: sample, err: err}
				}
			}()
		}
		go func() {
			reads.Wait()
			close(results)
		}()

		samples := map[string]*observability.PIDSample{}
		var retired []string
		failed := false
		for item := range results {
			if item.err != nil {
				failed = true
			}
			if item.sample != nil {
				samples[item.sessionID] = item.sample
			} else if item.err == nil {
				retired = append(retired, item.sessionID)
			}
		}
		m.mu.Lock()
		owner := m.owners[ownerID]
		if owner == nil || owner.metrics != operation {
			m.mu.Unlock()
			return
		}
		next := cloneSnapshot(owner.snapshot)
		if failed {
			next.SourceHealth["metrics"] = "degraded"
		} else {
			next.SourceHealth["metrics"] = "healthy"
		}
		// A successful read without a sample confirms there is no current count.
		// Retire the cached one: the shared metrics deadline, renewed by healthy
		// neighbors, would otherwise keep presenting it as current.
		for _, id := range retired {
			delete(next.PIDSamples, id)
		}
		var observed time.Time
		for id, sample := range samples {
			if !snapshotHasActiveSession(next, id) {
				continue
			}
			current, exists := next.PIDSamples[id]
			if !exists || !sample.ObservedAt.Before(current.ObservedAt) {
				next.PIDSamples[id] = *sample
			}
			if observed.IsZero() || sample.ObservedAt.Before(observed) {
				observed = sample.ObservedAt
			}
		}
		if !observed.IsZero() {
			next.SourceObservedAt["metrics"] = observed
		}
		m.publishLocked(ownerID, owner, next)

		restart := owner.metricsDirty
		owner.metricsDirty = false
		owner.metrics = nil
		if restart {
			m.startMetricsLocked(ownerID, owner)
		}
		m.mu.Unlock()
	}()
}

// Integration verification can include an authenticated runtime round-trip.
// It has its own bounded lifecycle so Sandbox and Tab inventory is published
// without waiting for an optional provider.
func (m *Manager) startIntegrationsLocked(ownerID string, owner *ownerProjection) {
	source, ok := m.source.(IntegrationSource)
	if !ok || !owner.loaded || (len(owner.clients) == 0 && owner.bootstrapping == 0) || m.closed || m.ctx.Err() != nil {
		m.observeIntegration(ownerID, owner, "schedule", "skipped", nil)
		return
	}
	if owner.integrations != nil {
		m.observeIntegration(ownerID, owner, "schedule", "coalesced", nil)
		owner.integrationsDirty = true
		return
	}
	operation := &integrationLoad{started: time.Now()}
	owner.integrations = operation
	m.observeIntegration(ownerID, owner, "schedule", "scheduled", nil)
	m.loads.Add(1)
	go func() {
		defer m.loads.Done()
		ctx, cancel := context.WithTimeout(m.ctx, 12*time.Second)
		m.observeSourceRead()
		if emit, _, _ := m.connectionDiagnostics.Allow(ownerID+":read_start", "started"); emit {
			slog.Info("Workspace integration refresh started", "event", "codex_workspace_read_start", "owner_id", diagnostics.ID(ownerID), "started_at", operation.started)
		}
		status, err := source.IntegrationStatus(ctx, ownerID)
		cancel()

		m.mu.Lock()
		defer m.mu.Unlock()
		owner := m.owners[ownerID]
		if owner == nil || owner.integrations != operation {
			return
		}
		next := cloneSnapshot(owner.snapshot)
		if err == nil {
			if status.signIn.err != nil {
				m.observeSignIn(ownerID, status.signIn.err)
				status.signIn = signInState{err: status.signIn.err}
				if owner.snapshot.Integrations != nil {
					status.signIn.running = owner.snapshot.Integrations.signIn.running
				}
			}
			next.Integrations = &status
			next.SourceHealth["integrations"] = "healthy"
			next.SourceObservedAt["integrations"] = time.Now().UTC()
		} else {
			next.SourceHealth["integrations"] = "degraded"
		}
		m.publishLocked(ownerID, owner, next)
		outcome := "completed"
		if err != nil {
			outcome = "read_failed"
		}
		m.observeIntegration(ownerID, owner, "read_complete", outcome, err)
		restart := owner.integrationsDirty
		owner.integrationsDirty = false
		owner.integrations = nil
		if restart {
			m.startIntegrationsLocked(ownerID, owner)
		}
	}()
}

func activeSessionIDs(snapshot Snapshot) []string {
	result := make([]string, 0, len(snapshot.Sessions))
	for _, value := range snapshot.Sessions {
		if value.Status != session.StateDeleted {
			result = append(result, value.ID)
		}
	}
	return result
}

func snapshotHasActiveSession(snapshot Snapshot, sessionID string) bool {
	for _, value := range snapshot.Sessions {
		if value.ID == sessionID {
			return value.Status != session.StateDeleted
		}
	}
	return false
}

func mergeCurrentMetrics(current Snapshot, next *Snapshot) {
	mergeCurrentPreparation(current, next)
	if current.Integrations != nil {
		value := *current.Integrations
		next.Integrations = &value
	}
	if next.PIDSamples == nil {
		next.PIDSamples = map[string]observability.PIDSample{}
	}
	// Inventory only copies samples; the metrics refresh owns them. A copy of a
	// sample that metrics retired meanwhile must not be published again.
	for _, sessionID := range activeSessionIDs(*next) {
		sample, ok := current.PIDSamples[sessionID]
		if !ok {
			delete(next.PIDSamples, sessionID)
			continue
		}
		candidate, exists := next.PIDSamples[sessionID]
		if !exists || !sample.ObservedAt.Before(candidate.ObservedAt) {
			next.PIDSamples[sessionID] = sample
		}
	}
	if status, ok := current.SourceHealth["metrics"]; ok {
		next.SourceHealth["metrics"] = status
	}
	if observedAt, ok := current.SourceObservedAt["metrics"]; ok {
		next.SourceObservedAt["metrics"] = observedAt
	}
	if status, ok := current.SourceHealth["integrations"]; ok {
		next.SourceHealth["integrations"] = status
	}
	if observedAt, ok := current.SourceObservedAt["integrations"]; ok {
		next.SourceObservedAt["integrations"] = observedAt
	}
}

func (m *Manager) load(ctx context.Context, ownerID string, previous Snapshot) (Snapshot, error) {
	loadCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	m.observeSourceRead()
	records, err := m.source.ListSessions(loadCtx, ownerID)
	if err != nil {
		return Snapshot{}, err
	}
	now := time.Now().UTC()
	result := Snapshot{runtimeFailures: map[string]struct{}{}, Sessions: make([]Session, 0, len(records)), Terminals: map[string][]Terminal{}, TerminalLimits: map[string]int{}, TerminalCursors: map[string]string{}, PIDSamples: map[string]observability.PIDSample{}, SourceHealth: map[string]string{"mongodb": "healthy", "runtime": "healthy"}, SourceObservedAt: map[string]time.Time{"mongodb": now}}
	_, hasPIDSource := m.source.(PIDSource)
	if hasPIDSource {
		result.SourceHealth["metrics"] = previous.SourceHealth["metrics"]
		if result.SourceHealth["metrics"] == "" {
			result.SourceHealth["metrics"] = "degraded"
		}
	}
	if observed := previous.SourceObservedAt["runtime"]; !observed.IsZero() {
		result.SourceObservedAt["runtime"] = observed
	}
	if observed := previous.SourceObservedAt["metrics"]; !observed.IsZero() {
		result.SourceObservedAt["metrics"] = observed
	}
	conversations := m.readSessionConversations(loadCtx, ownerID, records)
	inventoryCapacity := make(chan struct{}, 8)
	type terminalResult struct {
		sessionID string
		tabs      []Terminal
		limit     int
		cursor    string
		err       error
	}
	results := make(chan terminalResult, len(records))
	pending := 0
	remaining := make(map[string]struct{}, len(records))
	for _, record := range records {
		result.Sessions = append(result.Sessions, projectSession(record))
		if record.Status == session.StateDeleted {
			continue
		}
		if record.IsHeadless() {
			result.Terminals[record.ID] = []Terminal{}
			result.TerminalLimits[record.ID] = 0
			continue
		}
		pending++
		remaining[record.ID] = struct{}{}
		go func(sessionID string) {
			select {
			case inventoryCapacity <- struct{}{}:
				defer func() { <-inventoryCapacity }()
			case <-loadCtx.Done():
				results <- terminalResult{sessionID: sessionID, err: loadCtx.Err()}
				return
			}
			requestCtx, requestCancel := context.WithTimeout(loadCtx, 3*time.Second)
			defer requestCancel()
			m.observeSourceRead()
			tabs, limit, cursor, listErr := m.source.ListTerminals(requestCtx, ownerID, sessionID)
			if listErr != nil {
				results <- terminalResult{sessionID: sessionID, err: listErr}
				return
			}
			projected := make([]Terminal, 0, len(tabs))
			for _, tab := range tabs {
				if tab.ClosedAt == nil {
					projected = append(projected, projectTerminal(tab))
				}
			}
			results <- terminalResult{sessionID: sessionID, tabs: projected, limit: limit, cursor: cursor}
		}(record.ID)
		if previousSample, found := previous.PIDSamples[record.ID]; found {
			result.PIDSamples[record.ID] = previousSample
		}
	}
	for pending > 0 {
		select {
		case item := <-results:
			pending--
			delete(remaining, item.sessionID)
			if item.err != nil {
				result.runtimeFailures[item.sessionID] = struct{}{}
				result.SourceHealth["runtime"] = "degraded"
				result.Terminals[item.sessionID] = append([]Terminal(nil), previous.Terminals[item.sessionID]...)
				if limit, ok := previous.TerminalLimits[item.sessionID]; ok {
					result.TerminalLimits[item.sessionID] = limit
				}
				if cursor, ok := previous.TerminalCursors[item.sessionID]; ok {
					result.TerminalCursors[item.sessionID] = cursor
				}
				continue
			}
			result.Terminals[item.sessionID] = item.tabs
			result.TerminalLimits[item.sessionID] = item.limit
			result.TerminalCursors[item.sessionID] = item.cursor
		case <-loadCtx.Done():
			result.SourceHealth["runtime"] = "degraded"
			for sessionID := range remaining {
				result.runtimeFailures[sessionID] = struct{}{}
				result.Terminals[sessionID] = append([]Terminal(nil), previous.Terminals[sessionID]...)
				if limit, ok := previous.TerminalLimits[sessionID]; ok {
					result.TerminalLimits[sessionID] = limit
				}
				if cursor, ok := previous.TerminalCursors[sessionID]; ok {
					result.TerminalCursors[sessionID] = cursor
				}
			}
			pending = 0
		}
	}
	if result.SourceHealth["runtime"] == "healthy" {
		result.SourceObservedAt["runtime"] = now
	}
	applySessionConversations(&result, previous, conversations)
	slices.SortFunc(result.Sessions, func(a, b Session) int { return a.CreatedAt.Compare(b.CreatedAt) })
	return result, nil
}

func projectSession(r session.Record) Session {
	var initial *InitialTerminal
	if r.InitialTerminal != nil {
		initial = &InitialTerminal{OperationID: r.InitialTerminal.OperationID, Title: r.InitialTerminal.Title, LaunchKind: r.InitialTerminal.LaunchKind}
	}
	mode := r.LaunchMode
	if mode == "" {
		mode = session.LaunchInteractive
	}
	sessionMode := SessionModeSolo
	if r.IsHeadless() {
		sessionMode = ""
	}
	mobile := mobileview.NewSessionBase(r)
	return Session{mobile: &mobile, creationOrigin: r.CreationOrigin, SessionMode: sessionMode, Recap: r.VisibleRecap(), RecapEnabled: r.RecapEnabled, RecapSettingRevision: r.RecapSettingRevision, Title: r.Title, DisplayTitle: session.DisplayTitle(r), TaskDescription: r.TaskDescription, ReadyForWork: r.IsReadyForWork(), ProjectPreparation: r.ProjectPreparation, Incompatibility: r.PublicIncompatibility(), ID: r.ID, DisplayIdentity: r.DisplayIdentity, RepositoryID: r.RepositoryID, RepositoryPath: session.SafeRepositoryPath(r.RepositoryPath), LaunchMode: mode, AgentSelection: r.AgentSelection, AgentSelectionRevision: r.AgentSelectionRevision, ViewRevision: r.ViewRevision, FirstWorkReadyAt: r.FirstWorkReadyAt, Capabilities: r.Capabilities, Tools: r.Tools, Status: r.Status, Failure: r.Failure, ProvisioningPhase: r.ProvisioningPhase, RuntimeReachable: r.RuntimeReachable, ActiveExecutions: r.ActiveExecutions, executionObservation: r.ExecutionObservation, InitialTerminal: initial, Provisioning: r.Provisioning, DeletionRequestedAt: r.DeletionRequestedAt, DeletionPhase: r.DeletionPhase, DeletionError: r.DeletionError, OperationID: r.OperationID, UpdatedAt: r.UpdatedAt, CreatedAt: r.CreatedAt}
}
func projectTerminal(r terminal.Record) Terminal {
	return Terminal{RecapRevision: r.RecapRevision, Recap: r.VisibleRecap(), RecapEnabled: r.RecapEnabled, RecapSettingRevision: r.RecapSettingRevision, ID: r.ID, SessionID: r.SessionID, OperationID: r.OperationID, Generation: r.Generation, Title: r.Title, TitleRevision: r.TitleRevision, TitleUpdatedAt: r.TitleUpdatedAt, LaunchKind: r.LaunchKind, Agent: r.Agent, State: r.State, ControllerEpoch: r.ControllerEpoch, DisplayState: r.DisplayState, DisplayReason: r.DisplayReason, EndReason: r.EndReason, StartFailureStage: r.StartFailureStage, ExitCode: r.ExitCode, CloseOperationID: r.CloseOperationID, StopRequestedAt: r.StopRequestedAt, CleanupStatus: r.CleanupStatus, CleanupReason: r.CleanupReason, ForceCloseRequested: r.ForceCloseRequested, ClosedAt: r.ClosedAt, RuntimeIncarnation: r.RuntimeIncarnation}
}

func (m *Manager) Subscribe(ctx context.Context, ownerID string) (*Subscription, error) {
	return m.subscribe(ctx, ownerID, "")
}

// subscribe serves a browser or service client, or with a device id a
// mobile one.
func (m *Manager) subscribe(ctx context.Context, ownerID, deviceID string) (*Subscription, error) {
	mobile := deviceID != ""
	m.mu.Lock()
	owner := m.owners[ownerID]
	if owner != nil && !owner.detached.IsZero() {
		delete(m.owners, ownerID)
	}
	owner = m.ensureOwnerLocked(ownerID)
	owner.bootstrapping++
	if mobile {
		owner.mobileBootstrapping++
	}
	m.mu.Unlock()
	// The count belongs to the projection it was taken on, whatever owner
	// the subscription ends up joining.
	counted := owner
	defer func() {
		m.mu.Lock()
		defer m.mu.Unlock()
		if m.owners[ownerID] == counted {
			counted.bootstrapping--
			if mobile {
				counted.mobileBootstrapping--
			}
			// The same detach as Close: a projection left without
			// clients drops its pending refresh too.
			m.markDetachedLocked(counted)
		}
	}()
	for {
		m.mu.Lock()
		if m.closed || m.ctx.Err() != nil {
			m.mu.Unlock()
			return nil, context.Canceled
		}
		owner := m.ensureOwnerLocked(ownerID)
		if owner.loaded {
			m.mu.Unlock()
			break
		}
		operation := owner.load
		if operation == nil {
			operation = m.startLoadLocked(ownerID, owner, triggerSubscription)
		}
		m.mu.Unlock()
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-operation.done:
			if operation.err != nil {
				return nil, operation.err
			}
		}
	}
	m.mu.Lock()
	owner = m.ensureOwnerLocked(ownerID)
	if !mobile && (m.connections >= m.cfg.MaxConnections || len(owner.clients) >= m.cfg.MaxOwnerConnections) {
		m.mu.Unlock()
		return nil, ErrCapacity
	}
	if !owner.loaded {
		m.mu.Unlock()
		return nil, errors.New("workspace projection unavailable")
	}
	queueItems := m.cfg.ClientQueueBytes / 1024
	if queueItems < 64 {
		queueItems = 64
	}
	if queueItems > 4096 {
		queueItems = 4096
	}
	s := &Subscription{diagnosticStreamID: diagnostics.RequestID(ctx), manager: m, ownerID: ownerID, queue: make(chan Frame, queueItems), statisticsReady: make(chan struct{}, 1), audience: audienceWeb}
	if mobile {
		// A stream that ended meanwhile must not replace the device's live
		// one: the old one would be told not to reconnect.
		if m.closed || m.ctx.Err() != nil {
			m.mu.Unlock()
			return nil, context.Canceled
		}
		if err := ctx.Err(); err != nil {
			m.mu.Unlock()
			return nil, err
		}
		s.audience, s.deviceID, s.evicted, s.inventoryFreshUntil = audienceMobile, deviceID, make(chan struct{}), &owner.inventoryFreshUntil
		// The snapshot carries the connection as it holds now, not at the
		// last read.
		m.refreshMobileCodexLocked(owner)
		if err := m.admitMobileLocked(owner, s); err != nil {
			m.mu.Unlock()
			return nil, err
		}
		m.enqueueMobileSnapshotLocked(owner, s)
		slog.Info("Workspace subscription delivery mode", "event", "codex_workspace_subscription", "owner_id", diagnostics.ID(ownerID), "stream_id", diagnostics.RequestID(ctx), "outcome", "mobile_snapshot", "mobile_sequence", owner.mobile.sequence)
		m.mu.Unlock()
		return s, nil
	}
	// The first browser of an owner devices already watch starts the
	// metrics they did not read.
	devicesAlone := owner.mobileClients > 0 && len(owner.clients) == owner.mobileClients
	m.addClientLocked(owner, s)
	if devicesAlone && owner.metrics == nil {
		m.startMetricsLocked(ownerID, owner)
	}
	m.enqueueSnapshotLocked(owner, s)
	slog.Info("Workspace subscription delivery mode", "event", "codex_workspace_subscription", "owner_id", diagnostics.ID(ownerID), "stream_id", diagnostics.RequestID(ctx), "outcome", "snapshot", "workspace_sequence", owner.sequence)
	m.observeIntegration(ownerID, owner, "subscribe", "snapshot", nil)
	m.mu.Unlock()
	return s, nil
}

func cloneSnapshot(source Snapshot) Snapshot {
	result := Snapshot{
		runtimeFailures:     maps.Clone(source.runtimeFailures),
		sessionModesPending: source.sessionModesPending,
		Sessions:            append([]Session(nil), source.Sessions...),
		Terminals:           make(map[string][]Terminal, len(source.Terminals)),
		TerminalLimits:      make(map[string]int, len(source.TerminalLimits)),
		TerminalCursors:     make(map[string]string, len(source.TerminalCursors)),
		PIDSamples:          make(map[string]observability.PIDSample, len(source.PIDSamples)),
		SourceHealth:        make(map[string]string, len(source.SourceHealth)),
		SourceObservedAt:    make(map[string]time.Time, len(source.SourceObservedAt)),
	}
	result.EnvironmentProfiles = append(source.EnvironmentProfiles[:0:0], source.EnvironmentProfiles...)
	if source.Preparation != nil {
		value := *source.Preparation
		result.Preparation = &value
	}
	if source.Integrations != nil {
		value := *source.Integrations
		result.Integrations = &value
	}
	for id, values := range source.Terminals {
		result.Terminals[id] = append([]Terminal(nil), values...)
	}
	for id, value := range source.TerminalLimits {
		result.TerminalLimits[id] = value
	}
	for id, value := range source.TerminalCursors {
		result.TerminalCursors[id] = value
	}
	for id, value := range source.PIDSamples {
		result.PIDSamples[id] = value
	}
	for id, value := range source.SourceHealth {
		result.SourceHealth[id] = value
	}
	for id, value := range source.SourceObservedAt {
		result.SourceObservedAt[id] = value
	}
	return result
}

func (m *Manager) ensureOwnerLocked(ownerID string) *ownerProjection {
	owner := m.owners[ownerID]
	if owner == nil {
		owner = &ownerProjection{snapshot: Snapshot{Terminals: map[string][]Terminal{}, TerminalLimits: map[string]int{}, TerminalCursors: map[string]string{}, PIDSamples: map[string]observability.PIDSample{}, SourceHealth: map[string]string{}, SourceObservedAt: map[string]time.Time{}}, hashes: map[string][32]byte{}, clients: map[*Subscription]struct{}{}}
		m.owners[ownerID] = owner
	}
	return owner
}

func (m *Manager) enqueueSnapshotLocked(owner *ownerProjection, s *Subscription) {
	publication := owner.publication
	if publication == nil || publication.boundary != owner.sequence {
		snapshot := cloneSnapshot(owner.snapshot)
		frames := make([]Message, 0, len(snapshot.Sessions)+len(snapshot.Terminals)*2+1)
		for _, value := range snapshot.Sessions {
			frames = append(frames, Message{Type: "snapshot.chunk", Kind: "session", ID: value.ID, Data: value})
		}
		for sessionID, values := range snapshot.Terminals {
			frames = append(frames,
				Message{Type: "snapshot.chunk", Kind: "terminal_limit", ID: sessionID, Data: snapshot.TerminalLimits[sessionID]},
				Message{Type: "snapshot.chunk", Kind: "terminal_cursor", ID: sessionID, Data: snapshot.TerminalCursors[sessionID]},
			)
			for _, value := range values {
				frames = append(frames, Message{Type: "snapshot.chunk", Kind: "terminal", ID: value.ID, Data: value})
			}
		}
		for sessionID, sample := range snapshot.PIDSamples {
			frames = append(frames, Message{Type: "snapshot.chunk", Kind: "pid_sample", ID: sessionID, Data: sample})
		}
		if snapshot.Integrations != nil {
			frames = append(frames, Message{Type: "snapshot.chunk", Kind: "integrations", ID: "owner", Data: snapshot.Integrations})
		}
		for _, value := range snapshot.EnvironmentProfiles {
			frames = append(frames, Message{Type: "snapshot.chunk", Kind: "environment_profile", ID: value.ID, Data: value})
		}
		if snapshot.Preparation != nil {
			frames = append(frames, Message{Type: "snapshot.chunk", Kind: "preparation", ID: "installation", Data: snapshot.Preparation})
		}
		frames = append(frames, Message{Type: "snapshot.end"})
		publication = &snapshotPublication{snapshotID: randomEpoch(), boundary: owner.sequence, epoch: m.epoch, frames: frames, deadlines: cloneDeadlines(owner.sourceExpires)}
		owner.publication = publication
	}
	begin := Message{Type: "snapshot.begin", Data: map[string]any{"source_health": owner.snapshot.SourceHealth, "source_observed_at": owner.snapshot.SourceObservedAt, "fresh_for_ms": m.freshnessLocked(owner), "server_time": m.cfg.Now().UTC()}}
	s.initial = append(s.initial, encodeSnapshotFrame(publication, begin))
	// Serialize only one immediately useful frame under the manager lock. The
	// remaining immutable plan is shared and encoded lazily by each reader.
	if len(publication.frames) > 0 {
		s.initial = append(s.initial, encodeSnapshotFrame(publication, publication.frames[0]))
		s.snapshotNext = 1
	}
	if s.snapshotNext < len(publication.frames) {
		s.snapshot = publication
	}
}

func encodeSnapshotFrame(publication *snapshotPublication, message Message) Frame {
	message.Epoch = publication.epoch
	message.Sequence = publication.boundary
	message.SnapshotID = publication.snapshotID
	message.SnapshotBoundary = publication.boundary
	message.deadlines = publication.deadlines
	message = integrationMessageForDelivery(message, time.Now())
	message.Data = wireProjection(message.Data)
	return encodeFrame(message)
}

func (m *Manager) publishLocked(ownerID string, owner *ownerProjection, next Snapshot) {
	m.publications++
	m.updateFreshnessLocked(owner, next)
	nextHashes := snapshotHashes(next)
	integrationChanged := owner.hashes["integrations:owner"] != nextHashes["integrations:owner"]
	previousSessions := make(map[string]*Session, len(owner.snapshot.Sessions))
	for i := range owner.snapshot.Sessions {
		old := &owner.snapshot.Sessions[i]
		previousSessions["session:"+old.ID] = old
	}
	resources := map[string]Message{}
	for _, value := range next.Sessions {
		key := "session:" + value.ID
		resources[key] = Message{Type: "resource.upsert", Kind: "session", ID: value.ID, Data: value}
	}
	for sessionID, values := range next.Terminals {
		key := "terminal_limit:" + sessionID
		resources[key] = Message{Type: "resource.upsert", Kind: "terminal_limit", ID: sessionID, Data: next.TerminalLimits[sessionID]}
		key = "terminal_cursor:" + sessionID
		resources[key] = Message{Type: "resource.upsert", Kind: "terminal_cursor", ID: sessionID, Data: next.TerminalCursors[sessionID]}
		for _, value := range values {
			key = "terminal:" + value.ID
			resources[key] = Message{Type: "resource.upsert", Kind: "terminal", ID: value.ID, Data: value}
		}
	}
	for sessionID, sample := range next.PIDSamples {
		resources["pid_sample:"+sessionID] = Message{Type: "resource.upsert", Kind: "pid_sample", ID: sessionID, Data: sample}
	}
	if next.Integrations != nil {
		resources["integrations:owner"] = Message{Type: "resource.upsert", Kind: "integrations", ID: "owner", Data: next.Integrations}
	}
	for _, value := range next.EnvironmentProfiles {
		resources["environment_profile:"+value.ID] = Message{Type: "resource.upsert", Kind: "environment_profile", ID: value.ID, Data: value}
	}
	if next.Preparation != nil {
		resources["preparation:installation"] = Message{Type: "resource.upsert", Kind: "preparation", ID: "installation", Data: next.Preparation}
	}
	for key, hash := range nextHashes {
		changed := owner.hashes[key] != hash
		if old := previousSessions[key]; !changed && old != nil && old.ReadyForWork {
			current := resources[key].Data.(Session)
			// A change and its reversal can fall between reads. Send the
			// latest revision to fence a late REST response from the gap.
			changed = current.ViewRevision-old.ViewRevision > 1
			if !changed && sessionClocksChanged(old, &current) {
				diagnostics.CountTraffic(trafficEvent, "session_frames_suppressed", int64(len(owner.clients)-owner.mobileClients))
			}
		}
		if changed {
			m.broadcastLocked(owner, resources[key])
			if value, ok := resources[key].Data.(Terminal); ok && value.Agent != nil {
				var before *terminal.AgentMetadata
				for _, old := range owner.snapshot.Terminals[value.SessionID] {
					if old.ID == value.ID {
						before = old.Agent
						break
					}
				}
				a := value.Agent
				if before == nil || before.Activity != a.Activity || before.PendingInputCount != a.PendingInputCount || before.ObserverState != a.ObserverState || before.BindingState != a.BindingState || before.Binding != a.Binding || before.StatusReasonCode != a.StatusReasonCode || before.ModelState != a.ModelState || before.EffortState != a.EffortState || before.Model != a.Model || before.Effort != a.Effort {
					slog.Info("Agent metadata queued for Workspace delivery", "event", "agent_metadata_delivery", "component", "agent_observer", "agent_kind", a.Kind, "outcome", "queued", "sandbox_id", value.SessionID, "terminal_id", value.ID, "runtime_incarnation", value.RuntimeIncarnation, "agent_revision", a.Revision, "activity", diagnostics.ID(a.Activity), "pending_input_count", a.PendingInputCount, "projection_revision", owner.sequence, "observer_state", diagnostics.ID(a.ObserverState), "binding_state", diagnostics.ID(a.BindingState), "model_state", diagnostics.ID(a.ModelState), "effort_state", diagnostics.ID(a.EffortState), "status_reason_code", diagnostics.ID(a.StatusReasonCode), "model", diagnostics.ID(a.Model), "effort", diagnostics.ID(a.Effort), "thread_id", diagnostics.ID(a.Binding))
				}
			}
		}
	}
	for key := range owner.hashes {
		if _, ok := nextHashes[key]; !ok {
			kind, id, _ := splitKey(key)
			m.broadcastLocked(owner, Message{Type: "resource.remove", Kind: kind, ID: id, Data: removedResource(owner.snapshot, kind, id)})
		}
	}
	for source, status := range next.SourceHealth {
		observedAt := next.SourceObservedAt[source]
		if owner.snapshot.SourceHealth[source] != status {
			m.broadcastLocked(owner, Message{Type: "source.health", Kind: source, Data: map[string]any{"status": status, "observed_at": observedAt}})
		}
	}
	if owner.mobile != nil {
		m.publishMobileLocked(owner, next)
	}
	owner.snapshot = next
	owner.hashes = nextHashes
	owner.loaded = true
	owner.publication = nil
	outcome := "no_change"
	if integrationChanged {
		outcome = "published"
	}
	m.observeIntegration(ownerID, owner, "publication", outcome, nil)
}

func removedResource(snapshot Snapshot, kind, id string) any {
	switch kind {
	case "session":
		for _, value := range snapshot.Sessions {
			if value.ID == id {
				return value
			}
		}
	case "terminal":
		for _, values := range snapshot.Terminals {
			for _, value := range values {
				if value.ID == id {
					return value
				}
			}
		}
	case "pid_sample":
		return snapshot.PIDSamples[id]
	case "integrations":
		return snapshot.Integrations
	case "environment_profile":
		for _, value := range snapshot.EnvironmentProfiles {
			if value.ID == id {
				return value
			}
		}
	case "preparation":
		return snapshot.Preparation
	}
	return nil
}

func sessionClocksChanged(a, b *Session) bool {
	return a.ViewRevision != b.ViewRevision || !a.UpdatedAt.Equal(b.UpdatedAt) ||
		(a.Provisioning != nil && b.Provisioning != nil && a.Provisioning.Revision != b.Provisioning.Revision)
}

func snapshotHashes(snapshot Snapshot) map[string][32]byte {
	result := map[string][32]byte{}
	for _, value := range snapshot.Sessions {
		// A healthy runtime poll advances these fields alone. Keep their
		// current values in both snapshots and updates sent to the client.
		if value.ReadyForWork {
			value.ViewRevision, value.UpdatedAt = 0, time.Time{}
			if value.Provisioning != nil {
				provisioning := *value.Provisioning
				provisioning.Revision = 0
				value.Provisioning = &provisioning
			}
		}
		payload, _ := json.Marshal(wireProjection(value))
		result["session:"+value.ID] = sha256.Sum256(payload)
	}
	for sessionID, values := range snapshot.Terminals {
		payload, _ := json.Marshal(snapshot.TerminalLimits[sessionID])
		result["terminal_limit:"+sessionID] = sha256.Sum256(payload)
		payload, _ = json.Marshal(snapshot.TerminalCursors[sessionID])
		result["terminal_cursor:"+sessionID] = sha256.Sum256(payload)
		for _, value := range values {
			value.Agent = terminal.SemanticAgent(value.Agent)
			payload, _ = json.Marshal(wireProjection(value))
			result["terminal:"+value.ID] = sha256.Sum256(payload)
		}
	}
	for sessionID, sample := range snapshot.PIDSamples {
		payload, _ := json.Marshal(withoutObservation(sample))
		result["pid_sample:"+sessionID] = sha256.Sum256(payload)
	}
	if snapshot.Integrations != nil {
		value := *snapshot.Integrations
		value.Codex.FreshForMS = 0
		value.Codex.CheckedAt = nil
		value.Codex.LastSuccessAt = nil
		value.Codex.FreshUntil = nil
		value.Codex.AccessExpiresAt = nil
		value.Codex.RuntimeRevision = 0
		value.Codex.Revision = 0
		payload, _ := json.Marshal(value)
		result["integrations:owner"] = sha256.Sum256(payload)
	}
	for _, value := range snapshot.EnvironmentProfiles {
		payload, _ := json.Marshal(wireProjection(value))
		result["environment_profile:"+value.ID] = sha256.Sum256(payload)
	}
	if snapshot.Preparation != nil {
		payload, _ := json.Marshal(wireProjection(snapshot.Preparation))
		result["preparation:installation"] = sha256.Sum256(payload)
	}
	return result
}

func splitKey(key string) (string, string, bool) {
	for i := 0; i < len(key); i++ {
		if key[i] == ':' {
			return key[:i], key[i+1:], true
		}
	}
	return key, "", false
}
func (m *Manager) publishHealthLocked(owner *ownerProjection, status, reason string) {
	if owner.snapshot.SourceHealth["projection"] == status {
		return
	}
	if owner.snapshot.SourceHealth == nil {
		owner.snapshot.SourceHealth = map[string]string{}
	}
	if owner.snapshot.SourceObservedAt == nil {
		owner.snapshot.SourceObservedAt = map[string]time.Time{}
	}
	owner.snapshot.SourceHealth["projection"] = status
	owner.publication = nil
	m.broadcastLocked(owner, Message{Type: "source.health", Kind: "projection", Data: map[string]string{"status": status}, Reason: reason})
	m.publishMobileHealthLocked(owner, owner.snapshot)
}
func (m *Manager) broadcastLocked(owner *ownerProjection, message Message) {
	diagnostics.CountTraffic("workspace_stream_stats", "publications", 1)
	owner.sequence++
	message.Epoch = m.epoch
	message.Sequence = owner.sequence
	message.deadlines = cloneDeadlines(owner.sourceExpires)
	message = integrationMessageForDelivery(message, time.Now().UTC())
	message.Data = wireProjection(message.Data)
	frame := encodeFrame(message)
	for client := range owner.clients {
		if client.audience == audienceWeb && !client.enqueueLocked(frame, m.cfg.ClientQueueBytes) {
			m.dropClientLocked(owner, client, true)
		}
	}
}

func integrationMessageForDelivery(message Message, now time.Time) Message {
	message.FreshForMS = remainingFreshness(message.deadlines, now)
	if message.Kind == "environment_profile" {
		message.ServerTime = now.UTC().Format(time.RFC3339Nano)
	}
	if message.Kind != "integrations" || message.Data == nil {
		return message
	}
	var status IntegrationStatus
	switch value := message.Data.(type) {
	case *IntegrationStatus:
		status = *value
	case IntegrationStatus:
		status = value
	default:
		return message
	}
	status.Codex = codexConnectionAt(status.Codex, now)
	message.Data = &status
	return message
}

// codexConnectionAt is the connection as it holds now: a connected one past
// its freshness or its access is unavailable until the next check.
func codexConnectionAt(status CodexConnectionStatus, now time.Time) CodexConnectionStatus {
	if status.State != "connected" {
		return status
	}
	deadline := status.FreshUntil
	if deadline == nil || status.AccessExpiresAt == nil || !now.Before(*deadline) || !now.Before(*status.AccessExpiresAt) {
		return staleCodexConnection(status)
	}
	status.FreshForMS = max(0, min(deadline.Sub(now), status.AccessExpiresAt.Sub(now)).Milliseconds())
	return status
}

func staleCodexConnection(status CodexConnectionStatus) CodexConnectionStatus {
	status.State, status.Reason, status.FreshForMS = "unavailable", "verification_stale", 0
	return status
}

func (s *Subscription) enqueueLocked(frame Frame, limit int) bool {
	payload := frame.Payload
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return false
	}
	if len(payload) > 64<<10 || s.queuedBytes+len(payload) > limit {
		slog.Warn("Workspace client queue dropped", "event", "codex_workspace_queue_drop", "owner_id", diagnostics.ID(s.ownerID), "stream_id", s.diagnosticStreamID, "outcome", "queue_limit")
		s.closeNoLock()
		return false
	}
	if s.statistics != nil && s.queuedBytes+len(payload)+len(s.statistics.Payload) > limit {
		s.statistics = nil
	}
	copyPayload := append([]byte(nil), payload...)
	frame.Payload = copyPayload
	s.queuedBytes += len(copyPayload)
	if s.queuedBytes > s.manager.queueHigh {
		s.manager.queueHigh = s.queuedBytes
	}
	select {
	case s.queue <- frame:
		return true
	default:
		slog.Warn("Workspace client queue dropped", "event", "codex_workspace_queue_drop", "owner_id", diagnostics.ID(s.ownerID), "stream_id", s.diagnosticStreamID, "outcome", "queue_items")
		s.closeNoLock()
		return false
	}
}
func (s *Subscription) Next(ctx context.Context) ([]byte, error) {
	frame, err := s.NextFrame(ctx)
	return frame.Payload, err
}

// NextFrame is the common exit of every frame a subscription delivers:
// initial, queued and statistics frames alike pass the audience barrier.
func (s *Subscription) NextFrame(ctx context.Context) (Frame, error) {
	for {
		frame, err := s.nextFrame(ctx)
		if err != nil {
			return Frame{}, err
		}
		if frame.Type == "" {
			continue
		}
		// The label is checked as the frame left its source, before a
		// lazy mobile frame is encoded.
		if err := s.checkAudience(frame); err != nil {
			return Frame{}, err
		}
		if s.audience == audienceMobile {
			return s.renderMobileClock(frame)
		}
		return frame, nil
	}
}

func (s *Subscription) nextFrame(ctx context.Context) (Frame, error) {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return Frame{}, context.Canceled
	}
	frame, ready, err := s.initialFrameLocked()
	if err != nil {
		s.closeNoLock()
	}
	s.mu.Unlock()
	if err != nil {
		return Frame{}, err
	}
	if ready {
		return frame, nil
	}
	// Inventory frames take priority over a pending Statistics snapshot.
	select {
	case frame, ok := <-s.queue:
		return s.takeQueuedFrame(frame, ok)
	default:
	}
	select {
	case <-ctx.Done():
		return Frame{}, ctx.Err()
	case frame, ok := <-s.queue:
		return s.takeQueuedFrame(frame, ok)
	case <-s.statisticsReady:
		s.mu.Lock()
		defer s.mu.Unlock()
		if s.statistics == nil {
			return Frame{}, nil
		}
		frame := *s.statistics
		s.statistics = nil
		return frame, nil
	}
}

func (s *Subscription) takeQueuedFrame(frame Frame, ok bool) (Frame, error) {
	if !ok {
		return Frame{}, context.Canceled
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.queuedBytes -= len(frame.Payload)
	// A closed channel still yields its buffer; a closed mobile stream,
	// replaced or dropped, delivers none of it.
	if s.closed && s.audience == audienceMobile {
		return Frame{}, context.Canceled
	}
	return frame, nil
}

// SetStatisticsFrame replaces the optional frame in the shared byte budget.
// An inventory publication can evict it without disconnecting the client.
func (s *Subscription) SetStatisticsFrame(kind string, payload []byte, storageVersion uint64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.statistics = nil
	if s.closed || s.audience != audienceWeb || len(payload) == 0 || s.queuedBytes+len(payload) > s.manager.cfg.ClientQueueBytes {
		return
	}
	s.statistics = &Frame{Payload: payload, Type: kind, StatisticsStorageVersion: storageVersion, audience: audienceWeb, trafficType: frameTrafficType(kind)}
	select {
	case s.statisticsReady <- struct{}{}:
	default:
	}
}

func (s *Subscription) initialFrameLocked() (Frame, bool, error) {
	if s.audience == audienceMobile {
		return s.mobileInitialFrameLocked()
	}
	if s.initialNext < len(s.initial) {
		frame := s.initial[s.initialNext]
		s.initialNext++
		if s.initialNext == len(s.initial) {
			s.initial = nil
		}
		frame.Payload = append([]byte(nil), frame.Payload...)
		return frame, true, nil
	}
	if s.snapshot == nil {
		return Frame{}, false, nil
	}
	publication := s.snapshot
	message := publication.frames[s.snapshotNext]
	s.snapshotNext++
	if s.snapshotNext == len(publication.frames) {
		s.snapshot = nil
	}
	return encodeSnapshotFrame(publication, message), true, nil
}
func (s *Subscription) Close() {
	m := s.manager
	m.mu.Lock()
	owner := m.owners[s.ownerID]
	if owner != nil {
		if _, ok := owner.clients[s]; ok {
			m.forgetClientLocked(owner, s)
			// A subscription still entering keeps the projection attached.
			m.markDetachedLocked(owner)
		}
	}
	s.closeLocked()
	m.mu.Unlock()
}
func (s *Subscription) closeLocked() { s.mu.Lock(); defer s.mu.Unlock(); s.closeNoLock() }
func (s *Subscription) closeNoLock() {
	s.initial = nil
	s.snapshot = nil
	s.mobileSnapshot = nil
	s.statistics = nil
	if !s.closed {
		s.closed = true
		close(s.queue)
	}
}
