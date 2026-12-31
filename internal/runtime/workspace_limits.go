package runtime

import (
	"context"
	"errors"
	"math"
	"time"
)

const BytesPerGB int64 = 1 << 30

var (
	ErrInvalidWorkspaceLimits   = errors.New("invalid sandbox limits")
	ErrWorkspaceLimitConflict   = errors.New("sandbox limits revision conflict")
	ErrWorkspaceCapacityUnknown = errors.New("engine capacity is unknown")
	ErrWorkspaceLimitsUnset     = errors.New("sandbox limits have not been saved")
	// The shared pool sets the limits of new workspaces. Saved limits stay
	// unchanged for a release without the pool and for Engines that cannot
	// hold one; they are neither saved nor reapplied while the pool exists.
	ErrWorkspaceLimitsAutomatic = errors.New("sandbox limits are set by the shared pool")
)

type EngineCapacity struct {
	CPUs        int       `json:"cpus"`
	MemoryBytes int64     `json:"memory_bytes"`
	ObservedAt  time.Time `json:"observed_at"`
}

// Revision zero is the pre-save default. CPUPercent is relative to current
// Engine capacity whenever these settings are applied.
type WorkspaceLimitSettings struct {
	Revision   int64 `json:"revision" bson:"revision"`
	CPUPercent int   `json:"cpu_percent,omitempty" bson:"cpu_percent"`
	MemoryGB   int64 `json:"memory_gb,omitempty" bson:"memory_gb"`
}

func NewWorkspaceLimitSettings(expected int64, cpuPercent int, memoryGB int64, capacity *EngineCapacity) (WorkspaceLimitSettings, error) {
	if expected < 0 || expected == math.MaxInt64 || memoryGB < 1 {
		return WorkspaceLimitSettings{}, ErrInvalidWorkspaceLimits
	}
	settings := WorkspaceLimitSettings{Revision: expected + 1, CPUPercent: cpuPercent, MemoryGB: memoryGB}
	if _, err := settings.NanoCPUs(capacity); err != nil {
		return WorkspaceLimitSettings{}, err
	}
	if capacity.MemoryBytes < 1 {
		return WorkspaceLimitSettings{}, ErrWorkspaceCapacityUnknown
	}
	if memoryGB > capacity.MemoryBytes/BytesPerGB {
		return WorkspaceLimitSettings{}, ErrInvalidWorkspaceLimits
	}
	return settings, nil
}

func (s WorkspaceLimitSettings) NanoCPUs(capacity *EngineCapacity) (int64, error) {
	if s.CPUPercent < 10 || s.CPUPercent > 100 || s.CPUPercent%10 != 0 {
		return 0, ErrInvalidWorkspaceLimits
	}
	if capacity == nil || capacity.CPUs < 1 || int64(capacity.CPUs) > math.MaxInt64/1_000_000_000 {
		return 0, ErrWorkspaceCapacityUnknown
	}
	return int64(capacity.CPUs) * int64(s.CPUPercent) * 10_000_000, nil
}

type WorkspaceLimitsRepository interface {
	LoadWorkspaceLimits(context.Context) (WorkspaceLimitSettings, error)
	SaveWorkspaceLimitsCAS(context.Context, int64, WorkspaceLimitSettings) (bool, error)
}

type WorkspaceLimitsState struct {
	Settings WorkspaceLimitSettings     `json:"settings"`
	Capacity *EngineCapacity            `json:"capacity"`
	Apply    *WorkspaceLimitApplication `json:"apply,omitempty"`
	Pool     *ResourcePoolView          `json:"pool,omitempty"`
}

type WorkspaceLimitApplication struct {
	Total       *int                  `json:"total"`
	Applied     int                   `json:"applied"`
	Failed      int                   `json:"failed"`
	Unconfirmed int                   `json:"unconfirmed"`
	Code        string                `json:"code,omitempty"`
	Issues      []WorkspaceLimitIssue `json:"issues,omitempty"`
}

type WorkspaceLimitIssue struct {
	ContainerID string `json:"container_id"`
	Code        string `json:"code"`
}
