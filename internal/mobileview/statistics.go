package mobileview

import (
	"time"

	"github.com/koltsovdev/pandbox/internal/resources"
)

// Statistics are the graphs and the latest readings of the Resources page.
// A point carries BreakBefore instead of the Manager's own counters.
type Statistics struct {
	From           time.Time                                    `json:"from"`
	To             time.Time                                    `json:"to"`
	Compute        resources.HistorySeries[StatisticsPoint]     `json:"compute"`
	Filesystem     resources.HistorySeries[resources.DiskPoint] `json:"filesystem"`
	SandboxDisk    resources.HistorySeries[resources.DiskPoint] `json:"sandbox_disk"`
	CurrentCompute *StatisticsPoint                             `json:"current_compute,omitempty"`
	CurrentDisk    *resources.FilesystemUsage                   `json:"current_disk,omitempty"`
	Sandboxes      []SandboxReading                             `json:"sandboxes"`
	SharedDisk     resources.AttributedUsage                    `json:"shared_disk"`
	UnknownDisk    int                                          `json:"unknown_disk_objects"`
}

type StatisticsPoint struct {
	At                 time.Time                 `json:"captured_at"`
	BreakBefore        bool                      `json:"break_before,omitempty"`
	CPUPercent         *float64                  `json:"cpu_percent"`
	CPUs               int                       `json:"cpus"`
	MemoryBytes        *uint64                   `json:"memory_bytes"`
	MemoryTotal        int64                     `json:"memory_total_bytes"`
	SandboxVCPU        *float64                  `json:"sandbox_vcpu,omitempty"`
	SandboxMemory      *uint64                   `json:"sandbox_memory_bytes,omitempty"`
	CPUCoverage        *resources.MetricCoverage `json:"cpu_coverage,omitempty"`
	MemoryCoverage     *resources.MetricCoverage `json:"memory_coverage,omitempty"`
	SandboxCPUCoverage *resources.MetricCoverage `json:"sandbox_cpu_coverage,omitempty"`
	SandboxRAMCoverage *resources.MetricCoverage `json:"sandbox_memory_coverage,omitempty"`
	Unusable           bool                      `json:"unusable,omitempty"`
	SandboxUnusable    bool                      `json:"sandbox_unusable,omitempty"`
}

// SandboxReading is the latest reading of one sandbox.
type SandboxReading struct {
	ID      string                     `json:"id"`
	Compute *SandboxReadingCompute     `json:"compute,omitempty"`
	Disk    *resources.AttributedUsage `json:"disk,omitempty"`
}

type SandboxReadingCompute struct {
	VCPU           *float64                  `json:"vcpu"`
	MemoryBytes    *uint64                   `json:"memory_bytes"`
	UptimeSeconds  int64                     `json:"uptime_seconds"`
	CPUCoverage    *resources.MetricCoverage `json:"cpu_coverage,omitempty"`
	MemoryCoverage *resources.MetricCoverage `json:"memory_coverage,omitempty"`
	Unusable       bool                      `json:"unusable,omitempty"`
}

// FromGraphs keeps every point. Only the coverage of a graph's point is cut:
// the latest readings keep it whole.
func FromGraphs(stats resources.Statistics) Statistics {
	compute := stats.Compute
	view := Statistics{
		From: stats.From, To: stats.To,
		Compute: resources.HistorySeries[StatisticsPoint]{StreamState: compute.StreamState, CadenceSeconds: compute.CadenceSeconds,
			StepSeconds: compute.StepSeconds, Points: make([]StatisticsPoint, 0, len(compute.Points))},
		Filesystem: stats.Filesystem, SandboxDisk: stats.SandboxDisk, CurrentCompute: latestPoint(stats.CurrentCompute),
		CurrentDisk: stats.CurrentDisk, Sandboxes: fromSandboxReadings(stats.Sandboxes), SharedDisk: stats.SharedDisk, UnknownDisk: stats.UnknownDisk,
	}
	var previous resources.ComputePoint
	for _, p := range compute.Points {
		point := statisticsPoint(p)
		point.BreakBefore = p.RestartedAfter(previous)
		point.CPUCoverage, point.MemoryCoverage = partialCoverage(p.CPUCoverage), partialCoverage(p.MemoryCoverage)
		point.SandboxCPUCoverage, point.SandboxRAMCoverage = partialCoverage(p.SandboxCPUCoverage), partialCoverage(p.SandboxRAMCoverage)
		view.Compute.Points = append(view.Compute.Points, point)
		previous = p
	}
	return view
}

func statisticsPoint(p resources.ComputePoint) StatisticsPoint {
	return StatisticsPoint{At: p.At, CPUPercent: p.CPUPercent, CPUs: p.CPUs, MemoryBytes: p.MemoryBytes, MemoryTotal: p.MemoryTotal,
		SandboxVCPU: p.SandboxVCPU, SandboxMemory: p.SandboxMemory, CPUCoverage: p.CPUCoverage, MemoryCoverage: p.MemoryCoverage,
		SandboxCPUCoverage: p.SandboxCPUCoverage, SandboxRAMCoverage: p.SandboxRAMCoverage, Unusable: p.Unusable, SandboxUnusable: p.SandboxUnusable}
}

// partialCoverage leaves only what a graph shows: how many containers of a
// partly measured point were measured. It is more than half of a long graph.
func partialCoverage(c *resources.MetricCoverage) *resources.MetricCoverage {
	if !partial(c) {
		return nil
	}
	return &resources.MetricCoverage{Known: c.Known, Expected: c.Expected}
}

func latestPoint(p *resources.ComputePoint) *StatisticsPoint {
	if p == nil {
		return nil
	}
	point := statisticsPoint(*p)
	return &point
}

func fromSandboxReadings(readings []resources.SandboxReading) []SandboxReading {
	rows := make([]SandboxReading, 0, len(readings))
	for _, reading := range readings {
		row := SandboxReading{ID: reading.ID, Disk: reading.Disk}
		if c := reading.Compute; c != nil {
			row.Compute = &SandboxReadingCompute{VCPU: c.VCPU, MemoryBytes: c.MemoryBytes, UptimeSeconds: c.UptimeSeconds,
				CPUCoverage: c.CPUCoverage, MemoryCoverage: c.MemoryCoverage, Unusable: !c.Usable()}
		}
		rows = append(rows, row)
	}
	return rows
}
