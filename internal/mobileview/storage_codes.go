package mobileview

import "github.com/koltsovdev/pandbox/internal/storage"

const (
	storageUnknown    = "unknown"
	storageIncludedIn = "included_in"
)

// The names a device may receive, one by one: internal/storage also makes
// names of directories from their paths. A new kind of data reaches a device
// when it is added here.
var (
	storageCategoryIDs = codes(storage.CategoryService, storage.CategoryDatabase, storage.CategoryImages, storage.CategoryToolUnits,
		storage.CategorySandboxes, storage.CategoryBuildCache, storage.CategoryLogs, storage.CategoryStateFiles, storage.CategoryCompanion,
		storage.CategorySharedData, storage.CategoryUnassigned, storage.CategoryOther)

	storageItemIDs = codes("writable_layers", "sandbox_volumes", "volumes_of_deleted_sandboxes", "container_volumes", "service_volumes", "volumes",
		"tool_installations", "prepared_images", "sandbox_images", "builder_image", "images", "shared_image_layers",
		"engine_build_cache", "builder_state", "builder_records", "builder_records_reclaimable",
		"database_volume", "database_statistics", "database_data", "database_storage", "database_indexes",
		"container_logs", "diagnostics", "builder_client_state", "tool_cache", "tool_temporary_files", "worker_state")

	storageUsageIDs = codes("sandbox_data", "tool_units", "build_cache", "prepared_images", "images", "database", "other")

	storageSources = codes(storage.SourceEngineInfo, storage.SourceEngineDisk, storage.SourceContainers, storage.SourceStatfs,
		storage.SourceDirectories, storage.SourceBuilder, storage.SourceDatabase, storage.SourceInventory)

	storageReasons = codes(storage.ReasonTimeBudget, storage.ReasonWorkerUnknown, storage.ReasonDiskUsageFailed, storage.ReasonContainersUnavailable,
		storage.ReasonSettingsUnavailable, storage.ReasonSizeUnknown, storage.ReasonImageSizesOverlap,
		"not_reported_by_the_engine", "per_image_accounting_exceeds_engine_total", "shared_with_every_build_on_this_engine",
		"no_companion_project_configured", "companion_project_has_no_objects_on_this_engine", "no_source_gave_a_size", "some_parts_not_measured",
		"rounded_by_source", "unreadable", "database_unavailable", "database_not_observed", "database_outside_this_engine",
		"builder_binding_invalid", "builder_bound_to_another_engine", "builder_container_absent", "builder_stopped", "builder_did_not_answer",
		"builder_totals_unreadable", "builder_not_running", "builder_not_observed", "prepared_images_unknown", "unreadable_entries", "entry_limit",
		"failed", "engine_unavailable",
		"waiting_for_worker", "stabilizing", "cooldown", "measurement_in_progress", "sandbox_disk_in_progress")
)

func codes(names ...string) map[string]bool {
	set := make(map[string]bool, len(names))
	for _, name := range names {
		set[name] = true
	}
	return set
}
