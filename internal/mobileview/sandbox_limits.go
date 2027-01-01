package mobileview

import (
	"slices"

	appRuntime "github.com/koltsovdev/pandbox/internal/runtime"
)

// SandboxLimits are the limits of sandboxes, without container IDs. A device
// only reads them, so there is no result of applying them.
type SandboxLimits struct {
	Settings appRuntime.WorkspaceLimitSettings `json:"settings"`
	Capacity *appRuntime.EngineCapacity        `json:"capacity"`
	Pool     *SandboxPool                      `json:"pool,omitempty"`
}

// SandboxPool is the shared limit. Affected holds sandbox IDs alone;
// PreparationRunning says that tool preparation also keeps it waiting.
type SandboxPool struct {
	State              appRuntime.ResourcePoolState   `json:"state"`
	Outcome            appRuntime.ResourcePoolOutcome `json:"outcome"`
	Reason             string                         `json:"reason,omitempty"`
	CPUUpdatePending   bool                           `json:"cpu_update_pending,omitempty"`
	Budget             *appRuntime.ResourcePoolBudget `json:"budget,omitempty"`
	Applied            *appRuntime.ResourceAmount     `json:"applied,omitempty"`
	Sandbox            *appRuntime.ResourceAmount     `json:"sandbox,omitempty"`
	Usage              *appRuntime.ResourceAmount     `json:"usage,omitempty"`
	Affected           []string                       `json:"affected,omitempty"`
	PreparationRunning bool                           `json:"preparation_running,omitempty"`
	Containers         *appRuntime.ResourcePoolCounts `json:"containers,omitempty"`
}

func FromSandboxLimits(state appRuntime.WorkspaceLimitsState) SandboxLimits {
	view := SandboxLimits{Settings: state.Settings, Capacity: state.Capacity}
	pool := state.Pool
	if pool == nil {
		return view
	}
	view.Pool = &SandboxPool{State: pool.State, Outcome: pool.Outcome, Reason: pool.Reason, CPUUpdatePending: pool.CPUUpdatePending,
		Budget: pool.Budget, Applied: pool.Applied, Sandbox: pool.Sandbox, Usage: pool.Usage, Containers: pool.Containers,
		PreparationRunning: slices.Contains(pool.Affected, appRuntime.PoolToolPreparation)}
	for _, id := range pool.Affected {
		if id != appRuntime.PoolToolPreparation {
			view.Pool.Affected = append(view.Pool.Affected, id)
		}
	}
	return view
}
