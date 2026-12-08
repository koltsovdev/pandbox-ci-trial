package tools

import (
	"context"
	"encoding/json"
	"errors"
	"os/exec"
	"strings"
)

func (b BuildxBuilder) cleanupLocalOutputAlias(ctx context.Context, attempt *MaterializationAttempt) error {
	if attempt.Output == nil {
		return nil
	}
	if attempt.Candidate == nil || attempt.Candidate.Validate() != nil || attempt.Candidate.EngineID != attempt.EngineID {
		return errors.New("local output alias cleanup has no confirmed Engine candidate")
	}
	binding, err := b.localInputTransport()
	if err != nil || binding == nil || binding.Repository != attempt.Output.Repository || binding.EngineID != attempt.EngineID {
		return errors.New("local output alias cleanup belongs to another Engine or transport")
	}
	if engine, err := b.inspectArtifactEngine(ctx, *attempt.Candidate); err != nil || engine.EngineID != binding.EngineID {
		return errors.New("local output alias cleanup cannot confirm the original Engine")
	}
	immutable := attempt.Output.Repository + "@" + attempt.Output.Metadata.ManifestDigest
	binary := first(b.DockerBinary, "docker")
	output, inspectErr := runOwnedInspection(ctx, exec.Command(binary, "image", "inspect", "--format", "{{json .}}", immutable))
	if inspectErr != nil {
		// A previous successful cleanup is not permission to remove anything else.
		if strings.Contains(strings.ToLower(string(output)), "no such image") || strings.Contains(strings.ToLower(string(output)), "not found") {
			return nil
		}
		return classifyArtifactExecution(inspectErr, output, "artifact_cleanup", ctx.Err())
	}
	var image struct{ ID string }
	if json.Unmarshal(output, &image) != nil || image.ID != attempt.Candidate.ImageID {
		return errors.New("local output alias no longer names its confirmed candidate")
	}
	_, err = runOwnedCommand(ctx, exec.Command(binary, "image", "rm", immutable))
	return err
}

type localImageDescriptor struct {
	Digest      string            `json:"digest"`
	MediaType   string            `json:"mediaType"`
	Annotations map[string]string `json:"annotations"`
}

type localExporterMetadata struct {
	ConfigDigest   string                `json:"containerimage.config.digest"`
	ManifestDigest string                `json:"containerimage.digest"`
	Descriptor     *localImageDescriptor `json:"containerimage.descriptor"`
}
