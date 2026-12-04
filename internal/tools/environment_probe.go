package tools

import (
	"context"
	"errors"
	"github.com/koltsovdev/pandbox/internal/preparetrace"
	"time"

	"github.com/koltsovdev/pandbox/internal/artifact"
	"github.com/koltsovdev/pandbox/internal/environment"
)

// BindEnvironmentProbe verifies the exact artifact and derives the same
// capability binding used by the Worker when publishing a metadata refresh.
func BindEnvironmentProbe(req environment.ProbeRequest, desired environment.Resolution, a Artifact) (environment.Resolution, error) {
	if a.Kind != ArtifactWorkspaceEnvironment || a.Status != ArtifactReady || a.CleanupPending || a.Image != a.LocalImage.ImageID || a.EvictionRemoving() || a.Evicted() ||
		desired.EnvironmentFingerprint != req.Fingerprint || desired.WorkspaceBuildKey != req.Artifact.BuildKey ||
		a.BuildKey != req.Artifact.BuildKey || a.Generation != req.Artifact.Generation ||
		a.LocalImage != req.Artifact.LocalImage || a.BuildInputDigest != desired.BuildInputDigest {
		return environment.Resolution{}, errors.New("the workspace artifact no longer matches the candidate")
	}
	if err := validateBuildResult(a, a.Image, a.Evidence); err != nil {
		return environment.Resolution{}, err
	}
	proof, err := ParseArtifactEvidence(a.Evidence)
	if err != nil {
		return environment.Resolution{}, err
	}
	for _, tool := range desired.Tools {
		if tool.ID != "codex" {
			continue
		}
		if proof.Codex == nil || proof.Codex.PlainTUI.Status != CapabilityVerified {
			return environment.Resolution{}, errors.New("artifact has no verified Codex plain TUI capability")
		}
		applyCodexEnvironmentBinding(&desired, proof)
	}
	desired.WorkspaceImage = a.Image
	desired.LocalImage = a.LocalImage
	desired.ArtifactGeneration = a.Generation
	desired.PreparationOwner = req.Claimant
	desired.PreparationFence = req.Fence
	desired.PreparationTarget = req.Target()
	return desired, nil
}

func (w *Worker) confirmEnvironmentCandidate(ctx context.Context, repo environmentProfileWorkerRepository, profile environment.Profile, resolution environment.Resolution) (profilePublicationOutcome, error) {
	if w.config.EnvironmentProbe == nil {
		return profilePublicationUnconfirmed, errors.New("environment confirmation RPC is unavailable")
	}
	req := environment.ProbeRequest{
		ProfileID: profile.ID, OwnerID: profile.OwnerID, Revision: profile.Revision,
		Fingerprint: resolution.EnvironmentFingerprint,
		Artifact: artifact.Ref{
			BuildKey: resolution.WorkspaceBuildKey, Generation: resolution.ArtifactGeneration,
			LocalImage: resolution.LocalImage,
		},
	}
	target := req.Target()
	preparetrace.Stage(ctx, environment.StageSandboxConfirmation)
	preparetrace.Target(ctx, target, resolution.ArtifactGeneration)
	preparetrace.Record(ctx, preparetrace.Event{Event: "confirmation_target", BuildKey: resolution.WorkspaceBuildKey})
	if profilePreparationParked(profile, environment.SandboxConfirmationWorkStage, target) {
		preparetrace.Reason(ctx, "parked")
		return profilePublicationDeferred, nil
	}
	prepared, release, acquired, err := w.acquireProfilePreparation(ctx, profile.ID, environment.StageSandboxConfirmation)
	if err != nil {
		return profilePublicationUnconfirmed, err
	}
	if !acquired {
		return profilePublicationDeferred, nil
	}
	defer release()
	now := w.now().UTC()
	claim, ok, err := repo.ClaimEnvironmentPreparation(prepared, profile, environment.SandboxConfirmationWorkStage, target, w.id, now)
	if err != nil {
		return profilePublicationUnconfirmed, err
	}
	if !ok {
		preparetrace.Reason(ctx, "claim_declined")
		return profilePublicationDeferred, nil
	}
	req.Claimant, req.Fence = claim.Claimant, claim.Fence
	probeCtx, cancel := context.WithDeadline(prepared, claim.LeaseUntil.Add(-8*time.Second))
	defer cancel()
	// Keep service acquisition on the Worker. The Manager's normal lifecycle
	// also verifies and starts each service for the temporary sandbox.
	var failure Failure
	if profile.Ready == nil || profile.Ready.EnvironmentFingerprint != resolution.EnvironmentFingerprint {
		for _, service := range resolution.Services {
			if w.config.ServiceImages == nil {
				failure = Failure{Class: FailureConfiguration, Code: "service_image_materializer_unavailable",
					Stage: "service_images", Message: "Service image preparation is unavailable."}
				break
			}
			if err = w.config.ServiceImages.Materialize(probeCtx, service, resolution.Platform); err != nil {
				contextErr := probeCtx.Err()
				if errors.Is(err, context.DeadlineExceeded) {
					contextErr = context.DeadlineExceeded
				}
				classified := classifyArtifactExecution(err, []byte(err.Error()), "service_images", contextErr)
				failure = classifyFailure(classified, "service_images", Artifact{})
				failure.Message = "The selected service image could not be prepared for " + service.ID + "."
				break
			}
		}
	}
	outcome := profilePublicationUnconfirmed
	if failure.Code == "" {
		var result environment.ProbeResult
		result, err = w.config.EnvironmentProbe(probeCtx, req)
		if err == nil && result.Published {
			return profilePublicationSucceeded, nil // The Manager's CAS finished the claim.
		}
		failure = Failure{Class: FailureConfiguration, Code: result.Code, Message: result.Reason, Stage: environment.StageSandboxConfirmation}
		switch {
		case err != nil:
			// The Manager could have accepted the call before transport was
			// lost. Only an explicit, safe retryable reply can schedule again.
			failure.Code = "sandbox_confirmation_unavailable"
			failure.Message = "The temporary sandbox could not be confirmed. Retry to run another check."
		case result.Stale:
			outcome = profilePublicationStale
			failure.Code = "sandbox_confirmation_superseded"
			failure.Message = "The candidate changed before confirmation completed."
		case result.Retryable:
			failure.Class = FailureInfrastructure
			if result.Code == environment.ProbeBusyCode {
				outcome = profilePublicationDeferred
			}
		}
		if failure.Code == "" {
			failure.Code = "sandbox_confirmation_failed"
			failure.Message = "The temporary sandbox did not pass confirmation."
		}
	}
	finishCtx, finish := context.WithTimeout(context.WithoutCancel(prepared), 2*time.Second)
	defer finish()
	finished, finishErr := repo.FinishEnvironmentPreparation(finishCtx, profile, claim, &failure, w.now().UTC())
	if err := errors.Join(err, finishErr); err != nil || outcome == profilePublicationDeferred && !finished {
		return profilePublicationUnconfirmed, err
	}
	if outcome == profilePublicationDeferred && finished {
		preparetrace.Reason(ctx, "confirmation_busy_saved")
	}
	return outcome, nil
}
