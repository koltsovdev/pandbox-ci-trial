package storage

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/image"
	"github.com/moby/moby/api/types/mount"
	"github.com/moby/moby/api/types/system"
	"github.com/moby/moby/api/types/volume"
	"github.com/moby/moby/client"
)

const testInstallation = "0123456789abcdef0123456789abcdef"

type fakeEngine struct {
	info      system.Info
	infoErr   error
	version   string
	self      container.InspectResponse
	list      []container.Summary
	disk      client.DiskUsageResult
	diskErr   error
	diskCalls int
	diskWait  bool
	mounts    map[string]string
}

func (e *fakeEngine) Info(context.Context) (system.Info, error) { return e.info, e.infoErr }
func (e *fakeEngine) ServerVersion(context.Context) (string, string, error) {
	if e.version != "" {
		return e.version, "1.52", nil
	}
	return "29.1.3", "1.52", nil
}
func (e *fakeEngine) Containers(context.Context) ([]container.Summary, error) { return e.list, nil }
func (e *fakeEngine) Inspect(_ context.Context, id string) (container.InspectResponse, error) {
	if id == e.self.ID {
		return e.self, nil
	}
	return container.InspectResponse{}, errors.New("no such container")
}
func (e *fakeEngine) DiskUsage(ctx context.Context) (client.DiskUsageResult, error) {
	e.diskCalls++
	if e.diskWait {
		<-ctx.Done()
		return client.DiskUsageResult{}, ctx.Err()
	}
	return e.disk, e.diskErr
}

// fakeInventory is V1's records with the owner's settings naming the bot's
// compose project as a companion.
type fakeInventory struct {
	companions []string
	err        error
}

func (fakeInventory) LiveSessionIDs(context.Context) (map[string]bool, error) {
	return map[string]bool{"live": true}, nil
}
func (fakeInventory) PreparedImageIDs(context.Context) (map[string]bool, error) {
	return map[string]bool{"sha256:prepared": true}, nil
}
func (i fakeInventory) CompanionProjects(context.Context) ([]string, error) {
	return i.companions, i.err
}

type fakeBuilder struct {
	binding BuilderBinding
	asked   *int
}

func (b fakeBuilder) BuilderBinding(context.Context) (BuilderBinding, error) { return b.binding, nil }
func (b fakeBuilder) BuilderRecords(context.Context, string) (*int64, *int64, error) {
	if b.asked != nil {
		*b.asked++
	}
	total, reclaimable := int64(900), int64(100)
	return &total, &reclaimable, nil
}

func boundBuilder(asked *int) fakeBuilder {
	return fakeBuilder{binding: BuilderBinding{Bound: true, EngineID: "engine-a", Name: "pandbox-builder", ContainerID: "builder"}, asked: asked}
}

type fakeDatabase struct{}

func (fakeDatabase) DatabaseStatistics(context.Context) (DatabaseStats, error) {
	return DatabaseStats{DataBytes: 10, StorageBytes: 8, IndexBytes: 4, FSUsedBytes: 600, FSTotalBytes: 1000}, nil
}

func labels(pairs ...string) map[string]string {
	m := map[string]string{}
	for i := 0; i+1 < len(pairs); i += 2 {
		m[pairs[i]] = pairs[i+1]
	}
	return m
}

func volumeUsage(name string, size int64, l map[string]string) volume.Volume {
	return volume.Volume{Name: name, Driver: "local", Labels: l, UsageData: &volume.UsageData{Size: size, RefCount: 1}}
}

// installationEngine is one Engine with V1, its builder, two sandboxes (one
// deleted), a companion bot whose service is also called "pandbox", a CI job
// and an object nobody claims.
func installationEngine(t *testing.T) (*fakeEngine, string) {
	t.Helper()
	root := t.TempDir()
	state := filepath.Join(root, "worker")
	for _, dir := range []string{"worker/cache", "diagnostics"} {
		if err := os.MkdirAll(filepath.Join(root, dir), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(state, "cache", "blob"), make([]byte, 8192), 0o644); err != nil {
		t.Fatal(err)
	}
	self := container.InspectResponse{ID: "worker", Config: &container.Config{Labels: labels(labelComposeProject, "v1", labelComposeService, "tool-worker")}, HostConfig: &container.HostConfig{LogConfig: container.LogConfig{Type: "json-file"}},
		Mounts: []container.MountPoint{
			{Type: mount.TypeBind, Source: "/host/state/worker", Destination: state, RW: true},
			{Type: mount.TypeBind, Source: "/host/state/worker/cache", Destination: filepath.Join(state, "cache"), RW: true},
			{Type: mount.TypeBind, Source: "/host/state/diagnostics", Destination: filepath.Join(root, "diagnostics"), RW: true},
			{Type: mount.TypeBind, Source: "/var/run/docker.sock", Destination: "/var/run/docker.sock", RW: true},
		}}
	list := []container.Summary{
		{ID: "worker", ImageID: "sha256:worker", Labels: self.Config.Labels},
		{ID: "manager", ImageID: "sha256:manager", Labels: labels(labelComposeProject, "v1", labelComposeService, "pandbox")},
		{ID: "mongo", ImageID: "sha256:mongo", Labels: labels(labelComposeProject, "v1", labelComposeService, "mongo"), Mounts: []container.MountPoint{{Type: "volume", Name: "v1_pandbox-mongo-data", Destination: "/data/db"}}},
		{ID: "builder", ImageID: "sha256:buildkit", State: container.StateRunning, Mounts: []container.MountPoint{{Type: "volume", Name: "buildx_buildkit_n0_state", Destination: "/var/lib/buildkit"}}},
		{ID: "sandbox", ImageID: "sha256:prepared", Labels: labels(labelInstallation, testInstallation, labelSession, "live")},
		{ID: "bot", ImageID: "sha256:bot", Labels: labels(labelComposeProject, "legacy", labelComposeService, "pandbox")},
		{ID: "ci", ImageID: "sha256:ci", Labels: labels(labelCIExecution, "job")},
		{ID: "stray", ImageID: "sha256:stray"},
	}
	disk := client.DiskUsageResult{
		Containers: client.ContainersDiskUsage{Items: []container.Summary{
			{ID: "worker", SizeRw: 100}, {ID: "manager", SizeRw: 200}, {ID: "builder", SizeRw: 5}, {ID: "sandbox", SizeRw: 1000}, {ID: "bot", SizeRw: 7000}, {ID: "ci", SizeRw: 30000}, {ID: "stray", SizeRw: 9},
		}},
		Volumes: client.VolumesDiskUsage{Items: []volume.Volume{
			volumeUsage("v1_pandbox-mongo-data", 4000, labels(labelComposeProject, "v1")),
			volumeUsage("buildx_buildkit_n0_state", 50000, nil),
			volumeUsage("workspace-live", 300, labels(labelInstallation, testInstallation, labelSession, "live")),
			volumeUsage("workspace-gone", 20, labels(labelInstallation, testInstallation, labelSession, "gone")),
			volumeUsage("codex-home", 60, labels(labelInstallation, testInstallation, labelRole, "codex-private-home")),
			volumeUsage("legacy_data", 8000, labels(labelComposeProject, "legacy")),
			volumeUsage("orphan", 2, nil),
		}},
		Images: client.ImagesDiskUsage{TotalSize: 2000, Items: []image.Summary{
			{ID: "sha256:worker", Size: 500, SharedSize: 300}, {ID: "sha256:manager", Size: 450, SharedSize: 300}, {ID: "sha256:mongo", Size: 100, SharedSize: 0},
			{ID: "sha256:buildkit", Size: 80, SharedSize: 0}, {ID: "sha256:prepared", Size: 700, SharedSize: 300, Containers: 1}, {ID: "sha256:bot", Size: 90, SharedSize: 0},
			{ID: "sha256:ci", Size: 60, SharedSize: 0}, {ID: "sha256:stray", Size: 40, SharedSize: 0},
		}},
		BuildCache: client.BuildCacheDiskUsage{TotalCount: 3, TotalSize: 77},
	}
	mounts := map[string]string{state: "worker_state", filepath.Join(state, "cache"): "tool_cache", filepath.Join(root, "diagnostics"): diagnosticsHold}
	return &fakeEngine{info: system.Info{ID: "engine-a", OSType: "linux", Driver: "overlayfs", LoggingDriver: "json-file"}, self: self, list: list, disk: disk, mounts: mounts}, root
}

func collector(engine *fakeEngine) Collector {
	return Collector{Engine: engine, Builder: boundBuilder(nil), Database: fakeDatabase{}, Inventory: fakeInventory{companions: []string{"legacy"}},
		InstallationID: testInstallation, WorkerID: "worker", Mounts: engine.mounts, Budget: 10 * time.Second}
}

func categoryOf(t *testing.T, s Snapshot, id string) Category {
	t.Helper()
	for _, c := range s.Categories {
		if c.ID == id {
			return c
		}
	}
	t.Fatalf("category %s is missing", id)
	return Category{}
}

func itemOf(c Category, id string) *Item {
	for _, item := range c.Items {
		if item.ID == id {
			return &item
		}
	}
	return nil
}

func bytesOf(t *testing.T, c Category) int64 {
	t.Helper()
	if c.Bytes == nil {
		t.Fatalf("category %s has no bytes: %+v", c.ID, c)
	}
	return *c.Bytes
}

// TestAttributionWithoutDoubleCounting measures one Engine and checks each
// category: the bot is told from V1 by its compose project, not by its
// service name; shared layers are counted once; the builder's records are a
// detail of its volume; a CI job is another owner while an unlabeled object
// is unattributed, not foreign.
func TestAttributionWithoutDoubleCounting(t *testing.T) {
	engine, _ := installationEngine(t)
	s, err := collector(engine).Collect(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]int64{
		// worker, manager writable layers; images: worker 200, manager 150, mongo 100.
		CategoryService:    100 + 200 + 60 + 200 + 150 + 100,
		CategoryDatabase:   4000,
		CategoryImages:     400,
		CategorySandboxes:  1000 + 300 + 20,
		CategoryBuildCache: 5 + 50000 + 80,
		CategoryCompanion:  7000 + 8000 + 90,
		CategoryOther:      30000 + 60,
		CategoryUnassigned: 9 + 2 + 40 + 77,
		// 2000 total minus 1120 of every image's own layers.
		CategorySharedData: 880,
	}
	for id, bytes := range want {
		c := categoryOf(t, s, id)
		if got := bytesOf(t, c); got != bytes || c.State != Measured {
			t.Errorf("%s = %d (%s %s), want %d measured", id, got, c.State, c.Reason, bytes)
		}
	}
	if s.Images.State != Measured || *s.Images.LayersBytes != 2000 || *s.Images.Count != 8 || s.Engine.ImageStore != ImageStoreGraphDriver {
		t.Errorf("image totals %+v", s.Images)
	}
	cache := categoryOf(t, s, CategoryBuildCache)
	if records := itemOf(cache, "builder_records"); records == nil || !records.Detail || *records.Bytes != 900 {
		t.Errorf("builder records must be a detail of the state volume: %+v", cache)
	}
	if item := itemOf(categoryOf(t, s, CategorySandboxes), "volumes_of_deleted_sandboxes"); item == nil || *item.Bytes != 20 {
		t.Errorf("volumes of deleted sandboxes: %+v", item)
	}
	database := categoryOf(t, s, CategoryDatabase)
	if item := itemOf(database, "database_data"); item == nil || !item.Detail || item.Kind != KindDatabase {
		t.Errorf("database statistics must be a detail of another kind: %+v", item)
	}
	if len(s.ImageSizes) != 1 || s.ImageSizes[0].ImageID != "sha256:prepared" || *s.ImageSizes[0].UniqueBytes != 400 {
		t.Errorf("image sizes %+v", s.ImageSizes)
	}
	if engine.diskCalls != 1 {
		t.Errorf("disk usage was called %d times", engine.diskCalls)
	}
}

// TestFilesystemsAndWalks measures the worker's directories: a mount inside
// another walked mount on the same filesystem is covered by that walk and
// not walked again; diagnostics belong to logs, whose container logs are not
// measured; a filesystem keeps its id whatever order the Engine lists mounts
// in; an unreadable mount is named, not dropped.
func TestFilesystemsAndWalks(t *testing.T) {
	engine, root := installationEngine(t)
	s, err := collector(engine).Collect(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	files := categoryOf(t, s, CategoryStateFiles)
	outer, nested := itemOf(files, "worker_state"), itemOf(files, "tool_cache")
	if outer == nil || nested == nil || !nested.Detail || nested.Bytes != nil || nested.Reason != "included_in:worker_state" {
		t.Fatalf("state files %+v", files)
	}
	// The category is the outer walk alone, the nested cache included once.
	if files.State != Measured || files.Kind != KindFiles || bytesOf(t, files) != *outer.Bytes || *outer.Bytes < 8192 {
		t.Fatalf("state files %+v", files)
	}
	logs := categoryOf(t, s, CategoryLogs)
	if logs.State != Partial || logs.Reason != "not_reported_by_the_engine" || itemOf(logs, diagnosticsHold) == nil || itemOf(logs, "container_logs").Bytes != nil {
		t.Fatalf("logs %+v", logs)
	}
	// "/", one filesystem for the bind mounts (same device in this test) and
	// the database server's view.
	if len(s.Filesystems) != 3 || s.Filesystems[0].ID != "engine_container_storage" || s.Filesystems[1].ID != diagnosticsHold || s.Filesystems[2].AvailableBytes != 400 || s.Filesystems[2].FreeBytes != nil {
		t.Fatalf("filesystems %+v", s.Filesystems)
	}

	slices.Reverse(engine.self.Mounts)
	engine.self.Mounts = append(engine.self.Mounts, container.MountPoint{Type: mount.TypeBind, Source: "/host/absent", Destination: filepath.Join(root, "absent"), RW: true})
	engine.mounts[filepath.Join(root, "absent")] = "tool_temporary_files"
	// The diagnostics directory mounted a second time, as when two settings
	// name one host path.
	if err := os.Mkdir(filepath.Join(root, "zz-again"), 0o755); err != nil {
		t.Fatal(err)
	}
	engine.self.Mounts = append(engine.self.Mounts, container.MountPoint{Type: mount.TypeBind, Source: "/host/state/diagnostics", Destination: filepath.Join(root, "zz-again"), RW: true})
	engine.mounts[filepath.Join(root, "zz-again")] = "builder_client_state"
	s, err = collector(engine).Collect(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if s.Filesystems[1].ID != diagnosticsHold {
		t.Fatalf("the filesystem id follows the Engine's mount order: %+v", s.Filesystems)
	}
	if source := sourceOf(s, SourceStatfs); source.State != Partial || source.Reason != "unreadable:tool_temporary_files" {
		t.Fatalf("statfs %+v", source)
	}
	files = categoryOf(t, s, CategoryStateFiles)
	if absent := itemOf(files, "tool_temporary_files"); absent == nil || absent.State != NotMeasured || absent.Bytes != nil || files.State != Partial {
		t.Fatalf("an unreadable mount %+v", files)
	}
	if again := itemOf(files, "builder_client_state"); again == nil || !again.Detail || again.Bytes != nil || again.Reason != "included_in:"+diagnosticsHold {
		t.Fatalf("a directory mounted twice is counted twice: %+v", files)
	}
}

func sourceOf(s Snapshot, id string) SourceState {
	for _, source := range s.Sources {
		if source.ID == id {
			return source
		}
	}
	return SourceState{}
}

// TestUnknownIsNeverZero lets the Engine's disk-usage call run out of its
// budget: the call is made once, every category it feeds is not measured
// with the reason, the image totals carry no numbers, and no category has
// bytes unless some part of it was measured.
func TestUnknownIsNeverZero(t *testing.T) {
	engine, _ := installationEngine(t)
	engine.diskWait = true
	c := collector(engine)
	c.Budget = 300 * time.Millisecond
	s, err := c.Collect(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if engine.diskCalls != 1 {
		t.Fatalf("disk usage was called %d times", engine.diskCalls)
	}
	if len(s.Categories) != len(categoryOrder) {
		t.Fatalf("categories %d", len(s.Categories))
	}
	for _, c := range s.Categories {
		// Every category has bytes exactly when some part was measured.
		if (c.Bytes == nil) != (c.State == NotMeasured) || c.State != Measured && c.Reason == "" {
			t.Errorf("%s: %+v", c.ID, c)
		}
		// The directory walks do not depend on the Engine's disk usage.
		if c.ID != CategoryStateFiles && c.ID != CategoryLogs && c.State != NotMeasured {
			t.Errorf("%s is not measured without disk usage: %+v", c.ID, c)
		}
	}
	if s.Images.State != NotMeasured || s.Images.LayersBytes != nil || s.Images.Count != nil {
		t.Errorf("images %+v", s.Images)
	}
}

// TestObjectsWithoutSizesAreNotZero: the Engine gave no size for any of the
// bot's objects. Its category has no bytes rather than a measured zero, and
// an item with some sizes known is the measured part.
func TestObjectsWithoutSizesAreNotZero(t *testing.T) {
	engine, _ := installationEngine(t)
	engine.disk.Containers.Items[4].SizeRw = -1 // bot
	engine.disk.Volumes.Items[5].UsageData = nil
	engine.disk.Images.Items[5].Size = -1
	engine.disk.Containers.Items[0].SizeRw = -1 // worker; the manager's is known
	s, err := collector(engine).Collect(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if companion := categoryOf(t, s, CategoryCompanion); companion.State != NotMeasured || companion.Bytes != nil || companion.Reason != ReasonSizeUnknown {
		t.Fatalf("companion %+v", companion)
	}
	service := categoryOf(t, s, CategoryService)
	if layers := itemOf(service, "writable_layers"); layers.State != Partial || *layers.Bytes != 200 || layers.Count != 2 || service.State != Partial {
		t.Fatalf("service %+v", service)
	}
}

// TestSharedLayersAreNotGuessed gives per-image sizes that exceed the
// Engine's total on a graph driver: the shared part is not derived from the
// difference.
func TestSharedLayersAreNotGuessed(t *testing.T) {
	engine, _ := installationEngine(t)
	engine.disk.Images.TotalSize = 1000
	s, err := collector(engine).Collect(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if c := categoryOf(t, s, CategorySharedData); c.State != NotMeasured || c.Bytes != nil {
		t.Fatalf("shared %+v", c)
	}
}

// TestContainerdImageSizesAreNotSplit: on containerd's image store an
// image's size includes content other images share, so even a sum that
// stays below the Engine's total does not make any part an image's own. The
// images category, measured only from images, has no bytes; a category with
// other measured parts keeps them as its measured part; V1's image keeps the
// Engine's size without a unique part.
func TestContainerdImageSizesAreNotSplit(t *testing.T) {
	engine, _ := installationEngine(t)
	engine.info.DriverStatus = [][2]string{{"driver-type", "io.containerd.snapshotter.v1"}}
	engine.disk.Images.TotalSize = 5000
	s, err := collector(engine).Collect(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if s.Engine.ImageStore != ImageStoreContainerd {
		t.Fatalf("engine %+v", s.Engine)
	}
	if shared := categoryOf(t, s, CategorySharedData); shared.State != NotMeasured || shared.Bytes != nil || shared.Reason != ReasonImageSizesOverlap {
		t.Fatalf("shared %+v", shared)
	}
	if images := categoryOf(t, s, CategoryImages); images.State != NotMeasured || images.Bytes != nil {
		t.Fatalf("images %+v", images)
	}
	// The writable layers and the role volume, without any image.
	if service := categoryOf(t, s, CategoryService); service.State != Partial || bytesOf(t, service) != 100+200+60 || service.Reason != ReasonImageSizesOverlap {
		t.Fatalf("service %+v", service)
	}
	if len(s.ImageSizes) != 1 || s.ImageSizes[0].SizeBytes != 700 || s.ImageSizes[0].UniqueBytes != nil {
		t.Fatalf("image sizes %+v", s.ImageSizes)
	}
	if *s.Images.LayersBytes != 5000 {
		t.Fatalf("totals %+v", s.Images)
	}
}

// TestUnknownOwnersAreNotForeign: without the worker's own compose project,
// or without the owner's settings, another compose project cannot be told
// from this installation or its companion; such objects are unattributed and
// "other" holds only what labels prove foreign, as its measured part.
func TestUnknownOwnersAreNotForeign(t *testing.T) {
	engine, _ := installationEngine(t)
	c := collector(engine)
	c.WorkerID = "unknown"
	s, err := c.Collect(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	other := categoryOf(t, s, CategoryOther)
	if other.State != Partial || other.Reason != ReasonWorkerUnknown || bytesOf(t, other) != 30000+60 {
		t.Fatalf("other %+v", other)
	}
	if service := categoryOf(t, s, CategoryService); service.State != NotMeasured && service.State != Partial {
		t.Fatalf("service %+v", service)
	}

	c = collector(engine)
	c.Inventory = fakeInventory{err: errors.New("settings unreadable")}
	s, err = c.Collect(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if companion := categoryOf(t, s, CategoryCompanion); companion.State != NotMeasured || companion.Reason != ReasonSettingsUnavailable {
		t.Fatalf("companion %+v", companion)
	}
	if other := categoryOf(t, s, CategoryOther); other.State != Partial || bytesOf(t, other) != 30000+60 {
		t.Fatalf("other %+v", other)
	}
	if item := itemOf(categoryOf(t, s, CategoryUnassigned), "writable_layers"); item == nil || *item.Bytes != 9+7000 {
		t.Fatalf("the bot is not foreign while the settings are unknown: %+v", item)
	}
}

// TestNoCompanionAndNoEngine covers a missing configuration and an Engine
// that cannot be identified.
func TestNoCompanionAndNoEngine(t *testing.T) {
	engine, _ := installationEngine(t)
	c := collector(engine)
	c.Inventory = fakeInventory{}
	s, err := c.Collect(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if companion := categoryOf(t, s, CategoryCompanion); companion.State != NotMeasured || companion.Reason != "no_companion_project_configured" {
		t.Fatalf("companion %+v", companion)
	}
	// Without the declaration the bot is another program on the Engine.
	if other := categoryOf(t, s, CategoryOther); bytesOf(t, other) != 30000+60+7000+8000+90 || other.State != Measured {
		t.Fatalf("other %+v", other)
	}
	engine.infoErr = errors.New("connection refused")
	if _, err := c.Collect(t.Context()); !errors.Is(err, ErrEngineUnavailable) {
		t.Fatalf("an unidentified Engine produced a snapshot: %v", err)
	}
}

// TestBuilderIsReadFromTheContainerList reads the bound builder from the
// containers already listed: BuildKit is asked only while the container runs,
// a binding of another Engine is not used, and an unreadable list is not
// taken as proof that the container is gone.
func TestBuilderIsReadFromTheContainerList(t *testing.T) {
	engine, _ := installationEngine(t)
	asked := 0
	c := collector(engine)
	c.Builder = boundBuilder(&asked)
	if s, _ := c.Collect(t.Context()); asked != 1 || itemOf(categoryOf(t, s, CategoryBuildCache), "builder_state") == nil {
		t.Fatalf("running builder asked %d times", asked)
	}
	engine.list[3].State = container.StateExited
	s, _ := c.Collect(t.Context())
	if records := itemOf(categoryOf(t, s, CategoryBuildCache), "builder_records"); asked != 1 || records == nil || records.Reason != "builder_stopped" {
		t.Fatalf("a stopped builder was asked (%d) or not reported: %+v", asked, records)
	}
	absent := boundBuilder(&asked)
	absent.binding.ContainerID = ""
	c.Builder = absent
	if s, _ := c.Collect(t.Context()); asked != 1 || categoryOf(t, s, CategoryBuildCache).Reason != "builder_container_absent" {
		t.Fatalf("an absent builder was asked (%d) or not reported: %+v", asked, categoryOf(t, s, CategoryBuildCache))
	}
	other := boundBuilder(&asked)
	other.binding.EngineID = "engine-b"
	c.Builder = other
	if s, _ := c.Collect(t.Context()); categoryOf(t, s, CategoryBuildCache).Reason != "builder_bound_to_another_engine" {
		t.Fatalf("build cache %+v", categoryOf(t, s, CategoryBuildCache))
	}
	o := &observation{info: system.Info{ID: "engine-a"}}
	if state := o.observeBuilder(t.Context(), boundBuilder(&asked)); state.Reason != ReasonContainersUnavailable || asked != 1 {
		t.Fatalf("unreadable list %+v", state)
	}
}

// TestEngineBuilderCacheIsSharedBuildCache measures an installation that
// builds with the Engine's own builder: the Engine's build cache is V1's
// build cache, shown as shared with every build on the Engine, and is no
// longer unattributed.
func TestEngineBuilderCacheIsSharedBuildCache(t *testing.T) {
	engine, _ := installationEngine(t)
	c := collector(engine)
	c.Builder = fakeBuilder{}
	s, err := c.Collect(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	cache := categoryOf(t, s, CategoryBuildCache)
	item := itemOf(cache, "engine_build_cache")
	if cache.State != Measured || item == nil || *item.Bytes != 77 || item.Reason != "shared_with_every_build_on_this_engine" {
		t.Fatalf("build cache %+v", cache)
	}
	if unattributed := categoryOf(t, s, CategoryUnassigned); itemOf(unattributed, "engine_build_cache") != nil {
		t.Fatalf("the Engine's build cache is still unattributed: %+v", unattributed)
	}
	if data, err := json.Marshal(assemble(&observation{now: time.Now})); err != nil || !strings.Contains(string(data), `"filesystems":[]`) {
		t.Fatalf("an empty filesystem list is not an array: %s %v", data, err)
	}
}
