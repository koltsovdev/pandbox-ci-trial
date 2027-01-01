package session

import (
	"context"
	"errors"
	"log/slog"
	"strconv"
	"strings"
	"time"

	"github.com/koltsovdev/pandbox/internal/diagnostics"
	appRuntime "github.com/koltsovdev/pandbox/internal/runtime"
)

var (
	ErrSessionBusy           = errors.New("session is busy")
	ErrUnsafeClose           = errors.New("session contains work that may be lost")
	ErrCreationAlreadyReady  = errors.New("sandbox creation can no longer be canceled")
	ErrExplicitForceRequired = errors.New("failed session requires explicit force deletion")
	ErrOperationPending      = errors.New("session lifecycle operation is pending")
	ErrPermanentProvisioning = errors.New("permanent session provisioning failure")
)

type CloseReport struct {
	ReasonCode       string   `json:"-" bson:"-"`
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

func (s *Service) CloseCheck(ctx context.Context, ownerID, id string) (CloseReport, error) {
	return s.closeCheck(ctx, ownerID, id, nil)
}

type CloseConfirmation struct {
	CheckID         string `json:"check_id"`
	AgentWorking    bool   `json:"agent_working"`
	DecisionPending bool   `json:"decision_pending"`
}

func (s *Service) CheckedCloseReport(ctx context.Context, ownerID, id string) (CloseReport, CloseConfirmation, error) {
	var confirmation CloseConfirmation
	report, err := s.closeCheck(ctx, ownerID, id, &confirmation)
	return report, confirmation, err
}

func (s *Service) closeCheck(ctx context.Context, ownerID, id string, confirmation *CloseConfirmation) (report CloseReport, failure error) {
	started := time.Now()
	observed := Record{ID: id}
	defer func() {
		if failure != nil && !errors.Is(failure, ErrNotFound) && !errors.Is(failure, ErrSessionBusy) {
			failure = operationFailure("close_check", started, failure)
		}
		if failure == nil || (!errors.Is(failure, ErrNotFound) && !errors.Is(failure, ErrSessionBusy)) {
			(sandboxDiagnostics{logger: s.logger, window: &s.operationDiagnostics}).record(ctx, observed, sandboxOperation{ID: "close-check", Step: "close_check", Started: started, Err: failure, Retry: false})
		}
	}()
	ctx, releaseGuard := s.guardMutation(ctx)
	defer releaseGuard()
	record, err := s.Get(ctx, ownerID, id)
	observed = record
	observed.ID = id
	if err != nil {
		return CloseReport{}, err
	}
	if record.Status != StateReady {
		return CloseReport{}, ErrSessionBusy
	}
	if confirmation == nil {
		return s.inspectCloseReport(ctx, record)
	}
	stamp, err := s.deletionStamp(ctx, record)
	if err != nil {
		return CloseReport{}, err
	}
	report, err = s.inspectCloseReport(ctx, record)
	if err == nil {
		*confirmation = CloseConfirmation{CheckID: stamp.checkID(id, report), AgentWorking: stamp.AgentWorking, DecisionPending: stamp.DecisionPending}
	}
	return report, err
}

func (s *Service) Delete(ctx context.Context, ownerID, id string, force bool) (CloseReport, error) {
	report, _, err := s.DeleteOperation(ctx, ownerID, id, DeleteOptions{Force: force})
	return report, err
}

type DeleteOptions struct {
	CheckID        string
	Force          bool
	CancelCreation bool
}

// CancelCreation may skip the close check only before the first work-ready commit.
func (opts DeleteOptions) Forced() bool { return opts.Force || opts.CancelCreation }

// DeleteOperation is Delete that also names the deletion operation this
// request was admitted into, whatever its answer; "" when it was admitted
// into none (refused before admission, or the session was already
// deleted).
func (s *Service) DeleteOperation(ctx context.Context, ownerID, id string, opts DeleteOptions) (report CloseReport, operationID string, err error) {
	ctx, releaseGuard := s.guardMutation(ctx)
	defer releaseGuard()
	existing, err := s.Get(ctx, ownerID, id)
	if err != nil {
		return CloseReport{}, operationID, err
	}
	if existing.Status == StateDeleted {
		return cleanCloseReport(), operationID, nil
	}
	if opts.CancelCreation && (existing.FirstWorkReadyAt != nil || existing.Lifecycle.ProjectPreparation == nil) {
		return CloseReport{}, "", ErrCreationAlreadyReady
	}
	force := opts.Forced()
	if s.lifecycle == nil {
		return CloseReport{}, "", errors.New("session lifecycle repository is unavailable")
	}
	if (existing.Status == StateFailed || existing.Status == StateIncompatible) && !force {
		return CloseReport{}, operationID, ErrExplicitForceRequired
	}
	if existing.Status == StateProvisioning && !force {
		return CloseReport{}, operationID, ErrSessionBusy
	}
	if existing.Status != StateIncompatible && existing.Status != StateReady && existing.Status != StateFailed && existing.Status != StateProvisioning && existing.Status != StateCheckingClose && existing.Status != StateDeleting {
		return CloseReport{}, operationID, ErrSessionBusy
	}
	operationID, err = s.requestDeletion(ctx, existing, opts)
	if err != nil {
		return CloseReport{}, operationID, err
	}
	if operationID == "" {
		return cleanCloseReport(), operationID, nil
	}
	controller, err := s.lifecycleController()
	if err != nil {
		return CloseReport{}, operationID, err
	}
	controller.Notify(id)
	controller.audit(LifecycleObservation{Action: "delete_accepted", SessionID: id, OperationID: operationID, Outcome: "accepted"})
	if !controller.started.Load() {
		current, driveErr := controller.DriveAccepted(ctx, id)
		if driveErr != nil {
			return CloseReport{}, operationID, driveErr
		}
		if current.Status == StateDeleted {
			return cleanCloseReport(), operationID, nil
		}
		if result := current.Lifecycle.LastDeleteResult; !force && result != nil && result.OperationID == operationID && result.Outcome == "rejected" {
			return result.refusal(), operationID, ErrUnsafeClose
		}
		if current.Lifecycle.PendingDelete != nil || current.Lifecycle.Delete != nil {
			return cleanCloseReport(), operationID, ErrOperationPending
		}
	}
	waitCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	current, completed, err := controller.Wait(waitCtx, id, func(record Record) bool {
		return record.Status == StateDeleted || (!force && record.Lifecycle.LastDeleteResult != nil && record.Lifecycle.LastDeleteResult.OperationID == operationID)
	})
	if err != nil {
		// The deletion intent is already durable. A bounded observation read
		// may time out just before waitCtx does; this does not reject the work.
		if ctx.Err() == nil && errors.Is(err, context.DeadlineExceeded) {
			return cleanCloseReport(), operationID, ErrOperationPending
		}
		return CloseReport{}, operationID, err
	}
	if !completed {
		return cleanCloseReport(), operationID, ErrOperationPending
	}
	if current.Status == StateDeleted {
		return cleanCloseReport(), operationID, nil
	}
	if result := current.Lifecycle.LastDeleteResult; !force && result != nil && result.OperationID == operationID && result.Outcome == "rejected" {
		return result.refusal(), operationID, ErrUnsafeClose
	}
	return cleanCloseReport(), operationID, ErrOperationPending
}

// requestDeletion is the shared admission write. The caller owns any wait
// for the lifecycle controller after this operation has been accepted.
func (s *Service) requestDeletion(ctx context.Context, existing Record, opts DeleteOptions) (string, error) {
	force := opts.Forced()
	operationID := ""
	if existing.Lifecycle.PendingDelete != nil {
		operationID = existing.Lifecycle.PendingDelete.OperationID
	}
	if existing.Lifecycle.Delete != nil {
		operationID = existing.Lifecycle.Delete.OperationID
	}
	if existing.Lifecycle.PendingDelete == nil && existing.Lifecycle.Delete == nil && existing.Lifecycle.LastDeleteResult != nil && existing.Lifecycle.LastDeleteResult.Outcome == "rejected" {
		// A retry is a new durable intent. Reusing the rejected operation ID
		// would make the repository treat a force retry as the old request.
		operationID = ""
	}
	// A checked retry only observes an existing operation. Reopening may
	// already have finished between the read and a second admission write.
	if opts.CheckID != "" && operationID != "" {
		return operationID, nil
	}
	if operationID == "" {
		generated, err := newSessionID()
		if err != nil {
			return "", err
		}
		operationID = "delete-" + generated
	}
	if opts.CheckID != "" {
		if force || s.deletionGuard == nil {
			return "", errors.New("checked deletion unavailable")
		}
		if err := s.deletionGuard.PauseForDeletion(ctx, existing.OwnerID, existing.ID, operationID); err != nil {
			return "", err
		}
		if err := ctx.Err(); err != nil {
			s.deletionGuard.ResumeAfterDeletion(existing.ID, operationID)
			return "", err
		}
	}
	outcome, err := s.lifecycle.RequestSessionDeletion(ctx, existing.ID, operationID, opts, s.now().UTC())
	if opts.CheckID != "" {
		switch {
		case err != nil:
			// The write might have committed. Let the controller claim the
			// tentative pause or let it expire if no intent was written.
		case outcome == LifecycleApplied:
			s.deletionGuard.ConfirmDeletion(existing.ID, operationID)
		default:
			s.deletionGuard.ResumeAfterDeletion(existing.ID, operationID)
		}
	}
	if err != nil {
		return "", err
	}
	if outcome == LifecycleConflict {
		current, loadErr := s.repository.SessionByID(ctx, existing.ID)
		if loadErr != nil {
			return "", loadErr
		}
		if current.Status == StateDeleted {
			return "", nil
		}
		var retryForce bool
		switch {
		case current.Lifecycle.PendingDelete != nil:
			operationID = current.Lifecycle.PendingDelete.OperationID
			retryForce = !current.Lifecycle.PendingDelete.Force
		case current.Lifecycle.Delete != nil:
			operationID = current.Lifecycle.Delete.OperationID
			automaticCleanup := current.failedProvisioningCleanup() && current.Lifecycle.Delete.RequestedAt.IsZero()
			retryForce = !current.Lifecycle.Delete.Force || automaticCleanup
		case force && current.Status == StateFailed && existing.failedProvisioningCleanup():
			// Automatic cleanup may have finished while the force request
			// was attaching to its cursor. Admit the close on the failed row.
			retryForce = true
		default:
			return "", ErrSessionBusy
		}
		if force && retryForce {
			outcome, err = s.lifecycle.RequestSessionDeletion(ctx, existing.ID, operationID, opts, s.now().UTC())
			if errors.Is(err, ErrCreationAlreadyReady) {
				return "", err
			}
			if err != nil || outcome != LifecycleApplied {
				return "", errors.Join(ErrOperationPending, err)
			}
		}
	}
	if outcome == LifecycleNotFound {
		return "", ErrNotFound
	}
	if outcome == LifecycleForceRequired {
		return "", ErrExplicitForceRequired
	}
	return operationID, nil
}

func (s *Service) inspectCloseReport(ctx context.Context, record Record) (CloseReport, error) {
	var report CloseReport
	var err error
	if record.RepositoryID == "" || record.Checkout != nil {
		report, err = s.inspectWorkspace(ctx, record)
	} else {
		report, err = s.inspectGit(ctx, record)
	}
	if err != nil {
		return CloseReport{}, err
	}
	if record.RuntimeProtocol == appRuntime.AgentProtocolV1 {
		report.ActiveTerminal, report.ActiveExecutions, report.ActiveFileWrites, err = s.runtimeActivity(ctx, record)
		report.Clean = report.Clean && !report.ActiveTerminal && report.ActiveExecutions == 0 && report.ActiveFileWrites == 0
	}
	return report, err
}

type runtimeActivityLists struct {
	Terminals []struct {
		Status string `json:"status"`
	} `json:"terminals"`
	Executions []struct {
		Status string `json:"status"`
	} `json:"executions"`
}

func (r runtimeActivityLists) active() (bool, int) {
	activeTerminal := false
	for _, terminal := range r.Terminals {
		if terminal.Status != "ended" {
			activeTerminal = true
			break
		}
	}
	activeExecutions := 0
	for _, execution := range r.Executions {
		if runtimeExecutionActive(execution.Status) {
			activeExecutions++
		}
	}
	return activeTerminal, activeExecutions
}

func runtimeExecutionActive(status string) bool {
	return status == "dispatching" || status == "running" || status == "canceling"
}

func (s *Service) runtimeActivity(ctx context.Context, record Record) (bool, int, int, error) {
	agentRuntime, ok := s.runtime.(appRuntime.AgentRuntime)
	if !ok {
		return false, 0, 0, errors.New("runtime agent is unavailable")
	}
	bridge, err := agentRuntime.OpenAgent(ctx, record.RuntimeIdentity())
	if err != nil {
		return false, 0, 0, err
	}
	defer bridge.Close()
	requestID := appRuntime.NewRequestID("close-inspect")
	started := time.Now()
	if err := bridge.Send(ctx, map[string]any{"type": "runtime.inspect", "request_id": requestID}); err != nil {
		return false, 0, 0, operationFailure("close_activity_send", started, err)
	}
	var response struct {
		appRuntime.AgentMessage
		runtimeActivityLists
		ActiveFileWrites int `json:"active_file_writes"`
	}
	started = time.Now()
	if err := bridge.Receive(ctx, &response); err != nil {
		return false, 0, 0, operationFailure("close_activity_receive", started, err)
	}
	if response.Type == "error" {
		return false, 0, 0, diagnostics.At("close_activity_response", "runtime_rejected", time.Now(), &appRuntime.AgentError{Code: response.Code, Message: response.Message, Retryable: response.Retryable})
	}
	activeTerminal, activeExecutions := response.active()
	return activeTerminal, activeExecutions, response.ActiveFileWrites, nil
}

func (s *Service) setRuntimeAdmission(ctx context.Context, record Record, open bool) (bool, int, error) {
	agentRuntime, ok := s.runtime.(appRuntime.AgentRuntime)
	if !ok {
		return false, 0, errors.New("runtime agent is unavailable")
	}
	bridge, err := agentRuntime.OpenAgent(ctx, record.RuntimeIdentity())
	if err != nil {
		return false, 0, err
	}
	defer bridge.Close()
	operation := "runtime.close_admission"
	if open {
		operation = "runtime.open_admission"
	}
	requestID := appRuntime.NewRequestID("lifecycle-admission")
	revision := record.Lifecycle.Revision + 1
	operationID := "admission-" + record.ID
	if record.Lifecycle.Delete != nil {
		revision = record.Lifecycle.Delete.AdmissionRevision
		operationID = record.Lifecycle.Delete.OperationID
		if open {
			revision++
		}
	}
	started := time.Now()
	if err := bridge.Send(ctx, map[string]any{"type": operation, "request_id": requestID, "runtime_incarnation": record.RuntimeIncarnation, "admission_revision": revision, "operation_id": operationID}); err != nil {
		return false, 0, operationFailure("close_admission_send", started, err)
	}
	var response struct {
		appRuntime.AgentMessage
		AdmissionOpen     bool   `json:"admission_open"`
		AdmissionRevision int64  `json:"admission_revision"`
		OperationID       string `json:"operation_id"`
		runtimeActivityLists
	}
	started = time.Now()
	if err := bridge.Receive(ctx, &response); err != nil {
		return false, 0, operationFailure("close_admission_receive", started, err)
	}
	if response.Type == "error" {
		return false, 0, diagnostics.At("close_admission_response", "runtime_rejected", time.Now(), &appRuntime.AgentError{Code: response.Code, Message: response.Message, Retryable: response.Retryable})
	}
	if response.AdmissionOpen != open || response.AdmissionRevision != revision || response.OperationID != operationID {
		return false, 0, diagnostics.At("close_admission_acknowledgement", "admission_ack_mismatch", time.Now(), errors.New("runtime admission acknowledgement does not match requested transition"))
	}
	activeTerminal, activeExecutions := response.active()
	return activeTerminal, activeExecutions, nil
}

func (s *Service) openRuntimeAdmission(ctx context.Context, record Record) error {
	_, _, err := s.setRuntimeAdmission(ctx, record, true)
	return err
}

func cleanCloseReport() CloseReport {
	return CloseReport{Clean: true, ModifiedFiles: []string{}, UntrackedFiles: []string{}, IgnoredFiles: []string{}, LocalCommits: []string{}, Stashes: []string{}}
}

// inspectWorkspace protects files created in a repository-less sandbox. The
// interactive terminal and generic execution API are rooted at
// /workspace/repo, so every entry below that directory is ephemeral user work
// that requires explicit confirmation before deletion.
func (s *Service) inspectWorkspace(ctx context.Context, record Record) (CloseReport, error) {
	result, err := s.runCloseCommand(ctx, record, appRuntime.RunRequest{
		ContainerID: record.ContainerID,
		Argv:        []string{"find", "/workspace/repo", "-mindepth", "1", "-print0"},
		WorkingDir:  "/workspace/repo",
		Timeout:     15 * time.Second,
	})
	if err != nil || result.ExitCode != 0 {
		return CloseReport{}, errors.Join(errors.New("inspect sandbox workspace"), err)
	}
	report := cleanCloseReport()
	for _, entry := range strings.Split(string(result.Stdout), "\x00") {
		if entry == "" {
			continue
		}
		report.UntrackedFiles = append(report.UntrackedFiles, strings.TrimPrefix(entry, "/workspace/repo/"))
	}
	report.Clean = len(report.UntrackedFiles) == 0
	return report, nil
}

func (s *Service) inspectGit(ctx context.Context, record Record) (CloseReport, error) {
	status, err := s.runCloseCommand(ctx, record, appRuntime.RunRequest{ContainerID: record.ContainerID, Argv: []string{"git", "-C", "/workspace/repo", "status", "--porcelain=v1", "--ignored=matching", "-z"}, WorkingDir: "/workspace/repo", Timeout: 15 * time.Second})
	if err != nil || status.ExitCode != 0 {
		return CloseReport{}, errors.Join(errors.New("inspect Git working tree"), err)
	}
	report := CloseReport{ModifiedFiles: []string{}, UntrackedFiles: []string{}, IgnoredFiles: []string{}, LocalCommits: []string{}, Stashes: []string{}}
	entries := strings.Split(string(status.Stdout), "\x00")
	for index := 0; index < len(entries); index++ {
		line := entries[index]
		if len(line) < 4 {
			continue
		}
		name := line[3:]
		if strings.HasPrefix(line, "??") {
			report.UntrackedFiles = append(report.UntrackedFiles, name)
		} else if strings.HasPrefix(line, "!!") {
			report.IgnoredFiles = append(report.IgnoredFiles, name)
		} else {
			// In porcelain v1 -z, rename/copy records contain the destination
			// in the status entry followed by a second NUL-delimited source path.
			if (line[0] == 'R' || line[0] == 'C' || line[1] == 'R' || line[1] == 'C') && index+1 < len(entries) {
				name = entries[index+1] + " -> " + name
				index++
			}
			report.ModifiedFiles = append(report.ModifiedFiles, name)
		}
	}
	upstream, upstreamErr := s.runCloseCommand(ctx, record, appRuntime.RunRequest{ContainerID: record.ContainerID, Argv: []string{"git", "-C", "/workspace/repo", "rev-parse", "--verify", "@{upstream}"}, WorkingDir: "/workspace/repo", Timeout: 10 * time.Second})
	if upstreamErr != nil && upstream.ExitCode == 0 {
		return CloseReport{}, upstreamErr
	}
	report.HasUpstream = upstream.ExitCode == 0
	if report.HasUpstream {
		ahead, runErr := s.runCloseCommand(ctx, record, appRuntime.RunRequest{ContainerID: record.ContainerID, Argv: []string{"git", "-C", "/workspace/repo", "rev-list", "--count", "@{upstream}..HEAD"}, WorkingDir: "/workspace/repo", Timeout: 10 * time.Second})
		if runErr != nil || ahead.ExitCode != 0 {
			return CloseReport{}, errors.Join(errors.New("inspect unpushed commits"), runErr)
		}
		report.AheadBy, _ = strconv.Atoi(strings.TrimSpace(string(ahead.Stdout)))
	} else {
		report.AheadBy = 1
	}
	commits, runErr := s.runCloseCommand(ctx, record, appRuntime.RunRequest{ContainerID: record.ContainerID, Argv: []string{"git", "-C", "/workspace/repo", "log", "--format=%h %s", "HEAD", "--branches", "--tags", "--not", "--remotes"}, WorkingDir: "/workspace/repo", Timeout: 10 * time.Second})
	if runErr != nil || commits.ExitCode != 0 {
		return CloseReport{}, errors.Join(errors.New("inspect commits absent from remote refs"), runErr)
	}
	for _, line := range strings.Split(strings.TrimSpace(string(commits.Stdout)), "\n") {
		if line != "" {
			report.LocalCommits = append(report.LocalCommits, line)
		}
	}
	stashes, runErr := s.runCloseCommand(ctx, record, appRuntime.RunRequest{ContainerID: record.ContainerID, Argv: []string{"git", "-C", "/workspace/repo", "stash", "list", "--format=%gd %s"}, WorkingDir: "/workspace/repo", Timeout: 10 * time.Second})
	if runErr != nil || stashes.ExitCode != 0 {
		return CloseReport{}, errors.Join(errors.New("inspect Git stashes"), runErr)
	}
	for _, line := range strings.Split(strings.TrimSpace(string(stashes.Stdout)), "\n") {
		if line != "" {
			report.Stashes = append(report.Stashes, line)
		}
	}
	report.Clean = len(report.ModifiedFiles) == 0 && len(report.UntrackedFiles) == 0 && len(report.IgnoredFiles) == 0 && len(report.LocalCommits) == 0 && len(report.Stashes) == 0
	return report, nil
}

func (s *Service) runCloseCommand(ctx context.Context, record Record, request appRuntime.RunRequest) (result appRuntime.RunResult, failure error) {
	started := time.Now()
	step := "close_workspace_files"
	if len(request.Argv) > 3 && request.Argv[0] == "git" {
		switch request.Argv[3] {
		case "status":
			step = "close_git_status"
		case "rev-parse":
			step = "close_git_upstream"
		case "rev-list":
			step = "close_git_ahead"
		case "log":
			step = "close_git_commits"
		case "stash":
			step = "close_git_stashes"
		}
	}
	defer func() {
		if failure == nil && result.ExitCode != 0 {
			failure = diagnostics.At(step, "inspection_command_exit", started, errors.New("inspection command failed"), slog.Int("exit_status", result.ExitCode))
		} else {
			failure = operationFailure(step, started, failure)
		}
	}()
	agentRuntime, ok := s.runtime.(appRuntime.AgentRuntime)
	if !ok || record.RuntimeProtocol != appRuntime.AgentProtocolV1 {
		return s.runtime.Run(ctx, request)
	}
	expected := record.RuntimeIdentity()
	if record.Lifecycle.Delete != nil && record.Lifecycle.Delete.OperationID != "" {
		return appRuntime.RunLifecycleManaged(ctx, agentRuntime, expected, record.Lifecycle.Delete.OperationID, request)
	}
	return appRuntime.RunManaged(ctx, agentRuntime, expected, request)
}
