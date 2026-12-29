package runtime

import (
	"context"

	"github.com/koltsovdev/pandbox/internal/projectsetup"
)

type ProjectReply struct {
	AgentMessage
	FinalInputs      *projectsetup.Inputs `json:"final_inputs,omitempty"`
	Inputs           projectsetup.Inputs  `json:"inputs"`
	Revision         int64                `json:"revision"`
	BrowserPath      string               `json:"browser_path"`
	CacheScope       string               `json:"cache_scope"`
	CacheMaintenance string               `json:"cache_maintenance"`
	ReasonCode       string               `json:"reason_code"`
	Guide            string               `json:"guide"`
}

// environmentGuideLimit is the runtime's own bound on the guide it writes
// into the agents' instruction files.
const environmentGuideLimit = 1536

func (r *ProjectReply) AgentEnvelope() AgentMessage { return r.AgentMessage }
func InspectProjectInputs(ctx context.Context, runtime AgentRuntime, sandbox Sandbox, spec projectsetup.Spec) (projectsetup.Inputs, error) {
	var reply ProjectReply
	err := CallAgent(ctx, runtime, sandbox, map[string]any{"type": "project.inspect", "request_id": NewRequestID("project-inspect"), "runtime_incarnation": sandbox.RuntimeIncarnation, "spec": spec}, &reply)
	return reply.Inputs, err
}

type ContextAPIConnection struct {
	ID            string `json:"id"`
	Name          string `json:"name"`
	BaseURL       string `json:"base_url"`
	Documentation []byte `json:"documentation_base64"`
	Revision      int64  `json:"revision"`
}

type EnvironmentContext struct {
	APIConnections  []ContextAPIConnection   `json:"api_connections,omitempty"`
	Version         int                      `json:"version"`
	Revision        int64                    `json:"revision"`
	SandboxID       string                   `json:"sandbox_id"`
	InstallationID  string                   `json:"installation_id"`
	Platform        string                   `json:"platform"`
	ProfileRevision int64                    `json:"profile_revision"`
	ImageID         string                   `json:"image_id"`
	Workspace       string                   `json:"workspace"`
	Tools           []ContextTool            `json:"tools"`
	Services        []ContextService         `json:"services"`
	SetupMode       string                   `json:"setup_mode"`
	SetupDirectory  string                   `json:"setup_directory"`
	Preparation     projectsetup.Preparation `json:"preparation"`
	BrowserPath     string                   `json:"browser_path,omitempty"`
	// GitAccess is optional: older runtime agents ignore it, and older
	// persisted contexts render without the Git access line.
	GitAccess []ContextGitAccess `json:"git_access,omitempty"`
	// GitIdentity is optional like GitAccess: the author provisioning wrote
	// into the sandbox's global Git configuration.
	GitIdentity *ContextGitIdentity `json:"git_identity,omitempty"`
}

// ContextGitIdentity is the commit author and committer of the sandbox.
type ContextGitIdentity struct {
	Name  string `json:"name"`
	Email string `json:"email"`
}

// ContextGitAccess is one Git source whose credential provisioning actually
// materialized, with the authenticated source CLI if it is installed.
type ContextGitAccess struct {
	Source string `json:"source"`
	Host   string `json:"host"`
	CLI    string `json:"cli,omitempty"`
}
type ContextTool struct {
	Command    string `json:"command"`
	Version    string `json:"version,omitempty"`
	ProvidedBy string `json:"provided_by,omitempty"`
}
type ContextService struct {
	ID                 string `json:"id"`
	Version            string `json:"version"`
	Endpoint           string `json:"endpoint"`
	ConnectionVariable string `json:"connection_variable"`
	State              string `json:"state"`
	ObservedAt         string `json:"observed_at"`
}

// MaterializeEnvironmentContext publishes the context and returns the guide
// the runtime prepared for the agents' instruction files: "" from a runtime
// that does not return it, or for one beyond the limit.
func MaterializeEnvironmentContext(ctx context.Context, runtime AgentRuntime, sandbox Sandbox, value EnvironmentContext) (string, error) {
	var reply ProjectReply
	err := CallAgent(ctx, runtime, sandbox, map[string]any{"type": "environment.context", "request_id": NewRequestID("environment-context"), "runtime_incarnation": sandbox.RuntimeIncarnation, "context": value}, &reply)
	if err != nil || len(reply.Guide) > environmentGuideLimit {
		return "", err
	}
	return reply.Guide, nil
}

func ProjectPreparationResult(ctx context.Context, runtime AgentRuntime, sandbox Sandbox, id, fingerprint string) (ProjectReply, error) {
	var reply ProjectReply
	err := CallAgent(ctx, runtime, sandbox, map[string]any{"type": "project.result", "request_id": NewRequestID("project-result"), "runtime_incarnation": sandbox.RuntimeIncarnation, "execution_id": id, "fingerprint": fingerprint}, &reply)
	return reply, err
}

// MaintainProjectCache uses the bounded workspace helper during existing idle reconciliation.
// It is independent of project success and never delays ready-for-work publication.
func MaintainProjectCache(ctx context.Context, runtime AgentRuntime, sandbox Sandbox) (bool, error) {
	var reply ProjectReply
	err := CallAgent(ctx, runtime, sandbox, map[string]any{"type": "project.cache.maintain", "request_id": NewRequestID("cache-maintenance"), "runtime_incarnation": sandbox.RuntimeIncarnation}, &reply)
	return reply.CacheMaintenance == "confirmed", err
}
