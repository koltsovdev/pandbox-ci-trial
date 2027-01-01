package mongodb

import (
	"context"
	"maps"
	"slices"
	"sort"
	"time"

	"github.com/koltsovdev/pandbox/internal/config"
	"github.com/koltsovdev/pandbox/internal/environment"
	"github.com/koltsovdev/pandbox/internal/tools"
)

const preparationDisplayLimit = config.ToolArtifactQueue

func (s *Store) PreparationStatus(ctx context.Context) (tools.PreparationStatus, error) {
	return s.PreparationStatusForCatalog(ctx, tools.ServiceConfig{})
}

func (s *Store) addPreparationUnits(ctx context.Context, result *tools.PreparationStatus, units map[string]tools.ToolUnitJob, demand map[string]environment.PreparationOrder, active map[string]bool) error {
	rows := make([]tools.ToolUnitJob, 0, len(units))
	var sources []string
	for _, unit := range units {
		if active[unit.Key] || unit.Status == tools.ArtifactReady || unit.Status == tools.ArtifactBuilding {
			continue
		}
		rows = append(rows, unit)
		if source := unit.AcquisitionSource(); source != "" {
			sources = append(sources, source)
		}
	}
	now := result.ObservedAt
	waits, err := s.toolUnitSourceWaits(ctx, sources, now)
	if err != nil {
		return err
	}
	slices.SortFunc(rows, func(a, b tools.ToolUnitJob) int {
		left, right := demand[a.Key], demand[b.Key]
		left.QueuedAt, right.QueuedAt = a.CreatedAt, b.CreatedAt
		return left.Compare(right)
	})
	position := 0
	for _, unit := range rows {
		item := tools.PreparationQueueItem{BuildKey: unit.Key, Component: unit.Input.Tool, Version: unit.Input.Version,
			Kind: "tool", State: "queued", Stage: unit.Stage, RetryAt: unit.NextAttempt}
		wait := waits[unit.AcquisitionSource()]
		switch {
		case unit.Status == tools.ArtifactFailed || result.WorkerState == "blocked":
			item.State = "blocked"
		case wait.Due.After(now) || item.RetryAt != nil && now.Before(*item.RetryAt):
			item.State = "retry"
			if item.RetryAt == nil || wait.Due.After(*item.RetryAt) {
				item.RetryAt = &wait.Due
			}
		case result.WorkerState == "ready" && unit.FrozenDigest != "":
			position++
			item.Position = position
		}
		addPreparationWait(result, item)
	}
	return nil
}

func (s *Store) PreparationStatusForCatalog(ctx context.Context, _ tools.ServiceConfig) (tools.PreparationStatus, error) {
	now := time.Now().UTC()
	pool, err := s.readPreparationPool(ctx)
	if err != nil {
		return tools.PreparationStatus{}, err
	}
	result := tools.PreparationStatus{ConfiguredConcurrency: tools.PreparationConcurrency, EffectiveConcurrency: pool.Effective, ConfiguredRevision: pool.ConfiguredRevision, EffectiveRevision: pool.EffectiveRevision, Revision: pool.Revision, ObservedAt: now, WorkerState: "ready"}
	result.Queue = &tools.PreparationQueue{Items: []tools.PreparationQueueItem{}}
	state, serviceImages, err := s.readWorkerObservation(ctx)
	if err != nil {
		return result, err
	}
	applyPreparationWorkerHealth(&result, pool, state, now)
	result.ServiceImages = tools.PublicServiceImages(serviceImages, state, now)
	jobs, activeKeys, _ := activePreparationReservations(pool, now)
	result.Jobs, result.ActiveCount = jobs, len(jobs)
	profiles, err := s.ListDesiredEnvironmentProfiles(ctx)
	if err != nil {
		return result, err
	}
	demand := tools.ToolUnitDemand(profiles)
	units, err := s.ListToolUnits(ctx, slices.Collect(maps.Keys(demand)))
	if err != nil {
		return result, err
	}
	artifacts, err := s.preparationArtifacts(ctx)
	if err != nil {
		return result, err
	}
	byKey := make(map[string]tools.Artifact, len(artifacts))
	for _, a := range artifacts {
		byKey[a.BuildKey] = a
		if !activeKeys[a.BuildKey] {
			addPreparationArtifact(&result, a, now)
		}
	}
	if err := s.addPreparationUnits(ctx, &result, units, demand, activeKeys); err != nil {
		return result, err
	}
	for _, slot := range result.Jobs {
		item := tools.PreparationQueueItem{Kind: "check"}
		if a, ok := byKey[slot.BuildKey]; ok && (slot.Kind != "build" || a.Generation == slot.Generation) {
			item = a.PreparationQueueItem()
		}
		if slot.Kind != "build" {
			item.Kind = "check"
		}
		if unit, exists := units[slot.BuildKey]; slot.Kind == "unit" && exists {
			item.Kind, item.Component, item.Version = "tool", unit.Input.Tool, unit.Input.Version
		}
		item.BuildKey, item.ProfileID = slot.BuildKey, slot.ProfileID
		item.State, item.Stage = "active", slot.Stage
		if !slot.StartedAt.IsZero() {
			item.StartedAt = &slot.StartedAt
		}
		item.RetryAt = nil
		if !now.Before(slot.LeaseUntil) && slot.Kind == "build" {
			item.Stage = "recovering"
		}
		result.Queue.Items = append(result.Queue.Items, item)
	}
	order := func(item tools.PreparationQueueItem) int {
		if item.State == "active" {
			return 0
		}
		if item.Position != 0 {
			return item.Position
		}
		return preparationDisplayLimit + 1
	}
	items := result.Queue.Items
	sort.SliceStable(items, func(i, j int) bool {
		a, b := items[i], items[j]
		if order(a) != order(b) {
			return order(a) < order(b)
		}
		return a.BuildKey+a.ProfileID < b.BuildKey+b.ProfileID
	})
	result.Queue.Omitted = max(0, len(items)-preparationDisplayLimit)
	result.Queue.Items = items[:min(len(items), preparationDisplayLimit)]
	waiting := tools.PreparationProfiles(profiles)
	for i := range result.Queue.Items {
		result.Queue.Items[i].ProfileIDs = waiting[result.Queue.Items[i].BuildKey]
	}
	if result.WorkerState == "ready" {
		available := max(0, min(tools.PreparationConcurrency, pool.Effective)-result.ActiveCount)
		result.AvailableCount = &available
	}
	return result, nil
}
