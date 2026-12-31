package session

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"time"

	"github.com/koltsovdev/pandbox/internal/diagnostics"
	appRuntime "github.com/koltsovdev/pandbox/internal/runtime"
)

const (
	deletionPreparationTimeout = 3 * time.Second
	maxDeletionActivityRetries = 5
)

func (c *Controller) advanceDelete(record Record) error {
	if c.actions == nil {
		return errors.New("lifecycle delete actions are unavailable")
	}
	c.actions.restoreDeletion(record)
	force := record.Lifecycle.Delete != nil && record.Lifecycle.Delete.Force || record.Lifecycle.PendingDelete != nil && record.Lifecycle.PendingDelete.Force
	if p := record.Lifecycle.ProjectPreparation; !force && p != nil && p.ExecutionID != "" && (p.State == "running" || p.State == "canceling") {
		if agent, ok := c.sandbox.(appRuntime.AgentRuntime); ok {
			ctx, cancel := context.WithTimeout(c.ctx, 8*time.Second)
			defer cancel()
			execution, e := appRuntime.InspectManagedExecution(ctx, agent, workspaceIdentity(record), p.ExecutionID)
			if e != nil && !appRuntime.IsAgentError(e, "execution_not_found") && !confirmedRuntimeLoss(e) {
				return e
			}
			if e == nil && (execution.Status == "running" || execution.Status == "dispatching" || execution.Status == "canceling") {
				var reply appRuntime.ProjectReply
				if e = appRuntime.CallAgent(ctx, agent, workspaceIdentity(record), map[string]any{"type": "execution.cancel", "request_id": appRuntime.NewRequestID("delete-project-cancel"), "runtime_incarnation": record.RuntimeIncarnation, "execution_id": p.ExecutionID}, &reply); e != nil {
					return e
				}
				l := record.Lifecycle.Clone()
				next := c.now().UTC().Add(time.Second)
				l.NextAttemptAt = &next
				return c.commitAndNotify(record, "", LifecyclePatch{Lifecycle: l})
			}
		}
	}
	lifecycle := record.Lifecycle.Clone()
	if lifecycle.Delete == nil {
		intent := lifecycle.PendingDelete
		if intent == nil {
			return nil
		}
		if (record.Status == StateFailed || record.Status == StateIncompatible) && !intent.Force {
			now := c.now().UTC()
			lifecycle.PendingDelete = nil
			lifecycle.LastDeleteResult = &DeleteResult{OperationID: intent.OperationID, Outcome: "rejected", Reason: "explicit_force_required", CompletedAt: now}
			lifecycle.NextAttemptAt = nil
			_, applied, err := c.commit(record, intent.OperationID, LifecyclePatch{Lifecycle: lifecycle})
			if err == nil && applied {
				c.actions.resumeAfterDeletion(record)
			}
			return err
		}
		lifecycle.Delete = &DeleteLifecycle{CheckID: intent.CheckID, RequestedAt: intent.RequestedAt, OperationID: intent.OperationID, Force: intent.Force, Step: StepCloseAdmission, AdmissionRevision: lifecycle.Revision + 1}
		lifecycle.PendingDelete = nil
		status := StateCheckingClose
		if record.Status == StateIncompatible || record.Status == StateFailed || record.Status == StateProvisioning || record.Status == StateDeleting {
			status = StateDeleting
			lifecycle.Delete.Step = StepDeleteResources
		}
		return c.commitAndNotify(record, intent.OperationID, LifecyclePatch{Status: &status, Lifecycle: immediate(lifecycle, c.now)})
	}
	op := lifecycle.Delete.OperationID
	if lifecycle.Delete.Force && lifecycle.Delete.Step != StepDeleteResources && lifecycle.Delete.Step != StepConfirmDeleted {
		// Force is a monotonic upgrade of the same durable operation. It does not
		// depend on reopening a failed advisory gate; the exact Docker identity
		// remains enforced by deleteResources.
		lifecycle.Delete.Step = StepDeleteResources
		if lifecycle.LastDeleteResult != nil && lifecycle.LastDeleteResult.OperationID == op {
			lifecycle.LastDeleteResult = nil
		}
		status := StateDeleting
		return c.commitAndNotify(record, op, LifecyclePatch{Status: &status, Lifecycle: immediate(lifecycle, c.now)})
	}
	switch lifecycle.Delete.Step {
	case StepCloseAdmission:
		return c.closeAdmission(record)
	case StepInspectClose:
		return c.inspectBeforeDelete(record)
	case StepReopenAdmission:
		return c.reopenAfterRejection(record)
	case StepDeleteResources:
		return c.deleteResources(record)
	case StepConfirmDeleted:
		return c.confirmDeleted(record)
	default:
		return c.retry(record, op, lifecycle.Delete.Step, errors.New("unsupported delete step"))
	}
}

func (c *Controller) closeAdmission(record Record) error {
	d := record.Lifecycle.Delete
	ctx, cancel := context.WithTimeout(c.ctx, 10*time.Second)
	_, _, err := c.actions.setRuntimeAdmission(ctx, record, false)
	cancel()
	if err != nil && !d.Force {
		return c.retry(record, d.OperationID, StepCloseAdmission, err)
	}
	lifecycle := record.Lifecycle.Clone()
	lifecycle.Delete.Step = StepInspectClose
	return c.commitAndNotify(record, d.OperationID, LifecyclePatch{Lifecycle: immediate(lifecycle, c.now)})
}

func (c *Controller) inspectBeforeDelete(record Record) error {
	d := record.Lifecycle.Delete
	report := cleanCloseReport()
	var stamp deletionStamp
	if !d.Force {
		ctx, cancel := context.WithTimeout(c.ctx, 10*time.Second)
		if record.RuntimeProtocol == appRuntime.AgentProtocolV1 {
			activeTerminal, activeExecutions, activeFileWrites, activityErr := c.actions.runtimeActivity(ctx, record)
			if activityErr == nil && (activeTerminal || activeExecutions > 0 || activeFileWrites > 0) {
				cancel()
				report.ActiveTerminal = activeTerminal
				report.ActiveExecutions = activeExecutions
				report.ActiveFileWrites = activeFileWrites
				report.Clean = false
				return c.rejectDelete(record, report, "sandbox_busy")
			}
			if activityErr != nil {
				cancel()
				report.Clean = false
				(sandboxDiagnostics{logger: c.logger, window: &c.operationDiagnostics}).record(c.ctx, record, sandboxOperation{ID: d.OperationID, Step: string(StepInspectClose), Started: time.Now(), Err: operationFailure("close_activity", time.Now(), activityErr), Retry: false})
				return c.rejectDelete(record, report, "inspection_failed")
			}
		}
		var err error
		if d.CheckID != "" {
			stamp, err = c.actions.deletionStamp(ctx, record)
			retry := record.Lifecycle.Retry
			if errors.Is(err, ErrDeletionActivityPending) && (retry.Step != StepInspectClose || retry.Attempts < maxDeletionActivityRetries) {
				cancel()
				return c.retry(record, d.OperationID, StepInspectClose, err)
			}
			if err == nil && (stamp.AgentWorking || stamp.DecisionPending) {
				cancel()
				report.Clean = false
				return c.rejectDelete(record, report, "sandbox_busy")
			}
		}
		if err == nil {
			report, err = c.actions.inspectCloseReport(ctx, record)
		}
		cancel()
		if err != nil {
			report.Clean = false
			(sandboxDiagnostics{logger: c.logger, window: &c.operationDiagnostics}).record(c.ctx, record, sandboxOperation{ID: d.OperationID, Step: string(StepInspectClose), Started: time.Now(), Err: operationFailure("close_check", time.Now(), err), Retry: false})
			return c.rejectDelete(record, report, "inspection_failed")
		}
	}
	if !d.Force && d.CheckID != "" {
		if report.ActiveTerminal || report.ActiveExecutions > 0 || report.ActiveFileWrites > 0 {
			return c.rejectDelete(record, report, "sandbox_busy")
		}
		// A terminal or command can finish before its monitor catches up.
		// An unchanged open ID cannot confirm that the same work remains.
		if !report.Clean && (len(stamp.OpenTerminals) != 0 || len(stamp.OpenExecutions) != 0) {
			return c.rejectDelete(record, report, "sandbox_busy")
		}
		if !report.Clean && stamp.checkID(record.ID, report) != d.CheckID {
			return c.rejectDelete(record, report, "workspace_not_clean")
		}
	}
	lifecycle := record.Lifecycle.Clone()
	report, truncated := boundedCloseReport(report, closeReportLimit)
	lifecycle.Delete.Report = report
	lifecycle.Delete.ReportTruncated = truncated
	if !report.Clean && !d.Force && d.CheckID == "" {
		return c.rejectDelete(record, report, "workspace_not_clean")
	}
	lifecycle.Delete.Step = StepDeleteResources
	status := StateDeleting
	return c.commitAndNotify(record, d.OperationID, LifecyclePatch{Status: &status, Lifecycle: immediate(lifecycle, c.now)})
}

func (c *Controller) rejectDelete(record Record, report CloseReport, reason string) error {
	lifecycle := record.Lifecycle.Clone()
	d := lifecycle.Delete
	report, truncated := boundedCloseReport(report, closeReportLimit)
	lifecycle.Delete.Report = report
	lifecycle.Delete.ReportTruncated = truncated
	lifecycle.Delete.Step = StepReopenAdmission
	lifecycle.LastDeleteResult = &DeleteResult{OperationID: d.OperationID, Outcome: "rejected", Reason: reason, Report: &report, ReportTruncated: truncated, CompletedAt: c.now().UTC()}
	err := c.commitAndNotify(record, d.OperationID, LifecyclePatch{Lifecycle: immediate(lifecycle, c.now)})
	if err == nil {
		c.audit(LifecycleObservation{Action: "delete_rejected", SessionID: record.ID, OperationID: d.OperationID, Reason: reason, Outcome: "rejected"})
	}
	return err
}

func (c *Controller) reopenAfterRejection(record Record) error {
	d := record.Lifecycle.Delete
	if record.RuntimeProtocol == appRuntime.AgentProtocolV1 {
		ctx, cancel := context.WithTimeout(c.ctx, 10*time.Second)
		err := c.actions.openRuntimeAdmission(ctx, record)
		cancel()
		if err != nil {
			return c.retry(record, d.OperationID, StepReopenAdmission, err)
		}
	}
	lifecycle := record.Lifecycle.Clone()
	lifecycle.Delete = nil
	next := c.now().UTC().Add(10 * time.Second)
	lifecycle.NextAttemptAt = &next
	status := StateReady
	_, applied, err := c.commit(record, d.OperationID, LifecyclePatch{Status: &status, Lifecycle: lifecycle})
	if err == nil && applied {
		c.actions.resumeAfterDeletion(record)
	}
	return err
}

func (c *Controller) deleteResources(record Record) error {
	d := record.Lifecycle.Delete
	if record.Lifecycle.Provision.UncertainStep != "" {
		settled, applied, err := c.settleCleanupUncertainty(record)
		if err != nil || !applied {
			return err
		}
		record = settled
	}
	if record.ContainerID == "" && record.Lifecycle.Provision.OperationID != "" && record.Lifecycle.Provision.Spec.Fingerprint != "" {
		started := time.Now()
		ctx, cancel := context.WithTimeout(c.ctx, 10*time.Second)
		observed, err := c.runtime.ObserveWorkspace(ctx, workspaceIdentity(record), operationIdentity(record, appRuntime.RoleWorkspace, ""))
		cancel()
		if err != nil || observed.Outcome == appRuntime.OutcomeUnknown {
			return c.retry(record, d.OperationID, StepDeleteResources, errors.Join(err, errors.New(observed.Reason)))
		}
		if observed.Outcome == appRuntime.OutcomeIdentityConflict || observed.Outcome == appRuntime.OutcomePermanentFailure {
			attrs := []slog.Attr{slog.String("resource_outcome", string(observed.Outcome))}
			if observed.Sandbox.ContainerID != "" {
				attrs = append(attrs, slog.String("observed_container_id", diagnostics.ID(observed.Sandbox.ContainerID)),
					slog.Bool("session_mismatch", observed.Sandbox.SessionID != record.ID),
					slog.Bool("role_mismatch", observed.Sandbox.Role != "" && observed.Sandbox.Role != appRuntime.RoleWorkspace),
					slog.Bool("operation_mismatch", observed.Sandbox.OperationID != record.Lifecycle.Provision.OperationID),
					slog.Bool("image_mismatch", record.Lifecycle.Provision.Spec.BaseImage != "" && observed.Sandbox.ImageID != record.Lifecycle.Provision.Spec.BaseImage),
					slog.Bool("spec_mismatch", observed.Sandbox.SpecFingerprint != record.Lifecycle.Provision.Spec.Fingerprint))
			}
			cause := diagnostics.At("delete_workspace_identity", "resource_validation_refused", started, errors.New(observed.Reason), attrs...)
			return c.failDelete(record, observed.Reason, cause)
		}
		if observed.Outcome == appRuntime.OutcomeConfirmed {
			id := observed.Sandbox.ContainerID
			updated, applied, commitErr := c.commit(record, d.OperationID, LifecyclePatch{ContainerID: &id, Lifecycle: immediate(record.Lifecycle, c.now)})
			if commitErr != nil {
				return commitErr
			}
			if applied {
				c.Notify(updated.ID)
			}
			return nil
		}
		// Pending means the stable resource does not exist. Because this
		// session key is serialized, no older create call can still publish it.
	}
	if !d.RequestedAt.IsZero() && record.Status != StateDeleting {
		// An explicit deletion retry may resume from StateFailed. Persist
		// StateDeleting again before the runtime can report a process exit.
		lifecycle := record.Lifecycle.Clone()
		if result := lifecycle.LastDeleteResult; result != nil && result.OperationID == d.OperationID {
			lifecycle.LastDeleteResult = nil
		}
		status := StateDeleting
		return c.commitAndNotify(record, d.OperationID, LifecyclePatch{Status: &status, Lifecycle: immediate(lifecycle, c.now)})
	}
	if c.prepareDeletion != nil && !d.RequestedAt.IsZero() {
		// Give the conversation engine a bounded chance to save the stop
		// before a process exit can trigger a restart.
		ctx, cancel := context.WithTimeout(c.ctx, deletionPreparationTimeout)
		err := c.prepareDeletion(ctx, record.OwnerID, record.ID)
		cancel()
		if err != nil {
			c.logger.Warn("continuing sandbox deletion without confirmed conversation stop", "session_id", diagnostics.ID(record.ID),
				"operation_id", diagnostics.ID(d.OperationID), "error", err)
		}
	}
	if record.ContainerID != "" {
		ctx, cancel := context.WithTimeout(c.ctx, 10*time.Second)
		err := c.sandbox.Delete(ctx, workspaceIdentity(record))
		cancel()
		if err != nil {
			return c.retry(record, d.OperationID, StepDeleteResources, err)
		}
	}
	if len(record.Lifecycle.Provision.Spec.ServiceSteps) != 0 {
		done, err := c.deleteServiceResources(record)
		if err != nil || !done {
			return err
		}
	}
	lifecycle := record.Lifecycle.Clone()
	lifecycle.Delete.Step = StepConfirmDeleted
	now := c.now().UTC()
	lifecycle.RuntimeStoppedAt = &now
	reachable := false
	return c.commitAndNotify(record, d.OperationID, LifecyclePatch{RuntimeReachable: &reachable, Lifecycle: immediate(lifecycle, c.now)})
}

func (c *Controller) failDelete(record Record, reason string, cause error) error {
	now := c.now().UTC()
	lifecycle := record.Lifecycle.Clone()
	op := lifecycle.Delete.OperationID
	lifecycle.LastDeleteResult = &DeleteResult{OperationID: op, Outcome: "failed", Reason: reason, CompletedAt: now}
	lifecycle.Provision.CleanupBlockedReason = "identity_conflict"
	next := now.Add(time.Minute)
	lifecycle.NextAttemptAt = &next
	cleanup := true
	status := StateFailed
	updated, applied, err := c.commit(record, op, LifecyclePatch{Status: &status, CleanupPending: &cleanup, Lifecycle: lifecycle})
	if err != nil {
		return errors.Join(cause, err)
	}
	if applied {
		c.actions.resumeAfterDeletion(record)
		(sandboxDiagnostics{logger: c.logger, window: &c.operationDiagnostics}).record(c.ctx, updated, sandboxOperation{ID: op, Step: string(StepDeleteResources), Started: time.Now(), Err: cause, Retry: true})
	}
	return err
}

// closeReportLimit bounds the JSON of a stored close report.
const closeReportLimit = 64 << 10

// BoundedCloseReport is a report bounded as a stored delete result is:
// flags and counts are kept and lists shortened, so truncation never makes
// a report clean.
func BoundedCloseReport(report CloseReport) (CloseReport, bool) {
	return boundedCloseReport(report, closeReportLimit)
}

func boundedCloseReport(report CloseReport, limit int) (CloseReport, bool) {
	encoded, _ := json.Marshal(report)
	size := len(encoded)
	if size <= limit {
		return report, false
	}
	// Keep safety-relevant booleans/counts and a bounded prefix for operator
	// diagnostics. Truncation can never turn a dirty report into clean.
	// Entries leave from the end of each list, the lists in this order,
	// until the JSON fits. The size is kept by subtraction, each entry
	// encoded once: a report of many short names costs one pass.
	for _, list := range []*[]string{&report.IgnoredFiles, &report.UntrackedFiles, &report.ModifiedFiles, &report.LocalCommits, &report.Stashes} {
		for len(*list) > 0 && size > limit {
			last := len(*list) - 1
			entry, _ := json.Marshal((*list)[last])
			size -= len(entry)
			if last > 0 {
				size-- // its comma
			}
			*list = (*list)[:last]
		}
		if size <= limit {
			return report, true
		}
	}
	return report, true
}

func (c *Controller) confirmDeleted(record Record) error {
	d := record.Lifecycle.Delete
	now := c.now().UTC()
	lifecycle := record.Lifecycle.Clone()
	lifecycle.LastDeleteResult = &DeleteResult{OperationID: d.OperationID, Outcome: "deleted", CompletedAt: now}
	lifecycle.Delete = nil
	lifecycle.Provision.CleanupBlockedReason = ""
	lifecycle.Retry = RetryState{}
	lifecycle.NextAttemptAt = nil
	if lifecycle.Provision.Spec.Fingerprint != "" {
		next := now.Add(time.Minute)
		lifecycle.NextAttemptAt = &next
	}
	status := StateDeleted
	cleanup := false
	reachable := false
	empty := ""
	// Keep the last container identity in the tombstone. It is required to
	// recognize a late create result without ever adopting another resource.
	_, applied, err := c.commit(record, d.OperationID, LifecyclePatch{Status: &status, Failure: &empty, CleanupPending: &cleanup, RuntimeReachable: &reachable, ReleaseNamespace: true, Lifecycle: lifecycle})
	if err == nil && applied {
		c.actions.resumeAfterDeletion(record)
		(sandboxDiagnostics{logger: c.logger, window: &c.operationDiagnostics}).record(c.ctx, record, sandboxOperation{ID: d.OperationID, Step: string(StepConfirmDeleted), Started: time.Now(), Err: nil, Retry: false})
		c.audit(LifecycleObservation{Action: "delete_completed", SessionID: record.ID, OperationID: d.OperationID, Outcome: "deleted"})
	}
	return err
}

// observeDeletionTombstone closes the final ambiguity window for a workspace
// create whose response arrived after deletion. Only the stable identity of
// the original provisioning operation is eligible; foreign resources are
// retained and reported.
func (c *Controller) observeDeletionTombstone(record Record) error {
	if record.Lifecycle.NextAttemptAt == nil || record.Lifecycle.Provision.Spec.Fingerprint == "" {
		return nil
	}
	ctx, cancel := context.WithTimeout(c.ctx, 10*time.Second)
	observed, err := c.runtime.ObserveWorkspace(ctx, workspaceIdentity(record), operationIdentity(record, appRuntime.RoleWorkspace, ""))
	cancel()
	if err != nil || observed.Outcome == appRuntime.OutcomeUnknown {
		return c.retry(record, record.Lifecycle.Provision.OperationID, StepConfirmDeleted, errors.Join(err, errors.New(observed.Reason)))
	}
	lifecycle := record.Lifecycle.Clone()
	if observed.Outcome == appRuntime.OutcomeIdentityConflict || observed.Outcome == appRuntime.OutcomePermanentFailure {
		lifecycle.NextAttemptAt = nil
		_, _, commitErr := c.commit(record, record.Lifecycle.Provision.OperationID, LifecyclePatch{Lifecycle: lifecycle})
		c.audit(LifecycleObservation{Action: "lifecycle_identity_conflict", SessionID: record.ID, OperationID: record.Lifecycle.Provision.OperationID, Step: string(StepConfirmDeleted), Reason: "late_workspace_identity_conflict", Outcome: "preserved"})
		return commitErr
	}
	if observed.Outcome == appRuntime.OutcomePending {
		if len(record.Lifecycle.Provision.Spec.ServiceSteps) != 0 {
			if err := c.cleanupTombstoneServices(record); err != nil {
				return c.retry(record, record.Lifecycle.Provision.OperationID, StepConfirmDeleted, err)
			}
		}
		// A canceled Docker request can outlive its client and commit after an
		// earlier negative observation. Keep a sparse durable tombstone watch;
		// an elapsed process-local timeout is not proof that the daemon can no
		// longer publish the stable workspace name.
		next := c.now().UTC().Add(10 * time.Minute)
		lifecycle.NextAttemptAt = &next
		_, _, commitErr := c.commit(record, record.Lifecycle.Provision.OperationID, LifecyclePatch{Lifecycle: lifecycle})
		return commitErr
	}
	if observed.Outcome != appRuntime.OutcomeConfirmed {
		return c.retry(record, record.Lifecycle.Provision.OperationID, StepConfirmDeleted, errors.New(observed.Reason))
	}
	deleteCtx, deleteCancel := context.WithTimeout(c.ctx, 10*time.Second)
	err = c.sandbox.Delete(deleteCtx, observed.Sandbox)
	deleteCancel()
	if err != nil {
		return c.retry(record, record.Lifecycle.Provision.OperationID, StepConfirmDeleted, err)
	}
	next := c.now().UTC().Add(time.Minute)
	lifecycle.NextAttemptAt = &next
	_, _, err = c.commit(record, record.Lifecycle.Provision.OperationID, LifecyclePatch{Lifecycle: lifecycle})
	return err
}

func (c *Controller) commitAndNotify(record Record, op string, patch LifecyclePatch) error {
	updated, applied, err := c.commit(record, op, patch)
	if applied {
		c.Notify(updated.ID)
	}
	return err
}
