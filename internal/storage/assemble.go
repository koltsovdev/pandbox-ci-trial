package storage

import (
	"slices"
	"strings"
	"time"

	"github.com/koltsovdev/pandbox/internal/artifact"
	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/image"
	"github.com/moby/moby/api/types/system"
	"github.com/moby/moby/api/types/volume"
)

// Labels that establish ownership. A service name alone never does: V1 and a
// companion project may both have a service called "pandbox".
const (
	labelComposeProject = "com.docker.compose.project"
	labelComposeService = "com.docker.compose.service"
	labelInstallation   = "io.pandbox.installation-id"
	labelSession        = "io.pandbox.session-id"
	labelRole           = "io.pandbox.role"
	labelArtifactKey    = "io.pandbox.artifact-build-key"
	labelArtifactOwner  = "io.pandbox.artifact-owner"
	labelInstallProject = "io.pandbox.install.project"
	labelCIExecution    = "io.pandbox.ci.execution"
)

// StandardMounts are the worker's mount destinations in the standard
// delivery and what they hold.
var StandardMounts = map[string]string{
	"/var/lib/pandbox/diagnostics": "diagnostics",
	"/var/lib/pandbox/buildx":      "builder_client_state",
	"/var/cache/pandbox":           "tool_cache",
	"/var/tmp/pandbox":             "tool_temporary_files",
	"/run/pandbox-worker":          "worker_state",
}

const diagnosticsHold = "diagnostics"

func (o *observation) holdsOf(path string) string {
	if path == "/" {
		return "engine_container_storage"
	}
	mounts := o.mounts
	if mounts == nil {
		mounts = StandardMounts
	}
	if hold := mounts[path]; hold != "" {
		return hold
	}
	return "mount:" + path
}

// attribution decides the category of each Docker object from verified
// identity: the worker's own compose project, the installation's labels, the
// builder binding, V1's records of its images and the declared companions.
type attribution struct {
	o             *observation
	project       string
	category      map[string]string
	imageCategory map[string]string
	// databaseVolume is the data volume of the installation's own database.
	databaseVolume string
}

func newAttribution(o *observation) *attribution {
	a := &attribution{o: o, category: map[string]string{}, imageCategory: map[string]string{}}
	if o.self != nil && o.self.Config != nil {
		a.project = o.self.Config.Labels[labelComposeProject]
	}
	for _, c := range o.containers {
		category := a.containerCategory(c)
		a.category[c.ID] = category
		for _, m := range c.Mounts {
			if m.Type == "volume" && m.Name != "" && category == CategoryService && c.Labels[labelComposeService] == "mongo" && m.Destination == "/data/db" {
				a.databaseVolume = m.Name
			}
		}
		if c.ImageID != "" {
			candidate := imageCategoryFor(category)
			if current := a.imageCategory[c.ImageID]; current == "" || imagePriority(candidate) < imagePriority(current) {
				a.imageCategory[c.ImageID] = candidate
			}
		}
	}
	return a
}

// ownersUnknown says why another compose project cannot be told apart from
// this installation or its companions: the worker's own project or the
// owner's settings were not read.
func (o *observation) ownersUnknown() string {
	switch {
	case o.self == nil:
		return ReasonWorkerUnknown
	case !o.inventoryOK:
		return ReasonSettingsUnavailable
	}
	return ""
}

func (a *attribution) companion(labels map[string]string) bool {
	project := labels[labelComposeProject]
	return project != "" && slices.Contains(a.o.companions, project)
}

func (a *attribution) builderContainer(id string) bool {
	return a.o.builder != nil && id != "" && id == a.o.builder.ContainerID
}

func (a *attribution) registryContainer(id string) bool {
	return a.o.builder != nil && id != "" && id == a.o.builder.RegistryContainerID
}

func (a *attribution) containerCategory(c container.Summary) string {
	labels := c.Labels
	switch {
	case a.project != "" && labels[labelComposeProject] == a.project:
		return CategoryService
	case a.builderContainer(c.ID):
		return CategoryBuildCache
	case a.registryContainer(c.ID):
		return CategoryService
	case a.o.installationID != "" && labels[labelInstallation] == a.o.installationID:
		if scopedSandboxID(a.o.installationID, labels) != "" {
			return CategorySandboxes
		}
		return CategoryService
	case a.o.installationID != "" && labels[labelArtifactOwner] == a.o.installationID:
		return CategoryImages
	case a.companion(labels):
		return CategoryCompanion
	case a.foreign(labels):
		return CategoryOther
	}
	return CategoryUnassigned
}

// foreign reports an object whose labels establish another owner: another
// Pandbox installation, a CI job or another compose project. A compose
// project proves another owner only while this installation's own project
// and its companions are known.
func (a *attribution) foreign(labels map[string]string) bool {
	if labels[labelInstallation] != "" || labels[labelInstallProject] != "" || labels[labelCIExecution] != "" || labels[labelArtifactOwner] != "" {
		return true
	}
	return labels[labelComposeProject] != "" && a.o.ownersUnknown() == ""
}

// imagePrecedence decides the category of an image that containers of
// several owners use, independently of the Engine's list order: this
// installation first, then its companions, then others.
var imagePrecedence = []string{CategoryService, CategoryImages, CategoryBuildCache, CategoryCompanion, CategoryOther, CategoryUnassigned}

func imagePriority(category string) int {
	if i := slices.Index(imagePrecedence, category); i >= 0 {
		return i
	}
	return len(imagePrecedence)
}

func imageCategoryFor(containerCategory string) string {
	switch containerCategory {
	case CategorySandboxes, CategoryImages:
		return CategoryImages
	}
	return containerCategory
}

func (a *attribution) volume(v volume.Volume) (string, string) {
	labels := v.Labels
	switch {
	case a.o.builder != nil && v.Name == a.o.builder.StateVolume && v.Name != "":
		return CategoryBuildCache, "builder_state"
	case v.Name == a.databaseVolume && v.Name != "":
		return CategoryDatabase, "database_volume"
	case a.project != "" && labels[labelComposeProject] == a.project:
		return CategoryService, "service_volumes"
	case a.o.installationID != "" && labels[labelInstallation] == a.o.installationID:
		if labels[labelRole] == artifact.ToolUnitVolumeRole && labels[artifact.ToolUnitVolumeLabel] != "" {
			return CategoryToolUnits, "tool_installations"
		}
		if session := scopedSandboxID(a.o.installationID, labels); session != "" {
			if a.o.liveSessions != nil && !a.o.liveSessions[session] {
				return CategorySandboxes, "volumes_of_deleted_sandboxes"
			}
			return CategorySandboxes, "sandbox_volumes"
		}
		if role := labels[labelRole]; role != "" {
			return CategoryService, "volumes:" + role
		}
		return CategoryService, "service_volumes"
	case a.companion(labels):
		return CategoryCompanion, "volumes"
	}
	// An unlabeled volume belongs to the container that mounts it.
	for _, c := range a.o.containers {
		for _, m := range c.Mounts {
			if m.Type == "volume" && m.Name == v.Name {
				if category := a.category[c.ID]; category != CategoryUnassigned {
					return category, "container_volumes"
				}
			}
		}
	}
	if a.foreign(labels) {
		return CategoryOther, "volumes"
	}
	return CategoryUnassigned, "volumes"
}

func (a *attribution) image(i image.Summary) (string, string) {
	switch {
	case a.o.prepared[i.ID] || a.o.installationID != "" && i.Labels[labelArtifactOwner] == a.o.installationID && i.Labels[labelArtifactKey] != "":
		return CategoryImages, "prepared_images"
	}
	switch category := a.imageCategory[i.ID]; category {
	case "", CategoryUnassigned:
	case CategoryImages:
		return category, "sandbox_images"
	case CategoryBuildCache:
		return category, "builder_image"
	default:
		return category, "images"
	}
	if a.foreign(i.Labels) {
		return CategoryOther, "images"
	}
	return CategoryUnassigned, "images"
}

// tally accumulates one category's items by id.
type tally struct {
	items   map[string]*Item
	unknown map[string]int
	order   []string
}

// addObject counts one Docker object of the Engine's disk usage. A nil size
// is unknown, with its reason: an item without any known size has no bytes.
func (t *tally) addObject(id string, bytes *int64, reason string, observed time.Time) {
	if t.items == nil {
		t.items, t.unknown = map[string]*Item{}, map[string]int{}
	}
	item := t.items[id]
	if item == nil {
		item = &Item{ID: id, Kind: KindObjects, Source: SourceEngineDisk, ObservedAt: observed}
		t.items[id] = item
		t.order = append(t.order, id)
	}
	item.Count++
	if bytes == nil {
		t.unknown[id]++
		item.Reason = first(item.Reason, reason)
	} else {
		item.Bytes = ptr(value(item.Bytes) + *bytes)
	}
	switch {
	case item.Bytes == nil:
		item.State = NotMeasured
	case t.unknown[id] > 0:
		item.State = Partial
	default:
		item.State = Measured
	}
}

func (t *tally) set(item Item) {
	if t.items == nil {
		t.items, t.unknown = map[string]*Item{}, map[string]int{}
	}
	if _, ok := t.items[item.ID]; !ok {
		t.order = append(t.order, item.ID)
	}
	copied := item
	t.items[item.ID] = &copied
}

func (t *tally) list() []Item {
	var items []Item
	for _, id := range t.order {
		items = append(items, *t.items[id])
	}
	return items
}

func ptr[T any](v T) *T { return &v }

func value(p *int64) int64 {
	if p == nil {
		return 0
	}
	return *p
}

// known returns a Docker size, which the Engine reports as negative when it
// did not compute it.
func known(size int64) (*int64, string) {
	if size < 0 {
		return nil, ReasonSizeUnknown
	}
	return &size, ""
}

// imageStore reads which image store the Engine uses from what it reports
// of its storage driver, not from its platform or version.
func imageStore(info system.Info) string {
	for _, status := range info.DriverStatus {
		if status[0] == "driver-type" && strings.HasPrefix(status[1], "io.containerd.snapshotter") {
			return ImageStoreContainerd
		}
	}
	return ImageStoreGraphDriver
}

// assemble turns one observation into a snapshot.
func assemble(o *observation) Snapshot {
	observedAt := o.now().UTC()
	s := Snapshot{StartedAt: o.started, ObservedAt: observedAt, DurationMS: observedAt.Sub(o.started).Milliseconds(), Sources: o.sources}
	s.Engine = Engine{ID: o.info.ID, ServerVersion: o.serverVersion, APIVersion: o.apiVersion, OSType: o.info.OSType, OperatingSystem: o.info.OperatingSystem, Architecture: o.info.Architecture, StorageDriver: o.info.Driver, ImageStore: imageStore(o.info), LoggingDriver: o.info.LoggingDriver}
	s.Filesystems = filesystems(o)
	a := newAttribution(o)
	tallies := map[string]*tally{}
	for _, id := range categoryOrder {
		tallies[id] = &tally{}
	}
	if o.disk != nil {
		s.ImageSizes = diskObjects(o, a, s.Engine.ImageStore, observedAt, tallies)
		s.DiskUsage = measuredDiskUsage(o, a, s.Engine.ImageStore)
		s.SandboxDisk = o.sandboxDiskPoint()
		s.Images = ImageTotals{State: Measured, LayersBytes: ptr(o.disk.Images.TotalSize), Count: ptr(len(o.disk.Images.Items))}
	} else {
		s.Images = ImageTotals{State: NotMeasured, Reason: first(o.diskReason, ReasonDiskUsageFailed)}
	}
	builderDetail(o, tallies[CategoryBuildCache])
	databaseDetail(o, a, tallies[CategoryDatabase])
	walkItems(o, tallies[CategoryStateFiles], tallies[CategoryLogs])
	// Container logs are kept by the Engine, which does not report their size;
	// their contents are never read to measure them.
	tallies[CategoryLogs].set(Item{ID: "container_logs", State: NotMeasured, Kind: KindFiles, Source: SourceEngineDisk, Reason: "not_reported_by_the_engine", ObservedAt: observedAt})

	for _, id := range categoryOrder {
		s.Categories = append(s.Categories, category(o, id, tallies[id]))
	}
	return s
}

// diskObjects counts the Engine's disk usage into the categories and returns
// the sizes of V1's prepared images.
func diskObjects(o *observation, a *attribution, store string, observed time.Time, tallies map[string]*tally) []ImageSize {
	for _, c := range o.disk.Containers.Items {
		category := a.category[c.ID]
		if category == "" {
			category = a.containerCategory(c)
		}
		bytes, reason := known(c.SizeRw)
		tallies[category].addObject("writable_layers", bytes, reason, observed)
	}
	for _, v := range o.disk.Volumes.Items {
		category, item := a.volume(v)
		bytes, reason := (*int64)(nil), ReasonSizeUnknown
		if v.UsageData != nil {
			bytes, reason = known(v.UsageData.Size)
		}
		tallies[category].addObject(item, bytes, reason, observed)
	}
	var sizes []ImageSize
	var unique int64
	uniqueKnown := store == ImageStoreGraphDriver
	for _, i := range o.disk.Images.Items {
		category, item := a.image(i)
		// On a graph driver an image's size less its shared size is the
		// content only it uses. On containerd's store both include content
		// other images share, so no own part is derived.
		own, reason := (*int64)(nil), ReasonImageSizesOverlap
		if store == ImageStoreGraphDriver {
			own, reason = known(i.Size - i.SharedSize)
			if i.Size < 0 || i.SharedSize < 0 {
				own, reason = nil, ReasonSizeUnknown
			}
		}
		if own == nil {
			uniqueKnown = false
		} else {
			unique += *own
		}
		tallies[category].addObject(item, own, reason, observed)
		if category == CategoryImages && i.Size >= 0 && len(sizes) < imageSizeLimit {
			sizes = append(sizes, ImageSize{ImageID: i.ID, SizeBytes: i.Size, UniqueBytes: own, Containers: i.Containers})
		}
	}
	// Content used by several images is counted once. The Engine's total less
	// every image's own content is that shared part only when the accounting
	// separates own content and adds up.
	shared := Item{ID: "shared_image_layers", State: NotMeasured, Kind: KindObjects, Source: SourceEngineDisk, ObservedAt: observed}
	switch {
	case store == ImageStoreContainerd:
		shared.Reason = ReasonImageSizesOverlap
	case !uniqueKnown:
		shared.Reason = ReasonSizeUnknown
	case unique > o.disk.Images.TotalSize:
		shared.Reason = "per_image_accounting_exceeds_engine_total"
	default:
		shared.State, shared.Bytes = Measured, ptr(o.disk.Images.TotalSize-unique)
	}
	tallies[CategorySharedData].set(shared)
	// The Engine's build cache belongs to every build on the Engine. When V1
	// builds with the Engine's own builder it is V1's build cache too,
	// shared; otherwise its owner is not established.
	cache := o.disk.BuildCache
	engineCache := Item{ID: "engine_build_cache", State: Measured, Bytes: ptr(cache.TotalSize), Kind: KindObjects, Count: int(cache.TotalCount), Source: SourceEngineDisk, ObservedAt: observed}
	if o.builder != nil && o.builder.EngineBuilder {
		engineCache.Reason = "shared_with_every_build_on_this_engine"
		tallies[CategoryBuildCache].set(engineCache)
	} else if cache.TotalCount > 0 || cache.TotalSize > 0 {
		tallies[CategoryUnassigned].set(engineCache)
	}
	return sizes
}

const imageSizeLimit = 500

var categoryOrder = []string{CategoryService, CategoryDatabase, CategoryImages, CategoryToolUnits, CategorySandboxes, CategoryBuildCache, CategoryLogs, CategoryStateFiles, CategoryCompanion, CategorySharedData, CategoryUnassigned, CategoryOther}

// category derives a category's state and its measured bytes from items of
// its main kind. Detail items describe the same space and are never added;
// an item without bytes adds nothing and leaves the category incomplete.
func category(o *observation, id string, t *tally) Category {
	c := Category{ID: id, Kind: mainKind(id), Items: t.list()}
	var total int64
	measured, unknown := 0, 0
	reason := ""
	for _, item := range c.Items {
		if item.Detail || item.Kind != c.Kind {
			continue
		}
		if item.Bytes != nil && (item.State == Measured || item.State == Partial) {
			total += *item.Bytes
			measured++
		}
		if item.State != Measured && item.State != NotStored {
			unknown++
			reason = first(reason, item.Reason)
		}
	}
	missing := missingSource(o, id)
	switch {
	case id == CategoryCompanion && !o.inventoryOK:
		c.State, c.Reason = NotMeasured, ReasonSettingsUnavailable
	case id == CategoryCompanion && len(o.companions) == 0:
		c.State, c.Reason = NotMeasured, "no_companion_project_configured"
	case measured == 0 && missing != "":
		c.State, c.Reason = NotMeasured, missing
	case measured == 0 && unknown > 0:
		c.State, c.Reason = NotMeasured, first(reason, "no_source_gave_a_size")
	case measured == 0 && id == CategoryCompanion:
		c.State, c.Reason = NotMeasured, "companion_project_has_no_objects_on_this_engine"
	case unknown > 0 || missing != "":
		c.State, c.Reason, c.Bytes = Partial, first(missing, reason, "some_parts_not_measured"), &total
	default:
		c.State, c.Bytes = Measured, &total
	}
	return c
}

func mainKind(id string) string {
	switch id {
	case CategoryStateFiles, CategoryLogs:
		return KindFiles
	}
	return KindObjects
}

// missingSource names the source whose absence leaves a category incomplete.
func missingSource(o *observation, id string) string {
	switch id {
	case CategoryStateFiles:
		if o.self == nil {
			return ReasonWorkerUnknown
		}
		return ""
	case CategoryLogs:
		return ""
	}
	switch {
	case !o.containersOK:
		return ReasonContainersUnavailable
	case o.disk == nil:
		return first(o.diskReason, ReasonDiskUsageFailed)
	case id == CategoryService && o.self == nil:
		return ReasonWorkerUnknown
	case id == CategoryOther:
		return o.ownersUnknown()
	case id == CategoryBuildCache && o.builder == nil:
		return "builder_not_observed"
	case id == CategoryBuildCache && o.builder.Reason != "":
		return o.builder.Reason
	case id == CategoryImages && o.prepared == nil:
		return "prepared_images_unknown"
	}
	return ""
}

func builderDetail(o *observation, t *tally) {
	if o.builder == nil {
		return
	}
	b := o.builder
	switch {
	case b.Reason != "" || b.EngineBuilder:
		return
	case b.RecordsBytes != nil:
		t.set(Item{ID: "builder_records", State: Measured, Bytes: b.RecordsBytes, Kind: KindBuilder, Detail: true, Source: SourceBuilder, Reason: "rounded_by_source", ObservedAt: o.now().UTC()})
		if b.ReclaimableBytes != nil {
			t.set(Item{ID: "builder_records_reclaimable", State: Measured, Bytes: b.ReclaimableBytes, Kind: KindBuilder, Detail: true, Source: SourceBuilder, Reason: "rounded_by_source", ObservedAt: o.now().UTC()})
		}
	default:
		t.set(Item{ID: "builder_records", State: NotMeasured, Kind: KindBuilder, Detail: true, Source: SourceBuilder, Reason: first(b.RecordsReason, "builder_not_running"), ObservedAt: o.now().UTC()})
	}
}

func databaseDetail(o *observation, a *attribution, t *tally) {
	if o.database == nil {
		t.set(Item{ID: "database_statistics", State: NotMeasured, Kind: KindDatabase, Detail: true, Source: SourceDatabase, Reason: first(o.databaseReason, "database_not_observed"), ObservedAt: o.now().UTC()})
		return
	}
	for _, v := range []struct {
		id    string
		bytes int64
	}{{"database_data", o.database.DataBytes}, {"database_storage", o.database.StorageBytes}, {"database_indexes", o.database.IndexBytes}} {
		t.set(Item{ID: v.id, State: Measured, Bytes: ptr(v.bytes), Kind: KindDatabase, Detail: true, Source: SourceDatabase, ObservedAt: o.now().UTC()})
	}
	if o.disk != nil && o.containersOK && o.self != nil && a.databaseVolume == "" {
		t.set(Item{ID: "database_volume", State: NotMeasured, Kind: KindObjects, Source: SourceEngineDisk, Reason: "database_outside_this_engine", ObservedAt: o.now().UTC()})
	}
}

// walkItems reports the directory walks. Diagnostics belong to the logs
// category; a directory another walk covers is a detail without bytes.
func walkItems(o *observation, state, logs *tally) {
	for _, m := range o.workerMounts() {
		w, ok := o.walks[m.Destination]
		target := state
		if o.holdsOf(m.Destination) == diagnosticsHold {
			target = logs
		}
		item := Item{ID: o.holdsOf(m.Destination), Kind: KindFiles, Source: SourceDirectories, ObservedAt: w.observed}
		switch {
		case w.within != "":
			item.State, item.Detail, item.Reason = NotMeasured, true, "included_in:"+o.holdsOf(w.within)
		case !ok || w.observed.IsZero():
			item.State, item.Reason = NotMeasured, ReasonTimeBudget
		case w.err != nil:
			item.State, item.Reason = NotMeasured, "unreadable"
		default:
			item.Bytes, item.State = ptr(w.result.bytes), Measured
			if w.result.partial != "" {
				item.State, item.Reason = Partial, w.result.partial
			}
		}
		target.set(item)
	}
}

// filesystems groups statfs results by the device observed in the worker's
// own mount namespace, in mount destination order, so a group keeps its id
// between snapshots. The worker's root is never merged with a bind mount:
// its device is the overlay's own, so equal numbers prove nothing. The
// database server's view is a separate filesystem of another context. A
// path whose statfs failed is named by the statfs source's reason.
func filesystems(o *observation) []Filesystem {
	result := []Filesystem{}
	byDevice := map[uint64]int{}
	for _, f := range o.filesystems {
		if f.err != nil {
			continue
		}
		hold := o.holdsOf(f.path)
		if !f.hostRoot {
			if index, ok := byDevice[f.device]; ok {
				result[index].Holds = append(result[index].Holds, hold)
				continue
			}
		}
		fs := Filesystem{ID: hold, Holds: []string{hold}, TotalBytes: f.space.total, FreeBytes: ptr(f.space.free), AvailableBytes: f.space.available, Source: SourceStatfs, ObservedAt: f.observed}
		if f.hostRoot {
			fs.Note = "measured_through_the_worker_container_layer"
		} else {
			byDevice[f.device] = len(result)
		}
		result = append(result, fs)
	}
	if o.database != nil && o.database.FSTotalBytes > 0 {
		fs := Filesystem{ID: "database_data", Holds: []string{"database_data"}, TotalBytes: o.database.FSTotalBytes, AvailableBytes: o.database.FSTotalBytes - o.database.FSUsedBytes, Source: SourceDatabase, ObservedAt: o.now().UTC(), Note: "measured_by_the_database_server"}
		result = append(result, fs)
	}
	return result
}

func first(values ...string) string {
	for _, v := range values {
		if strings.TrimSpace(v) != "" {
			return v
		}
	}
	return ""
}
