package docker

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/containerd/errdefs"
	"github.com/moby/moby/api/pkg/stdcopy"
	containertypes "github.com/moby/moby/api/types/container"
	mounttypes "github.com/moby/moby/api/types/mount"
	"github.com/moby/moby/client"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"

	"github.com/koltsovdev/pandbox/internal/artifact"
	"github.com/koltsovdev/pandbox/internal/config"
	"github.com/koltsovdev/pandbox/internal/diagnostics"
	appRuntime "github.com/koltsovdev/pandbox/internal/runtime"
	"github.com/koltsovdev/pandbox/internal/runtimewire"
)

const (
	managedLabel         = "io.pandbox.managed"
	sessionLabel         = "io.pandbox.session-id"
	roleLabel            = "io.pandbox.role"
	installationLabel    = "io.pandbox.installation-id"
	workspaceRole        = "workspace"
	loginRole            = "login"
	toolInstallerRole    = "tool-installer"
	runtimeProtocolLabel = "io.pandbox.runtime.protocol"
	runtimeContractLabel = "io.pandbox.runtime.contract"
	authContractLabel    = "io.pandbox.runtime.auth-owner-contract"
	operationLabel       = "io.pandbox.operation-id"
	stepLabel            = "io.pandbox.step-id"
	specFingerprintLabel = "io.pandbox.spec-fingerprint"
	bootstrapPATH        = "/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin"
	trustedNode          = "/usr/local/bin/node"
	runtimeBridgePath    = "/opt/pandbox/runtime/bin/pandbox-runtime-bridge"
)

const environmentConfirmationLabel = "io.pandbox.environment-confirmation"

// authCleanupSessionPrefix names the one-off tool installer sessions that
// clear the Codex auth projection: system helpers, not user workloads.
const authCleanupSessionPrefix = "auth-cleanup-"

func (r *Runtime) ClearCodexAuthProjection(ctx context.Context, image, generation string) error {
	if err := r.checkMutation(ctx); err != nil {
		return err
	}
	if strings.TrimSpace(image) == "" {
		return errors.New("auth projection cleanup image is required")
	}
	if strings.TrimSpace(generation) == "" {
		return errors.New("auth projection cleanup generation is required")
	}
	sessionID := authCleanupSessionPrefix + strconv.FormatInt(time.Now().UnixNano(), 36)
	options := client.ContainerCreateOptions{
		Name: "pandbox-" + sessionID,
		Config: &containertypes.Config{
			Image: image, User: "root", WorkingDir: "/projection",
			Cmd: []string{"flock", "-x", "/projection/.pandbox-auth-projection.lock", trustedNode, "-e", `
const fs = require('node:fs');
const directory = '/projection';
const generation = process.argv[1];
if (!/^[A-Za-z0-9][A-Za-z0-9_.-]{0,127}$/.test(generation)) throw new Error('invalid auth projection generation');
const authFile = directory + '/auth.json';
const statusFile = directory + '/status.json';
let statusInfo = null;
try { statusInfo = fs.lstatSync(statusFile); }
catch (error) { if (error.code !== 'ENOENT') throw error; }
if (statusInfo && !statusInfo.isSymbolicLink()) {
  if (!statusInfo.isFile()) throw new Error('legacy auth projection status is not a regular file');
  const status = JSON.parse(fs.readFileSync(statusFile, 'utf8'));
  if (status.generation !== generation) throw new Error('legacy auth projection generation changed');
  let authInfo = null;
  try { authInfo = fs.lstatSync(authFile); }
  catch (error) { if (error.code !== 'ENOENT') throw error; }
  if (authInfo && !authInfo.isFile()) throw new Error('legacy auth projection credential is not a regular file');
  fs.rmSync(authFile, {force: true});
  fs.rmSync(statusFile, {force: true});
} else if (!statusInfo) {
  let authInfo = null;
  try { authInfo = fs.lstatSync(authFile); }
  catch (error) { if (error.code !== 'ENOENT') throw error; }
  if (authInfo && !authInfo.isSymbolicLink()) throw new Error('unowned legacy auth projection credential remains');
}
// Scoped cleanup never unlinks stable symlinks. Publisher and legacy cleanup
// take the same kernel lock, so a replacement generation cannot appear between
// the ownership check above and deletion of the old flat files.
fs.rmSync(directory + '/generations/' + generation, {recursive: true, force: true});
const handle = fs.openSync(directory, 'r');
try { fs.fsyncSync(handle); } finally { fs.closeSync(handle); }
`, generation},
			Labels: map[string]string{managedLabel: "true", installationLabel: r.installationID, sessionLabel: sessionID, roleLabel: toolInstallerRole},
		},
		HostConfig: &containertypes.HostConfig{
			NetworkMode: "none", AutoRemove: false, ReadonlyRootfs: true,
			CapDrop: []string{"ALL"}, SecurityOpt: []string{"no-new-privileges:true"},
			Mounts: []mounttypes.Mount{{Type: mounttypes.TypeVolume, Source: "pandbox-" + r.installationID + "-codex-auth", Target: "/projection"}},
		},
	}
	r.decorateResourceLabels(options.Config.Labels)
	created, err := r.engine.ContainerCreate(ctx, options)
	if err != nil {
		return fmt.Errorf("create auth projection cleaner: %w", err)
	}
	cleaner := appRuntime.Sandbox{ContainerID: created.ID, SessionID: sessionID, Role: toolInstallerRole}
	removed := false
	defer func() {
		if removed {
			return
		}
		cleanupCtx, cancel := context.WithTimeout(r.mutationContext(), 30*time.Second)
		defer cancel()
		_ = r.removeOwnedContainer(cleanupCtx, cleaner, "auth_projection_cleanup")
	}()
	if _, err := r.engine.ContainerStart(ctx, created.ID, client.ContainerStartOptions{}); err != nil {
		return fmt.Errorf("start auth projection cleaner: %w", err)
	}
	wait := r.engine.ContainerWait(ctx, created.ID, client.ContainerWaitOptions{Condition: containertypes.WaitConditionNotRunning})
	select {
	case err := <-wait.Error:
		return fmt.Errorf("wait for auth projection cleaner: %w", err)
	case result := <-wait.Result:
		if result.StatusCode != 0 {
			return fmt.Errorf("auth projection cleaner exited with code %d", result.StatusCode)
		}
	case <-ctx.Done():
		return ctx.Err()
	}
	if err := r.removeOwnedContainer(ctx, cleaner, "auth_projection_cleaned"); err != nil {
		return err
	}
	removed = true
	return nil
}

type engine interface {
	ImageInspect(context.Context, string, ...client.ImageInspectOption) (client.ImageInspectResult, error)
	ContainerCreate(context.Context, client.ContainerCreateOptions) (client.ContainerCreateResult, error)
	ContainerStart(context.Context, string, client.ContainerStartOptions) (client.ContainerStartResult, error)
	ContainerWait(context.Context, string, client.ContainerWaitOptions) client.ContainerWaitResult
	ContainerInspect(context.Context, string, client.ContainerInspectOptions) (client.ContainerInspectResult, error)
	ContainerLogs(context.Context, string, client.ContainerLogsOptions) (client.ContainerLogsResult, error)
	ContainerRemove(context.Context, string, client.ContainerRemoveOptions) (client.ContainerRemoveResult, error)
	ContainerRestart(context.Context, string, client.ContainerRestartOptions) (client.ContainerRestartResult, error)
	ContainerList(context.Context, client.ContainerListOptions) (client.ContainerListResult, error)
	CopyToContainer(context.Context, string, client.CopyToContainerOptions) (client.CopyToContainerResult, error)
	CopyFromContainer(context.Context, string, client.CopyFromContainerOptions) (client.CopyFromContainerResult, error)
	ExecCreate(context.Context, string, client.ExecCreateOptions) (client.ExecCreateResult, error)
	ExecAttach(context.Context, string, client.ExecAttachOptions) (client.ExecAttachResult, error)
	ExecInspect(context.Context, string, client.ExecInspectOptions) (client.ExecInspectResult, error)
	ExecResize(context.Context, string, client.ExecResizeOptions) (client.ExecResizeResult, error)
	Ping(context.Context, client.PingOptions) (client.PingResult, error)
	Close() error
}

type Runtime struct {
	workspaceLimits   *workspaceLimitManager
	resourcePool      *resourcePool
	deletedFilesMu    sync.RWMutex
	deletedFiles      appRuntime.DeletedFilesRepository
	sharedMu          sync.Mutex
	sharedCtx         context.Context
	sharedCancel      context.CancelFunc
	shared            map[string]*sharedChannel
	sharedWG          sync.WaitGroup
	onRecovery        func(string)
	bridgeMu          sync.Mutex
	bridgeCounts      map[string]int
	bridgeWaiters     map[string]int
	bridgeUnconfirmed map[string]*uncertainBridge

	capabilityMu       sync.RWMutex
	capabilityReason   string
	serviceSubnetProof ServiceSubnetProof

	engine            engine
	installationID    string
	deploymentOwner   string
	mutationCtx       context.Context
	logger            *slog.Logger
	authorityMu       sync.RWMutex
	authorityProvider func() appRuntime.ManagerAuthority
	agentConfigMu     sync.RWMutex
	agentEnvironment  []string
	resourceLabels    map[string]string
}

const resourceLabelsEnvironment = config.ResourceLabelsEnvironment

func resourceLabelsFromEnvironment() (map[string]string, error) {
	return config.LoadResourceLabels(os.Getenv)
}

func (r *Runtime) decorateResourceLabels(labels map[string]string) {
	for key, value := range r.resourceLabels {
		if _, reserved := labels[key]; !reserved {
			labels[key] = value
		}
	}
}

func (r *Runtime) ConfigureAgentRuntime(config appRuntime.AgentRuntimeConfig) error {
	values := []struct {
		name  string
		value int
		max   int
	}{
		{"PANDBOX_RUNTIME_MAX_EXECUTIONS", config.MaxExecutions, 1024},
		{"PANDBOX_RUNTIME_MAX_TERMINALS", config.MaxTerminals, 1024},
		{"PANDBOX_RUNTIME_SCROLLBACK_LINES", config.ScrollbackLines, 1_000_000},
		{"PANDBOX_RUNTIME_CLIENT_QUEUE_BYTES", config.ClientQueueBytes, 1 << 30},
		{"PANDBOX_RUNTIME_WORK_QUEUE_BYTES", config.WorkQueueBytes, 1 << 30},
		{"PANDBOX_RUNTIME_WORK_QUEUE_ITEMS", config.WorkQueueItems, 1_000_000},
		{"PANDBOX_RUNTIME_LIVE_BACKLOG_BYTES", config.LiveBacklogBytes, 1 << 30},
		{"PANDBOX_RUNTIME_PARSER_REPLAY_BYTES", config.ParserReplayBytes, 1 << 30},
	}
	environment := make([]string, 0, len(values))
	for _, setting := range values {
		if setting.value <= 0 {
			return fmt.Errorf("%s must be positive", setting.name)
		}
		if setting.value > setting.max {
			return fmt.Errorf("%s must not exceed %d", setting.name, setting.max)
		}
		environment = append(environment, setting.name+"="+strconv.Itoa(setting.value))
	}
	r.agentConfigMu.Lock()
	r.agentEnvironment = environment
	r.agentConfigMu.Unlock()
	return nil
}

type agentBridge struct {
	releaseSlot func()
	response    client.ExecAttachResult
	reader      *io.PipeReader
	identity    appRuntime.AgentIdentity
	frames      chan json.RawMessage
	done        chan struct{}
	stop        chan struct{}
	errMu       sync.Mutex
	err         error
	writeOnce   sync.Once
	writeSlot   chan struct{}
	closeOnce   sync.Once
	closeErr    error
	runtime     *Runtime
	execID      string
	containerID string
}

func (b *agentBridge) Identity() appRuntime.AgentIdentity { return b.identity }

func (b *agentBridge) Send(ctx context.Context, value any) error {
	if ctx == nil {
		return errors.New("context is required")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if b.runtime != nil {
		if err := b.runtime.checkMutation(ctx); err != nil {
			return err
		}
	}
	b.writeOnce.Do(func() {
		b.writeSlot = make(chan struct{}, 1)
		b.writeSlot <- struct{}{}
	})
	var mutationDone <-chan struct{}
	if b.runtime != nil && b.runtime.mutationCtx != nil {
		mutationDone = b.runtime.mutationCtx.Done()
	}
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-mutationDone:
		return b.runtime.checkMutation(ctx)
	case <-b.writeSlot:
	}
	defer func() { b.writeSlot <- struct{}{} }()
	// The bridge may have waited behind another writer across lease expiry.
	// Check the local fence at the actual wire-mutation boundary as well.
	if b.runtime != nil {
		if err := b.runtime.checkMutation(ctx); err != nil {
			return err
		}
	}
	canceled := make(chan struct{})
	stopCancellation := context.AfterFunc(ctx, func() {
		_ = b.response.Conn.SetWriteDeadline(time.Now())
		close(canceled)
	})
	if deadline, ok := ctx.Deadline(); ok {
		_ = b.response.Conn.SetWriteDeadline(deadline)
	}
	encoded, marshalErr := json.Marshal(value)
	if marshalErr != nil {
		return marshalErr
	}
	var fenced map[string]any
	if err := json.Unmarshal(encoded, &fenced); err != nil {
		return err
	}
	if b.runtime != nil {
		messageType, _ := fenced["type"].(string)
		if authority := b.runtime.managerAuthority(); authority.Generation > 0 && messageType != "authority.claim" && messageType != "authority.heartbeat" {
			fenced["manager_generation"] = authority.Generation
			fenced["manager_revision"] = authority.Revision
			fenced["manager_not_after_unix_ms"] = authority.NotAfter.UnixMilli()
		}
	}
	err := runtimewire.WriteFrame(b.response.Conn, fenced)
	if !stopCancellation() {
		<-canceled
	}
	_ = b.response.Conn.SetWriteDeadline(time.Time{})
	if contextErr := ctx.Err(); contextErr != nil {
		// A canceled write may have emitted only part of a frame. Close this
		// bridge so no subsequent writer can corrupt the framed stream.
		b.response.Close()
		return contextErr
	}
	return err
}

func (b *agentBridge) Receive(ctx context.Context, target any) error {
	if ctx == nil {
		return errors.New("context is required")
	}
	select {
	case frame, ok := <-b.frames:
		if !ok {
			b.errMu.Lock()
			defer b.errMu.Unlock()
			if b.err != nil {
				return b.err
			}
			return io.EOF
		}
		if err := json.Unmarshal(frame, target); err != nil {
			return diagnostics.At("runtime_message_decode", "message_decode_failed", time.Now(), err)
		}
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (b *agentBridge) Close() error {
	b.closeOnce.Do(func() {
		close(b.stop)
		b.response.Close()
		_ = b.reader.Close()
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		ticker := time.NewTicker(25 * time.Millisecond)
		defer ticker.Stop()
		for {
			inspection, err := b.runtime.engine.ExecInspect(ctx, b.execID, client.ExecInspectOptions{})
			if err == nil && !inspection.Running {
				if b.releaseSlot != nil {
					b.releaseSlot()
				}
				return
			}
			select {
			case <-ctx.Done():
				b.closeErr = errors.New("runtime transport bridge did not exit after detach")
				b.runtime.retainBridgeSlot(b.execID, b.containerID, b.releaseSlot)
				return
			case <-ticker.C:
			}
		}
	})
	return b.closeErr
}

type uncertainBridge struct {
	containerID string
	release     func()
}

func (r *Runtime) retainBridgeSlot(execID, containerID string, release func()) {
	r.bridgeMu.Lock()
	defer r.bridgeMu.Unlock()
	if r.bridgeUnconfirmed == nil {
		r.bridgeUnconfirmed = map[string]*uncertainBridge{}
	}
	r.bridgeUnconfirmed[execID] = &uncertainBridge{containerID: containerID, release: release}
}

// Confirmed removal of an exact container also proves its bridge processes
// cannot survive. Volume cleanup may still be pending independently.
func (r *Runtime) retireContainerBridges(containerID string) {
	r.sharedMu.Lock()
	entry := r.shared[containerID]
	delete(r.shared, containerID)
	r.sharedMu.Unlock()
	if entry != nil {
		go func() {
			<-entry.ready
			r.sharedMu.Lock()
			mux := entry.mux
			r.sharedMu.Unlock()
			if mux != nil {
				_ = mux.Close()
			}
		}()
	}
	var releases []func()
	r.bridgeMu.Lock()
	for id, lease := range r.bridgeUnconfirmed {
		if containerID != "" && lease.containerID == containerID {
			delete(r.bridgeUnconfirmed, id)
			releases = append(releases, lease.release)
		}
	}
	r.bridgeMu.Unlock()
	for _, release := range releases {
		release()
	}
}

// Reuse admission as the reconciliation owner. Unknown bridge processes keep
// their slots; timeouts alone never grant capacity for another real process.
func (r *Runtime) reconcileBridgeSlots(ctx context.Context) {
	r.bridgeMu.Lock()
	pending := make(map[string]*uncertainBridge, len(r.bridgeUnconfirmed))
	for id, lease := range r.bridgeUnconfirmed {
		pending[id] = lease
	}
	r.bridgeMu.Unlock()
	ctx, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	for id, lease := range pending {
		state, err := r.engine.ExecInspect(ctx, id, client.ExecInspectOptions{})
		ended := err == nil && !state.Running
		if errdefs.IsNotFound(err) && lease.containerID != "" {
			// Exec-not-found alone is not process-exit evidence. This also
			// covers a late detach lease recorded after container deletion.
			_, containerErr := r.engine.ContainerInspect(ctx, lease.containerID, client.ContainerInspectOptions{})
			ended = errdefs.IsNotFound(containerErr)
		}
		if ended {
			r.bridgeMu.Lock()
			owned := r.bridgeUnconfirmed[id] == lease
			if owned {
				delete(r.bridgeUnconfirmed, id)
			}
			r.bridgeMu.Unlock()
			if owned {
				lease.release()
			}
		}
	}
}

// Short control calls may overlap a diagnostics collection and a handshake.
// Queue callers without starting another process; neither a timeout nor detach
// releases the lease of an unconfirmed bridge.
func (r *Runtime) acquireBridgeSlot(ctx context.Context, key string, limit int, control bool) (func(), error) {
	r.bridgeMu.Lock()
	if r.bridgeCounts == nil {
		r.bridgeCounts = map[string]int{}
	}
	if r.bridgeCounts[key] >= limit {
		if !control || r.bridgeWaiters[key] >= 32 {
			r.bridgeMu.Unlock()
			return nil, errors.New("runtime bridge admission capacity exhausted")
		}
		if r.bridgeWaiters == nil {
			r.bridgeWaiters = map[string]int{}
		}
		r.bridgeWaiters[key]++
		r.bridgeMu.Unlock()
		defer func() {
			r.bridgeMu.Lock()
			defer r.bridgeMu.Unlock()
			r.bridgeWaiters[key]--
			if r.bridgeWaiters[key] == 0 {
				delete(r.bridgeWaiters, key)
			}
		}()
		waitCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
		ticker := time.NewTicker(25 * time.Millisecond)
		defer ticker.Stop()
		for {
			select {
			case <-waitCtx.Done():
				return nil, fmt.Errorf("runtime bridge admission wait: %w", waitCtx.Err())
			case <-ticker.C:
			}
			r.reconcileBridgeSlots(waitCtx)
			if err := waitCtx.Err(); err != nil {
				return nil, fmt.Errorf("runtime bridge admission wait: %w", err)
			}
			r.bridgeMu.Lock()
			if r.bridgeCounts[key] < limit {
				break
			}
			r.bridgeMu.Unlock()
		}
	}
	if err := ctx.Err(); err != nil {
		r.bridgeMu.Unlock()
		return nil, err
	}
	r.bridgeCounts[key]++
	r.bridgeMu.Unlock()
	var once sync.Once
	return func() {
		once.Do(func() {
			r.bridgeMu.Lock()
			defer r.bridgeMu.Unlock()
			r.bridgeCounts[key]--
			if r.bridgeCounts[key] == 0 {
				delete(r.bridgeCounts, key)
			}
		})
	}, nil
}

func (b *agentBridge) readFrames() {
	defer close(b.done)
	defer close(b.frames)
	for {
		var frame json.RawMessage
		if err := runtimewire.ReadFrame(b.reader, &frame); err != nil {
			b.errMu.Lock()
			b.err = err
			b.errMu.Unlock()
			return
		}
		select {
		case b.frames <- frame:
		case <-b.stop:
			return
		}
	}
}

func (r *Runtime) openAgent(ctx context.Context, expected appRuntime.Sandbox) (result appRuntime.AgentBridge, failure error) {
	diagnostics.CountTraffic("runtime_bridge_stats", "open_attempts", 1)
	if appRuntime.IsMetadataContext(ctx) {
		diagnostics.CountTraffic("runtime_bridge_stats", "metadata_subscriptions", 1)
	}
	defer func() {
		if failure != nil {
			diagnostics.CountTraffic("runtime_bridge_stats", "open_errors", 1)
		} else {
			diagnostics.CountTraffic("runtime_bridge_stats", "opened", 1)
			diagnostics.CountTraffic("runtime_bridge_stats", "opened_"+physicalDestination(ctx), 1)
		}
	}()
	ctx, dockerObservation := observeDocker(ctx)
	dockerObservation.coalesced = true
	operation, reason, started := "bridge_fence", "mutation_fenced", time.Now()
	attrs := []slog.Attr{slog.String("installation_id", diagnostics.ID(r.installationID)), slog.String("expected_container_id", diagnostics.ID(expected.ContainerID)), slog.String("expected_session_id", diagnostics.ID(expected.SessionID)), slog.String("expected_role", diagnostics.ID(expected.Role))}
	atOrigin := false
	mark := func(op, why string) {
		operation, reason, started = op, why, time.Now()
		// A transport failure has no response; never inherit an earlier call's status.
		dockerObservation.status = 0
	}
	defer func() {
		if failure != nil && !atOrigin {
			if strings.HasSuffix(operation, "fence") {
				if ctx == nil {
					reason = "context_missing"
				} else if ctx.Err() == context.Canceled {
					reason = "request_canceled"
				} else if ctx.Err() == context.DeadlineExceeded {
					reason = "request_deadline_exceeded"
				}
			}
			if operation == "docker_exec_create" || operation == "docker_exec_attach" {
				attrs = append(append(attrs, dockerErrorAttrs(failure)...), dockerObservation.attrs()...)
			}
			failure = diagnostics.At(operation, reason, started, failure, attrs...)
		}
	}()
	if err := r.checkMutation(ctx); err != nil {
		return nil, err
	}
	mark("bridge_expected_identity", "expected_identity_incomplete")
	if expected.ContainerID == "" || expected.SessionID == "" || expected.Role == "" {
		return nil, errors.New("complete sandbox identity is required for runtime bridge")
	}
	mark("container_inspect", "container_inspect_failed")
	actual, err := r.Inspect(ctx, expected.ContainerID)
	if err != nil {
		atOrigin = true
		return nil, err
	}
	mark("bridge_container_identity", "container_identity_mismatch")
	attrs = append(attrs, sandboxMismatchAttrs(actual, expected)...)
	attrs = append(attrs, slog.Bool("runtime_protocol_mismatch", actual.RuntimeProtocol != appRuntime.AgentProtocolV1), slog.Bool("runtime_contract_mismatch", actual.RuntimeContract != appRuntime.ContractDigestForRole(actual.Role)))
	if !sandboxIdentityMatches(actual, expected) {
		return nil, fmt.Errorf("%w before runtime bridge", appRuntime.ErrSandboxIdentityMismatch)
	}
	mark("bridge_container_state", "container_stopped")
	if !actual.Running {
		return nil, fmt.Errorf("%w before runtime bridge", appRuntime.ErrSandboxContainerStopped)
	}
	mark("bridge_runtime_protocol", "runtime_protocol_incompatible")
	if actual.RuntimeProtocol != appRuntime.AgentProtocolV1 {
		return nil, runtimeCompatibilityError(actual)
	}
	mark("bridge_runtime_contract", "runtime_contract_incompatible")
	if !(actual.RuntimeContract == appRuntime.ContractDigestForRole(actual.Role)) {
		return nil, runtimeCompatibilityError(actual)
	}
	mark("bridge_exec_fence", "mutation_fenced")
	if err := r.checkMutation(ctx); err != nil {
		return nil, err
	}
	slotKey := expected.ContainerID + ":observation"
	r.reconcileBridgeSlots(ctx)
	slotLimit := 6
	if appRuntime.IsControlContext(ctx) {
		slotKey = expected.ContainerID + ":control"
		slotLimit = 2
	}
	if appRuntime.IsMetadataContext(ctx) {
		slotKey = expected.ContainerID + ":metadata"
		slotLimit = 1
	}
	if shared, _ := ctx.Value(sharedPhysicalKey{}).(bool); shared {
		slotKey = expected.ContainerID + ":shared"
		slotLimit = 1
	}
	mark("bridge_admission", "bridge_capacity_unavailable")
	releaseSlot, err := r.acquireBridgeSlot(ctx, slotKey, slotLimit, appRuntime.IsControlContext(ctx))
	if err != nil {
		return nil, err
	}
	mark("bridge_admission_fence", "mutation_fenced")
	if err := r.checkMutation(ctx); err != nil {
		releaseSlot()
		return nil, err
	}
	transferred := false
	defer func() {
		if !transferred {
			releaseSlot()
		}
	}()
	// The bridge is trusted runtime infrastructure. It reads the root-owned
	// runtime credential and never executes user commands.
	mark("docker_exec_create", "exec_create_failed")
	created, err := r.engine.ExecCreate(ctx, expected.ContainerID, client.ExecCreateOptions{User: "root", AttachStdin: true, AttachStdout: true, AttachStderr: true, Cmd: []string{runtimeBridgePath}, Env: []string{"GOMAXPROCS=1"}})
	if err != nil {
		// Preserve the initial Docker operation independently of its read-back.
		err = diagnostics.At(operation, reason, started, err, append(append(attrs, dockerErrorAttrs(err)...), dockerObservation.attrs()...)...)
		atOrigin = true
		// ExecCreate may race with a container stop. Classify only a fresh,
		// read-only observation; an arbitrary Docker conflict is not proof that
		// the durable runtime was lost.
		observed, inspectErr := r.Inspect(ctx, expected.ContainerID)
		if inspectErr != nil {
			return nil, errors.Join(fmt.Errorf("create runtime transport bridge: %w", err), inspectErr)
		}
		if !sandboxIdentityMatches(observed, expected) {
			return nil, errors.Join(err, diagnostics.At("bridge_reinspect_identity", "container_identity_mismatch", time.Now(), appRuntime.ErrSandboxIdentityMismatch, sandboxMismatchAttrs(observed, expected)...))
		}
		if !observed.Running {
			return nil, errors.Join(err, diagnostics.At("bridge_reinspect_state", "container_stopped", time.Now(), appRuntime.ErrSandboxContainerStopped))
		}
		return nil, fmt.Errorf("create runtime transport bridge: %w", err)
	}
	mark("bridge_attach_fence", "mutation_fenced")
	if err := r.checkMutation(ctx); err != nil {
		return nil, err
	}
	mark("docker_exec_attach", "exec_attach_failed")
	attrs = append(attrs, slog.String("exec_id", diagnostics.ID(created.ID)))
	attached, err := r.engine.ExecAttach(ctx, created.ID, client.ExecAttachOptions{})
	if err != nil {
		// Reconciliation is a different Docker operation. Freeze the failed
		// attach's evidence before an inspection response can replace it.
		err = diagnostics.At(operation, reason, started, err, append(append(attrs, dockerErrorAttrs(err)...), dockerObservation.attrs()...)...)
		atOrigin = true
		if attached.Conn != nil {
			attached.Close()
		}
		// Attach may have started the bridge even if its response was lost.
		transferred = true
		r.retainBridgeSlot(created.ID, actual.ContainerID, releaseSlot)
		r.reconcileBridgeSlots(ctx)
		return nil, fmt.Errorf("attach runtime transport bridge: %w", err)
	}
	reader, writer := io.Pipe()
	bridge := &agentBridge{releaseSlot: releaseSlot, response: attached, reader: reader, frames: make(chan json.RawMessage, 32), done: make(chan struct{}), stop: make(chan struct{}), runtime: r, execID: created.ID, containerID: actual.ContainerID}
	go func() {
		_, copyErr := stdcopy.StdCopy(writer, io.Discard, attached.Reader)
		_ = writer.CloseWithError(copyErr)
	}()
	transferred = true
	go bridge.readFrames()
	var hello struct {
		Type string `json:"type"`
		appRuntime.AgentIdentity
	}
	mark("runtime_hello_receive", "hello_receive_failed")
	if err := bridge.Receive(ctx, &hello); err != nil {
		var syntax *json.SyntaxError
		var shape *json.UnmarshalTypeError
		if errors.As(err, &syntax) || errors.As(err, &shape) {
			operation, reason = "runtime_hello_decode", "hello_decode_failed"
		}
		_ = bridge.Close()
		return nil, fmt.Errorf("read runtime agent identity: %w", err)
	}
	mark("runtime_hello_identity", "hello_identity_mismatch")
	attrs = append(attrs, helloMismatchAttrs(hello.AgentIdentity, expected, r.installationID)...)
	attrs = append(attrs, slog.Bool("hello_type_mismatch", hello.Type != "agent_hello"))
	if hello.Type != "agent_hello" || !hello.AgentIdentity.MatchesOwnership(expected, r.installationID) {
		_ = bridge.Close()
		return nil, appRuntime.ErrSandboxIdentityMismatch
	}
	mark("runtime_hello_capability", "hello_capability_missing")
	for _, capability := range []string{"cgroup_v2", "cgroup_kill", "atomic_cgroup_launch"} {
		if !hello.AgentIdentity.HasCapability(capability) {
			_ = bridge.Close()
			attrs = append(attrs, slog.String("missing_capability", capability))
			return nil, appRuntime.ContractIncompatibility(hello.AgentIdentity)
		}
	}
	mark("runtime_hello_contract", "hello_contract_incompatible")
	if !hello.AgentIdentity.SupportsCurrentContract() {
		_ = bridge.Close()
		return nil, appRuntime.ContractIncompatibility(hello.AgentIdentity)
	}
	bridge.identity = hello.AgentIdentity
	if authority := r.managerAuthority(); authority.Generation > 0 {
		requestID := appRuntime.NewRequestID("authority-claim")
		attrs = append(attrs, slog.String("runtime_request_id", requestID), slog.Uint64("manager_generation", authority.Generation), slog.String("runtime_incarnation", diagnostics.ID(hello.Incarnation)))
		mark("authority_claim_send", "authority_send_failed")
		if err := bridge.Send(ctx, authorityMessage("authority.claim", requestID, hello.Incarnation, authority)); err != nil {
			_ = bridge.Close()
			return nil, fmt.Errorf("claim runtime authority: %w", err)
		}
		var reply struct {
			Type      string `json:"type"`
			RequestID string `json:"request_id"`
			Message   string `json:"message"`
			Code      string `json:"code"`
			Retryable bool   `json:"retryable"`
		}
		mark("authority_claim_receive", "authority_receive_failed")
		if err := bridge.Receive(ctx, &reply); err != nil {
			_ = bridge.Close()
			return nil, fmt.Errorf("confirm runtime authority: %w", err)
		}
		mark("authority_claim_response", "authority_rejected")
		if reply.Type == "error" {
			_ = bridge.Close()
			attrs = append(attrs, slog.String("runtime_error_code", safeAuthorityCode(reply.Code)))
			return nil, &appRuntime.AgentError{Code: reply.Code, Message: reply.Message, Retryable: reply.Retryable}
		}
		go bridge.heartbeatAuthority(hello.Incarnation)
	}
	return bridge, nil
}

func (r *Runtime) SetManagerAuthorityProvider(provider func() appRuntime.ManagerAuthority) {
	r.authorityMu.Lock()
	r.authorityProvider = provider
	r.authorityMu.Unlock()
}

func (r *Runtime) managerAuthority() appRuntime.ManagerAuthority {
	r.authorityMu.RLock()
	provider := r.authorityProvider
	r.authorityMu.RUnlock()
	if provider == nil {
		return appRuntime.ManagerAuthority{}
	}
	return provider()
}

func authorityMessage(messageType, requestID, incarnation string, authority appRuntime.ManagerAuthority) map[string]any {
	message := map[string]any{
		"type": messageType, "runtime_incarnation": incarnation,
		"generation": authority.Generation, "revision": authority.Revision,
		"not_after_unix_ms": authority.NotAfter.UnixMilli(),
	}
	if requestID != "" {
		message["request_id"] = requestID
	}
	return message
}

func (b *agentBridge) heartbeatAuthority(incarnation string) {
	ticker := time.NewTicker(10 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-b.stop:
			return
		case <-b.runtime.mutationCtx.Done():
			return
		case <-ticker.C:
			ctx, cancel := context.WithTimeout(b.runtime.mutationCtx, 3*time.Second)
			authority := b.runtime.managerAuthority()
			diagnostics.CountTraffic("runtime_bridge_stats", "authority_heartbeats", 1)
			err := b.Send(ctx, authorityMessage("authority.heartbeat", "", incarnation, authority))
			cancel()
			if err != nil {
				return
			}
		}
	}
}

// ResolveImage turns a mutable tag into the immutable content ID Docker will
// actually execute. Session persistence records this value before creation.
func (r *Runtime) ResolveImage(ctx context.Context, reference string) (string, error) {
	result, err := r.inspectRunnableImage(ctx, reference)
	if err != nil {
		return "", fmt.Errorf("inspect image %q: %w", reference, err)
	}
	if strings.TrimSpace(result.ID) == "" {
		return "", fmt.Errorf("inspect image %q: empty content ID", reference)
	}
	return result.ID, nil
}

func (r *Runtime) VerifyProcessRuntimeImage(ctx context.Context, reference string) error {
	return r.VerifyRoleRuntimeImage(ctx, reference, appRuntime.RoleWorkspace)
}

type imagePlatformEngine interface {
	Info(context.Context, client.InfoOptions) (client.SystemInfoResult, error)
}

// inspectRunnableImage resolves an OCI index to the concrete image selected by
// the Docker daemon. The daemon platform is authoritative because the backend
// may run on a different architecture from the Docker host.
func (r *Runtime) inspectRunnableImage(ctx context.Context, reference string) (client.ImageInspectResult, error) {
	result, err := r.engine.ImageInspect(ctx, reference)
	if err != nil || result.Config != nil {
		return result, err
	}
	infoEngine, ok := r.engine.(imagePlatformEngine)
	if !ok {
		return client.ImageInspectResult{}, errors.New("docker daemon platform is unavailable for an OCI image index")
	}
	info, err := infoEngine.Info(ctx, client.InfoOptions{})
	if err != nil {
		return client.ImageInspectResult{}, fmt.Errorf("read Docker daemon platform: %w", err)
	}
	platform := &ocispec.Platform{OS: info.Info.OSType, Architecture: info.Info.Architecture}
	return r.engine.ImageInspect(ctx, reference, client.ImageInspectWithPlatform(platform))
}

func Open(installationID string, logger *slog.Logger) (*Runtime, error) {
	return OpenWithMutationContext(context.Background(), installationID, logger)
}

func OpenWithMutationContext(mutationCtx context.Context, installationID string, logger *slog.Logger) (*Runtime, error) {
	if mutationCtx == nil {
		return nil, errors.New("mutation context is required")
	}
	if strings.TrimSpace(installationID) == "" {
		return nil, errors.New("installation ID is required")
	}
	if logger == nil {
		return nil, errors.New("logger is required")
	}
	resourceLabels, err := resourceLabelsFromEnvironment()
	if err != nil {
		return nil, err
	}
	var runtime *Runtime
	calls := newDockerCallMonitor(logger, installationID)
	apiClient, err := client.New(append([]client.Opt{client.FromEnv, client.WithUserAgent("pandbox"), client.WithResponseHook(func(response *http.Response) {
		calls.responded(response)
		captureRetryAfter(response)
		var observation *dockerObservation
		if response.Request != nil {
			observation, _ = response.Request.Context().Value(dockerObservationKey{}).(*dockerObservation)
		}
		if observation != nil {
			observation.status = response.StatusCode
		}
		if (observation == nil || !observation.coalesced) && runtime != nil && response.Request != nil && response.StatusCode >= 400 && response.StatusCode != 404 {
			metadata := appRuntime.ProvisioningMetadataFrom(response.Request.Context())
			duration := int64(0)
			if !metadata.DispatchedAt.IsZero() {
				duration = max(time.Since(metadata.DispatchedAt).Milliseconds(), 0)
			}
			runtime.logger.Warn("Docker request rejected", "event", "docker_operation_failed", "outcome", "rejected", "sandbox_id", metadata.SessionID, "installation_id", runtime.installationID, "session_id", metadata.SessionID, "operation_id", metadata.OperationID, "generation", metadata.Generation, "step", metadata.Step, "attempt", metadata.Attempt, "method", response.Request.Method, "endpoint_path", safeDockerPath(response.Request.URL.Path), "http_status", response.StatusCode, "remaining_budget_ms", max(time.Until(metadata.Deadline).Milliseconds(), 0), "duration_ms", duration)
		}
		if runtime != nil && (response.StatusCode == 401 || response.StatusCode == 403) {
			runtime.InvalidateCapabilities("permission_denied")
		}
	})}, calls.options()...)...)
	if err != nil {
		return nil, fmt.Errorf("create Docker client: %w", err)
	}
	ctx, cancel := context.WithTimeout(mutationCtx, 5*time.Second)
	defer cancel()
	if _, err := apiClient.Ping(ctx, client.PingOptions{}); err != nil {
		_ = apiClient.Close()
		return nil, fmt.Errorf("ping Docker: %w", err)
	}
	runtime = &Runtime{engine: apiClient, installationID: installationID, deploymentOwner: os.Getenv("PANDBOX_DEPLOYMENT_OWNER"),
		mutationCtx: mutationCtx, logger: logger, resourceLabels: resourceLabels}
	return runtime, nil
}

func (r *Runtime) Check(ctx context.Context) error {
	if err := r.CheckAllocation(); err != nil {
		return err
	}
	_, err := r.engine.Ping(ctx, client.PingOptions{})
	if err != nil {
		return fmt.Errorf("ping Docker: %w", err)
	}
	return nil
}

func (r *Runtime) PutFile(ctx context.Context, expected appRuntime.Sandbox, filename string, content []byte, mode int64) error {
	if err := r.checkMutation(ctx); err != nil {
		return err
	}
	if expected.ContainerID == "" || expected.SessionID == "" || expected.Role == "" {
		return errors.New("complete sandbox identity is required for file copy")
	}
	sandbox, err := r.Inspect(ctx, expected.ContainerID)
	if err != nil {
		return err
	}
	if !sandboxIdentityMatches(sandbox, expected) {
		return fmt.Errorf("sandbox identity mismatch: expected session %q role %q, found session %q role %q", expected.SessionID, expected.Role, sandbox.SessionID, sandbox.Role)
	}
	root, relative, err := scopedFileTarget(filename)
	if err != nil || mode < 0 || mode > 0o777 {
		return errors.New("destination filename must be absolute")
	}
	if sandbox.RuntimeProtocol != appRuntime.AgentProtocolV1 {
		return errors.New("safe file copy requires the persistent runtime")
	}
	bridge, err := r.OpenAgent(ctx, sandbox)
	if err != nil {
		return err
	}
	defer bridge.Close()
	incarnation := bridge.Identity().Incarnation
	if err := callAgentBridge(ctx, bridge, map[string]any{"type": "file.write.begin", "runtime_incarnation": incarnation, "root": root, "name": relative, "size": len(content), "mode": mode}, &struct{}{}); err != nil {
		return fmt.Errorf("begin scoped file write: %w", err)
	}
	for offset := 0; offset < len(content); {
		end := min(len(content), offset+(256<<10))
		var reply struct {
			Received int `json:"received"`
		}
		if err := callAgentBridge(ctx, bridge, map[string]any{"type": "file.write.chunk", "runtime_incarnation": incarnation, "data": base64.StdEncoding.EncodeToString(content[offset:end])}, &reply); err != nil {
			return fmt.Errorf("write scoped file chunk: %w", err)
		}
		if reply.Received != end {
			return errors.New("runtime acknowledged an unexpected file offset")
		}
		offset = end
	}
	if err := callAgentBridge(ctx, bridge, map[string]any{"type": "file.write.commit", "runtime_incarnation": incarnation}, &struct{}{}); err != nil {
		return fmt.Errorf("commit scoped file write: %w", err)
	}
	return nil
}

func (r *Runtime) ReadFile(ctx context.Context, expected appRuntime.Sandbox, filename string, limit int64) ([]byte, error) {
	return r.readFile(ctx, expected, filename, limit, false)
}

func (r *Runtime) ReadWorkspaceFile(ctx context.Context, expected appRuntime.Sandbox, relative string, limit int64) ([]byte, error) {
	if expected.RuntimeIncarnation == "" || expected.Role != appRuntime.RoleWorkspace {
		return nil, appRuntime.ErrSandboxIdentityMismatch
	}
	return r.readFile(ctx, expected, "/workspace/"+relative, limit, true)
}

func (r *Runtime) readFile(ctx context.Context, expected appRuntime.Sandbox, filename string, limit int64, strict bool) ([]byte, error) {
	if expected.ContainerID == "" || expected.SessionID == "" || expected.Role == "" {
		return nil, errors.New("complete sandbox identity is required for file read")
	}
	sandbox, err := r.Inspect(ctx, expected.ContainerID)
	if err != nil {
		return nil, err
	}
	if !sandboxIdentityMatches(sandbox, expected) {
		if strict {
			return nil, appRuntime.ErrSandboxIdentityMismatch
		}
		return nil, fmt.Errorf("sandbox identity mismatch: expected session %q role %q, found session %q role %q", expected.SessionID, expected.Role, sandbox.SessionID, sandbox.Role)
	}
	root, relative, scopeErr := scopedFileTarget(filename)
	if scopeErr != nil || limit <= 0 {
		return nil, errors.New("source filename and positive read limit are required")
	}
	if sandbox.RuntimeProtocol != appRuntime.AgentProtocolV1 {
		return nil, errors.New("safe file read requires the persistent runtime")
	}
	if strict {
		sandbox.RuntimeIncarnation = expected.RuntimeIncarnation
	}
	bridge, err := r.OpenAgent(ctx, sandbox)
	if err != nil {
		return nil, err
	}
	defer bridge.Close()
	incarnation := bridge.Identity().Incarnation
	if strict && incarnation != expected.RuntimeIncarnation {
		return nil, appRuntime.ErrSandboxIdentityMismatch
	}
	var begin struct {
		Size int64 `json:"size"`
	}
	request := map[string]any{"type": "file.read.begin", "runtime_incarnation": incarnation, "root": root, "name": relative, "limit": limit}
	if strict {
		request["read_error_codes"] = true
	}
	if err := callAgentBridge(ctx, bridge, request, &begin); err != nil {
		switch {
		case appRuntime.IsAgentError(err, "file_not_found"):
			return nil, appRuntime.ErrFileNotFound
		case appRuntime.IsAgentError(err, "file_too_large"):
			return nil, appRuntime.ErrFileTooLarge
		case appRuntime.IsAgentError(err, "file_changed"):
			return nil, appRuntime.ErrFileChanged
		default:
			return nil, fmt.Errorf("begin scoped file read: %w", err)
		}
	}
	if begin.Size < 0 || begin.Size > limit {
		return nil, errors.New("runtime returned an invalid file size")
	}
	content := make([]byte, 0, begin.Size)
	for offset := int64(0); ; {
		var page struct {
			Offset     int64  `json:"offset"`
			NextOffset int64  `json:"next_offset"`
			Complete   bool   `json:"complete"`
			Data       string `json:"data"`
		}
		if err := callAgentBridge(ctx, bridge, map[string]any{"type": "file.read.page", "runtime_incarnation": incarnation, "offset": offset}, &page); err != nil {
			return nil, fmt.Errorf("read scoped file page: %w", err)
		}
		chunk, decodeErr := base64.StdEncoding.DecodeString(page.Data)
		if decodeErr != nil || page.Offset != offset || page.NextOffset != offset+int64(len(chunk)) || page.NextOffset > begin.Size || (!page.Complete && page.NextOffset == offset) {
			return nil, errors.New("runtime returned an invalid file page")
		}
		content = append(content, chunk...)
		offset = page.NextOffset
		if page.Complete {
			if offset != begin.Size {
				return nil, errors.New("runtime ended file read at an unexpected offset")
			}
			return content, nil
		}
	}
}

func callAgentBridge(ctx context.Context, bridge appRuntime.AgentBridge, request map[string]any, response any) error {
	requestID := appRuntime.NewRequestID("file-operation")
	request["request_id"] = requestID
	if err := bridge.Send(ctx, request); err != nil {
		return err
	}
	for {
		var raw json.RawMessage
		if err := bridge.Receive(ctx, &raw); err != nil {
			return err
		}
		var envelope appRuntime.AgentMessage
		if err := json.Unmarshal(raw, &envelope); err != nil || envelope.RequestID != requestID {
			continue
		}
		if envelope.Type == "error" {
			return &appRuntime.AgentError{Code: envelope.Code, Message: envelope.Message, Retryable: envelope.Retryable, Acceptance: envelope.Acceptance}
		}
		return json.Unmarshal(raw, response)
	}
}

func scopedFileTarget(filename string) (string, string, error) {
	clean := path.Clean(filename)
	if !path.IsAbs(filename) || clean != filename {
		return "", "", errors.New("file path must be a clean absolute path")
	}
	for _, root := range []string{"/workspace", "/home/sandbox"} {
		if clean != root && strings.HasPrefix(clean, root+"/") {
			return root, strings.TrimPrefix(clean, root+"/"), nil
		}
	}
	return "", "", errors.New("file path is outside an allowed root")
}

func (r *Runtime) Run(ctx context.Context, request appRuntime.RunRequest) (appRuntime.RunResult, error) {
	stdout, stderr := &limitedBuffer{limit: 1 << 20}, &limitedBuffer{limit: 1 << 20}
	result, err := r.runStream(ctx, request, stdout, stderr, true, nil)
	result.Stdout, result.Stderr = stdout.Bytes(), stderr.Bytes()
	return result, err
}

func (r *Runtime) RunReadOnly(ctx context.Context, expected appRuntime.Sandbox, request appRuntime.RunRequest) (appRuntime.RunResult, error) {
	if expected.ContainerID == "" || expected.SessionID == "" || expected.Role == "" || request.ContainerID != "" || len(request.Argv) < 5 || request.Argv[0] != "/usr/bin/timeout" || request.Argv[1] != "--signal=KILL" || request.ProcessMode != "" {
		return appRuntime.RunResult{}, errors.New("complete sandbox identity and bounded read-only command are required")
	}
	durationIndex := 2
	if request.Argv[durationIndex] == "--verbose" {
		durationIndex++
	}
	if len(request.Argv) <= durationIndex+2 || !path.IsAbs(request.Argv[durationIndex+1]) {
		return appRuntime.RunResult{}, errors.New("complete sandbox identity and bounded read-only command are required")
	}
	innerTimeout, err := time.ParseDuration(request.Argv[durationIndex])
	if err != nil || innerTimeout <= 0 || innerTimeout > 30*time.Second || request.Timeout <= innerTimeout || request.Timeout > 30*time.Second {
		return appRuntime.RunResult{}, errors.New("read-only command requires nested timeouts of at most 30 seconds")
	}
	started := time.Now()
	sandbox, err := r.Inspect(ctx, expected.ContainerID)
	timings := &appRuntime.ReadOnlyTimings{IdentityInspect: time.Since(started)}
	if err != nil {
		return appRuntime.RunResult{ReadOnlyTimings: timings}, errors.Join(err, ctx.Err())
	}
	if !sandboxIdentityMatches(sandbox, expected) {
		return appRuntime.RunResult{ReadOnlyTimings: timings}, fmt.Errorf("sandbox identity mismatch: expected session %q role %q, found session %q role %q", expected.SessionID, expected.Role, sandbox.SessionID, sandbox.Role)
	}
	request.ContainerID = expected.ContainerID
	stdout, stderr := &limitedBuffer{limit: 1 << 20}, &limitedBuffer{limit: 1 << 20}
	result, err := r.runStream(ctx, request, stdout, stderr, false, timings)
	result.Stdout, result.Stderr, result.ReadOnlyTimings = stdout.Bytes(), stderr.Bytes(), timings
	return result, err
}

func (r *Runtime) RunStream(ctx context.Context, request appRuntime.RunRequest, stdout, stderr io.Writer) (appRuntime.RunResult, error) {
	return r.runStream(ctx, request, stdout, stderr, true, nil)
}

// runStream leaves bounded read-only helpers to their required in-container
// timeout when the Docker attach stream becomes uncertain. Restarting the
// container is appropriate for ordinary managed executions, but would destroy
// unrelated terminals merely because optional metadata collection failed.
func (r *Runtime) runStream(ctx context.Context, request appRuntime.RunRequest, stdout, stderr io.Writer, recoverExecution bool, timings *appRuntime.ReadOnlyTimings) (appRuntime.RunResult, error) {
	fail := func(execID string, cause error) error {
		if !recoverExecution {
			return cause
		}
		return r.failExecution(request.ContainerID, execID, cause)
	}
	if err := r.checkMutation(ctx); err != nil {
		return appRuntime.RunResult{}, err
	}
	if len(request.Argv) == 0 || request.ContainerID == "" {
		return appRuntime.RunResult{}, errors.New("container and argv are required")
	}
	measure := func(start time.Time, field func(*appRuntime.ReadOnlyTimings) *time.Duration) {
		if timings != nil {
			*field(timings) = time.Since(start)
		}
	}
	deadline := func(ctx context.Context, err error) error {
		if timings != nil && ctx.Err() != nil {
			return errors.Join(err, ctx.Err())
		}
		return err
	}
	started := time.Now()
	_, err := r.Inspect(ctx, request.ContainerID)
	measure(started, func(t *appRuntime.ReadOnlyTimings) *time.Duration { return &t.Inspect })
	if err != nil {
		return appRuntime.RunResult{}, deadline(ctx, err)
	}
	runCtx := ctx
	cancel := func() {}
	if request.Timeout > 0 {
		runCtx, cancel = context.WithTimeout(ctx, request.Timeout)
	}
	defer cancel()
	if err := r.checkMutation(runCtx); err != nil {
		return appRuntime.RunResult{}, err
	}
	started = time.Now()
	created, err := r.engine.ExecCreate(runCtx, request.ContainerID, client.ExecCreateOptions{User: "sandbox", AttachStdout: true, AttachStderr: true, Cmd: request.Argv, WorkingDir: request.WorkingDir, Env: request.Environment})
	measure(started, func(t *appRuntime.ReadOnlyTimings) *time.Duration { return &t.ExecCreate })
	if err != nil {
		return appRuntime.RunResult{}, fmt.Errorf("create sandbox execution: %w", deadline(runCtx, err))
	}
	if err := r.checkMutation(runCtx); err != nil {
		return appRuntime.RunResult{}, fail(created.ID, err)
	}
	started = time.Now()
	attached, err := r.engine.ExecAttach(runCtx, created.ID, client.ExecAttachOptions{})
	measure(started, func(t *appRuntime.ReadOnlyTimings) *time.Duration { return &t.ExecAttach })
	if err != nil {
		if attached.Conn != nil {
			attached.Close()
		}
		return appRuntime.RunResult{}, fail(created.ID, fmt.Errorf("attach sandbox execution: %w", deadline(runCtx, err)))
	}
	defer attached.Close()
	done := make(chan struct{})
	defer close(done)
	go func() {
		select {
		case <-runCtx.Done():
			attached.Close()
		case <-done:
		}
	}()
	started = time.Now()
	_, err = stdcopy.StdCopy(stdout, stderr, attached.Reader)
	measure(started, func(t *appRuntime.ReadOnlyTimings) *time.Duration { return &t.Stream })
	if err != nil && !errors.Is(err, io.EOF) {
		cause := fmt.Errorf("read sandbox execution: %w", err)
		if runCtx.Err() != nil {
			cause = errors.Join(runCtx.Err(), cause)
		}
		return appRuntime.RunResult{}, fail(created.ID, cause)
	}
	if runCtx.Err() != nil {
		return appRuntime.RunResult{}, fail(created.ID, runCtx.Err())
	}
	started = time.Now()
	inspection, err := r.engine.ExecInspect(runCtx, created.ID, client.ExecInspectOptions{})
	measure(started, func(t *appRuntime.ReadOnlyTimings) *time.Duration { return &t.ExecStatus })
	if err != nil {
		return appRuntime.RunResult{}, fail(created.ID, fmt.Errorf("inspect sandbox execution: %w", deadline(runCtx, err)))
	}
	if inspection.Running {
		return appRuntime.RunResult{}, fail(created.ID, errors.New("execution stream ended before process termination"))
	}
	return appRuntime.RunResult{ExitCode: inspection.ExitCode}, nil
}

func (r *Runtime) failExecution(containerID, execID string, cause error) error {
	terminationErr := r.terminateExecution(containerID, execID)
	var stopped stoppedAfterCancel
	switch {
	case terminationErr == nil:
		return cause
	case errors.As(terminationErr, &stopped):
		return errors.Join(cause, terminationErr)
	}
	return errors.Join(cause, appRuntime.ErrTerminationUnconfirmed, terminationErr)
}

// stoppedAfterCancel is a cancelled execution whose sandbox may not start
// again outside its pool and was stopped instead: the stop and the end of
// the execution were both read back, so the termination is confirmed.
type stoppedAfterCancel struct{ cause error }

func (e stoppedAfterCancel) Error() string {
	return "sandbox stopped after execution cancellation: " + e.cause.Error()
}

func (e stoppedAfterCancel) Unwrap() []error {
	return []error{appRuntime.ErrSandboxContainerStopped, e.cause}
}

// terminateExecution resets the single-execution sandbox when Docker has not
// already observed the exec as terminal, then waits for both the exec to stop
// and the container to become usable again. Callers must not release the
// session lease before this returns.
func (r *Runtime) terminateExecution(containerID, execID string) error {
	ctx, cancel := context.WithTimeout(r.mutationContext(), 30*time.Second)
	defer cancel()
	if err := r.checkMutation(ctx); err != nil {
		return err
	}
	inspection, err := r.engine.ExecInspect(ctx, execID, client.ExecInspectOptions{})
	if err != nil {
		return fmt.Errorf("inspect canceled sandbox execution: %w", err)
	}
	restarted := inspection.Running
	var refused error
	if restarted {
		if err := r.checkMutation(ctx); err != nil {
			return err
		}
		// A restart starts the container again: only under its confirmed
		// pool. Otherwise the cancelled command still ends: the sandbox is
		// stopped, read back, and resumes once the pool is confirmed.
		if refused = r.admitPoolStart(ctx, containerID); refused != nil {
			if err := r.stopRetained(ctx, containerID, func(client.ContainerInspectResult) error { return nil }); err != nil {
				return errors.Join(fmt.Errorf("reset sandbox after cancellation: %w", refused), err)
			}
		} else if _, err := r.engine.ContainerRestart(ctx, containerID, client.ContainerRestartOptions{Timeout: intPointer(5)}); err != nil {
			return fmt.Errorf("reset sandbox after cancellation: %w", err)
		}
	}
	ticker := time.NewTicker(50 * time.Millisecond)
	defer ticker.Stop()
	for {
		inspection, err = r.engine.ExecInspect(ctx, execID, client.ExecInspectOptions{})
		if err != nil {
			return fmt.Errorf("wait for canceled sandbox execution: %w", err)
		}
		if !inspection.Running {
			sandbox, inspectErr := r.Inspect(ctx, containerID)
			if inspectErr != nil {
				return inspectErr
			}
			if refused != nil {
				if sandbox.Running {
					return fmt.Errorf("sandbox started again after cancellation: %w", refused)
				}
				return stoppedAfterCancel{cause: refused}
			}
			if !sandbox.Running {
				if restarted {
					return errors.New("sandbox failed to restart after execution cancellation")
				}
				return appRuntime.ErrSandboxContainerStopped
			}
			return nil
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("wait for canceled sandbox execution: %w", ctx.Err())
		case <-ticker.C:
		}
	}
}

func intPointer(value int) *int { return &value }

type limitedBuffer struct {
	buffer bytes.Buffer
	limit  int
}

func (w *limitedBuffer) Write(value []byte) (int, error) {
	remaining := w.limit - w.buffer.Len()
	if remaining > 0 {
		_, _ = w.buffer.Write(value[:min(len(value), remaining)])
	}
	return len(value), nil
}
func (w *limitedBuffer) Bytes() []byte { return append([]byte(nil), w.buffer.Bytes()...) }

func (r *Runtime) Close() error {
	if r == nil || r.engine == nil {
		return nil
	}
	r.closeSharedChannels()
	return r.engine.Close()
}

func (r *Runtime) Create(ctx context.Context, spec appRuntime.SandboxSpec) (appRuntime.Sandbox, error) {
	if r == nil || r.engine == nil {
		return appRuntime.Sandbox{}, errors.New("docker runtime is not initialized")
	}
	if err := r.checkMutation(ctx); err != nil {
		return appRuntime.Sandbox{}, err
	}
	if spec.Role != appRuntime.RoleLogin {
		return appRuntime.Sandbox{}, errors.New("monolithic sandbox creation is restricted to ephemeral login containers; workspace lifecycle must use provisioning operations")
	}
	r.agentConfigMu.RLock()
	spec.AgentEnvironment = append(append([]string(nil), r.agentEnvironment...), spec.AgentEnvironment...)
	r.agentConfigMu.RUnlock()
	if err := spec.Validate(); err != nil {
		return appRuntime.Sandbox{}, err
	}
	if len(spec.ToolUnits) != 0 {
		if err := r.VerifyLocalImage(ctx, spec.LocalImage); err != nil {
			return appRuntime.Sandbox{}, err
		}
		if err := r.verifyToolVolumes(ctx, spec.LocalImage, spec.ToolUnits); err != nil {
			return appRuntime.Sandbox{}, err
		}
	}
	createOptions, err := buildCreateOptions(spec, r.installationID)
	if err != nil {
		return appRuntime.Sandbox{}, err
	}
	r.ownerResources(ctx, &createOptions.HostConfig.Resources)
	r.decorateResourceLabels(createOptions.Config.Labels)
	if err := r.checkMutation(ctx); err != nil {
		return appRuntime.Sandbox{}, err
	}
	created, err := r.engine.ContainerCreate(ctx, createOptions)
	if err != nil {
		// Docker create errors are ambiguous: the daemon may have committed the
		// container but lost the response. Never guess that a discovered workspace
		// is disposable; reconciliation preserves it for explicit owner recovery.
		return appRuntime.Sandbox{}, fmt.Errorf("create sandbox container: %w", err)
	}
	sandbox := appRuntime.Sandbox{ContainerID: created.ID, SessionID: spec.SessionID, Role: roleForSpec(spec)}
	for index, bundle := range spec.ToolBundles {
		if err := r.installToolBundle(ctx, spec.SessionID, created.ID, index, bundle); err != nil {
			return sandbox, err
		}
	}
	if err := r.checkMutation(ctx); err != nil {
		return sandbox, err
	}
	if _, err := r.engine.ContainerStart(ctx, created.ID, client.ContainerStartOptions{}); err != nil {
		return sandbox, fmt.Errorf("start sandbox container: %w", err)
	}
	sandbox.Running = true
	return sandbox, nil
}

func roleForSpec(spec appRuntime.SandboxSpec) string {
	if spec.Role == appRuntime.RoleLogin {
		return loginRole
	}
	return workspaceRole
}

func (r *Runtime) installToolBundle(ctx context.Context, sessionID, workspaceID string, index int, bundle appRuntime.ToolBundle) error {
	options := buildToolInstallerOptions(sessionID, workspaceID, index, bundle, r.installationID)
	r.decorateResourceLabels(options.Config.Labels)
	admission, err := r.admitPoolCreate(ctx, options.Config.Labels)
	if err != nil {
		return fmt.Errorf("create %s tool installer: %w", bundle.Name, err)
	}
	options.HostConfig.CgroupParent = admission.parent
	if err := r.checkMutation(ctx); err != nil {
		return err
	}
	created, err := r.engine.ContainerCreate(ctx, options)
	if err != nil {
		return fmt.Errorf("create %s tool installer: %w", bundle.Name, err)
	}
	installer := appRuntime.Sandbox{ContainerID: created.ID, SessionID: sessionID, Role: toolInstallerRole}
	removed := false
	defer func() {
		if removed {
			return
		}
		cleanupCtx, cancel := context.WithTimeout(r.mutationContext(), 30*time.Second)
		defer cancel()
		if err := r.removeOwnedContainer(cleanupCtx, installer, "tool_installer_cleanup"); err != nil {
			if r.logger != nil {
				r.logger.Error("failed to remove ephemeral tool installer", "session_id", sessionID, "container_id", created.ID, "error", err)
			}
		}
	}()
	if err := r.checkMutation(ctx); err != nil {
		return err
	}
	if err := r.admitPoolStart(ctx, created.ID); err != nil {
		return fmt.Errorf("start %s tool installer: %w", bundle.Name, err)
	}
	if _, err := r.engine.ContainerStart(ctx, created.ID, client.ContainerStartOptions{}); err != nil {
		return fmt.Errorf("start %s tool installer: %w", bundle.Name, err)
	}
	// A created container already satisfies "not running", so registering the
	// wait before Start can return immediately and race with the actual copy.
	// Starting first is safe: waiting on an already-exited container returns its
	// persisted exit status.
	wait := r.engine.ContainerWait(ctx, created.ID, client.ContainerWaitOptions{Condition: containertypes.WaitConditionNotRunning})
	select {
	case err := <-wait.Error:
		return fmt.Errorf("wait for %s tool installer: %w", bundle.Name, err)
	case result := <-wait.Result:
		if result.StatusCode != 0 {
			return fmt.Errorf("%s tool installer exited with code %d", bundle.Name, result.StatusCode)
		}
	case <-ctx.Done():
		return fmt.Errorf("wait for %s tool installer: %w", bundle.Name, ctx.Err())
	}
	if err := r.removeOwnedContainer(ctx, installer, "tool_install_completed"); err != nil {
		return fmt.Errorf("remove %s tool installer: %w", bundle.Name, err)
	}
	removed = true
	return nil
}

func buildCreateOptions(spec appRuntime.SandboxSpec, installationID string) (client.ContainerCreateOptions, error) {
	if strings.TrimSpace(installationID) == "" {
		return client.ContainerCreateOptions{}, errors.New("installation ID is required")
	}
	// Explicit -1 overrides any Docker daemon default PID cap.
	pids := int64(-1)
	init := true
	securityOptions := []string{"no-new-privileges:true"}
	var addedCapabilities []string
	if spec.NestedSandbox {
		// Codex's Linux sandbox uses a setuid bubblewrap helper. Scope the
		// relaxed outer profile to sessions that actually use that inner
		// sandbox; Full access and generic sandboxes retain Docker defaults.
		securityOptions = []string{"seccomp=unconfined", "apparmor=unconfined"}
		addedCapabilities = []string{"SYS_ADMIN", "SYS_CHROOT", "SETUID", "SETGID", "SYS_PTRACE", "NET_ADMIN", "NET_RAW"}
	}
	role := roleForSpec(spec)
	command := []string{"sleep", "infinity"}
	labels := map[string]string{
		managedLabel: "true", installationLabel: installationID,
		sessionLabel: spec.SessionID, roleLabel: role,
	}
	resources := containertypes.Resources{CPUShares: sandboxCPUShares, PidsLimit: &pids}
	environment := append([]string{"PATH=" + bootstrapPATH}, spec.Environment...)
	volumes := map[string]struct{}{"/workspace": {}, "/home/sandbox": {}, "/opt/pandbox/tools": {}}
	if spec.AgentRuntime && role == appRuntime.RoleWorkspace {
		// A root-owned anonymous projection volume follows existing container cleanup.
		// The container root filesystem and private runtime state remain unchanged.
		volumes["/run/pandbox"] = struct{}{}
	}
	mounts := []mounttypes.Mount{}
	if len(spec.ToolUnits) != 0 {
		launch, err := artifact.ComposeToolLaunch(spec.ToolUnits)
		if err != nil {
			return client.ContainerCreateOptions{}, err
		}
		encoded, err := json.Marshal(launch)
		if err != nil {
			return client.ContainerCreateOptions{}, err
		}
		volumes["/run/pandbox"] = struct{}{}
		environment = append(environment, "PANDBOX_TOOL_LAUNCH="+string(encoded))
		for _, unit := range spec.ToolUnits {
			mounts = append(mounts, mounttypes.Mount{
				Type: mounttypes.TypeVolume, Source: unit.Volume, Target: unit.Root(), ReadOnly: true,
				VolumeOptions: &mounttypes.VolumeOptions{NoCopy: true},
			})
		}
	}
	if spec.PrivateHome != nil {
		if spec.PrivateHome.InstallationID != installationID || !spec.CodexAuthOwner {
			return client.ContainerCreateOptions{}, appRuntime.ErrSandboxIdentityMismatch
		}
		delete(volumes, "/home/sandbox")
		mounts = append(mounts, mounttypes.Mount{Type: mounttypes.TypeVolume, Source: spec.PrivateHome.Volume, Target: "/home/sandbox"})
	}
	if spec.DownloadCacheOwner != "" {
		if role != appRuntime.RoleWorkspace {
			return client.ContainerCreateOptions{}, errors.New("download cache requires a workspace")
		}
		mounts = append(mounts, mounttypes.Mount{Type: mounttypes.TypeVolume, Source: downloadCacheName(installationID, spec.DownloadCacheOwner), Target: "/var/cache/pandbox/npm"})
		environment = append(environment, "PANDBOX_RUNTIME_NPM_CACHE=1")
	}
	if spec.ClaudeAuthOwner != "" {
		mounts = append(mounts, mounttypes.Mount{Type: mounttypes.TypeVolume, Source: claudeAuthVolume(installationID, spec.ClaudeAuthOwner), Target: "/var/lib/pandbox-claude-auth", ReadOnly: true})
	}
	if spec.CodexAuthProjection {
		mounts = append(mounts, mounttypes.Mount{
			Type:     mounttypes.TypeVolume,
			Source:   "pandbox-" + installationID + "-codex-auth",
			Target:   "/var/lib/pandbox-auth-projection",
			ReadOnly: !spec.CodexAuthOwner,
		})
		environment = append(environment, "PANDBOX_RUNTIME_CODEX_AUTH_PROJECTION=/var/lib/pandbox-auth-projection/auth.json")
	}
	if spec.CodexAuthOwner {
		environment = append(environment, "PANDBOX_RUNTIME_CODEX_AUTH_OWNER=1")
		// The trusted owner starts the official app-server as UID 1000. CAP_KILL
		// is scoped to this isolated login container and lets the owner enforce
		// terminate -> kill -> wait even when initialize never completes.
		if !hasString(addedCapabilities, "KILL") {
			addedCapabilities = append(addedCapabilities, "KILL")
		}
	}
	if spec.AgentRuntime {
		command = []string{trustedNode, "/opt/pandbox/runtime/agent.mjs"}
		labels[runtimeProtocolLabel] = appRuntime.AgentProtocolV1
		labels[runtimeContractLabel] = appRuntime.ContractDigestForRole(role)
		// Deliberately define the trusted agent's root context. Payloads must not
		// inherit it: ProcessSpec replaces the complete environment after dropping
		// privileges. Keeping this explicit also makes the isolation contract part
		// of every production Docker integration run.
		environment = append(environment, "HOME=/root", "USER=root", "LOGNAME=root", "XDG_CONFIG_HOME=/root/.config")
		environment = append(environment, "PANDBOX_INSTALLATION_ID="+installationID, "PANDBOX_SESSION_ID="+spec.SessionID, "PANDBOX_ROLE="+role, "PANDBOX_RUNTIME_OUTPUT_OWNER="+spec.OutputOwnerID)
		environment = append(environment, spec.AgentEnvironment...)
		volumes["/var/lib/pandbox-runtime"] = struct{}{}
		// Docker Engine 28+ exposes only this container's private cgroup
		// namespace as writable. The trusted root agent manages resource
		// groups; every payload is atomically placed and dropped to UID 1000.
		securityOptions = append(securityOptions, "writable-cgroups=true")
		if !hasString(addedCapabilities, "SETUID") {
			addedCapabilities = append(addedCapabilities, "SETUID")
		}
		if !hasString(addedCapabilities, "SETGID") {
			addedCapabilities = append(addedCapabilities, "SETGID")
		}
		// File helpers are spawned directly as UID/GID 1000 and publish through
		// os.Root, so the trusted agent needs no discretionary-access override or
		// ownership capability for workspace credentials.
	}
	containerUser := "sandbox"
	restartPolicy := containertypes.RestartPolicy{Name: containertypes.RestartPolicyDisabled}
	if spec.AgentRuntime {
		containerUser = "root"
	}
	if spec.CodexAuthOwner {
		restartPolicy.Name = containertypes.RestartPolicyUnlessStopped
	}
	networkMode := containertypes.NetworkMode("bridge")
	if spec.NetworkName != "" {
		networkMode = containertypes.NetworkMode(spec.NetworkName)
	}
	return client.ContainerCreateOptions{
		Name: "pandbox-" + spec.SessionID,
		Config: &containertypes.Config{
			Image: spec.Image, User: containerUser, WorkingDir: "/workspace/repo",
			Cmd: command, Env: environment, Labels: labels,
			Volumes: volumes,
		},
		HostConfig: &containertypes.HostConfig{
			NetworkMode: networkMode, CgroupnsMode: containertypes.CgroupnsModePrivate, AutoRemove: false, CapDrop: []string{"ALL"}, CapAdd: addedCapabilities, ReadonlyRootfs: true,
			SecurityOpt: securityOptions, Tmpfs: map[string]string{"/tmp": "rw,noexec,nosuid,size=256m", "/run/pandbox-provider-traces": "rw,noexec,nosuid,nodev,size=64m,mode=0711"},
			Init:          &init,
			Mounts:        mounts,
			RestartPolicy: restartPolicy,
			Resources:     resources,
		},
	}, nil
}

func hasString(values []string, expected string) bool {
	for _, value := range values {
		if value == expected {
			return true
		}
	}
	return false
}

func buildToolInstallerOptions(sessionID, workspaceID string, index int, bundle appRuntime.ToolBundle, installationID string) client.ContainerCreateOptions {
	return client.ContainerCreateOptions{
		Name: fmt.Sprintf("pandbox-%s-tool-%02d-%s", sessionID, index+1, bundle.Name),
		Config: &containertypes.Config{
			Image: bundle.Image,
			User:  "sandbox",
			Cmd:   []string{"/bin/sh", "-ceu", "cp -R /bundle/. /opt/pandbox/tools/"},
			Labels: map[string]string{
				managedLabel:      "true",
				installationLabel: installationID,
				sessionLabel:      sessionID,
				roleLabel:         toolInstallerRole,
			},
		},
		HostConfig: &containertypes.HostConfig{
			NetworkMode:    "none",
			ReadonlyRootfs: true,
			CapDrop:        []string{"ALL"},
			SecurityOpt:    []string{"no-new-privileges:true"},
			VolumesFrom:    []string{workspaceID + ":rw"},
		},
	}
}

func (r *Runtime) Inspect(ctx context.Context, containerID string) (sandboxResult appRuntime.Sandbox, failure error) {
	ctx, dockerObservation := observeDocker(ctx)
	started := time.Now()
	operation, reason := "docker_container_inspect", "container_inspect_failed"
	attrs := []slog.Attr{slog.String("installation_id", diagnostics.ID(r.installationID)), slog.String("expected_container_id", diagnostics.ID(containerID))}
	defer func() {
		if failure != nil {
			failure = diagnostics.At(operation, reason, started, failure, append(append(attrs, dockerErrorAttrs(failure)...), dockerObservation.attrs()...)...)
		}
	}()
	result, err := r.engine.ContainerInspect(ctx, containerID, client.ContainerInspectOptions{})
	if err != nil {
		if errdefs.IsNotFound(err) {
			return appRuntime.Sandbox{}, errors.Join(appRuntime.ErrSandboxContainerMissing, fmt.Errorf("inspect sandbox: %w", err))
		}
		return appRuntime.Sandbox{}, fmt.Errorf("inspect sandbox: %w", err)
	}
	attrs = append(attrs, slog.String("observed_container_id", diagnostics.ID(result.Container.ID)))
	operation, reason = "container_managed_validation", "container_not_managed"
	if result.Container.Config == nil || result.Container.Config.Labels[managedLabel] != "true" {
		return appRuntime.Sandbox{}, errors.New("container is not managed by Pandbox")
	}
	attrs = append(attrs, slog.Bool("installation_mismatch", result.Container.Config.Labels[installationLabel] != r.installationID))
	operation, reason = "container_installation_validation", "installation_mismatch"
	if result.Container.Config.Labels[installationLabel] != r.installationID {
		return appRuntime.Sandbox{}, errors.New("container belongs to a different Pandbox installation")
	}
	operation, reason = "container_role_validation", "container_role_unknown"
	role := result.Container.Config.Labels[roleLabel]
	if role != "" && role != workspaceRole && role != loginRole && role != toolInstallerRole {
		return appRuntime.Sandbox{}, errors.New("container has an unknown Pandbox role")
	}
	operation, reason = "container_runtime_labels", "runtime_labels_invalid"
	runtimeProtocol, runtimeContract, err := runtimeLabels(result.Container.Config.Labels)
	if err != nil {
		return appRuntime.Sandbox{}, err
	}
	sandbox := appRuntime.Sandbox{
		ContainerID: result.Container.ID, SessionID: result.Container.Config.Labels[sessionLabel], Role: result.Container.Config.Labels[roleLabel],
		RuntimeProtocol: runtimeProtocol, RuntimeContract: runtimeContract,
		OperationID: result.Container.Config.Labels[operationLabel], StepID: result.Container.Config.Labels[stepLabel],
		SpecFingerprint: result.Container.Config.Labels[specFingerprintLabel], ImageID: result.Container.Image,
	}
	if result.Container.State != nil {
		sandbox.Running = result.Container.State.Running
		sandbox.ExitCode = result.Container.State.ExitCode
		sandbox.EverStarted = result.Container.State.StartedAt != "" && !strings.HasPrefix(result.Container.State.StartedAt, "0001-")
	}
	if sandbox.Role == appRuntime.RoleLogin {
		for _, m := range result.Container.Mounts {
			if disposableOwnerMount(m) {
				engine, ok := r.engine.(ownerVolumeEngine)
				if !ok {
					return appRuntime.Sandbox{}, errors.New("docker volume API unavailable")
				}
				operation, reason = "owner_transient_volume_inspect", "transient_volume_inspect_failed"
				v, e := r.inspectOwnerVolume(ctx, engine, m.Name)
				if e != nil {
					return appRuntime.Sandbox{}, e
				}
				sandbox.DisposableVolumes = append(sandbox.DisposableVolumes, appRuntime.DisposableVolume{Name: m.Name, CreatedAt: v.Volume.CreatedAt})
			}
		}
	}
	return sandbox, nil
}

func (r *Runtime) Delete(ctx context.Context, expected appRuntime.Sandbox) (failure error) {
	ctx, observation := observeDocker(ctx)
	observation.coalesced = true
	started := time.Now()
	operation, reason := "delete_fence", "mutation_fenced"
	attrs := []slog.Attr{slog.String("installation_id", diagnostics.ID(r.installationID)), slog.String("expected_container_id", diagnostics.ID(expected.ContainerID))}
	defer func() {
		var origin *diagnostics.OperationError
		if failure != nil && !errors.As(failure, &origin) {
			failure = diagnostics.At(operation, reason, started, failure, append(append(attrs, dockerErrorAttrs(failure)...), append(observation.attrs(), diagnostics.ContextAttrs(ctx, started)...)...)...)
		}
	}()
	if err := r.checkMutation(ctx); err != nil {
		return err
	}
	operation, reason = "delete_expected_identity", "expected_identity_incomplete"
	if expected.ContainerID == "" || expected.SessionID == "" || expected.Role == "" {
		return errors.New("complete sandbox identity is required for deletion")
	}
	sandbox, err := r.Inspect(ctx, expected.ContainerID)
	if err != nil {
		if errors.Is(err, appRuntime.ErrSandboxContainerMissing) {
			r.retireContainerBridges(expected.ContainerID)
			return errors.Join(r.removeOwnerDisposableVolumes(ctx, expected), r.confirmWorkspaceFiles(ctx, expected))
		}
		return err
	}
	operation, reason = "delete_identity_validation", "container_identity_mismatch"
	attrs = append(attrs, sandboxMismatchAttrs(sandbox, expected)...)
	if sandbox.ContainerID != expected.ContainerID || !sandboxIdentityMatches(sandbox, expected) {
		return fmt.Errorf("sandbox identity mismatch: expected session %q role %q, found session %q role %q", expected.SessionID, expected.Role, sandbox.SessionID, sandbox.Role)
	}
	if err := r.retainWorkspaceFiles(ctx, sandbox); err != nil {
		return err
	}
	r.audit("delete_requested", sandbox, nil)
	operation, reason = "delete_remove_fence", "mutation_fenced"
	observation.status = 0
	if err := r.checkMutation(ctx); err != nil {
		return err
	}
	operation, reason = "docker_container_remove", "container_remove_failed"
	started = time.Now()
	_, err = r.engine.ContainerRemove(ctx, expected.ContainerID, client.ContainerRemoveOptions{Force: true, RemoveVolumes: sandbox.Role != appRuntime.RoleLogin && sandbox.Role != appRuntime.RoleWorkspace})
	if errdefs.IsNotFound(err) {
		r.retireContainerBridges(expected.ContainerID)
		failure = errors.Join(r.removeOwnerDisposableVolumes(ctx, sandbox), r.confirmWorkspaceFiles(ctx, sandbox))
		if failure == nil {
			r.audit("delete_completed", sandbox, nil)
		}
		return failure
	}
	if err != nil {
		return fmt.Errorf("delete sandbox: %w", err)
	}
	r.retireContainerBridges(expected.ContainerID)
	failure = errors.Join(r.removeOwnerDisposableVolumes(ctx, sandbox), r.confirmWorkspaceFiles(ctx, sandbox))
	if failure == nil {
		r.audit("delete_completed", sandbox, nil)
	}
	return failure
}

func (r *Runtime) ListManaged(ctx context.Context) ([]appRuntime.Sandbox, error) {
	filters := client.Filters{}.
		Add("label", managedLabel+"=true").
		Add("label", installationLabel+"="+r.installationID)
	result, err := r.engine.ContainerList(ctx, client.ContainerListOptions{All: true, Filters: filters})
	if err != nil {
		return nil, fmt.Errorf("list managed sandboxes: %w", err)
	}
	sandboxes := make([]appRuntime.Sandbox, 0, len(result.Items))
	for _, item := range result.Items {
		if item.Labels[managedLabel] != "true" || item.Labels[installationLabel] != r.installationID {
			continue
		}
		role := item.Labels[roleLabel]
		if role != workspaceRole && role != loginRole && role != toolInstallerRole {
			continue
		}
		runtimeProtocol, runtimeContract, labelErr := runtimeLabels(item.Labels)
		if labelErr != nil {
			return nil, fmt.Errorf("inspect managed sandbox labels for %s: %w", item.ID, labelErr)
		}
		sandboxes = append(sandboxes, appRuntime.Sandbox{
			ContainerID: item.ID, SessionID: item.Labels[sessionLabel], Role: role, Running: strings.EqualFold(string(item.State), "running"),
			RuntimeProtocol: runtimeProtocol, RuntimeContract: runtimeContract,
			OperationID: item.Labels[operationLabel], StepID: item.Labels[stepLabel], SpecFingerprint: item.Labels[specFingerprintLabel],
			ImageID: item.ImageID,
		})
	}
	return sandboxes, nil
}

func runtimeLabels(labels map[string]string) (string, string, error) {
	return labels[runtimeProtocolLabel], labels[runtimeContractLabel], nil
}

func (r *Runtime) removeOwnedContainer(ctx context.Context, expected appRuntime.Sandbox, reason string) error {
	if err := r.checkMutation(ctx); err != nil {
		return err
	}
	sandbox, err := r.Inspect(ctx, expected.ContainerID)
	if err != nil {
		if errors.Is(err, appRuntime.ErrSandboxContainerMissing) {
			r.retireContainerBridges(expected.ContainerID)
			return nil
		}
		return err
	}
	if !sandboxIdentityMatches(sandbox, expected) {
		return errors.New("refusing automatic deletion after sandbox identity mismatch")
	}
	r.audit("automatic_delete_requested", sandbox, nil, "reason", reason)
	if err := r.checkMutation(ctx); err != nil {
		return err
	}
	_, err = r.engine.ContainerRemove(ctx, expected.ContainerID, client.ContainerRemoveOptions{Force: true, RemoveVolumes: sandbox.Role != appRuntime.RoleLogin})
	if errdefs.IsNotFound(err) {
		r.retireContainerBridges(expected.ContainerID)
		return nil
	}
	if err != nil {
		r.audit("automatic_delete_failed", sandbox, err, "reason", reason)
		return err
	}
	r.retireContainerBridges(expected.ContainerID)
	r.audit("automatic_delete_completed", sandbox, nil, "reason", reason)
	return nil
}

func normalizedRole(role string) string {
	if role == "" {
		return workspaceRole
	}
	return role
}

func sandboxIdentityMatches(actual, expected appRuntime.Sandbox) bool {
	return actual.SessionID == expected.SessionID &&
		normalizedRole(actual.Role) == normalizedRole(expected.Role) &&
		(expected.OperationID == "" || actual.OperationID == expected.OperationID) &&
		(expected.StepID == "" || actual.StepID == expected.StepID) &&
		(expected.SpecFingerprint == "" || actual.SpecFingerprint == expected.SpecFingerprint) &&
		(expected.ImageID == "" || actual.ImageID == expected.ImageID)
}

func (r *Runtime) mutationContext() context.Context {
	if r.mutationCtx != nil {
		return r.mutationCtx
	}
	return context.Background()
}

func (r *Runtime) checkMutation(ctx context.Context) error {
	if ctx == nil {
		return errors.New("mutation context is required")
	}
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("sandbox mutation is fenced: %w", err)
	}
	if r != nil && r.mutationCtx != nil {
		if err := r.mutationCtx.Err(); err != nil {
			return fmt.Errorf("sandbox mutation is fenced: %w", err)
		}
	}
	return nil
}

func (r *Runtime) audit(event string, sandbox appRuntime.Sandbox, err error, attributes ...any) {
	if r.logger == nil {
		return
	}
	values := []any{"event", event, "installation_id", r.installationID, "session_id", sandbox.SessionID, "container_id", sandbox.ContainerID, "role", sandbox.Role}
	values = append(values, attributes...)
	if err != nil {
		values = append(values, "error", err)
		r.logger.Error("Docker destructive operation", values...)
		return
	}
	r.logger.Info("Docker destructive operation", values...)
}
