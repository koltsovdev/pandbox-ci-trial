package session

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"time"

	"github.com/koltsovdev/pandbox/internal/projectsetup"
	appRuntime "github.com/koltsovdev/pandbox/internal/runtime"
)

func npmCacheOwner(record Record) string {
	if p := record.Lifecycle.ProjectPreparation; p != nil && record.RepositoryID != "" && p.Spec.Mode == "auto" {
		return record.OwnerID
	}
	return ""
}
func (c *Controller) saveProject(record Record, p projectsetup.Preparation, delay time.Duration) error {
	l := record.Lifecycle.Clone()
	l.ProjectPreparation = &p
	next := c.now().UTC().Add(delay)
	l.NextAttemptAt = &next
	return c.commitAndNotify(record, "", LifecyclePatch{Lifecycle: l})
}
func (c *Controller) projectFailed(record Record, p projectsetup.Preparation, code string) error {
	now := c.now().UTC()
	p.State = "failed"
	p.Phase = "failed"
	p.ReasonCode = code
	p.Message = projectFailureMessage(code)
	p.FinishedAt = &now
	p.LastConfirmedAt = &now
	p.ContextConfirmed = false
	p.ContextPayload = nil
	p.ContextRevision++
	p.CacheMaintenancePending = p.Spec.Mode == "auto"
	c.projectEvent(record, p, "project_setup_failed")
	return c.saveProject(record, p, time.Second)
}
func projectFailureMessage(code string) string {
	switch code {
	case "setup_method_unsupported":
		return "The repository uses an unsupported package manager. Use a root-level npm project."
	case "setup_manifest_invalid":
		return "The root package manifest is invalid. Correct package.json before creating a sandbox."
	case "npm_lock_inconsistent":
		return "The package manifest and lockfile do not agree. Update and commit the lockfile."
	case "npm_registry_unauthorized":
		return "The package registry rejected authorization. Review the repository npm configuration."
	case "npm_unavailable":
		return "The selected environment does not provide npm."
	case "setup_directory_invalid":
		return "The setup directory must resolve inside the repository checkout."
	case "setup_deadline_exceeded":
		return "Project setup exceeded its fixed attempt deadline."
	case "setup_outcome_unknown":
		return "The runtime could not confirm the setup outcome. Inspect the retained workspace before retrying."
	case "setup_feature_unavailable":
		return "This image does not provide project preparation. Create a new Sandbox with a freshly prepared profile."
	case "ENOSPC":
		return "Project setup ran out of disk space."
	case "EACCES":
		return "Project setup encountered a permission error."
	default:
		return "Could not prepare project dependencies. Cancel this sandbox and check the repository configuration."
	}
}
func (c *Controller) projectEvent(record Record, p projectsetup.Preparation, event string) {
	c.logger.Info("project preparation", "event", event, "sandbox_id", record.ID, "operation_id", p.OperationID, "generation", p.Generation, "artifact_id", record.Lifecycle.Provision.Spec.BaseImage, "profile_revision", record.ProfileRevision, "phase", p.Phase, "path", p.Inputs.WorkingDirectory, "uid", 1000, "gid", 1000, "duration_ms", projectDuration(p, c.now().UTC()), "outcome", p.State, "reason_code", p.ReasonCode)
}
func (c *Controller) advanceProject(record Record) error {
	p := record.Lifecycle.ProjectPreparation
	if p == nil || record.Status != StateReady {
		return nil
	}
	value := p.Clone()
	now := c.now().UTC()
	if value.Deadline == nil && !value.ContextConfirmed && !value.RefreshingAPIContext() && value.State != "failed" {
		deadline := now.Add(projectsetup.AttemptBudget)
		if value.Generation == 1 {
			deadline = minTime(deadline, record.Lifecycle.Provision.Deadline)
		}
		value.Deadline = &deadline
		value.StartedAt = &now
		return c.saveProject(record, value, 0)
	}
	if value.State == "failed" {
		return c.materializeFailedAPIContext(record, value)
	}
	// The attempt deadline bounds the first context publication only. Republishing
	// edited API metadata to a prepared Sandbox must never fail its preparation.
	incomplete := value.State == "pending" || value.State == "running" || value.Complete() && !value.ContextConfirmed && !value.RefreshingAPIContext()
	if value.Deadline != nil && !now.Before(*value.Deadline) && incomplete {
		// Failure publication does not assert that an unresponsive execution stopped.
		// Its frozen runtime timeout and force deletion retain process ownership.
		return c.projectFailed(record, value, "setup_deadline_exceeded")
	}
	agent, ok := c.sandbox.(appRuntime.AgentRuntime)
	if !ok {
		return c.projectFailed(record, value, "setup_feature_unavailable")
	}
	rpcDeadline := now.Add(8 * time.Second)
	if incomplete && value.Deadline != nil {
		rpcDeadline = minTime(rpcDeadline, *value.Deadline)
	}
	ctx, cancel := context.WithDeadline(c.ctx, rpcDeadline)
	defer cancel()
	sandbox := workspaceIdentity(record)
	identity, err := appRuntime.ProcessIdentity(ctx, agent, sandbox)
	if err != nil {
		return err
	}
	value.FeatureAvailable = true
	if value.State == "pending" {
		inputs, err := appRuntime.InspectProjectInputs(ctx, agent, sandbox, value.Spec)
		if err != nil {
			var fault *appRuntime.AgentError
			if errors.As(err, &fault) && !fault.Retryable {
				return c.projectFailed(record, value, fault.Code)
			}
			return err
		}
		if value.Generation == 1 && record.Lifecycle.Provision.Spec.Preparation.Commit != "" && inputs.Commit != record.Lifecycle.Provision.Spec.Preparation.Commit {
			return c.projectFailed(record, value, "checkout_receipt_invalid")
		}
		value.Inputs = inputs
		value.OperationID = fmt.Sprintf("project-%s-%d", record.ID, value.Generation)
		value.ExecutionID = value.OperationID
		value.State = "running"
		value.Phase = "accepted"
		value.ContextConfirmed = false
		value.ContextPayload = nil
		value.ContextRevision++
		encoded, _ := json.Marshal(struct {
			Spec                   projectsetup.Spec
			Inputs                 projectsetup.Inputs
			ProfileDigest, ImageID string
			Generation             int64
			Deadline               time.Time
		}{value.Spec, inputs, record.RuntimeProfile.Digest, record.SandboxImage, value.Generation, *value.Deadline})
		sum := sha256.Sum256(encoded)
		value.Fingerprint = hex.EncodeToString(sum[:])
		c.projectEvent(record, value, "project_setup_accepted")
		return c.saveProject(record, value, 0)
	}
	if value.State == "canceling" && value.ExecutionID == "" {
		value.State = "canceled"
		value.ContextConfirmed = false
		value.ContextPayload = nil
		value.ContextRevision++
		value.FinishedAt = &now
		value.LastConfirmedAt = &now
		return c.saveProject(record, value, 0)
	}
	if value.State == "running" && value.Phase == "accepted" && !value.ContextConfirmed {
		return c.materializeProjectContext(ctx, agent, sandbox, record, value, identity.InstallationID)
	}
	if value.State == "running" || value.State == "canceling" {
		expired := value.Deadline != nil && !now.Before(*value.Deadline)
		execution, inspectErr := appRuntime.InspectManagedExecution(ctx, agent, sandbox, value.ExecutionID)
		missing := appRuntime.IsAgentError(inspectErr, "execution_not_found")
		if inspectErr != nil && !missing {
			return inspectErr
		}
		completedInBudget := execution.FinishedAt != nil && value.Deadline != nil && !execution.FinishedAt.After(*value.Deadline) && (execution.Status == "succeeded" || execution.Status == "failed")
		if value.State == "canceling" || (expired && !completedInBudget) {
			if missing || execution.Status == "running" || execution.Status == "dispatching" || execution.Status == "canceling" {
				// Cancellation is confirmed by inspection, never by an RPC acknowledgement alone.
				var reply appRuntime.ProjectReply
				err = appRuntime.CallAgent(ctx, agent, sandbox, map[string]any{"type": "execution.cancel", "request_id": appRuntime.NewRequestID("project-cancel"), "runtime_incarnation": sandbox.RuntimeIncarnation, "execution_id": value.ExecutionID, "spec_fingerprint": value.Fingerprint}, &reply)
				if err != nil {
					return err
				}
				return c.saveProject(record, value, time.Second)
			}
			if expired {
				return c.projectFailed(record, value, "setup_deadline_exceeded")
			}
			value.State = "canceled"
			value.Phase = "canceled"
			value.CacheMaintenancePending = value.Spec.Mode == "auto"
			value.FinishedAt = &now
			value.LastConfirmedAt = &now
			value.ContextConfirmed = false
			value.ContextPayload = nil
			value.ContextRevision++
			c.projectEvent(record, value, "project_setup_canceled")
			return c.saveProject(record, value, time.Second)
		}
		if missing {
			if value.Phase != "accepted" {
				return c.projectFailed(record, value, "setup_outcome_unknown")
			}
			encoded, _ := json.Marshal(struct {
				Spec   projectsetup.Spec   `json:"spec"`
				Inputs projectsetup.Inputs `json:"inputs"`
			}{value.Spec, value.Inputs})
			// The stable ID and fingerprint were committed before this one dispatch boundary.
			request := appRuntime.RunRequest{Argv: []string{"/usr/local/bin/node", "/opt/pandbox/runtime/project-preparation.mjs", "prepare", string(encoded)}, WorkingDir: "/workspace/repo", Timeout: value.Deadline.Sub(now)}
			_, err = appRuntime.EnsureManagedExecution(ctx, agent, sandbox, value.ExecutionID, value.Fingerprint, request)
			if err != nil {
				var fault *appRuntime.AgentError
				if errors.As(err, &fault) && fault.Acceptance == appRuntime.AgentAcceptanceRejectedBeforeAcceptance && !fault.Retryable {
					return c.projectFailed(record, value, fault.Code)
				}
				// Unknown delivery remains accepted: exact-ID read-back is the next action.
				return err
			}
			value.Phase = "installing"
			c.projectEvent(record, value, "project_setup_started")
			return c.saveProject(record, value, time.Second)
		}
		if execution.Status == "running" || execution.Status == "dispatching" || execution.Status == "canceling" {
			return c.saveProject(record, value, time.Second)
		}
		value.ExitCode = execution.ExitCode
		result, resultErr := appRuntime.ProjectPreparationResult(ctx, agent, sandbox, value.ExecutionID, value.Fingerprint)
		if resultErr != nil {
			return resultErr
		}
		if execution.Status != "succeeded" || execution.ExitCode == nil || *execution.ExitCode != 0 {
			code := result.ReasonCode
			if code == "" {
				code = "setup_command_failed"
			}
			return c.projectFailed(record, value, code)
		}
		if result.Inputs != value.Inputs {
			return c.projectFailed(record, value, "setup_result_invalid")
		}
		if result.CacheScope == "owner" {
			c.projectEvent(record, value, "download_cache_used")
		} else if result.CacheScope == "workspace" {
			c.projectEvent(record, value, "download_cache_missed")
		}
		value.CacheMaintenancePending = result.CacheMaintenance == "deferred"
		if result.CacheMaintenance == "deferred" {
			c.projectEvent(record, value, "download_cache_maintenance_deferred")
		}
		value.FinalInputs = result.FinalInputs
		value.State = "succeeded"
		if value.Inputs.Action == "not_applicable" {
			value.State = "not_applicable"
		}
		value.Phase = "complete"
		value.BrowserPath = result.BrowserPath
		value.FinishedAt = &now
		value.LastConfirmedAt = &now
		value.ContextConfirmed = false
		value.ContextPayload = nil
		value.ContextRevision++
		c.projectEvent(record, value, "project_setup_completed")
		return c.saveProject(record, value, 0)
	}
	if value.ContextConfirmed && value.CacheMaintenancePending {
		confirmed, e := appRuntime.MaintainProjectCache(ctx, agent, sandbox)
		if e != nil {
			return e
		}
		value.CacheMaintenancePending = !confirmed
		return c.saveProject(record, value, 30*time.Second)
	}
	return c.materializeProjectContext(ctx, agent, sandbox, record, value, identity.InstallationID)
}

func (c *Controller) materializeProjectContext(ctx context.Context, agent appRuntime.AgentRuntime, sandbox appRuntime.Sandbox, record Record, value projectsetup.Preparation, installation string) error {
	if err := c.refreshAPIContext(ctx, record, &value); err != nil {
		return err
	}
	if !value.ContextConfirmed {
		if value.ContextRevision < 1 {
			value.ContextRevision = 1
		}
		var dto appRuntime.EnvironmentContext
		if len(value.ContextPayload) == 0 {
			dto = projectContext(record, value, installation)
			var e error
			dto.APIConnections, e = c.apiContext(ctx, record)
			if e != nil {
				return e
			}
			payload, e := json.Marshal(dto)
			if e != nil {
				return e
			}
			value.ContextPayload = payload
			return c.saveProject(record, value, 0)
		}
		if e := json.Unmarshal(value.ContextPayload, &dto); e != nil {
			return e
		}
		guide, err := appRuntime.MaterializeEnvironmentContext(ctx, agent, sandbox, dto)
		if err != nil {
			return err
		}
		value.ContextConfirmed, value.EnvironmentGuide = true, guide
		c.projectEvent(record, value, "environment_context_materialized")
		if value.Complete() {
			c.projectEvent(record, value, "agent_context_available")
		}
		return c.saveProject(record, value, 0)
	}
	return nil
}
func projectContext(record Record, p projectsetup.Preparation, installation string) appRuntime.EnvironmentContext {
	workspace := "/workspace/repo"
	setupMode, setupDirectory := p.Inputs.Action, p.Inputs.WorkingDirectory
	if record.RepositoryID == "" || record.Checkout != nil {
		workspace, setupMode, setupDirectory = "/workspace", "not_applicable", "/workspace"
	}
	dto := appRuntime.EnvironmentContext{Version: 1, Revision: p.ContextRevision, SandboxID: record.ID, InstallationID: installation, ProfileRevision: record.ProfileRevision, ImageID: record.SandboxImage, Workspace: workspace, SetupMode: setupMode, SetupDirectory: setupDirectory, Preparation: p, BrowserPath: p.BrowserPath, Tools: []appRuntime.ContextTool{}, Services: []appRuntime.ContextService{}}
	for _, access := range record.Lifecycle.Provision.Spec.Preparation.GitAccess {
		dto.GitAccess = append(dto.GitAccess, appRuntime.ContextGitAccess{Source: access.Source, Host: access.Host, CLI: access.CLI})
	}
	if identity := record.Lifecycle.Provision.Spec.Preparation.GitIdentity; identity != nil {
		dto.GitIdentity = &appRuntime.ContextGitIdentity{Name: identity.Name, Email: identity.Email}
	}
	if record.Environment != nil {
		dto.Platform = record.Environment.Platform
		for _, tool := range record.Environment.Tools {
			command := tool.ID
			switch command {
			case "gitlab-cli":
				command = "glab"
			case "github-cli":
				command = "gh"
			}
			dto.Tools = append(dto.Tools, appRuntime.ContextTool{Command: command, Version: tool.Version})
			if tool.ID == "node" {
				for _, name := range []string{"npm", "npx"} {
					dto.Tools = append(dto.Tools, appRuntime.ContextTool{Command: name, ProvidedBy: "node " + tool.Version})
				}
			}
		}
		if record.Environment.Browser != nil {
			dto.Tools = append(dto.Tools, appRuntime.ContextTool{Command: "playwright", Version: record.Environment.Browser.Version})
		}
		settings := serviceConnectionSettings(record.Environment.Services)
		for _, service := range record.Environment.Services {
			variable := map[string]string{"mongo": "MONGO_URL", "postgres": "DATABASE_URL", "redis": "REDIS_URL"}[service.ID]
			endpoint := ""
			if parsed, e := url.Parse(settings[variable]); e == nil {
				endpoint = parsed.Host
			}
			// A snapshot taken when this context is published; a later retry
			// or recovery does not rewrite it.
			health := "not_observed"
			observed := ""
			for _, step := range record.Lifecycle.Provision.Spec.ServiceSteps {
				if step.ID == service.ID && step.Ready {
					health = step.Health
					if !step.ObservedAt.IsZero() {
						observed = step.ObservedAt.UTC().Format(time.RFC3339)
					}
				} else if step.ID == service.ID && failedAtStart(step) {
					health = step.Health
					if step.StartFailure != nil {
						observed = step.StartFailure.At.UTC().Format(time.RFC3339)
					}
				}
			}
			dto.Services = append(dto.Services, appRuntime.ContextService{ID: service.ID, Version: service.Version, Endpoint: endpoint, ConnectionVariable: variable, State: health, ObservedAt: observed})
		}
	}
	return dto
}

func workspaceEnsureStep(spec FrozenProvisionSpec) LifecycleStep {
	if spec.DownloadCacheOwner != "" {
		return StepEnsureDownloadCache
	}
	return StepEnsureWorkspace
}
func (c *Controller) ensureProjectCache(record Record) error {
	adapter, ok := c.sandbox.(interface {
		EnsureDownloadCache(context.Context, string) error
	})
	if !ok {
		return c.fail(record, record.Lifecycle.Provision.OperationID, "npm download cache is unavailable")
	}
	ctx, cancel := c.provisionContext(record, 8*time.Second)
	defer cancel()
	if err := adapter.EnsureDownloadCache(ctx, record.Lifecycle.Provision.Spec.DownloadCacheOwner); err != nil {
		return c.retry(record, record.Lifecycle.Provision.OperationID, StepEnsureDownloadCache, err)
	}
	l := record.Lifecycle.Clone()
	l.Provision.Step = StepEnsureWorkspace
	return c.continueNow(record, l.Provision.OperationID, l)
}

func projectDuration(p projectsetup.Preparation, now time.Time) int64 {
	if p.StartedAt == nil {
		return 0
	}
	if p.FinishedAt != nil {
		now = *p.FinishedAt
	}
	return max(int64(0), now.Sub(*p.StartedAt).Milliseconds())
}
