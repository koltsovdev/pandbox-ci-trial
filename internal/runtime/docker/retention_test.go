package docker

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"net"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/containerd/errdefs"
	"github.com/koltsovdev/pandbox/internal/environment"
	appRuntime "github.com/koltsovdev/pandbox/internal/runtime"
	"github.com/koltsovdev/pandbox/internal/runtimewire"
	containertypes "github.com/moby/moby/api/types/container"
	"github.com/moby/moby/client"
)

type retentionEngine struct {
	failureEngine
	stops          int
	stopErr        error
	afterStop      func()
	unsafe         bool
	requireBounded bool
}

func (e *retentionEngine) ContainerInspect(ctx context.Context, id string, o client.ContainerInspectOptions) (client.ContainerInspectResult, error) {
	if _, bounded := ctx.Deadline(); e.requireBounded && !bounded {
		return client.ContainerInspectResult{}, errors.New("unbounded retained container inspection")
	}
	got, err := e.failureEngine.ContainerInspect(ctx, id, o)
	if err == nil {
		got.Container.HostConfig = &containertypes.HostConfig{AutoRemove: e.unsafe, RestartPolicy: containertypes.RestartPolicy{Name: containertypes.RestartPolicyUnlessStopped}}
	}
	return got, err
}
func (e *retentionEngine) ContainerStop(ctx context.Context, id string, o client.ContainerStopOptions) (client.ContainerStopResult, error) {
	e.stops++
	if _, ok := ctx.Deadline(); !ok {
		return client.ContainerStopResult{}, errors.New("unbounded stop")
	}
	if e.afterStop != nil {
		e.afterStop()
	} else {
		*e.containerRunning = false
	}
	return client.ContainerStopResult{}, e.stopErr
}
func ownedRetentionEngine() (*retentionEngine, appRuntime.Sandbox) {
	running := true
	e := &retentionEngine{failureEngine: failureEngine{containerRunning: &running, containerImage: "sha256:frozen", containerLabels: map[string]string{
		managedLabel: "true", installationLabel: "test-installation", sessionLabel: "session", roleLabel: workspaceRole, operationLabel: "operation", specFingerprintLabel: "fingerprint", runtimeProtocolLabel: appRuntime.AgentProtocolV1, runtimeContractLabel: "8",
	}}}
	expected := appRuntime.Sandbox{ContainerID: "container", SessionID: "session", Role: appRuntime.RoleWorkspace, OperationID: "operation", SpecFingerprint: "fingerprint", ImageID: "sha256:frozen"}
	return e, expected
}
func TestRetentionStopReadsBackAndNeverRemoves(t *testing.T) {
	for _, kind := range []string{"running", "already-stopped", "lost-stop-response", "readback-timeout", "fenced-after-inspect", "foreign-installation", "foreign-session", "foreign-operation", "foreign-image", "unsafe-auto-remove"} {
		t.Run(kind, func(t *testing.T) {
			e, expected := ownedRetentionEngine()
			e.requireBounded = true
			r := &Runtime{engine: e, installationID: "test-installation"}
			wantError := false
			switch kind {
			case "already-stopped":
				*e.containerRunning = false
			case "lost-stop-response":
				e.stopErr = errors.New("response lost")
			case "readback-timeout":
				wantError = true
				e.afterStop = func() { e.containerInspectErr = context.DeadlineExceeded }
			case "fenced-after-inspect":
				wantError = true
				fence := &delayedFenceContext{done: make(chan struct{})}
				r.mutationCtx = fence
				e.afterInspect = fence.expire
			case "foreign-installation":
				wantError = true
				e.containerLabels[installationLabel] = "neighbor"
			case "foreign-session":
				wantError = true
				e.containerLabels[sessionLabel] = "neighbor"
			case "foreign-operation":
				wantError = true
				e.containerLabels[operationLabel] = "neighbor"
			case "foreign-image":
				wantError = true
				e.containerImage = "sha256:neighbor"
			case "unsafe-auto-remove":
				wantError = true
				e.unsafe = true
			}
			got, err := r.Stop(t.Context(), expected)
			if (err != nil) != wantError {
				t.Fatalf("stop=%+v error=%v", got, err)
			}
			if !wantError && got.Running {
				t.Fatal("stopped published without proof")
			}
			if slices.Contains(e.containerEvents, "remove") || slices.Contains(e.containerEvents, "start") {
				t.Fatalf("destructive/restart events=%v", e.containerEvents)
			}
			if wantError && kind != "readback-timeout" && e.stops != 0 {
				t.Fatalf("unsafe stop=%d", e.stops)
			}
			if kind == "lost-stop-response" && e.stops != 1 {
				t.Fatal("lost response dispatched duplicate stop")
			}
		})
	}
}

// A container Docker reports as not found, before the stop or at its
// read-back, is reported missing; an error that does not say so is not.
func TestRetentionStopReportsAMissingContainer(t *testing.T) {
	for _, kind := range []string{"missing-before-stop", "missing-at-read-back", "transport-error"} {
		t.Run(kind, func(t *testing.T) {
			e, expected := ownedRetentionEngine()
			r := &Runtime{engine: e, installationID: "test-installation"}
			notFound := fmt.Errorf("No such container: container: %w", errdefs.ErrNotFound)
			switch kind {
			case "missing-before-stop":
				e.containerInspectErr = notFound
			case "missing-at-read-back":
				e.afterStop = func() { e.containerInspectErr = notFound }
			case "transport-error":
				e.containerInspectErr = errors.New("connection refused")
			}
			_, err := r.Stop(t.Context(), expected)
			missing := errors.Is(err, appRuntime.ErrSandboxContainerMissing)
			if err == nil || missing != (kind != "transport-error") {
				t.Fatalf("err=%v missing=%v", err, missing)
			}
			if slices.Contains(e.containerEvents, "remove") || slices.Contains(e.containerEvents, "start") || slices.Contains(e.containerEvents, "create") {
				t.Fatalf("events=%v", e.containerEvents)
			}
		})
	}
	// Not-found of another object (the service image, during the identity
	// check) is no proof that the requested container is gone: the stop
	// fails, nothing is stopped, and no stop proof follows.
	t.Run("image-missing-on-identity-check", func(t *testing.T) {
		base, _ := ownedRetentionEngine()
		base.containerImage = "sha256:" + strings.Repeat("a", 64)
		base.containerLabels[roleLabel] = serviceRole
		base.containerLabels["io.pandbox.service-id"] = "mongo"
		base.containerLabels["io.pandbox.service-image"] = base.containerImage
		e := &imageMissingEngine{retentionEngine: base}
		spec := appRuntime.ServiceResourceSpec{ContainerID: "container", SessionID: "session", OperationID: "operation", SpecFingerprint: "fingerprint", Manifest: environment.Service{ID: "mongo", Image: base.containerImage, PlatformDigest: base.containerImage}}
		r := &Runtime{engine: e, installationID: "test-installation"}
		err := r.StopServiceContainer(t.Context(), spec)
		if err == nil || errors.Is(err, appRuntime.ErrSandboxContainerMissing) || !errdefs.IsNotFound(err) || base.stops != 0 || !*base.containerRunning {
			t.Fatalf("err=%v stops=%d", err, base.stops)
		}
	})
}

// imageMissingEngine answers that an image does not exist.
type imageMissingEngine struct{ *retentionEngine }

func (*imageMissingEngine) ImageInspect(context.Context, string, ...client.ImageInspectOption) (client.ImageInspectResult, error) {
	return client.ImageInspectResult{}, fmt.Errorf("No such image: %w", errdefs.ErrNotFound)
}

func TestUnsupportedLabelsProduceTypedEvidenceOnlyAfterOwnership(t *testing.T) {
	e, expected := ownedRetentionEngine()
	r := &Runtime{engine: e, installationID: "test-installation"}
	_, err := r.OpenAgent(t.Context(), expected)
	var evidence *appRuntime.RuntimeIncompatibility
	if !errors.As(err, &evidence) || evidence.Contract != "8" {
		t.Fatalf("positive evidence=%v", err)
	}
	e.containerLabels[installationLabel] = "neighbor"
	_, err = r.OpenAgent(t.Context(), expected)
	evidence = nil
	if errors.As(err, &evidence) || err == nil {
		t.Fatalf("foreign ownership classified incompatible: %v", err)
	}
	e.containerLabels[installationLabel] = "test-installation"
	delete(e.containerLabels, runtimeContractLabel)
	_, err = r.OpenAgent(t.Context(), expected)
	evidence = nil
	if !errors.As(err, &evidence) || evidence.ReasonCode != "runtime_contract_missing" {
		t.Fatalf("missing labels were not explicitly classified: %v", err)
	}
}

func TestRetentionServiceStopRequiresFrozenOwner(t *testing.T) {
	for _, foreign := range []string{"", "installation", "service", "operation", "image"} {
		t.Run(foreign, func(t *testing.T) {
			e, _ := ownedRetentionEngine()
			e.requireBounded = true
			e.containerImage = "sha256:" + strings.Repeat("a", 64)
			e.containerLabels[roleLabel] = serviceRole
			e.containerLabels["io.pandbox.service-id"] = "mongo"
			e.containerLabels["io.pandbox.service-image"] = e.containerImage
			spec := appRuntime.ServiceResourceSpec{ContainerID: "container", SessionID: "session", OperationID: "operation", SpecFingerprint: "fingerprint", Manifest: environment.Service{ID: "mongo", Image: e.containerImage, PlatformDigest: e.containerImage}}
			switch foreign {
			case "installation":
				e.containerLabels[installationLabel] = "neighbor"
			case "service":
				e.containerLabels["io.pandbox.service-id"] = "redis"
			case "operation":
				e.containerLabels[operationLabel] = "neighbor"
			case "image":
				e.containerImage = "sha256:neighbor"
			}
			r := &Runtime{engine: e, installationID: "test-installation"}
			err := r.StopServiceContainer(t.Context(), spec)
			if foreign == "" && (err != nil || *e.containerRunning) {
				t.Fatal("service stop unconfirmed", err)
			}
			if foreign != "" && (err == nil || e.stops != 0) {
				t.Fatal("foreign service stopped", err)
			}
		})
	}
}

func TestRetainedServiceDeleteRechecksFenceAfterInspection(t *testing.T) {
	e, _ := ownedRetentionEngine()
	e.containerImage = "sha256:" + strings.Repeat("a", 64)
	e.containerLabels[roleLabel] = serviceRole
	e.containerLabels["io.pandbox.service-id"] = "mongo"
	e.containerLabels["io.pandbox.service-image"] = e.containerImage
	fence := &delayedFenceContext{done: make(chan struct{})}
	e.afterInspect = fence.expire
	r := &Runtime{engine: e, installationID: "test-installation", mutationCtx: fence}
	err := r.DeleteServiceContainer(t.Context(), appRuntime.ServiceResourceSpec{SessionID: "session", OperationID: "operation", SpecFingerprint: "fingerprint", Manifest: environment.Service{ID: "mongo", Image: e.containerImage}})
	if err == nil || len(e.containerEvents) != 0 {
		t.Fatalf("stale service removal=%v events=%v", err, e.containerEvents)
	}
}

// Exercise the production framed, authenticated handshake independently of the
// unsupported-label fixture. A foreign identity never grants retention rights.
func TestAuthenticatedHandshakeContractRejectionIsTyped(t *testing.T) {
	for _, kind := range []string{"missing-process-contract", "missing-protocol-build", "foreign-session", "foreign-incarnation"} {
		t.Run(kind, func(t *testing.T) {
			e, expected := ownedRetentionEngine()
			e.containerLabels[runtimeContractLabel] = appRuntime.CurrentContractDigest()
			expected.RuntimeIncarnation = "incarnation"
			identity := appRuntime.AgentIdentity{Protocol: appRuntime.AgentProtocolV1, Contract: appRuntime.CurrentContractDigest(), InstallationID: "test-installation", SessionID: "session", Role: appRuntime.RoleWorkspace, Incarnation: "incarnation", Capabilities: []string{"cgroup_v2", "cgroup_kill", "atomic_cgroup_launch"}}
			switch kind {
			case "missing-protocol-build":
				identity.Protocol, identity.Contract = "", ""
			case "foreign-session":
				identity.SessionID = "neighbor"
			case "foreign-incarnation":
				identity.Incarnation = "neighbor"
			}
			var payload bytes.Buffer
			if err := runtimewire.WriteFrame(&payload, struct {
				Type string `json:"type"`
				appRuntime.AgentIdentity
			}{Type: "agent_hello", AgentIdentity: identity}); err != nil {
				t.Fatal(err)
			}
			frame := make([]byte, 8)
			frame[0] = 1
			binary.BigEndian.PutUint32(frame[4:], uint32(payload.Len()))
			frame = append(frame, payload.Bytes()...)
			left, right := net.Pipe()
			t.Cleanup(func() { left.Close(); right.Close() })
			e.attach = client.ExecAttachResult{HijackedResponse: client.HijackedResponse{Conn: left, Reader: bufio.NewReader(left)}}
			done := make(chan struct{})
			go func() { defer close(done); _, _ = right.Write(frame) }()
			r := &Runtime{engine: e, installationID: "test-installation"}
			ctx, cancel := context.WithTimeout(t.Context(), time.Second)
			defer cancel()
			_, err := r.OpenAgent(ctx, expected)
			var incompatible *appRuntime.RuntimeIncompatibility
			if kind == "foreign-session" || kind == "foreign-incarnation" {
				if !errors.Is(err, appRuntime.ErrSandboxIdentityMismatch) || errors.As(err, &incompatible) {
					t.Fatalf("foreign handshake=%v", err)
				}
			} else if !errors.As(err, &incompatible) || !errors.Is(err, appRuntime.ErrUnsupportedRuntime) || (kind == "missing-process-contract" && incompatible.ReasonCode != "runtime_capabilities_incompatible") || (kind != "missing-process-contract" && incompatible.ReasonCode != "runtime_contract_missing") {
				t.Fatalf("authenticated contract rejection=%v", err)
			}
			<-done
		})
	}
}
