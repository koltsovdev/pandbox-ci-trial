package storage

import "time"

// DiskAccounting is the display projection of a usable Docker observation.
// It carries its original time even when a newer attempt was incomplete.
type DiskAccounting struct {
	EngineID   string     `bson:"engine_id" json:"-"`
	Revision   int64      `bson:"revision" json:"revision"`
	ObservedAt time.Time  `bson:"observed_at" json:"observed_at"`
	Categories []Category `bson:"categories" json:"categories"`
	Usage      *DiskUsage `bson:"usage,omitempty" json:"usage,omitempty"`
}

func (s *Snapshot) Accounting() *DiskAccounting {
	if s == nil || s.Engine.ID == "" || s.ObservedAt.IsZero() {
		return nil
	}
	var disk SourceState
	for _, source := range s.Sources {
		if source.ID == SourceEngineDisk {
			disk = source
			break
		}
	}
	if disk.State != Measured {
		return nil
	}
	result := &DiskAccounting{EngineID: s.Engine.ID, Revision: s.Revision, ObservedAt: disk.ObservedAt, Usage: s.DiskUsage}
	if result.ObservedAt.IsZero() {
		result.ObservedAt = s.ObservedAt
	}
	var sandboxes, images, cache bool
	for _, category := range s.Categories {
		switch category.ID {
		case CategorySandboxes:
			sandboxes = category.Bytes != nil
		case CategoryImages:
			// The containerd store does not separate shared content.
			images = category.Bytes != nil || s.Engine.ImageStore == ImageStoreContainerd && s.Images.LayersBytes != nil
		case CategoryBuildCache:
			cache = category.Bytes != nil
		case CategoryToolUnits, CategoryDatabase, CategoryLogs:
			// These also depend on other sources. Keep their individual states.
		default:
			continue
		}
		result.Categories = append(result.Categories, category)
	}
	if !sandboxes || !images || !cache {
		return nil
	}
	return result
}

// LatestAccounting only compares observations of the same Engine.
func LatestAccounting(engine string, candidates ...*DiskAccounting) *DiskAccounting {
	var latest *DiskAccounting
	for _, candidate := range candidates {
		if candidate != nil && candidate.EngineID == engine && (latest == nil || candidate.ObservedAt.After(latest.ObservedAt)) {
			latest = candidate
		}
	}
	return latest
}
