package resources

import (
	"context"
	"slices"
	"strings"
	"time"

	appRuntime "github.com/koltsovdev/pandbox/internal/runtime"
)

const incarnationReadBudget = time.Second

func (s *resourceSampler) runInventory(ctx context.Context) {
	ticker := time.NewTicker(inventoryPeriod)
	defer ticker.Stop()
	for {
		discoverCtx, cancel := context.WithTimeout(ctx, resourceDeadline)
		inventory, err := s.source.DiscoverResources(discoverCtx)
		cancel()
		if err == nil {
			s.resolveIncarnations(ctx, &inventory)
			s.replaceInventory(inventory, time.Now())
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func (s *resourceSampler) resolveIncarnations(ctx context.Context, inventory *appRuntime.ResourceInventory) {
	if s.incarnations == nil {
		return
	}
	ids := make([]string, 0, len(inventory.Containers))
	for _, container := range inventory.Containers {
		if container.SessionID != "" {
			ids = append(ids, container.SessionID)
		}
	}
	if len(ids) == 0 {
		return
	}
	readCtx, cancel := context.WithTimeout(ctx, incarnationReadBudget)
	defer cancel()
	readings, err := s.incarnations(readCtx, ids)
	if err != nil {
		return
	}
	for i := range inventory.Containers {
		container := &inventory.Containers[i]
		container.Incarnation = readings[container.SessionID]
	}
}

func (s *resourceSampler) replaceInventory(inventory appRuntime.ResourceInventory, now time.Time) {
	slices.SortFunc(inventory.Containers, func(a, b appRuntime.ResourceContainer) int {
		return strings.Compare(a.ID, b.ID)
	})
	s.mu.Lock()
	defer s.mu.Unlock()

	previous := s.containers
	if s.inventory.EngineID != inventory.EngineID {
		previous = nil
	}
	next := make(map[string]*containerReading, len(inventory.Containers))
	spacing := resourceSpacing(len(inventory.Containers))
	for index, container := range inventory.Containers {
		entry := previous[container.ID]
		if entry == nil || entry.container.SessionID != container.SessionID ||
			container.Incarnation != "" && entry.container.Incarnation != "" && entry.container.Incarnation != container.Incarnation ||
			!entry.dispatchedAt.IsZero() && container.EarliestStart.After(entry.dispatchedAt) ||
			!entry.baseline.ReadAt.IsZero() && container.StartedAt.After(entry.baseline.ReadAt) {
			entry = &containerReading{container: container, due: now.Add(time.Duration(index) * spacing)}
		} else if !entry.cpuBaseReadAt.IsZero() && container.StartedAt.After(entry.cpuBaseReadAt) ||
			!entry.cpuBaseDispatchAt.IsZero() && container.EarliestStart.After(entry.cpuBaseDispatchAt) {
			entry.cpuAt = time.Time{}
			entry.due = now
		}
		if container.Incarnation != "" {
			entry.container.Incarnation = container.Incarnation
		}
		if !container.StartedAt.IsZero() {
			entry.startedAt = container.StartedAt
		}
		entry.approximateStart = container.LatestStart
		next[container.ID] = entry
	}
	s.containers, s.inventory = next, inventory
}
