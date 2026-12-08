package docker

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"io"
	"net"
	"strings"
	"testing"

	"github.com/moby/moby/api/pkg/stdcopy"
	containertypes "github.com/moby/moby/api/types/container"
	"github.com/moby/moby/client"

	"github.com/koltsovdev/pandbox/internal/environment"
	appRuntime "github.com/koltsovdev/pandbox/internal/runtime"
)

// diagnosisEngine serves one service container with controlled state,
// readiness output, readiness exit code and log lines.
type diagnosisEngine struct {
	*failureEngine
	state       containertypes.State
	restarts    int
	checkOutput string
	checkExit   int
	logLines    []string
	execs       int
}

func (e *diagnosisEngine) ContainerInspect(ctx context.Context, name string, options client.ContainerInspectOptions) (client.ContainerInspectResult, error) {
	inspected, err := e.failureEngine.ContainerInspect(ctx, name, options)
	state := e.state
	inspected.Container.State, inspected.Container.RestartCount = &state, e.restarts
	return inspected, err
}

func (e *diagnosisEngine) ExecCreate(ctx context.Context, container string, options client.ExecCreateOptions) (client.ExecCreateResult, error) {
	e.execs++
	return e.failureEngine.ExecCreate(ctx, container, options)
}

func (e *diagnosisEngine) ExecAttach(context.Context, string, client.ExecAttachOptions) (client.ExecAttachResult, error) {
	local, peer := net.Pipe()
	peer.Close()
	return client.ExecAttachResult{HijackedResponse: client.HijackedResponse{Conn: local, Reader: bufio.NewReader(framed(e.checkOutput))}}, nil
}

func (e *diagnosisEngine) ExecInspect(context.Context, string, client.ExecInspectOptions) (client.ExecInspectResult, error) {
	return client.ExecInspectResult{ID: "exec", ExitCode: e.checkExit}, nil
}

func (e *diagnosisEngine) ContainerLogs(_ context.Context, _ string, options client.ContainerLogsOptions) (client.ContainerLogsResult, error) {
	if !options.ShowStdout || !options.ShowStderr || options.Tail != "5" {
		return nil, io.ErrUnexpectedEOF
	}
	return io.NopCloser(framed(strings.Join(e.logLines, "\n") + "\n")), nil
}

// framed encodes text as one Docker multiplexed stderr frame.
func framed(text string) *bytes.Buffer {
	var buffer bytes.Buffer
	header := [8]byte{byte(stdcopy.Stderr)}
	binary.BigEndian.PutUint32(header[4:], uint32(len(text)))
	buffer.Write(header[:])
	buffer.WriteString(text)
	return &buffer
}

func diagnosisFixture(engine *diagnosisEngine) (*Runtime, appRuntime.ServiceResourceSpec) {
	runtime := &Runtime{installationID: "installation-a"}
	spec := appRuntime.ServiceResourceSpec{SessionID: "sandbox-a", OperationID: "op-a", SpecFingerprint: "spec-a", Manifest: environment.Service{ID: "mongo", Version: "8.0.34", MongoMode: "replica_set", Image: "docker.io/library/mongo@sha256:abc", PlatformDigest: "sha256:def"}}
	engine.failureEngine = &failureEngine{containerLabels: serviceContainerOptions(runtime, spec).Config.Labels, containerImage: "sha256:" + spec.Manifest.Image}
	runtime.engine = engine
	return runtime, spec
}

func TestDiagnoseServiceReportsTheLastReadinessCheckAndLogTail(t *testing.T) {
	engine := &diagnosisEngine{
		state: containertypes.State{Status: "running", Running: true}, restarts: 2,
		checkOutput: "MongoServerError: no replset config has been received\n", checkExit: 1,
		logLines: []string{"line-1", "line-2", "line-3", `{"msg":"connection accepted","uri":"mongodb://owner:hunter2@mongo:27017"}`, "line-5", "line-6 password=hunter2"},
	}
	runtime, spec := diagnosisFixture(engine)
	diagnosis, err := runtime.DiagnoseService(context.Background(), spec)
	if err != nil {
		t.Fatal(err)
	}
	if diagnosis.ContainerState != "running" || diagnosis.RestartCount != 2 || diagnosis.ExitCode != nil || diagnosis.ReadinessExit == nil || *diagnosis.ReadinessExit != 1 {
		t.Fatalf("diagnosis = %+v", diagnosis)
	}
	if diagnosis.ReadinessOutput != "MongoServerError: no replset config has been received" {
		t.Fatalf("readiness output = %q", diagnosis.ReadinessOutput)
	}
	tail := strings.Join(diagnosis.LogTail, "\n")
	if len(diagnosis.LogTail) != serviceLogTailLines || strings.Contains(tail, "line-1") || !strings.Contains(tail, "line-2") || !strings.Contains(tail, "line-6") || strings.Contains(tail, "hunter2") {
		t.Fatalf("log tail is not the redacted end of the log: %q", diagnosis.LogTail)
	}
}

func TestDiagnoseServiceReportsAStoppedContainerWithoutRunningTheCheck(t *testing.T) {
	engine := &diagnosisEngine{state: containertypes.State{Status: "exited", ExitCode: 137, OOMKilled: true}, logLines: []string{"Out of memory: Killed process"}}
	runtime, spec := diagnosisFixture(engine)
	diagnosis, err := runtime.DiagnoseService(context.Background(), spec)
	if err != nil {
		t.Fatal(err)
	}
	if diagnosis.ContainerState != "exited" || diagnosis.ExitCode == nil || *diagnosis.ExitCode != 137 || !diagnosis.OOMKilled || diagnosis.ReadinessExit != nil || engine.execs != 0 {
		t.Fatalf("diagnosis = %+v execs=%d", diagnosis, engine.execs)
	}
	if len(diagnosis.LogTail) != 1 || diagnosis.LogTail[0] != "Out of memory: Killed process" {
		t.Fatalf("log tail = %q", diagnosis.LogTail)
	}
}

func TestObserveServiceReadyStillDecidesOnTheExitCodeOnly(t *testing.T) {
	for _, exit := range []int{0, 1} {
		engine := &diagnosisEngine{state: containertypes.State{Status: "running", Running: true}, checkOutput: "some output\n", checkExit: exit}
		runtime, spec := diagnosisFixture(engine)
		result, err := runtime.ObserveServiceReady(context.Background(), spec)
		want := appRuntime.OutcomePending
		if exit == 0 {
			want = appRuntime.OutcomeConfirmed
		}
		if err != nil || result.Outcome != want {
			t.Fatalf("exit %d: result=%+v err=%v", exit, result, err)
		}
	}
}

// First start tells a container awaiting its first start from one whose
// process exited after it started: only the first is started.
func TestObserveServiceStartStartsOnlyAContainerThatNeverStarted(t *testing.T) {
	starts := func(engine *diagnosisEngine) int {
		count := 0
		for _, event := range engine.containerEvents {
			if event == "start" {
				count++
			}
		}
		return count
	}
	created := &diagnosisEngine{state: containertypes.State{Status: containertypes.StateCreated}}
	runtime, spec := diagnosisFixture(created)
	observed, err := runtime.ObserveServiceStart(context.Background(), spec)
	if err != nil || observed.Ready || observed.Exited || starts(created) != 1 || observed.ObservedAt.IsZero() {
		t.Fatalf("created: %+v err=%v starts=%d", observed, err, starts(created))
	}
	exited := &diagnosisEngine{state: containertypes.State{Status: containertypes.StateExited, ExitCode: 1}}
	runtime, spec = diagnosisFixture(exited)
	observed, err = runtime.ObserveServiceStart(context.Background(), spec)
	if err != nil || !observed.Exited || observed.ExitCode != 1 || observed.Ready || starts(exited) != 0 || exited.execs != 0 {
		t.Fatalf("exited: %+v err=%v starts=%d execs=%d", observed, err, starts(exited), exited.execs)
	}
	for _, exit := range []int{0, 1} {
		running := &diagnosisEngine{state: containertypes.State{Status: containertypes.StateRunning, Running: true}, checkExit: exit}
		runtime, spec = diagnosisFixture(running)
		observed, err = runtime.ObserveServiceStart(context.Background(), spec)
		if err != nil || observed.Ready != (exit == 0) || observed.Exited || starts(running) != 0 {
			t.Fatalf("running, readiness exit %d: %+v err=%v", exit, observed, err)
		}
	}
	// The recovery path still restarts an exited service on observation.
	restarted := &diagnosisEngine{state: containertypes.State{Status: containertypes.StateExited, ExitCode: 1}}
	runtime, spec = diagnosisFixture(restarted)
	if result, err := runtime.ObserveServiceReady(context.Background(), spec); err != nil || result.Outcome != appRuntime.OutcomePending || starts(restarted) != 1 {
		t.Fatalf("recovery observation: %+v err=%v starts=%d", result, err, starts(restarted))
	}
}
