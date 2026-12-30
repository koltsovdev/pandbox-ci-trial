package mobileview

import (
	"time"

	"github.com/koltsovdev/pandbox/internal/resources"
	"github.com/koltsovdev/pandbox/internal/session"
)

// SandboxResources contains one sandbox's readings, never the host totals
// or the inventory that accompanies them in Statistics.
type SandboxResources struct {
	From    time.Time      `json:"from"`
	To      time.Time      `json:"to"`
	Compute SandboxCompute `json:"compute"`
	Disk    SandboxDisk    `json:"disk"`
}

type SandboxCompute struct {
	State         string         `json:"state"`
	CapturedAt    *time.Time     `json:"captured_at,omitempty"`
	UptimeSeconds *int64         `json:"uptime_seconds,omitempty"`
	VCPU          *float64       `json:"vcpu,omitempty"`
	MemoryBytes   *uint64        `json:"memory_bytes,omitempty"`
	CPUPartial    bool           `json:"cpu_partial,omitempty"`
	MemoryPartial bool           `json:"memory_partial,omitempty"`
	StepSeconds   int64          `json:"step_seconds"`
	Points        []ComputePoint `json:"points"`
}

type ComputePoint struct {
	At          time.Time `json:"at"`
	VCPU        float64   `json:"vcpu"`
	MemoryBytes uint64    `json:"memory_bytes"`
	BreakBefore bool      `json:"break_before,omitempty"`
}

type SandboxDisk struct {
	State       string      `json:"state"`
	CapturedAt  *time.Time  `json:"captured_at,omitempty"`
	Bytes       *int64      `json:"bytes,omitempty"`
	Partial     bool        `json:"partial,omitempty"`
	StepSeconds int64       `json:"step_seconds"`
	Points      []DiskPoint `json:"points"`
}

type DiskPoint struct {
	At    time.Time `json:"at"`
	Bytes *int64    `json:"bytes,omitempty"`
}

func FromStatistics(record session.Record, stats resources.Statistics) SandboxResources {
	compute, disk := stats.Compute, stats.SandboxDisk
	view := SandboxResources{From: stats.From, To: stats.To,
		Compute: SandboxCompute{State: compute.State, StepSeconds: compute.StepSeconds, Points: []ComputePoint{}},
		Disk:    SandboxDisk{State: disk.State, StepSeconds: disk.StepSeconds, Points: []DiskPoint{}},
	}
	// A collector restart can fall on an unusable sample. Keep the break
	// until the next plotted point, except after a clean handover.
	var previous resources.ComputePoint
	gap := false
	for _, p := range compute.Points {
		if previous.ManagerGeneration != 0 && p.ManagerGeneration != 0 && previous.ManagerGeneration != p.ManagerGeneration &&
			(!previous.CollectorShutdown || p.ManagerGeneration != previous.ManagerGeneration+1) {
			gap = true
		}
		previous = p
		if p.SandboxUnusable || p.SandboxVCPU == nil || p.SandboxMemory == nil {
			continue
		}
		view.Compute.Points = append(view.Compute.Points, ComputePoint{At: p.At, VCPU: *p.SandboxVCPU, MemoryBytes: *p.SandboxMemory, BreakBefore: gap})
		gap = false
	}
	for _, p := range disk.Points {
		point := DiskPoint{At: p.At}
		if p.Sandbox != nil {
			point.Bytes = p.Sandbox.Bytes
		}
		view.Disk.Points = append(view.Disk.Points, point)
	}
	if !record.RuntimeReachable || (record.Status != session.StateReady && record.Status != session.StateRunning) {
		view.Compute.State, view.Disk.State = "unavailable", "unavailable"
		return view
	}
	for _, row := range stats.Sandboxes {
		if row.ID != record.ID {
			continue
		}
		if c := row.Compute; c != nil {
			if stats.CurrentCompute != nil {
				view.Compute.CapturedAt = &stats.CurrentCompute.At
			}
			view.Compute.UptimeSeconds = &c.UptimeSeconds
			view.Compute.VCPU, view.Compute.MemoryBytes = c.VCPU, c.MemoryBytes
			view.Compute.CPUPartial, view.Compute.MemoryPartial = partial(c.CPUCoverage), partial(c.MemoryCoverage)
		}
		if d := row.Disk; d != nil {
			view.Disk.CapturedAt = disk.LastGoodAt
			view.Disk.Bytes, view.Disk.Partial = d.Bytes, d.UnknownObjects > 0
		}
		break
	}
	return view
}

func partial(c *resources.MetricCoverage) bool { return c != nil && c.Known < c.Expected }
