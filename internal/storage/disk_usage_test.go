package storage

import (
	"slices"
	"testing"

	"github.com/moby/moby/api/types/image"
	"github.com/opencontainers/image-spec/specs-go/v1"
)

func TestMeasuredDiskUsageKeepsSharedImageBytesInEngineTotal(t *testing.T) {
	for _, tc := range []struct {
		name, version, mediaType string
		containerd               bool
		exclusive                bool
	}{
		{name: "graph driver", exclusive: true},
		{name: "containerd before shared blob fix", containerd: true, version: "29.1.3", mediaType: v1.MediaTypeImageManifest},
		{name: "containerd with shared blob fix", containerd: true, version: "29.5.0", mediaType: v1.MediaTypeImageManifest, exclusive: true},
		{name: "containerd image index", containerd: true, version: "29.5.0", mediaType: v1.MediaTypeImageIndex},
	} {
		t.Run(tc.name, func(t *testing.T) {
			engine, _ := installationEngine(t)
			engine.version = tc.version
			if tc.containerd {
				engine.info.DriverStatus = [][2]string{{"driver-type", "io.containerd.snapshotter.v1"}}
			}
			for i := range engine.disk.Images.Items {
				img := &engine.disk.Images.Items[i]
				img.Descriptor = &v1.Descriptor{MediaType: tc.mediaType}
			}
			engine.disk.Images.Items = append(engine.disk.Images.Items, image.Summary{
				ID: "sha256:transient", Size: 400, SharedSize: 250, Descriptor: &v1.Descriptor{MediaType: tc.mediaType},
				Labels: labels(labelArtifactOwner, testInstallation, labelArtifactKey, "key"),
			})
			engine.disk.Images.TotalCount = int64(len(engine.disk.Images.Items))
			remote := volumeUsage("remote", 10_000, labels(labelInstallation, testInstallation, labelSession, "live"))
			remote.Options = map[string]string{"type": "nfs"}
			engine.disk.Volumes.Items = append(engine.disk.Volumes.Items, remote)
			snapshot, err := collector(engine).Collect(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			accounting := snapshot.Accounting()
			if accounting == nil || accounting.Usage == nil || accounting.Usage.PreparedImages == nil {
				t.Fatalf("missing composition: %+v", accounting)
			}
			usage := accounting.Usage
			prepared := usage.PreparedImages
			if prepared.Count != 2 || prepared.LargestBytes == nil || *prepared.LargestBytes != 700 {
				t.Fatalf("wrong prepared images: %+v", prepared)
			}
			want := []DiskUsagePart{{ID: "sandbox_data", Bytes: 1320}, {ID: "build_cache", Bytes: 50_082}}
			if tc.exclusive {
				if prepared.ExclusiveBytes == nil || *prepared.ExclusiveBytes != 550 {
					t.Fatalf("wrong exclusive prepared size: %+v", prepared)
				}
				want = append(want, DiskUsagePart{ID: "prepared_images", Bytes: 550}, DiskUsagePart{ID: "images", Bytes: 1450})
			} else {
				if prepared.ExclusiveBytes != nil {
					t.Fatalf("unsupported exclusive prepared size: %+v", prepared)
				}
				want = append(want, DiskUsagePart{ID: "images", Bytes: 2000})
			}
			want = append(want, DiskUsagePart{ID: "database", Bytes: 4000}, DiskUsagePart{ID: "other", Bytes: 45_371})
			if !slices.Equal(usage.Parts, want) {
				t.Fatalf("composition = %+v, want %+v", usage.Parts, want)
			}
		})
	}
}
