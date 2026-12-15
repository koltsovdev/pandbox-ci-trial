package tools

import (
	"errors"
	"strings"
	"time"
)

const ArtifactMaxAttempts int64 = 3
const ArtifactCycleBudget = 62 * time.Minute
const ArtifactRetryCooldown = 30 * time.Second
const ArtifactVerificationTimeout = 30 * time.Second

type ArtifactProgress struct {
	Stage          string    `bson:"stage" json:"stage"`
	StageStartedAt time.Time `bson:"stage_started_at" json:"stage_started_at"`
	LastProgressAt time.Time `bson:"last_progress_at" json:"last_progress_at"`
	Revision       int64     `bson:"revision" json:"revision"`
}
type WorkerCondition struct {
	Identity   string       `bson:"identity" json:"identity"`
	Status     string       `bson:"status" json:"status"`
	ObservedAt time.Time    `bson:"observed_at" json:"observed_at"`
	ValidUntil time.Time    `bson:"valid_until" json:"valid_until"`
	Code       string       `bson:"code,omitempty" json:"code,omitempty"`
	Class      FailureClass `bson:"class,omitempty" json:"class,omitempty"`
	Message    string       `bson:"message,omitempty" json:"message,omitempty"`
}

func (c *WorkerCondition) PublicAt(now time.Time) *WorkerCondition {
	if c == nil {
		return nil
	}
	out := *c
	if !now.Before(out.ValidUntil) {
		out.Status = "unknown"
	}
	return &out
}

func classifyArtifactExecution(err error, output []byte, stage string, contextErr error) error {
	var classified *ClassifiedError
	if errors.As(err, &classified) {
		return err
	}
	message := strings.ToLower(string(output))
	result := &ClassifiedError{Class: FailureBuild, Code: "build_recipe_failed", Stage: stage, Message: "The image recipe could not be built.", Details: boundedCommandOutput(output), Err: err}
	registry := stage == "publisher_probe" || stage == "publishing" || stage == "digest_pull" || strings.Contains(message, "failed to push") || strings.Contains(message, "pushing layers") || strings.Contains(message, "pushing manifest")
	if strings.Contains(message, "no space left on device") || strings.Contains(message, "enospc") {
		result.Class = FailureConfiguration
		result.Code = "artifact_storage_full"
		result.Message = "Docker storage is full. Restore free space before retrying preparation."
	} else if strings.Contains(message, "permission denied") || strings.Contains(message, "status code 403") || strings.Contains(message, "forbidden") {
		result.Class = FailureConfiguration
		result.Code = "artifact_operation_denied"
		result.Message = "Docker denied the required local image operation."
	} else if registry && (strings.Contains(message, "x509:") || strings.Contains(message, "certificate") || strings.Contains(message, "tls: failed")) {
		result.Class = FailureConfiguration
		result.Code = "registry_tls_failed"
		result.Message = "The image registry certificate could not be verified."
	} else if registry && (strings.Contains(message, "unauthorized") || strings.Contains(message, "authentication required") || strings.Contains(message, "denied") || strings.Contains(message, "status code 401") || strings.Contains(message, "status code 403")) {
		result.Class = FailureConfiguration
		result.Code = "registry_auth_failed"
		result.Message = "The image registry rejected publication credentials."
	} else if buildxDependencyFailure(output) {
		result.Class = FailureInfrastructure
		result.Code = "build_dependency_unavailable"
		result.Message = "A build dependency is unavailable."
		if registry {
			result.Code = "registry_unavailable"
			result.Message = "The image registry is unavailable."
		}
	} else if requiredCapabilityUnsupported(output) {
		result.Class = FailureCompatibility
		result.Code = "required_contract_unsupported"
		result.Stage = "capability_probe"
		result.Message = "The selected tool does not support the required runtime contract."
	} else if capabilityProbeUnavailable(output) {
		result.Class = FailureInfrastructure
		result.Code = "capability_probe_unavailable"
		result.Stage = "capability_probe"
		result.Message = "The capability check could not be completed."
	} else if contextErr != nil {
		result.Class = FailureInfrastructure
		result.Code = "builder_interrupted"
		result.Message = "The image operation exceeded its time limit or was interrupted."
		result.Err = contextErr
	} else if !strings.Contains(message, "did not complete successfully") && !strings.Contains(message, "failed to solve") {
		result.Code = "build_failure_unknown"
		result.Message = "The image build stopped without a confirmed cause."
	}
	return result
}

func classifyUpstreamCommand(err error, output []byte, stage, source string, contextErr error) error {
	if stage == "unit_install" && retryableMiseHTTP(miseHTTPCode(output)) {
		return &ClassifiedError{Class: FailureInfrastructure, Code: "unit_source_unavailable", Stage: stage, Source: source,
			Message: "The tool source did not provide the locked installation bytes.", Err: err}
	}
	result := classifyArtifactExecution(err, output, stage, contextErr)
	var classified *ClassifiedError
	if errors.As(result, &classified) && classified.Code == "build_dependency_unavailable" {
		message := strings.ToLower(string(output))
		if !strings.Contains(message, "docker daemon") && !strings.Contains(message, "error during connect") {
			classified.Source = source
		}
	}
	return result
}
