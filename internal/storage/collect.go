package storage

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/mount"
	"github.com/moby/moby/api/types/system"
	"github.com/moby/moby/client"
)

// BuilderBinding names the builder V1 builds with.
type BuilderBinding struct {
	// Bound is false when V1 builds with the Engine's own builder.
	Bound               bool
	EngineID            string
	Name                string
	ContainerID         string
	RegistryContainerID string
}

// BuilderAPI reads the builder binding and BuildKit's totals of a running
// bound builder, addressed by name; it never creates, selects or starts one.
type BuilderAPI interface {
	BuilderBinding(context.Context) (BuilderBinding, error)
	BuilderRecords(ctx context.Context, name string) (total, reclaimable *int64, err error)
}

// BuilderState is what a measurement learned of the builder V1 builds with.
type BuilderState struct {
	// EngineBuilder means V1 builds with the Engine's own builder: its cache
	// is the Engine's build cache, shared with every other build there.
	EngineBuilder bool
	// Reason is set when the bound builder is not observable.
	Reason              string
	ContainerID         string
	RegistryContainerID string
	Running             bool
	// StateVolume is the builder's state volume, measured by the Engine.
	StateVolume string
	// RecordsBytes and ReclaimableBytes are BuildKit's own totals, rounded by
	// the source. Absent when the builder is stopped or did not answer.
	RecordsBytes     *int64
	ReclaimableBytes *int64
	RecordsReason    string
}

// DatabaseStats is the database's own statistics: logical data, storage and
// index sizes, and the filesystem of its data directory as the server sees
// it. FSUsedBytes counts everything an unprivileged writer cannot use, so
// FSTotalBytes − FSUsedBytes is the available space.
type DatabaseStats struct {
	DataBytes    int64
	StorageBytes int64
	IndexBytes   int64
	FSUsedBytes  int64
	FSTotalBytes int64
}

// DatabaseAPI reads the database statistics.
type DatabaseAPI interface {
	DatabaseStatistics(context.Context) (DatabaseStats, error)
}

// InventoryAPI reads what V1's own records say about Docker objects.
type InventoryAPI interface {
	// LiveSessionIDs lists sandboxes that are not deleted.
	LiveSessionIDs(context.Context) (map[string]bool, error)
	// PreparedImageIDs lists the images of V1's prepared artifacts.
	PreparedImageIDs(context.Context) (map[string]bool, error)
	// CompanionProjects lists the compose projects the owner declared as
	// belonging with this installation, such as a bot beside it.
	CompanionProjects(context.Context) ([]string, error)
}

// Collector takes one measurement. Sources are read one at a time, the
// Engine's full disk-usage call last, all within one budget.
type Collector struct {
	Engine         EngineAPI
	Builder        BuilderAPI
	Database       DatabaseAPI
	Inventory      InventoryAPI
	InstallationID string
	// WorkerID is the worker's own container; empty means the host name.
	WorkerID string
	// Mounts names what each mount destination holds; nil means
	// StandardMounts.
	Mounts map[string]string
	Budget time.Duration
	Now    func() time.Time
}

// DefaultBudget bounds one measurement. The Engine's disk-usage call took
// 1.4 s for 47 images and 566 volumes on a CI host; the budget leaves room
// for much larger Engines and is never extended or retried at once.
const DefaultBudget = 5 * time.Minute

// ErrEngineUnavailable means the Engine could not be identified: there is no
// snapshot to store, only a failed attempt.
var ErrEngineUnavailable = errors.New("the Docker Engine could not be identified")

type observation struct {
	started        time.Time
	installationID string
	companions     []string
	inventoryOK    bool
	mounts         map[string]string
	info           system.Info
	serverVersion  string
	apiVersion     string
	self           *container.InspectResponse
	containers     []container.Summary
	containersOK   bool
	disk           *client.DiskUsageResult
	diskReason     string
	filesystems    []fsObservation
	walks          map[string]walkObservation
	builder        *BuilderState
	database       *DatabaseStats
	databaseReason string
	liveSessions   map[string]bool
	prepared       map[string]bool
	sources        []SourceState
	now            func() time.Time
}

type fsObservation struct {
	path     string
	space    filesystemSpace
	device   uint64
	err      error
	observed time.Time
	hostRoot bool
}

type filesystemSpace struct {
	total, free, available int64
}

func readFilesystemSpace(path string) (filesystemSpace, error) {
	var stat syscall.Statfs_t
	if err := syscall.Statfs(path, &stat); err != nil {
		return filesystemSpace{}, err
	}
	blockSize := int64(stat.Bsize)
	return filesystemSpace{
		total:     int64(stat.Blocks) * blockSize,
		free:      int64(stat.Bfree) * blockSize,
		available: int64(stat.Bavail) * blockSize,
	}, nil
}

type walkObservation struct {
	result walkResult
	err    error
	// within is the walked mount that contains this one on the same
	// filesystem; its walk covers this directory, which is not walked again.
	within   string
	observed time.Time
}

func (c Collector) now() time.Time {
	if c.Now != nil {
		return c.Now()
	}
	return time.Now()
}

// Collect measures once. Only an unidentified Engine is an error; every
// other unavailable source leaves its categories not measured with a reason.
func (c Collector) Collect(ctx context.Context) (Snapshot, error) {
	budget := c.Budget
	if budget <= 0 {
		budget = DefaultBudget
	}
	ctx, cancel := context.WithTimeout(ctx, budget)
	defer cancel()
	o := &observation{started: c.now().UTC(), installationID: c.InstallationID, mounts: c.Mounts, walks: map[string]walkObservation{}, now: c.now}

	err := o.step(ctx, SourceEngineInfo, 15*time.Second, func(ctx context.Context) error {
		info, err := c.Engine.Info(ctx)
		if err != nil {
			return err
		}
		o.info = info
		o.serverVersion, o.apiVersion, _ = c.Engine.ServerVersion(ctx)
		return nil
	})
	if err != nil || o.info.ID == "" {
		return Snapshot{}, errors.Join(ErrEngineUnavailable, err)
	}

	_ = o.step(ctx, SourceContainers, 30*time.Second, func(ctx context.Context) error {
		id := c.WorkerID
		if id == "" {
			id, _ = os.Hostname()
		}
		if self, err := c.Engine.Inspect(ctx, id); err == nil {
			o.self = &self
		}
		containers, err := c.Engine.Containers(ctx)
		if err != nil {
			return err
		}
		o.containers, o.containersOK = containers, true
		return nil
	})

	o.measureFilesystems()
	_ = o.step(ctx, SourceDirectories, min(60*time.Second, budget/4), o.walkDirectories)

	if c.Builder != nil {
		_ = o.step(ctx, SourceBuilder, 30*time.Second, func(ctx context.Context) error {
			o.builder = o.observeBuilder(ctx, c.Builder)
			return nil
		})
	}
	if c.Database != nil {
		_ = o.step(ctx, SourceDatabase, 15*time.Second, func(ctx context.Context) error {
			stats, err := c.Database.DatabaseStatistics(ctx)
			if err != nil {
				o.databaseReason = ReasonDatabaseUnavailable
				return err
			}
			o.database = &stats
			return nil
		})
	}
	if c.Inventory != nil {
		_ = o.step(ctx, SourceInventory, 15*time.Second, func(ctx context.Context) error {
			live, err := c.Inventory.LiveSessionIDs(ctx)
			if err != nil {
				return err
			}
			prepared, err := c.Inventory.PreparedImageIDs(ctx)
			if err != nil {
				return err
			}
			companions, err := c.Inventory.CompanionProjects(ctx)
			if err != nil {
				return err
			}
			o.liveSessions, o.prepared, o.companions, o.inventoryOK = live, prepared, companions, true
			return nil
		})
	}

	// The full disk-usage call is last and gets the rest of the budget; a
	// timeout is recorded, never repeated within this measurement.
	_ = o.step(ctx, SourceEngineDisk, 0, func(ctx context.Context) error {
		disk, err := c.Engine.DiskUsage(ctx)
		if err != nil {
			o.diskReason = ReasonDiskUsageFailed
			if errors.Is(ctx.Err(), context.DeadlineExceeded) {
				o.diskReason = ReasonTimeBudget
			}
			return err
		}
		o.disk = &disk
		return nil
	})
	return assemble(o), nil
}

// step runs one source with its own share of the budget (0: the rest) and
// records how it answered.
func (o *observation) step(ctx context.Context, id string, limit time.Duration, run func(context.Context) error) error {
	stepCtx, cancel := ctx, context.CancelFunc(func() {})
	if limit > 0 {
		stepCtx, cancel = context.WithTimeout(ctx, limit)
	}
	defer cancel()
	started := o.now()
	err := run(stepCtx)
	state := SourceState{ID: id, State: Measured, DurationMS: o.now().Sub(started).Milliseconds(), ObservedAt: o.now().UTC()}
	if err != nil {
		state.State, state.Reason = NotMeasured, ReasonFailed
		if stepCtx.Err() != nil {
			state.Reason = ReasonTimeBudget
		}
	}
	o.sources = append(o.sources, state)
	return err
}

// workerMounts returns the worker's writable bind-mounted directories in
// destination order, without the Docker socket and read-only configuration.
// A mount whose destination cannot be read stays: its statfs and walk then
// report the failure.
func (o *observation) workerMounts() []container.MountPoint {
	if o.self == nil {
		return nil
	}
	var mounts []container.MountPoint
	for _, m := range o.self.Mounts {
		if m.Type != mount.TypeBind || !m.RW || strings.HasSuffix(m.Destination, ".sock") {
			continue
		}
		if info, err := os.Stat(m.Destination); err == nil && !info.IsDir() {
			continue
		}
		mounts = append(mounts, m)
	}
	slices.SortFunc(mounts, func(x, y container.MountPoint) int { return strings.Compare(x.Destination, y.Destination) })
	return mounts
}

// measureFilesystems reads statfs for the worker's own root, which lives in
// the Engine's container storage, and for each of its writable directories.
func (o *observation) measureFilesystems() {
	started := o.now()
	paths := []string{"/"}
	for _, m := range o.workerMounts() {
		paths = append(paths, m.Destination)
	}
	state := SourceState{ID: SourceStatfs, State: Measured}
	for _, path := range paths {
		f := fsObservation{path: path, observed: o.now().UTC(), hostRoot: path == "/"}
		f.space, f.err = readFilesystemSpace(path)
		if f.err == nil {
			var st syscall.Stat_t
			if f.err = syscall.Stat(path, &st); f.err == nil {
				f.device = uint64(st.Dev)
			}
		}
		if f.err != nil {
			state.State, state.Reason = Partial, "unreadable:"+o.holdsOf(path)
		}
		o.filesystems = append(o.filesystems, f)
	}
	if o.self == nil {
		state.State, state.Reason = Partial, ReasonWorkerUnknown
	}
	state.DurationMS, state.ObservedAt = o.now().Sub(started).Milliseconds(), o.now().UTC()
	o.sources = append(o.sources, state)
}

// walkDirectories walks each writable directory once. A directory whose host
// source lies inside another walked one on the same filesystem, or is the
// same host directory mounted again, is covered by that walk and is not
// walked again; on another filesystem it is a walk of its own, since a walk
// never crosses filesystems.
func (o *observation) walkDirectories(ctx context.Context) error {
	devices := map[string]uint64{}
	for _, f := range o.filesystems {
		if f.err == nil && !f.hostRoot {
			devices[f.path] = f.device
		}
	}
	mounts := o.workerMounts()
	for i, m := range mounts {
		w := walkObservation{}
		source := filepath.Clean(m.Source)
		for j, outer := range mounts {
			// One host directory mounted twice is walked at its first mount.
			same := source == filepath.Clean(outer.Source) && j < i
			inside := source != filepath.Clean(outer.Source) && strings.HasPrefix(source+"/", filepath.Clean(outer.Source)+"/")
			device, known := devices[m.Destination]
			if (same || inside) && known && devices[outer.Destination] == device {
				w.within = outer.Destination
			}
		}
		o.walks[m.Destination] = w
	}
	for _, m := range mounts {
		w := o.walks[m.Destination]
		if w.within != "" {
			continue
		}
		w.result, w.err = walkAllocated(ctx, m.Destination)
		w.observed = o.now().UTC()
		o.walks[m.Destination] = w
		if ctx.Err() != nil {
			return ctx.Err()
		}
	}
	return nil
}

// observeBuilder reads the builder V1 builds with. The bound container is
// found in the container list already read; BuildKit is asked for its totals
// only when that container runs, so a measurement never starts it.
func (o *observation) observeBuilder(ctx context.Context, api BuilderAPI) *BuilderState {
	binding, err := api.BuilderBinding(ctx)
	switch {
	case err != nil:
		return &BuilderState{Reason: ReasonBuilderBindingInvalid}
	case !binding.Bound:
		return &BuilderState{EngineBuilder: true}
	case binding.EngineID != o.info.ID:
		return &BuilderState{Reason: ReasonBuilderOnOtherEngine}
	}
	state := &BuilderState{ContainerID: binding.ContainerID, RegistryContainerID: binding.RegistryContainerID}
	i := slices.IndexFunc(o.containers, func(c container.Summary) bool { return c.ID == binding.ContainerID })
	switch {
	case !o.containersOK:
		state.Reason = ReasonContainersUnavailable
		return state
	case i < 0:
		state.Reason = ReasonBuilderContainerAbsent
		return state
	}
	bound := o.containers[i]
	state.Running = bound.State == container.StateRunning
	for _, m := range bound.Mounts {
		if m.Type == mount.TypeVolume && m.Destination == "/var/lib/buildkit" {
			state.StateVolume = m.Name
		}
	}
	if !state.Running {
		state.RecordsReason = ReasonBuilderStopped
		return state
	}
	state.RecordsBytes, state.ReclaimableBytes, err = api.BuilderRecords(ctx, binding.Name)
	switch {
	case err != nil:
		state.RecordsBytes, state.ReclaimableBytes, state.RecordsReason = nil, nil, ReasonBuilderDidNotAnswer
	case state.RecordsBytes == nil:
		state.RecordsReason = ReasonBuilderTotalsUnreadable
	}
	return state
}
