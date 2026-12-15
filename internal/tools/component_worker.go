package tools

import (
	"context"
	"errors"
	"log/slog"
	"maps"
	"slices"
	"time"

	"github.com/koltsovdev/pandbox/internal/environment"
)

func (w *Worker) claimComponent(ctx context.Context) (ComponentCatalog, bool, error) {
	repository, ok := w.repository.(ComponentCatalogWorkerRepository)
	if !ok {
		return ComponentCatalog{}, false, errors.New("component catalog repository is unavailable")
	}
	// Rotate the first source on every slot, so a large Docker Hub scan cannot
	// starve tools or npm while it repeatedly checkpoints pages.
	kinds := []string{"tools", "services", "browser"}
	for offset := range len(kinds) {
		kind := kinds[(w.catalogSourceCursor+offset)%len(kinds)]
		claim, claimed, err := repository.ClaimComponentCatalog(ctx, w.id, w.config.Service.ComponentKey(kind, "").Source, w.now().UTC(), CatalogLease)
		if err != nil {
			return claim, false, err
		}
		if claimed {
			w.catalogSourceCursor = (w.catalogSourceCursor + offset + 1) % len(kinds)
			return claim, true, nil
		}
	}
	return ComponentCatalog{}, false, nil
}

func (w *Worker) discoverComponent(ctx context.Context, claim ComponentCatalog) {
	repository := w.repository.(ComponentCatalogWorkerRepository)
	limit := CatalogChunkTimeout
	if w.config.DiscoveryTimeout > 0 && w.config.DiscoveryTimeout < limit {
		limit = w.config.DiscoveryTimeout
	}
	discovery, stop := context.WithTimeout(ctx, limit)
	defer stop()
	trace := &catalogTrace{started: time.Now(), diagnostic: CatalogDiagnostic{CatalogID: claim.ID, Generation: claim.Refresh.Generation, Component: claim.Key.Kind + ":" + claim.Key.ID, Attempt: claim.Refresh.Attempts, Failures: claim.Refresh.Failures, Deadline: claim.Refresh.Deadline, NextAttemptAt: claim.Refresh.NextAttemptAt}}
	discovery = context.WithValue(discovery, catalogTraceKey{}, trace)
	started := w.now().UTC()
	logCatalogAttemptStarted(claim)
	chunk, err := w.componentChunk(discovery, claim, started)
	trace.diagnostic.Context = catalogContextState(discovery)
	trace.diagnostic.ParentContext = catalogContextState(ctx)
	trace.diagnostic.RemainingMS = catalogRemaining(discovery)
	trace.diagnostic.DurationMS = time.Since(trace.started).Milliseconds()
	if err == nil && claim.Refresh.Continuation.Exact != "" {
		found := false
		for _, releases := range [][]ComponentRelease{chunk.Releases, chunk.Continuation.Releases} {
			for _, r := range releases {
				found = found || r.Version == claim.Refresh.Continuation.Exact
			}
		}
		if !found {
			chunk.Complete = false
			err = metadataError(claim.Key, chunk.Continuation.Page, "invalid_metadata", false)
		}
	}
	if err != nil {
		failure := catalogFailure(err, claim.Key, w.now().UTC())
		trace.diagnostic.Operation = failure.Operation
		failure.Diagnostic = trace.snapshot()
		chunk.Failure = &failure
	}
	if ctx.Err() != nil {
		logCatalogDiagnostic(trace)
		return
	} // lease recovery preserves the logical operation
	// Commit successful pages together with a failure if a final alias check
	// failed. Only this CAS publishes catalog/recommendation authority; immutable
	// core records use insert-only identities and carry no readiness/admission.
	logCatalogDiagnostic(trace)
	applied, storeErr := repository.PublishComponentCatalogChunk(ctx, claim, chunk, w.now().UTC())
	publication := "stale"
	if storeErr != nil {
		publication = "unknown"
	} else if applied {
		publication = "applied"
	}
	snapshotRevision := claim.Revision
	var nextRetryAt *time.Time
	if applied && storeErr == nil {
		if state, readErr := repository.ReadComponentCatalog(ctx, claim.Key); readErr == nil {
			snapshotRevision = state.Revision
			nextRetryAt = state.Refresh.NextAttemptAt
		}
	}

	projection := catalogLogProjection{claim: claim, chunk: chunk, sourceErr: err, started: started, finished: w.now(), revision: snapshotRevision, nextRetryAt: nextRetryAt, publication: publication}
	projection.result()
	projection.publish(storeErr, applied)
}

func (w *Worker) componentChunk(ctx context.Context, c ComponentCatalog, now time.Time) (CatalogChunk, error) {
	if pending := c.Refresh.Continuation.PendingCore; pending != nil {
		out := CatalogChunk{Continuation: c.Refresh.Continuation}
		if err := w.repository.PublishCoreMetadata(ctx, c.Key.ID, pending.Releases); err != nil {
			return out, err
		}
		out.Continuation.PendingCore = nil
		out.Latest = pending.Latest
		out.Complete = true
		return out, nil
	}

	switch c.Key.Kind {
	case "services":
		source, ok := w.config.ServiceImages.(CatalogDiscoverer)
		if !ok {
			return CatalogChunk{}, errors.New("service catalog adapter unavailable")
		}
		return source.DiscoverComponentChunk(ctx, c, now)
	case "browser":
		source, ok := w.config.Browser.(CatalogDiscoverer)
		if !ok {
			return CatalogChunk{}, errors.New("browser catalog adapter unavailable")
		}
		return source.DiscoverComponentChunk(ctx, c, now)
	case "tools":
		if w.config.Mise == nil {
			return CatalogChunk{}, errors.New("mise catalog adapter unavailable")
		}
		repo, ok := w.repository.(interface {
			MiseRegistry(context.Context) (MiseRegistryState, error)
		})
		if !ok {
			return CatalogChunk{}, errors.New("mise registry unavailable")
		}
		registry, err := repo.MiseRegistry(ctx)
		if err != nil {
			return CatalogChunk{}, discoveryError("registry.read", "storage_read_failed", err, true)
		}
		id := c.Key.ID
		if id == "gitlab-cli" {
			id = "glab"
		}
		var entry MiseRegistryEntry
		for _, candidate := range registry.Entries {
			if candidate.ID == id {
				entry = candidate
				break
			}
		}
		if entry.Backend == "" || entry.Unavailable != "" {
			return CatalogChunk{}, metadataError(c.Key, 0, "invalid_metadata", false)
		}
		snapshot, err := w.config.Mise.Versions(ctx, entry)
		if err != nil {
			return CatalogChunk{}, err
		}
		releases := make([]ComponentRelease, 0, len(snapshot.Versions))
		for _, version := range snapshot.Versions {
			releases = append(releases, ComponentRelease{Version: version.Version, Backend: entry.Backend, SourceIdentity: entry.Backend + "@" + version.Version})
		}
		releases, err = MergeComponentReleases(nil, releases)
		if err != nil {
			return CatalogChunk{}, metadataError(c.Key, 1, "catalog_incomplete", false)
		}
		chunk := CatalogChunk{Releases: releases, Continuation: CatalogContinuation{Page: 1, ScanComplete: true, Releases: releases}, Complete: true}
		for _, release := range releases {
			if release.Version == snapshot.Latest {
				chunk.Latest = &ComponentLatest{Release: release, ObservedAt: now, ValidUntil: now.Add(CatalogObservationTTL)}
				break
			}
		}
		if chunk.Latest == nil {
			return chunk, metadataError(c.Key, 1, "invalid_metadata", false)
		}
		for _, provider := range w.providers {
			if provider.Tool() == c.Key.ID {
				core, _, err := provider.Discover(ctx)
				if err != nil {
					chunk.Complete = false
					chunk.Latest = nil
					return chunk, err
				}
				found := false
				for _, release := range core {
					found = found || release.Version == chunk.Latest.Release.Version && release.Unavailable == ""
				}
				if !found {
					chunk.Latest = nil
					chunk.Complete = false
					return chunk, metadataError(c.Key, 1, "invalid_metadata", false)
				}
				for i := range chunk.Releases {
					for _, record := range core {
						if record.Version == chunk.Releases[i].Version {
							chunk.Releases[i].SourceIdentity = record.SourceIdentity
							chunk.Releases[i].SourceURL = record.SourceURL
							chunk.Releases[i].Integrity = record.Integrity
							break
						}
					}
				}
				for _, record := range chunk.Releases {
					if record.Version == chunk.Latest.Release.Version {
						chunk.Latest.Release = record
						break
					}
				}
				chunk.Continuation.Releases = chunk.Releases
				chunk.Continuation.PendingCore = &CorePublication{Releases: core, Latest: chunk.Latest}
				chunk.Latest = nil
				chunk.Complete = false
			}
		}
		return chunk, nil
	}
	return CatalogChunk{}, metadataError(c.Key, 0, "invalid_metadata", false)
}

type environmentProfileWorkerRepository interface {
	ListDesiredEnvironmentProfiles(context.Context) ([]environment.Profile, error)
	MarkEnvironmentRetryScheduledCAS(context.Context, string, int64, int64, string, time.Time) (bool, error)
}

func (w *Worker) reconcileComponentProfiles(ctx context.Context, foreground bool) error {
	if !w.config.UnitVolumes {
		return nil
	}
	repository, ok := w.repository.(environmentProfileWorkerRepository)
	if !ok {
		return nil
	}
	catalog, ok := w.repository.(ComponentCatalogRepository)
	if !ok {
		return preparationError("repository_unavailable", preparationStageListing, "", nil)
	}
	profiles, err := repository.ListDesiredEnvironmentProfiles(ctx)
	if err != nil {
		return preparationStoreError(preparationStageListing, "", err)
	}
	var unitPass unitProfilePass
	unitPass.base.Verification, unitPass.base.ABI, err = w.builder.(unitBuilder).toolUnitBase(ctx, w.config.Service.BaseImage)
	if err != nil {
		if ctx.Err() != nil {
			return err
		}
		return preparationError("unit_base_unavailable", preparationStageUnitBase, "", err)
	}
	keys := map[string]struct{}{}
	for _, profile := range profiles {
		if desired := profile.UnitDesired; desired != nil && desired.Composition != nil {
			for _, key := range desired.Composition.Keys {
				keys[key] = struct{}{}
			}
		}
	}
	unitPass.rows, err = w.repository.(unitProfileRepository).ListToolUnits(ctx, slices.Collect(maps.Keys(keys)))
	if err != nil {
		return preparationStoreError(preparationStageListing, "", err)
	}
	unitPass.ensured = map[string]bool{}
	observedCatalogs := make(map[string]ComponentCatalog)
	for _, profile := range profiles {
		isForeground := !profile.PreparationOrder().RequestedAt.IsZero()
		if isForeground != foreground || preparationBackingOff(profile, w.now()) {
			continue
		}
		pins, shipped, err := DefaultFirstTarget(profile, w.config.Service)
		if err != nil {
			// A broken build: no discovery and no writes for Default. Its
			// projection shows the same error to the owner.
			if w.defaultPinsReported.CompareAndSwap(false, true) {
				slog.Error("shipped Default tool pins cannot be used", "event", "default_pins_invalid", "profile", profile.ID, "error", err)
			}
			continue
		}
		states := map[string]ComponentCatalog{}
		collect := func(kind, id string, selector environment.Selector) error {
			key := w.config.Service.ComponentKey(kind, id)
			catalogID := key.StorageID()
			state, observed := observedCatalogs[catalogID]
			if !observed {
				loaded, err := catalog.ReadComponentCatalog(ctx, key)
				if err != nil && !errors.Is(err, ErrComponentCatalogAbsent) {
					return preparationStoreError(preparationStageResolving, kind+":"+id, err)
				}
				state = loaded
				observedCatalogs[catalogID] = state
			}
			present := false
			for _, release := range state.Releases {
				if release.Version == selector.Version {
					present = true
					break
				}
			}
			needs := !state.Fresh(w.now()) || selector.Kind == environment.SelectExact && !present
			if needs {
				request := CatalogRequest{Action: "ensure"}
				observation := state.ForSelector(selector)
				if selector.Kind == environment.SelectLatest && observation.Refresh.ScheduledRefreshDue(w.now()) {
					request.Action, request.ExpectedGeneration = "refresh", observation.Refresh.Generation
				}
				if observed, ok := profile.RetryCatalogGenerations[kind+":"+id]; profile.RetryRequested && ok && observed == observation.Refresh.Generation && observation.Refresh.Phase == CatalogFailed {
					request.Action = "retry"
					request.ExpectedGeneration = profile.RetryCatalogGenerations[kind+":"+id]
				}
				if selector.Kind == environment.SelectExact && !present {
					request.Exact = selector.Version
				}
				requested, err := catalog.RequestComponentCatalog(ctx, key, request, w.now().UTC())
				delete(observedCatalogs, catalogID)
				if err != nil {
					return preparationStoreError(preparationStageResolving, kind+":"+id, err)
				}
				state = requested
			}
			states[kind+":"+id] = state.ForSelector(selector)
			return nil
		}
		// resolveProfile reports whether the attempt recorded its target (or
		// found it recorded); a pending catalog is no outcome.
		resolveProfile := func() (bool, error) {
			if shipped {
				bounded, stop := context.WithTimeout(ctx, 4*time.Minute)
				defer stop()
				return w.reconcileShippedDefault(bounded, profile, pins, &unitPass)
			}
			definition := profile.TargetDefinition()
			for _, choice := range definition.Tools {
				if err := collect("tools", choice.ID, choice.Selector); err != nil {
					return false, err
				}
			}
			for _, choice := range definition.Services {
				if err := collect("services", choice.ID, choice.Selector); err != nil {
					return false, err
				}
			}
			if browser := definition.Browser; browser != nil {
				if err := collect("browser", browser.ID, browser.Selector); err != nil {
					return false, err
				}
			}
			// Catalog Retry joins newer work, but a stale accepted intent must
			// not permanently suppress Retry when that newer generation fails.
			if profile.RetryRequested && len(profile.RetryCatalogGenerations) > 0 && profile.RetryArtifactGeneration == 0 && profile.RetryWorkFence == 0 {
				consumed := true
				for identity, generation := range profile.RetryCatalogGenerations {
					current, exists := states[identity]
					if !exists || current.Refresh.Generation == generation && current.Refresh.Phase == CatalogFailed {
						consumed = false
						break
					}
				}
				if consumed {
					// The store fences on the target's fingerprint. A legacy
					// profile can still carry only the Desired one, and an empty
					// fingerprint would require Desired to be absent.
					fingerprint := ""
					if profile.UnitDesired != nil {
						fingerprint = profile.UnitDesired.EnvironmentFingerprint
					} else if profile.Desired != nil {
						fingerprint = profile.Desired.EnvironmentFingerprint
					}
					applied, err := repository.MarkEnvironmentRetryScheduledCAS(ctx, profile.ID, profile.Revision, profile.RetrySequence, fingerprint, w.now().UTC())
					if err != nil || !applied {
						return false, preparationStoreError(preparationStageRetry, "", err)
					}
					profile.RetryRequested = false
				}
			}
			bounded, stop := context.WithTimeout(ctx, 4*time.Minute)
			defer stop()
			return w.reconcileToolComposition(bounded, profile, states, &unitPass)
		}
		recorded, err := resolveProfile()
		w.finishPreparationAttempt(ctx, profile, recorded, err)

	}
	return nil
}

func profilePreparationFailureLogAttrs(err error) []any {
	attrs := []any{}
	var classified *ClassifiedError
	if errors.As(err, &classified) {
		attrs = append(attrs, "error_code", classified.Code, "failure_class", classified.Class, "stage", classified.Stage)
	}
	var mise *MiseCommandError
	if errors.As(err, &mise) {
		attrs = append(attrs, "mise_stage", mise.Stage)
		if mise.Backend != "" {
			attrs = append(attrs, "backend", mise.Backend)
		}
		attrs = append(attrs, miseFailureLogAttrs(err)...)
		if mise.Stage == "lock" {
			attrs = append(attrs, "mise_failure_kind", mise.Kind)
			if mise.HTTPStatus != 0 {
				attrs = append(attrs, "http_status", mise.HTTPStatus)
			}
			if mise.LockIssue != "" {
				attrs = append(attrs, "mise_lock_issue", mise.LockIssue)
			}
		}
	}
	return attrs
}
