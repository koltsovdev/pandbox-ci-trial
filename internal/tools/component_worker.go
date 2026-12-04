package tools

import (
	"context"
	"errors"
	"github.com/koltsovdev/pandbox/internal/preparetrace"
	"log/slog"
	"sync"
	"time"

	"github.com/koltsovdev/pandbox/internal/environment"
)

// Metadata occupies two bounded slots in the existing refresh loop. Mongo's
// partial unique source-owner index additionally caps a source across workers.
func (w *Worker) runComponentRefreshLoop(ctx context.Context) {
	ctx, cancel := context.WithCancel(ctx)
	var jobs sync.WaitGroup
	done := make(chan struct{}, 2)
	profileDone := make(chan struct{}, 1)
	profileActive := false
	nextProfile := time.Time{}
	active := 0
	defer func() { cancel(); jobs.Wait() }()
	ticker := time.NewTicker(w.config.PollEvery)
	defer ticker.Stop()
	nextRegistry := time.Time{}
	for {
		now := w.now().UTC()
		if !now.Before(nextRegistry) {
			refreshCtx, stop := context.WithTimeout(ctx, CatalogHTTPTimeout)
			err := w.Refresh(refreshCtx)
			stop()
			w.recordObservations(ctx, w.condition(err, w.now().UTC(), w.config.RefreshEvery+30*time.Second), nil, nil)
			if err != nil && !errors.Is(err, context.Canceled) {
				slog.Warn("component registry refresh failed", "error", err)
			}
			nextRegistry = now.Add(w.config.RefreshEvery)
			if err != nil {
				nextRegistry = now.Add(10 * time.Second)
			} else {
				// The existing refresh cadence also collects images whose last
				// root went away, for example a deleted session.
				w.requestRetention(ctx, "catalog_refresh")
			}
		}
		if !profileActive && !now.Before(nextProfile) {
			profileActive = true
			jobs.Add(1)
			go func() {
				defer jobs.Done()
				if err := w.reconcileCoreArtifacts(ctx); err != nil {
					slog.Debug("core artifact admission waiting", "error", err)
				}
				if err := w.reconcileComponentProfiles(ctx); err != nil && !errors.Is(err, context.Canceled) {
					slog.Warn("profile reconciliation failed", "error", err)
				}
				profileDone <- struct{}{}
			}()
		}

		if err := w.completeRequestedReconcile(ctx); err != nil && !errors.Is(err, ErrCatalogUnavailable) {
			slog.Debug("core reconcile waiting for catalog", "error", err)
		}
		for active < 2 {
			claim, ok, err := w.claimComponent(ctx)
			if err != nil {
				slog.Warn("component claim failed", "error", err)
				break
			}
			if !ok {
				break
			}
			active++
			jobs.Add(1)
			go func() { defer jobs.Done(); w.discoverComponent(ctx, claim); done <- struct{}{} }()
		}
		select {
		case <-ctx.Done():
			return
		case <-done:
			active--
		case <-profileDone:
			profileActive = false
			nextProfile = w.now().Add(w.config.PollEvery)
		case <-ticker.C:
		}
	}
}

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

func (w *Worker) reconcileComponentProfiles(ctx context.Context) error {
	repository, ok := w.repository.(environmentProfileWorkerRepository)
	if !ok {
		return nil
	}
	catalog, ok := w.repository.(ComponentCatalogRepository)
	if !ok {
		return errors.New("component repository unavailable")
	}
	profiles, err := repository.ListDesiredEnvironmentProfiles(ctx)
	if err != nil {
		return err
	}
	for _, profile := range profiles {
		states := map[string]ComponentCatalog{}
		collect := func(kind, id string, selector environment.Selector) error {
			key := w.config.Service.ComponentKey(kind, id)
			state, err := catalog.ReadComponentCatalog(ctx, key)
			if err != nil && !errors.Is(err, ErrComponentCatalogAbsent) {
				return err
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
				state, err = catalog.RequestComponentCatalog(ctx, key, request, w.now().UTC())
				if err != nil {
					return err
				}
			}
			states[kind+":"+id] = state.ForSelector(selector)
			return nil
		}
		resolveProfile := func() (passErr error) {
			ctx := preparetrace.Begin(ctx, "profile", profile.ID)
			preparetrace.Record(ctx, preparetrace.Event{Event: "pass_entry"})
			defer func() { preparetrace.End(ctx, passErr) }()
			definition := profile.TargetDefinition()
			for _, choice := range definition.Tools {
				if err := collect("tools", choice.ID, choice.Selector); err != nil {
					return err
				}
			}
			for _, choice := range definition.Services {
				if err := collect("services", choice.ID, choice.Selector); err != nil {
					return err
				}
			}
			if browser := definition.Browser; browser != nil {
				if err := collect("browser", browser.ID, browser.Selector); err != nil {
					return err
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
					fingerprint := ""
					if profile.Desired != nil {
						fingerprint = profile.Desired.EnvironmentFingerprint
					}
					applied, err := repository.MarkEnvironmentRetryScheduledCAS(ctx, profile.ID, profile.Revision, profile.RetrySequence, fingerprint, w.now().UTC())
					if err != nil || !applied {
						if err == nil {
							preparetrace.Reason(ctx, "retry_intent_cas_declined")
						}
						return err
					}
					profile.RetryRequested = false
				}
			}
			bounded, stop := context.WithTimeout(ctx, 4*time.Minute)
			defer stop()
			return w.reconcileEnvironmentProfile(bounded, repository, profile, states)
		}
		if err := resolveProfile(); err != nil {
			attrs := []any{"event", "environment_profile_preparation_failed", "outcome", "failed", "profile", profile.ID, "error", err}
			attrs = append(attrs, profilePreparationFailureLogAttrs(err)...)
			slog.Warn("profile preparation attempt failed", attrs...)
		}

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
