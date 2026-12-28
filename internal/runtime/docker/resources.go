package docker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"time"

	"github.com/containerd/errdefs"
	containertypes "github.com/moby/moby/api/types/container"
	"github.com/moby/moby/client"
	"golang.org/x/sync/errgroup"

	appRuntime "github.com/koltsovdev/pandbox/internal/runtime"
)

type resourceEngine interface {
	Info(context.Context, client.InfoOptions) (client.SystemInfoResult, error)
	ContainerStats(context.Context, string, client.ContainerStatsOptions) (client.ContainerStatsResult, error)
}

func (r *Runtime) ResourceSnapshot(ctx context.Context) (appRuntime.ResourceSnapshot, error) {
	engine, ok := r.engine.(resourceEngine)
	if !ok {
		return appRuntime.ResourceSnapshot{}, errors.New("docker resource monitoring is unavailable")
	}
	info, err := engine.Info(ctx, client.InfoOptions{})
	if err != nil {
		return appRuntime.ResourceSnapshot{}, fmt.Errorf("read Docker capacity: %w", err)
	}
	listed, err := r.engine.ContainerList(ctx, client.ContainerListOptions{All: false})
	if err != nil {
		return appRuntime.ResourceSnapshot{}, fmt.Errorf("list running containers: %w", err)
	}
	now := time.Now().UTC()
	snapshot := appRuntime.ResourceSnapshot{CapturedAt: now, TotalCPUs: info.Info.NCPU, TotalMemoryBytes: info.Info.MemTotal, Sessions: []appRuntime.SessionResources{}}
	type measurement struct {
		stats  containertypes.StatsResponse
		uptime int64
		valid  bool
	}
	measurements := make([]measurement, len(listed.Items))
	group, groupCtx := errgroup.WithContext(ctx)
	group.SetLimit(8)
	for index := range listed.Items {
		index := index
		if r.poolParentContainer(listed.Items[index].Labels) {
			// The parent's usage already includes every sandbox below it.
			continue
		}
		group.Go(func() error {
			item := listed.Items[index]
			stats, statsErr := readContainerStats(groupCtx, engine, item.ID)
			if errdefs.IsNotFound(statsErr) {
				return nil
			}
			if statsErr != nil {
				return statsErr
			}
			measurements[index] = measurement{stats: stats, valid: true}
			if item.Labels[managedLabel] != "true" || item.Labels[installationLabel] != r.installationID || item.Labels[sessionLabel] == "" {
				return nil
			}
			inspection, inspectErr := r.engine.ContainerInspect(groupCtx, item.ID, client.ContainerInspectOptions{})
			if errdefs.IsNotFound(inspectErr) {
				measurements[index].valid = false
				return nil
			}
			if inspectErr != nil {
				return fmt.Errorf("inspect managed container: %w", inspectErr)
			}
			if inspection.Container.State != nil {
				startedAt, parseErr := time.Parse(time.RFC3339Nano, inspection.Container.State.StartedAt)
				if parseErr == nil && startedAt.Before(now) {
					measurements[index].uptime = int64(now.Sub(startedAt).Seconds())
				}
			}
			return nil
		})
	}
	if err := group.Wait(); err != nil {
		return appRuntime.ResourceSnapshot{}, err
	}
	for index, item := range listed.Items {
		measurement := measurements[index]
		if !measurement.valid {
			continue
		}
		stats := measurement.stats
		cpu := cpuPercent(stats)
		snapshot.RunningContainersCPUPercent += cpu
		snapshot.RunningContainersMemoryBytes += stats.MemoryStats.Usage
		sessionID := item.Labels[sessionLabel]
		if item.Labels[managedLabel] != "true" || item.Labels[installationLabel] != r.installationID || sessionID == "" {
			continue
		}
		snapshot.Sessions = append(snapshot.Sessions, appRuntime.SessionResources{SessionID: sessionID, ContainerID: item.ID, CPUPercent: cpu, MemoryBytes: stats.MemoryStats.Usage, Status: string(item.State), UptimeSecond: measurement.uptime})
	}
	snapshot.RunningSessions = len(snapshot.Sessions)
	if snapshot.TotalCPUs > 0 {
		snapshot.RunningContainersCPUPercent = math.Min(100, snapshot.RunningContainersCPUPercent/float64(snapshot.TotalCPUs))
	}
	return snapshot, nil
}

func readContainerStats(ctx context.Context, engine resourceEngine, containerID string) (containertypes.StatsResponse, error) {
	return readStats(ctx, engine, containerID, client.ContainerStatsOptions{IncludePreviousSample: true})
}

func readStats(ctx context.Context, engine resourceEngine, containerID string, options client.ContainerStatsOptions) (containertypes.StatsResponse, error) {
	result, err := engine.ContainerStats(ctx, containerID, options)
	if err != nil {
		return containertypes.StatsResponse{}, fmt.Errorf("read container stats: %w", err)
	}
	defer result.Body.Close()
	var stats containertypes.StatsResponse
	if err := json.NewDecoder(result.Body).Decode(&stats); err != nil {
		return containertypes.StatsResponse{}, fmt.Errorf("decode container stats: %w", err)
	}
	return stats, nil
}

func cpuPercent(stats containertypes.StatsResponse) float64 {
	if stats.CPUStats.CPUUsage.TotalUsage <= stats.PreCPUStats.CPUUsage.TotalUsage || stats.CPUStats.SystemUsage <= stats.PreCPUStats.SystemUsage {
		return 0
	}
	cpuDelta := stats.CPUStats.CPUUsage.TotalUsage - stats.PreCPUStats.CPUUsage.TotalUsage
	systemDelta := stats.CPUStats.SystemUsage - stats.PreCPUStats.SystemUsage
	if cpuDelta == 0 || systemDelta == 0 {
		return 0
	}
	cpus := stats.CPUStats.OnlineCPUs
	if cpus == 0 {
		cpus = uint32(len(stats.CPUStats.CPUUsage.PercpuUsage))
	}
	return float64(cpuDelta) / float64(systemDelta) * float64(cpus) * 100
}
