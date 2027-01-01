package mobileview

import (
	"time"

	"github.com/koltsovdev/pandbox/internal/resources"
)

// Readings are the live numbers of the Resources page: each replaces the
// previous ones. Limits are nil when they could not be read.
type Readings struct {
	Compute         *StatisticsPoint  `json:"compute"`
	Filesystem      FilesystemReading `json:"filesystem"`
	SandboxDisk     DiskReading       `json:"sandbox_disk"`
	Sandboxes       []SandboxReading  `json:"sandboxes"`
	Limits          *SandboxLimits    `json:"limits"`
	StorageRevision uint64            `json:"storage_revision"`
}

type DiskReading struct {
	State      string     `json:"state"`
	LastGoodAt *time.Time `json:"last_good_at,omitempty"`
}

type FilesystemReading struct {
	DiskReading
	UsedBytes  *int64 `json:"used_bytes,omitempty"`
	TotalBytes *int64 `json:"total_bytes,omitempty"`
}

func FromReadings(latest resources.Readings, limits *SandboxLimits, storageRevision uint64) Readings {
	view := Readings{Compute: latestPoint(latest.Compute), Filesystem: FilesystemReading{DiskReading: DiskReading(latest.Filesystem)},
		SandboxDisk: DiskReading(latest.SandboxDisk), Sandboxes: fromSandboxReadings(latest.Sandboxes), Limits: limits, StorageRevision: storageRevision}
	if disk := latest.Disk; disk != nil {
		view.Filesystem.UsedBytes, view.Filesystem.TotalBytes = &disk.UsedBytes, &disk.TotalBytes
	}
	return view
}
