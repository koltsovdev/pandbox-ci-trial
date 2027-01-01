package mobileview

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/koltsovdev/pandbox/internal/resources"
)

func wantJSON(t *testing.T, what string, value any, want string) {
	t.Helper()
	if got := encoded(t, value); got != want {
		t.Errorf("%s:\n got %s\nwant %s", what, got, want)
	}
}

// A graph keeps every point and every value. Its coverage is there only when
// something was not measured.
func TestGraphsCarryOnlyPartialCoverage(t *testing.T) {
	at := time.Date(2027, 1, 1, 10, 0, 0, 0, time.UTC)
	cpu, memory, age := 12.5, uint64(300), int64(7)
	coverage := func(known int) *resources.MetricCoverage {
		return &resources.MetricCoverage{Known: known, Expected: 40, AgeSeconds: &age, OldestObservedAt: at, LatestObservedAt: at}
	}
	point := func(minute, known int) resources.ComputePoint {
		p := resources.ComputePoint{At: at.Add(time.Duration(minute) * time.Minute), CPUPercent: &cpu, CPUs: 8, MemoryBytes: &memory, MemoryTotal: 1000, InventoryAt: at}
		if known > 0 {
			p.SandboxVCPU, p.SandboxMemory = &cpu, &memory
			p.CPUCoverage, p.MemoryCoverage, p.SandboxCPUCoverage, p.SandboxRAMCoverage = coverage(known), coverage(known), coverage(known), coverage(known)
		}
		return p
	}
	legacy, full, partly, low := point(0, 0), point(1, 40), point(2, 39), point(3, 1)
	low.Unusable, low.SandboxUnusable = true, true
	stats := resources.Statistics{From: at, To: at, CurrentCompute: &full,
		Compute: resources.HistorySeries[resources.ComputePoint]{StreamState: resources.StreamState{State: "live", LastGoodAt: &at}, CadenceSeconds: 60, StepSeconds: 61,
			Points: []resources.ComputePoint{legacy, full, partly, low}},
		Sandboxes: []resources.SandboxReading{
			{ID: "whole", Compute: &resources.SandboxCompute{VCPU: &cpu, MemoryBytes: &memory, UptimeSeconds: 5, CPUCoverage: coverage(40), MemoryCoverage: coverage(39)}},
			{ID: "low", Compute: &resources.SandboxCompute{VCPU: &cpu, MemoryBytes: &memory, CPUCoverage: coverage(1)}},
			{ID: "unread", Compute: &resources.SandboxCompute{VCPU: &cpu}},
			{ID: "stopped"},
		}}
	before := encoded(t, stats)
	view := FromGraphs(stats)

	const values = `"cpu_percent":12.5,"cpus":8,"memory_bytes":300,"memory_total_bytes":1000`
	const sandbox = `,"sandbox_vcpu":12.5,"sandbox_memory_bytes":300`
	cut := func(known string) string {
		c := `{"known":` + known + `,"expected":40}`
		return `,"cpu_coverage":` + c + `,"memory_coverage":` + c + `,"sandbox_cpu_coverage":` + c + `,"sandbox_memory_coverage":` + c
	}
	wantJSON(t, "graph", view.Compute, `{"state":"live","last_good_at":"2027-01-01T10:00:00Z","cadence_seconds":60,"step_seconds":61,"points":[`+
		`{"captured_at":"2027-01-01T10:00:00Z",`+values+`},`+
		`{"captured_at":"2027-01-01T10:01:00Z",`+values+sandbox+`},`+
		`{"captured_at":"2027-01-01T10:02:00Z",`+values+sandbox+cut("39")+`},`+
		`{"captured_at":"2027-01-01T10:03:00Z",`+values+sandbox+cut("1")+`,"unusable":true,"sandbox_unusable":true}]}`)

	whole := func(known string) string {
		return `{"known":` + known + `,"expected":40,"age_seconds":7,"oldest_observed_at":"2027-01-01T10:00:00Z","latest_observed_at":"2027-01-01T10:00:00Z"}`
	}
	w := whole("40")
	wantJSON(t, "latest point", view.CurrentCompute, `{"captured_at":"2027-01-01T10:01:00Z",`+values+sandbox+
		`,"cpu_coverage":`+w+`,"memory_coverage":`+w+`,"sandbox_cpu_coverage":`+w+`,"sandbox_memory_coverage":`+w+`}`)
	wantJSON(t, "sandboxes", view.Sandboxes, `[{"id":"whole","compute":{"vcpu":12.5,"memory_bytes":300,"uptime_seconds":5,"cpu_coverage":`+w+`,"memory_coverage":`+whole("39")+`}},`+
		`{"id":"low","compute":{"vcpu":12.5,"memory_bytes":300,"uptime_seconds":0,"cpu_coverage":`+whole("1")+`,"unusable":true}},`+
		`{"id":"unread","compute":{"vcpu":12.5,"memory_bytes":null,"uptime_seconds":0,"unusable":true}},{"id":"stopped"}]`)
	wantJSON(t, "the browser's answer changed", stats, before)
}

// The mark stays on the first point after a restart, drawn or not.
func TestGraphsBreakAfterARestart(t *testing.T) {
	type sample struct {
		generation         uint64
		shutdown, unusable bool
	}
	var points []resources.ComputePoint
	for _, s := range []sample{{generation: 1}, {generation: 1}, {generation: 2, unusable: true}, {generation: 2, shutdown: true}, {generation: 3, shutdown: true}, {generation: 5}, {}, {generation: 6}} {
		points = append(points, resources.ComputePoint{ManagerGeneration: s.generation, CollectorShutdown: s.shutdown, Unusable: s.unusable})
	}
	view := FromGraphs(resources.Statistics{Compute: resources.HistorySeries[resources.ComputePoint]{Points: points}})
	var breaks []int
	for i, p := range view.Compute.Points {
		if p.BreakBefore {
			breaks = append(breaks, i)
		}
	}
	// 2 is a restart, 4 a clean handover, 5 skips a generation; 6 is a point
	// without a generation, which says nothing.
	wantJSON(t, "breaks", breaks, `[2,5]`)
	if data := encoded(t, view); strings.Contains(data, "generation") || strings.Contains(data, "shutdown") || strings.Contains(data, "inventory") {
		t.Fatal(data)
	}
}

func TestReadings(t *testing.T) {
	at := time.Date(2027, 1, 1, 10, 0, 0, 0, time.UTC)
	wantJSON(t, "nothing measured", FromReadings(resources.Readings{Filesystem: resources.StreamState{State: "unavailable"}, SandboxDisk: resources.StreamState{State: "unavailable"}}, nil, 0),
		`{"compute":null,"filesystem":{"state":"unavailable"},"sandbox_disk":{"state":"unavailable"},"sandboxes":[],"limits":null,"storage_revision":0}`)
	bytes := int64(42)
	view := FromReadings(resources.Readings{Compute: &resources.ComputePoint{At: at, CPUs: 8, ManagerGeneration: 3, Unusable: true},
		Filesystem: resources.StreamState{State: "live", LastGoodAt: &at}, Disk: &resources.FilesystemUsage{UsedBytes: 60, TotalBytes: 100, AvailableBytes: 30},
		SandboxDisk: resources.StreamState{State: "stale", LastGoodAt: &at},
		Sandboxes:   []resources.SandboxReading{{ID: "s", Disk: &resources.AttributedUsage{Bytes: &bytes, UnknownObjects: 1}}}}, &SandboxLimits{}, 4)
	wantJSON(t, "readings", view, `{"compute":{"captured_at":"2027-01-01T10:00:00Z","cpu_percent":null,"cpus":8,"memory_bytes":null,"memory_total_bytes":0,"unusable":true},`+
		`"filesystem":{"state":"live","last_good_at":"2027-01-01T10:00:00Z","used_bytes":60,"total_bytes":100},"sandbox_disk":{"state":"stale","last_good_at":"2027-01-01T10:00:00Z"},`+
		`"sandboxes":[{"id":"s","disk":{"bytes":42,"unknown_objects":1}}],"limits":{"settings":{"revision":0},"capacity":null},"storage_revision":4}`)
	if !json.Valid([]byte(encoded(t, view))) {
		t.Fatal("invalid JSON")
	}
}
