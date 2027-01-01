package workspace

import (
	"context"
	"time"

	"github.com/koltsovdev/pandbox/internal/agents"
	"github.com/koltsovdev/pandbox/internal/chatintegrations"
	"github.com/koltsovdev/pandbox/internal/conversation"
	"github.com/koltsovdev/pandbox/internal/environment"
	"github.com/koltsovdev/pandbox/internal/mobileview"
	"github.com/koltsovdev/pandbox/internal/observability"
	"github.com/koltsovdev/pandbox/internal/projectsetup"
	"github.com/koltsovdev/pandbox/internal/recap"
	appRuntime "github.com/koltsovdev/pandbox/internal/runtime"
	"github.com/koltsovdev/pandbox/internal/session"
	"github.com/koltsovdev/pandbox/internal/terminal"
	"github.com/koltsovdev/pandbox/internal/tools"
)

const Subprotocol = "pandbox.workspace.v1"

type Source interface {
	ListSessions(context.Context, string) ([]session.Record, error)
	ListTerminals(context.Context, string, string) ([]terminal.Record, int, string, error)
}

// SessionConversationSource reads sidebar metadata during an inventory refresh.
type SessionConversationSource interface {
	SessionConversations(context.Context, string, []string) (map[string]SessionConversation, error)
}

// Sidebar session modes. Terminal sandboxes and sandboxes without a
// conversation are solo.
const (
	SessionModeSolo = "solo"
	SessionModePair = "pair"
)

type SessionConversation struct {
	Mode              string
	ActivityAt        time.Time
	Integration       chatintegrations.ConversationIntegration
	Work              *conversation.WorkSummary // absent when no conversation is open
	ServiceControlled bool                      // the latest conversation, even after it ends
	// AsksQuestions: the latest conversation was created with questions to
	// the user. OpenQuestions are the numbers of the open ones.
	AsksQuestions bool
	OpenQuestions []int64
	// Unread counts the messages the owner has not read in the conversation
	// the sandbox's chat opens, up to conversation.UnreadLimit, and
	// FirstUnreadSeq is the sequence of the first of them, 0 without one.
	// UnreadUnknown keeps the previous pair unless the current conversation
	// changed. UnreadConversationID is empty if the lookup itself failed.
	UnreadConversationID string
	Unread               int
	FirstUnreadSeq       uint64
	UnreadUnknown        bool
}

type ConversationActivity struct {
	Working *bool `json:"working"` // null when the metadata read failed
	// Background and Uncertain: conversation.WorkSummary.
	Background bool `json:"background,omitempty"`
	Uncertain  bool `json:"uncertain,omitempty"`
}

type PIDSource interface {
	LatestPIDSample(context.Context, string) (*observability.PIDSample, error)
}

type IntegrationSource interface {
	IntegrationStatus(context.Context, string) (IntegrationStatus, error)
}

type ClaudeConnectionStatus struct {
	ContextSettings    appRuntime.ClaudeContextSettings `json:"context_settings"`
	CanLaunch          bool                             `json:"can_launch"`
	State              string                           `json:"state"`
	Reason             string                           `json:"reason"`
	Revision           int64                            `json:"revision"`
	CheckedAt          *time.Time                       `json:"checked_at"`
	AuthMethod         string                           `json:"auth_method,omitempty"`
	Published          bool                             `json:"published"`
	CheckRunning       bool                             `json:"check_running"`
	CheckStage         string                           `json:"check_stage,omitempty"`
	Diagnostic         string                           `json:"diagnostic,omitempty"`
	SubscriptionLimits *agents.SubscriptionUsage        `json:"subscription_limits,omitempty"`
	CheckPhase         string                           `json:"-"`
}

type LoginFlow struct {
	ID              string    `json:"id"`
	Status          string    `json:"status"`
	Error           string    `json:"error,omitempty"`
	Stage           string    `json:"stage,omitempty"`
	Reason          string    `json:"reason,omitempty"`
	RestartRequired bool      `json:"restart_required,omitempty"`
	CreatedAt       time.Time `json:"created_at"`
	TerminalID      string    `json:"terminal_id,omitempty"`
	Terminal        *Terminal `json:"terminal,omitempty"`
}

type IntegrationStatus struct {
	// signIn is for devices alone; the browser reads Login.
	signIn          signInState
	Login           *LoginFlow             `json:"login,omitempty"`
	Claude          ClaudeConnectionStatus `json:"claude_connection"`
	GitLab          bool                   `json:"gitlab"`
	GitHub          bool                   `json:"github"`
	OpenAI          bool                   `json:"openai"`
	VoiceMaxSeconds int                    `json:"voice_max_seconds"`
	Codex           CodexConnectionStatus  `json:"codex_connection"`
}

type CodexConnectionStatus struct {
	credentialsSaved   bool
	CanLaunch          bool                      `json:"can_launch"`
	InstanceID         string                    `json:"instance_id,omitempty"`
	RecoveryReason     string                    `json:"recovery_reason,omitempty"`
	RuntimeRevision    int64                     `json:"runtime_revision,omitempty"`
	State              string                    `json:"state"`
	Reason             string                    `json:"reason"`
	Generation         string                    `json:"generation,omitempty"`
	Revision           int64                     `json:"revision,omitempty"`
	CredentialRevision int64                     `json:"credential_revision,omitempty"`
	CheckedAt          *time.Time                `json:"checked_at"`
	LastSuccessAt      *time.Time                `json:"last_success_at,omitempty"`
	FreshUntil         *time.Time                `json:"fresh_until,omitempty"`
	FreshForMS         int64                     `json:"fresh_for_ms,omitempty"`
	AccessExpiresAt    *time.Time                `json:"access_expires_at,omitempty"`
	SubscriptionLimits *agents.SubscriptionUsage `json:"subscription_limits,omitempty"`
}

type Session struct {
	SessionIntegration chatintegrations.ConversationIntegration `json:"session_integration,omitempty"`
	creationOrigin     session.CreationOrigin
	// ServiceControlled follows the latest conversation, even after it ends.
	// Before the first chat it marks a headless sandbox created through the API.
	ServiceControlled bool `json:"service_controlled,omitempty"`

	SessionMode            string                             `json:"session_mode,omitempty"`
	ConversationActivity   *ConversationActivity              `json:"conversation_activity"`
	ExecutionObservation   *appRuntime.ExecutionObservation   `json:"execution_observation"`
	LastActivityAt         *time.Time                         `json:"last_activity_at,omitempty"`
	AsksQuestions          bool                               `json:"asks_questions,omitempty"`
	OpenQuestions          []int64                            `json:"open_questions,omitempty"`
	Unread                 int                                `json:"unread,omitempty"`
	FirstUnreadSeq         uint64                             `json:"first_unread_seq,omitempty"`
	Recap                  *recap.Record                      `json:"recap,omitempty"`
	RecapEnabled           *bool                              `json:"recap_enabled,omitempty"`
	RecapSettingRevision   int64                              `json:"recap_setting_revision,omitempty"`
	Title                  string                             `json:"title,omitempty"`
	DisplayTitle           string                             `json:"display_title"`
	TaskDescription        string                             `json:"task_description,omitempty"`
	ReadyForWork           bool                               `json:"ready_for_work"`
	ProjectPreparation     *projectsetup.Preparation          `json:"project_preparation,omitempty"`
	Incompatibility        *session.IncompatibilityProjection `json:"incompatibility,omitempty"`
	ID                     string                             `json:"id"`
	DisplayIdentity        *session.DisplayIdentity           `json:"display_identity,omitempty"`
	RepositoryID           string                             `json:"repository_id,omitempty"`
	RepositoryPath         string                             `json:"repository_path,omitempty"`
	LaunchMode             string                             `json:"launch_mode"`
	AgentSelection         *session.AgentSelection            `json:"agent_selection,omitempty"`
	AgentSelectionRevision int64                              `json:"agent_selection_revision"`
	ViewRevision           int64                              `json:"view_revision"`
	FirstWorkReadyAt       *time.Time                         `json:"first_work_ready_at,omitempty"`
	Capabilities           []string                           `json:"capabilities"`
	Tools                  []session.Tool                     `json:"tools,omitempty"`
	Status                 session.State                      `json:"status"`
	Failure                string                             `json:"failure,omitempty"`
	ProvisioningPhase      string                             `json:"provisioning_phase,omitempty"`
	RuntimeReachable       bool                               `json:"runtime_reachable"`
	ActiveExecutions       int                                `json:"active_executions"`
	InitialTerminal        *InitialTerminal                   `json:"initial_terminal,omitempty"`
	Provisioning           *session.ProvisioningProjection    `json:"provisioning,omitempty"`
	DeletionPhase          string                             `json:"deletion_phase,omitempty"`
	DeletionRequestedAt    *time.Time                         `json:"deletion_requested_at,omitempty"`
	DeletionError          string                             `json:"deletion_error,omitempty"`
	OperationID            string                             `json:"operation_id,omitempty"`
	UpdatedAt              time.Time                          `json:"updated_at"`
	CreatedAt              time.Time                          `json:"created_at"`

	// Retain the input for rebinding on an independent conversation delta.
	executionObservation *appRuntime.ExecutionObservation
	// Keep a previous count only for the conversation it belongs to.
	unreadConversationID string
	unreadUnknown        bool
	// mobile is the stored part of the session's mobile card.
	mobile *mobileview.SessionBase
}

// InitialTerminal is intentionally a lifecycle reference, not the accepted
// launch specification. Commands, environment and filesystem paths never
// belong in the owner-wide workspace projection.
type InitialTerminal struct {
	OperationID string `json:"operation_id"`
	Title       string `json:"title,omitempty"`
	LaunchKind  string `json:"launch_kind,omitempty"`
}

type Terminal struct {
	ObservationManaged   bool                    `json:"observation_managed,omitempty"`
	RecapRevision        int64                   `json:"recap_revision"`
	Recap                *recap.Record           `json:"recap,omitempty"`
	RecapEnabled         *bool                   `json:"recap_enabled,omitempty"`
	RecapSettingRevision int64                   `json:"recap_setting_revision,omitempty"`
	ID                   string                  `json:"id"`
	SessionID            string                  `json:"session_id"`
	OperationID          string                  `json:"operation_id,omitempty"`
	Generation           int64                   `json:"generation"`
	Title                string                  `json:"title"`
	TitleRevision        int64                   `json:"title_revision"`
	TitleUpdatedAt       *time.Time              `json:"title_updated_at,omitempty"`
	LaunchKind           string                  `json:"launch_kind,omitempty"`
	Agent                *terminal.AgentMetadata `json:"agent,omitempty"`
	State                terminal.State          `json:"state"`
	ControllerEpoch      int64                   `json:"controller_epoch"`
	DisplayState         terminal.DisplayState   `json:"display_state"`
	DisplayReason        string                  `json:"display_reason,omitempty"`
	StartFailureStage    string                  `json:"start_failure_stage,omitempty"`
	EndReason            terminal.EndReason      `json:"end_reason,omitempty"`
	ExitCode             *int                    `json:"exit_code,omitempty"`
	CloseOperationID     string                  `json:"close_operation_id,omitempty"`
	StopRequestedAt      *time.Time              `json:"stop_requested_at,omitempty"`
	CleanupStatus        string                  `json:"cleanup_status,omitempty"`
	CleanupReason        string                  `json:"cleanup_reason,omitempty"`
	ForceCloseRequested  bool                    `json:"force_close_requested,omitempty"`
	ClosedAt             *time.Time              `json:"closed_at,omitempty"`
	RuntimeIncarnation   string                  `json:"runtime_incarnation"`
}

type Snapshot struct {
	runtimeFailures     map[string]struct{}
	sessionModesPending bool
	EnvironmentProfiles []environment.Profile              `json:"environment_profiles,omitempty"`
	Preparation         *tools.PreparationStatus           `json:"preparation,omitempty"`
	Integrations        *IntegrationStatus                 `json:"integrations,omitempty"`
	Sessions            []Session                          `json:"sessions"`
	Terminals           map[string][]Terminal              `json:"terminals"`
	TerminalLimits      map[string]int                     `json:"terminal_limits"`
	TerminalCursors     map[string]string                  `json:"terminal_cursors"`
	PIDSamples          map[string]observability.PIDSample `json:"pid_samples"`
	SourceHealth        map[string]string                  `json:"source_health"`
	// SourceObservedAt records when each underlying source last produced a
	// successful observation. Transport heartbeats intentionally do not touch
	// these values, so consumers can distinguish a live socket from fresh data.
	SourceObservedAt map[string]time.Time `json:"source_observed_at"`
}

type Message struct {
	Capabilities     map[string]bool  `json:"capabilities,omitempty"`
	FreshForMS       map[string]int64 `json:"fresh_for_ms,omitempty"`
	ServerTime       string           `json:"server_time,omitempty"`
	deadlines        map[string]time.Time
	Type             string `json:"type"`
	Epoch            string `json:"epoch,omitempty"`
	Sequence         uint64 `json:"sequence,omitempty"`
	SnapshotID       string `json:"snapshot_id,omitempty"`
	SnapshotBoundary uint64 `json:"snapshot_boundary,omitempty"`
	Kind             string `json:"kind,omitempty"`
	ID               string `json:"id,omitempty"`
	Data             any    `json:"data,omitempty"`
	Reason           string `json:"reason,omitempty"`
}

type Subscribe struct {
	Type string `json:"type"`
}
