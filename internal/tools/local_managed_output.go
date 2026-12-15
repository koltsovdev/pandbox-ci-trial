package tools

import (
	"context"
	"errors"
	"os/exec"
	"strings"
)

func managedOutputAlias(attempt *MaterializationAttempt) string {
	return "pandbox-unverified-artifact:" + attempt.ID
}

func (b BuildxBuilder) cleanupManagedOutput(ctx context.Context, a Artifact, attempt *MaterializationAttempt) error {
	alias := managedOutputAlias(attempt)
	binary := b.buildxCLI()
	output, err := runOwnedInspection(ctx, exec.Command(binary, "image", "inspect", "--format", "{{.Id}}", alias))
	if err != nil && dockerImageMissing(output) {
		return nil
	}
	if err != nil {
		return classifyArtifactExecution(err, output, "artifact_cleanup", ctx.Err())
	}
	if err := b.verifyCleanupAttempt(ctx, a, attempt); err != nil {
		return err
	}
	local, err := b.inspectAttemptReference(ctx, a, attempt, alias)
	if err != nil {
		return err
	}
	if local.ImageID != strings.TrimSpace(string(output)) {
		return errors.New("managed output cleanup lost the confirmed image identity")
	}
	output, err = runOwnedCommand(ctx, exec.Command(binary, "image", "rm", alias))
	if err != nil && !dockerImageMissing(output) {
		return classifyArtifactExecution(err, output, "artifact_cleanup", ctx.Err())
	}
	return nil
}
