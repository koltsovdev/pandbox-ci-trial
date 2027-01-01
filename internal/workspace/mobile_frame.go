package workspace

import (
	"crypto/sha256"
	"encoding/json"
	"errors"
	"time"

	"github.com/koltsovdev/pandbox/internal/agents"
	"github.com/koltsovdev/pandbox/internal/environment"
	"github.com/koltsovdev/pandbox/internal/mobileview"
	"github.com/koltsovdev/pandbox/internal/openai"
)

// MobileSubprotocol is the workspace stream of a mobile device. Its frames
// are built only by the typed encoder below, from mobileview cards.
//
// Liveness: the server sends heartbeat every 5 seconds (Config.HeartbeatEvery);
// a client treats 15 seconds without any frame as a dead stream. A device
// need not send heartbeat: the server accepts {"type":"heartbeat"} without
// an answer and finds a dead device by its failed writes.
const MobileSubprotocol = "pandbox.mobile.workspace.v1"

// mobileFrameLimit bounds every mobile frame, snapshot chunks and deltas
// alike: 65536 bytes of the text message, measured on the final JSON with
// its envelope.
const mobileFrameLimit = 64 << 10

// The mobile encoder admits only these resource and source kinds.
// Owner view and session groups are revision signals, never snapshot data.
const (
	mobileKindLimits           = "subscription_limits"
	mobileKindVoice            = "voice"
	mobileKindRepositories     = "repository_sources"
	mobileKindAgent            = "agent_connection"
	mobileSourceIntegrations   = "integrations"
	mobileKindSession          = "session"
	mobileKindProfile          = "environment_profile"
	mobileKindConversationList = "conversation_list"
	mobileKindOwnerView        = "owner_view"
	mobileKindSessionGroups    = "session_groups"
	mobileSourceProjection     = "projection"
	mobileSourceProfiles       = "profiles"
)

// Mobile source health. pending holds only until the first read attempt.
const (
	mobileHealthPending  = "pending"
	mobileHealthHealthy  = "healthy"
	mobileHealthDegraded = "degraded"
)

var (
	errMobileFrameTooLarge = errors.New("mobile workspace frame exceeds its limit")
	errMobileResourceID    = errors.New("mobile workspace resource without a valid id")
)

// audience is the closed label every Frame carries. A subscription takes
// only frames of its own audience. The zero value is the browser: every
// frame the web code builds stays web, and only the typed mobile encoder
// labels a frame mobile.
type audience uint8

const (
	audienceWeb audience = iota
	audienceMobile
)

// mobileData is sealed: only the payloads below can be the data of a
// mobile frame, so a web Session or a raw Message.Data cannot be encoded
// into one.
type mobileData interface{ mobileData() }

type mobileLimitsData struct{ mobileview.SubscriptionLimits }
type mobileVoiceData struct{ mobileview.VoiceStatus }
type mobileRepositoriesData struct{ mobileview.RepositorySources }
type mobileAgentData struct{ mobileview.AgentConnection }
type mobileSessionData struct{ mobileview.SessionCard }
type mobileProfileData struct{ mobileview.ProfileCard }
type ownerSettingRevision struct {
	Revision int64 `json:"revision"`
}
type mobileHealthData struct {
	Status string `json:"status"`
}
type mobileClockData struct {
	ServerTime time.Time `json:"server_time"`
	FreshForMS int64     `json:"fresh_for_ms"`
}
type mobileBeginData struct {
	ServerTime   time.Time         `json:"server_time"`
	SourceHealth mobileSourceState `json:"source_health"`
	FreshForMS   int64             `json:"fresh_for_ms"`
}

// mobileSourceState names exactly the sources a device is told about.
type mobileSourceState struct {
	Projection   string `json:"projection"`
	Profiles     string `json:"profiles"`
	Integrations string `json:"integrations"`
}

func (mobileLimitsData) mobileData()       {}
func (mobileVoiceData) mobileData()        {}
func (mobileRepositoriesData) mobileData() {}
func (mobileAgentData) mobileData()        {}
func (mobileSessionData) mobileData()      {}
func (mobileProfileData) mobileData()      {}
func (ownerSettingRevision) mobileData()   {}
func (mobileHealthData) mobileData()       {}
func (mobileClockData) mobileData()        {}
func (mobileBeginData) mobileData()        {}

// mobileEnvelope is the whole mobile frame. snapshot_boundary is a pointer
// so that a boundary of 0 is still sent.
type mobileEnvelope struct {
	Type             string     `json:"type"`
	Sequence         uint64     `json:"sequence,omitempty"`
	SnapshotID       string     `json:"snapshot_id,omitempty"`
	SnapshotBoundary *uint64    `json:"snapshot_boundary,omitempty"`
	Kind             string     `json:"kind,omitempty"`
	ID               string     `json:"id,omitempty"`
	Data             mobileData `json:"data,omitempty"`
}

// mobileResource is one resource of the mobile publication. It is made
// only by the constructors below, each from one checked id, and that id is
// the frame's id in the snapshot, in an upsert and in a removal.
type mobileResource struct {
	kind string
	id   string
	data mobileData
	// hash decides whether the resource is sent again.
	hash [32]byte
}

// sessionCardResource is a session card under its own checked id.
func sessionCardResource(base mobileview.SessionBase, live mobileview.SessionLive) (mobileResource, bool) {
	card := base.Card(live)
	id, ok := mobileview.ResourceID(card.ID)
	if !ok {
		return mobileResource{}, false
	}
	return mobileResource{kind: mobileKindSession, id: id, data: mobileSessionData{card}, hash: base.Fingerprint(card)}, true
}

func sessionResource(value Session) (mobileResource, bool) {
	if value.mobile == nil {
		return mobileResource{}, false
	}
	return sessionCardResource(*value.mobile, mobileLive(value))
}

// profileResource is the card of a profile a device may see.
func profileResource(profile environment.Profile) (mobileResource, bool) {
	if !mobileview.Visible(profile) {
		return mobileResource{}, false
	}
	card := mobileview.NewProfileCard(profile)
	id, ok := mobileview.ResourceID(card.ID)
	if !ok {
		return mobileResource{}, false
	}
	payload, _ := json.Marshal(card)
	return mobileResource{kind: mobileKindProfile, id: id, data: mobileProfileData{card}, hash: sha256.Sum256(payload)}, true
}

// Match connectedLimits in the web client. Measurements belong to the
// current account (integrations.shownLimits), even during Codex recovery.
func limitsResource(status IntegrationStatus) mobileResource {
	c, a := status.Codex, status.Claude
	codex := c.credentialsSaved || c.State == "connected" || c.LastSuccessAt != nil || c.SubscriptionLimits != nil
	claude := a.State != "" && a.State != "not_connected"
	data := mobileLimitsData{mobileview.SubscriptionLimits{
		Codex:  mobileview.NewSubscription(codex, c.SubscriptionLimits),
		Claude: mobileview.NewSubscription(claude, a.SubscriptionLimits),
	}}
	payload, _ := json.Marshal(data)
	return mobileResource{kind: mobileKindLimits, id: "owner", data: data, hash: sha256.Sum256(payload)}
}

func voiceResource(available bool) mobileResource {
	data := mobileVoiceData{mobileview.VoiceStatus{Available: available, MaxSeconds: openai.MaxRecordingSeconds}}
	payload, _ := json.Marshal(data)
	return mobileResource{kind: mobileKindVoice, id: "owner", data: data, hash: sha256.Sum256(payload)}
}

func repositoriesResource(status IntegrationStatus) mobileResource {
	data := mobileRepositoriesData{mobileview.NewRepositorySources(status.GitLab, status.GitHub)}
	payload, _ := json.Marshal(data)
	return mobileResource{kind: mobileKindRepositories, id: "owner", data: data, hash: sha256.Sum256(payload)}
}

func agentResource(kind string, connection mobileview.AgentConnection) mobileResource {
	data := mobileAgentData{connection}
	payload, _ := json.Marshal(data)
	return mobileResource{kind: mobileKindAgent, id: kind, data: data, hash: sha256.Sum256(payload)}
}

// codexResource is the Codex connection as it holds now. A device keeps no
// deadline of its own, so the server takes the launch away: from a connection
// past its deadline, and from a connected one whose state cannot be read.
func codexResource(snapshot Snapshot, now time.Time) mobileResource {
	status := codexConnectionAt(snapshot.Integrations.Codex, now)
	if status.State == "connected" && snapshot.SourceHealth["integrations"] == mobileHealthDegraded {
		status = staleCodexConnection(status)
	}
	return agentResource(agents.Codex, codexConnection(status))
}

func codexConnection(status CodexConnectionStatus) mobileview.AgentConnection {
	return mobileview.NewAgentConnection(status.State, status.Reason, status.CanLaunch && status.State == "connected", "")
}

func claudeResource(status ClaudeConnectionStatus) mobileResource {
	return agentResource(agents.Claude, claudeConnection(status))
}

// claudeConnection counts the cleanup of a check as the check: a new one
// asked for during it would only join it.
func claudeConnection(status ClaudeConnectionStatus) mobileview.AgentConnection {
	return mobileview.NewAgentConnection(status.State, status.Reason, status.CanLaunch, status.CheckPhase)
}

func ownerViewSignal(revision int64) mobileResource {
	return mobileResource{kind: mobileKindOwnerView, id: "owner", data: ownerSettingRevision{Revision: revision}}
}

func sessionGroupsSignal(revision int64) mobileResource {
	return mobileResource{kind: mobileKindSessionGroups, id: "owner", data: ownerSettingRevision{Revision: revision}}
}

// conversationListSignal names a session whose conversation list changed.
func conversationListSignal(sessionID string) (mobileResource, bool) {
	id, ok := mobileview.ResourceID(sessionID)
	return mobileResource{kind: mobileKindConversationList, id: id}, ok
}

func encodeMobile(envelope mobileEnvelope) (Frame, error) {
	switch envelope.Type {
	case "snapshot.chunk", "resource.upsert", "resource.remove":
		if _, ok := mobileview.ResourceID(envelope.ID); !ok {
			return Frame{}, errMobileResourceID
		}
	}
	payload, err := json.Marshal(envelope)
	if err != nil {
		return Frame{}, err
	}
	if len(payload) > mobileFrameLimit {
		return Frame{}, errMobileFrameTooLarge
	}
	return Frame{Payload: payload, Type: envelope.Type, Kind: envelope.Kind, audience: audienceMobile,
		trafficType: frameTrafficType(envelope.Type), trafficKind: frameTrafficKind(envelope.Kind)}, nil
}

func encodeMobileBegin(snapshotID string, boundary uint64, health mobileSourceState, now time.Time, freshForMS int64) (Frame, error) {
	return encodeMobile(mobileEnvelope{Type: "snapshot.begin", SnapshotID: snapshotID, SnapshotBoundary: &boundary,
		Data: mobileBeginData{ServerTime: now.UTC(), SourceHealth: health, FreshForMS: freshForMS}})
}

func encodeMobileChunk(snapshotID string, resource mobileResource) (Frame, error) {
	return encodeMobile(mobileEnvelope{Type: "snapshot.chunk", SnapshotID: snapshotID, Kind: resource.kind, ID: resource.id, Data: resource.data})
}

func encodeMobileEnd(snapshotID string) (Frame, error) {
	return encodeMobile(mobileEnvelope{Type: "snapshot.end", SnapshotID: snapshotID})
}

// encodeMobileUpsert carries a changed card or a refresh signal.
func encodeMobileUpsert(sequence uint64, resource mobileResource) (Frame, error) {
	return encodeMobile(mobileEnvelope{Type: "resource.upsert", Sequence: sequence, Kind: resource.kind, ID: resource.id, Data: resource.data})
}

// encodeMobileRemove never carries the removed content.
func encodeMobileRemove(sequence uint64, resource mobileResource) (Frame, error) {
	return encodeMobile(mobileEnvelope{Type: "resource.remove", Sequence: sequence, Kind: resource.kind, ID: resource.id})
}

func encodeMobileHealth(sequence uint64, source, status string) (Frame, error) {
	return encodeMobile(mobileEnvelope{Type: "source.health", Sequence: sequence, Kind: source, Data: mobileHealthData{Status: status}})
}

func encodeMobileHeartbeat(now time.Time, freshForMS int64) (Frame, error) {
	return encodeMobile(mobileEnvelope{Type: "heartbeat", Data: mobileClockData{ServerTime: now.UTC(), FreshForMS: freshForMS}})
}
