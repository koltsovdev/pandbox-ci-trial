package runtime

import (
	"context"
	"errors"
	"fmt"
	"math"
)

// The shared resource pool bounds the sum of all sandbox workloads of one
// installation: workspaces, their services and tool preparation. The kernel
// enforces the sum through one parent cgroup; per-sandbox limits stay a
// second barrier and active sandboxes share the free capacity inside it.

const nanoCPUsPerCPU int64 = 1_000_000_000

var (
	// ErrResourcePoolInsufficient means the Engine has too little capacity
	// left after the reserve for even the minimum sandbox profile.
	ErrResourcePoolInsufficient = errors.New("engine capacity is too small for the sandbox pool")
)

// The reserve is kept outside the pool for the Manager, the main Mongo, the
// Docker proxy, the Engine itself and the tightly limited system containers
// (Codex owner, update confirmation, one-off helpers). For each resource the larger of the
// minimum and the share of capacity is reserved, but never more than half of
// it, so a 1-CPU or small-memory Engine keeps a working pool. These are
// release values to be tuned with V1 measurements.
const (
	poolReserveMinNanoCPUs    = nanoCPUsPerCPU
	poolReserveCPUPercent     = 25
	poolReserveMinMemoryBytes = 2 * BytesPerGB
	poolReserveMemoryPercent  = 20
	poolReserveMaxPercent     = 50
)

// The smallest pool that still runs one sandbox.
const (
	ResourcePoolMinNanoCPUs    int64 = nanoCPUsPerCPU / 4
	ResourcePoolMinMemoryBytes int64 = BytesPerGB
)

// ResourceAmount is CPU and memory.
type ResourceAmount struct {
	NanoCPUs    int64 `json:"nano_cpus"`
	MemoryBytes int64 `json:"memory_bytes"`
}

// ResourcePoolBudget is the automatic budget and how it was derived: what
// Docker has, what is kept outside the pool and the pool itself.
type ResourcePoolBudget struct {
	Capacity ResourceAmount `json:"capacity"`
	Reserved ResourceAmount `json:"reserved"`
	Budget   ResourceAmount `json:"budget"`
	// The parent enforces placement. Clients see its capacity in Budget.
	CPUSet           string `json:"-"`
	HostPhysicalCPUs int    `json:"host_physical_cpus,omitempty"`
}

// ResourcePoolShortage names the resource that does not fit the minimum
// sandbox profile, with the amount available and the amount needed.
type ResourcePoolShortage struct {
	Resource  string
	Available int64
	Required  int64
}

func (s *ResourcePoolShortage) Error() string {
	return fmt.Sprintf("%s: %d available after the reserve, %d required", s.Resource, s.Available, s.Required)
}

func (s *ResourcePoolShortage) Unwrap() error { return ErrResourcePoolInsufficient }

// NewResourcePoolBudget is, separately for CPU and memory, the capacity left
// after the reserve. It depends on Engine capacity only, so short-lived
// containers never shrink a live pool. The budget only ever covers Docker: it
// does not limit macOS, the hypervisor, disk or containers of other software.
func NewResourcePoolBudget(capacity *EngineCapacity) (ResourcePoolBudget, error) {
	if capacity == nil || capacity.CPUs < 1 || int64(capacity.CPUs) > math.MaxInt64/nanoCPUsPerCPU || capacity.MemoryBytes < 1 {
		return ResourcePoolBudget{}, ErrWorkspaceCapacityUnknown
	}
	budget := ResourcePoolBudget{Capacity: ResourceAmount{NanoCPUs: int64(capacity.CPUs) * nanoCPUsPerCPU, MemoryBytes: capacity.MemoryBytes}}
	budget.Reserved.NanoCPUs = cpuReserve(budget.Capacity.NanoCPUs)
	budget.Reserved.MemoryBytes = reserved(budget.Capacity.MemoryBytes, poolReserveMinMemoryBytes, poolReserveMemoryPercent)
	// Docker CPU quotas are whole microseconds per 100 ms period and memory
	// limits are read back in pages; keep both on that grid, rounding down
	// to whole MiB, so the kernel values match the request exactly. The
	// minimum checks below keep a small budget from becoming zero.
	budget.Budget.NanoCPUs = budget.Capacity.NanoCPUs - budget.Reserved.NanoCPUs
	budget.Budget.NanoCPUs -= budget.Budget.NanoCPUs % (nanoCPUsPerCPU / 100_000)
	budget.Budget.MemoryBytes = mebibytes(budget.Capacity.MemoryBytes - budget.Reserved.MemoryBytes)
	if budget.Budget.NanoCPUs < ResourcePoolMinNanoCPUs {
		return budget, &ResourcePoolShortage{Resource: "cpu", Available: max(budget.Budget.NanoCPUs, 0), Required: ResourcePoolMinNanoCPUs}
	}
	if budget.Budget.MemoryBytes < ResourcePoolMinMemoryBytes {
		return budget, &ResourcePoolShortage{Resource: "memory", Available: max(budget.Budget.MemoryBytes, 0), Required: ResourcePoolMinMemoryBytes}
	}
	return budget, nil
}

func cpuReserve(total int64) int64 {
	return reserved(total, poolReserveMinNanoCPUs, poolReserveCPUPercent)
}

func reserved(total, minimum, percent int64) int64 {
	return min(max(minimum, share(total, percent)), share(total, poolReserveMaxPercent))
}

func share(total, percent int64) int64 {
	if percent <= 0 {
		return 0
	}
	return total/100*percent + total%100*percent/100
}

// The limits of every new workspace in the pool: all workspaces share CPU
// up to the parent quota, and each gets half the pool memory. Limits saved
// before the pool do not change them; they apply only without a pool.
func DefaultWorkspaceResources(budget ResourcePoolBudget) ResourceAmount {
	return ResourceAmount{NanoCPUs: budget.Budget.NanoCPUs, MemoryBytes: mebibytes(budget.Budget.MemoryBytes / 2)}
}

func mebibytes(value int64) int64 { return value - value%(1<<20) }

// ResourcePoolRecord is the installation's pool parent. Its presence means
// the installation runs in pool mode: sandboxes created under the pool only
// start under the same confirmed parent. Revision zero is "never created".
type ResourcePoolRecord struct {
	Revision     int64  `json:"revision" bson:"revision"`
	ContainerID  string `json:"container_id,omitempty" bson:"container_id,omitempty"`
	SystemdSlice string `json:"systemd_slice,omitempty" bson:"systemd_slice,omitempty"`
}

// CgroupParent is either a systemd slice name or the path of the parent
// container below Docker's default /docker on cgroupfs.
func (r ResourcePoolRecord) CgroupParent() (string, error) {
	if r.SystemdSlice != "" {
		if r.ContainerID != "" || !poolSliceName.MatchString(r.SystemdSlice) {
			return "", errors.New("invalid systemd pool record")
		}
		return r.SystemdSlice, nil
	}
	if !fullContainerID(r.ContainerID) {
		return "", errors.New("pool parent container ID is invalid")
	}
	return ResourcePoolCgroupRoot + "/" + r.ContainerID, nil
}

// The pool parent's contract, shared by the Manager that runs it and the
// tool worker that places preparation units below it: its role label and the
// cgroupfs parent it runs under. Participants run below
// ResourcePoolRecord.CgroupParent.
const (
	ResourcePoolParentRole = "pool-parent"
	ResourcePoolCgroupRoot = "/docker"
)

// NanoCPUsPerPercent converts a percentage of one CPU to NanoCPUs.
const NanoCPUsPerPercent = 10_000_000

func fullContainerID(id string) bool {
	if len(id) != 64 {
		return false
	}
	for _, c := range id {
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

type ResourcePoolRepository interface {
	LoadResourcePool(context.Context) (ResourcePoolRecord, error)
	SaveResourcePoolCAS(context.Context, int64, ResourcePoolRecord) (bool, error)
}

// ErrResourcePoolBlocked refuses a start or create of a pool participant
// while the pool waits for the owner to close the sandboxes it lists: final
// for automatic recovery. Other refusals of an unconfirmed pool are
// temporary. Running sandboxes are not touched.
var ErrResourcePoolBlocked = errors.New("sandbox pool is not ready")

type ResourcePoolState string

const (
	// No shared limit on this Engine (driver, cgroup version or capacity);
	// sandboxes run as before with their own limits.
	ResourcePoolUnavailable ResourcePoolState = "unavailable"
	// The parent is confirmed; participants are created and started under it.
	ResourcePoolActive ResourcePoolState = "active"
	// Pool mode is on but the parent is not confirmed: no new starts.
	ResourcePoolBlocked ResourcePoolState = "blocked"
)

// ResourcePoolStatus is what the owner sees. Applied holds the limits read
// back from the kernel; Affected lists sandboxes that keep the pool blocked.
type ResourcePoolStatus struct {
	CPUUpdatePending bool                `json:"cpu_update_pending,omitempty"`
	State            ResourcePoolState   `json:"state"`
	Reason           string              `json:"reason,omitempty"`
	ContainerID      string              `json:"container_id,omitempty"`
	Budget           *ResourcePoolBudget `json:"budget,omitempty"`
	Applied          *ResourceAmount     `json:"applied,omitempty"`
	Affected         []string            `json:"affected,omitempty"`
}

// PoolToolPreparation stands in ResourcePoolStatus.Affected for the
// containers of tool preparation, which belong to no sandbox.
const PoolToolPreparation = "tool-preparation"

// ErrSandboxOutsidePool is final for a sandbox created before the pool, or
// under another parent: it is not started outside the pool, only closed.
var ErrSandboxOutsidePool = errors.New("sandbox was created outside the resource pool")

// ResourcePoolOutcome is the owner-facing summary of a pool status.
type ResourcePoolOutcome string

const (
	// The shared limit is confirmed and holds every new sandbox.
	ResourcePoolProtected ResourcePoolOutcome = "protected"
	// This Engine has no shared limit; sandboxes keep their own limits.
	ResourcePoolNoSharedLimit ResourcePoolOutcome = "unavailable"
	// New starts wait until the listed sandboxes are closed normally.
	ResourcePoolCloseSandboxes ResourcePoolOutcome = "close_sandboxes"
	// The limit is not confirmed yet; new starts wait and are retried.
	ResourcePoolNotConfirmed ResourcePoolOutcome = "not_confirmed"
)

func (s ResourcePoolStatus) Outcome() ResourcePoolOutcome {
	switch {
	case s.State == ResourcePoolActive:
		return ResourcePoolProtected
	case s.State == ResourcePoolUnavailable:
		return ResourcePoolNoSharedLimit
	case len(s.Affected) > 0:
		return ResourcePoolCloseSandboxes
	}
	return ResourcePoolNotConfirmed
}

// ResourcePoolCounts are running containers of the installation by place.
type ResourcePoolCounts struct {
	Sandboxes   int `json:"sandboxes"`
	Services    int `json:"services"`
	Preparation int `json:"preparation"`
	Outside     int `json:"outside"`
}

// ResourcePoolView is the pool as the owner sees it with the sandbox limits:
// the status, the per-sandbox limits in effect under the pool, the pool's
// current use and where running containers are.
type ResourcePoolView struct {
	ResourcePoolStatus
	Outcome    ResourcePoolOutcome `json:"outcome"`
	Sandbox    *ResourceAmount     `json:"sandbox,omitempty"`
	Usage      *ResourceAmount     `json:"usage,omitempty"`
	Containers *ResourcePoolCounts `json:"containers,omitempty"`
}
