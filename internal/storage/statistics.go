package storage

import (
	"context"
	"errors"

	"github.com/koltsovdev/pandbox/internal/resources"
	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/volume"
	"github.com/moby/moby/client"
)

// StatisticsProbes reads the two independent Disk streams. The worker runs the
// Engine call under the same admission loop as manual storage measurements.
type StatisticsProbes struct {
	Engine interface {
		SandboxDiskUsage(context.Context) (client.DiskUsageResult, error)
	}
	InstallationID string
}

func (p StatisticsProbes) FilesystemUsage() (resources.FilesystemUsage, error) {
	// The worker's root layer lives on the Engine's container filesystem.
	space, err := readFilesystemSpace("/")
	if err != nil {
		return resources.FilesystemUsage{}, err
	}
	return resources.FilesystemUsage{
		TotalBytes: space.total, UsedBytes: space.total - space.free,
		AvailableBytes: space.available,
	}, nil
}

func (p StatisticsProbes) SandboxUsage(ctx context.Context) (resources.DiskObservation, error) {
	disk, err := p.Engine.SandboxDiskUsage(ctx)
	if err != nil {
		return resources.DiskObservation{}, err
	}
	return sandboxDiskReading(p.InstallationID, disk)
}

func (o *observation) sandboxDiskPoint() *resources.DiskObservation {
	if o.installationID == "" {
		return nil
	}
	for _, source := range o.sources {
		if source.ID == SourceEngineDisk && source.State == Measured {
			reading, err := sandboxDiskReading(o.installationID, *o.disk)
			if err != nil {
				return nil
			}
			reading.At = source.ObservedAt
			return &reading
		}
	}
	return nil
}

func sandboxDiskReading(installation string, disk client.DiskUsageResult) (resources.DiskObservation, error) {
	if disk.Containers.TotalCount > int64(len(disk.Containers.Items)) || disk.Volumes.TotalCount > int64(len(disk.Volumes.Items)) {
		return resources.DiskObservation{}, errors.New("docker did not return complete container and volume details")
	}
	return sandboxDiskAttribution(installation, disk), nil
}

// sandboxVolumeUse tracks all mounts, including stopped and foreign
// containers. An empty owner identifies a container outside the installation.
type sandboxVolumeUse struct {
	owners map[string]bool
	mounts int
}

func sandboxDiskAttribution(installation string, disk client.DiskUsageResult) resources.DiskObservation {
	result := resources.DiskObservation{Stream: resources.SandboxDiskStream}
	bySandbox := map[string]*resources.AttributedUsage{}
	volumes := map[string]sandboxVolumeUse{}
	for _, summary := range disk.Containers.Items {
		id := scopedSandboxID(installation, summary.Labels)
		recordSandboxMounts(volumes, id, summary.Mounts)
		if id == "" {
			continue
		}
		bytes, _ := known(summary.SizeRw)
		if bytes == nil {
			result.UnknownObjects++
		}
		addAttributedUsage(bySandbox, id, bytes)
	}
	for _, v := range disk.Volumes.Items {
		use := volumes[v.Name]
		delete(volumes, v.Name)
		recordSandboxVolume(&result, bySandbox, sandboxVolumeOwners(installation, v, use), localVolumeBytes(v))
	}
	for _, use := range volumes {
		recordSandboxVolume(&result, bySandbox, use.owners, nil)
	}
	if result.Shared.Bytes == nil && result.Shared.UnknownObjects == 0 {
		result.Shared.Bytes = new(int64)
	}
	for id, usage := range bySandbox {
		result.Sandboxes = append(result.Sandboxes, resources.SandboxDiskUsage{SandboxID: id, AttributedUsage: *usage})
	}
	return result
}

func recordSandboxMounts(volumes map[string]sandboxVolumeUse, id string, mounts []container.MountPoint) {
	seen := map[string]bool{}
	for _, mount := range mounts {
		if mount.Type != "volume" || mount.Name == "" || seen[mount.Name] {
			continue
		}
		seen[mount.Name] = true
		use := volumes[mount.Name]
		use.addOwner(id)
		use.mounts++
		volumes[mount.Name] = use
	}
}

func sandboxVolumeOwners(installation string, v volume.Volume, use sandboxVolumeUse) map[string]bool {
	owner := scopedSandboxID(installation, v.Labels)
	// A label for a service or another installation is also a claim.
	if owner != "" || v.Labels[labelInstallation] != "" || v.Labels[labelArtifactOwner] != "" || v.Labels[labelComposeProject] != "" {
		use.addOwner(owner)
	}
	if v.UsageData != nil && v.UsageData.RefCount > int64(use.mounts) {
		use.addOwner("")
	}
	return use.owners
}

func (use *sandboxVolumeUse) addOwner(id string) {
	if use.owners == nil {
		use.owners = map[string]bool{}
	}
	use.owners[id] = true
}

func scopedSandboxID(installation string, labels map[string]string) string {
	if installation != "" && labels[labelInstallation] == installation {
		return labels[labelSession]
	}
	return ""
}

func localVolumeBytes(v volume.Volume) *int64 {
	if v.Driver != "local" || len(v.Options) != 0 || v.UsageData == nil {
		return nil
	}
	bytes, _ := known(v.UsageData.Size)
	return bytes
}

func recordSandboxVolume(result *resources.DiskObservation, bySandbox map[string]*resources.AttributedUsage, owners map[string]bool, bytes *int64) {
	for id := range owners {
		if id == "" {
			continue
		}
		if bytes == nil {
			result.UnknownObjects++
		}
		if len(owners) > 1 {
			addUsage(&result.Shared, bytes)
		} else {
			addAttributedUsage(bySandbox, id, bytes)
		}
		return
	}
}

func addAttributedUsage(bySandbox map[string]*resources.AttributedUsage, id string, bytes *int64) {
	usage := bySandbox[id]
	if usage == nil {
		usage = &resources.AttributedUsage{}
		bySandbox[id] = usage
	}
	addUsage(usage, bytes)
}

func addUsage(usage *resources.AttributedUsage, bytes *int64) {
	if bytes == nil {
		usage.UnknownObjects++
		return
	}
	if usage.Bytes == nil {
		usage.Bytes = new(int64)
	}
	*usage.Bytes += *bytes
}
