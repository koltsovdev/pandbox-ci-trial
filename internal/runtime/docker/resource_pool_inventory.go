package docker

import (
	"context"
	"errors"
	"slices"
	"strings"

	"github.com/containerd/errdefs"
	containertypes "github.com/moby/moby/api/types/container"
	"github.com/moby/moby/client"

	"github.com/koltsovdev/pandbox/internal/artifact"
	appRuntime "github.com/koltsovdev/pandbox/internal/runtime"
)

// The pool's inventory: which containers are its parent and participants,
// where each of this installation's participants runs, and the sandboxes
// from before the pool.

// ownPoolParent checks ownership and the isolation the pool relies on. A
// container found only by name, after a lost reply or a restored database,
// must also be exactly the command and trusted image this Manager creates:
// nothing else is adopted to hold the sandboxes.
func (r *Runtime) ownPoolParent(inspected client.ContainerInspectResult, byName bool) bool {
	config, host := inspected.Container.Config, inspected.Container.HostConfig
	if config == nil || host == nil || !r.poolParentContainer(config.Labels) || host.CgroupParent != appRuntime.ResourcePoolCgroupRoot ||
		host.CgroupnsMode != containertypes.CgroupnsModePrivate || host.Init == nil || *host.Init || host.Privileged ||
		!host.ReadonlyRootfs || host.NetworkMode != "none" || !hasString(host.CapDrop, "ALL") || len(host.CapAdd) > 0 ||
		!hasString(host.SecurityOpt, "writable-cgroups:true") || !hasString(host.SecurityOpt, "no-new-privileges:true") ||
		(host.RestartPolicy.Name != containertypes.RestartPolicyDisabled && host.RestartPolicy.Name != "") {
		return false
	}
	return !byName || (inspected.Container.Image == r.resourcePool.image && config.User == "root" && len(inspected.Container.Mounts) == 0 && len(host.Binds) == 0 && len(host.Mounts) == 0 &&
		slices.Equal(config.Entrypoint, []string{"/bin/sh"}) && slices.Equal(config.Cmd, []string{"-ec", poolParentScript}))
}

func (r *Runtime) poolParentContainer(labels map[string]string) bool {
	return labels[managedLabel] == "true" && labels[installationLabel] == r.installationID && labels[roleLabel] == appRuntime.ResourcePoolParentRole
}

// poolParticipant reports whether a container runs a user workload of this
// installation: workspaces, their services, tool installers and the tool
// worker's preparation units. Login and Codex owner containers and one-off
// system helpers stay outside the pool. Releases from 26 November to
// 5 December 2026 labelled their environment confirmation workspaces
// io.pandbox.environment-confirmation with their own tight limits; later
// releases no longer set it. Such leftovers stay outside, and do not keep
// the pool closed as sandboxes from before it.
func (r *Runtime) poolParticipant(labels map[string]string) bool {
	if labels[managedLabel] != "true" || labels[installationLabel] != r.installationID || labels[environmentConfirmationLabel] == "true" {
		return false
	}
	switch labels[roleLabel] {
	case workspaceRole, serviceRole:
		return true
	case toolInstallerRole:
		return !strings.HasPrefix(labels[sessionLabel], authCleanupSessionPrefix)
	}
	return labels[artifact.ToolUnitAttemptLabel] != ""
}

type poolMember struct {
	name    string
	parent  string
	running bool
	unit    bool // a tool preparation unit: only a running one matters
}

type poolMembers []poolMember

// poolMembersOrBlock lists this installation's participants in every state
// with their cgroup parent; an unconfirmed inventory blocks the pool.
func (r *Runtime) poolMembersOrBlock(ctx context.Context) (poolMembers, bool) {
	filters := client.Filters{}.Add("label", managedLabel+"=true").Add("label", installationLabel+"="+r.installationID)
	listed, err := r.engine.ContainerList(ctx, client.ContainerListOptions{All: true, Filters: filters})
	var members poolMembers
	for _, item := range listed.Items {
		if err != nil || !r.poolParticipant(item.Labels) {
			continue
		}
		inspected, inspectErr := r.engine.ContainerInspect(ctx, item.ID, client.ContainerInspectOptions{})
		if errdefs.IsNotFound(inspectErr) {
			continue
		}
		if inspectErr != nil || inspected.Container.HostConfig == nil || inspected.Container.State == nil {
			err = errors.New("pool member is unconfirmed")
			continue
		}
		name, unit := item.Labels[sessionLabel], item.Labels[artifact.ToolUnitAttemptLabel] != ""
		if unit {
			name = toolPreparation
		}
		members = append(members, poolMember{name: name, parent: inspected.Container.HostConfig.CgroupParent, running: inspected.Container.State.Running, unit: unit})
	}
	if err != nil {
		r.resourcePool.set(appRuntime.ResourcePoolBlocked, "inventory_unconfirmed", nil)
		return nil, false
	}
	return members, true
}

func (m poolMembers) sessions(match func(poolMember) bool) []string {
	var names []string
	for _, member := range m {
		if match(member) && !slices.Contains(names, member.name) {
			names = append(names, member.name)
		}
	}
	return names
}

// runningBelow names the sessions with a running participant below path; ok
// is false when the inventory is unconfirmed, which blocks the pool.
func (r *Runtime) runningBelow(ctx context.Context, path string) ([]string, bool) {
	members, ok := r.poolMembersOrBlock(ctx)
	if !ok {
		return nil, false
	}
	return members.sessions(func(m poolMember) bool { return m.parent == path && m.running }), true
}

// legacyClosed reports that no sandbox from before the pool remains outside
// it. It runs before the readback and the probe, so a request that waits for
// such sandboxes repeats neither.
func (r *Runtime) legacyClosed(ctx context.Context, path string) bool {
	p := r.resourcePool
	if !p.legacy {
		return true
	}
	members, ok := r.poolMembersOrBlock(ctx)
	if !ok {
		return false
	}
	if outside := members.sessions(func(m poolMember) bool { return m.parent != path && (m.running || !m.unit) }); len(outside) > 0 {
		p.set(appRuntime.ResourcePoolBlocked, "sandboxes_outside_pool", outside)
		return false
	}
	p.legacy = false
	return true
}
