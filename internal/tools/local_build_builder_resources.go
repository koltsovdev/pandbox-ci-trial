package tools

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"strings"
)

func (b BuildxBuilder) localDockerEndpoint(ctx context.Context) (string, string, error) {
	binary := first(b.DockerBinary, "docker")
	endpoint := os.Getenv("DOCKER_HOST")
	contextName := os.Getenv("DOCKER_CONTEXT")
	if contextName != "" || endpoint == "" {
		args := []string{"context", "inspect"}
		if contextName != "" {
			args = append(args, contextName)
		}
		args = append(args, "--format", `{{(index .Endpoints "docker").Host}}`)
		output, err := runOwnedCommand(ctx, exec.Command(binary, args...))
		if err != nil {
			return "", "", errors.New("selected Docker endpoint cannot be established")
		}
		endpoint = strings.TrimSpace(string(output))
	}
	if !strings.HasPrefix(endpoint, "unix:///") || strings.ContainsAny(endpoint, "\r\n\x00") {
		return "", "", errors.New("explicit owned builder requires the selected local Unix Engine endpoint")
	}
	return endpoint, contextName, nil
}
