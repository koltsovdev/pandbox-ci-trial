package tools

import (
	"encoding/json"

	"github.com/koltsovdev/pandbox/internal/artifact"
	"github.com/koltsovdev/pandbox/internal/diagnostics"
	"github.com/koltsovdev/pandbox/internal/environment"
)

const (
	CapabilityEvidenceVersion = 2
	CodexProbeProfileV1       = "codex-managed-auth-v1"
	CodexProbeProfileV2       = "codex-managed-auth-v2"
	CodexProbeProfileV3       = "codex-managed-auth-v3"
	CodexObserverContractV1   = "codex-app-server-v1"
	CodexObserverProviderV1   = "proxy-v1"

	CapabilityVerified    = "verified"
	CapabilityUnsupported = "unsupported"
	CapabilityUnverified  = "unverified"
	CapabilityProbeError  = "probe_error"
)

// CapabilityResult is behavioral evidence for one role. Unsupported is only
// valid for a demonstrated contract violation; an unavailable harness is a
// retryable probe_error and must never become a release denylist.
type ProbeDiagnostic struct {
	Role          string               `json:"role"`
	Stage         string               `json:"stage"`
	ExitCode      *int                 `json:"exit_code"`
	Signal        string               `json:"signal"`
	Timeout       bool                 `json:"timeout"`
	ElapsedMS     int64                `json:"elapsed_ms"`
	RunnerUID     *int                 `json:"runner_uid"`
	RequestedUID  *int                 `json:"requested_uid"`
	StderrCodes   []string             `json:"stderr_codes,omitempty"`
	StderrModules []string             `json:"stderr_modules,omitempty"`
	Failure       *diagnostics.Failure `json:"failure,omitempty"`
}
type CapabilityResult struct {
	Diagnostic       *ProbeDiagnostic `json:"diagnostic,omitempty" bson:"-"`
	Status           string           `json:"status" bson:"status"`
	ReasonCode       string           `json:"reason_code,omitempty" bson:"reason_code,omitempty"`
	AdapterContract  string           `json:"adapter_contract,omitempty" bson:"adapter_contract,omitempty"`
	MetadataProvider string           `json:"metadata_provider,omitempty" bson:"metadata_provider,omitempty"`
}

type CodexCapabilityReport struct {
	ManagedExec CapabilityResult `json:"managed_exec" bson:"managed_exec"`
	PlainTUI    CapabilityResult `json:"plain_tui" bson:"plain_tui"`
	AppServer   CapabilityResult `json:"app_server" bson:"app_server"`
	Observer    CapabilityResult `json:"observer" bson:"observer"`
	AuthOwner   CapabilityResult `json:"auth_owner" bson:"auth_owner"`
}

// ArtifactEvidence is deliberately tied to the immutable build identity. The
// same CLI version built for another base/platform/profile is not covered.
type ArtifactEvidence struct {
	SchemaVersion          int                    `json:"schema_version"`
	Kind                   string                 `json:"kind,omitempty"`
	EnvironmentFingerprint string                 `json:"environment_fingerprint,omitempty"`
	BuildContract          string                 `json:"build_contract,omitempty"`
	RuntimeIdentity        string                 `json:"runtime_identity,omitempty"`
	LocalImage             artifact.LocalImage    `json:"local_image"`
	Image                  string                 `json:"image"`
	BuildKey               string                 `json:"build_key"`
	Platform               string                 `json:"platform"`
	BaseImage              string                 `json:"base_image"`
	RecipeRevision         string                 `json:"recipe_revision"`
	SourceIdentity         string                 `json:"source_identity"`
	SourceIntegrity        string                 `json:"source_integrity"`
	BuildInputDigest       string                 `json:"build_input_digest"`
	Tool                   string                 `json:"tool"`
	Version                string                 `json:"version"`
	ProbeProfile           string                 `json:"probe_profile,omitempty"`
	Workspace              *WorkspaceVerification `json:"workspace_verification,omitempty"`
	Codex                  *CodexCapabilityReport `json:"codex,omitempty"`
}

func ParseArtifactEvidence(raw string) (ArtifactEvidence, error) {
	var evidence ArtifactEvidence
	err := json.Unmarshal([]byte(raw), &evidence)
	return evidence, err
}

func capabilityVerified(result CapabilityResult) bool { return result.Status == CapabilityVerified }

func capabilityReportNeedsRetry(report *CodexCapabilityReport) bool {
	if report == nil {
		return false
	}
	return report.ManagedExec.Status == CapabilityProbeError || report.PlainTUI.Status == CapabilityProbeError ||
		report.AppServer.Status == CapabilityProbeError || report.Observer.Status == CapabilityProbeError || report.AuthOwner.Status == CapabilityProbeError
}

// CapabilityReportNeedsRetry is used by durable stores when publishing typed
// evidence. Keeping this predicate beside the report contract prevents storage
// adapters from inventing a second interpretation of probe_error.
func CapabilityReportNeedsRetry(report *CodexCapabilityReport) bool {
	return capabilityReportNeedsRetry(report)
}

func applyCodexEnvironmentBinding(resolution *environment.Resolution, proof ArtifactEvidence) {
	if proof.Codex == nil || !capabilityVerified(proof.Codex.PlainTUI) {
		return
	}
	resolution.CodexCapabilityEvidence = proof.ProbeProfile
	if capabilityVerified(proof.Codex.Observer) && capabilityVerified(proof.Codex.AppServer) {
		resolution.CodexAdapterContract = proof.Codex.Observer.AdapterContract
		resolution.CodexMetadataProvider = proof.Codex.Observer.MetadataProvider
	} else {
		resolution.CodexMetadataProvider = "legacy-process-v1"
	}
}
