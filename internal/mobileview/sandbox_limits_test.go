package mobileview

import (
	"testing"

	appRuntime "github.com/koltsovdev/pandbox/internal/runtime"
)

func TestSandboxLimitsNameNoContainer(t *testing.T) {
	amount := &appRuntime.ResourceAmount{NanoCPUs: 2, MemoryBytes: 3}
	state := appRuntime.WorkspaceLimitsState{Settings: appRuntime.WorkspaceLimitSettings{Revision: 2, CPUPercent: 80, MemoryGB: 4},
		Apply: &appRuntime.WorkspaceLimitApplication{Issues: []appRuntime.WorkspaceLimitIssue{{ContainerID: "SECRET"}}},
		Pool: &appRuntime.ResourcePoolView{Outcome: appRuntime.ResourcePoolCloseSandboxes, Sandbox: amount, Usage: amount, Containers: &appRuntime.ResourcePoolCounts{Sandboxes: 1},
			ResourcePoolStatus: appRuntime.ResourcePoolStatus{State: appRuntime.ResourcePoolBlocked, Reason: "sandboxes_outside_pool", ContainerID: "SECRET", CPUUpdatePending: true,
				Budget: &appRuntime.ResourcePoolBudget{Budget: *amount, CPUSet: "SECRET", HostPhysicalCPUs: 8}, Applied: amount, Affected: []string{"s1", "tool-preparation", "s2"}}}}
	const a, zero = `{"nano_cpus":2,"memory_bytes":3}`, `{"nano_cpus":0,"memory_bytes":0}`
	wantJSON(t, "blocked pool", FromSandboxLimits(state), `{"settings":{"revision":2,"cpu_percent":80,"memory_gb":4},"capacity":null,"pool":{"state":"blocked","outcome":"close_sandboxes",`+
		`"reason":"sandboxes_outside_pool","cpu_update_pending":true,"budget":{"capacity":`+zero+`,"reserved":`+zero+`,"budget":`+a+`,"host_physical_cpus":8},"applied":`+a+`,"sandbox":`+a+`,"usage":`+a+`,`+
		`"affected":["s1","s2"],"preparation_running":true,"containers":{"sandboxes":1,"services":0,"preparation":0,"outside":0}}}`)

	state.Pool.Affected = []string{appRuntime.PoolToolPreparation}
	if pool := FromSandboxLimits(state).Pool; pool.Affected != nil || !pool.PreparationRunning {
		t.Fatalf("only tool preparation: %+v", pool)
	}
	wantJSON(t, "no pool", FromSandboxLimits(appRuntime.WorkspaceLimitsState{}), `{"settings":{"revision":0},"capacity":null}`)
}
