package runtime

import (
	"errors"
	"testing"
)

const gib = BytesPerGB

func TestResourcePoolBudgetTakesLargerReserveButAtMostHalf(t *testing.T) {
	for _, test := range []struct {
		name     string
		capacity EngineCapacity
		want     ResourceAmount
		reserved ResourceAmount
	}{
		{"small-engine-uses-minimum-reserve", EngineCapacity{CPUs: 3, MemoryBytes: 8 * gib},
			ResourceAmount{NanoCPUs: 2_000_000_000, MemoryBytes: 6 * gib}, ResourceAmount{NanoCPUs: 1_000_000_000, MemoryBytes: 2 * gib}},
		{"large-engine-uses-share", EngineCapacity{CPUs: 20, MemoryBytes: 40 * gib},
			ResourceAmount{NanoCPUs: 15_000_000_000, MemoryBytes: 32 * gib}, ResourceAmount{NanoCPUs: 5_000_000_000, MemoryBytes: 8 * gib}},
		{"two-cpu-engine-keeps-half", EngineCapacity{CPUs: 2, MemoryBytes: 3 * gib},
			ResourceAmount{NanoCPUs: 1_000_000_000, MemoryBytes: 3 * gib / 2}, ResourceAmount{NanoCPUs: 1_000_000_000, MemoryBytes: 3 * gib / 2}},
		{"one-cpu-small-memory-keeps-half", EngineCapacity{CPUs: 1, MemoryBytes: 3 * gib},
			ResourceAmount{NanoCPUs: 500_000_000, MemoryBytes: 3 * gib / 2}, ResourceAmount{NanoCPUs: 500_000_000, MemoryBytes: 3 * gib / 2}},
	} {
		t.Run(test.name, func(t *testing.T) {
			capacity := test.capacity
			budget, err := NewResourcePoolBudget(&capacity)
			if err != nil || budget.Budget != test.want || budget.Reserved != test.reserved {
				t.Fatalf("budget = %+v, err = %v", budget, err)
			}
			if budget.Capacity.NanoCPUs != int64(capacity.CPUs)*1_000_000_000 || budget.Capacity.MemoryBytes != capacity.MemoryBytes {
				t.Fatalf("capacity = %+v", budget.Capacity)
			}
		})
	}
}

func TestResourcePoolBudgetExplainsShortage(t *testing.T) {
	capacity := EngineCapacity{CPUs: 8, MemoryBytes: gib + gib/2}
	budget, err := NewResourcePoolBudget(&capacity)
	var shortage *ResourcePoolShortage
	if !errors.Is(err, ErrResourcePoolInsufficient) || !errors.As(err, &shortage) || shortage.Resource != "memory" || shortage.Available != 768<<20 || shortage.Required != gib {
		t.Fatalf("budget = %+v, err = %v", budget, err)
	}
}

func TestResourcePoolBudgetRejectsUnknownCapacity(t *testing.T) {
	for _, capacity := range []*EngineCapacity{nil, {CPUs: 4}, {MemoryBytes: gib}} {
		if _, err := NewResourcePoolBudget(capacity); !errors.Is(err, ErrWorkspaceCapacityUnknown) {
			t.Fatalf("%+v: %v", capacity, err)
		}
	}
}

func TestResourcePoolMemoryBudgetIsWholeMebibytes(t *testing.T) {
	for _, memory := range []int64{16 * gib, 16*gib - 4096*3, 25*gib + 400<<20 + 777, 3*gib + 1} {
		capacity := EngineCapacity{CPUs: 8, MemoryBytes: memory}
		budget, err := NewResourcePoolBudget(&capacity)
		if err != nil || budget.Budget.MemoryBytes%(1<<20) != 0 {
			t.Fatalf("memory %d: budget %+v, err %v", memory, budget.Budget, err)
		}
		if limit := memory - budget.Reserved.MemoryBytes; budget.Budget.MemoryBytes > limit || limit-budget.Budget.MemoryBytes >= 1<<20 {
			t.Fatalf("budget %d is not the whole MiB below %d", budget.Budget.MemoryBytes, limit)
		}
	}
	capacity := EngineCapacity{CPUs: 8, MemoryBytes: 16 * gib}
	if budget, _ := NewResourcePoolBudget(&capacity); budget.Budget.MemoryBytes != 13107<<20 {
		t.Fatalf("16 GiB budget = %d", budget.Budget.MemoryBytes)
	}
}

// The Manager and the tool worker take the same choice of the parent.
func TestChoosePoolParentForEachEngine(t *testing.T) {
	slice := ResourcePoolRecord{Revision: 1, SystemdSlice: PoolSliceName("0123456789abcdef0123456789abcdef")}
	container := ResourcePoolRecord{Revision: 1, ContainerID: "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"}
	for _, test := range []struct {
		name   string
		engine ResourcePoolEngine
		record ResourcePoolRecord
		want   ResourcePoolParent
	}{
		{"systemd-with-slice", ResourcePoolEngine{CgroupDriver: CgroupDriverSystemd, CgroupVersion: "2", SliceMounted: true}, ResourcePoolRecord{}, PoolParentSlice},
		{"systemd-without-slice", ResourcePoolEngine{CgroupDriver: CgroupDriverSystemd, CgroupVersion: "2"}, ResourcePoolRecord{}, PoolParentNone},
		{"cgroupfs", ResourcePoolEngine{CgroupDriver: CgroupDriverCgroupfs, CgroupVersion: "2"}, container, PoolParentContainer},
		{"cgroupfs-after-slice", ResourcePoolEngine{CgroupDriver: CgroupDriverCgroupfs, CgroupVersion: "2"}, slice, PoolParentDriverChanged},
		{"cgroupfs-with-mounted-slice", ResourcePoolEngine{CgroupDriver: CgroupDriverCgroupfs, CgroupVersion: "2", SliceMounted: true}, ResourcePoolRecord{}, PoolParentDriverChanged},
		{"cgroup-v1", ResourcePoolEngine{CgroupDriver: CgroupDriverCgroupfs, CgroupVersion: "1"}, container, PoolParentNone},
	} {
		t.Run(test.name, func(t *testing.T) {
			_, unsupported, _ := PlanResourcePool(test.engine, &EngineCapacity{CPUs: 8, MemoryBytes: 16 * gib})
			if got := ChoosePoolParent(test.engine, test.record, unsupported); got != test.want {
				t.Fatalf("parent = %d, want %d (unsupported %q)", got, test.want, unsupported)
			}
		})
	}
}

func TestResourcePoolRecordBuildsCgroupParentFromID(t *testing.T) {
	id := "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	if path, err := (ResourcePoolRecord{Revision: 1, ContainerID: id}).CgroupParent(); err != nil || path != "/docker/"+id {
		t.Fatalf("path = %q, err = %v", path, err)
	}
	for _, bad := range []string{"", id[:63], id + "0", "0123456789ABCDEF0123456789abcdef0123456789abcdef0123456789abcdef", "../" + id[3:]} {
		if _, err := (ResourcePoolRecord{Revision: 1, ContainerID: bad}).CgroupParent(); err == nil {
			t.Fatalf("accepted %q", bad)
		}
	}
}

func TestWorkspaceResourcesStayWithinPool(t *testing.T) {
	// 10 vCPU and 25.4 GiB in Docker.
	capacity := EngineCapacity{CPUs: 10, MemoryBytes: 25*gib + 400<<20}
	budget, err := NewResourcePoolBudget(&capacity)
	if err != nil || budget.Budget.NanoCPUs != 7_500_000_000 {
		t.Fatalf("budget = %+v, err = %v", budget, err)
	}
	if room := DefaultWorkspaceResources(budget); room.NanoCPUs != budget.Budget.NanoCPUs || room.MemoryBytes != mebibytes(budget.Budget.MemoryBytes/2) ||
		room.MemoryBytes%(1<<20) != 0 {
		t.Fatalf("default = %+v", room)
	}
}

func TestParseResourcePoolLimits(t *testing.T) {
	got, err := ParseResourcePoolLimits("cpuset cpu io memory pids\n750000 100000\n17179869184\n0\n")
	if err != nil || got != (ResourceAmount{NanoCPUs: 7_500_000_000, MemoryBytes: 16 << 30}) {
		t.Fatalf("got %+v, %v", got, err)
	}
	for _, bad := range []string{
		"cpu memory\n750000 100000\n1\n0\n",
		"cpu memory pids\nmax 100000\n1\n0\n",
		"cpu memory pids\n750000 100000\nmax\n0\n",
		"cpu memory pids\n750000 100000\n1\nmax\n",
		"cpu memory pids\n750000 100000\n",
	} {
		if _, err := ParseResourcePoolLimits(bad); err == nil {
			t.Fatalf("accepted %q", bad)
		}
	}
}

func desktopEngine(host string) ResourcePoolEngine {
	return ResourcePoolEngine{CgroupDriver: "cgroupfs", CgroupVersion: "2", OperatingSystem: "Docker Desktop", MacPhysicalCPUs: host}
}

func TestDesktopPoolBoundsConcurrentCPUs(t *testing.T) {
	for _, tc := range []struct {
		guest int
		host  string
		mask  string
		nano  int64
	}{
		{1, "8", "0", 500_000_000},
		{2, "8", "0", 1_000_000_000},
		{3, "4", "0-1", 2_000_000_000},
		{4, "12", "0-2", 3_000_000_000},
		{7, "8", "0-4", 5_000_000_000},
		{8, "7", "0-4", 5_000_000_000},
		{10, "8", "0-5", 6_000_000_000},
		{10, "16", "0-6", 7_000_000_000},
		{10, "", "0-6", 7_000_000_000},
		{12, "12", "0-8", 9_000_000_000},
	} {
		capacity := &EngineCapacity{CPUs: tc.guest, MemoryBytes: 20 * gib}
		plan, reason, err := PlanResourcePool(desktopEngine(tc.host), capacity)
		if err != nil || reason != "" || plan.CPUSet != tc.mask || plan.Budget.NanoCPUs != tc.nano ||
			plan.Reserved.NanoCPUs != int64(tc.guest)*nanoCPUsPerCPU-tc.nano || plan.Budget.MemoryBytes != 16*gib {
			t.Fatalf("%d vCPUs on %q cores: %+v, %s, %v", tc.guest, tc.host, plan, reason, err)
		}
	}
	for _, invalid := range []string{"0", "-2", "x", "9999999999999999"} {
		if _, reason, err := PlanResourcePool(desktopEngine(invalid), &EngineCapacity{CPUs: 10, MemoryBytes: 20 * gib}); !errors.Is(err, ErrWorkspaceCapacityUnknown) || reason != "" {
			t.Fatalf("invalid host count %q: %s, %v", invalid, reason, err)
		}
	}
}

func TestDesktopPoolRequiresEffectivePlacement(t *testing.T) {
	plan, _, _ := PlanResourcePool(desktopEngine("8"), &EngineCapacity{CPUs: 10, MemoryBytes: 20 * gib})
	const limits = "cpu memory pids\n600000 100000\n17179869184\n0\n"
	if err := plan.VerifyLimits(limits + "0-5\n"); err != nil {
		t.Fatal(err)
	}
	for _, mask := range []string{"", "\n", "0-9\n", "1-6\n", "0-5\n0-5\n"} {
		if err := plan.VerifyLimits(limits + mask); err == nil {
			t.Fatalf("accepted unexpected mask %q", mask)
		}
	}
}

func TestPlanResourcePool(t *testing.T) {
	ample := &EngineCapacity{CPUs: 10, MemoryBytes: 20 << 30}
	for name, test := range map[string]struct {
		driver, version string
		capacity        *EngineCapacity
		unsupported     string
		fails           bool
	}{
		"cgroupfs v2":  {"cgroupfs", "2", ample, "", false},
		"systemd":      {"systemd", "2", ample, "cgroup_driver_systemd", false},
		"cgroup v1":    {"cgroupfs", "1", ample, "cgroup_v1", false},
		"no version":   {"cgroupfs", "", nil, "cgroup_v1", false},
		"small Engine": {"cgroupfs", "2", &EngineCapacity{CPUs: 1, MemoryBytes: 1 << 30}, "capacity_insufficient", false},
		"unknown":      {"cgroupfs", "2", nil, "", true},
	} {
		budget, unsupported, err := PlanResourcePool(ResourcePoolEngine{CgroupDriver: test.driver, CgroupVersion: test.version}, test.capacity)
		if unsupported != test.unsupported || (err != nil) != test.fails || (test.unsupported == "" && !test.fails && budget.Budget.NanoCPUs == 0) {
			t.Fatalf("%s: %+v %q %v", name, budget, unsupported, err)
		}
	}
}
