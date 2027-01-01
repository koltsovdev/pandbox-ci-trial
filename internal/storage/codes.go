package storage

// Item identifiers for standard measurements. Custom mounts may have other names.
const (
	ItemWritableLayers            = "writable_layers"
	ItemSandboxVolumes            = "sandbox_volumes"
	ItemDeletedSandboxVolumes     = "volumes_of_deleted_sandboxes"
	ItemContainerVolumes          = "container_volumes"
	ItemServiceVolumes            = "service_volumes"
	ItemVolumes                   = "volumes"
	ItemToolInstallations         = "tool_installations"
	ItemPreparedImages            = "prepared_images"
	ItemSandboxImages             = "sandbox_images"
	ItemBuilderImage              = "builder_image"
	ItemImages                    = "images"
	ItemSharedImageLayers         = "shared_image_layers"
	ItemEngineBuildCache          = "engine_build_cache"
	ItemBuilderState              = "builder_state"
	ItemBuilderRecords            = "builder_records"
	ItemBuilderRecordsReclaimable = "builder_records_reclaimable"
	ItemDatabaseVolume            = "database_volume"
	ItemDatabaseStatistics        = "database_statistics"
	ItemDatabaseData              = "database_data"
	ItemDatabaseStorage           = "database_storage"
	ItemDatabaseIndexes           = "database_indexes"
	ItemContainerLogs             = "container_logs"
	ItemDiagnostics               = "diagnostics"
	ItemBuilderClientState        = "builder_client_state"
	ItemToolCache                 = "tool_cache"
	ItemToolTemporaryFiles        = "tool_temporary_files"
	ItemWorkerState               = "worker_state"
)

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

// IncludedInPrefix precedes the name of the enclosing directory.
const IncludedInPrefix = "included_in:"

// Reasons reported by individual measurements and the worker.
const (
	ReasonNotReportedByEngine     = "not_reported_by_the_engine"
	ReasonImageSizesExceedTotal   = "per_image_accounting_exceeds_engine_total"
	ReasonSharedBuildCache        = "shared_with_every_build_on_this_engine"
	ReasonNoCompanionProject      = "no_companion_project_configured"
	ReasonNoCompanionObjects      = "companion_project_has_no_objects_on_this_engine"
	ReasonNoSizeReported          = "no_source_gave_a_size"
	ReasonPartsNotMeasured        = "some_parts_not_measured"
	ReasonRoundedBySource         = "rounded_by_source"
	ReasonUnreadable              = "unreadable"
	ReasonDatabaseUnavailable     = "database_unavailable"
	ReasonDatabaseNotObserved     = "database_not_observed"
	ReasonExternalDatabase        = "database_outside_this_engine"
	ReasonBuilderBindingInvalid   = "builder_binding_invalid"
	ReasonBuilderOnOtherEngine    = "builder_bound_to_another_engine"
	ReasonBuilderContainerAbsent  = "builder_container_absent"
	ReasonBuilderStopped          = "builder_stopped"
	ReasonBuilderDidNotAnswer     = "builder_did_not_answer"
	ReasonBuilderTotalsUnreadable = "builder_totals_unreadable"
	ReasonBuilderNotRunning       = "builder_not_running"
	ReasonBuilderNotObserved      = "builder_not_observed"
	ReasonPreparedImagesUnknown   = "prepared_images_unknown"
	ReasonUnreadableEntries       = "unreadable_entries"
	ReasonEntryLimit              = "entry_limit"
	ReasonFailed                  = "failed"
	ReasonEngineUnavailable       = "engine_unavailable"
	ReasonWaitingForWorker        = "waiting_for_worker"
	ReasonStabilizing             = "stabilizing"
	ReasonCooldown                = "cooldown"
	ReasonMeasurementInProgress   = "measurement_in_progress"
	ReasonSandboxDiskInProgress   = "sandbox_disk_in_progress"
)
