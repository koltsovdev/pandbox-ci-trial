package tools

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"regexp"
	"strings"
	"sync"
)

// The Engine observations of retention: the complete container inventory and
// the absence of an attempt's own tag. Any failure is an unknown, never an
// absence.

// containerInspectBatch bounds the argument list of one container inspection.
const containerInspectBatch = 64

// machineOutputLimit bounds the standard output a structured Docker reply may
// have. Exceeding it is an error, never a silently shortened result.
const machineOutputLimit = 8 << 20

// ContainerImages lists the image of every container on this Engine, stopped
// ones included, by inspected image ID and by the reference it was created
// from. Containers are inspected in bounded batches and every line of the
// complete reply is validated against the container it names. Any failure or
// malformed line leaves the roots unknown.
func (b BuildxBuilder) ContainerImages(ctx context.Context) (map[string]bool, error) {
	binary := first(b.DockerBinary, "docker")
	for attempt := 0; attempt < 2; attempt++ {
		images, changed, err := containerImagesOnce(ctx, binary)
		if !changed {
			return images, err
		}
	}
	return nil, errors.New("container list kept changing")
}

// containerImagesOnce reports changed when a listed container disappeared
// before its inspection; the caller lists again once.
func containerImagesOnce(ctx context.Context, binary string) (map[string]bool, bool, error) {
	output, _, err := runMachineCommand(ctx, exec.Command(binary, "ps", "-aq", "--no-trunc"))
	if err != nil {
		return nil, false, fmt.Errorf("list containers: %w", err)
	}
	ids, err := machineLines(output, 1)
	if err != nil {
		return nil, false, fmt.Errorf("list containers: %w", err)
	}
	images := map[string]bool{}
	for start := 0; start < len(ids); start += containerInspectBatch {
		batch := make([]string, 0, containerInspectBatch)
		for _, fields := range ids[start:min(start+containerInspectBatch, len(ids))] {
			if !fullContainerID.MatchString(fields[0]) {
				return nil, false, errors.New("list containers: invalid container ID")
			}
			batch = append(batch, fields[0])
		}
		args := append([]string{"container", "inspect", "--format", "{{.Id}} {{.Image}} {{.Config.Image}}"}, batch...)
		output, diagnostics, err := runMachineCommand(ctx, exec.Command(binary, args...))
		if err != nil {
			if ctx.Err() == nil && strings.Contains(strings.ToLower(string(diagnostics)), "no such container") {
				return nil, true, nil
			}
			return nil, false, fmt.Errorf("inspect containers: %w", err)
		}
		lines, err := machineLines(output, 3)
		if err != nil || len(lines) != len(batch) {
			return nil, false, errors.New("container inspection is incomplete")
		}
		for i, fields := range lines {
			if fields[0] != batch[i] || !immutableDependencyID.MatchString(fields[1]) {
				return nil, false, errors.New("container inspection does not match the listed containers")
			}
			images[fields[1]], images[fields[2]] = true, true
		}
	}
	return images, false, nil
}

var fullContainerID = regexp.MustCompile(`^[0-9a-f]{64}$`)

// machineLines splits a complete structured reply into lines of exactly
// width fields. Every line, the last included, must be terminated.
func machineLines(output []byte, width int) ([][]string, error) {
	if len(output) == 0 {
		return nil, nil
	}
	if output[len(output)-1] != '\n' {
		return nil, errors.New("structured Docker output is not terminated")
	}
	var lines [][]string
	for _, line := range strings.Split(strings.TrimSuffix(string(output), "\n"), "\n") {
		fields := strings.Fields(line)
		if len(fields) != width {
			return nil, errors.New("structured Docker output has a malformed line")
		}
		lines = append(lines, fields)
	}
	return lines, nil
}

var errMachineOutputLimit = fmt.Errorf("structured Docker output exceeds %d bytes", machineOutputLimit)

// runMachineCommand runs a Docker command whose standard output is a result,
// not a diagnostic. Standard output is kept whole up to machineOutputLimit;
// standard error goes to the bounded diagnostic buffer. The process group is
// owned and canceled like every other worker command.
func runMachineCommand(ctx context.Context, command *exec.Cmd) ([]byte, []byte, error) {
	stdout := &machineOutput{}
	stderr := &commandOutput{}
	err := runOwnedCommandStreams(ctx, command, stdout, stderr)
	if err != nil {
		return nil, stderr.Bytes(), err
	}
	if stdout.overflow {
		return nil, nil, errMachineOutputLimit
	}
	return stdout.data, stderr.Bytes(), nil
}

// machineOutput keeps a complete result and records, instead of hiding, an
// overflow.
type machineOutput struct {
	mu       sync.Mutex
	data     []byte
	overflow bool
}

func (o *machineOutput) Write(p []byte) (int, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.overflow || len(o.data)+len(p) > machineOutputLimit {
		o.overflow = true
		return len(p), nil
	}
	o.data = append(o.data, p...)
	return len(p), nil
}

// AttemptLocatorAbsent reports whether the attempt's own tag is confirmed
// absent on the Engine that owns it. A timeout or any other failure is an
// error, never absence.
func (b BuildxBuilder) AttemptLocatorAbsent(ctx context.Context, a Artifact) (bool, error) {
	if a.Attempt == nil {
		return false, errors.New("artifact has no attempt")
	}
	if err := b.verifyCleanupAttempt(ctx, a, a.Attempt); err != nil {
		return false, err
	}
	output, err := runOwnedCommand(ctx, exec.Command(first(b.DockerBinary, "docker"), "image", "inspect", "--format", "{{.Id}}", a.Attempt.Locator))
	if err == nil {
		return false, nil
	}
	if dockerImageMissing(output) && ctx.Err() == nil {
		return true, nil
	}
	return false, classifyArtifactExecution(err, output, "artifact_cleanup", ctx.Err())
}
