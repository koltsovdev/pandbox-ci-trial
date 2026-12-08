package docker

import (
	"context"
	"errors"
	"strconv"
	"strings"

	appRuntime "github.com/koltsovdev/pandbox/internal/runtime"
)

func (r *Runtime) workspaceDiskPressure(ctx context.Context) (bool, error) {
	sandboxes, err := r.ListManaged(ctx)
	if err != nil {
		return false, err
	}
	for _, sandbox := range sandboxes {
		if sandbox.Role != appRuntime.RoleWorkspace || !sandbox.Running {
			continue
		}
		if pressure, err := r.runningDiskPressure(ctx, sandbox); err == nil {
			return pressure, nil
		}
	}
	return r.retainedFilesPressure(ctx)
}

func (r *Runtime) runningDiskPressure(ctx context.Context, sandbox appRuntime.Sandbox) (bool, error) {
	result, err := r.RunReadOnly(ctx, sandbox, appRuntime.RunRequest{
		Argv:    []string{"/usr/bin/timeout", "--signal=KILL", runningDiskProbeTimeout.String(), "/bin/df", "-Pk", "/workspace"},
		Timeout: runningDiskProbeTimeout + diskProbeGrace})
	if err != nil {
		return false, err
	}
	if result.ExitCode != 0 {
		return false, errDiskCapacityUnavailable
	}
	return diskPressure(string(result.Stdout))
}

func (r *Runtime) retainedFilesPressure(ctx context.Context) (bool, error) {
	if r.deletedFilesRepository() == nil {
		return false, nil
	}
	records, err := r.deletedFilesRepository().ListDeletedFiles(ctx, r.installationID)
	if err != nil || len(records) == 0 {
		return false, err
	}
	failure := errDiskCapacityUnavailable
	for _, record := range records {
		if len(record.Volumes) == 0 || record.ImageID == "" {
			continue
		}
		pressure, err := r.retainedDiskPressure(ctx, record)
		if err == nil {
			return pressure, nil
		}
		failure = errors.Join(failure, err)
	}
	return false, failure
}

func diskPressure(output string) (bool, error) {
	lines := strings.Split(strings.TrimSpace(output), "\n")
	if len(lines) < 2 {
		return false, errors.New("missing filesystem capacity")
	}
	fields := strings.Fields(lines[len(lines)-1])
	if len(fields) < 6 {
		return false, errors.New("invalid filesystem capacity")
	}
	total, e1 := strconv.ParseUint(fields[1], 10, 64)
	free, e2 := strconv.ParseUint(fields[3], 10, 64)
	if e1 != nil || e2 != nil || total == 0 {
		return false, errors.New("invalid filesystem capacity")
	}
	return free < minimumWorkspaceFreeBytes/1024 || float64(free)/float64(total) < minimumWorkspaceFreeFraction, nil
}
