package storage

import (
	"errors"
	"time"
)

// State stores the request counters, the last successful snapshot, the last
// failure and the owner's settings. A later failure marks the snapshot stale.
type State struct {
	Requested int64 `bson:"requested"`
	Completed int64 `bson:"completed"`

	Snapshot       *Snapshot            `bson:"snapshot,omitempty"`
	DiskAccounting *DiskAccounting      `bson:"disk_accounting,omitempty"`
	RequestedAt    time.Time            `bson:"requested_at,omitempty"`
	Schedule       *MeasurementSchedule `bson:"measurement_schedule,omitempty"`
	Failure        *Failure             `bson:"failure,omitempty"`
	Settings       Settings             `bson:"settings,omitempty"`
}

// MeasurementSchedule is the worker's current reason for deferring another
// full measurement. Its deadline also expires status left by a stopped worker.
type MeasurementSchedule struct {
	Reason   string    `bson:"reason"`
	Revision int64     `bson:"revision,omitempty"`
	Until    time.Time `bson:"until"`
}

// Failure is the last measurement that produced no snapshot.
type Failure struct {
	Revision int64     `bson:"revision" json:"revision"`
	Reason   string    `bson:"reason" json:"reason"`
	At       time.Time `bson:"at" json:"at"`
}

// Settings are the owner's settings of the Storage page.
type Settings struct {
	Revision int64 `bson:"revision" json:"revision"`
	// CompanionProjects are compose projects on the same Engine that belong
	// with this installation, such as a bot beside it.
	CompanionProjects []string `bson:"companion_projects,omitempty" json:"companion_projects"`
}

// ErrSettingsConflict refuses a settings change made from an older revision.
var ErrSettingsConflict = errors.New("storage settings changed")

// ErrSelectionStale refuses a removal whose selected generation or image is
// no longer the ready one. A selection is never carried over.
var ErrSelectionStale = errors.New("the selected image is no longer the ready generation")

// Image states the page shows. Ready is the only state that can be selected
// for removal; Removing means the eviction is recorded and cleanup has not
// confirmed that the image is gone; Removed is confirmed.
const (
	ImageReady          = "ready"
	ImageRemoving       = "removing"
	ImageRemovalBlocked = "removal_blocked"
	ImageRemoved        = "removed"
)

// ImageRecord is one image V1 prepared, as its records describe it.
type ImageRecord struct {
	BuildKey   string          `json:"build_key"`
	Kind       string          `json:"kind"`
	Tool       string          `json:"tool,omitempty"`
	Version    string          `json:"version,omitempty"`
	Profiles   []string        `json:"profiles,omitempty"`
	Generation int64           `json:"generation"`
	ImageID    string          `json:"image_id"`
	State      string          `json:"state"`
	Hold       *Hold           `json:"hold,omitempty"`
	Request    *RemovalRequest `json:"request,omitempty"`
	Removal    *Removal        `json:"removal,omitempty"`
}

// Hold is the reason the last retention pass kept a ready image.
type Hold struct {
	Reason     string    `json:"reason"`
	ObservedAt time.Time `json:"observed_at"`
}

// RemovalRequest is the owner's request for this generation and the
// collector's decision when it kept the image.
type RemovalRequest struct {
	State       string     `json:"state"`
	Reason      string     `json:"reason,omitempty"`
	RequestedAt time.Time  `json:"requested_at"`
	DecidedAt   *time.Time `json:"decided_at,omitempty"`
}

// Removal is a recorded eviction and its cleanup.
type Removal struct {
	Reason    string     `json:"reason"`
	StartedAt time.Time  `json:"started_at"`
	RemovedAt *time.Time `json:"removed_at,omitempty"`
	Failure   string     `json:"failure,omitempty"`
}
