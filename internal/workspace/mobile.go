package workspace

import (
	"context"
	"errors"
	"log/slog"
	"slices"
	"sync/atomic"
	"time"

	"github.com/koltsovdev/pandbox/internal/diagnostics"
	"github.com/koltsovdev/pandbox/internal/mobileview"
)

// mobileOwnerStreams bounds the mobile streams of one owner. They share the
// owner's and the server's limits with the browser, and this smaller bound
// always leaves a browser at least one slot.
const mobileOwnerStreams = 4

// ErrAudience is a frame that reached a subscription of another audience.
// It is an invariant failure, not a slow client.
var ErrAudience = errors.New("workspace frame of another audience")

// mobilePublication is the mobile view of one owner's projection, kept
// only while the owner has a mobile subscription. It has its own sequence,
// counting numbered mobile frames only; the web sequence never moves for
// it.
type mobilePublication struct {
	sequence  uint64
	hashes    map[string][32]byte
	resources []mobileResource
	health    mobileSourceState
	snapshot  *mobileSnapshot
	// integrations is the settings view a device could have read last, nil
	// until the first read. integrationsTouched: a change was announced to
	// the server while this publication lives.
	integrations        *mobileview.Integrations
	integrationsTouched bool
	// signInMissed: the last read could not tell whether a sign-in runs.
	signInMissed bool
	// preparationRead: a device read a queue other than the published one.
	preparationRead bool
	// settingsDue are the sections whose event waits for the next heartbeat.
	settingsDue map[SettingsSection]struct{}
}

// mobileSnapshot is an immutable plan shared by the mobile subscriptions
// taken at one boundary. Each reader encodes its frames lazily.
type mobileSnapshot struct {
	id        string
	boundary  uint64
	health    mobileSourceState
	resources []mobileResource
}

// mobileLimit is the mobile share of the owner's streams.
func (m *Manager) mobileLimit() int {
	return min(mobileOwnerStreams, m.cfg.MaxOwnerConnections-1)
}

// webViewersLocked reports whether a browser or service client watches or
// is about to watch the owner.
func webViewersLocked(owner *ownerProjection) bool {
	return len(owner.clients) > owner.mobileClients || owner.bootstrapping > owner.mobileBootstrapping
}

// mobileResources builds the mobile resources of a projection: one
// session card per session, one profile card per visible profile, and what
// the owner has connected after the first successful integration read. Mode and
// activity come from the projected session at this publication.
func mobileResources(snapshot Snapshot, now time.Time) []mobileResource {
	result := make([]mobileResource, 0, len(snapshot.Sessions)+len(snapshot.EnvironmentProfiles)+5)
	for _, value := range snapshot.Sessions {
		if resource, ok := sessionResource(value); ok {
			result = append(result, resource)
		}
	}
	for _, profile := range snapshot.EnvironmentProfiles {
		if resource, ok := profileResource(profile); ok {
			result = append(result, resource)
		}
	}
	if status := snapshot.Integrations; status != nil {
		result = append(result, limitsResource(*status), voiceResource(status.OpenAI), repositoriesResource(*status),
			codexResource(snapshot, now), claudeResource(status.Claude))
	}
	return result
}

func mobileLive(value Session) mobileview.SessionLive {
	live := mobileview.SessionLive{OpenQuestions: value.OpenQuestions, Unread: value.Unread, FirstUnreadSeq: value.FirstUnreadSeq, Mode: value.SessionMode,
		Integration:    string(value.SessionIntegration),
		LastActivityAt: value.LastActivityAt, ServiceControlled: value.ServiceControlled}
	if activity := value.ConversationActivity; activity != nil {
		live.Working = activity.Working
		live.ActivityFailed = activity.Working == nil
		live.Background = activity.Background
	}
	if o := value.ExecutionObservation; o != nil {
		live.Observation = &mobileview.Observation{State: o.State, PendingBoundary: o.PendingBoundary, PendingSince: o.PendingSince, LastProgressAt: o.LastProgressAt}
	}
	return live
}

func mobileHashes(resources []mobileResource) map[string][32]byte {
	result := make(map[string][32]byte, len(resources))
	for _, resource := range resources {
		result[resource.kind+":"+resource.id] = resource.hash
	}
	return result
}

// mobileHealthLocked is the health a device is told about. projection is
// degraded from a failed inventory refresh until the next successful one.
// profiles is pending only until the first read attempt; a failed attempt
// or a missing source is degraded.
func (m *Manager) mobileHealthLocked(owner *ownerProjection, snapshot Snapshot) mobileSourceState {
	health := mobileSourceState{Projection: mobileHealthHealthy, Profiles: mobileHealthDegraded}
	if snapshot.SourceHealth["projection"] == mobileHealthDegraded {
		health.Projection = mobileHealthDegraded
	}
	if _, ok := m.source.(ProfileSource); ok {
		switch {
		case !owner.profilesAttempted:
			health.Profiles = mobileHealthPending
		case snapshot.SourceHealth["profiles"] == mobileHealthHealthy:
			health.Profiles = mobileHealthHealthy
		}
	}
	health.Integrations = mobileHealthDegraded
	if _, ok := m.source.(IntegrationSource); ok {
		switch snapshot.SourceHealth["integrations"] {
		case "":
			health.Integrations = mobileHealthPending
		case mobileHealthHealthy:
			health.Integrations = mobileHealthHealthy
		}
	}
	return health
}

// startMobileLocked starts the mobile publication at the first mobile
// subscription. Until then the owner's publications do no mobile work.
func (m *Manager) startMobileLocked(owner *ownerProjection) {
	if owner.mobile != nil {
		return
	}
	resources := mobileResources(owner.snapshot, m.cfg.Now())
	owner.mobile = &mobilePublication{hashes: mobileHashes(resources), resources: resources, health: m.mobileHealthLocked(owner, owner.snapshot),
		integrations: m.settingsIntegrations(owner.snapshot),
		signInMissed: owner.snapshot.Integrations != nil && owner.snapshot.Integrations.signIn.err != nil}
}

// publishMobileLocked sends what changed for devices: cards first, then
// health, each frame with the next mobile sequence.
func (m *Manager) publishMobileLocked(owner *ownerProjection, next Snapshot) {
	mobile := owner.mobile
	resources := mobileResources(next, m.cfg.Now())
	hashes := mobileHashes(resources)
	for _, resource := range resources {
		key := resource.kind + ":" + resource.id
		// A card whose only change is last_activity_at is sent each time: about
		// one frame per activity tick for a working session, and the exact
		// time orders the list. The known lever, should it cost too much, is a
		// threshold in this comparison alone (at most once in 30 seconds while
		// working), the value sent staying exact.
		if mobile.hashes[key] != hashes[key] {
			m.broadcastMobileLocked(owner, func(sequence uint64) (Frame, error) { return encodeMobileUpsert(sequence, resource) })
		}
	}
	for _, resource := range mobile.resources {
		if _, ok := hashes[resource.kind+":"+resource.id]; !ok {
			m.broadcastMobileLocked(owner, func(sequence uint64) (Frame, error) { return encodeMobileRemove(sequence, resource) })
		}
	}
	if owner.mobile != mobile {
		return
	}
	mobile.hashes, mobile.resources = hashes, resources
	m.publishIntegrationSettingsLocked(owner, next)
	m.publishMobileHealthLocked(owner, next)
}

// refreshMobileCodexLocked sends the Codex connection when its deadline
// passed between two reads. The heartbeat and a new subscription call it, so
// the connection needs no timer of its own.
func (m *Manager) refreshMobileCodexLocked(owner *ownerProjection) {
	mobile := owner.mobile
	if mobile == nil || owner.snapshot.Integrations == nil {
		return
	}
	resource := codexResource(owner.snapshot, m.cfg.Now())
	key := resource.kind + ":" + resource.id
	index := slices.IndexFunc(mobile.resources, func(value mobileResource) bool { return value.kind == resource.kind && value.id == resource.id })
	if index < 0 || mobile.hashes[key] == resource.hash {
		return
	}
	m.broadcastMobileLocked(owner, func(sequence uint64) (Frame, error) { return encodeMobileUpsert(sequence, resource) })
	if owner.mobile != mobile {
		return
	}
	// Snapshots being read share the old slice.
	mobile.resources = slices.Clone(mobile.resources)
	mobile.resources[index] = resource
	mobile.hashes[key] = resource.hash
	m.publishIntegrationSettingsLocked(owner, owner.snapshot)
}

// publishMobileHealthLocked announces each source whose health changed,
// recovery included.
func (m *Manager) publishMobileHealthLocked(owner *ownerProjection, snapshot Snapshot) {
	mobile := owner.mobile
	if mobile == nil {
		return
	}
	health := m.mobileHealthLocked(owner, snapshot)
	for _, source := range []struct{ kind, before, after string }{
		{mobileSourceProjection, mobile.health.Projection, health.Projection},
		{mobileSourceProfiles, mobile.health.Profiles, health.Profiles},
		{mobileSourceIntegrations, mobile.health.Integrations, health.Integrations},
	} {
		if source.before != source.after {
			m.broadcastMobileLocked(owner, func(sequence uint64) (Frame, error) {
				return encodeMobileHealth(sequence, source.kind, source.after)
			})
		}
	}
	if owner.mobile == mobile {
		mobile.health = health
	}
}

// broadcastMobileLocked numbers and queues one mobile frame for every
// mobile subscription of the owner. A frame that cannot be encoded within
// its limit is never sent and ends the owner's mobile subscriptions, which
// receive a fresh snapshot on reconnecting.
func (m *Manager) broadcastMobileLocked(owner *ownerProjection, build func(uint64) (Frame, error)) {
	mobile := owner.mobile
	if mobile == nil {
		return
	}
	frame, err := build(mobile.sequence + 1)
	if err != nil {
		slog.Error("Mobile workspace frame not encoded", "event", "mobile_workspace_frame_invariant", "kind", diagnostics.ID(frame.Kind), "error", err.Error())
		for client := range owner.clients {
			if client.audience == audienceMobile {
				m.dropClientLocked(owner, client, false)
			}
		}
		return
	}
	mobile.sequence++
	mobile.snapshot = nil
	for client := range owner.clients {
		if client.audience == audienceMobile && !client.enqueueLocked(frame, m.cfg.ClientQueueBytes) {
			m.dropClientLocked(owner, client, true)
		}
	}
}

// broadcastMobileSignalLocked sends a conversation_list signal: the id of
// the session whose conversation list changed, without data.
func (m *Manager) broadcastMobileSignalLocked(owner *ownerProjection, sessionID string) {
	if signal, ok := conversationListSignal(sessionID); ok {
		m.broadcastMobileLocked(owner, func(sequence uint64) (Frame, error) { return encodeMobileUpsert(sequence, signal) })
	}
}

// enqueueMobileSnapshotLocked captures the snapshot boundary under the
// same lock that numbers deltas; frames after it carry later sequences.
func (m *Manager) enqueueMobileSnapshotLocked(owner *ownerProjection, s *Subscription) {
	mobile := owner.mobile
	if mobile.snapshot == nil || mobile.snapshot.boundary != mobile.sequence {
		mobile.snapshot = &mobileSnapshot{id: randomEpoch(), boundary: mobile.sequence, health: mobile.health, resources: mobile.resources}
	}
	s.mobileSnapshot = mobile.snapshot
	s.mobileNext = -1
}

// mobileInitialFrameLocked encodes the next frame of the subscription's
// snapshot: begin, chunks, end. Time and freshness are read now.
func (s *Subscription) mobileInitialFrameLocked() (Frame, bool, error) {
	plan := s.mobileSnapshot
	if plan == nil {
		return Frame{}, false, nil
	}
	index := s.mobileNext
	s.mobileNext++
	switch {
	case index < 0:
		now := s.manager.cfg.Now()
		frame, err := encodeMobileBegin(plan.id, plan.boundary, plan.health, now, s.freshForMS(now))
		return frame, true, err
	case index < len(plan.resources):
		frame, err := encodeMobileChunk(plan.id, plan.resources[index])
		return frame, true, err
	default:
		s.mobileSnapshot = nil
		frame, err := encodeMobileEnd(plan.id)
		return frame, true, err
	}
}

// freshForMS is how long the mobile publication stays fresh: two refresh
// periods after the last successful inventory load.
func (s *Subscription) freshForMS(now time.Time) int64 {
	until := s.inventoryFreshUntil.Load()
	if until == 0 {
		return 0
	}
	return max(int64(0), time.Unix(0, until).Sub(now).Milliseconds())
}

// renderMobileClock encodes a queued mobile heartbeat as it leaves the
// queue.
func (s *Subscription) renderMobileClock(frame Frame) (Frame, error) {
	if !frame.mobileClock {
		return frame, nil
	}
	now := s.manager.cfg.Now()
	return encodeMobileHeartbeat(now, s.freshForMS(now))
}

// Evicted is closed when a newer stream of the same device replaced this
// one. It is nil for a browser subscription.
func (s *Subscription) Evicted() <-chan struct{} { return s.evicted }

// SubscribeMobile is Subscribe for a mobile device, after its stream has
// read a valid subscribe frame. A device holds one stream on the server:
// the new one replaces the old one atomically, also when the limits are
// full, and the old one stops receiving frames at once. A refused new
// stream leaves the old one as it was.
func (m *Manager) SubscribeMobile(ctx context.Context, ownerID, deviceID string) (*Subscription, error) {
	if deviceID == "" {
		return nil, errors.New("mobile workspace subscription needs a device")
	}
	return m.subscribe(ctx, ownerID, deviceID)
}

// admitMobileLocked replaces the device's stream or checks the limits for
// a new one, and adds s.
func (m *Manager) admitMobileLocked(owner *ownerProjection, s *Subscription) error {
	old := m.mobileDevices[s.deviceID]
	if old != nil {
		oldOwner := m.owners[old.ownerID]
		if oldOwner == owner {
			if _, ok := owner.clients[old]; ok {
				m.evictLocked(owner, old)
				m.addClientLocked(owner, s)
				return nil
			}
		} else if oldOwner != nil {
			if _, ok := oldOwner.clients[old]; ok {
				m.evictLocked(oldOwner, old)
				m.markDetachedLocked(oldOwner)
			}
		}
	}
	if m.connections >= m.cfg.MaxConnections || len(owner.clients) >= m.cfg.MaxOwnerConnections || owner.mobileClients >= m.mobileLimit() {
		return ErrCapacity
	}
	m.addClientLocked(owner, s)
	return nil
}

// evictLocked removes the device's older stream. Its network close and
// the cancellation of a write in progress belong to its handler, outside
// this lock.
func (m *Manager) evictLocked(owner *ownerProjection, old *Subscription) {
	delete(owner.clients, old)
	m.connections--
	owner.mobileClients--
	// Evicted is closed first: whoever sees the closed queue sees why.
	close(old.evicted)
	old.closeLocked()
}

func (m *Manager) addClientLocked(owner *ownerProjection, s *Subscription) {
	owner.clients[s] = struct{}{}
	m.connections++
	if s.audience == audienceMobile {
		owner.mobileClients++
		m.mobileDevices[s.deviceID] = s
		m.startMobileLocked(owner)
	}
}

// dropClientLocked removes a client the manager closes itself: a slow one
// or one whose frame could not be encoded.
func (m *Manager) dropClientLocked(owner *ownerProjection, client *Subscription, slow bool) {
	if _, ok := owner.clients[client]; !ok {
		return
	}
	m.forgetClientLocked(owner, client)
	client.closeLocked()
	m.markDetachedLocked(owner)
	if slow {
		m.slowClients++
	}
}

// forgetClientLocked removes a client from the owner and, for a device,
// from the device index only while it is still the device's stream. The
// mobile publication ends with the owner's last mobile client.
func (m *Manager) forgetClientLocked(owner *ownerProjection, client *Subscription) {
	delete(owner.clients, client)
	m.connections--
	if client.audience != audienceMobile {
		return
	}
	owner.mobileClients--
	if m.mobileDevices[client.deviceID] == client {
		delete(m.mobileDevices, client.deviceID)
	}
	if owner.mobileClients == 0 {
		owner.mobile = nil
	}
}

// checkAudience is the barrier at the common exit of every frame.
func (s *Subscription) checkAudience(frame Frame) error {
	if frame.audience == s.audience {
		return nil
	}
	slog.Error("Workspace frame of another audience", "event", "workspace_audience_invariant", "owner_id", diagnostics.ID(s.ownerID),
		"stream_id", s.diagnosticStreamID, "frame_type", diagnostics.ID(frame.Type))
	s.manager.mu.Lock()
	if owner := s.manager.owners[s.ownerID]; owner != nil {
		s.manager.dropClientLocked(owner, s, false)
	}
	s.closeLocked()
	s.manager.mu.Unlock()
	return ErrAudience
}

// inventoryFreshness is the shared deadline of a successful inventory load.
type inventoryFreshness = atomic.Int64
