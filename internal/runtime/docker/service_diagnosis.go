package docker

import (
	"bytes"
	"context"
	"io"
	"strconv"
	"strings"

	"github.com/containerd/errdefs"
	"github.com/moby/moby/api/pkg/stdcopy"
	"github.com/moby/moby/client"

	appRuntime "github.com/koltsovdev/pandbox/internal/runtime"
	"github.com/koltsovdev/pandbox/internal/tools"
)

const (
	serviceCheckOutputLimit = 16 << 10
	serviceLogTailLines     = 5
	serviceLogReadLimit     = 64 << 10
)

// DiagnoseService explains a readiness timeout. It reads the container state,
// runs the readiness check once more and reads the end of the container log.
// Every text value is one redacted line bounded by tools.FailureReasonLimit;
// service containers receive no owner credentials, redaction is a backstop.
func (r *Runtime) DiagnoseService(ctx context.Context, spec appRuntime.ServiceResourceSpec) (appRuntime.ServiceDiagnosis, error) {
	if err := r.checkMutation(ctx); err != nil {
		return appRuntime.ServiceDiagnosis{}, err
	}
	if err := validateServiceSpec(spec); err != nil {
		return appRuntime.ServiceDiagnosis{}, err
	}
	inspected, err := r.engine.ContainerInspect(ctx, serviceContainerName(spec.SessionID, spec.Manifest.ID), client.ContainerInspectOptions{})
	if errdefs.IsNotFound(err) {
		return appRuntime.ServiceDiagnosis{ContainerState: "missing"}, nil
	}
	if err != nil {
		return appRuntime.ServiceDiagnosis{}, err
	}
	if err := r.verifyServiceContainerImage(ctx, inspected, spec); err != nil {
		return appRuntime.ServiceDiagnosis{}, err
	}
	return r.collectServiceDiagnosis(ctx, inspected, spec), nil
}

// collectServiceDiagnosis gathers the evidence of a verified service container:
// its state, one more readiness check while it runs, and its log tail.
func (r *Runtime) collectServiceDiagnosis(ctx context.Context, inspected client.ContainerInspectResult, spec appRuntime.ServiceResourceSpec) appRuntime.ServiceDiagnosis {
	diagnosis := containerDiagnosis(inspected)
	if diagnosis.ContainerState == "running" {
		r.diagnoseReadiness(ctx, inspected.Container.ID, spec, &diagnosis)
	}
	diagnosis.LogTail = r.serviceLogTail(ctx, inspected.Container.ID)
	return diagnosis
}

func containerDiagnosis(inspected client.ContainerInspectResult) appRuntime.ServiceDiagnosis {
	diagnosis := appRuntime.ServiceDiagnosis{ContainerState: "unknown", RestartCount: inspected.Container.RestartCount}
	state := inspected.Container.State
	if state == nil {
		return diagnosis
	}
	diagnosis.ContainerState, diagnosis.OOMKilled = string(state.Status), state.OOMKilled
	if state.Running {
		diagnosis.ContainerState = "running"
	} else {
		exitCode := state.ExitCode
		diagnosis.ExitCode = &exitCode
	}
	if diagnosis.ContainerState == "" {
		diagnosis.ContainerState = "unknown"
	}
	return diagnosis
}

func (r *Runtime) diagnoseReadiness(ctx context.Context, containerID string, spec appRuntime.ServiceResourceSpec, diagnosis *appRuntime.ServiceDiagnosis) {
	check, err := r.runServiceCheck(ctx, containerID, spec)
	if err != nil {
		diagnosis.ReadinessOutput = tools.SafeFailureReason("readiness check could not run: " + err.Error())
		return
	}
	if !check.running {
		exitCode := check.exitCode
		diagnosis.ReadinessExit = &exitCode
	}
	diagnosis.ReadinessOutput = tools.SafeFailureReason(string(check.output))
}

// serviceLogTail returns the last log lines, each redacted and bounded. A
// log read failure leaves the tail empty; it never hides the other evidence.
func (r *Runtime) serviceLogTail(ctx context.Context, containerID string) []string {
	logs, err := r.engine.ContainerLogs(ctx, containerID, client.ContainerLogsOptions{ShowStdout: true, ShowStderr: true, Tail: strconv.Itoa(serviceLogTailLines)})
	if err != nil {
		return nil
	}
	defer logs.Close()
	var raw bytes.Buffer
	if _, err := stdcopy.StdCopy(&raw, &raw, io.LimitReader(logs, serviceLogReadLimit)); err != nil && raw.Len() == 0 {
		return nil
	}
	var tail []string
	for _, line := range strings.Split(raw.String(), "\n") {
		if safe := tools.SafeFailureReason(line); safe != "" {
			tail = append(tail, safe)
		}
	}
	if len(tail) > serviceLogTailLines {
		tail = tail[len(tail)-serviceLogTailLines:]
	}
	return tail
}
