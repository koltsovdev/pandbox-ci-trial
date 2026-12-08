package docker

import (
	"bufio"
	"context"
	"encoding/binary"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/containerd/errdefs"
	appRuntime "github.com/koltsovdev/pandbox/internal/runtime"
	containertypes "github.com/moby/moby/api/types/container"
	volumetypes "github.com/moby/moby/api/types/volume"
	"github.com/moby/moby/client"
)

type capacityProbeEngine struct {
	*ownerStorageEngine
	probes   map[string]client.ContainerCreateOptions
	measured []string
	options  client.ContainerCreateOptions
}

func (e *capacityProbeEngine) ContainerInspect(ctx context.Context, id string, options client.ContainerInspectOptions) (client.ContainerInspectResult, error) {
	if strings.Contains(id, "-retained-") {
		probe, ok := e.probes[id]
		if !ok {
			return client.ContainerInspectResult{}, errdefs.ErrNotFound
		}
		return client.ContainerInspectResult{Container: containertypes.InspectResponse{ID: id, Config: probe.Config}}, nil
	}
	return e.ownerStorageEngine.ContainerInspect(ctx, id, options)
}

func (e *capacityProbeEngine) ContainerCreate(_ context.Context, options client.ContainerCreateOptions) (client.ContainerCreateResult, error) {
	e.probes[options.Name] = options
	e.options = options
	e.measured = append(e.measured, options.HostConfig.Mounts[0].Source)
	return client.ContainerCreateResult{ID: options.Name}, nil
}

func (e *capacityProbeEngine) ContainerStart(context.Context, string, client.ContainerStartOptions) (client.ContainerStartResult, error) {
	return client.ContainerStartResult{}, nil
}
func (e *capacityProbeEngine) ContainerRemove(_ context.Context, id string, _ client.ContainerRemoveOptions) (client.ContainerRemoveResult, error) {
	delete(e.probes, id)
	return client.ContainerRemoveResult{}, nil
}
func (e *capacityProbeEngine) ExecCreate(context.Context, string, client.ExecCreateOptions) (client.ExecCreateResult, error) {
	return client.ExecCreateResult{ID: "capacity"}, nil
}
func (e *capacityProbeEngine) ExecAttach(context.Context, string, client.ExecAttachOptions) (client.ExecAttachResult, error) {
	local, remote := net.Pipe()
	go func() {
		defer remote.Close()
		payload := []byte("Filesystem 1024-blocks Used Available Capacity Mounted on\nvolume 2000000 1999999 1 100% /retained\n")
		header := make([]byte, 8)
		header[0] = 1
		binary.BigEndian.PutUint32(header[4:], uint32(len(payload)))
		_, _ = remote.Write(append(header, payload...))
	}()
	return client.ExecAttachResult{HijackedResponse: client.HijackedResponse{Conn: local, Reader: bufio.NewReader(local)}}, nil
}
func (e *capacityProbeEngine) ExecInspect(context.Context, string, client.ExecInspectOptions) (client.ExecInspectResult, error) {
	return client.ExecInspectResult{}, nil
}

func TestCapacityProbeSkipsMissingAndBlockedRetainedVolumes(t *testing.T) {
	for _, blocked := range []bool{false, true} {
		t.Run(map[bool]string{false: "next-volume", true: "next-manifest"}[blocked], func(t *testing.T) {
			runtime, base, store, identity := deletedFileFixture(t)
			if err := runtime.Delete(t.Context(), identity); err != nil {
				t.Fatal(err)
			}
			current := store.records[0]
			current.ImageID = "sha256:image"
			present := strings.Repeat("d", 64)
			base.volumes[present] = volumetypes.Volume{Name: present, Driver: "local", CreatedAt: "created"}
			older := current
			older.ID = "older"
			older.DeletedAt = current.DeletedAt.Add(-time.Hour)
			older.Volumes = []appRuntime.DisposableVolume{{Name: strings.Repeat("c", 64), CreatedAt: "missing"}, {Name: present, CreatedAt: "created"}}
			expected := present
			if blocked {
				older.Volumes[1].CreatedAt = "old-generation"
				expected = current.Volumes[0].Name
			}
			store.records = []appRuntime.DeletedFiles{older, current}
			engine := &capacityProbeEngine{ownerStorageEngine: base, probes: map[string]client.ContainerCreateOptions{}}
			runtime.engine = engine
			pressure, err := runtime.workspaceDiskPressure(t.Context())
			if err != nil || !pressure || len(engine.measured) != 1 || engine.measured[0] != expected {
				t.Fatalf("capacity was not measured: pressure=%v err=%v volumes=%v", pressure, err, engine.measured)
			}
			if len(engine.probes) != 0 || !engine.options.HostConfig.ReadonlyRootfs || engine.options.HostConfig.NetworkMode != "none" || !engine.options.HostConfig.Mounts[0].ReadOnly {
				t.Fatal("capacity helper leaked or could write user files")
			}
		})
	}
}

func TestMissingRetainedFilesDoNotPretendToMeasureCapacity(t *testing.T) {
	runtime, engine, store, identity := deletedFileFixture(t)
	if err := runtime.Delete(t.Context(), identity); err != nil {
		t.Fatal(err)
	}
	store.records[0].ImageID = "sha256:image"
	clear(engine.volumes)
	if pressure, err := runtime.workspaceDiskPressure(t.Context()); err == nil || pressure {
		t.Fatalf("unmeasured capacity: %v %v", pressure, err)
	}
}
