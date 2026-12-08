package storage

import (
	"context"
	"reflect"
	"slices"
	"testing"

	"github.com/koltsovdev/pandbox/internal/resources"
	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/volume"
	"github.com/moby/moby/client"
)

type statisticsDiskEngine struct{ disk client.DiskUsageResult }

func (e statisticsDiskEngine) SandboxDiskUsage(context.Context) (client.DiskUsageResult, error) {
	return e.disk, nil
}

func TestStatisticsSandboxUsageRejectsIncompleteDockerDetails(t *testing.T) {
	for _, test := range []struct {
		name string
		disk client.DiskUsageResult
	}{
		{"containers", client.DiskUsageResult{Containers: client.ContainersDiskUsage{TotalCount: 2, Items: []container.Summary{{SizeRw: 10}}}}},
		{"volumes", client.DiskUsageResult{Volumes: client.VolumesDiskUsage{TotalCount: 2, Items: []volume.Volume{{Name: "partial"}}}}},
	} {
		t.Run(test.name, func(t *testing.T) {
			probes := StatisticsProbes{Engine: statisticsDiskEngine{disk: test.disk}}
			observation, err := probes.SandboxUsage(t.Context())
			if err == nil || !reflect.DeepEqual(observation, resources.DiskObservation{}) {
				t.Fatalf("incomplete %s yielded an observation: %+v, %v", test.name, observation, err)
			}
		})
	}
}

func TestStatisticsDiskAttributesExclusiveVolumesOnce(t *testing.T) {
	labels := func(id string) map[string]string {
		return map[string]string{labelInstallation: "test", labelSession: id}
	}
	mounts := func(names ...string) []container.MountPoint {
		var result []container.MountPoint
		for _, name := range names {
			result = append(result, container.MountPoint{Type: "volume", Name: name})
		}
		return result
	}
	data := client.DiskUsageResult{
		Containers: client.ContainersDiskUsage{Items: []container.Summary{
			{Labels: labels("one"), SizeRw: 10, Mounts: mounts("exclusive", "shared", "driver", "missing")},
			{Labels: labels("one"), SizeRw: -1, Mounts: mounts("exclusive")},
			{Labels: labels("two"), SizeRw: 0, Mounts: mounts("shared")},
			{Labels: map[string]string{labelInstallation: "foreign", labelSession: "one"}, SizeRw: 222, Mounts: mounts("foreign")},
		}},
		Volumes: client.VolumesDiskUsage{Items: []volume.Volume{
			{Name: "exclusive", Driver: "local", UsageData: &volume.UsageData{Size: 20, RefCount: 2}},
			{Name: "shared", Driver: "local", UsageData: &volume.UsageData{Size: 50, RefCount: 2}},
			{Name: "driver", Driver: "third-party", UsageData: &volume.UsageData{Size: 90, RefCount: 1}},
			{Name: "foreign", Driver: "local", UsageData: &volume.UsageData{Size: 100, RefCount: 1}},
			{Name: "retained", Driver: "local", Labels: labels("one"), UsageData: &volume.UsageData{Size: 30}},
		}},
	}
	disk := sandboxDiskAttribution("test", data)
	if len(disk.Sandboxes) != 2 || disk.Shared.Bytes == nil || *disk.Shared.Bytes != 50 || disk.UnknownObjects != 3 {
		t.Fatalf("disk ownership = %+v", disk)
	}
	for _, row := range disk.Sandboxes {
		if row.Bytes == nil {
			t.Fatalf("missing measured bytes for %s", row.SandboxID)
		}
		if row.SandboxID == "one" && (*row.Bytes != 60 || row.UnknownObjects != 3) {
			t.Fatalf("exclusive bytes = %d, unknown = %d", *row.Bytes, row.UnknownObjects)
		}
		if row.SandboxID == "two" && (*row.Bytes != 0 || row.UnknownObjects != 0) {
			t.Fatalf("second sandbox = %+v", row)
		}
	}
}

func TestFullStorageMeasurementSuppliesSandboxDiskFromTheSameDockerResponse(t *testing.T) {
	engine, _ := installationEngine(t)
	for i := range engine.disk.Containers.Items {
		if engine.disk.Containers.Items[i].ID == "sandbox" {
			engine.disk.Containers.Items[i].Labels = labels(labelInstallation, testInstallation, labelSession, "live")
			engine.disk.Containers.Items[i].Mounts = []container.MountPoint{{Type: "volume", Name: "workspace-live"}}
		}
	}
	collector := collector(engine)
	snapshot, err := collector.Collect(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	point := snapshot.SandboxDisk
	source := sourceOf(snapshot, SourceEngineDisk)
	if engine.diskCalls != 1 || point == nil || point.Stream != resources.SandboxDiskStream || !point.At.Equal(source.ObservedAt) {
		t.Fatalf("full scan calls = %d, sandbox point = %+v, Docker source = %+v", engine.diskCalls, point, source)
	}
	if !slices.ContainsFunc(point.Sandboxes, func(row resources.SandboxDiskUsage) bool {
		return row.SandboxID == "live" && row.Bytes != nil && *row.Bytes == 1300
	}) {
		t.Fatalf("missing sandbox writable layer and local volume: %+v", point.Sandboxes)
	}
	engine.disk.Volumes.TotalCount = int64(len(engine.disk.Volumes.Items) + 1)
	snapshot, err = collector.Collect(t.Context())
	if err != nil || snapshot.SandboxDisk != nil {
		t.Fatalf("incomplete full scan yielded a sandbox point: %+v, %v", snapshot.SandboxDisk, err)
	}
}
