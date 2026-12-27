package docker

import (
	"context"

	appRuntime "github.com/koltsovdev/pandbox/internal/runtime"
)

// The shared sandbox pool on the systemd driver: the installer creates the
// installation's slice and mounts it read-only. The Manager only reads it.

// checkPoolSlice confirms the host configuration on every admission.
// Never replace a recorded parent with another driver.
func (r *Runtime) checkPoolSlice(ctx context.Context, budget appRuntime.ResourcePoolBudget) {
	p := r.resourcePool
	record := appRuntime.ResourcePoolRecord{Revision: 1, SystemdSlice: appRuntime.PoolSliceName(r.installationID)}
	path, err := record.CgroupParent()
	if err != nil || (p.record != (appRuntime.ResourcePoolRecord{}) && p.record != record) {
		p.set(appRuntime.ResourcePoolBlocked, "parent_record_invalid", nil)
		return
	}
	applied, err := appRuntime.ReadPoolSlice(p.slice, budget)
	if err != nil {
		p.set(appRuntime.ResourcePoolBlocked, sliceFailureReason(err), nil)
		return
	}
	if !r.legacyClosed(ctx, path) || !r.verifyPoolPath(ctx, path, path, "") {
		return
	}
	if p.record.Revision == 0 {
		if matched, err := p.repository.SaveResourcePoolCAS(ctx, 0, record); err != nil || !matched {
			p.set(appRuntime.ResourcePoolBlocked, "parent_record_conflict", nil)
			return
		}
		p.record = record
	}
	budget.Budget = applied
	budget.Reserved.NanoCPUs = budget.Capacity.NanoCPUs - applied.NanoCPUs
	budget.Reserved.MemoryBytes = budget.Capacity.MemoryBytes - applied.MemoryBytes
	p.applied = applied
	p.activateSlice(budget)
}

// sliceFailureReason names why the mounted slice was not confirmed.
func sliceFailureReason(err error) string {
	if appRuntime.ProvisioningReason(err) == appRuntime.CgroupKillMissing {
		return appRuntime.CgroupKillMissing
	}
	return "slice_unverified"
}
