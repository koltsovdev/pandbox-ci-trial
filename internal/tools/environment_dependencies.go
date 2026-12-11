package tools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os/exec"
	"regexp"
)

type workspaceBaseInputs struct{ Prerequisite, Protocol, Contract string }

// The release/source owner imports prerequisites. A local ID cannot be pulled
// from another Engine, and a registry digest must resolve to the selected platform.
func (b BuildxBuilder) workspacePrerequisite(ctx context.Context, reference, platform string) (string, error) {
	output, err := runOwnedCommand(ctx, exec.Command(first(b.DockerBinary, "docker"), "image", "inspect", "--format", "{{json .}}", reference))
	if err != nil {
		return "", fmt.Errorf("inspect immutable workspace prerequisite: %w", err)
	}
	var image struct {
		Id, Os, Architecture string
		RepoDigests          []string
	}
	if json.Unmarshal(output, &image) != nil || !immutableDependencyID.MatchString(image.Id) || image.Os+"/"+image.Architecture != platform {
		return "", errors.New("workspace prerequisite platform or image identity mismatch")
	}
	matched := reference == image.Id
	for _, digest := range image.RepoDigests {
		matched = matched || digest == reference
	}
	if !matched {
		return "", errors.New("workspace prerequisite digest mismatch")
	}
	return image.Id, nil
}

var immutableDependencyReference = regexp.MustCompile(`^[a-zA-Z0-9._:/-]+@sha256:[a-f0-9]{64}$`)
var immutableDependencyID = regexp.MustCompile(`^sha256:[a-f0-9]{64}$`)

func workspaceBaseMetadata(ctx context.Context, binary, image string) (workspaceBaseInputs, error) {
	output, err := runOwnedCommand(ctx, exec.Command(binary, "image", "inspect", "--format", "{{json .Config.Labels}}", image))
	if err != nil {
		return workspaceBaseInputs{}, fmt.Errorf("inspect frozen workspace base: %w", err)
	}
	return parseWorkspaceBaseMetadata(image, output)
}

func parseWorkspaceBaseMetadata(image string, data []byte) (workspaceBaseInputs, error) {
	var labels map[string]string
	if err := json.Unmarshal(data, &labels); err != nil {
		return workspaceBaseInputs{}, errors.New("invalid frozen workspace base metadata")
	}
	result := workspaceBaseInputs{Prerequisite: labels["io.pandbox.dependencies.base"], Protocol: labels["io.pandbox.runtime.protocol"], Contract: labels["io.pandbox.runtime.contract"]}
	if result.Protocol == "" || result.Contract == "" {
		return workspaceBaseInputs{}, errors.New("frozen workspace base has no runtime contract")
	}
	if !immutableDependencyReference.MatchString(result.Prerequisite) && !immutableDependencyID.MatchString(result.Prerequisite) {
		return workspaceBaseInputs{}, errors.New("workspace prerequisite must have an independent immutable image identity")
	}

	return result, nil
}
