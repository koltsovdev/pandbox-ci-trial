package docker

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"strconv"
	"strings"
	"time"

	appRuntime "github.com/koltsovdev/pandbox/internal/runtime"
	"github.com/moby/moby/api/types/events"
	"github.com/moby/moby/client"
)

const (
	startEventBudget   = 500 * time.Millisecond
	startEventLookback = 30 * time.Second
	runningAgeRounding = 30 * time.Minute
)

func (r *Runtime) DiscoverResources(ctx context.Context) (appRuntime.ResourceInventory, error) {
	engine, ok := r.engine.(resourceEngine)
	if !ok {
		return appRuntime.ResourceInventory{}, errors.New("docker resource monitoring is unavailable")
	}
	info, err := engine.Info(ctx, client.InfoOptions{})
	if err != nil {
		return appRuntime.ResourceInventory{}, fmt.Errorf("read Docker capacity: %w", err)
	}
	listedAt := time.Now()
	listed, err := r.engine.ContainerList(ctx, client.ContainerListOptions{})
	if err != nil {
		return appRuntime.ResourceInventory{}, fmt.Errorf("list running containers: %w", err)
	}
	inventory := appRuntime.ResourceInventory{
		EngineID: info.Info.ID, CPUs: info.Info.NCPU, MemoryBytes: info.Info.MemTotal, ObservedAt: listedAt,
		Containers: make([]appRuntime.ResourceContainer, 0, len(listed.Items)),
	}
	starts := r.recentContainerStarts(ctx, listedAt)
	for _, item := range listed.Items {
		if item.State != "running" || r.poolParentContainer(item.Labels) {
			// The pool parent's usage is the sum of its sandboxes, which
			// are sampled themselves.
			continue
		}
		entry := appRuntime.ResourceContainer{ID: item.ID, Status: string(item.State)}
		if item.Labels[managedLabel] == "true" && item.Labels[installationLabel] == r.installationID {
			entry.SessionID = item.Labels[sessionLabel]
		}
		entry.Kind = r.resourceContainerKind(item.Labels, item.Image, entry.SessionID)
		if lower, upper := runningAgeBounds(item.Status); upper > 0 {
			entry.EarliestStart = listedAt.Add(-upper)
			entry.LatestStart = listedAt.Add(-lower)
		}
		entry.StartedAt = starts[item.ID]
		inventory.Containers = append(inventory.Containers, entry)
	}
	return inventory, nil
}

func (r *Runtime) resourceContainerKind(labels map[string]string, image, sessionID string) appRuntime.ResourceContainerKind {
	if sessionID != "" {
		return appRuntime.ResourceSandbox
	}
	if r.deploymentOwner != "" && labels["io.pandbox.install.managed"] == "true" &&
		labels["io.pandbox.install.project"] == r.deploymentOwner && labels["com.docker.compose.project"] == r.deploymentOwner {
		switch labels["com.docker.compose.service"] {
		case "pandbox":
			return appRuntime.ResourceManager
		case "mongo":
			return appRuntime.ResourceMongo
		}
	}
	if labels["io.pandbox.buildkit.owner"] != "" || strings.HasPrefix(image, "moby/buildkit:") || strings.HasPrefix(image, "moby/buildkit@") {
		return appRuntime.ResourceBuildKit
	}
	if strings.HasPrefix(image, "mongo:") || strings.HasPrefix(image, "mongo@") {
		return appRuntime.ResourceMongo
	}
	return ""
}

// The bounded event read identifies same-ID starts using the Engine clock.
// The list's running age and counter resets still catch churn when the daemon
// has already discarded an event or a short event read times out.
func (r *Runtime) recentContainerStarts(ctx context.Context, before time.Time) map[string]time.Time {
	engine, ok := r.engine.(interface {
		Events(context.Context, client.EventsListOptions) client.EventsResult
	})
	if !ok {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, startEventBudget)
	defer cancel()
	result := engine.Events(ctx, client.EventsListOptions{
		Since: before.Add(-startEventLookback).Format(time.RFC3339Nano), Until: before.Format(time.RFC3339Nano),
		Filters: make(client.Filters).Add("type", "container").Add("event", "start"),
	})
	starts := make(map[string]time.Time)
	for {
		select {
		case event, ok := <-result.Messages:
			if !ok {
				result.Messages = nil
				continue
			}
			if event.Action == events.ActionStart && event.TimeNano > 0 {
				at := time.Unix(0, event.TimeNano)
				if at.After(starts[event.Actor.ID]) {
					starts[event.Actor.ID] = at
				}
			}
		case err := <-result.Err:
			if err != nil && !errors.Is(err, io.EOF) {
				return nil
			}
			return starts
		case <-ctx.Done():
			return starts
		}
	}
}

// Docker's list response rounds the running lifetime and may append health.
func runningAgeBounds(status string) (lower, upper time.Duration) {
	age, ok := strings.CutPrefix(status, "Up ")
	if !ok {
		return 0, 0
	}
	age, _, _ = strings.Cut(age, " (")
	switch age {
	case "Less than a second":
		return 0, time.Second
	case "About a minute":
		return time.Minute, 2 * time.Minute
	case "About an hour":
		return time.Hour, 90 * time.Minute
	}
	parts := strings.Fields(age)
	if len(parts) != 2 {
		return 0, 0
	}
	count, err := strconv.Atoi(parts[0])
	if err != nil || count < 0 {
		return 0, 0
	}
	var unit time.Duration
	switch strings.TrimSuffix(parts[1], "s") {
	case "second":
		unit = time.Second
	case "minute":
		unit = time.Minute
	case "hour":
		unit = time.Hour
	case "day":
		unit = 24 * time.Hour
	case "week":
		unit = 7 * 24 * time.Hour
	case "month":
		unit = 30 * 24 * time.Hour
	case "year":
		unit = 365 * 24 * time.Hour
	}
	if unit == 0 || int64(count) > math.MaxInt64/int64(unit)-1 {
		return 0, 0
	}
	lower = time.Duration(count) * unit
	if unit >= time.Hour && unit < 365*24*time.Hour {
		lower -= runningAgeRounding
	}
	return max(lower, 0), time.Duration(count+1) * unit
}

func (r *Runtime) ReadResourceCounters(ctx context.Context, id string) (appRuntime.ResourceCounters, error) {
	engine, ok := r.engine.(resourceEngine)
	if !ok {
		return appRuntime.ResourceCounters{}, errors.New("docker resource monitoring is unavailable")
	}
	stats, err := readStats(ctx, engine, id, client.ContainerStatsOptions{})
	if err != nil || stats.Read.IsZero() {
		return appRuntime.ResourceCounters{}, err
	}
	if stats.ID != "" && stats.ID != id {
		return appRuntime.ResourceCounters{}, errors.New("stats returned for a different Docker container")
	}
	result := appRuntime.ResourceCounters{
		ReadAt: stats.Read, CPUTime: stats.CPUStats.CPUUsage.TotalUsage, SystemTime: stats.CPUStats.SystemUsage,
		HasCPU: stats.CPUStats.SystemUsage != 0 || stats.CPUStats.OnlineCPUs != 0 || stats.CPUStats.CPUUsage.TotalUsage != 0,
	}
	memory := stats.MemoryStats
	if memory.Usage != 0 || memory.Limit != 0 || len(memory.Stats) != 0 {
		result.MemoryBytes = &memory.Usage
	}
	return result, nil
}
