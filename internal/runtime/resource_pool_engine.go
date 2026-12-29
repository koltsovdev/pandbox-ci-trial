package runtime

import (
	"errors"
	"math"
	"strconv"
	"strings"
)

// ResourcePoolEngine describes the Engine and the optional host observation
// made by the native Mac installer. The VM cannot measure physical cores.
type ResourcePoolEngine struct {
	SliceMounted                bool
	CgroupDriver, CgroupVersion string
	OperatingSystem             string
	MacPhysicalCPUs             string
}

const MacPhysicalCPUsEnv = "PANDBOX_MAC_PHYSICAL_CPUS"

// PlanResourcePool is the one decision the Manager and the tool worker make
// from the Engine: the budget, or the proven reason this Engine cannot hold
// the pool (cgroup v1, another cgroup driver, too little capacity). Only
// such a reason lets an installation without a pool run as before; an
// unknown capacity is an error, never a reason to run unprotected.
func PlanResourcePool(engine ResourcePoolEngine, capacity *EngineCapacity) (ResourcePoolBudget, string, error) {
	if reason := resourcePoolEngineReason(engine.CgroupDriver, engine.CgroupVersion, engine.SliceMounted); reason != "" {
		return ResourcePoolBudget{}, reason, nil
	}
	budget, err := NewResourcePoolBudget(capacity)
	if errors.Is(err, ErrResourcePoolInsufficient) {
		return budget, "capacity_insufficient", nil
	}
	if err == nil && strings.EqualFold(strings.TrimSpace(engine.OperatingSystem), "Docker Desktop") {
		err = budget.placeDesktopCPUs(engine.MacPhysicalCPUs)
	}
	return budget, "", err
}

// A time quota permits bursts on every vCPU. Restrict the entire subtree
// to whole guest CPUs as well. Use the same reserve as on a native Engine,
// calculated on the smaller machine. A cpuset does not pin macOS cores.
func (b *ResourcePoolBudget) placeDesktopCPUs(physical string) error {
	base := b.Capacity.NanoCPUs
	if physical != "" {
		host, err := strconv.Atoi(physical)
		if err != nil || host < 1 || int64(host) > math.MaxInt64/nanoCPUsPerCPU {
			return ErrWorkspaceCapacityUnknown
		}
		b.HostPhysicalCPUs = host
		base = min(base, int64(host)*nanoCPUsPerCPU)
	}
	available := base - cpuReserve(base)
	count := max(int64(1), available/nanoCPUsPerCPU)
	b.CPUSet = "0"
	if count > 1 {
		b.CPUSet = "0-" + strconv.FormatInt(count-1, 10)
	}
	// Keep the fractional quota when only one CPU is available.
	b.Budget.NanoCPUs = min(available, count*nanoCPUsPerCPU)
	b.Reserved.NanoCPUs = b.Capacity.NanoCPUs - b.Budget.NanoCPUs
	return nil
}

// The Docker cgroup drivers that can hold the pool.
const (
	CgroupDriverSystemd  = "systemd"
	CgroupDriverCgroupfs = "cgroupfs"
)

func resourcePoolEngineReason(cgroupDriver, cgroupVersion string, sliceMounted bool) string {
	switch {
	case cgroupVersion != "2":
		return "cgroup_v1"
	case cgroupDriver == CgroupDriverSystemd && sliceMounted:
		return ""
	case cgroupDriver != CgroupDriverCgroupfs:
		return "cgroup_driver_" + strings.ToLower(cgroupDriver)
	}
	return ""
}

// ResourcePoolParent is how this Engine holds the pool.
type ResourcePoolParent int

const (
	// PoolParentNone: the Engine cannot hold the pool, for the reason
	// PlanResourcePool reported. Only an installation without a pool record
	// runs without it.
	PoolParentNone ResourcePoolParent = iota
	// PoolParentSlice: the installer's systemd slice, mounted read-only.
	PoolParentSlice
	// PoolParentContainer: a parent container on the cgroupfs driver.
	PoolParentContainer
	// PoolParentDriverChanged: the record or the mount names a systemd slice
	// while the Engine uses cgroupfs. Never replace one parent with another.
	PoolParentDriverChanged
)

// ChoosePoolParent is the one choice of the parent for the Manager and the
// tool worker, after PlanResourcePool. Each of them still checks the parent
// itself: the slice limits, or the running container and its limits.
func ChoosePoolParent(engine ResourcePoolEngine, record ResourcePoolRecord, unsupported string) ResourcePoolParent {
	switch {
	case unsupported != "":
		return PoolParentNone
	case engine.CgroupDriver == CgroupDriverSystemd:
		return PoolParentSlice
	case record.SystemdSlice != "" || engine.SliceMounted:
		return PoolParentDriverChanged
	}
	return PoolParentContainer
}

// ResourcePoolReadScript prints, inside the parent, its own delegated
// controllers, cpu.max, memory.max and memory.swap.max.
const ResourcePoolReadScript = `cd /sys/fs/cgroup && cat cgroup.subtree_control cpu.max memory.max memory.swap.max`

// ReadScript includes the kernel's effective mask when placement is required.
// Checking Docker's requested mask alone misses an unavailable controller.
func (b ResourcePoolBudget) ReadScript() string {
	if b.CPUSet != "" {
		return ResourcePoolReadScript + " cpuset.cpus.effective"
	}
	return ResourcePoolReadScript
}

// VerifyLimits is shared by Manager and tool preparation. Neither may
// dispatch work under a parent with a missing or different effective mask.
func (b ResourcePoolBudget) VerifyLimits(output string) error {
	if b.CPUSet != "" {
		limits, ok := strings.CutSuffix(strings.TrimSuffix(output, "\n"), "\n"+b.CPUSet)
		if !ok {
			return errors.New("unexpected sandbox pool CPU placement")
		}
		output = limits
	}
	applied, err := ParseResourcePoolLimits(output)
	if err != nil {
		return err
	}
	if applied != b.Budget {
		return errors.New("unexpected sandbox pool limits")
	}
	return nil
}

const poolCPUPeriod = 100_000

// ParseResourcePoolLimits reads the output of ResourcePoolReadScript: cpu,
// memory and pids must be delegated, CPU and memory limited, swap zero.
func ParseResourcePoolLimits(output string) (ResourceAmount, error) {
	lines := strings.Split(strings.TrimSpace(output), "\n")
	if len(lines) != 4 {
		return ResourceAmount{}, errors.New("unexpected pool cgroup output")
	}
	controllers := " " + lines[0] + " "
	cpu := strings.Fields(lines[1])
	if !strings.Contains(controllers, " cpu ") || !strings.Contains(controllers, " memory ") || !strings.Contains(controllers, " pids ") || len(cpu) != 2 {
		return ResourceAmount{}, errors.New("pool cgroup does not delegate cpu, memory and pids")
	}
	quota, quotaErr := strconv.ParseInt(cpu[0], 10, 64)
	memory, memoryErr := strconv.ParseInt(lines[2], 10, 64)
	if cpu[1] != strconv.Itoa(poolCPUPeriod) || quotaErr != nil || memoryErr != nil || quota <= 0 || memory <= 0 || lines[3] != "0" {
		return ResourceAmount{}, errors.New("pool cgroup has no CPU, memory or swap limit")
	}
	return ResourceAmount{NanoCPUs: quota * (nanoCPUsPerCPU / poolCPUPeriod), MemoryBytes: memory}, nil
}

// LogFields reports the requested budget even when verification failed.
// Applied limits are present only after the Manager confirms the parent.
func (s ResourcePoolStatus) LogFields() []any {
	fields := []any{"event", "resource_pool_checked", "state", string(s.State), "reason", s.Reason, "affected", len(s.Affected)}
	if budget := s.Budget; budget != nil {
		fields = append(fields, "engine_cpus", budget.Capacity.NanoCPUs/nanoCPUsPerCPU,
			"pool_requested_nano_cpus", budget.Budget.NanoCPUs, "pool_requested_cpu_set", budget.CPUSet)
		if budget.HostPhysicalCPUs > 0 {
			fields = append(fields, "host_physical_cpus", budget.HostPhysicalCPUs)
		}
		if s.Applied != nil {
			fields = append(fields, "pool_nano_cpus", s.Applied.NanoCPUs, "pool_cpu_set", budget.CPUSet)
		}
	}
	return fields
}
