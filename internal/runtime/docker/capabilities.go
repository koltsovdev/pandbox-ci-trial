package docker

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"
	"time"

	"github.com/containerd/errdefs"
	containertypes "github.com/moby/moby/api/types/container"
	mounttypes "github.com/moby/moby/api/types/mount"
	networktypes "github.com/moby/moby/api/types/network"
	"github.com/moby/moby/client"
	"golang.org/x/mod/semver"

	"github.com/koltsovdev/pandbox/internal/resourcegroup"
	appRuntime "github.com/koltsovdev/pandbox/internal/runtime"
)

const (
	capabilityRole              = "capability-probe"
	capabilityProbeBudget       = 90 * time.Second
	capabilityCleanupBudget     = 30 * time.Second
	subnetProbeInfoBudget       = 5 * time.Second
	subnetProbeAllocationBudget = 8 * time.Second
)

// ServiceSubnetProof is the bounded result of the startup check for
// size-only service networks. Only ServiceSubnetConfirmed enables them.
type ServiceSubnetProof string

const (
	ServiceSubnetConfirmed        ServiceSubnetProof = "confirmed"
	serviceSubnetUnverified       ServiceSubnetProof = "capability_unverified"
	serviceSubnetInfoUnavailable  ServiceSubnetProof = "engine_info_unavailable"
	serviceSubnetUnknownVersion   ServiceSubnetProof = "engine_version_unconfirmed"
	serviceSubnetOlderEngine      ServiceSubnetProof = "engine_before_29"
	serviceSubnetConfiguredPools  ServiceSubnetProof = "operator_pools"
	serviceSubnetEligible         ServiceSubnetProof = "eligible"
	serviceSubnetCreateRefused    ServiceSubnetProof = "size_create_refused"
	serviceSubnetCreateUnknown    ServiceSubnetProof = "size_create_undetermined"
	serviceSubnetUnprovedReadback ServiceSubnetProof = "size_readback_unconfirmed"
)

func (r *Runtime) CheckAllocation() error {
	r.capabilityMu.RLock()
	defer r.capabilityMu.RUnlock()
	if r.capabilityReason != "" {
		return fmt.Errorf("%w: %s", appRuntime.ErrRuntimeCapabilityUnavailable, r.capabilityReason)
	}
	return nil
}
func (r *Runtime) InvalidateCapabilities(reason string) {
	r.capabilityMu.Lock()
	r.capabilityReason = reason
	r.serviceSubnetProof = serviceSubnetUnverified
	r.capabilityMu.Unlock()
}

// ServiceSubnetProof reports the allocation mode and its verification result.
func (r *Runtime) ServiceSubnetProof() ServiceSubnetProof {
	r.capabilityMu.RLock()
	defer r.capabilityMu.RUnlock()
	if r.serviceSubnetProof == "" {
		return serviceSubnetUnverified
	}
	return r.serviceSubnetProof
}

// VerifyCapabilities is the shared installer/startup boundary. It exercises the
// selected manager endpoint with one owned container, network and volume. GETs
// only consume its stored verdict. Cleanup failure is a failed verification.
func (r *Runtime) VerifyCapabilities(parent context.Context, image string) (err error) {
	r.InvalidateCapabilities("verification_pending")
	proof := serviceSubnetUnverified
	defer func() {
		reason := ""
		if err != nil {
			reason = appRuntime.ProvisioningReason(err)
			proof = serviceSubnetUnverified
		}
		r.capabilityMu.Lock()
		r.capabilityReason, r.serviceSubnetProof = reason, proof
		r.capabilityMu.Unlock()
		if err == nil && r.logger != nil {
			r.logger.InfoContext(parent, "Docker service subnet capability verified",
				"event", "docker_service_subnet_capability_verified",
				"installation_id", r.installationID, "proof", string(proof))
		}
	}()
	deadline := time.Now().Add(capabilityProbeBudget)
	ctx, cancel := context.WithDeadline(parent, deadline)
	defer cancel()
	engine, ok := r.engine.(serviceEngine)
	if !ok {
		return errors.New("docker network/volume API unavailable")
	}
	image, err = r.ResolveImage(ctx, image)
	if err != nil {
		return err
	}
	token := make([]byte, 12)
	if _, err = rand.Read(token); err != nil {
		return err
	}
	attempt := hex.EncodeToString(token)
	name := "pandbox-" + r.installationID + "-probe-" + attempt
	labels := r.resourceIdentityLabels(attempt, capabilityRole, attempt, attempt)
	// Exact identity/name read-back also recovers interrupted attempts. Containers
	// remain distinct from workspace/login and cannot enter session reconciliation.
	if err = r.recoverCapabilityProbes(ctx); err != nil {
		return err
	}
	defer func() {
		cleanCtx, cleanCancel := context.WithTimeout(parent, capabilityCleanupBudget)
		defer cleanCancel()
		err = errors.Join(err, r.cleanupCapabilityProbe(cleanCtx, name, labels))
	}()
	if _, err = engine.NetworkInspect(ctx, name, client.NetworkInspectOptions{}); !errdefs.IsNotFound(err) {
		if err == nil {
			err = appRuntime.ErrSandboxIdentityMismatch
		}
		return err
	}
	if err = ctx.Err(); err != nil {
		return err
	}
	// Pause the 90-second mandatory budget for the optional network probe.
	// Info, the size attempt and cleanup use their own 5s, 8s and 30s
	// limits respectively. The caller's deadline still bounds every phase.
	remaining := time.Until(deadline)
	cancel()
	proof, err = r.prepareSubnetProbe(parent, engine, name, labels)
	if err != nil {
		return err
	}
	if proof != ServiceSubnetConfirmed {
		remaining, err = createOrdinaryProbeNetwork(parent, engine, name, labels, proof, remaining)
		if err != nil {
			return err
		}
	}
	ctx, resume := context.WithTimeout(parent, remaining)
	defer resume()
	if _, err = engine.VolumeInspect(ctx, name, client.VolumeInspectOptions{}); !errdefs.IsNotFound(err) {
		if err == nil {
			err = appRuntime.ErrSandboxIdentityMismatch
		}
		return err
	}
	if _, err = engine.VolumeCreate(ctx, client.VolumeCreateOptions{Name: name, Labels: labels}); err != nil {
		return err
	}
	// Probe the same shared resource profile as production Sandboxes.
	host := sandboxProbeHostConfig(containertypes.NetworkMode(name), "")
	host.Mounts = []mounttypes.Mount{{Type: mounttypes.TypeVolume, Source: name, Target: "/probe"}}
	created, err := r.engine.ContainerCreate(ctx, client.ContainerCreateOptions{Name: name, Config: &containertypes.Config{Image: image, User: "root", Entrypoint: []string{"/bin/sh"}, Cmd: []string{"-c", "sleep 75"}, Labels: labels}, HostConfig: host})
	if err != nil {
		return err
	}
	if _, err = r.engine.ContainerStart(ctx, created.ID, client.ContainerStartOptions{}); err != nil {
		return err
	}
	execution, err := r.engine.ExecCreate(ctx, created.ID, client.ExecCreateOptions{User: "root", AttachStdout: true, AttachStderr: true, Cmd: []string{"/bin/sh", "-c", "test -d /probe && printf probe > /probe/check && test -s /probe/check && /opt/pandbox/runtime/bin/pandbox-cgroup-probe"}})
	if err != nil {
		return err
	}
	attached, err := r.engine.ExecAttach(ctx, execution.ID, client.ExecAttachOptions{})
	if err != nil {
		return err
	}
	var once sync.Once
	closeStream := func() { once.Do(func() { attached.Close() }) }
	stop := context.AfterFunc(ctx, closeStream)
	_, err = io.Copy(io.Discard, io.LimitReader(attached.Reader, 64<<10))
	stop()
	closeStream()
	if err != nil {
		return err
	}
	if err = ctx.Err(); err != nil {
		return err
	}
	observed, err := r.engine.ExecInspect(ctx, execution.ID, client.ExecInspectOptions{})
	if err != nil {
		return err
	}
	if !observed.Running && observed.ExitCode == resourcegroup.ProbeKillMissing {
		return resourcegroup.ErrKillMissing
	}
	if observed.Running || observed.ExitCode != 0 {
		return errors.New("docker runtime/cgroup capability probe failed")
	}
	return r.stopRetained(ctx, created.ID, func(observed client.ContainerInspectResult) error {
		if observed.Container.Config == nil || !sameProbeLabels(observed.Container.Config.Labels, labels) {
			return appRuntime.ErrSandboxIdentityMismatch
		}
		return nil
	})
}

func (r *Runtime) subnetProbeEligibility(parent context.Context) ServiceSubnetProof {
	reader, ok := r.engine.(imagePlatformEngine)
	if !ok {
		return serviceSubnetInfoUnavailable
	}
	ctx, cancel := context.WithTimeout(parent, subnetProbeInfoBudget)
	defer cancel()
	result, err := reader.Info(ctx, client.InfoOptions{})
	if err != nil {
		return serviceSubnetInfoUnavailable
	}
	if len(result.Info.DefaultAddressPools) != 0 {
		return serviceSubnetConfiguredPools
	}
	version := "v" + strings.TrimPrefix(result.Info.ServerVersion, "v")
	if !semver.IsValid(version) {
		return serviceSubnetUnknownVersion
	}
	if semver.Compare(version, "v29.0.0") < 0 {
		return serviceSubnetOlderEngine
	}
	return serviceSubnetEligible
}

func (r *Runtime) prepareSubnetProbe(parent context.Context, engine serviceEngine, name string, labels map[string]string) (ServiceSubnetProof, error) {
	proof := r.subnetProbeEligibility(parent)
	if proof != serviceSubnetEligible {
		return proof, nil
	}
	proof = probeSmallSubnet(parent, engine, name, labels)
	if proof == ServiceSubnetConfirmed {
		return proof, nil
	}
	// The original name may be absent even while Docker finishes the
	// request. Keep its outcome so a later conflict is read back as well.
	ctx, cancel := context.WithTimeout(parent, capabilityCleanupBudget)
	defer cancel()
	return proof, cleanupCapabilityProbeNetwork(ctx, engine, name, labels)
}

func probeSmallSubnet(parent context.Context, engine serviceEngine, name string, labels map[string]string) ServiceSubnetProof {
	ctx, cancel := context.WithTimeout(parent, subnetProbeAllocationBudget)
	defer cancel()
	createCtx, observation := observeDocker(ctx)
	if _, err := engine.NetworkCreate(createCtx, name, serviceNetworkOptions(labels, true)); err != nil {
		if observation.status >= 400 && observation.status < 500 {
			return serviceSubnetCreateRefused
		}
		return serviceSubnetCreateUnknown
	}
	inspected, err := engine.NetworkInspect(ctx, name, client.NetworkInspectOptions{})
	if err != nil || inspected.Network.Name != name ||
		!sameProbeLabels(inspected.Network.Labels, labels) || !hasSmallIPv4Subnet(inspected.Network.IPAM) {
		return serviceSubnetUnprovedReadback
	}
	return ServiceSubnetConfirmed
}

func createOrdinaryProbeNetwork(parent context.Context, engine serviceEngine, name string, labels map[string]string, previous ServiceSubnetProof, remaining time.Duration) (time.Duration, error) {
	create := func() error {
		deadline := time.Now().Add(remaining)
		ctx, cancel := context.WithDeadline(parent, deadline)
		defer cancel()
		_, err := engine.NetworkCreate(ctx, name, serviceNetworkOptions(labels, false))
		remaining = time.Until(deadline)
		return err
	}
	err := create()
	if previous != serviceSubnetCreateUnknown || !errdefs.IsConflict(err) {
		return remaining, err
	}
	// Docker serializes creates with the same name. A conflict after the
	// earlier 404 may be the original request committing. Use an owned
	// network for the mandatory probe without upgrading the subnet verdict.
	// This read-back and any cleanup finish the optional request and use
	// its own recovery budget. Only the ordinary POSTs spend mandatory time.
	recoveryCtx, cancelRecovery := context.WithTimeout(parent, capabilityCleanupBudget)
	defer cancelRecovery()
	inspected, readErr := engine.NetworkInspect(recoveryCtx, name, client.NetworkInspectOptions{})
	if readErr != nil {
		return remaining, errors.Join(err, readErr)
	}
	if inspected.Network.Name != name || !sameProbeLabels(inspected.Network.Labels, labels) {
		return remaining, appRuntime.ErrSandboxIdentityMismatch
	}
	if hasSmallIPv4Subnet(inspected.Network.IPAM) {
		return remaining, nil
	}
	if err := cleanupCapabilityProbeNetwork(recoveryCtx, engine, name, labels); err != nil {
		return remaining, err
	}
	err = create()
	return remaining, err
}

func hasSmallIPv4Subnet(ipam networktypes.IPAM) bool {
	found := false
	for _, config := range ipam.Config {
		subnet := config.Subnet
		if !subnet.IsValid() {
			return false
		}
		if !subnet.Addr().Is4() {
			continue
		}
		if found || subnet.Bits() != serviceSubnetBits || subnet.Addr().IsUnspecified() || subnet.Masked() != subnet {
			return false
		}
		found = true
	}
	return found
}

// sandboxProbeHostConfig is the sandbox cgroup profile of the capability
// probe and of the pool's path probe; each sets its network and cgroup
// parent and may add mounts or a smaller /tmp. Explicit -1 overrides any
// Docker daemon default PID cap.
func sandboxProbeHostConfig(network containertypes.NetworkMode, cgroupParent string) *containertypes.HostConfig {
	pids := int64(-1)
	init := true
	return &containertypes.HostConfig{Init: &init, NetworkMode: network, ReadonlyRootfs: true, CapDrop: []string{"ALL"}, CapAdd: []string{"SETUID", "SETGID"},
		CgroupnsMode: containertypes.CgroupnsModePrivate, SecurityOpt: []string{"no-new-privileges:true", "writable-cgroups:true"},
		Resources: containertypes.Resources{PidsLimit: &pids, CgroupParent: cgroupParent}, Tmpfs: map[string]string{"/tmp": "rw,noexec,nosuid,size=256m"}}
}

func (r *Runtime) cleanupCapabilityProbe(ctx context.Context, name string, labels map[string]string) error {
	engine := r.engine.(serviceEngine)
	inspected, err := r.engine.ContainerInspect(ctx, name, client.ContainerInspectOptions{})
	if err == nil {
		if inspected.Container.Config == nil || !sameProbeLabels(inspected.Container.Config.Labels, labels) {
			return appRuntime.ErrSandboxIdentityMismatch
		}
		_, err = r.engine.ContainerRemove(ctx, name, client.ContainerRemoveOptions{Force: true})
		if err != nil && !errdefs.IsNotFound(err) {
			return err
		}
	} else if !errdefs.IsNotFound(err) {
		return err
	}
	volume, err := engine.VolumeInspect(ctx, name, client.VolumeInspectOptions{})
	if err == nil {
		if !sameProbeLabels(volume.Volume.Labels, labels) {
			return appRuntime.ErrSandboxIdentityMismatch
		}
		_, err = engine.VolumeRemove(ctx, name, client.VolumeRemoveOptions{})
		if err != nil && !errdefs.IsNotFound(err) {
			return err
		}
	} else if !errdefs.IsNotFound(err) {
		return err
	}
	return cleanupCapabilityProbeNetwork(ctx, engine, name, labels)
}

func cleanupCapabilityProbeNetwork(ctx context.Context, engine serviceEngine, name string, labels map[string]string) error {
	network, err := engine.NetworkInspect(ctx, name, client.NetworkInspectOptions{})
	if err == nil {
		if network.Network.Name != name || !sameProbeLabels(network.Network.Labels, labels) {
			return appRuntime.ErrSandboxIdentityMismatch
		}
		_, err = engine.NetworkRemove(ctx, name, client.NetworkRemoveOptions{})
		if err != nil && !errdefs.IsNotFound(err) {
			return err
		}
	} else if !errdefs.IsNotFound(err) {
		return err
	}
	return nil
}
func sameProbeLabels(got, want map[string]string) bool {
	for _, key := range []string{managedLabel, installationLabel, roleLabel, sessionLabel, operationLabel, specFingerprintLabel} {
		if got[key] != want[key] {
			return false
		}
	}
	return true
}
func (r *Runtime) recoverCapabilityProbes(ctx context.Context) error {
	// Network carries the original attempt even when the process stopped before
	// volume/container creation. Enumerate only our installation's probe labels.
	lister, ok := r.engine.(interface {
		NetworkList(context.Context, client.NetworkListOptions) (client.NetworkListResult, error)
	})
	if !ok {
		return nil
	}
	listed, err := lister.NetworkList(ctx, client.NetworkListOptions{})
	if err != nil {
		return err
	}
	for _, network := range listed.Items {
		labels := network.Labels
		if labels[installationLabel] != r.installationID || labels[roleLabel] != capabilityRole || labels[managedLabel] != "true" {
			continue
		}
		expected := r.resourceIdentityLabels(labels[sessionLabel], capabilityRole, labels[operationLabel], labels[specFingerprintLabel])
		if network.Name != "pandbox-"+r.installationID+"-probe-"+labels[operationLabel] || !sameProbeLabels(labels, expected) {
			return appRuntime.ErrSandboxIdentityMismatch
		}
		if err := r.cleanupCapabilityProbe(ctx, network.Name, expected); err != nil {
			return err
		}
	}
	return nil
}
