package mobileview

import (
	"strings"
	"time"

	"github.com/koltsovdev/pandbox/internal/storage"
)

// Storage is where the disk space goes, as a device shows it: no Engine, no
// settings, no list of sources or disks, and no name made from a server path.
type Storage struct {
	Snapshot       *StorageSnapshot  `json:"snapshot"`
	Breakdown      *StorageBreakdown `json:"breakdown,omitempty"`
	BreakdownStale bool              `json:"breakdown_stale,omitempty"`
	Freshness      storage.Freshness `json:"freshness"`
	Refresh        storage.Refresh   `json:"refresh"`
}

type StorageSnapshot struct {
	Revision   int64               `json:"revision"`
	StartedAt  time.Time           `json:"started_at"`
	ObservedAt time.Time           `json:"observed_at"`
	DurationMS int64               `json:"duration_ms"`
	Categories []storage.Category  `json:"categories"`
	Images     storage.ImageTotals `json:"images"`
}

type StorageBreakdown struct {
	Revision   int64              `json:"revision"`
	ObservedAt time.Time          `json:"observed_at"`
	Categories []storage.Category `json:"categories"`
	Usage      *storage.DiskUsage `json:"usage,omitempty"`
}

func FromStorage(source storage.View) Storage {
	view := Storage{BreakdownStale: source.BreakdownStale, Freshness: source.Freshness, Refresh: source.Refresh}
	view.Refresh.Reason = storageReason(source.Refresh.Reason)
	if failure := source.Refresh.Failure; failure != nil {
		view.Refresh.Failure = &storage.Failure{Revision: failure.Revision, Reason: storageReason(failure.Reason), At: failure.At}
	}
	if s := source.Snapshot; s != nil {
		images := s.Images
		images.Reason = storageReason(images.Reason)
		view.Snapshot = &StorageSnapshot{Revision: s.Revision, StartedAt: s.StartedAt, ObservedAt: s.ObservedAt, DurationMS: s.DurationMS,
			Categories: storageCategories(s.Categories), Images: images}
	}
	if b := source.Breakdown; b != nil {
		view.Breakdown = &StorageBreakdown{Revision: b.Revision, ObservedAt: b.ObservedAt, Categories: storageCategories(b.Categories), Usage: storageUsage(b.Usage)}
	}
	return view
}

func storageCategories(source []storage.Category) []storage.Category {
	categories := []storage.Category{}
	for _, category := range source {
		if !storageCategoryIDs[category.ID] {
			continue
		}
		items := category.Items
		category.Reason, category.Items = storageReason(category.Reason), nil
		for _, item := range items {
			if !storageItemIDs[item.ID] {
				continue
			}
			item.Reason = storageReason(item.Reason)
			if !storageSources[item.Source] {
				item.Source = storageUnknown
			}
			category.Items = append(category.Items, item)
		}
		categories = append(categories, category)
	}
	return categories
}

func storageUsage(source *storage.DiskUsage) *storage.DiskUsage {
	if source == nil {
		return nil
	}
	usage := &storage.DiskUsage{Parts: []storage.DiskUsagePart{}, PreparedImages: source.PreparedImages}
	for _, part := range source.Parts {
		if storageUsageIDs[part.ID] {
			usage.Parts = append(usage.Parts, part)
		}
	}
	return usage
}

// storageReason keeps a known code. Some reasons end in the name of a
// directory, and one that is not standard is named by its path.
func storageReason(reason string) string {
	if reason == "" || storageReasons[reason] {
		return reason
	}
	if code, hold, ok := strings.Cut(reason, ":"); ok && code == storageIncludedIn && storageItemIDs[hold] {
		return reason
	}
	return storageUnknown
}
