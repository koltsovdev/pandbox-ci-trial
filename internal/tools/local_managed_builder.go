package tools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"golang.org/x/sys/unix"
)

const (
	managedBuildkitImage  = "moby/buildkit@sha256:de10faf919fc71ba4eb1dd7bd6449566d012b0c9436b1c61bfee21d621b009aa"
	managedBuildkitMemory = 2 << 30
	managedBuildkitPeriod = 100000
	managedBuildkitQuota  = 100000
	managedBuildkitConfig = `[worker.oci]
  enabled = true
  max-parallelism = 1
  gc = true
  reservedSpace = "1GB"
  maxUsedSpace = "8GB"
  minFreeSpace = "4GB"

[worker.containerd]
  enabled = false
`
	// Buildx connects to an existing container without consulting the image
	// option. An invalid image reference makes its implicit Create path fail
	// before any Engine pull or container creation. Pandbox creates the node.
	managedBootstrapImage    = "pandbox-buildkit:managed/by/pandbox"
	managedBuilderOwnerLabel = "io.pandbox.buildkit.owner"
	managedBuilderOwnerEnv   = "PANDBOX_BUILDKIT_OWNER"
	managedBuilderPolicyEnv  = "PANDBOX_BUILDKIT_POLICY"
	managedLockPoll          = 50 * time.Millisecond

	managedDrainPoll   = 250 * time.Millisecond
	managedDrainBudget = 18 * time.Second
)

var errManagedBuilderUnavailable = errors.New("managed BuildKit container is unavailable")

type managedBuilder struct {
	owner, name, node, container, volume, lock, policy, spool string
	resourceLabels                                            map[string]string
}

func (b BuildxBuilder) managedBuilder() (managedBuilder, error) {
	root := os.Getenv("BUILDX_CONFIG")
	if b.BuilderOwner == "" || b.EngineID == "" || !filepath.IsAbs(root) {
		return managedBuilder{}, errors.New("installation, Engine and private Buildx state are required")
	}
	owner := sha256Hex([]byte(b.BuilderOwner + "\x00" + b.EngineID))
	name := "pandbox-preparation-" + owner[:24]
	node := name + "0"
	container := "buildx_buildkit_" + node
	policy := fmt.Sprintf("%s\n%d\n%d\n%d\nbridge\n%s", managedBuildkitImage, managedBuildkitMemory, managedBuildkitPeriod, managedBuildkitQuota, managedBuildkitConfig)
	return managedBuilder{owner: owner, name: name, node: node, container: container, volume: container + "_state",
		lock: filepath.Join(root, name+".lock"), policy: sha256Hex([]byte(policy)),
		spool: filepath.Join(os.TempDir(), name+"-inputs"), resourceLabels: b.ImageLabels}, nil
}

func (b BuildxBuilder) buildxCLI() string { return first(b.DockerBinary, "docker") }

func (m managedBuilder) acquire(ctx context.Context, mode int) (func(), error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	file, err := os.OpenFile(m.lock, os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return nil, err
	}
	ticker := time.NewTicker(managedLockPoll)
	defer ticker.Stop()
	for {
		err = unix.Flock(int(file.Fd()), mode|unix.LOCK_NB)
		if err == nil {
			return func() { _ = file.Close() }, nil
		}
		if !errors.Is(err, unix.EWOULDBLOCK) {
			_ = file.Close()
			return nil, err
		}
		select {
		case <-ctx.Done():
			_ = file.Close()
			return nil, ctx.Err()
		case <-ticker.C:
		}
	}
}

type managedBuilderContainer struct {
	ID, Name       string
	endpoint       string
	inspectStarted time.Time
	Config         struct {
		Image  string
		Env    []string
		Labels map[string]string
	}
	State struct {
		Running, Restarting, Dead bool
		StartedAt                 string
	}
	HostConfig struct {
		NetworkMode, CgroupnsMode               string
		Memory, MemorySwap, CpuPeriod, CpuQuota int64
		PortBindings                            map[string]json.RawMessage
	}
	Mounts []struct {
		Type, Name, Destination string
		RW                      bool
	}
}

func (c *managedBuilderContainer) usesState(m managedBuilder) bool {
	return len(c.Mounts) == 1 && c.Mounts[0].Type == "volume" && c.Mounts[0].Name == m.volume && c.Mounts[0].Destination == "/var/lib/buildkit" && c.Mounts[0].RW
}

func (c *managedBuilderContainer) environment(key string) string {
	var value string
	seen := false
	for _, entry := range c.Config.Env {
		if name, candidate, found := strings.Cut(entry, "="); found && name == key {
			if seen {
				return ""
			}
			value, seen = candidate, true
		}
	}
	return value
}

func (b BuildxBuilder) inspectManagedContainer(ctx context.Context, m managedBuilder) (*managedBuilderContainer, error) {
	return b.inspectManagedContainerBy(ctx, m, m.container)
}

func (b BuildxBuilder) inspectManagedContainerBy(ctx context.Context, m managedBuilder, selector string) (*managedBuilderContainer, error) {
	started := time.Now()
	out, err := runOwnedInspection(ctx, exec.Command(b.buildxCLI(), "container", "inspect", "--format", "{{json .}}", selector))
	if err != nil {
		message := strings.ToLower(strings.TrimSpace(string(out)))
		if strings.HasSuffix(message, "no such container: "+selector) || strings.HasSuffix(message, "no such object: "+selector) {
			return nil, nil
		}
		return nil, errors.New("managed BuildKit container identity is unavailable")
	}
	var container managedBuilderContainer
	if json.Unmarshal(out, &container) != nil || len(container.ID) != 64 || !localInputIdentity.MatchString("sha256:"+container.ID) ||
		selector != m.container && container.ID != selector ||
		container.Name != "/"+m.container || container.environment(managedBuilderOwnerEnv) != m.owner || container.Config.Labels[managedBuilderOwnerLabel] != m.owner || !container.usesState(m) ||
		container.State.Dead || container.State.Restarting {
		return nil, errors.New("managed BuildKit container ownership or state cannot be confirmed")
	}
	for key, value := range m.resourceLabels {
		if container.Config.Labels[key] != value {
			return nil, errors.New("managed BuildKit container belongs to another workload")
		}
	}
	container.inspectStarted = started
	return &container, nil
}

func (b BuildxBuilder) verifyManagedVolume(ctx context.Context, m managedBuilder) error {
	data, err := runOwnedInspection(ctx, exec.Command(b.buildxCLI(), "volume", "inspect", "--format", "{{json .}}", m.volume))
	var volume struct {
		Name, Driver    string
		Labels, Options map[string]string
	}
	if err != nil || json.Unmarshal(data, &volume) != nil || volume.Name != m.volume || volume.Driver != "local" || len(volume.Options) != 0 || volume.Labels[managedBuilderOwnerLabel] != m.owner {
		return errors.New("managed BuildKit cache volume ownership cannot be confirmed")
	}
	for key, value := range m.resourceLabels {
		if volume.Labels[key] != value {
			return errors.New("managed BuildKit state belongs to another workload")
		}
	}
	return nil
}

func (b BuildxBuilder) verifyManagedContainer(ctx context.Context, m managedBuilder, container *managedBuilderContainer, swap bool) error {
	if container == nil || !container.State.Running {
		return errManagedBuilderUnavailable
	}
	if err := validateManagedContainerPolicy(m, container, swap); err != nil {
		return err
	}
	out, err := runOwnedInspection(ctx, exec.Command(b.buildxCLI(), "exec", container.ID, "cat", "/etc/buildkit/buildkitd.toml"))
	if err != nil || !managedBuildkitConfigMatches(string(out)) {
		return errors.New("managed BuildKit OCI worker configuration cannot be confirmed")
	}
	return nil
}

func validateManagedContainerPolicy(m managedBuilder, container *managedBuilderContainer, swap bool) error {
	if container.environment(managedBuilderPolicyEnv) != m.policy || container.Config.Image != managedBuildkitImage ||
		container.HostConfig.NetworkMode != "bridge" || container.HostConfig.CgroupnsMode != "private" || len(container.HostConfig.PortBindings) != 0 ||
		container.HostConfig.Memory != managedBuildkitMemory || (swap && container.HostConfig.MemorySwap != managedBuildkitMemory) ||
		container.HostConfig.CpuPeriod != managedBuildkitPeriod || container.HostConfig.CpuQuota != managedBuildkitQuota {
		return errors.New("managed BuildKit policy or resource controls differ from this release")
	}
	return nil
}

func managedBuildkitConfigMatches(config string) bool {
	// Buildx's TOML writer can emit an empty parent table and reorder keys.
	normalize := func(config string) []string {
		var lines []string
		section := ""
		for _, line := range strings.Split(config, "\n") {
			line = strings.TrimSpace(line)
			if line == "" {
				continue
			}
			if strings.HasPrefix(line, "[") {
				section = line
				if line != "[worker]" {
					lines = append(lines, line)
				}
				continue
			}
			lines = append(lines, section+" "+line)
		}
		sort.Strings(lines)
		return lines
	}
	return strings.Join(normalize(config), "\n") == strings.Join(normalize(managedBuildkitConfig), "\n")
}

func (m managedBuilder) driverOptions() map[string]string {
	return map[string]string{
		"image": managedBootstrapImage, "network": "bridge", "restart-policy": "no",
		"cpu-period": strconv.Itoa(managedBuildkitPeriod), "cpu-quota": strconv.Itoa(managedBuildkitQuota),
		"memory": strconv.Itoa(managedBuildkitMemory), "memory-swap": strconv.Itoa(managedBuildkitMemory),
		"env." + managedBuilderOwnerEnv: m.owner, "env." + managedBuilderPolicyEnv: m.policy,
	}
}

func (b BuildxBuilder) verifyManagedDefinition(ctx context.Context, m managedBuilder, endpoint, contextName string, currentPolicy bool) (bool, error) {
	meta, found, err := b.ownedBuilderMetadata(ctx, m.name)
	if err != nil || !found {
		return found, err
	}
	if meta.Driver != "docker-container" || len(meta.Nodes) != 1 || meta.Nodes[0].Name != m.node ||
		(meta.Nodes[0].Endpoint != endpoint && (contextName == "" || contextName != meta.Nodes[0].Endpoint)) {
		return false, errors.New("managed Buildx definition targets another driver, node or Engine endpoint")
	}
	if currentPolicy && !maps.Equal(meta.Nodes[0].DriverOpts, m.driverOptions()) {
		return false, errors.New("managed Buildx definition does not carry this release's resource controls")
	}
	return true, nil
}

func (b BuildxBuilder) waitManagedDrain(ctx context.Context, name string) error {
	for {
		running, err := b.managedSolveRunning(ctx, name)
		if ctx.Err() != nil {
			return fmt.Errorf("previous managed BuildKit policy did not drain: %w", ctx.Err())
		}
		if err != nil {
			return errors.New("cannot confirm drain of the previous managed BuildKit policy")
		}
		if !running {
			return nil
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("previous managed BuildKit policy did not drain: %w", ctx.Err())
		case <-time.After(managedDrainPoll):
		}
	}
}

func (b BuildxBuilder) managedSolveRunning(ctx context.Context, name string) (bool, error) {
	out, err := runOwnedInspection(ctx, exec.Command(b.buildxCLI(), "buildx", "history", "ls", "--builder", name, "--filter", "status=running", "--format", "{{.Ref}}"))
	return len(strings.TrimSpace(string(out))) != 0, err
}

func (b BuildxBuilder) managedContainer(ctx context.Context) (managedBuilder, *managedBuilderContainer, localEngineDetails, error) {
	m, err := b.managedBuilder()
	if err != nil {
		return m, nil, localEngineDetails{}, err
	}
	engine, err := b.inspectLocalEngine(ctx)
	if err != nil {
		return m, nil, engine, err
	}
	container, err := b.inspectManagedContainer(ctx, m)
	return m, container, engine, err
}

func (b BuildxBuilder) verifyRunningManagedBuilder(ctx context.Context, m managedBuilder, container *managedBuilderContainer, swap bool) error {
	endpoint, name, err := b.localDockerEndpoint(ctx)
	if err != nil {
		return err
	}
	if found, err := b.verifyManagedDefinition(ctx, m, endpoint, name, true); err != nil || !found {
		return errors.New("verified managed Buildx definition is unavailable")
	}
	if err := b.verifyManagedVolume(ctx, m); err != nil {
		return err
	}
	container.endpoint = endpoint
	return b.verifyManagedContainer(ctx, m, container, swap)
}
