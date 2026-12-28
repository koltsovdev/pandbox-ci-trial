package docker

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/netip"
	"strings"
	"sync"
	"time"

	"github.com/containerd/errdefs"
	"github.com/moby/moby/api/pkg/stdcopy"
	containertypes "github.com/moby/moby/api/types/container"
	mounttypes "github.com/moby/moby/api/types/mount"
	networktypes "github.com/moby/moby/api/types/network"
	"github.com/moby/moby/client"

	"github.com/koltsovdev/pandbox/internal/diagnostics"
	appRuntime "github.com/koltsovdev/pandbox/internal/runtime"
)

const (
	serviceRole        = "service"
	serviceNetworkRole = "service-network"
	serviceVolumeRole  = "service-volume"
	serviceSubnetBits  = 28
)

type serviceEngine interface {
	NetworkCreate(context.Context, string, client.NetworkCreateOptions) (client.NetworkCreateResult, error)
	NetworkInspect(context.Context, string, client.NetworkInspectOptions) (client.NetworkInspectResult, error)
	NetworkRemove(context.Context, string, client.NetworkRemoveOptions) (client.NetworkRemoveResult, error)
	VolumeCreate(context.Context, client.VolumeCreateOptions) (client.VolumeCreateResult, error)
	VolumeInspect(context.Context, string, client.VolumeInspectOptions) (client.VolumeInspectResult, error)
	VolumeRemove(context.Context, string, client.VolumeRemoveOptions) (client.VolumeRemoveResult, error)
}

func serviceNetworkName(sessionID string) string { return "pandbox-" + sessionID + "-services" }
func serviceVolumeName(sessionID, serviceID string) string {
	return "pandbox-" + sessionID + "-" + serviceID + "-data"
}
func serviceContainerName(sessionID, serviceID string) string {
	return "pandbox-" + sessionID + "-" + serviceID
}

func serviceNetworkOptions(labels map[string]string, smallSubnet bool) client.NetworkCreateOptions {
	options := client.NetworkCreateOptions{Driver: "bridge", Labels: labels}
	if smallSubnet {
		options.IPAM = &networktypes.IPAM{Config: []networktypes.IPAMConfig{
			{Subnet: netip.PrefixFrom(netip.IPv4Unspecified(), serviceSubnetBits)},
		}}
	}
	return options
}

func (r *Runtime) resourceIdentityLabels(sessionID, role, operationID, fingerprint string) map[string]string {
	labels := map[string]string{managedLabel: "true", installationLabel: r.installationID, sessionLabel: sessionID, roleLabel: role, operationLabel: operationID, specFingerprintLabel: fingerprint}
	r.decorateResourceLabels(labels)
	return labels
}

func (r *Runtime) verifyResourceLabels(labels map[string]string, sessionID, role, operationID, fingerprint string) error {
	if labels[managedLabel] != "true" || labels[installationLabel] != r.installationID || labels[sessionLabel] != sessionID || labels[roleLabel] != role {
		return appRuntime.ErrSandboxIdentityMismatch
	}
	if labels[operationLabel] != operationID || labels[specFingerprintLabel] != fingerprint {
		return appRuntime.ErrSandboxIdentityMismatch
	}
	return nil
}

func (r *Runtime) ensureServiceNetwork(ctx context.Context, sessionID, operationID, fingerprint string) error {
	if err := r.checkMutation(ctx); err != nil {
		return notDispatchedFault(err)
	}
	if sessionID == "" || operationID == "" || fingerprint == "" {
		return notDispatchedFault(errors.New("service network identity is incomplete"))
	}
	engine, ok := r.engine.(serviceEngine)
	if !ok {
		return notDispatchedFault(errors.New("docker network API is unavailable"))
	}
	name := serviceNetworkName(sessionID)
	if inspected, err := engine.NetworkInspect(ctx, name, client.NetworkInspectOptions{}); err == nil {
		return r.verifyResourceLabels(inspected.Network.Labels, sessionID, serviceNetworkRole, operationID, fingerprint)
	} else if !errdefs.IsNotFound(err) {
		return notDispatchedFault(err)
	}
	if err := r.checkMutation(ctx); err != nil {
		return notDispatchedFault(err)
	}
	labels := r.resourceIdentityLabels(sessionID, serviceNetworkRole, operationID, fingerprint)
	createCtx, observation := observeDocker(ctx)
	_, createErr := engine.NetworkCreate(createCtx, name, serviceNetworkOptions(labels, r.ServiceSubnetProof() == ServiceSubnetConfirmed))
	if createErr != nil && observation.status == http.StatusBadRequest {
		if !serviceNetworkPoolExhausted(createErr) {
			return rejectedMutationFault(errdefs.ErrInvalidArgument)
		}
		if r.logger != nil {
			metadata := appRuntime.ProvisioningMetadataFrom(ctx)
			step := metadata.Step
			if step == "" {
				step = "ensure_service_network"
			}
			r.logger.WarnContext(ctx, "Docker found no subnet for the service network",
				"event", "docker_service_network_create_rejected", "outcome", "rejected",
				"installation_id", r.installationID, "session_id", sessionID, "operation_id", operationID,
				"generation", metadata.Generation, "step", step, "attempt", metadata.Attempt,
				"http_status", observation.status, "reason", appRuntime.ProvisioningReason(appRuntime.ErrNetworkSubnetPoolExhausted))
		}
		return rejectedMutationFault(appRuntime.ErrNetworkSubnetPoolExhausted)
	}
	if createErr != nil && !errdefs.IsConflict(createErr) && appRuntime.PermanentProvisioningError(createErr) {
		return rejectedMutationFault(createErr)
	}
	inspected, inspectErr := engine.NetworkInspect(ctx, name, client.NetworkInspectOptions{})
	if inspectErr != nil {
		return unknownMutationFault(errors.Join(createErr, inspectErr))
	}
	return r.verifyResourceLabels(inspected.Network.Labels, sessionID, serviceNetworkRole, operationID, fingerprint)
}

func serviceNetworkPoolExhausted(err error) bool {
	// The stock Engine 28 and 29 IPAM drivers return this exact message.
	// The SDK adds its daemon prefix after decoding the response.
	return strings.TrimPrefix(err.Error(), "Error response from daemon: ") == "all predefined address pools have been fully subnetted"
}

func (r *Runtime) ensureServiceVolume(ctx context.Context, spec appRuntime.ServiceResourceSpec) error {
	if err := r.checkMutation(ctx); err != nil {
		return notDispatchedFault(err)
	}
	if err := validateServiceSpec(spec); err != nil {
		return notDispatchedFault(err)
	}
	labels := r.resourceIdentityLabels(spec.SessionID, serviceVolumeRole, spec.OperationID, spec.SpecFingerprint)
	return r.ensureOwnedVolume(ctx, serviceVolumeName(spec.SessionID, spec.Manifest.ID), labels, func(actual map[string]string) error {
		return r.verifyResourceLabels(actual, spec.SessionID, serviceVolumeRole, spec.OperationID, spec.SpecFingerprint)
	})
}

func validateServiceSpec(spec appRuntime.ServiceResourceSpec) error {
	if spec.SessionID == "" || spec.OperationID == "" || spec.SpecFingerprint == "" || spec.Manifest.Image == "" || spec.Manifest.PlatformDigest == "" {
		return fmt.Errorf("service resource identity is incomplete: %w", errdefs.ErrInvalidArgument)
	}
	switch spec.Manifest.ID {
	case "mongo", "postgres", "redis":
	default:
		return fmt.Errorf("unsupported service resource: %w", errdefs.ErrInvalidArgument)
	}
	return nil
}

func serviceContainerOptions(r *Runtime, spec appRuntime.ServiceResourceSpec) client.ContainerCreateOptions {
	id := spec.Manifest.ID
	labels := r.resourceIdentityLabels(spec.SessionID, serviceRole, spec.OperationID, spec.SpecFingerprint)
	labels["io.pandbox.service-id"] = id
	labels["io.pandbox.service-image"] = spec.Manifest.Image
	volumeTarget, command, environment := "", []string{}, []string{}
	memory := int64(512 << 20)
	switch id {
	case "mongo":
		volumeTarget, command, memory = "/data/db", []string{"mongod", "--bind_ip_all"}, 768<<20
		if spec.Manifest.MongoMode == "replica_set" {
			command = append(command, "--replSet", "rs0")
		}
	case "postgres":
		volumeTarget, memory = "/var/lib/postgresql/data", 384<<20
		environment = []string{"POSTGRES_HOST_AUTH_METHOD=trust", "POSTGRES_USER=pandbox", "POSTGRES_DB=pandbox", "PGDATA=/var/lib/postgresql/data/pgdata"}
	case "redis":
		volumeTarget, command, memory = "/data", []string{"redis-server", "--appendonly", "yes"}, 256<<20
	}
	pids := int64(256)
	return client.ContainerCreateOptions{
		Name:   serviceContainerName(spec.SessionID, id),
		Config: &containertypes.Config{Image: spec.Manifest.Image, Cmd: command, Env: environment, Labels: labels},
		HostConfig: &containertypes.HostConfig{
			NetworkMode:   containertypes.NetworkMode(serviceNetworkName(spec.SessionID)),
			AutoRemove:    false,
			RestartPolicy: containertypes.RestartPolicy{Name: containertypes.RestartPolicyDisabled},
			Resources:     containertypes.Resources{CPUShares: sandboxCPUShares, Memory: memory, PidsLimit: &pids},
			CapDrop:       []string{"ALL"},
			CapAdd:        []string{"CHOWN", "DAC_OVERRIDE", "SETGID", "SETUID"},
			SecurityOpt:   []string{"no-new-privileges:true"},
			LogConfig:     containertypes.LogConfig{Type: "json-file", Config: map[string]string{"max-size": "10m", "max-file": "3"}},
			Mounts:        []mounttypes.Mount{{Type: mounttypes.TypeVolume, Source: serviceVolumeName(spec.SessionID, id), Target: volumeTarget}},
		},
		NetworkingConfig: &networktypes.NetworkingConfig{EndpointsConfig: map[string]*networktypes.EndpointSettings{serviceNetworkName(spec.SessionID): {Aliases: []string{id}}}},
	}
}

func (r *Runtime) ensureServiceContainer(ctx context.Context, spec appRuntime.ServiceResourceSpec) (string, error) {
	if err := r.checkMutation(ctx); err != nil {
		return "", notDispatchedFault(err)
	}
	if err := validateServiceSpec(spec); err != nil {
		return "", notDispatchedFault(err)
	}
	name := serviceContainerName(spec.SessionID, spec.Manifest.ID)
	if inspected, err := r.engine.ContainerInspect(ctx, name, client.ContainerInspectOptions{}); err == nil {
		if verifyErr := r.verifyServiceContainerImage(ctx, inspected, spec); verifyErr != nil {
			return "", verifyErr
		}
		return inspected.Container.ID, nil
	} else if !errdefs.IsNotFound(err) {
		return "", notDispatchedFault(err)
	}
	if err := r.checkMutation(ctx); err != nil {
		return "", notDispatchedFault(err)
	}
	options := serviceContainerOptions(r, spec)
	admission, err := r.admitPoolCreate(ctx, options.Config.Labels)
	if err != nil {
		return "", err
	}
	options.HostConfig.CgroupParent = admission.parent
	created, createErr := r.engine.ContainerCreate(ctx, options)
	if createErr != nil && !errdefs.IsConflict(createErr) && appRuntime.PermanentProvisioningError(createErr) {
		return "", rejectedMutationFault(createErr)
	}
	inspected, inspectErr := r.engine.ContainerInspect(ctx, name, client.ContainerInspectOptions{})
	if inspectErr != nil {
		return created.ID, unknownMutationFault(errors.Join(createErr, inspectErr))
	}
	if err := r.verifyServiceContainerImage(ctx, inspected, spec); err != nil {
		return inspected.Container.ID, err
	}
	return inspected.Container.ID, nil
}

func (r *Runtime) verifyServiceContainer(inspected client.ContainerInspectResult, spec appRuntime.ServiceResourceSpec) error {
	if inspected.Container.Config == nil || inspected.Container.Config.Labels["io.pandbox.service-id"] != spec.Manifest.ID || inspected.Container.Config.Labels["io.pandbox.service-image"] != spec.Manifest.Image {
		return appRuntime.ErrSandboxIdentityMismatch
	}
	if inspected.Container.Config.Labels[operationLabel] != spec.OperationID || inspected.Container.Config.Labels[specFingerprintLabel] != spec.SpecFingerprint {
		return appRuntime.ErrSandboxIdentityMismatch
	}
	return r.verifyResourceLabels(inspected.Container.Config.Labels, spec.SessionID, serviceRole, spec.OperationID, spec.SpecFingerprint)
}

func (r *Runtime) observeServiceReady(ctx context.Context, spec appRuntime.ServiceResourceSpec) (bool, error) {
	containerID, running, err := r.observeServiceRunning(ctx, spec)
	if err != nil || !running {
		return false, err
	}
	check, err := r.runServiceCheck(ctx, containerID, spec)
	if err != nil {
		return false, err
	}
	return !check.running && check.exitCode == 0, nil
}

// observeServiceRunning starts a stopped service container and reports
// whether it was already running.
func (r *Runtime) observeServiceRunning(ctx context.Context, spec appRuntime.ServiceResourceSpec) (string, bool, error) {
	if err := r.checkMutation(ctx); err != nil {
		return "", false, err
	}
	if err := validateServiceSpec(spec); err != nil {
		return "", false, err
	}
	name := serviceContainerName(spec.SessionID, spec.Manifest.ID)
	inspected, err := r.engine.ContainerInspect(ctx, name, client.ContainerInspectOptions{})
	if err != nil {
		return "", false, err
	}
	if err := r.verifyServiceContainerImage(ctx, inspected, spec); err != nil {
		return "", false, err
	}
	if inspected.Container.State == nil {
		return "", false, errors.New("service container state is unavailable")
	}
	if !inspected.Container.State.Running {
		if err := r.admitPoolStart(ctx, inspected.Container.ID); err != nil {
			return "", false, err
		}
		if _, err := r.engine.ContainerStart(ctx, inspected.Container.ID, client.ContainerStartOptions{}); err != nil {
			return "", false, err
		}
		return inspected.Container.ID, false, nil
	}
	return inspected.Container.ID, true, nil
}

// serviceCheck is one finished readiness command. Output is the raw,
// demultiplexed stdout and stderr, bounded by serviceCheckOutputLimit.
type serviceCheck struct {
	running  bool
	exitCode int
	output   []byte
}

func (r *Runtime) runServiceCheck(ctx context.Context, containerID string, spec appRuntime.ServiceResourceSpec) (serviceCheck, error) {
	executionID, attached, err := r.startServiceCheck(ctx, containerID, spec)
	if err != nil {
		return serviceCheck{}, err
	}
	output, err := readServiceCheckOutput(ctx, attached)
	if err != nil {
		return serviceCheck{}, err
	}
	result, err := r.engine.ExecInspect(ctx, executionID, client.ExecInspectOptions{})
	if err != nil {
		return serviceCheck{}, err
	}
	return serviceCheck{running: result.Running, exitCode: result.ExitCode, output: output}, nil
}

// startServiceCheck dispatches the readiness command, bounded in the container
// by timeout(1), and attaches to its output.
func (r *Runtime) startServiceCheck(ctx context.Context, containerID string, spec appRuntime.ServiceResourceSpec) (string, client.ExecAttachResult, error) {
	command := append([]string{"timeout", "-k", "1s", "4s"}, serviceReadyCommand(spec.Manifest.ID, spec.Manifest.Version, spec.Manifest.MongoMode)...)
	execution, err := r.engine.ExecCreate(ctx, containerID, client.ExecCreateOptions{User: "root", AttachStdout: true, AttachStderr: true, Cmd: command})
	if err != nil {
		return "", client.ExecAttachResult{}, err
	}
	attached, err := r.engine.ExecAttach(ctx, execution.ID, client.ExecAttachOptions{TTY: false})
	return execution.ID, attached, err
}

// readServiceCheckOutput owns the attached stream until the command ends. The
// Docker exec stream is hijacked after attach: its socket is no longer governed
// by the HTTP request context, so ctx closes it and the read is size-bounded.
func readServiceCheckOutput(ctx context.Context, attached client.ExecAttachResult) ([]byte, error) {
	var closeOnce sync.Once
	closeStream := func() { closeOnce.Do(func() { attached.Close() }) }
	stopClose := context.AfterFunc(ctx, closeStream)
	defer func() { stopClose(); closeStream() }()
	var output bytes.Buffer
	_, readErr := stdcopy.StdCopy(&output, &output, io.LimitReader(attached.Reader, serviceCheckOutputLimit))
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return output.Bytes(), readErr
}

// mongoReplicaMember is the address the one-member replica set advertises: the
// service alias on the sandbox's private network, as MONGO_URL names it.
const mongoReplicaMember = "mongo:27017"

func serviceReadyCommand(id, version, mongoMode string) []string {
	switch id {
	case "mongo":
		shell := "mongosh"
		if strings.HasPrefix(version, "4.") || strings.HasPrefix(version, "5.") {
			shell = "mongo"
		}
		script := `quit(db.adminCommand({ping:1}).ok === 1 ? 0 : 1)`
		if mongoMode == "replica_set" {
			script = mongoReplicaReadyScript(mongoReplicaMember)
		}
		return []string{shell, "--quiet", "--eval", script}
	case "postgres":
		return []string{"psql", "-U", "pandbox", "-d", "pandbox", "-Atqc", "SELECT 1"}
	default:
		return []string{"redis-cli", "ping"}
	}
}

// mongoReplicaReadyScript initiates the one-member set once and reports ready
// when the member is PRIMARY. mongosh throws on a failed command where the
// legacy mongo shell returns {ok: 0}, so every command is caught inline: an
// uninitialized set fails replSetGetStatus with NotYetInitialized (94) and
// must still reach replSetInitiate. The try blocks stay inline because mongosh
// does not await a command returned from inside a helper function's try.
// AlreadyInitialized (23) from a concurrent probe is success; any other
// failure is printed for the readiness diagnosis.
func mongoReplicaReadyScript(member string) string {
	return `var status; try { status = db.adminCommand({replSetGetStatus: 1}) } catch (error) { status = {ok: 0, code: error.code, errmsg: error.message} }
if (status.ok !== 1) {
  if (status.code !== 94) { print("replSetGetStatus: " + status.errmsg); quit(1) }
  var initiated; try { initiated = db.adminCommand({replSetInitiate: {_id: "rs0", members: [{_id: 0, host: "` + member + `"}]}}) } catch (error) { initiated = {ok: 0, code: error.code, errmsg: error.message} }
  if (initiated.ok !== 1 && initiated.code !== 23) { print("replSetInitiate: " + initiated.errmsg); quit(1) }
}
var hello; try { hello = db.adminCommand({isMaster: 1}) } catch (error) { hello = {ok: 0, errmsg: error.message} }
if (hello.ismaster !== true) { print(hello.ok === 1 ? "waiting for PRIMARY" : "isMaster: " + hello.errmsg); quit(1) }
quit(0)`
}

func (r *Runtime) DeleteServiceContainer(ctx context.Context, spec appRuntime.ServiceResourceSpec) (failure error) {
	ctx, observation := observeDocker(ctx)
	observation.coalesced = true
	started := time.Now()
	step, reason := "service_delete_fence", "mutation_fenced"
	defer func() {
		if failure != nil {
			failure = diagnostics.At(step, reason, started, failure, append(append(dockerErrorAttrs(failure), observation.attrs()...), diagnostics.ContextAttrs(ctx, started)...)...)
		}
	}()
	mark := func(operation, code string) {
		step, reason = operation, code
		started = time.Now()
		observation.status = 0
	}
	if err := r.checkMutation(ctx); err != nil {
		return err
	}
	// With a recorded ID only that exact container is removed: a different
	// container under the service's name is left alone.
	mark("service_container_inspect", "service_container_inspect_failed")
	inspected, err := r.engine.ContainerInspect(ctx, serviceContainerRef(spec), client.ContainerInspectOptions{})
	if errdefs.IsNotFound(err) {
		return nil
	}
	if err != nil {
		return err
	}
	mark("service_container_identity", "service_container_identity_mismatch")
	if spec.ContainerID != "" && inspected.Container.ID != spec.ContainerID {
		return appRuntime.ErrSandboxIdentityMismatch
	}
	if err := r.verifyServiceContainerImage(ctx, inspected, spec); err != nil {
		return err
	}
	mark("service_delete_fence", "mutation_fenced")
	if err := r.checkMutation(ctx); err != nil {
		return err
	}
	// Remove image-declared anonymous volumes; named service data is removed
	// separately by DeleteServiceVolume after its own identity check.
	mark("service_container_remove", "service_container_remove_failed")
	_, err = r.engine.ContainerRemove(ctx, inspected.Container.ID, client.ContainerRemoveOptions{Force: true, RemoveVolumes: true})
	if err != nil && !errdefs.IsNotFound(err) {
		return err
	}
	return nil
}

func (r *Runtime) DeleteServiceVolume(ctx context.Context, spec appRuntime.ServiceResourceSpec) (failure error) {
	ctx, observation := observeDocker(ctx)
	observation.coalesced = true
	started := time.Now()
	step, reason := "service_delete_fence", "mutation_fenced"
	defer func() {
		if failure != nil {
			failure = diagnostics.At(step, reason, started, failure, append(append(dockerErrorAttrs(failure), observation.attrs()...), append(diagnostics.ContextAttrs(ctx, started), slog.String("volume_name", diagnostics.ID(serviceVolumeName(spec.SessionID, spec.Manifest.ID))), slog.String("sandbox_id", diagnostics.ID(spec.SessionID)), slog.String("service_id", diagnostics.ID(spec.Manifest.ID)))...)...)
		}
	}()
	mark := func(operation, code string) {
		step, reason = operation, code
		started = time.Now()
		observation.status = 0
	}
	if err := r.checkMutation(ctx); err != nil {
		return err
	}
	engine, ok := r.engine.(serviceEngine)
	if !ok {
		return errors.New("docker volume API is unavailable")
	}
	name := serviceVolumeName(spec.SessionID, spec.Manifest.ID)
	mark("service_volume_inspect", "service_volume_inspect_failed")
	inspected, err := engine.VolumeInspect(ctx, name, client.VolumeInspectOptions{})
	if errdefs.IsNotFound(err) {
		return nil
	}
	if err != nil {
		return err
	}
	mark("service_volume_identity", "service_volume_identity_mismatch")
	if err := r.verifyResourceLabels(inspected.Volume.Labels, spec.SessionID, serviceVolumeRole, spec.OperationID, spec.SpecFingerprint); err != nil {
		return err
	}
	mark("service_delete_fence", "mutation_fenced")
	if err := r.checkMutation(ctx); err != nil {
		return err
	}
	mark("service_volume_remove", "service_volume_remove_failed")
	_, err = engine.VolumeRemove(ctx, name, client.VolumeRemoveOptions{Force: false})
	if err != nil && !errdefs.IsNotFound(err) {
		return err
	}
	return nil
}

func (r *Runtime) DeleteServiceNetwork(ctx context.Context, sessionID, operationID, fingerprint string) (failure error) {
	ctx, observation := observeDocker(ctx)
	observation.coalesced = true
	started := time.Now()
	step, reason := "service_delete_fence", "mutation_fenced"
	defer func() {
		if failure != nil {
			failure = diagnostics.At(step, reason, started, failure, append(append(dockerErrorAttrs(failure), observation.attrs()...), diagnostics.ContextAttrs(ctx, started)...)...)
		}
	}()
	mark := func(operation, code string) {
		step, reason = operation, code
		started = time.Now()
		observation.status = 0
	}
	if err := r.checkMutation(ctx); err != nil {
		return err
	}
	engine, ok := r.engine.(serviceEngine)
	if !ok {
		return errors.New("docker network API is unavailable")
	}
	name := serviceNetworkName(sessionID)
	mark("service_network_inspect", "service_network_inspect_failed")
	inspected, err := engine.NetworkInspect(ctx, name, client.NetworkInspectOptions{})
	if errdefs.IsNotFound(err) {
		return nil
	}
	if err != nil {
		return err
	}
	mark("service_network_identity", "service_network_identity_mismatch")
	if err := r.verifyResourceLabels(inspected.Network.Labels, sessionID, serviceNetworkRole, operationID, fingerprint); err != nil {
		return err
	}
	mark("service_delete_fence", "mutation_fenced")
	if err := r.checkMutation(ctx); err != nil {
		return err
	}
	mark("service_network_remove", "service_network_remove_failed")
	_, err = engine.NetworkRemove(ctx, name, client.NetworkRemoveOptions{})
	if err != nil && !errdefs.IsNotFound(err) {
		return err
	}
	return nil
}

var (
	_ appRuntime.ServiceResourceRuntime = (*Runtime)(nil)
	_ appRuntime.ServiceStartObserver   = (*Runtime)(nil)
	_ appRuntime.ServiceDiagnoser       = (*Runtime)(nil)
	_ appRuntime.ServiceInstanceProbe   = (*Runtime)(nil)
	_ appRuntime.ServiceRunningObserver = (*Runtime)(nil)
)

func serviceResult(err error, sandbox appRuntime.Sandbox) (appRuntime.ProvisioningResult, error) {
	outcome := appRuntime.OutcomeConfirmed
	reason := ""
	if err != nil {
		reason = appRuntime.ProvisioningReason(err)
		outcome = appRuntime.OutcomeUnknown
		var fault *appRuntime.ProvisioningFault
		if errors.As(err, &fault) {
			outcome = fault.Outcome
			reason = fault.Reason
		}
		if outcome == appRuntime.OutcomeIdentityConflict || reason == "identity_conflict" {
			outcome = appRuntime.OutcomeIdentityConflict
			sandbox = appRuntime.Sandbox{}
		} else if outcome != appRuntime.OutcomeNotDispatched && outcome != appRuntime.OutcomeRejected && appRuntime.PermanentProvisioningError(err) {
			outcome = appRuntime.OutcomePermanentFailure
		}
	}
	return result(outcome, sandbox, reason), err
}
func (r *Runtime) EnsureServiceNetwork(ctx context.Context, id, op, fp string) (value appRuntime.ProvisioningResult, err error) {
	ctx, wrap := providerAttempt(ctx)
	defer func() { err = wrap(err) }()
	return serviceResult(r.ensureServiceNetwork(ctx, id, op, fp), appRuntime.Sandbox{})
}
func (r *Runtime) EnsureServiceVolume(ctx context.Context, spec appRuntime.ServiceResourceSpec) (value appRuntime.ProvisioningResult, err error) {
	ctx, wrap := providerAttempt(ctx)
	defer func() { err = wrap(err) }()
	return serviceResult(r.ensureServiceVolume(ctx, spec), appRuntime.Sandbox{})
}
func (r *Runtime) EnsureServiceContainer(ctx context.Context, spec appRuntime.ServiceResourceSpec) (value appRuntime.ProvisioningResult, err error) {
	ctx, wrap := providerAttempt(ctx)
	defer func() { err = wrap(err) }()
	id, err := r.ensureServiceContainer(ctx, spec)
	return serviceResult(err, appRuntime.Sandbox{ContainerID: id})
}
func (r *Runtime) ObserveServiceReady(ctx context.Context, spec appRuntime.ServiceResourceSpec) (value appRuntime.ProvisioningResult, err error) {
	ctx, wrap := providerAttempt(ctx)
	defer func() { err = wrap(err) }()
	ready, err := r.observeServiceReady(ctx, spec)
	observed, err := serviceResult(err, appRuntime.Sandbox{})
	if err == nil && !ready {
		observed.Outcome = appRuntime.OutcomePending
	}
	return observed, err
}

// ObserveServiceRunning starts a stopped service container and confirms a
// running one without its readiness command.
func (r *Runtime) ObserveServiceRunning(ctx context.Context, spec appRuntime.ServiceResourceSpec) (value appRuntime.ProvisioningResult, err error) {
	ctx, wrap := providerAttempt(ctx)
	defer func() { err = wrap(err) }()
	_, running, err := r.observeServiceRunning(ctx, spec)
	observed, err := serviceResult(err, appRuntime.Sandbox{})
	if err == nil && !running {
		observed.Outcome = appRuntime.OutcomePending
	}
	return observed, err
}

// ObserveServiceStart starts a service container that awaits its first
// start, checks the readiness of a running one, and reports one that exited
// after starting without starting it again.
func (r *Runtime) ObserveServiceStart(ctx context.Context, spec appRuntime.ServiceResourceSpec) (value appRuntime.ServiceStart, err error) {
	ctx, wrap := providerAttempt(ctx)
	defer func() { err = wrap(err) }()
	if err := r.checkMutation(ctx); err != nil {
		return value, err
	}
	if err := validateServiceSpec(spec); err != nil {
		return value, err
	}
	// With a recorded ID the observation is tied to that instance: another
	// container under the service's name is neither started nor read.
	inspected, err := r.engine.ContainerInspect(ctx, serviceContainerRef(spec), client.ContainerInspectOptions{})
	if err != nil {
		return value, err
	}
	if spec.ContainerID != "" && inspected.Container.ID != spec.ContainerID {
		return value, appRuntime.ErrSandboxIdentityMismatch
	}
	if err := r.verifyServiceContainerImage(ctx, inspected, spec); err != nil {
		return value, err
	}
	state := inspected.Container.State
	if state == nil {
		return value, errors.New("service container state is unavailable")
	}
	value.ObservedAt = time.Now().UTC()
	switch {
	case state.Running:
		check, err := r.runServiceCheck(ctx, inspected.Container.ID, spec)
		if err != nil {
			return r.startAfterFailedCheck(ctx, inspected.Container.ID, spec, value, err)
		}
		value.Ready = !check.running && check.exitCode == 0
	case state.Status == containertypes.StateCreated:
		if err = r.admitPoolStart(ctx, inspected.Container.ID); err == nil {
			_, err = r.engine.ContainerStart(ctx, inspected.Container.ID, client.ContainerStartOptions{})
		}
	case terminalServiceState(state.Status):
		value.Exited, value.ExitCode = true, state.ExitCode
	}
	// Paused, restarting or being removed: not ready, and not an exit.
	return value, err
}

// startAfterFailedCheck looks at the same container again after its readiness
// check failed. The process can exit between the inspection and the check,
// and the Engine then refuses the exec with a conflict: the container in a
// terminal state is that exit, with its real code. Another container, or one
// that is no longer ours, stays an identity mismatch.
func (r *Runtime) startAfterFailedCheck(ctx context.Context, id string, spec appRuntime.ServiceResourceSpec, value appRuntime.ServiceStart, checkErr error) (appRuntime.ServiceStart, error) {
	again, err := r.engine.ContainerInspect(ctx, id, client.ContainerInspectOptions{})
	if err != nil {
		if errdefs.IsConflict(checkErr) {
			// The read that was to resolve the conflict decides alone: a
			// conflict is no evidence of a resource that is not ours.
			return value, err
		}
		// Otherwise both stay: a refused re-read is not hidden behind a
		// transient check error.
		return value, errors.Join(checkErr, err)
	}
	if again.Container.ID != id {
		return value, appRuntime.ErrSandboxIdentityMismatch
	}
	if err := r.verifyServiceContainerImage(ctx, again, spec); err != nil {
		return value, err
	}
	state := again.Container.State
	switch {
	case state != nil && terminalServiceState(state.Status):
		value.Exited, value.ExitCode = true, state.ExitCode
		return value, nil
	case errdefs.IsConflict(checkErr):
		// The Engine refused to check our own container in its current
		// state: not ready yet, and not a resource of someone else.
		return value, nil
	}
	return value, checkErr
}

// terminalServiceState is a Docker state whose exit code is final.
func terminalServiceState(status containertypes.ContainerState) bool {
	return status == containertypes.StateExited || status == containertypes.StateDead
}

// serviceContainerRef names the recorded container when the spec carries its
// ID, else the service's container name.
func serviceContainerRef(spec appRuntime.ServiceResourceSpec) string {
	if spec.ContainerID != "" {
		return spec.ContainerID
	}
	return serviceContainerName(spec.SessionID, spec.Manifest.ID)
}

// serviceCheckTimedOutExit and serviceCheckKilledExit are the exits of
// timeout(1) around the readiness command, when its limit, or the kill after
// it, ended the command.
const (
	serviceCheckTimedOutExit = 124
	serviceCheckKilledExit   = 137
)

// ServiceInstanceReady reports whether the recorded container runs and passes
// its readiness check. It neither starts nor removes the container. A missing
// or stopped one, or a check that finished on its own with a non-zero code,
// is a completed "not ready". A check its time limit ended is
// ErrServiceCheckTimedOut. Any other failure or an unknown state is an error,
// not an answer. The check is fenced as a mutation: the replica set's check
// initiates the set.
func (r *Runtime) ServiceInstanceReady(ctx context.Context, spec appRuntime.ServiceResourceSpec) (ready bool, err error) {
	ctx, wrap := providerAttempt(ctx)
	defer func() { err = wrap(err) }()
	if err := r.checkMutation(ctx); err != nil {
		return false, err
	}
	if spec.ContainerID == "" {
		return false, fmt.Errorf("service container ID is required: %w", errdefs.ErrInvalidArgument)
	}
	if err := validateServiceSpec(spec); err != nil {
		return false, err
	}
	inspected, err := r.engine.ContainerInspect(ctx, spec.ContainerID, client.ContainerInspectOptions{})
	if errdefs.IsNotFound(err) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if inspected.Container.ID != spec.ContainerID {
		return false, appRuntime.ErrSandboxIdentityMismatch
	}
	if err := r.verifyServiceContainerImage(ctx, inspected, spec); err != nil {
		return false, err
	}
	if inspected.Container.State == nil {
		return false, errors.New("service container state is unavailable")
	}
	if !inspected.Container.State.Running {
		return false, nil
	}
	check, err := r.runServiceCheck(ctx, spec.ContainerID, spec)
	if err != nil {
		return false, err
	}
	switch {
	case check.running:
		return false, errors.New("the readiness check did not finish")
	case check.exitCode == serviceCheckTimedOutExit || check.exitCode == serviceCheckKilledExit:
		// The check's own time limit ended it: the service did not answer in time.
		return false, appRuntime.ErrServiceCheckTimedOut
	}
	return check.exitCode == 0, nil
}

func (r *Runtime) ObserveServiceResource(ctx context.Context, spec appRuntime.ServiceResourceSpec, kind string) (value appRuntime.ProvisioningResult, err error) {
	ctx, wrap := providerAttempt(ctx)
	defer func() { err = wrap(err) }()
	engine, ok := r.engine.(serviceEngine)
	if !ok {
		return serviceResult(errdefs.ErrNotImplemented, appRuntime.Sandbox{})
	}
	var labels map[string]string
	var role string
	switch kind {
	case "network":
		observed, e := engine.NetworkInspect(ctx, serviceNetworkName(spec.SessionID), client.NetworkInspectOptions{})
		err = e
		labels = observed.Network.Labels
		role = serviceNetworkRole
	case "volume":
		observed, e := engine.VolumeInspect(ctx, serviceVolumeName(spec.SessionID, spec.Manifest.ID), client.VolumeInspectOptions{})
		err = e
		labels = observed.Volume.Labels
		role = serviceVolumeRole
	case "container":
		observed, e := r.engine.ContainerInspect(ctx, serviceContainerName(spec.SessionID, spec.Manifest.ID), client.ContainerInspectOptions{})
		err = e
		if err == nil {
			return serviceResult(r.verifyServiceContainerImage(ctx, observed, spec), appRuntime.Sandbox{ContainerID: observed.Container.ID})
		}
	default:
		return serviceResult(errdefs.ErrInvalidArgument, appRuntime.Sandbox{})
	}
	if errdefs.IsNotFound(err) {
		return result(appRuntime.OutcomePending, appRuntime.Sandbox{}, "resource_absent"), nil
	}
	if err != nil {
		return serviceResult(err, appRuntime.Sandbox{})
	}
	return serviceResult(r.verifyResourceLabels(labels, spec.SessionID, role, spec.OperationID, spec.SpecFingerprint), appRuntime.Sandbox{})
}

func (r *Runtime) verifyServiceContainerImage(ctx context.Context, inspected client.ContainerInspectResult, spec appRuntime.ServiceResourceSpec) error {
	if err := r.verifyServiceContainer(inspected, spec); err != nil {
		return err
	}
	image, err := r.inspectRunnableImage(ctx, spec.Manifest.Image)
	if err != nil {
		return err
	}
	if image.ID == "" || inspected.Container.Image != image.ID {
		return appRuntime.ErrSandboxIdentityMismatch
	}
	return nil
}

func unknownMutationFault(err error) error {
	reason := "outcome_unknown"
	if appRuntime.ProvisioningReason(err) == "permission_denied" {
		reason = "permission_denied"
	}
	return &appRuntime.ProvisioningFault{Outcome: appRuntime.OutcomeUnknown, Reason: reason, Cause: err}
}
