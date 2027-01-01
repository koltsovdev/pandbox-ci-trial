package workspace

import (
	"context"
	"time"

	"github.com/koltsovdev/pandbox/internal/chatintegrations"
	"github.com/koltsovdev/pandbox/internal/environment"
	"github.com/koltsovdev/pandbox/internal/integrations"
	"github.com/koltsovdev/pandbox/internal/observability"
	"github.com/koltsovdev/pandbox/internal/openai"
	"github.com/koltsovdev/pandbox/internal/session"
	"github.com/koltsovdev/pandbox/internal/terminal"
	"github.com/koltsovdev/pandbox/internal/tools"
)

type SessionConversationRepository interface {
	SessionConversations(context.Context, string, []string, chatintegrations.ConversationLinks) (map[string]SessionConversation, error)
}

type ServiceSource struct {
	Conversations     SessionConversationRepository
	ConversationLinks func(context.Context, string) chatintegrations.ConversationLinks
	Profiles          ProfileRepository
	ProfileCatalog    tools.ServiceConfig
	Preparation       PreparationSource
	Sessions          *session.Service
	Terminals         *terminal.Service
	PIDHistory        *observability.PIDHistory
	Integrations      interface {
		Status(context.Context, string) (integrations.Status, error)
	}
}

func (s ServiceSource) IntegrationStatus(ctx context.Context, ownerID string) (IntegrationStatus, error) {
	if s.Integrations == nil {
		return IntegrationStatus{VoiceMaxSeconds: openai.MaxRecordingSeconds, Codex: CodexConnectionStatus{State: "not_connected"}, Claude: ClaudeConnectionStatus{State: "not_connected"}}, nil
	}
	status, err := s.Integrations.Status(ctx, ownerID)
	if err != nil {
		return IntegrationStatus{}, err
	}
	result := newIntegrationStatus(status)
	result.Login, result.signIn = s.loginFlow(ownerID), s.signIn(ctx, ownerID)
	return result, nil
}

func newIntegrationStatus(status integrations.Status) IntegrationStatus {
	return IntegrationStatus{GitLab: status.GitLab, GitHub: status.GitHub, OpenAI: status.OpenAI,
		VoiceMaxSeconds: status.VoiceMaxSeconds, Claude: ClaudeConnectionStatus(status.Claude), Codex: CodexConnectionStatus{
			credentialsSaved: status.Codex.CredentialsSaved, CanLaunch: status.Codex.CanLaunch, InstanceID: status.Codex.InstanceID, RecoveryReason: status.Codex.RecoveryReason, State: status.Codex.State, Reason: status.Codex.Reason, Generation: status.Codex.Generation,
			RuntimeRevision: status.Codex.RuntimeRevision, Revision: status.Codex.Revision, CredentialRevision: status.Codex.CredentialRevision,
			CheckedAt: status.Codex.CheckedAt, LastSuccessAt: status.Codex.LastSuccessAt,
			FreshUntil: status.Codex.FreshUntil, AccessExpiresAt: status.Codex.AccessExpiresAt,
			FreshForMS: status.Codex.FreshForMS, SubscriptionLimits: status.Codex.SubscriptionLimits,
		}}
}

// signIn tells a sign-in that is not there from one that could not be read.
func (s ServiceSource) signIn(ctx context.Context, ownerID string) signInState {
	reader, ok := s.Integrations.(interface {
		SignInRunning(context.Context, string) (bool, error)
	})
	if !ok {
		return signInState{}
	}
	running, err := reader.SignInRunning(ctx, ownerID)
	return signInState{running: running, err: err}
}

func (s ServiceSource) LatestPIDSample(ctx context.Context, sessionID string) (*observability.PIDSample, error) {
	return s.PIDHistory.Latest(ctx, sessionID)
}

func (s ServiceSource) ListSessions(ctx context.Context, ownerID string) ([]session.Record, error) {
	return s.Sessions.List(ctx, ownerID)
}

func (s ServiceSource) SessionConversations(ctx context.Context, ownerID string, sessionIDs []string) (map[string]SessionConversation, error) {
	if s.Conversations == nil {
		return nil, errSourceDisabled
	}
	var links chatintegrations.ConversationLinks
	if s.ConversationLinks != nil {
		links = s.ConversationLinks(ctx, ownerID)
	}
	return s.Conversations.SessionConversations(ctx, ownerID, sessionIDs, links)
}

func (s ServiceSource) ListTerminals(ctx context.Context, ownerID, sessionID string) ([]terminal.Record, int, string, error) {
	records, cursor, err := s.Terminals.ListPage(ctx, ownerID, sessionID, "", 50, false)
	if err != nil {
		return nil, 0, "", err
	}
	limit, err := s.Terminals.Limit(ctx, ownerID, sessionID)
	for i := range records {
		records[i] = s.Terminals.WorkspaceRecord(records[i])
	}
	return records, limit, cursor, err
}

// ProfileRepository shares the HTTP projection and never rebuilds readiness from
// raw artifact status in the stream transport.
type ProfileRepository interface {
	ListEnvironmentProfiles(context.Context, string) ([]environment.Profile, error)
	ProjectEnvironmentProfiles(context.Context, []environment.Profile, tools.ServiceConfig, time.Time) ([]environment.Profile, error)
}

func (s ServiceSource) ListEnvironmentProfiles(ctx context.Context, ownerID string) ([]environment.Profile, error) {
	profiles, _, err := s.EnvironmentProfiles(ctx, ownerID)
	return profiles, err
}

func (s ServiceSource) EnvironmentProfiles(ctx context.Context, ownerID string) ([]environment.Profile, time.Time, error) {
	if s.Profiles == nil {
		return nil, time.Time{}, errSourceDisabled
	}
	profiles, err := s.Profiles.ListEnvironmentProfiles(ctx, ownerID)
	if err != nil {
		return nil, time.Time{}, err
	}
	now := time.Now().UTC()
	profiles, err = s.Profiles.ProjectEnvironmentProfiles(ctx, profiles, s.ProfileCatalog, now)
	if err != nil {
		return nil, time.Time{}, err
	}
	// The owner's own last service starts are display only; a failed read
	// leaves them out rather than failing the profiles.
	if marks, ok := s.Profiles.(interface {
		AttachServiceStarts(context.Context, string, []environment.Profile, time.Time) ([]environment.Profile, error)
	}); ok {
		if marked, markErr := marks.AttachServiceStarts(ctx, ownerID, profiles, now); markErr == nil {
			profiles = marked
		}
	}
	for i := range profiles {
		profiles[i] = profiles[i].PublicAt(now)
	}
	return profiles, now, nil
}

func (s ServiceSource) PreparationStatus(ctx context.Context) (tools.PreparationStatus, error) {
	if s.Preparation == nil {
		return tools.PreparationStatus{}, errSourceDisabled
	}
	return tools.ReadPreparationStatus(ctx, s.Preparation, s.ProfileCatalog)
}

// ComponentCatalogStates reads the catalogs under the keys the HTTP API uses.
func (s ServiceSource) ComponentCatalogStates(ctx context.Context, names []CatalogName) (map[CatalogName]tools.ComponentCatalogState, error) {
	reader, ok := s.Profiles.(interface {
		ComponentCatalogStates(context.Context, []tools.ComponentCatalogKey) (map[tools.ComponentCatalogKey]tools.ComponentCatalogState, error)
	})
	if !ok {
		return nil, errSourceDisabled
	}
	keys := make([]tools.ComponentCatalogKey, 0, len(names))
	for _, name := range names {
		keys = append(keys, s.ProfileCatalog.ComponentKey(name.Kind, name.ID))
	}
	stored, err := reader.ComponentCatalogStates(ctx, keys)
	if err != nil {
		return nil, err
	}
	states := make(map[CatalogName]tools.ComponentCatalogState, len(names))
	for i, name := range names {
		if state, found := stored[keys[i]]; found {
			states[name] = state
		}
	}
	return states, nil
}

func (s ServiceSource) loginFlow(ownerID string) *LoginFlow {
	reader, ok := s.Integrations.(interface {
		WorkspaceLoginFlow(string) (integrations.LoginFlow, error)
	})
	if !ok {
		return nil
	}
	value, err := reader.WorkspaceLoginFlow(ownerID)
	if err != nil {
		return nil
	}
	flow := &LoginFlow{ID: value.ID, Status: value.Status, Error: value.Error, Stage: value.Stage, Reason: value.Reason, RestartRequired: value.RestartRequired, CreatedAt: value.CreatedAt, TerminalID: value.TerminalID}
	if value.Terminal != nil {
		projected := projectTerminal(*value.Terminal)
		projected.Agent = terminal.SemanticAgent(projected.Agent)
		flow.Terminal = &projected
	}
	return flow
}
