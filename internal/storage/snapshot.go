// Package storage measures where the disk space of an installation goes, from
// what the tools worker can obtain inside Docker: the Engine API through its
// socket, the filesystems it has mounted, the database and the read-only
// state of the installation's BuildKit builder.
//
// A measurement is a snapshot. Every value carries its source, and a value
// the sources could not give is absent with a reason, never zero. Different
// kinds of bytes are kept apart: filesystem capacity, Docker object sizes,
// directory walks and database statistics are never added to each other.
package storage

import (
	"time"

	"github.com/koltsovdev/pandbox/internal/resources"
)

// Value states.
const (
	// Measured: the value is the full size of what the item describes.
	Measured = "measured"
	// Partial: the value is the measured part; the reason says what is missing.
	Partial = "partial"
	// NotMeasured: the available sources do not give the value; see the reason.
	NotMeasured = "not_measured"
	// NotStored: the data is proven not to be kept locally.
	NotStored = "not_stored"
)

// Kinds of bytes. Values of different kinds are never added together.
const (
	// KindObjects: Docker's accounting of its objects (/system/df).
	KindObjects = "docker_objects"
	// KindFiles: a bounded walk of directory metadata.
	KindFiles = "directory_walk"
	// KindDatabase: the database's own statistics.
	KindDatabase = "database_statistics"
	// KindBuilder: the BuildKit builder's own accounting of its records.
	KindBuilder = "builder_records"
)

// Category identifiers. The list is fixed; a category the sources cannot
// measure is still present with its reason.
const (
	CategoryService    = "service"     // V1's own containers, their images and data volumes
	CategoryDatabase   = "database"    // V1's database
	CategoryImages     = "images"      // images V1 prepared for tools and profiles
	CategoryToolUnits  = "tool_units"  // installed tools shared by sandboxes
	CategorySandboxes  = "sandboxes"   // sandbox containers, their volumes and files
	CategoryBuildCache = "build_cache" // V1's BuildKit builder
	CategoryLogs       = "logs"        // container logs and local diagnostics
	CategoryStateFiles = "state_files" // the installation's state directories
	CategoryCompanion  = "companion"   // a configured companion project, such as the bot
	CategorySharedData = "shared"      // image layers shared between images
	CategoryUnassigned = "unattributed"
	CategoryOther      = "other" // objects of other installations and programs on the Engine
)

// Snapshot is one completed measurement of the installation on one Engine.
type Snapshot struct {
	// Revision is the highest measurement request the snapshot answers.
	Revision    int64         `bson:"revision" json:"revision"`
	StartedAt   time.Time     `bson:"started_at" json:"started_at"`
	ObservedAt  time.Time     `bson:"observed_at" json:"observed_at"`
	DurationMS  int64         `bson:"duration_ms" json:"duration_ms"`
	Engine      Engine        `bson:"engine" json:"engine"`
	Filesystems []Filesystem  `bson:"filesystems" json:"filesystems"`
	Categories  []Category    `bson:"categories" json:"categories"`
	Images      ImageTotals   `bson:"images" json:"images"`
	ImageSizes  []ImageSize   `bson:"image_sizes,omitempty" json:"-"`
	DiskUsage   *DiskUsage    `bson:"disk_usage,omitempty" json:"-"`
	Sources     []SourceState `bson:"sources" json:"sources"`
	// SandboxDisk comes from the same Docker response and is written to the
	// existing Statistics disk stream by the worker.
	SandboxDisk *resources.DiskObservation `bson:"-" json:"-"`
}

// Engine identifies the Docker Engine the snapshot was taken on.
type Engine struct {
	ID              string `bson:"id" json:"-"`
	ServerVersion   string `bson:"server_version,omitempty" json:"server_version,omitempty"`
	APIVersion      string `bson:"api_version,omitempty" json:"api_version,omitempty"`
	OSType          string `bson:"os_type,omitempty" json:"os_type,omitempty"`
	OperatingSystem string `bson:"operating_system,omitempty" json:"operating_system,omitempty"`
	Architecture    string `bson:"architecture,omitempty" json:"architecture,omitempty"`
	StorageDriver   string `bson:"storage_driver,omitempty" json:"storage_driver,omitempty"`
	// ImageStore is "containerd" when the Engine keeps images in containerd's
	// snapshotter; its per-image sizes then overlap and are not split.
	ImageStore string `bson:"image_store,omitempty" json:"image_store,omitempty"`
	// LoggingDriver is the Engine's default; a container may set its own.
	LoggingDriver string `bson:"logging_driver,omitempty" json:"logging_driver,omitempty"`
}

// Filesystem is one filesystem the worker measured with statfs, named by what
// it holds. Two paths share an entry only when the same device was observed
// for both in the worker's own mount namespace.
type Filesystem struct {
	ID         string   `bson:"id" json:"id"`
	Holds      []string `bson:"holds" json:"holds"`
	TotalBytes int64    `bson:"total_bytes" json:"total_bytes"`
	// FreeBytes is absent when the source does not report it.
	FreeBytes *int64 `bson:"free_bytes,omitempty" json:"free_bytes,omitempty"`
	// AvailableBytes is what an unprivileged writer can still use.
	AvailableBytes int64     `bson:"available_bytes" json:"available_bytes"`
	Source         string    `bson:"source" json:"source"`
	ObservedAt     time.Time `bson:"observed_at" json:"observed_at"`
	Note           string    `bson:"note,omitempty" json:"note,omitempty"`
}

// Category is one line of the page: what V1 knows of one kind of space.
type Category struct {
	ID     string `bson:"id" json:"id"`
	State  string `bson:"state" json:"state"`
	Bytes  *int64 `bson:"bytes,omitempty" json:"bytes,omitempty"`
	Kind   string `bson:"kind,omitempty" json:"kind,omitempty"`
	Reason string `bson:"reason,omitempty" json:"reason,omitempty"`
	Items  []Item `bson:"items,omitempty" json:"items,omitempty"`
}

// Item is a part of a category. Items of one category with the same kind add
// up to its bytes; an item of another kind is a detail of the same space.
type Item struct {
	ID         string    `bson:"id" json:"id"`
	State      string    `bson:"state" json:"state"`
	Bytes      *int64    `bson:"bytes,omitempty" json:"bytes,omitempty"`
	Kind       string    `bson:"kind" json:"kind"`
	Count      int       `bson:"count,omitempty" json:"count,omitempty"`
	Detail     bool      `bson:"detail,omitempty" json:"detail,omitempty"`
	Source     string    `bson:"source" json:"source"`
	Reason     string    `bson:"reason,omitempty" json:"reason,omitempty"`
	ObservedAt time.Time `bson:"observed_at" json:"observed_at"`
}

// ImageTotals is the Engine's own image total. Both values are absent when
// the Engine's disk usage was not read.
type ImageTotals struct {
	State       string `bson:"state" json:"state"`
	LayersBytes *int64 `bson:"layers_bytes,omitempty" json:"layers_bytes,omitempty"`
	Count       *int   `bson:"count,omitempty" json:"count,omitempty"`
	Reason      string `bson:"reason,omitempty" json:"reason,omitempty"`
}

// ImageSize is the accounting of one image V1 prepared. SizeBytes is the
// Engine's size of the image, shared content included. UniqueBytes is
// present only where the Engine's accounting separates the content no other
// image uses; removing the image does not promise to free even that while a
// container or the builder still holds it.
type ImageSize struct {
	ImageID     string `bson:"image_id" json:"image_id"`
	SizeBytes   int64  `bson:"size_bytes" json:"size_bytes"`
	UniqueBytes *int64 `bson:"unique_bytes,omitempty" json:"unique_bytes,omitempty"`
	Containers  int64  `bson:"containers" json:"containers"`
}

// SourceState says how one source answered during the measurement.
type SourceState struct {
	ID         string    `bson:"id" json:"id"`
	State      string    `bson:"state" json:"state"`
	Reason     string    `bson:"reason,omitempty" json:"reason,omitempty"`
	DurationMS int64     `bson:"duration_ms" json:"duration_ms"`
	ObservedAt time.Time `bson:"observed_at" json:"observed_at"`
}

// Reason codes shared by several sources and categories.
const (
	ReasonTimeBudget            = "time_budget"
	ReasonWorkerUnknown         = "worker_container_unknown"
	ReasonDiskUsageFailed       = "engine_disk_usage_failed"
	ReasonContainersUnavailable = "engine_containers_unavailable"
	ReasonSettingsUnavailable   = "companion_settings_unavailable"
	ReasonSizeUnknown           = "size_unknown"
	// ReasonImageSizesOverlap: on containerd's image store an image's size
	// includes content other images share, and its shared size does not
	// separate it, so no part of an image is known to be its own.
	ReasonImageSizesOverlap = "image_sizes_overlap_on_this_image_store"
)

// Image stores, as the Engine reports them.
const (
	ImageStoreContainerd  = "containerd"
	ImageStoreGraphDriver = "graph_driver"
)

// Source identifiers.
const (
	SourceEngineInfo  = "engine_info"
	SourceEngineDisk  = "engine_disk_usage"
	SourceContainers  = "engine_containers"
	SourceStatfs      = "statfs"
	SourceDirectories = "directory_walk"
	SourceBuilder     = "buildkit_builder"
	SourceDatabase    = "database_statistics"
	SourceInventory   = "inventory"
)
