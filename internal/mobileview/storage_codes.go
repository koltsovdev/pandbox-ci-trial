package mobileview

import "github.com/koltsovdev/pandbox/internal/storage"

const storageUnknown = "unknown"

// The names a device may receive, one by one: internal/storage also makes
// names of directories from their paths. A new kind of data reaches a device
// when it is added here.
var (
	storageCategoryIDs = codes(storage.CategoryService, storage.CategoryDatabase, storage.CategoryImages, storage.CategoryToolUnits,
		storage.CategorySandboxes, storage.CategoryBuildCache, storage.CategoryLogs, storage.CategoryStateFiles, storage.CategoryCompanion,
		storage.CategorySharedData, storage.CategoryUnassigned, storage.CategoryOther)

	storageItemIDs = codes(storage.ItemWritableLayers, storage.ItemSandboxVolumes, storage.ItemDeletedSandboxVolumes,
		storage.ItemContainerVolumes, storage.ItemServiceVolumes, storage.ItemVolumes, storage.ItemToolInstallations,
		storage.ItemPreparedImages, storage.ItemSandboxImages, storage.ItemBuilderImage, storage.ItemImages,
		storage.ItemSharedImageLayers, storage.ItemEngineBuildCache, storage.ItemBuilderState, storage.ItemBuilderRecords,
		storage.ItemBuilderRecordsReclaimable, storage.ItemDatabaseVolume, storage.ItemDatabaseStatistics,
		storage.ItemDatabaseData, storage.ItemDatabaseStorage, storage.ItemDatabaseIndexes, storage.ItemContainerLogs,
		storage.ItemDiagnostics, storage.ItemBuilderClientState, storage.ItemToolCache, storage.ItemToolTemporaryFiles,
		storage.ItemWorkerState)

	storageUsageIDs = codes(storage.UsageSandboxData, storage.UsageToolUnits, storage.UsageBuildCache,
		storage.UsagePreparedImages, storage.UsageImages, storage.UsageDatabase, storage.UsageOther)

	storageSources = codes(storage.SourceEngineInfo, storage.SourceEngineDisk, storage.SourceContainers, storage.SourceStatfs,
		storage.SourceDirectories, storage.SourceBuilder, storage.SourceDatabase, storage.SourceInventory)

	storageReasons = codes(storage.ReasonTimeBudget, storage.ReasonWorkerUnknown, storage.ReasonDiskUsageFailed,
		storage.ReasonContainersUnavailable, storage.ReasonSettingsUnavailable, storage.ReasonSizeUnknown,
		storage.ReasonImageSizesOverlap, storage.ReasonNotReportedByEngine, storage.ReasonImageSizesExceedTotal,
		storage.ReasonSharedBuildCache, storage.ReasonNoCompanionProject, storage.ReasonNoCompanionObjects,
		storage.ReasonNoSizeReported, storage.ReasonPartsNotMeasured, storage.ReasonRoundedBySource, storage.ReasonUnreadable,
		storage.ReasonDatabaseUnavailable, storage.ReasonDatabaseNotObserved, storage.ReasonExternalDatabase,
		storage.ReasonBuilderBindingInvalid, storage.ReasonBuilderOnOtherEngine, storage.ReasonBuilderContainerAbsent,
		storage.ReasonBuilderStopped, storage.ReasonBuilderDidNotAnswer, storage.ReasonBuilderTotalsUnreadable,
		storage.ReasonBuilderNotRunning, storage.ReasonBuilderNotObserved, storage.ReasonPreparedImagesUnknown,
		storage.ReasonUnreadableEntries, storage.ReasonEntryLimit, storage.ReasonFailed, storage.ReasonEngineUnavailable,
		storage.ReasonWaitingForWorker, storage.ReasonStabilizing, storage.ReasonCooldown,
		storage.ReasonMeasurementInProgress, storage.ReasonSandboxDiskInProgress)
)

func codes(names ...string) map[string]bool {
	set := make(map[string]bool, len(names))
	for _, name := range names {
		set[name] = true
	}
	return set
}
