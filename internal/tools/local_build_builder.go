package tools

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os/exec"
)

type localBuilderMetadata struct {
	Name, Driver string
	Nodes        []struct {
		Name, Endpoint string
		DriverOpts     map[string]string
	}
	Err json.RawMessage
}

func (b BuildxBuilder) ownedBuilderMetadata(ctx context.Context, name string) (localBuilderMetadata, bool, error) {
	// inspect has no --format flag. Native JSON ls skips template node rows
	// and returns one complete builder record per line, including its name.
	output, err := runOwnedInspection(ctx, exec.Command(first(b.DockerBinary, "docker"), "buildx", "ls", "--format", "json"))
	if err != nil {
		return localBuilderMetadata{}, false, errors.New("cannot list private owned builder definitions")
	}
	decoder := json.NewDecoder(bytes.NewReader(output))
	var selected localBuilderMetadata
	found := false
	for {
		var candidate localBuilderMetadata
		if err = decoder.Decode(&candidate); errors.Is(err, io.EOF) {
			break
		}
		if err != nil || candidate.Name == "" {
			return selected, false, errors.New("malformed native builder metadata")
		}
		if candidate.Name != name {
			continue
		}
		if found {
			return selected, false, errors.New("ambiguous native owned builder metadata")
		}
		if len(candidate.Err) > 0 && string(candidate.Err) != "null" {
			var detail string
			if json.Unmarshal(candidate.Err, &detail) != nil || detail != "" {
				return selected, false, errors.New("native owned builder metadata reports an error")
			}
		}
		selected, found = candidate, true
	}
	return selected, found, nil
}
