package resources

import (
	"context"
	"time"

	appRuntime "github.com/koltsovdev/pandbox/internal/runtime"
)

const (
	MinuteCadence  = time.Minute
	CoarseCadence  = 5 * time.Minute
	LongRetention  = 30 * 24 * time.Hour
	DiskCadence    = 20 * time.Minute
	MaxGraphPoints = 2048
)

type Range struct {
	Duration time.Duration
	Coarse   bool
}

func ParseRange(value string) (Range, bool) {
	switch value {
	case "1h":
		return Range{Duration: time.Hour}, true
	case "6h":
		return Range{Duration: 6 * time.Hour}, true
	case "", "24h":
		return Range{Duration: Retention}, true
	case "7d":
		return Range{Duration: 7 * 24 * time.Hour, Coarse: true}, true
	case "30d":
		return Range{Duration: LongRetention, Coarse: true}, true
	default:
		return Range{}, false
	}
}

type SeriesWindow struct {
	From, To time.Time
	Cadence  time.Duration
	Step     time.Duration
}

// GraphWindow bounds Mongo's half-open time bins, including when the window
// starts between collection ticks. A point keeps the timestamp it was observed.
func GraphWindow(from, to time.Time, cadence time.Duration) SeriesWindow {
	return SeriesWindow{From: from, To: to, Cadence: cadence, Step: max(cadence, (to.Sub(from)+time.Millisecond+MaxGraphPoints-1)/MaxGraphPoints)}
}

type ComputePoint struct {
	At                 time.Time       `bson:"captured_at" json:"captured_at"`
	CPUPercent         *float64        `bson:"running_containers_cpu_percent,omitempty" json:"cpu_percent"`
	CPUs               int             `bson:"total_cpus" json:"cpus"`
	MemoryBytes        *uint64         `bson:"running_containers_memory_bytes,omitempty" json:"memory_bytes"`
	MemoryTotal        int64           `bson:"total_memory_bytes" json:"memory_total_bytes"`
	SandboxVCPU        *float64        `bson:"sandbox_vcpu" json:"sandbox_vcpu,omitempty"`
	SandboxMemory      *uint64         `bson:"sandbox_memory_bytes" json:"sandbox_memory_bytes,omitempty"`
	CPUCoverage        *MetricCoverage `bson:"cpu_coverage,omitempty" json:"cpu_coverage,omitempty"`
	MemoryCoverage     *MetricCoverage `bson:"memory_coverage,omitempty" json:"memory_coverage,omitempty"`
	SandboxCPUCoverage *MetricCoverage `bson:"sandbox_cpu_coverage,omitempty" json:"sandbox_cpu_coverage,omitempty"`
	SandboxRAMCoverage *MetricCoverage `bson:"sandbox_memory_coverage,omitempty" json:"sandbox_memory_coverage,omitempty"`
	InventoryAt        time.Time       `bson:"inventory_at,omitempty" json:"inventory_at,omitzero"`
	ManagerGeneration  uint64          `bson:"manager_generation,omitempty" json:"manager_generation,omitempty"`
	CollectorShutdown  bool            `bson:"collector_shutdown,omitempty" json:"collector_shutdown,omitempty"`
	Unusable           bool            `bson:"-" json:"unusable,omitempty"`
	SandboxUnusable    bool            `bson:"-" json:"sandbox_unusable,omitempty"`
}

type MetricCoverage struct {
	Known            int       `bson:"known" json:"known"`
	Expected         int       `bson:"expected" json:"expected"`
	AgeSeconds       *int64    `bson:"age_seconds,omitempty" json:"age_seconds,omitempty"`
	OldestObservedAt time.Time `bson:"oldest_observed_at,omitempty" json:"oldest_observed_at,omitzero"`
	LatestObservedAt time.Time `bson:"latest_observed_at,omitempty" json:"latest_observed_at,omitzero"`
}

const minimumCoveragePercent = 95

func (point ComputePoint) Usable() bool {
	return point.CPUPercent != nil && point.MemoryBytes != nil && point.CPUCoverage.sufficient() && point.MemoryCoverage.sufficient()
}

func (point ComputePoint) sandboxUsable() bool {
	return point.SandboxVCPU != nil && point.SandboxMemory != nil && point.SandboxCPUCoverage.sufficient() && point.SandboxRAMCoverage.sufficient()
}

func (coverage *MetricCoverage) sufficient() bool {
	// Legacy observations have values without coverage counters.
	return coverage == nil || coverage.Known*100 >= coverage.Expected*minimumCoveragePercent
}

type ComputeSample struct {
	Point     ComputePoint               `bson:",inline"`
	Sandboxes map[string]*SandboxCompute `bson:"sandboxes,omitempty"`
	sessions  []appRuntime.SessionResources
	ranks     *resourceRanks
}

type DiskStream string

const (
	FilesystemStream  DiskStream = "filesystem"
	SandboxDiskStream DiskStream = "sandbox_disk"
)

type FilesystemUsage struct {
	UsedBytes      int64 `bson:"used_bytes" json:"used_bytes"`
	TotalBytes     int64 `bson:"total_bytes" json:"total_bytes"`
	AvailableBytes int64 `bson:"available_bytes" json:"available_bytes"`
}

type AttributedUsage struct {
	Bytes          *int64 `bson:"bytes,omitempty" json:"bytes,omitempty"`
	UnknownObjects int    `bson:"unknown_objects" json:"unknown_objects"`
}

type SandboxDiskUsage struct {
	SandboxID       string `bson:"sandbox_id" json:"sandbox_id"`
	AttributedUsage `bson:",inline"`
}

// DiskObservation records an actual attempt. Failed attempts carry no
// measurement, so a previous value cannot become a new point.
type DiskObservation struct {
	Stream         DiskStream         `bson:"stream"`
	At             time.Time          `bson:"captured_at"`
	Failed         bool               `bson:"failed"`
	Filesystem     *FilesystemUsage   `bson:"filesystem,omitempty"`
	Sandboxes      []SandboxDiskUsage `bson:"sandboxes,omitempty"`
	Shared         AttributedUsage    `bson:"shared,omitempty"`
	UnknownObjects int                `bson:"unknown_objects,omitempty"`
}

type DiskPoint struct {
	At         time.Time        `bson:"captured_at" json:"captured_at"`
	Filesystem *FilesystemUsage `bson:"filesystem" json:"filesystem,omitempty"`
	Sandbox    *AttributedUsage `bson:"sandbox" json:"sandbox,omitempty"`
}

type StreamState struct {
	State      string     `json:"state"`
	LastGoodAt *time.Time `json:"last_good_at,omitempty"`
}

type HistorySeries[T any] struct {
	StreamState
	CadenceSeconds int64 `json:"cadence_seconds"`
	StepSeconds    int64 `json:"step_seconds"`
	Points         []T   `json:"points"`
}

type SandboxCompute struct {
	VCPU           *float64        `bson:"vcpu,omitempty" json:"vcpu"`
	MemoryBytes    *uint64         `bson:"memory_bytes,omitempty" json:"memory_bytes"`
	UptimeSeconds  int64           `bson:"uptime_seconds" json:"uptime_seconds"`
	CPUCoverage    *MetricCoverage `bson:"cpu_coverage,omitempty" json:"cpu_coverage,omitempty"`
	MemoryCoverage *MetricCoverage `bson:"memory_coverage,omitempty" json:"memory_coverage,omitempty"`
}

type SandboxReading struct {
	ID      string           `json:"id"`
	Compute *SandboxCompute  `json:"compute,omitempty"`
	Disk    *AttributedUsage `json:"disk,omitempty"`
}

type Statistics struct {
	From           time.Time                   `json:"from"`
	To             time.Time                   `json:"to"`
	Compute        HistorySeries[ComputePoint] `json:"compute"`
	Filesystem     HistorySeries[DiskPoint]    `json:"filesystem"`
	SandboxDisk    HistorySeries[DiskPoint]    `json:"sandbox_disk"`
	CurrentCompute *ComputePoint               `json:"current_compute,omitempty"`
	CurrentDisk    *FilesystemUsage            `json:"current_disk,omitempty"`
	Sandboxes      []SandboxReading            `json:"sandboxes"`
	SharedDisk     AttributedUsage             `json:"shared_disk"`
	UnknownDisk    int                         `json:"unknown_disk_objects"`
}

type StatisticsRepository interface {
	InsertCoarseResourceSample(context.Context, appRuntime.ResourceSnapshot) error
	InsertStatisticsCompute(context.Context, ComputeSample, bool) error
	StatisticsCompute(context.Context, SeriesWindow, bool, string) ([]ComputePoint, error)
	LatestResourceSample(context.Context, time.Time, time.Time) (appRuntime.ResourceSnapshot, error)
	LatestStatisticsCompute(context.Context, time.Time, time.Time) (ComputeSample, error)
	StatisticsDisk(context.Context, SeriesWindow, DiskStream, string) ([]DiskPoint, error)
	LatestStatisticsDisk(context.Context, DiskStream, time.Time, time.Time) (DiskObservation, time.Time, error)
	StatisticsDiskVersion(context.Context) ([2]time.Time, error)
	StatisticsIncarnations(context.Context, []string) (map[string]string, error)
	StatisticsSandboxIDs(context.Context, string) ([]string, error)
}

type DiskRepository interface {
	InsertStatisticsDisk(context.Context, DiskObservation) error
}
