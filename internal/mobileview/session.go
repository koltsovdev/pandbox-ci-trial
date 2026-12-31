// Package mobileview builds the forms in which server state reaches a
// mobile device. Each view is an allowlist: a field not named in it is
// never sent. Views may gain fields, never repurpose them; a client
// ignores fields and values it does not know. Reasons are sent only as
// codes.
package mobileview

import (
	"regexp"
	"time"

	"github.com/koltsovdev/pandbox/internal/session"
)

// Session is the only form in which a session reaches a mobile
// device. It is built from an allowlist of fields: anything not named here
// (the initial terminal with its argv, working directory and environment,
// the runtime profile, service connections, raw failure text and other
// diagnostics) is never sent. Fields may be added, never repurposed; a
// client ignores fields and values it does not know.
type Session struct {
	ID               string           `json:"id"`
	Title            string           `json:"title,omitempty"`
	DisplayTitle     string           `json:"display_title"`
	CanRename        bool             `json:"can_rename,omitempty"`
	TaskDescription  string           `json:"task_description,omitempty"`
	Status           string           `json:"status"`
	ReadyForWork     bool             `json:"ready_for_work"`
	LaunchMode       string           `json:"launch_mode"`
	ViewRevision     int64            `json:"view_revision"`
	CreatedAt        time.Time        `json:"created_at"`
	UpdatedAt        time.Time        `json:"updated_at"`
	FirstWorkReadyAt *time.Time       `json:"first_work_ready_at,omitempty"`
	DisplayIdentity  *SessionIdentity `json:"display_identity,omitempty"`
	RepositoryID     string           `json:"repository_id,omitempty"`
	RepositoryPath   string           `json:"repository_path,omitempty"`
	ProfileID        string           `json:"profile_id,omitempty"`
	AgentSelection   *SessionAgent    `json:"agent_selection,omitempty"`
	Tools            []SessionTool    `json:"tools"`
	Recap            *SessionRecap    `json:"recap,omitempty"`
	RuntimeReachable bool             `json:"runtime_reachable"`
	ActiveExecutions int              `json:"active_executions"`
	Provisioning     *Provisioning    `json:"provisioning,omitempty"`
	Recovery         *StateReason     `json:"recovery,omitempty"`
	Incompatibility  *Reason          `json:"incompatibility,omitempty"`
	CurrentDeletion  *CurrentDeletion `json:"current_deletion,omitempty"`
	LastDeletion     *DeletionResult  `json:"last_deletion_result,omitempty"`

	// Single-session reads only.
	RepositoryWebURL string              `json:"repository_web_url,omitempty"`
	CheckoutBranch   string              `json:"checkout_branch,omitempty"`
	CheckoutCommit   string              `json:"checkout_commit,omitempty"`
	Environment      *SessionEnvironment `json:"environment,omitempty"`
}

type SessionIdentity struct {
	Name       string `json:"name"`
	ColorKey   string `json:"color_key"`
	Background string `json:"background"`
	Foreground string `json:"foreground"`
}

type SessionAgent struct {
	Kind   string `json:"kind"`
	Model  string `json:"model"`
	Effort string `json:"effort"`
}

type SessionEnvironment struct {
	Tools    []ProfileResolvedTool `json:"tools"`
	Services []SessionService      `json:"services"`
	Browser  *ProfileResolvedTool  `json:"browser,omitempty"`
}

type SessionService struct {
	ProfileResolvedService
	State string `json:"state,omitempty"`
}

type SessionTool struct {
	FullAccess bool   `json:"full_access,omitempty"`
	Name       string `json:"name"`
	Version    string `json:"version"`
}

type SessionRecap struct {
	Summary   string    `json:"summary"`
	UpdatedAt time.Time `json:"updated_at"`
}

type StateReason struct {
	State      string `json:"state"`
	ReasonCode string `json:"reason_code,omitempty"`
}

// Provisioning is the creation of a sandbox. Stage and ServiceID are there
// only while it goes on; the app keeps the words and the percentages.
type Provisioning struct {
	State      string `json:"state"`
	ReasonCode string `json:"reason_code,omitempty"`
	Stage      string `json:"stage,omitempty"`
	ServiceID  string `json:"service_id,omitempty"`
}

type Reason struct {
	ReasonCode string `json:"reason_code"`
}

// CurrentDeletion is the deletion in progress, while there is one.
// RequestedAt is absent for a cleanup the server started itself (a
// session whose creation failed), without a command of the owner.
type CurrentDeletion struct {
	Blocked     bool       `json:"blocked"`
	OperationID string     `json:"operation_id"`
	Phase       string     `json:"phase"`
	RequestedAt *time.Time `json:"requested_at,omitempty"`
}

// DeletionResult is the outcome of the last finished deletion. The
// app matches it to its own command by operation_id.
type DeletionResult struct {
	OperationID     string      `json:"operation_id"`
	Outcome         string      `json:"outcome"`
	ReasonCode      string      `json:"reason_code,omitempty"`
	CompletedAt     time.Time   `json:"completed_at"`
	ReportTruncated bool        `json:"report_truncated,omitempty"`
	CloseCheck      *CloseCheck `json:"close_check,omitempty"`
}

type CloseCheck struct {
	Clean            bool     `json:"clean"`
	ModifiedFiles    []string `json:"modified_files"`
	UntrackedFiles   []string `json:"untracked_files"`
	IgnoredFiles     []string `json:"ignored_files"`
	LocalCommits     []string `json:"local_commits"`
	Stashes          []string `json:"stashes"`
	AheadBy          int      `json:"ahead_by"`
	HasUpstream      bool     `json:"has_upstream"`
	ActiveTerminal   bool     `json:"active_terminal"`
	ActiveExecutions int      `json:"active_executions"`
	ActiveFileWrites int      `json:"active_file_writes"`
}

// codePattern is the form of every code a device receives. A value
// of another form (free text, a path, command output) is sent as
// UnknownCode instead.
var codePattern = regexp.MustCompile(`^[a-z][a-z0-9_]{0,63}$`)

const UnknownCode = "unknown"

// Code passes a value of the code form and replaces any other non-empty
// value with UnknownCode.
func Code(value string) string {
	switch {
	case value == "":
		return ""
	case codePattern.MatchString(value):
		return value
	}
	return UnknownCode
}

func provisioning(record session.Record) *Provisioning {
	p := record.Provisioning
	if p == nil {
		return nil
	}
	view := &Provisioning{State: Code(p.State), ReasonCode: provisioningReason(p.ReasonCode)}
	if p.State != "running" && p.State != "retry_wait" {
		return view
	}
	view.Stage = Code(p.Stage)
	// The browser tells this stage from two fields a device does not get.
	if project := record.Lifecycle.ProjectPreparation; project != nil && p.Stage != "canceling" {
		waiting := project.State == "pending" && (p.Stage == "project_preparation" || p.Stage == "finishing_setup")
		if waiting || project.State == "running" && project.Phase == "accepted" {
			view.Stage = "preparing_project"
		}
	}
	// A cancellation while a service starts still names the service.
	if view.Stage == "preparing_services" {
		view.ServiceID = Code(p.ServiceID)
	}
	return view
}

func provisioningReason(reason string) string {
	switch reason {
	case "EACCES":
		return "setup_permission_denied"
	case "ENOSPC":
		return "setup_disk_full"
	}
	return Code(reason)
}

// deletionReasons are the reasons a device receives as they are;
// any other reason, including free error text, is UnknownCode.
var deletionReasons = map[string]bool{
	"explicit_force_required": true, "sandbox_busy": true, "inspection_failed": true, "workspace_not_clean": true,
}

// DeletionReason uses the same allowlist for a refusal and its stored result.
func DeletionReason(reason string) string { return allowedCode(reason, deletionReasons) }

var deletionOutcomes = map[string]bool{"rejected": true, "failed": true, "deleted": true}

func allowedCode(value string, allowed map[string]bool) string {
	switch {
	case value == "":
		return ""
	case allowed[value]:
		return value
	}
	return UnknownCode
}

// FromSession builds the device's form of a session. withReport adds
// the close report of the last deletion (one session, not the list).
func FromSession(record session.Record, withReport bool) Session {
	view := Session{
		ID: record.ID, Title: record.Title, DisplayTitle: session.DisplayTitle(record), TaskDescription: record.TaskDescription, Status: Code(string(record.Status)),
		CanRename: record.CanRename(), ReadyForWork: record.ReadyForWork, LaunchMode: Code(record.LaunchMode), ViewRevision: record.ViewRevision,
		CreatedAt: record.CreatedAt, UpdatedAt: record.UpdatedAt, FirstWorkReadyAt: record.FirstWorkReadyAt,
		RepositoryID: record.RepositoryID, RepositoryPath: session.SafeRepositoryPath(record.RepositoryPath), ProfileID: record.ProfileID,
		Tools: []SessionTool{}, RuntimeReachable: record.RuntimeReachable, ActiveExecutions: record.ActiveExecutions,
	}
	if identity := record.DisplayIdentity; identity != nil {
		view.DisplayIdentity = &SessionIdentity{Name: identity.Name, ColorKey: identity.ColorKey, Background: identity.Background, Foreground: identity.Foreground}
	}
	if agent := record.AgentSelection; agent != nil {
		view.AgentSelection = &SessionAgent{Kind: agent.Kind, Model: agent.Model, Effort: agent.Effort}
	}
	for _, tool := range record.Tools {
		view.Tools = append(view.Tools, SessionTool{Name: tool.Name, Version: tool.Version})
	}
	// VisibleRecap hides the summary when the setting is off or a task
	// description stands in its place.
	if recap := record.VisibleRecap(); recap != nil {
		view.Recap = &SessionRecap{Summary: recap.Summary, UpdatedAt: recap.UpdatedAt}
	}
	view.Provisioning = provisioning(record)
	if p := record.Recovery; p != nil {
		view.Recovery = &StateReason{State: Code(p.State), ReasonCode: Code(p.ReasonCode)}
	}
	if p := record.Incompatibility; p != nil {
		view.Incompatibility = &Reason{ReasonCode: Code(p.ReasonCode)}
	}
	view.CurrentDeletion, view.LastDeletion = deletions(record.Lifecycle, withReport)
	return view
}

// deletions reads the deletion in progress and the last result
// straight from the lifecycle, each with its own operation id. A rejection
// of the current operation is not shown once that operation was forced:
// Delete itself ignores it, and the controller clears it on its next pass.
func deletions(lifecycle session.Lifecycle, withReport bool) (*CurrentDeletion, *DeletionResult) {
	var current *CurrentDeletion
	force := false
	switch {
	case lifecycle.Delete != nil:
		current = &CurrentDeletion{Blocked: lifecycle.DeletionError() != "", OperationID: lifecycle.Delete.OperationID, Phase: Code(string(lifecycle.Delete.Step)), RequestedAt: requested(lifecycle.Delete.RequestedAt)}
		force = lifecycle.Delete.Force
	case lifecycle.PendingDelete != nil:
		current = &CurrentDeletion{OperationID: lifecycle.PendingDelete.OperationID, Phase: "pending", RequestedAt: requested(lifecycle.PendingDelete.RequestedAt)}
		force = lifecycle.PendingDelete.Force
	}
	result := lifecycle.LastDeleteResult
	if result == nil || (current != nil && force && result.OperationID == current.OperationID) {
		return current, nil
	}
	last := &DeletionResult{OperationID: result.OperationID, Outcome: allowedCode(result.Outcome, deletionOutcomes),
		ReasonCode: DeletionReason(result.Reason), CompletedAt: result.CompletedAt}
	if withReport && result.Report != nil {
		last.CloseCheck, last.ReportTruncated = FromCloseReport(*result.Report)
		last.ReportTruncated = last.ReportTruncated || result.ReportTruncated
	}
	return current, last
}

// requested is the time an owner requested a deletion; nil for a
// deletion nobody requested.
func requested(at time.Time) *time.Time {
	if at.IsZero() {
		return nil
	}
	return &at
}

// FromCloseReport bounds a report as a stored delete result is bounded
// and says whether it was shortened. clean is the server's own verdict.
func FromCloseReport(report session.CloseReport) (*CloseCheck, bool) {
	bounded, truncated := session.BoundedCloseReport(report)
	return &CloseCheck{Clean: report.Clean, ModifiedFiles: nonNil(bounded.ModifiedFiles),
		UntrackedFiles: nonNil(bounded.UntrackedFiles), IgnoredFiles: nonNil(bounded.IgnoredFiles), LocalCommits: nonNil(bounded.LocalCommits),
		Stashes: nonNil(bounded.Stashes), AheadBy: report.AheadBy, HasUpstream: report.HasUpstream, ActiveTerminal: report.ActiveTerminal,
		ActiveExecutions: report.ActiveExecutions, ActiveFileWrites: report.ActiveFileWrites}, truncated
}

// nonNil copies a list; an empty or missing list is an empty list.
func nonNil(values []string) []string {
	return append([]string{}, values...)
}

// DetailedSession adds checkout and environment details only for a single
// session read. The workspace fingerprints the same fields without the report.
func DetailedSession(record session.Record, withReport bool) Session {
	view := FromSession(record, withReport)
	view.RepositoryWebURL, view.CheckoutBranch, view.CheckoutCommit = record.RepositoryWebURL, record.CheckoutBranch, record.CheckoutCommit
	for i, tool := range record.Tools {
		view.Tools[i].FullAccess = tool.FullAccess
	}
	if env := resolved(record.Environment); env != nil {
		view.Environment = &SessionEnvironment{Tools: env.Tools, Browser: env.Browser, Services: []SessionService{}}
		for _, item := range env.Services {
			service := SessionService{ProfileResolvedService: item}
			for _, live := range record.Services {
				if live.ID == item.ID {
					service.State = Code(live.State)
					break
				}
			}
			view.Environment.Services = append(view.Environment.Services, service)
		}
	}
	return view
}
