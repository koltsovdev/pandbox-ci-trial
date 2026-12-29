package docker

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"strings"
	"time"

	"github.com/containerd/errdefs"
	containertypes "github.com/moby/moby/api/types/container"
	"github.com/moby/moby/client"

	appRuntime "github.com/koltsovdev/pandbox/internal/runtime"
)

const (
	poolProbeRole     = "pool-probe"
	poolReadAttempts  = 10
	poolReadPause     = 300 * time.Millisecond
	poolCgroupProbe   = "/opt/pandbox/runtime/bin/pandbox-cgroup-probe"
	poolAffinityProbe = "grep '^Cpus_allowed_list:' /proc/1/status"
	// The path probe outlives its checks, and its removal has its own budget.
	poolProbeLifetime = "30"
	poolProbeCleanup  = 10 * time.Second
	// The probe only runs a short shell check, so its /tmp stays small.
	poolProbeTmpfs = "rw,noexec,nosuid,size=16m"
)

// verifyPoolRun reads the parent's limits back and proves the participants'
// path once per run of the parent; a failed probe is repeated on a request
// after the pause.
func (r *Runtime) verifyPoolRun(ctx context.Context, path, started string, budget appRuntime.ResourcePoolBudget) bool {
	p := r.resourcePool
	if started != "" && started == p.verified {
		return true
	}
	if err := r.readPoolLimits(ctx, budget); err != nil {
		p.set(appRuntime.ResourcePoolBlocked, "parent_unverified", nil)
		return false
	}
	// Shown only once the path is proved too: set publishes it when active.
	p.applied = budget.Budget
	return r.verifyPoolPath(ctx, path, started, budget.CPUSet)
}

func (r *Runtime) verifyPoolPath(ctx context.Context, path, started, cpuSet string) bool {
	p := r.resourcePool
	if started != "" && started == p.verified {
		return true
	}
	if time.Since(p.probedAt) < poolRetryAfter {
		p.set(appRuntime.ResourcePoolBlocked, "participant_path_unconfirmed", nil)
		return false
	}
	if err := r.confirmPoolPath(ctx, path, cpuSet); err != nil {
		p.probedAt = time.Now()
		p.set(appRuntime.ResourcePoolBlocked, "participant_path_unconfirmed", nil)
		return false
	}
	p.verified, p.returnedAt, p.probedAt = started, time.Time{}, time.Time{}
	return true
}

// readPoolLimits reads the parent's own cgroup through exec, waiting briefly
// for its init to delegate the controllers after a start.
func (r *Runtime) readPoolLimits(ctx context.Context, budget appRuntime.ResourcePoolBudget) error {
	var err error
	for attempt := 0; attempt < poolReadAttempts; attempt++ {
		if attempt > 0 {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(poolReadPause):
			}
		}
		var output string
		if output, err = r.poolExec(ctx, budget.ReadScript()); err == nil {
			if err = budget.VerifyLimits(output); err == nil {
				return nil
			}
		}
	}
	return err
}

// confirmPoolMember reads, from the parent, that the container's group sits
// directly below it and holds processes: the participant really is in the
// pool, not only labelled for it.
func (r *Runtime) confirmPoolMember(ctx context.Context, id string) error {
	return r.confirmPoolMemberIn(ctx, r.resourcePool.record.ContainerID, id)
}

func (r *Runtime) confirmPoolMemberIn(ctx context.Context, parent, id string) error {
	if _, err := (appRuntime.ResourcePoolRecord{ContainerID: id}).CgroupParent(); err != nil {
		return errors.New("pool member ID is invalid")
	}
	if slice := r.resourcePool.slice; slice != nil {
		data, err := fs.ReadFile(slice, "docker-"+id+".scope/cgroup.events")
		if err != nil || !strings.Contains("\n"+string(data)+"\n", "\npopulated 1\n") {
			return errors.New("sandbox slice has no Docker scope for the container")
		}
		return nil
	}
	output, err := r.execIn(ctx, parent, "grep -x 'populated 1' /sys/fs/cgroup/"+id+"/cgroup.events")
	if err != nil || strings.TrimSpace(output) != "populated 1" {
		return errors.Join(errors.New("container is not running in the sandbox pool"), err)
	}
	return nil
}

// confirmPoolPath proves the path participants take: a short-lived
// container with a sandbox's cgroup profile is created below the parent,
// read back from the parent as its member, and runs the cgroup delegation
// probe there. It is removed afterwards; a leftover is removed next time.
func (r *Runtime) confirmPoolPath(ctx context.Context, path, cpuSet string) error {
	if err := r.checkMutation(ctx); err != nil {
		return err
	}
	id, err := r.createPoolProbe(ctx, path)
	if err != nil {
		return err
	}
	defer func() {
		removeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), poolProbeCleanup)
		defer cancel()
		_ = r.removePoolProbe(removeCtx, id)
	}()
	if _, err = r.engine.ContainerStart(ctx, id, client.ContainerStartOptions{}); err != nil {
		return err
	}
	if err = r.confirmPoolMember(ctx, id); err != nil {
		return err
	}
	if cpuSet != "" {
		// Check the task as well as the parent's cgroup. A reported
		// placement must reach the process running in the child.
		if err := r.confirmPoolAffinity(ctx, id, cpuSet); err != nil {
			return err
		}
	}
	_, err = r.execIn(ctx, id, poolCgroupProbe)
	return err
}

func (r *Runtime) confirmPoolAffinity(ctx context.Context, id, cpuSet string) error {
	out, err := r.execIn(ctx, id, poolAffinityProbe)
	fields := strings.Fields(out)
	if err != nil || len(fields) != 2 || fields[0] != "Cpus_allowed_list:" || fields[1] != cpuSet {
		return errors.Join(errors.New("sandbox CPU placement is unconfirmed"), err)
	}
	return nil
}

// createPoolProbe replaces a leftover path probe with a new one below path.
func (r *Runtime) createPoolProbe(ctx context.Context, path string) (string, error) {
	name := r.poolParentName() + "-probe"
	labels := map[string]string{managedLabel: "true", installationLabel: r.installationID, roleLabel: poolProbeRole}
	r.decorateResourceLabels(labels)
	if err := r.removePoolProbe(ctx, name); err != nil {
		return "", err
	}
	host := sandboxProbeHostConfig("none", path)
	host.Tmpfs = map[string]string{"/tmp": poolProbeTmpfs}
	created, err := r.engine.ContainerCreate(ctx, client.ContainerCreateOptions{Name: name,
		Config:     &containertypes.Config{Image: r.resourcePool.image, User: "root", Entrypoint: []string{"/bin/sh"}, Cmd: []string{"-c", "sleep " + poolProbeLifetime}, Labels: labels},
		HostConfig: host})
	return created.ID, err
}

// removePoolProbe removes this installation's path probe, if present.
func (r *Runtime) removePoolProbe(ctx context.Context, ref string) error {
	inspected, err := r.engine.ContainerInspect(ctx, ref, client.ContainerInspectOptions{})
	if errdefs.IsNotFound(err) {
		return nil
	}
	if err != nil {
		return err
	}
	if config := inspected.Container.Config; config == nil || config.Labels[managedLabel] != "true" ||
		config.Labels[installationLabel] != r.installationID || config.Labels[roleLabel] != poolProbeRole {
		return errors.New("the pool probe name belongs to another container")
	}
	if _, err = r.engine.ContainerRemove(ctx, inspected.Container.ID, client.ContainerRemoveOptions{Force: true}); errdefs.IsNotFound(err) {
		return nil
	}
	return err
}

func (r *Runtime) poolExec(ctx context.Context, script string) (string, error) {
	return r.execIn(ctx, r.resourcePool.record.ContainerID, script)
}

func (r *Runtime) execIn(ctx context.Context, id, script string) (string, error) {
	execution, err := r.engine.ExecCreate(ctx, id, client.ExecCreateOptions{User: "root", AttachStdout: true, AttachStderr: true, Cmd: []string{"/bin/sh", "-c", script}})
	if err != nil {
		return "", err
	}
	attached, err := r.engine.ExecAttach(ctx, execution.ID, client.ExecAttachOptions{})
	if err != nil {
		return "", err
	}
	output, err := readServiceCheckOutput(ctx, attached)
	if err != nil {
		return "", err
	}
	result, err := r.engine.ExecInspect(ctx, execution.ID, client.ExecInspectOptions{})
	if err == nil && (result.Running || result.ExitCode != 0) {
		err = fmt.Errorf("pool check exited with code %d", result.ExitCode)
	}
	return string(output), err
}
