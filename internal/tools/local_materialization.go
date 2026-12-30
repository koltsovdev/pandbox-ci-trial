package tools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os/exec"
	"strings"
	"time"

	"github.com/koltsovdev/pandbox/internal/artifact"
	"github.com/koltsovdev/pandbox/internal/diagnostics"
	"github.com/koltsovdev/pandbox/internal/preparationlimits"
)

type localEngineDetails struct {
	artifact.LocalImage
	Containerd      bool
	CPUs            int
	MemoryBytes     int64
	CgroupDriver    string
	CgroupVersion   string
	OperatingSystem string
	SwapLimit       bool
}

func (b BuildxBuilder) engineIdentity(ctx context.Context) (artifact.LocalImage, error) {
	info, err := b.inspectLocalEngine(ctx)
	return info.LocalImage, err
}

func (b BuildxBuilder) inspectLocalEngine(ctx context.Context) (localEngineDetails, error) {
	out, err := runOwnedInspection(ctx, exec.Command(first(b.DockerBinary, "docker"), "info", "--format", "{{json .}}"))
	if err != nil {
		return localEngineDetails{}, classifyArtifactExecution(err, out, "engine_inspect", ctx.Err())
	}
	var info struct {
		ID, OSType, Architecture, CgroupDriver, CgroupVersion string
		OperatingSystem                                       string
		SwapLimit                                             bool
		DriverStatus                                          [][]string
		NCPU                                                  int
		MemTotal                                              int64
	}
	if json.Unmarshal(out, &info) != nil || info.ID == "" {
		return localEngineDetails{}, &ClassifiedError{Class: FailureConfiguration, Code: "engine_identity_missing", Stage: "engine_inspect", Message: "Docker did not report its Engine identity."}
	}
	arch := info.Architecture
	if arch == "x86_64" {
		arch = "amd64"
	}
	if arch == "aarch64" {
		arch = "arm64"
	}
	if b.EngineID != "" && b.EngineID != info.ID {
		return localEngineDetails{}, &ClassifiedError{Class: FailureConfiguration, Code: "artifact_engine_mismatch", Stage: "engine_inspect", Message: "The worker is connected to another Docker Engine."}
	}
	details := localEngineDetails{
		LocalImage:      artifact.LocalImage{EngineID: info.ID, Platform: info.OSType + "/" + arch},
		CPUs:            info.NCPU,
		MemoryBytes:     info.MemTotal,
		CgroupDriver:    info.CgroupDriver,
		CgroupVersion:   info.CgroupVersion,
		OperatingSystem: info.OperatingSystem,
		SwapLimit:       info.SwapLimit,
	}
	for _, status := range info.DriverStatus {
		if len(status) == 2 && status[0] == "driver-type" && status[1] == "io.containerd.snapshotter.v1" {
			details.Containerd = true
		}
	}
	return details, nil
}

// InspectLocalImage never imports an image. A missing frozen image is reported
// as artifact_image_missing; verification then records the release, and the
// artifact is prepared again when a root asks for it.
func (b BuildxBuilder) InspectLocalImage(ctx context.Context, local artifact.LocalImage) error {
	_, err := b.inspectVerifiedLocalImage(ctx, local, nil)
	return err
}

func (b BuildxBuilder) inspectVerifiedLocalImage(ctx context.Context, local artifact.LocalImage, attempt *MaterializationAttempt) (localEngineDetails, error) {
	if err := local.Validate(); err != nil {
		return localEngineDetails{}, &ClassifiedError{Class: FailureConfiguration, Code: "artifact_identity_invalid", Stage: "local_image_verification", Message: "The local artifact binding is invalid.", Err: err}
	}
	engine, err := b.inspectArtifactEngine(ctx, local)
	if err != nil {
		return localEngineDetails{}, err
	}
	image, missing, err := b.inspectArtifactImage(ctx, local.ImageID)
	if err != nil {
		return localEngineDetails{}, err
	}
	if !missing {
		if image.ImageID != local.ImageID || image.Platform != local.Platform {
			return localEngineDetails{}, &ClassifiedError{Class: FailureIntegrity, Code: "artifact_identity_mismatch", Stage: "local_image_verification", Message: "The loaded image does not match its frozen identity."}
		}
		return engine, nil
	}
	if err := b.verifyAbsentArtifactAliases(ctx, local, attempt); err != nil {
		return localEngineDetails{}, err
	}
	// Recheck the Engine after the negative reads. A context switch or an
	// interrupted lookup cannot prove absence on the frozen Engine.
	if _, err := b.inspectArtifactEngine(ctx, local); err != nil {
		return localEngineDetails{}, err
	}
	if err := ctx.Err(); err != nil {
		return localEngineDetails{}, err
	}
	return localEngineDetails{}, &ClassifiedError{Class: FailureConfiguration, Code: "artifact_image_missing", Stage: "local_image_verification", Message: "The prepared image is missing. Prepare the profile again."}
}

func (b BuildxBuilder) verifyAbsentArtifactAliases(ctx context.Context, local artifact.LocalImage, attempt *MaterializationAttempt) error {
	if attempt == nil {
		return nil
	}
	ambiguous := &ClassifiedError{Class: FailureInfrastructure, Code: "artifact_image_lookup_ambiguous", Stage: "local_image_verification", Message: "The Engine could not confirm absence of the prepared image and its saved references."}
	if attempt.EngineID != local.EngineID || !immutableDependencyID.MatchString("sha256:"+attempt.ID) ||
		attempt.Locator != "pandbox-artifact:"+attempt.ID || attempt.Candidate != nil && *attempt.Candidate != local {
		return ambiguous
	}
	aliases := []string{attempt.Locator}
	if output := attempt.Output; output != nil {
		if !localInputRepository.MatchString(output.Repository) || !immutableDependencyID.MatchString(output.Metadata.ManifestDigest) {
			return ambiguous
		}
		aliases = append(aliases, output.Repository+"@"+output.Metadata.ManifestDigest)
	}
	for _, alias := range aliases {
		_, missing, err := b.inspectArtifactImage(ctx, alias)
		if err != nil {
			return err
		}
		if !missing {
			// A surviving alias can name the same image even when a lookup
			// by ID fails. A changed locator is also an uncertain outcome.
			return ambiguous
		}
	}
	return nil
}

func (b BuildxBuilder) inspectArtifactImage(ctx context.Context, ref string) (artifact.LocalImage, bool, error) {
	stdout, stderr := &machineOutput{}, &machineOutput{}
	err := runOwnedCommandStreams(ctx, exec.Command(first(b.DockerBinary, "docker"), "image", "inspect", "--format", "{{json .}}", ref), stdout, stderr)
	if ctx.Err() != nil {
		return artifact.LocalImage{}, false, ctx.Err()
	}
	if stdout.overflow || stderr.overflow {
		return artifact.LocalImage{}, false, errors.New("image inspection output exceeds its limit")
	}
	if err != nil {
		var exit *exec.ExitError
		message := strings.TrimSpace(string(stderr.data))
		if errors.As(err, &exit) && exit.ExitCode() == 1 && len(strings.TrimSpace(string(stdout.data))) == 0 &&
			(strings.EqualFold(message, "Error: No such image: "+ref) ||
				strings.EqualFold(message, "Error response from daemon: No such image: "+ref)) {
			return artifact.LocalImage{}, true, nil
		}
		return artifact.LocalImage{}, false, classifyArtifactExecution(err, stderr.data, "local_image_verification", ctx.Err())
	}
	var image struct{ Id, Os, Architecture string }
	if json.Unmarshal(stdout.data, &image) != nil || !immutableDependencyID.MatchString(image.Id) {
		return artifact.LocalImage{}, false, errors.New("the Engine returned an invalid local image identity")
	}
	return artifact.LocalImage{ImageID: image.Id, Platform: image.Os + "/" + image.Architecture}, false, nil
}

func artifactImageMissing(err error) bool {
	var failure *ClassifiedError
	return errors.As(err, &failure) && failure.Code == "artifact_image_missing" && failure.Stage == "local_image_verification"
}

func (b BuildxBuilder) inspectArtifactEngine(ctx context.Context, local artifact.LocalImage) (localEngineDetails, error) {
	engine, err := b.inspectLocalEngine(ctx)
	if err != nil {
		return localEngineDetails{}, err
	}
	if engine.EngineID != local.EngineID || engine.Platform != local.Platform {
		return localEngineDetails{}, &ClassifiedError{Class: FailureConfiguration, Code: "artifact_engine_mismatch", Stage: "local_image_verification", Message: "The artifact belongs to another Engine or platform."}
	}
	return engine, nil
}

func (e localEngineDetails) preparationDockerArgs() ([]string, error) {
	nanoCPUs, err := preparationlimits.NanoCPUs(e.CPUs)
	if err != nil {
		return nil, &ClassifiedError{Class: FailureInfrastructure, Code: "engine_cpu_capacity_unavailable", Stage: "engine_inspect", Message: "Could not determine the preparation CPU limit.", Err: err}
	}
	return preparationlimits.DockerArgs(nanoCPUs), nil
}

const invalidArtifactInspectionMessage = "Docker returned an invalid inspection result for the local image."

func (b BuildxBuilder) inspectAttempt(ctx context.Context, a Artifact, attempt *MaterializationAttempt) (artifact.LocalImage, error) {
	return b.inspectAttemptReference(ctx, a, attempt, attempt.Locator)
}

func (b BuildxBuilder) inspectAttemptReference(ctx context.Context, a Artifact, attempt *MaterializationAttempt, reference string) (artifact.LocalImage, error) {
	out, err := runOwnedInspection(ctx, exec.Command(b.buildxCLI(), "image", "inspect", "--format", "{{json .}}", reference))
	if err != nil {
		return artifact.LocalImage{}, classifyArtifactExecution(err, out, "materializing", ctx.Err())
	}
	var image struct {
		Id, Os, Architecture string
		Config               struct{ Labels map[string]string }
	}
	if json.Unmarshal(out, &image) != nil {
		return artifact.LocalImage{}, &ClassifiedError{Class: FailureBuild, Code: "artifact_inspect_invalid", Stage: "materializing", Message: invalidArtifactInspectionMessage}
	}
	local := artifact.LocalImage{EngineID: attempt.EngineID, ImageID: image.Id, Platform: image.Os + "/" + image.Architecture}
	labels := image.Config.Labels
	if local.Validate() != nil || local.Platform != a.Platform || labels["io.pandbox.artifact-owner"] != b.OwnerScope || labels["io.pandbox.artifact-attempt"] != attempt.ID || labels["io.pandbox.artifact-build-key"] != a.BuildKey || labels["io.pandbox.artifact-input"] != a.BuildInputDigest {
		return local, &ClassifiedError{Class: FailureIntegrity, Code: "artifact_ownership_mismatch", Stage: "materializing", Message: "Loaded image ownership or frozen inputs do not match the attempt."}
	}
	if attempt.Candidate != nil && *attempt.Candidate != local {
		return local, &ClassifiedError{Class: FailureIntegrity, Code: "artifact_candidate_mismatch", Stage: "materializing", Message: "The attempt alias no longer matches its saved candidate."}
	}
	return local, nil
}

// VerifyLegacyArtifacts resolves one requested Engine read for a retained image.
func (w *Worker) VerifyLegacyArtifacts(ctx context.Context) error {
	_, err := w.verifyRequestedArtifact(ctx)
	return err
}

func (w *Worker) verifyRequestedArtifact(ctx context.Context) (handled bool, resultErr error) {
	operation := w.artifactOperation("verification_claim", Artifact{})
	defer func() { resultErr = operation.complete(ctx, resultErr) }()
	repo, ok := w.repository.(interface {
		ArtifactVerificationCandidate(context.Context) (Artifact, bool, error)
		FinishArtifactVerification(context.Context, Artifact, *Failure) (bool, error)
	})
	if !ok {
		return false, nil
	}
	verifier, ok := w.builder.(interface {
		VerifyArtifact(context.Context, Artifact) error
	})
	if !ok {
		return false, nil
	}
	timeout := min(w.config.BuildTimeout, ArtifactVerificationTimeout)
	attemptCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	a, found, err := repo.ArtifactVerificationCandidate(attemptCtx)
	if err != nil || !found {
		return found, err
	}
	operation = w.artifactOperation("verification_inspect", a)
	var failure *Failure
	var verificationErr error
	if a.VerificationAttempts > ArtifactMaxAttempts {
		// A crashed last attempt consumed its durable reservation. Close the
		// cycle without starting another Docker operation.
		verificationErr = &ClassifiedError{Class: FailureInfrastructure, Code: "artifact_verification_retry_exhausted", Stage: "local_image_verification", Message: "The saved image could not be verified within its retry budget. Restore Docker access and retry preparation."}
	} else {
		verificationErr = verifier.VerifyArtifact(attemptCtx, a)
		if attemptCtx.Err() != nil {
			verificationErr = attemptCtx.Err()
		}
	}
	if verificationErr != nil {
		err := verificationErr
		f := classifyFailure(err, "local_image_verification", a)
		f.OccurredAt = w.now().UTC()
		failure = &f
	}
	// Persist a timed-out attempt with a separate bounded write, while still
	// propagating worker shutdown. An expired inspect context cannot save it.
	finishCtx, stop := context.WithTimeout(ctx, 2*time.Second)
	defer stop()
	applied, err := repo.FinishArtifactVerification(finishCtx, a, failure)
	if applied && err == nil && artifactImageMissing(verificationErr) {
		slog.InfoContext(ctx, "Prepared image confirmed missing", "event", "artifact_image_unavailable",
			"reason_code", "artifact_image_missing", "artifact_key", diagnostics.ID(a.BuildKey),
			"artifact_generation", a.Generation, "artifact_kind", diagnostics.ID(first(a.Kind, "tool")),
			"tool", diagnostics.ID(a.Tool), "version", diagnostics.ID(a.Version),
			"engine_id", diagnostics.ID(a.LocalImage.EngineID), "image_id", diagnostics.ID(a.LocalImage.ImageID))
	}
	return true, errors.Join(verificationErr, w.artifactOperation("verification_persist", a).failure(err))
}

func (b BuildxBuilder) cleanupUnpublishedAttempt(ctx context.Context, a Artifact) error {
	if a.Attempt == nil {
		return nil
	}
	if a.Status != ArtifactFailed {
		return errors.New("artifact cleanup cannot revoke a published or active candidate")
	}
	attempt := a.Attempt
	now := time.Now()
	// The old Solve is gone, but Docker may still receive its output. Preserve
	// the quiet interval even though attempt.finished freed the build slot.
	if a.CleanupFailure == ManagedSolveStopped && a.CleanupNextAttemptAt != nil && now.Before(*a.CleanupNextAttemptAt) {
		return &CleanupPendingError{Until: *a.CleanupNextAttemptAt, Err: errManagedSolveStopped}
	}
	unresolved := attemptOutcomeUnresolved(attempt)
	// The saved builder ID identifies managed dispatches across upgrades.
	if unresolved && attempt.BuilderContainerID != "" {
		if b.ManagedBuilder && attempt.HasManagedDrainFence() {
			drained, err := b.cleanupDrainedManagedAttempt(ctx, a, attempt)
			if drained {
				return nil
			}
			if errors.Is(err, errManagedSolveStopped) {
				return errManagedSolveStopped
			}
		}
		// A date cannot prove the managed Solve stopped. Keep backing off
		// with the same attempt while Docker cannot confirm its outcome.
		until := now
		if a.CleanupAttempts+1 >= ArtifactCleanupMaxAttempts && !abandonedAttemptQuiet(a, now) && !a.UpdatedAt.IsZero() {
			until = a.UpdatedAt.Add(abandonedAttemptQuietPeriod)
		}
		return &CleanupPendingError{Until: until, Err: errors.New(ManagedCleanupDrainUnconfirmed)}
	}
	if unresolved && !abandonedAttemptQuiet(a, now) {
		return cleanupNotYetDue(a, errors.New("interrupted build outcome remains uncertain; late image cleanup is pending"))
	}
	if err := b.verifyCleanupAttempt(ctx, a, attempt); err != nil {
		return err
	}
	if unresolved {
		return b.resolveAbandonedAttempt(ctx, a, attempt)
	}
	output, err := runOwnedInspection(ctx, exec.Command(first(b.DockerBinary, "docker"), "image", "inspect", "--format", "{{json .}}", attempt.Locator))
	if err != nil {
		missing := strings.Contains(strings.ToLower(string(output)), "no such image") || strings.Contains(strings.ToLower(string(output)), "not found")
		if !missing {
			return classifyArtifactExecution(err, output, "artifact_cleanup", ctx.Err())
		}
	} else {
		if _, err := b.inspectAttempt(ctx, a, attempt); err != nil {
			return err
		}
	}
	// An acknowledged failure may happen after Candidate was saved but before
	// normal import-alias cleanup. Retire that exact owned digest as well, while
	// the canonical locator still keeps the confirmed image referenced.
	if cleanupErr := b.cleanupLocalOutputAlias(ctx, attempt); cleanupErr != nil {
		return cleanupErr
	}
	if err == nil {
		if _, err := runOwnedCommand(ctx, exec.Command(first(b.DockerBinary, "docker"), "image", "rm", attempt.Locator)); err != nil {
			return err
		}
	}
	if b.ManagedBuilder {
		if err := b.cleanupManagedOutput(ctx, a, attempt); err != nil {
			return err
		}
	}
	return b.cleanupAttemptAliases(ctx, a, attempt)
}

// abandonedAttemptQuietPeriod exceeds every worker lease and the whole artifact
// cycle budget, so no live worker can still own an attempt this old.
const abandonedAttemptQuietPeriod = ArtifactCycleBudget

// attemptOutcomeUnresolved reports an interrupted Solve or an unconfirmed
// output import: no candidate was ever confirmed for this attempt.
func attemptOutcomeUnresolved(attempt *MaterializationAttempt) bool {
	return attempt.Candidate == nil && (attempt.Output != nil || attempt.Dispatched && !attempt.Finished)
}

// abandonedAttemptQuiet requires a durable failure timestamp older than the
// quiet period. An unknown timestamp never authorizes forced resolution.
func abandonedAttemptQuiet(a Artifact, now time.Time) bool {
	return !a.UpdatedAt.IsZero() && now.Sub(a.UpdatedAt) >= abandonedAttemptQuietPeriod
}

// resolveAbandonedAttempt closes an interrupted attempt of a failed artifact.
// It removes only images that carry this installation's owner scope, the
// artifact build key and the attempt ID, then the verified temporary aliases.
func (b BuildxBuilder) resolveAbandonedAttempt(ctx context.Context, a Artifact, attempt *MaterializationAttempt) error {
	ids, err := b.ownedAttemptImages(ctx, a, attempt)
	if err != nil {
		return err
	}
	binary := first(b.DockerBinary, "docker")
	for _, id := range ids {
		output, removeErr := runOwnedCommand(ctx, exec.Command(binary, "image", "rm", "-f", id))
		if removeErr != nil && !dockerImageMissing(output) {
			return fmt.Errorf("remove abandoned attempt image %s: %w: %s", id, removeErr, boundedCommandOutput(output))
		}
	}
	return b.cleanupAttemptAliases(ctx, a, attempt)
}

// ownedAttemptImages lists only images that carry this installation's owner
// scope, the artifact build key and the attempt ID.
func (b BuildxBuilder) ownedAttemptImages(ctx context.Context, a Artifact, attempt *MaterializationAttempt) ([]string, error) {
	owner := strings.TrimSpace(b.OwnerScope)
	if owner == "" {
		return nil, errors.New("tool build owner scope is required")
	}
	output, err := runOwnedCommand(ctx, exec.Command(first(b.DockerBinary, "docker"), "image", "ls", "--no-trunc", "--quiet",
		"--filter", "label=io.pandbox.artifact-owner="+owner,
		"--filter", "label=io.pandbox.artifact-build-key="+a.BuildKey,
		"--filter", "label=io.pandbox.artifact-attempt="+attempt.ID))
	if err != nil {
		return nil, fmt.Errorf("list abandoned attempt images: %w: %s", err, boundedCommandOutput(output))
	}
	return parseImageIDs(output)
}

// parseImageIDs accepts only immutable image IDs and removes duplicates.
func parseImageIDs(output []byte) ([]string, error) {
	var ids []string
	seen := map[string]bool{}
	for _, id := range strings.Fields(string(output)) {
		if !immutableDependencyID.MatchString(id) {
			return nil, errors.New("abandoned attempt image listing returned an invalid image ID")
		}
		if !seen[id] {
			seen[id] = true
			ids = append(ids, id)
		}
	}
	return ids, nil
}

// CleanupPendingError defers cleanup of an unresolved attempt until its quiet
// period ends. It does not consume the bounded cleanup budget.
type CleanupPendingError struct {
	Until time.Time
	Err   error
}

func (e *CleanupPendingError) Error() string { return e.Err.Error() }
func (e *CleanupPendingError) Unwrap() error { return e.Err }

// cleanupNotYetDue marks an unresolved outcome as waiting for its quiet
// period. Without a durable timestamp it stays an ordinary bounded failure.
func cleanupNotYetDue(a Artifact, err error) error {
	if a.UpdatedAt.IsZero() {
		return err
	}
	return &CleanupPendingError{Until: a.UpdatedAt.Add(abandonedAttemptQuietPeriod), Err: err}
}

func dockerImageMissing(output []byte) bool {
	message := strings.ToLower(string(output))
	return strings.Contains(message, "no such image") || strings.Contains(message, "not found")
}

func (b BuildxBuilder) verifyCleanupAttempt(ctx context.Context, a Artifact, attempt *MaterializationAttempt) error {
	if !immutableDependencyID.MatchString("sha256:"+attempt.ID) || attempt.Locator != "pandbox-artifact:"+attempt.ID {
		return errors.New("invalid materialization cleanup attempt")
	}
	engine, err := b.engineIdentity(ctx)
	if err != nil {
		return err
	}
	if engine.EngineID != attempt.EngineID || engine.Platform != a.Platform {
		return errors.New("materialization cleanup belongs to another Engine or platform")
	}
	return nil
}

// Recover both temporary build inputs after a failed attempt or a recovered
// candidate. Remove only verified attempt aliases, never shared image IDs.
func (b BuildxBuilder) cleanupAttemptAliases(ctx context.Context, a Artifact, attempt *MaterializationAttempt) error {
	if err := b.verifyCleanupAttempt(ctx, a, attempt); err != nil {
		return err
	}
	binary := first(b.DockerBinary, "docker")
	for _, prefix := range []string{"pandbox-build-base:", "pandbox-build-prerequisite:"} {
		alias := prefix + attempt.ID[:32]
		output, err := runOwnedCommand(ctx, exec.Command(binary, "image", "inspect", "--format", "{{.Id}}", alias))
		if err != nil {
			if strings.Contains(strings.ToLower(string(output)), "no such image") || strings.Contains(strings.ToLower(string(output)), "not found") {
				continue
			}
			return classifyArtifactExecution(err, output, "artifact_cleanup", ctx.Err())
		}
		expected := a.BaseImage
		if prefix == "pandbox-build-prerequisite:" {
			metadata, err := workspaceBaseMetadata(ctx, binary, a.BaseImage)
			if err != nil {
				return err
			}
			expected, err = b.workspacePrerequisite(ctx, metadata.Prerequisite, a.Platform)
			if err != nil {
				return err
			}
		}
		if !immutableDependencyID.MatchString(expected) || strings.TrimSpace(string(output)) != expected {
			return errors.New("materialization cleanup alias identity mismatch")
		}
		if _, err := runOwnedCommand(ctx, exec.Command(binary, "image", "rm", alias)); err != nil {
			return err
		}
	}
	return nil
}
