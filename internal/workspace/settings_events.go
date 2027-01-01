package workspace

import (
	"log/slog"
	"maps"
	"reflect"
	"slices"
	"time"

	"github.com/koltsovdev/pandbox/internal/diagnostics"
	"github.com/koltsovdev/pandbox/internal/integrations"
	"github.com/koltsovdev/pandbox/internal/mobileview"
)

const mobileKindSettings = "settings"

// SettingsSection is a page of the settings a device may have open.
type SettingsSection string

const (
	SettingsAccount        SettingsSection = "account"
	SettingsIcons          SettingsSection = "icons"
	SettingsAPIConnections SettingsSection = "api_connections"
	SettingsServiceTokens  SettingsSection = "service_tokens"
	SettingsMessengers     SettingsSection = "messengers"
	SettingsResources      SettingsSection = "resources"
	settingsPreparation    SettingsSection = "preparation"
	settingsIntegrations   SettingsSection = "integrations"
)

// signInState is whether a Codex sign-in is running. With err the published
// answer is the last one known.
type signInState struct {
	running bool
	err     error
}

// settingsSignal tells a device to read an open section again. It never
// appears in a snapshot.
func settingsSignal(section SettingsSection, revision int64) mobileResource {
	return mobileResource{kind: mobileKindSettings, id: string(section), data: ownerSettingRevision{Revision: revision}}
}

// NotifySettings tells the owner's devices, and only them, that a section
// changed.
func (m *Manager) NotifySettings(ownerID string, section SettingsSection) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if owner := m.owners[ownerID]; owner != nil {
		m.notifySettingsLocked(owner, section)
	}
}

// NotifySettingsLater is NotifySettings at the owner's next heartbeat, for a
// change that may come with every request: however many come before it, they
// are one event.
func (m *Manager) NotifySettingsLater(ownerID string, section SettingsSection) {
	m.mu.Lock()
	defer m.mu.Unlock()
	owner := m.owners[ownerID]
	if owner == nil || owner.mobile == nil {
		return
	}
	if owner.mobile.settingsDue == nil {
		owner.mobile.settingsDue = map[SettingsSection]struct{}{}
	}
	owner.mobile.settingsDue[section] = struct{}{}
}

func (m *Manager) notifyDueSettingsLocked(owner *ownerProjection) {
	if owner.mobile == nil {
		return
	}
	for _, section := range slices.Sorted(maps.Keys(owner.mobile.settingsDue)) {
		m.notifySettingsLocked(owner, section)
	}
}

// notifySettingsLocked sends the event now. An event due later for the same
// section has nothing left to tell.
func (m *Manager) notifySettingsLocked(owner *ownerProjection, section SettingsSection) {
	if owner.mobile == nil {
		return
	}
	delete(owner.mobile.settingsDue, section)
	m.settingsRevision++
	signal := settingsSignal(section, m.settingsRevision)
	m.broadcastMobileLocked(owner, func(sequence uint64) (Frame, error) { return encodeMobileUpsert(sequence, signal) })
}

// MobileIntegrations is a device's answer of GET /api/v1/integrations. The
// connections are those of agent_connection. signInRunning is nil when it
// could not be read.
func MobileIntegrations(status integrations.Status, signInRunning *bool, now time.Time) mobileview.Integrations {
	return integrationsView(newIntegrationStatus(status), signInRunning, now)
}

func integrationsView(status IntegrationStatus, signInRunning *bool, now time.Time) mobileview.Integrations {
	claude, codex := status.Claude, codexConnectionAt(status.Codex, now)
	return mobileview.Integrations{
		GitLab: mobileview.Connected{Connected: status.GitLab},
		GitHub: mobileview.Connected{Connected: status.GitHub},
		OpenAI: mobileview.Connected{Connected: status.OpenAI},
		Claude: mobileview.ClaudeIntegration{AgentConnection: claudeConnection(claude), CheckedAt: claude.CheckedAt, Published: claude.Published,
			Context: mobileview.ClaudeContext(claude.ContextSettings)},
		Codex: mobileview.CodexIntegration{AgentConnection: codexConnection(codex), CheckedAt: codex.CheckedAt, SignInRunning: signInRunning},
	}
}

// settingsIntegrations is the view a change is told by, nil before the first
// read.
func (m *Manager) settingsIntegrations(snapshot Snapshot) *mobileview.Integrations {
	if snapshot.Integrations == nil {
		return nil
	}
	view := integrationsView(*snapshot.Integrations, &snapshot.Integrations.signIn.running, m.cfg.Now()).WithoutTimes()
	return &view
}

// publishIntegrationSettingsLocked sends one event when the view changed. A
// failed read keeps the view. The first view is where the comparison starts;
// it is an event only when a change came before it, since a device may have
// read its page in between. A sign-in read again after a failure is an event
// while it runs: a page read during the failure went without it. So is a
// check that renewed an expired connection before a heartbeat announced the
// expiry: a page read in between had it expired.
func (m *Manager) publishIntegrationSettingsLocked(owner *ownerProjection, snapshot Snapshot) {
	mobile := owner.mobile
	if mobile == nil || snapshot.SourceHealth["integrations"] == mobileHealthDegraded {
		return
	}
	view := m.settingsIntegrations(snapshot)
	if view == nil {
		return
	}
	before, signInMissed := mobile.integrations, mobile.signInMissed
	mobile.integrations, mobile.signInMissed = view, snapshot.Integrations.signIn.err != nil
	signInBack := signInMissed && !mobile.signInMissed && *view.Codex.SignInRunning
	// At a publication the owner still has the snapshot it replaces.
	replaced := m.settingsIntegrations(owner.snapshot)
	if before == nil && mobile.integrationsTouched || before != nil && !reflect.DeepEqual(before, view) ||
		replaced != nil && !reflect.DeepEqual(replaced, view) || signInBack {
		m.notifySettingsLocked(owner, settingsIntegrations)
	}
}

// observeSignIn leaves a trace of a sign-in that could not be read: the rest
// of the read succeeded, so nothing else would tell of it.
func (m *Manager) observeSignIn(ownerID string, err error) {
	emit, suppressed, _ := m.connectionDiagnostics.Allow(ownerID+":sign_in", diagnostics.ErrorSignature(err))
	if !emit {
		return
	}
	attrs := []any{"event", "codex_workspace_refresh", "owner_id", diagnostics.ID(ownerID), "stage", "sign_in", "outcome", "read_failed", "suppressed_count", suppressed}
	for _, attr := range diagnostics.ErrorAttrs(err) {
		attrs = append(attrs, attr)
	}
	slog.Warn("Codex sign-in state not read", attrs...)
}
