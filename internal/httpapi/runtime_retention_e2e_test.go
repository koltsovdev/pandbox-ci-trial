//go:build e2e

package httpapi

import (
	"archive/tar"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/containerd/errdefs"
	"github.com/koltsovdev/pandbox/internal/auth"
	"github.com/koltsovdev/pandbox/internal/credentials"
	"github.com/koltsovdev/pandbox/internal/environment"
	"github.com/koltsovdev/pandbox/internal/execution"
	"github.com/koltsovdev/pandbox/internal/integrations"
	appRuntime "github.com/koltsovdev/pandbox/internal/runtime"
	dockerRuntime "github.com/koltsovdev/pandbox/internal/runtime/docker"
	"github.com/koltsovdev/pandbox/internal/session"
	"github.com/koltsovdev/pandbox/internal/store/mongodb"
	terminalDomain "github.com/koltsovdev/pandbox/internal/terminal"
	"github.com/koltsovdev/pandbox/internal/testutil/retainedfiles"
	workspaceDomain "github.com/koltsovdev/pandbox/internal/workspace"
	containertypes "github.com/moby/moby/api/types/container"
	mounttypes "github.com/moby/moby/api/types/mount"
	"github.com/moby/moby/client"
)

// The current prepared image is used only as a persistent-filesystem fixture.
// An obsolete contract label is set at creation, exercising the production pre-handshake
// policy; this does not claim historical runtime binary compatibility.
func createRetainedDockerFixture(t *testing.T, ctx context.Context, docker *client.Client, installation, id, role, op, fp, image, build, network, volume, target, script string) string {
	t.Helper()
	labels := ciResourceLabels(t)
	for k, v := range map[string]string{"io.pandbox.managed": "true", "io.pandbox.installation-id": installation, "io.pandbox.session-id": id, "io.pandbox.role": role, "io.pandbox.operation-id": op, "io.pandbox.spec-fingerprint": fp, "io.pandbox.runtime.protocol": appRuntime.AgentProtocolV1, "io.pandbox.runtime.contract": build} {
		labels[k] = v
	}
	if role == "service" {
		labels["io.pandbox.service-id"] = "mongo"
		labels["io.pandbox.service-image"] = image
	}
	host := &containertypes.HostConfig{AutoRemove: false, RestartPolicy: containertypes.RestartPolicy{Name: containertypes.RestartPolicyUnlessStopped}, Resources: containertypes.Resources{Memory: 128 << 20}, LogConfig: containertypes.LogConfig{Type: "json-file", Config: map[string]string{"max-size": "1m", "max-file": "1"}}}
	if network != "" {
		host.NetworkMode = containertypes.NetworkMode(network)
	}
	if target != "" {
		host.Mounts = []mounttypes.Mount{{Type: mounttypes.TypeVolume, Source: volume, Target: target}}
	}
	created, err := docker.ContainerCreate(ctx, client.ContainerCreateOptions{Name: func() string {
		if role == "service" {
			return "pandbox-" + id + "-mongo"
		}
		return "pandbox-" + id + "-" + role
	}(), Config: &containertypes.Config{Image: image, User: "root", Entrypoint: []string{"/bin/sh"}, Cmd: []string{"-c", script + "; exec sleep 300"}, Labels: labels}, HostConfig: host})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		cleanup, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_, _ = docker.ContainerRemove(cleanup, created.ID, client.ContainerRemoveOptions{Force: true, RemoveVolumes: true})
	})
	if _, err = docker.ContainerStart(ctx, created.ID, client.ContainerStartOptions{}); err != nil {
		t.Fatal(err)
	}
	return created.ID
}

func copyRetainedControl(t *testing.T, ctx context.Context, docker *client.Client, id, path, want string) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		data, err := docker.CopyFromContainer(ctx, id, client.CopyFromContainerOptions{SourcePath: path})
		if err == nil {
			reader := tar.NewReader(data.Content)
			_, err = reader.Next()
			if err == nil {
				bytes, e := io.ReadAll(reader)
				data.Content.Close()
				if e == nil && string(bytes) == want {
					return
				}
				t.Fatalf("retained control=%q error=%v", bytes, e)
			}
			data.Content.Close()
		}
		if time.Now().After(deadline) {
			t.Fatalf("copy persistent control: %v", err)
		}
		time.Sleep(25 * time.Millisecond)
	}
}

func TestIncompatibleSandboxRetainsDataUntilConfirmedDelete(t *testing.T) {
	uri, image := os.Getenv("MONGO_TEST_URI"), os.Getenv("PANDBOX_TEST_SANDBOX_IMAGE")
	if uri == "" || image == "" {
		if os.Getenv("REQUIRE_MONGO") == "1" {
			t.Fatal("Mongo and prepared image required")
		}
		t.Skip("Mongo and prepared image required")
	}
	parsed, err := url.Parse(uri)
	if err != nil {
		t.Fatal(err)
	}
	parsed.Path = fmt.Sprintf("/pandbox_retention_%d", time.Now().UnixNano())
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Minute)
	defer cancel()
	store, err := mongodb.Open(ctx, parsed.String())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close(context.Background()) })
	seedReadyDefaultE2E(t, ctx, store, image, os.Getenv("PANDBOX_TEST_WORKSPACE_IMAGE"))
	installation, err := store.InstallationID(ctx)
	if err != nil {
		t.Fatal(err)
	}
	prepareCIAuthVolume(t, installation)
	rt, err := dockerRuntime.Open(installation, slog.Default())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = rt.Close() })
	retainedfiles.Register(t, store, installation)
	docker, err := client.New(client.FromEnv)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = docker.Close() })
	base, err := rt.ResolveImage(ctx, image)
	if err != nil {
		t.Fatal(err)
	}
	serviceRef, serviceDigest := os.Getenv("PANDBOX_TEST_SERVICE_IMAGE"), os.Getenv("PANDBOX_TEST_SERVICE_PLATFORM_DIGEST")
	if serviceRef == "" || serviceDigest == "" {
		t.Fatal("the existing MongoDB image and platform digest are required")
	}
	serviceImage, err := rt.ResolveImage(ctx, serviceRef)
	if err != nil {
		t.Fatal(err)
	}
	id := appRuntime.NewRequestID("retained")
	now := time.Now().UTC()
	l := session.NewLifecycle(id, now)
	l.Provision.Spec.BaseImage = base
	l.Provision.Spec.Fingerprint = strings.Repeat("b", 64)
	l.Provision.Step = session.StepObserveReady
	l.NextAttemptAt = nil
	op, fp := l.Provision.OperationID, l.Provision.Spec.Fingerprint
	manifest := environment.Service{ID: "mongo", Version: "7", Image: serviceImage, PlatformDigest: serviceDigest, MongoMode: "standalone"}
	spec := appRuntime.ServiceResourceSpec{SessionID: id, OperationID: op, SpecFingerprint: fp, Manifest: manifest}
	if _, err = rt.EnsureServiceNetwork(ctx, id, op, fp); err != nil {
		t.Fatal(err)
	}
	network := "pandbox-" + id + "-services"
	t.Cleanup(func() {
		cleanup, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_ = rt.DeleteServiceNetwork(cleanup, id, op, fp)
	})
	if _, err = rt.EnsureServiceVolume(ctx, spec); err != nil {
		t.Fatal(err)
	}
	volume := "pandbox-" + id + "-mongo-data"
	t.Cleanup(func() {
		cleanup, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_ = rt.DeleteServiceVolume(cleanup, spec)
	})
	workspaceID := createRetainedDockerFixture(t, ctx, docker, installation, id, appRuntime.RoleWorkspace, op, fp, base, "8", network, "", "/home/sandbox", "printf workspace-data > /home/sandbox/retention-control")
	serviceID := createRetainedDockerFixture(t, ctx, docker, installation, id, "service", op, fp, serviceImage, "8", network, volume, "/data/db", "printf service-data > /data/db/retention-control")
	neighborID := createRetainedDockerFixture(t, ctx, docker, installation, appRuntime.NewRequestID("neighbor"), appRuntime.RoleLogin, "neighbor-op", "neighbor-fp", base, appRuntime.CurrentContractDigest(), "", "", "", "true")
	copyRetainedControl(t, ctx, docker, workspaceID, "/home/sandbox/retention-control", "workspace-data")
	copyRetainedControl(t, ctx, docker, serviceID, "/data/db/retention-control", "service-data")
	beforeWorkspace, _ := docker.ContainerInspect(ctx, workspaceID, client.ContainerInspectOptions{})
	beforeService, _ := docker.ContainerInspect(ctx, serviceID, client.ContainerInspectOptions{})
	beforeNeighbor, _ := docker.ContainerInspect(ctx, neighborID, client.ContainerInspectOptions{})
	beforeNetwork, _ := docker.NetworkInspect(ctx, network, client.NetworkInspectOptions{})
	l.Provision.Spec.Environment = &environment.Resolution{Services: []environment.Service{manifest}, BaseImage: base, WorkspaceImage: base, Platform: "linux/amd64"}
	l.Provision.Spec.ServiceSteps = []session.FrozenServiceStep{{ID: "mongo", ContainerID: serviceID, Ready: true}}
	l.Provision.ServiceNetworkConfirmed = true
	rec := session.Record{ID: id, OwnerID: "owner", ContainerID: workspaceID, Status: session.StateFailed, CleanupPending: true, RuntimeReachable: false, RuntimeProtocol: appRuntime.AgentProtocolV1, RuntimeContract: "8", RuntimeIncarnation: "old", Capabilities: []string{}, Tools: []session.Tool{}, IdempotencyKey: id, RequestFingerprint: strings.Repeat("a", 64), SandboxImage: base, Lifecycle: l, CreatedAt: now, UpdatedAt: now, Environment: l.Provision.Spec.Environment}
	rec, outcome, err := store.InsertSessionIntentRecord(ctx, rec, 0)
	if err != nil || outcome != session.LifecycleApplied {
		t.Fatal(err, outcome)
	}
	profile := appRuntime.ProcessProfile{Version: 1, ID: "sandbox-user-v1", Digest: strings.Repeat("a", 64)}
	tr := terminalDomain.Record{ID: "pending-" + id, OwnerID: "owner", SessionID: id, OperationID: "open-" + id, RequestFingerprint: strings.Repeat("a", 64), Generation: 1, Title: "Old Terminal", Argv: []string{"/bin/bash"}, WorkingDir: "/home/sandbox", Environment: []string{}, Columns: 80, Rows: 24, RuntimeIncarnation: "old", ProcessProfileID: profile.ID, ProcessProfileDigest: profile.Digest, State: terminalDomain.StateStopping, CloseOperationID: "original-close", CreatedAt: now}
	if _, err = store.InsertTerminal(ctx, tr); err != nil {
		t.Fatal(err)
	}
	job := execution.Record{ID: "job-" + id, OwnerID: "owner", SessionID: id, IdempotencyKey: "job-" + id, SpecFingerprint: strings.Repeat("c", 64), Argv: []string{"sleep", "300"}, WorkingDir: "/home/sandbox", Environment: []string{}, Status: execution.StateRunning, RuntimeIncarnation: "old", CreatedAt: now}
	if _, err = store.InsertExecution(ctx, job); err != nil {
		t.Fatal(err)
	}
	sessions, err := session.NewService(store, rt, e2eProvisioner{runtime: rt}, e2eImages{image: image})
	if err != nil {
		t.Fatal(err)
	}
	quotaManager, outputBudget := outputBudgetE2E(t, ctx, store, sessions, rt)
	defer quotaManager.Close()
	authService, e := auth.NewService(store)
	if e != nil {
		t.Fatal(e)
	}
	terminals, err := terminalDomain.NewService(ctx, store, sessions, rt, slog.Default(), terminalDomain.WithClosePolicy(authService))
	if err != nil {
		t.Fatal(err)
	}
	defer terminals.Shutdown()
	executions, err := execution.NewService(store, sessions, rt, 1, slog.Default())
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		shutdown, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_ = executions.Shutdown(shutdown)
	}()
	executions.SetOutputBudget(outputBudget)
	// Follow production startup ordering, including inventory recovery before
	// the lifecycle worker has classified the old failed container.
	if err = terminals.Reconcile(ctx); err != nil {
		t.Fatal(err)
	}
	if err = executions.Reconcile(ctx); err != nil {
		t.Fatal(err)
	}
	pending, err := terminals.Get(ctx, "owner", tr.ID)
	if err != nil || pending.State != terminalDomain.StateStopping || pending.ClosedAt != nil {
		t.Fatalf("startup finished Close before Docker proof: %+v %v", pending, err)
	}
	pendingJob, err := store.ExecutionByID(ctx, job.ID)
	if err != nil || pendingJob.Status != execution.StateRunning {
		t.Fatalf("startup released execution before Docker proof: %+v %v", pendingJob, err)
	}
	var controller *session.Controller
	start := func(generation int64) {
		var e error
		controller, e = session.NewController(ctx, generation, store, rt, rt, e2eProvisioner{runtime: rt}, e2eImages{image: image}, session.DefaultControllerConfig(), slog.Default())
		if e != nil {
			t.Fatal(e)
		}
		if e = sessions.SetController(controller); e != nil {
			t.Fatal(e)
		}
		controller.SetResourceRecovery(runtimeLossE2ERecovery{terminal: terminals, executions: executions})
		controller.Start()
		if e = sessions.Reconcile(ctx); e != nil {
			t.Fatal(e)
		}
	}
	start(1)
	defer func() { _ = controller.Close() }()
	waitRetained := func(generation int64) session.Record {
		deadline := time.Now().Add(30 * time.Second)
		for {
			current, e := sessions.Get(ctx, "owner", id)
			if e != nil {
				t.Fatal(e)
			}
			if current.Status == session.StateIncompatible && current.Incompatibility.Stage == "stopped" && current.Lifecycle.ResourcesRecoveredGeneration == generation && current.Lifecycle.NextAttemptAt == nil {
				return current
			}
			if time.Now().After(deadline) {
				t.Fatalf("retention did not converge: %+v", current)
			}
			time.Sleep(50 * time.Millisecond)
		}
	}
	stopped := waitRetained(1)
	if *stopped.NamespaceSlot != *rec.NamespaceSlot || stopped.DisplayIdentity.Name != rec.DisplayIdentity.Name {
		t.Fatal("retention released identity")
	}
	afterWorkspace, e := docker.ContainerInspect(ctx, workspaceID, client.ContainerInspectOptions{})
	if e != nil || afterWorkspace.Container.State.Running || afterWorkspace.Container.ID != workspaceID {
		t.Fatal("workspace not retained", e)
	}
	afterService, e := docker.ContainerInspect(ctx, serviceID, client.ContainerInspectOptions{})
	if e != nil || afterService.Container.State.Running || afterService.Container.ID != serviceID {
		t.Fatal("service not retained", e)
	}
	for _, pair := range [][2][]containertypes.MountPoint{{beforeWorkspace.Container.Mounts, afterWorkspace.Container.Mounts}, {beforeService.Container.Mounts, afterService.Container.Mounts}} {
		canonical := func(mounts []containertypes.MountPoint) []containertypes.MountPoint {
			copy := slices.Clone(mounts)
			slices.SortFunc(copy, func(a, b containertypes.MountPoint) int { return cmp.Compare(a.Destination, b.Destination) })
			return copy
		}
		// Docker does not promise order. Compare every field of the same mount
		// set; missing/replaced sources, volumes, modes or flags still fail.
		if !reflect.DeepEqual(canonical(pair[0]), canonical(pair[1])) {
			t.Fatalf("retention changed mounts: before=%+v after=%+v", pair[0], pair[1])
		}
	}
	afterNetwork, e := docker.NetworkInspect(ctx, network, client.NetworkInspectOptions{})
	if e != nil || afterNetwork.Network.ID != beforeNetwork.Network.ID {
		t.Fatal("retention changed network", e)
	}
	copyRetainedControl(t, ctx, docker, workspaceID, "/home/sandbox/retention-control", "workspace-data")
	copyRetainedControl(t, ctx, docker, serviceID, "/data/db/retention-control", "service-data")
	ended, e := terminals.Get(ctx, "owner", tr.ID)
	if e != nil || ended.State != terminalDomain.StateEnded || ended.ClosedAt == nil || ended.EndReason != terminalDomain.EndRuntimeIncompatible || ended.ExitCode != nil {
		t.Fatalf("pending close=%+v %v", ended, e)
	}
	waitRuntimeLossExecutionState(t, ctx, executions, job.ID, execution.StateLost)
	t.Log("PANDBOX_CI_PASS:runtime-retention-data-and-pending-close")
	_ = controller.Close()
	start(2)
	waitRetained(2)
	copyRetainedControl(t, ctx, docker, workspaceID, "/home/sandbox/retention-control", "workspace-data")
	t.Log("PANDBOX_CI_PASS:runtime-retention-manager-restart")
	if _, e = authService.Bootstrap(ctx, "owner"); e != nil {
		t.Fatal(e)
	}
	_, token, e := authService.CreateServiceToken(ctx, "retention", []string{"sessions:read", "sessions:write", "terminals:read", "terminals:write", "executions:read", "executions:write"})
	if e != nil {
		t.Fatal(e)
	}
	ready := NewReadiness()
	ready.SetReady(true)
	wm, e := workspaceDomain.NewManager(ctx, workspaceDomain.ServiceSource{Sessions: sessions, Terminals: terminals}, workspaceDomain.DefaultConfig())
	if e != nil {
		t.Fatal(e)
	}
	defer wm.Close()
	handler, e := NewHandler(HandlerConfig{Readiness: ready, Dependencies: rt, DependencyCheckTimeout: time.Second, Auth: authService, Sessions: sessions, Terminals: terminals, Executions: executions, Workspace: wm, Logger: slog.Default()})
	if e != nil {
		t.Fatal(e)
	}
	server := httptest.NewServer(handler)
	defer server.Close()
	response := apiRequest(t, server.URL, token, http.MethodGet, "/v1/sessions/"+id, "", nil, http.StatusOK)
	var dto struct {
		Session session.Record `json:"session"`
	}
	decodeResponse(t, response, &dto)
	if dto.Session.Incompatibility == nil || dto.Session.Incompatibility.Stage != "stopped" {
		t.Fatal("REST missing stopped projection")
	}
	subscription, e := wm.Subscribe(ctx, "owner")
	if e != nil {
		t.Fatal(e)
	}
	defer subscription.Close()
	for {
		frame, e := subscription.Next(ctx)
		if e != nil {
			t.Fatal(e)
		}
		var message struct {
			Type string          `json:"type"`
			Kind string          `json:"kind"`
			ID   string          `json:"id"`
			Data json.RawMessage `json:"data"`
		}
		if e = json.Unmarshal(frame, &message); e != nil {
			t.Fatal(e)
		}
		if message.Kind == "session" && message.ID == id {
			var projected workspaceDomain.Session
			if e = json.Unmarshal(message.Data, &projected); e != nil {
				t.Fatal(e)
			}
			left, _ := json.Marshal(projected.Incompatibility)
			right, _ := json.Marshal(dto.Session.Incompatibility)
			if string(left) != string(right) {
				t.Fatalf("Workspace/REST retention contract diverged: %s / %s", left, right)
			}
			break
		}
		if message.Type == "snapshot.end" {
			t.Fatal("Workspace snapshot hid retained Sandbox")
		}
	}
	rejected := apiRequest(t, server.URL, token, http.MethodDelete, "/v1/sessions/"+id, "", nil, http.StatusConflict)
	rejected.Body.Close()
	// Create and operate a current workspace using the same public API and
	// capacity-one execution service. Wait for project/context readiness, not only
	// a running container. No test PATH or direct retention helper.
	freshResponse := apiRequestOneOf(t, server.URL, token, http.MethodPost, "/v1/sessions", "fresh-after-retention", map[string]any{"profile_id": "default", "profile_revision": 1}, http.StatusCreated, http.StatusAccepted)
	decodeResponse(t, freshResponse, &dto)
	freshID := dto.Session.ID
	deadline := time.Now().Add(40 * time.Second)
	for {
		dto.Session, e = sessions.Get(ctx, "owner", freshID)
		if e != nil {
			t.Fatal(e)
		}
		if dto.Session.IsReadyForWork() {
			break
		}
		if dto.Session.Status == session.StateFailed || time.Now().After(deadline) {
			t.Fatalf("fresh sandbox=%+v", dto.Session)
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Cleanup(func() {
		cleanup, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_ = rt.Delete(cleanup, dto.Session.RuntimeIdentity())
	})
	termResponse := apiRequest(t, server.URL, token, http.MethodPost, "/v1/sessions/"+freshID+"/terminals", "fresh-terminal", map[string]any{"title": "Fresh Terminal", "argv": []string{"/bin/sh", "-c", "printf fresh-terminal-ok"}, "working_dir": "/workspace/repo", "environment": []string{}}, http.StatusCreated)
	var tabDTO struct {
		Terminal terminalDomain.Record `json:"terminal"`
	}
	decodeResponse(t, termResponse, &tabDTO)
	terminalURL := "ws" + strings.TrimPrefix(server.URL, "http") + "/v1/terminals/" + tabDTO.Terminal.ID + "/attach?client_id=retention-observer&intent=attach&access=observe"
	socket, _, e := websocket.Dial(ctx, terminalURL, &websocket.DialOptions{HTTPHeader: http.Header{"Authorization": []string{"Bearer " + token}}, Subprotocols: []string{terminalSubprotocol}})
	if e != nil {
		t.Fatal(e)
	}
	waitTerminalText(t, ctx, socket, "fresh-terminal-ok")
	socket.Close(websocket.StatusNormalClosure, "done")
	// The payload exits on its own. A Close that reads it as running and then
	// loses the running->stopping CAS to that natural end is a conflict, so
	// close only once the end is durable. Ending is not closing: Close also
	// releases the ended terminal's resource, so its ClosedAt is checked.
	freshEnded := waitTerminalStatus(t, ctx, server.URL, token, tabDTO.Terminal.ID, terminalDomain.StateEnded)
	if freshEnded.EndReason != terminalDomain.EndShellExited || freshEnded.ClosedAt != nil {
		t.Fatalf("fresh terminal did not end naturally: %+v", freshEnded)
	}
	if _, e = terminals.Close(ctx, "owner", tabDTO.Terminal.ID, "fresh-terminal-close", false); e != nil {
		t.Fatal(e)
	}
	waitTerminalClosed(t, ctx, server.URL, token, tabDTO.Terminal.ID)
	freshJob, e := executions.Create(ctx, execution.CreateRequest{OwnerID: "owner", SessionID: freshID, IdempotencyKey: "fresh-capacity", Argv: []string{"true"}})
	if e != nil {
		t.Fatal(e)
	}
	waitRuntimeLossExecutionState(t, ctx, executions, freshJob.ID, execution.StateSucceeded)
	t.Log("PANDBOX_CI_PASS:runtime-retention-new-sandbox-terminal-capacity")
	accepted := apiRequestOneOf(t, server.URL, token, http.MethodDelete, "/v1/sessions/"+id+"?force=true", "", nil, http.StatusNoContent, http.StatusAccepted)
	accepted.Body.Close()
	deadline = time.Now().Add(30 * time.Second)
	for {
		current, e := store.SessionByID(ctx, id)
		if e != nil {
			t.Fatal(e)
		}
		if current.Status == session.StateDeleted && !current.CleanupPending && current.NamespaceSlot == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("delete did not converge: %+v", current)
		}
		time.Sleep(50 * time.Millisecond)
	}
	for _, container := range []string{workspaceID, serviceID} {
		_, e = docker.ContainerInspect(ctx, container, client.ContainerInspectOptions{})
		if !errdefs.IsNotFound(e) {
			t.Fatalf("confirmed delete retained %s: %v", container, e)
		}
	}
	for _, mount := range beforeWorkspace.Container.Mounts {
		if mount.Type == mounttypes.TypeVolume {
			_, e = docker.VolumeInspect(ctx, mount.Name, client.VolumeInspectOptions{})
			if mount.Destination == "/workspace" || mount.Destination == "/home/sandbox" {
				if e != nil {
					t.Fatalf("workspace/home volume not retained: %s %v", mount.Name, e)
				}
			} else if !errdefs.IsNotFound(e) {
				t.Fatalf("non-file volume survived deletion: %s %v", mount.Name, e)
			}
		}
	}
	if e = rt.CollectDeletedFiles(ctx, time.Now().Add(25*time.Hour), false); e != nil {
		t.Fatal(e)
	}
	for _, mount := range beforeWorkspace.Container.Mounts {
		if mount.Type == mounttypes.TypeVolume {
			if _, e = docker.VolumeInspect(ctx, mount.Name, client.VolumeInspectOptions{}); !errdefs.IsNotFound(e) {
				t.Fatalf("expired file volume still present: %s %v", mount.Name, e)
			}
		}
	}
	if _, e = docker.VolumeInspect(ctx, volume, client.VolumeInspectOptions{}); !errdefs.IsNotFound(e) {
		t.Fatal("service volume not deleted", e)
	}
	if _, e = docker.NetworkInspect(ctx, network, client.NetworkInspectOptions{}); !errdefs.IsNotFound(e) {
		t.Fatal("service network not deleted", e)
	}
	afterNeighbor, e := docker.ContainerInspect(ctx, neighborID, client.ContainerInspectOptions{})
	if e != nil || !afterNeighbor.Container.State.Running || afterNeighbor.Container.State.Pid != beforeNeighbor.Container.State.Pid {
		t.Fatal("neighbor affected", e)
	}
	if _, e = docker.ImageInspect(ctx, base); e != nil {
		t.Fatal("shared image removed", e)
	}
	t.Log("PANDBOX_CI_PASS:runtime-retention-confirmed-delete-neighbor-isolation")

	t.Run("unavailable_guest_close_check_and_force_delete", func(t *testing.T) {
		// Pause only this isolated fixture's guest. Docker metadata remains
		// readable, while the actual production bridge cannot execute requests.
		fresh, err := store.SessionByID(ctx, freshID)
		if err != nil {
			t.Fatal(err)
		}
		if _, err = docker.ContainerPause(ctx, fresh.ContainerID, client.ContainerPauseOptions{}); err != nil {
			t.Fatal(err)
		}
		response := apiRequest(t, server.URL, token, http.MethodGet, "/v1/sessions/"+freshID+"/close-check", "", nil, http.StatusServiceUnavailable)
		var unavailable struct {
			Error struct {
				Code string `json:"code"`
			} `json:"error"`
		}
		if response.Header.Get("X-Request-ID") == "" {
			t.Fatal("close-check has no diagnostic correlation")
		}
		decodeResponse(t, response, &unavailable)
		if unavailable.Error.Code != "close_check_unavailable" {
			t.Fatalf("unexpected inspection error: %+v", unavailable)
		}
		// Canceling confirmation performs no mutation. The unavailable guest
		// and its files remain intact until explicit DELETE force=true.
		unchanged, err := docker.ContainerInspect(ctx, fresh.ContainerID, client.ContainerInspectOptions{})
		if err != nil || !unchanged.Container.State.Paused {
			t.Fatalf("inspection changed guest: %v", err)
		}
		unchangedRecord, err := store.SessionByID(ctx, freshID)
		if err != nil || unchangedRecord.Lifecycle.Delete != nil || unchangedRecord.Lifecycle.PendingDelete != nil {
			t.Fatalf("inspection admitted deletion: %v", err)
		}
		// Normal DELETE cannot close admission in the paused guest. Upgrade that
		// same durable operation via the endpoint used by web's Force delete.
		normal := apiRequestOneOf(t, server.URL, token, http.MethodDelete, "/v1/sessions/"+freshID, "", nil, http.StatusAccepted)
		normal.Body.Close()
		waitClose := time.Now().Add(30 * time.Second)
		for {
			blocked, e := store.SessionByID(ctx, freshID)
			if e != nil {
				t.Fatal(e)
			}
			if blocked.Lifecycle.Delete != nil && blocked.Lifecycle.Delete.Step == session.StepCloseAdmission {
				if blocked.Lifecycle.Delete.RequestedAt.IsZero() {
					t.Fatal("original deletion timestamp missing")
				}
				break
			}
			if time.Now().After(waitClose) {
				t.Fatal("normal deletion did not reach close_admission")
			}
			time.Sleep(50 * time.Millisecond)
		}
		accepted := apiRequestOneOf(t, server.URL, token, http.MethodDelete, "/v1/sessions/"+freshID+"?force=true", "", nil, http.StatusAccepted, http.StatusNoContent)
		accepted.Body.Close()
		deadline := time.Now().Add(30 * time.Second)
		for {
			current, err := store.SessionByID(ctx, freshID)
			if err != nil {
				t.Fatal(err)
			}
			if current.Status == session.StateDeleted && !current.CleanupPending {
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("unavailable guest cleanup pending: %+v", current)
			}
			time.Sleep(50 * time.Millisecond)
		}
		if _, err = docker.ContainerInspect(ctx, fresh.ContainerID, client.ContainerInspectOptions{}); !errdefs.IsNotFound(err) {
			t.Fatalf("deleted guest still exists: %v", err)
		}
		t.Log("PANDBOX_CI_PASS:sandbox-unavailable-inspection-force-delete")
	})
}

func runIncompatibleCodexOwnerRecoveryE2E(t *testing.T, ctx context.Context, store *mongodb.Store, rt *dockerRuntime.Runtime, credentialsService *credentials.Service, service *integrations.Service, installation, ownerID, image string) {
	t.Helper()
	docker, err := client.New(client.FromEnv)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = docker.Close() })
	generation := appRuntime.NewRequestID("old-auth")
	id := "login-" + generation
	op, fp := appRuntime.NewRequestID("old-auth-operation"), strings.Repeat("c", 64)
	local := e2eLocalImage(t, ctx, image)
	container := createRetainedDockerFixture(t, ctx, docker, installation, id, appRuntime.RoleLogin, op, fp, local.ImageID, "8", "", "", "", "true")
	// Cleanup registered by the resource helper must keep its client alive.

	terminalID := "terminal-" + generation
	tr := terminalDomain.Record{ID: terminalID, OwnerID: ownerID, SessionID: id, OperationID: terminalID, RequestFingerprint: strings.Repeat("a", 64), Generation: 1, Title: "Old Codex login", Purpose: terminalDomain.PurposeCodexLogin, TargetGeneration: generation, Argv: []string{"/bin/bash"}, WorkingDir: "/home/sandbox", Environment: []string{}, Columns: 80, Rows: 24, RuntimeIncarnation: "old-auth-incarnation", ProcessProfileID: "sandbox-user-v1", ProcessProfileDigest: strings.Repeat("b", 64), State: terminalDomain.StateStopping, CloseOperationID: "old-auth-close", CreatedAt: time.Now().UTC()}
	if _, err = store.InsertTerminal(ctx, tr); err != nil {
		t.Fatal(err)
	}
	metadata := map[string]any{"schema_version": 1, "revision": 1, "manager_generation": 1, "phase": "active", "step": "verify_and_accept", "operation_id": op, "spec_fingerprint": fp, "generation": generation, "session_id": id, "container_id": container, "image": local.ImageID, "local_image": local, "runtime_incarnation": tr.RuntimeIncarnation, "acceptance": "accepted", "owner_version": 1, "login_transport": "terminal_v1", "login_execution_id": terminalID}
	raw, err := json.Marshal(metadata)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = credentialsService.Put(ctx, ownerID, "codex", "connection", raw); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(30 * time.Second)
	for {
		status, e := service.Status(ctx, ownerID)
		if e != nil {
			t.Fatal(e)
		}
		if status.Codex.State == "unavailable" && status.Codex.Reason == "owner_recovery_blocked" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("old owner with missing private mount did not report blocked recovery: %+v", status.Codex)
		}
		time.Sleep(50 * time.Millisecond)
	}
	if observed, e := rt.Inspect(ctx, container); e != nil || !observed.Running {
		t.Fatal("blocked recovery destroyed the unproven private store", e)
	}
	if err := service.Disconnect(ctx, ownerID, "codex"); err != nil {
		t.Fatal("explicit Disconnect", err)
	}
	if _, err = rt.Inspect(ctx, container); !errors.Is(err, appRuntime.ErrSandboxContainerMissing) {
		t.Fatal("explicit Disconnect did not confirm removal", err)
	}
	ended, err := store.TerminalByID(ctx, terminalID)
	if err != nil || ended.State != terminalDomain.StateEnded || ended.ClosedAt == nil || ended.EndReason != terminalDomain.EndRuntimeIncompatible {
		t.Fatalf("old login=%+v %v", ended, err)
	}
	t.Log("PANDBOX_CI_PASS:codex-incompatible-owner-cleanup")
	// Only explicit Disconnect releases this blocked synthetic connection.
	// The parent proceeds with its ordinary public Connect, production login
	// Terminal and existing external-provider fixture on the current artifact.
}
