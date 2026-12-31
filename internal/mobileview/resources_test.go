package mobileview

import (
	"strings"
	"testing"
	"time"

	"github.com/koltsovdev/pandbox/internal/resources"
	"github.com/koltsovdev/pandbox/internal/session"
)

func TestSandboxResourcesKeepOnlyTheSelectedReadingsAndHistory(t *testing.T) {
	now := time.Date(2026, 12, 30, 4, 0, 0, 0, time.UTC)
	old := now.Add(-50 * time.Minute)
	cpu, ram, bytes, other := 0.4, uint64(400), int64(42), int64(998877)
	coverage := &resources.MetricCoverage{Known: 1, Expected: 2}
	point := func(i int, generation uint64) resources.ComputePoint {
		return resources.ComputePoint{At: now.Add(time.Duration(i-5) * time.Minute), ManagerGeneration: generation, SandboxVCPU: &cpu, SandboxMemory: &ram, MemoryTotal: other}
	}
	points := []resources.ComputePoint{point(1, 1), point(2, 2), point(3, 2), point(4, 2), point(5, 3)}
	points[1].SandboxUnusable = true
	points[2].SandboxMemory = nil
	points[3].CollectorShutdown = true
	usage := &resources.AttributedUsage{Bytes: &bytes, UnknownObjects: 1}
	stats := resources.Statistics{From: now.Add(-time.Hour), To: now,
		CurrentCompute: &resources.ComputePoint{At: now, MemoryTotal: other},
		Compute:        resources.HistorySeries[resources.ComputePoint]{StepSeconds: 60, StreamState: resources.StreamState{State: "live", LastGoodAt: &now}, Points: points},
		SandboxDisk:    resources.HistorySeries[resources.DiskPoint]{StepSeconds: 1200, StreamState: resources.StreamState{State: "stale", LastGoodAt: &old}, Points: []resources.DiskPoint{{At: old, Sandbox: usage}, {At: now}}},
		Sandboxes: []resources.SandboxReading{
			{ID: "other", Compute: &resources.SandboxCompute{UptimeSeconds: other}, Disk: &resources.AttributedUsage{Bytes: &other}},
			{ID: "s", Compute: &resources.SandboxCompute{VCPU: &cpu, MemoryBytes: &ram, UptimeSeconds: 0, CPUCoverage: coverage, MemoryCoverage: coverage}, Disk: usage},
		}}
	r := session.Record{ID: "s", Status: session.StateReady, RuntimeReachable: true}
	view := FromStatistics(r, stats)
	c, d := view.Compute, view.Disk
	if c.State != "live" || c.CapturedAt == nil || !c.CapturedAt.Equal(now) || d.State != "stale" || d.CapturedAt == nil || !d.CapturedAt.Equal(old) || strings.Contains(encoded(t, view), "998877") {
		t.Fatal(encoded(t, view))
	}
	if len(c.Points) != 3 || c.Points[0].BreakBefore || !c.Points[1].BreakBefore || c.Points[2].BreakBefore || len(d.Points) != 2 {
		t.Fatal(encoded(t, view))
	}
	for _, tc := range []struct {
		value any
		want  string
	}{
		{view, "compute disk from to"},
		{c, "captured_at cpu_partial memory_bytes memory_partial points state step_seconds uptime_seconds vcpu"},
		{d, "bytes captured_at partial points state step_seconds"},
		{c.Points[1], "at break_before memory_bytes vcpu"},
		{d.Points[0], "at bytes"}, {d.Points[1], "at"},
	} {
		if got := strings.Join(keys(t, tc.value), " "); got != tc.want {
			t.Fatalf("fields = %s, want %s", got, tc.want)
		}
	}
	r.RuntimeReachable = false
	stopped := FromStatistics(r, stats)
	if strings.Join(keys(t, stopped.Compute), " ") != "points state step_seconds" || strings.Join(keys(t, stopped.Disk), " ") != "points state step_seconds" || len(stopped.Compute.Points) != 3 || len(stopped.Disk.Points) != 2 {
		t.Fatal(encoded(t, stopped))
	}
}
