package storage

import (
	"math"
	"strings"

	"github.com/moby/moby/api/types/image"
	"github.com/opencontainers/image-spec/specs-go/v1"
	"golang.org/x/mod/semver"
)

// DiskUsage part identifiers. These partition the observed total independently
// of the categories used for attribution.
const (
	UsageSandboxData    = "sandbox_data"
	UsageToolUnits      = "tool_units"
	UsageBuildCache     = "build_cache"
	UsagePreparedImages = "prepared_images"
	UsageImages         = "images"
	UsageDatabase       = "database"
	UsageOther          = "other"
)

// DiskUsage partitions the observed Engine objects for display. Filesystem
// capacity comes from statfs and has its own timestamp and denominator.
type DiskUsage struct {
	Parts          []DiskUsagePart     `bson:"parts" json:"parts"`
	PreparedImages *PreparedImageUsage `bson:"prepared_images,omitempty" json:"prepared_images,omitempty"`
}

type DiskUsagePart struct {
	ID    string `bson:"id" json:"id"`
	Bytes int64  `bson:"bytes" json:"bytes"`
}

type PreparedImageUsage struct {
	Count          int    `bson:"count" json:"count"`
	LargestBytes   *int64 `bson:"largest_bytes,omitempty" json:"largest_bytes,omitempty"`
	ExclusiveBytes *int64 `bson:"exclusive_bytes,omitempty" json:"exclusive_bytes,omitempty"`
}

func measuredDiskUsage(o *observation, a *attribution, store string) *DiskUsage {
	totals := dockerObjectSizes(o, a)
	prepared := preparedImageUsage(o, a, store)
	imageTotal := o.disk.Images.TotalSize
	if prepared != nil && prepared.ExclusiveBytes != nil {
		totals[UsagePreparedImages] = *prepared.ExclusiveBytes
		imageTotal -= *prepared.ExclusiveBytes
	}
	totals[UsageImages] = imageTotal
	usage := &DiskUsage{Parts: []DiskUsagePart{}, PreparedImages: prepared}
	for _, id := range []string{UsageSandboxData, UsageToolUnits, UsageBuildCache, UsagePreparedImages, UsageImages, UsageDatabase, UsageOther} {
		if size := totals[id]; size > 0 {
			usage.Parts = append(usage.Parts, DiskUsagePart{ID: id, Bytes: size})
		}
	}
	return usage
}

func dockerObjectSizes(o *observation, a *attribution) map[string]int64 {
	result := map[string]int64{UsageBuildCache: max(0, o.disk.BuildCache.TotalSize)}
	for _, c := range o.disk.Containers.Items {
		category := a.category[c.ID]
		if category == "" {
			category = a.containerCategory(c)
		}
		result[diskUsageCategory(category)] += max(0, c.SizeRw)
	}
	for _, volume := range o.disk.Volumes.Items {
		if bytes := localVolumeBytes(volume); bytes != nil {
			category, _ := a.volume(volume)
			result[diskUsageCategory(category)] += *bytes
		}
	}
	return result
}

func diskUsageCategory(category string) string {
	switch category {
	case CategorySandboxes:
		return UsageSandboxData
	case CategoryToolUnits:
		return UsageToolUnits
	case CategoryBuildCache:
		return UsageBuildCache
	case CategoryDatabase:
		return UsageDatabase
	default:
		return UsageOther
	}
}

func preparedImageUsage(o *observation, a *attribution, store string) *PreparedImageUsage {
	result := &PreparedImageUsage{}
	seen := map[string]bool{}
	allExclusive := int64(len(o.disk.Images.Items)) == o.disk.Images.TotalCount
	var exclusive int64
	for _, img := range o.disk.Images.Items {
		if _, kind := a.image(img); kind != ItemPreparedImages || seen[img.ID] {
			continue
		}
		seen[img.ID] = true
		result.Count++
		if img.Size >= 0 && (result.LargestBytes == nil || img.Size > *result.LargestBytes) {
			result.LargestBytes = ptr(img.Size)
		}
		if bytes, ok := exclusiveImageBytes(img, store, o.serverVersion); !ok || bytes > math.MaxInt64-exclusive {
			allExclusive = false
		} else {
			exclusive += bytes
		}
	}
	if result.Count == 0 && (o.prepared == nil || !allExclusive) {
		return nil
	}
	if allExclusive && exclusive <= o.disk.Images.TotalSize {
		result.ExclusiveBytes = &exclusive
	}
	return result
}

func exclusiveImageBytes(img image.Summary, store, serverVersion string) (int64, bool) {
	if img.Size < 0 || img.SharedSize < 0 || img.SharedSize > img.Size {
		return 0, false
	}
	if store == ImageStoreContainerd {
		// Docker 29.5 added shared content blobs to SharedSize (moby/moby#52482).
		// An index's reported Size can also count content across its manifests.
		version := "v" + strings.TrimPrefix(serverVersion, "v")
		if !semver.IsValid(version) || semver.Compare(version, "v29.5.0") < 0 ||
			img.Descriptor == nil || !singleImageManifest(img.Descriptor.MediaType) {
			return 0, false
		}
	}
	return img.Size - img.SharedSize, true
}

func singleImageManifest(mediaType string) bool {
	return mediaType == v1.MediaTypeImageManifest || mediaType == "application/vnd.docker.distribution.manifest.v2+json"
}
