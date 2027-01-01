package mongodb

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/koltsovdev/pandbox/internal/environment"
	"github.com/koltsovdev/pandbox/internal/session"
	"github.com/koltsovdev/pandbox/internal/tools"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
)

func (s *Store) ReadComponentCatalog(ctx context.Context, key tools.ComponentCatalogKey) (tools.ComponentCatalog, error) {
	var c tools.ComponentCatalog
	err := s.database.Collection(ToolCatalogsCollection).FindOne(ctx, bson.M{"_id": key.StorageID()}).Decode(&c)
	if errors.Is(err, mongo.ErrNoDocuments) {
		return tools.ComponentCatalog{}, tools.ErrComponentCatalogAbsent
	}
	return c, err
}

// ComponentCatalogStates reads only the fields of the state: a catalog
// document holds up to thousands of releases.
func (s *Store) ComponentCatalogStates(ctx context.Context, keys []tools.ComponentCatalogKey) (map[tools.ComponentCatalogKey]tools.ComponentCatalogState, error) {
	ids := make(bson.A, 0, len(keys))
	for _, key := range keys {
		ids = append(ids, key.StorageID())
	}
	cursor, err := s.database.Collection(ToolCatalogsCollection).Find(ctx, bson.M{"_id": bson.M{"$in": ids}},
		options.Find().SetProjection(bson.M{"key": 1, "revision": 1, "refresh.phase": 1, "refresh.attempts": 1}))
	if err != nil {
		return nil, err
	}
	var catalogs []tools.ComponentCatalog
	if err := cursor.All(ctx, &catalogs); err != nil {
		return nil, err
	}
	states := make(map[tools.ComponentCatalogKey]tools.ComponentCatalogState, len(catalogs))
	for _, catalog := range catalogs {
		states[catalog.Key] = tools.ComponentCatalogState{Revision: catalog.Revision, Phase: catalog.Refresh.Phase, Attempts: catalog.Refresh.Attempts}
	}
	return states, nil
}

func (s *Store) ListPublishedComponentCatalogKeys(ctx context.Context, platform string, now time.Time) ([]tools.ComponentCatalogKey, error) {
	cursor, err := s.database.Collection(ToolCatalogsCollection).Find(ctx,
		bson.M{"key.platform": platform, "latest.valid_until": bson.M{"$gt": now.UTC()}},
		options.Find().SetProjection(bson.M{"key": 1}).SetSort(bson.D{{Key: "_id", Value: 1}}))
	if err != nil {
		return nil, err
	}
	defer cursor.Close(ctx)
	var keys []tools.ComponentCatalogKey
	for cursor.Next(ctx) {
		var catalog tools.ComponentCatalog
		if err := cursor.Decode(&catalog); err != nil {
			return nil, err
		}
		keys = append(keys, catalog.Key)
	}
	return keys, cursor.Err()
}

func (s *Store) RequestComponentCatalog(ctx context.Context, key tools.ComponentCatalogKey, request tools.CatalogRequest, now time.Time) (tools.ComponentCatalog, error) {
	if err := s.checkMutation(); err != nil {
		return tools.ComponentCatalog{}, err
	}
	if request.Action != "ensure" && request.Action != "retry" && request.Action != "refresh" {
		return tools.ComponentCatalog{}, session.ErrInvalidInput
	}
	now = now.UTC().Truncate(time.Millisecond)
	collection := s.database.Collection(ToolCatalogsCollection)
	for contention := 0; contention < 8; contention++ {
		current, err := s.ReadComponentCatalog(ctx, key)
		absent := errors.Is(err, tools.ErrComponentCatalogAbsent)
		if err != nil && !absent {
			return tools.ComponentCatalog{}, err
		}
		if absent {
			if request.Action == "retry" {
				return tools.ComponentCatalog{}, tools.ErrCatalogRevisionConflict
			}
			current = tools.ComponentCatalog{ID: key.StorageID(), Key: key, Releases: []tools.ComponentRelease{}}
		}
		if !request.RefreshBefore.IsZero() && (!current.Fresh(now) || !current.Latest.ObservedAt.Before(request.RefreshBefore)) {
			return current, nil
		}
		target := current.ForLookup(request.Exact)
		resume := target.Refresh.ScheduledRefreshDue(now)
		if !absent {
			phase := current.Refresh.Phase
			// There remains exactly one active lease/continuation per catalog.
			if phase == tools.CatalogQueued || phase == tools.CatalogRunning || phase == tools.CatalogRetryWait {
				return target, nil
			}
			if request.Action == "refresh" {
				if target.Refresh.Generation != request.ExpectedGeneration || !resume {
					return target, nil
				}
			} else if request.Action == "retry" {
				if target.Refresh.Phase != tools.CatalogFailed || target.Refresh.Generation != request.ExpectedGeneration {
					return target, nil
				}
				if next := target.Refresh.RetryAvailableAt; next != nil && now.Before(*next) {
					return target, nil
				}
				if next := target.Refresh.NextAttemptAt; next != nil && now.Before(*next) {
					return target, nil
				}
			} else {
				known := request.Exact == "" && request.RefreshBefore.IsZero() && current.Fresh(now)
				for _, r := range current.Releases {
					if request.Exact != "" && r.Version == request.Exact {
						known = true
						break
					}
				}
				if known {
					return current, nil
				}
				if target.Refresh.Phase == tools.CatalogFailed && !resume {
					return target, nil
				}
			}
		}
		next := current
		// Preserve terminal budgets/cursors across retargeting. Ordinary ensure
		// cannot reset a previously failed target, even after a process restart.
		next.FailedTargets = append([]tools.CatalogTargetFailure(nil), current.FailedTargets...)
		if current.Refresh.Phase == tools.CatalogFailed && current.Refresh.Continuation.Exact != request.Exact {
			next.FailedTargets = append(next.FailedTargets, tools.CatalogTargetFailure{Refresh: current.Refresh})
		}
		kept := next.FailedTargets[:0]
		for _, failed := range next.FailedTargets {
			if failed.Refresh.Continuation.Exact != request.Exact {
				kept = append(kept, failed)
			}
		}
		next.FailedTargets = kept
		if len(next.FailedTargets) > tools.CatalogMaxFailedTargets {
			return tools.ComponentCatalog{}, fmt.Errorf("%w: failed targets", tools.ErrCatalogTargetLimit)
		}
		next.Refresh = tools.CatalogRefresh{Phase: tools.CatalogQueued, Generation: current.Refresh.Generation + 1, Fence: current.Refresh.Fence, StartedAt: now.UTC(), ServedAt: now.UTC(), Deadline: now.Add(tools.CatalogRequestBudget).UTC(), Continuation: tools.CatalogContinuation{Visited: []string{}, Releases: []tools.ComponentRelease{}, Exact: request.Exact}}
		if request.Action == "retry" {
			next.Refresh.Continuation = target.Refresh.Continuation
		} else if resume {
			next.Refresh.Continuation, next.Refresh.Failures = target.Refresh.Continuation, target.Refresh.Failures
		}
		encoded, sizeErr := bson.Marshal(next)
		if sizeErr != nil {
			return tools.ComponentCatalog{}, sizeErr
		}
		if len(encoded) > 8<<20 {
			return tools.ComponentCatalog{}, fmt.Errorf("%w: target state size", tools.ErrCatalogTargetLimit)
		}
		if absent {
			_, err = collection.InsertOne(ctx, next)
			if mongo.IsDuplicateKeyError(err) {
				continue
			}
		} else {
			var result *mongo.UpdateResult
			result, err = collection.ReplaceOne(ctx, bson.M{"_id": current.ID, "revision": current.Revision, "refresh.generation": current.Refresh.Generation, "refresh.fence": current.Refresh.Fence, "refresh.phase": current.Refresh.Phase}, next)
			if err == nil && result.MatchedCount == 0 {
				continue
			}
		}
		if err != nil {
			// An ambiguous acknowledgement is resolved by reading this identity;
			// never enqueue a second logical refresh to recover a lost response.
			stored, readErr := s.ReadComponentCatalog(ctx, key)
			if readErr == nil && stored.Refresh.Generation == next.Refresh.Generation && stored.Refresh.StartedAt.Equal(next.Refresh.StartedAt) && stored.Refresh.Continuation.Exact == next.Refresh.Continuation.Exact {
				return stored, nil
			}
			return tools.ComponentCatalog{}, fmt.Errorf("persist component refresh: %w", err)
		}
		return next, nil
	}
	return tools.ComponentCatalog{}, tools.ErrCatalogRevisionConflict
}

func (s *Store) ClaimComponentCatalog(ctx context.Context, worker, source string, now time.Time, lease time.Duration) (tools.ComponentCatalog, bool, error) {
	if err := s.checkMutation(); err != nil {
		return tools.ComponentCatalog{}, false, err
	}
	collection := s.database.Collection(ToolCatalogsCollection)
	// Recover an expired source owner before considering a queued document.
	// The partial unique index arbitrates the check/claim race across workers.
	var owner tools.ComponentCatalog
	ownerErr := collection.FindOne(ctx, bson.M{"key.source": source, "refresh.phase": tools.CatalogRunning}).Decode(&owner)
	if ownerErr != nil && !errors.Is(ownerErr, mongo.ErrNoDocuments) {
		return owner, false, ownerErr
	}
	if ownerErr == nil && owner.Refresh.LeaseUntil != nil && now.Before(*owner.Refresh.LeaseUntil) {
		return tools.ComponentCatalog{}, false, nil
	}
	filter := bson.M{"key.source": source, "$or": bson.A{
		bson.M{"refresh.phase": tools.CatalogQueued},
		bson.M{"refresh.phase": tools.CatalogRetryWait, "refresh.next_attempt_at": bson.M{"$lte": now}},
		bson.M{"refresh.phase": tools.CatalogRunning, "refresh.lease_until": bson.M{"$lte": now}},
		bson.M{"refresh.phase": bson.M{"$in": bson.A{tools.CatalogQueued, tools.CatalogRetryWait}}, "refresh.deadline": bson.M{"$lte": now}},
	}}
	if ownerErr == nil {
		filter = catalogClaimFilter(owner, now)
		delete(filter, "refresh.lease_until")
		filter["refresh.lease_until"] = bson.M{"$lte": now}
	} else {
		// A failing source gets one probe when due. Other components using
		// that source wait on the same persisted time.
		if allowed, err := s.filterPausedCatalogSources(ctx, filter, source, now); err != nil || !allowed {
			return tools.ComponentCatalog{}, false, err
		}
	}
	if _, exact := filter["_id"]; !exact {
		foreground, err := s.foregroundCatalog(ctx, filter)
		if err != nil {
			return tools.ComponentCatalog{}, false, err
		}
		if foreground != nil {
			filter["_id"], filter["refresh.fence"] = foreground.ID, foreground.Refresh.Fence
			filter["refresh.generation"] = foreground.Refresh.Generation
		}
	}
	var c tools.ComponentCatalog
	err := collection.FindOneAndUpdate(ctx, filter, bson.M{
		"$set":   bson.M{"refresh.phase": tools.CatalogRunning, "refresh.claimant": worker, "refresh.lease_until": now.Add(lease), "refresh.served_at": now},
		"$inc":   bson.M{"refresh.fence": 1, "refresh.attempts": 1},
		"$max":   bson.M{"refresh.deadline": now.Add(tools.CatalogChunkTimeout)},
		"$unset": bson.M{"refresh.next_attempt_at": ""},
	}, options.FindOneAndUpdate().SetSort(bson.D{{Key: "refresh.served_at", Value: 1}, {Key: "refresh.started_at", Value: 1}, {Key: "_id", Value: 1}}).SetReturnDocument(options.After)).Decode(&c)
	if errors.Is(err, mongo.ErrNoDocuments) || mongo.IsDuplicateKeyError(err) {
		return tools.ComponentCatalog{}, false, nil
	}
	if err != nil {
		return c, false, err
	}
	return c, true, nil
}

// The same demand boundary applies as for artifact admission. Recoveries and
// due source probes are selected before ordinary queued lookups.
func (s *Store) foregroundCatalog(ctx context.Context, filter bson.M) (*tools.ComponentCatalog, error) {
	profiles, err := s.ListDesiredEnvironmentProfiles(ctx)
	if err != nil || len(profiles) == 0 || profiles[0].PreparationOrder().RequestedAt.IsZero() {
		return nil, err
	}
	cursor, err := s.database.Collection(ToolCatalogsCollection).Find(ctx, filter,
		options.Find().SetProjection(bson.M{"key": 1, "refresh.generation": 1, "refresh.fence": 1, "refresh.continuation.exact": 1}).
			SetSort(bson.D{{Key: "refresh.served_at", Value: 1}, {Key: "refresh.started_at", Value: 1}, {Key: "_id", Value: 1}}))
	if err != nil {
		return nil, err
	}
	var candidates []tools.ComponentCatalog
	if err := cursor.All(ctx, &candidates); err != nil {
		return nil, err
	}
	for _, profile := range profiles {
		if profile.PreparationOrder().RequestedAt.IsZero() {
			break
		}
		definition := profile.TargetDefinition()
		for _, candidate := range candidates {
			if catalogNeededBy(candidate, definition) {
				return &candidate, nil
			}
		}
	}
	return nil, nil
}

func catalogNeededBy(c tools.ComponentCatalog, d environment.Definition) bool {
	match := func(id string, selector environment.Selector) bool {
		return c.Key.ID == id && (c.Refresh.Continuation.Exact == "" || c.Refresh.Continuation.Exact == selector.Version)
	}
	switch c.Key.Kind {
	case "tools":
		return slices.ContainsFunc(d.Tools, func(tool environment.ToolChoice) bool { return match(tool.ID, tool.Selector) })
	case "services":
		return slices.ContainsFunc(d.Services, func(service environment.ServiceChoice) bool { return match(service.ID, service.Selector) })
	case "browser":
		return d.Browser != nil && match(d.Browser.ID, d.Browser.Selector)
	default:
		return false
	}
}

func (s *Store) filterPausedCatalogSources(ctx context.Context, filter bson.M, source string, now time.Time) (bool, error) {
	cursor, err := s.database.Collection(ToolCatalogsCollection).Find(ctx,
		bson.M{"key.source": source, "refresh.phase": tools.CatalogRetryWait,
			"refresh.failure.retryable": true, "refresh.next_attempt_at": bson.M{"$exists": true}},
		options.Find().SetProjection(bson.M{"key": 1, "refresh.next_attempt_at": 1, "refresh.generation": 1, "refresh.fence": 1}).
			SetSort(bson.D{{Key: "refresh.next_attempt_at", Value: -1}, {Key: "_id", Value: 1}}))
	if err != nil {
		return false, err
	}
	defer cursor.Close(ctx)
	var blocked []string
	for cursor.Next(ctx) {
		var waiting tools.ComponentCatalog
		if err := cursor.Decode(&waiting); err != nil {
			return false, err
		}
		if waiting.Refresh.NextAttemptAt == nil {
			continue
		}
		if !now.Before(*waiting.Refresh.NextAttemptAt) {
			if !slices.Contains(blocked, waiting.Key.ID) {
				filter["_id"], filter["refresh.generation"], filter["refresh.fence"] = waiting.ID, waiting.Refresh.Generation, waiting.Refresh.Fence
				return true, nil
			}
			continue
		}
		if waiting.Key.Kind != "tools" {
			return false, nil
		}
		// The tools catalog source also fences the local mise registry. Its
		// individual providers can fail independently.
		switch waiting.Key.ID {
		case "codex", "claude":
			blocked = append(blocked, "codex", "claude")
		default:
			blocked = append(blocked, waiting.Key.ID)
		}
	}
	if len(blocked) != 0 {
		filter["key.component_id"] = bson.M{"$nin": blocked}
	}
	return true, cursor.Err()
}

func catalogClaimFilter(c tools.ComponentCatalog, now time.Time) bson.M {
	return bson.M{"_id": c.ID, "refresh.phase": tools.CatalogRunning, "refresh.generation": c.Refresh.Generation, "refresh.fence": c.Refresh.Fence, "refresh.claimant": c.Refresh.Claimant, "refresh.lease_until": bson.M{"$gt": now}}
}

func (s *Store) PublishComponentCatalogChunk(ctx context.Context, claim tools.ComponentCatalog, chunk tools.CatalogChunk, now time.Time) (bool, error) {
	if err := s.checkMutation(); err != nil {
		return false, err
	}
	collection := s.database.Collection(ToolCatalogsCollection)
	var current tools.ComponentCatalog
	filter := catalogClaimFilter(claim, now)
	if err := collection.FindOne(ctx, filter).Decode(&current); err != nil {
		if errors.Is(err, mongo.ErrNoDocuments) {
			return false, nil
		}
		return false, err
	}
	previous := current
	releases, err := tools.MergeComponentReleases(current.Releases, chunk.Releases)
	if err != nil {
		return false, err
	}
	if chunk.Complete && chunk.Failure == nil && !chunk.ExactOnly {
		// A complete scan replaces the saved releases. One that ended at the
		// provider's history ceiling saw only the newest window, so releases
		// verified earlier (exact pins, older scans) are kept beside it.
		var saved []tools.ComponentRelease
		if chunk.Continuation.HistoryLimited {
			saved = current.Releases
		}
		releases, err = tools.MergeComponentReleases(saved, chunk.Continuation.Releases)
		if err != nil {
			return false, err
		}
	}
	// Verified releases supersede their negative lookup outcomes. Keep unknown
	// targets durable; neither unrelated publication nor restart resets them.
	kept := make([]tools.CatalogTargetFailure, 0, len(current.FailedTargets))
	for _, failed := range current.FailedTargets {
		resolved := failed.Refresh.Continuation.Exact == "" && chunk.Complete && !chunk.ExactOnly && chunk.Failure == nil
		for _, release := range releases {
			if release.Version == failed.Refresh.Continuation.Exact {
				resolved = true
				break
			}
		}
		if !resolved {
			kept = append(kept, failed)
		}
	}
	current.FailedTargets = kept
	current.Releases = releases
	published := len(chunk.Releases) > 0 || chunk.Latest != nil || chunk.Complete
	if published {
		current.Revision++
		current.PublishedAt = &now
	}
	if chunk.Latest != nil {
		if chunk.Latest.ObservedAt.After(now) || chunk.Latest.ObservedAt.IsZero() || chunk.Latest.ValidUntil.After(chunk.Latest.ObservedAt.Add(tools.CatalogObservationTTL)) {
			return false, errors.New("invalid component observation authority")
		}
		current.Latest = chunk.Latest
	}
	current.Refresh.ServedAt = now
	current.Refresh.Continuation = chunk.Continuation
	// Adapters own traversal cursors, never the immutable target accepted by
	// storage. Full-document tool/npm adapters may omit Exact in a new cursor.
	current.Refresh.Continuation.Exact = claim.Refresh.Continuation.Exact
	if current.Refresh.Continuation.Visited == nil {
		current.Refresh.Continuation.Visited = []string{}
	}
	if current.Refresh.Continuation.Releases == nil {
		current.Refresh.Continuation.Releases = []tools.ComponentRelease{}
	}
	current.Refresh.Claimant = ""
	current.Refresh.LeaseUntil = nil
	current.Refresh.Failure = nil
	current.Refresh.RetryAvailableAt = nil
	current.Refresh.NextAttemptAt = nil
	current.Refresh.Phase = tools.CatalogQueued
	if chunk.Complete && chunk.Failure == nil && !chunk.ExactOnly {
		current.Complete = true
		current.HistoryLimited = chunk.Continuation.HistoryLimited
		current.FullScanAt = &now
		current.Refresh.Phase = tools.CatalogIdle
	} else if published && !chunk.ExactOnly {
		current.Complete = false
	}
	if chunk.ExactOnly && chunk.Complete {
		current.Refresh.Phase = tools.CatalogIdle
	}
	if chunk.Failure != nil {
		failure := *chunk.Failure
		failure.OccurredAt = now.UTC()
		failures := current.Refresh.Failures + 1
		next := now.Add(tools.UpstreamRetryDelay(failures, failure.RetryAfter)).UTC()
		current.Refresh.Phase = tools.CatalogFailed
		if failure.Retryable {
			current.Refresh.Phase = tools.CatalogRetryWait
			current.Refresh.NextAttemptAt = &next
			current.Refresh.Deadline = next.Add(tools.CatalogRequestBudget)
		}
		current.Refresh.RetryAvailableAt = &next
		current.Refresh.Failures = failures
		current.Refresh.Failure = &failure
	} else {
		current.Refresh.Failures = 0
	}
	encoded, sizeErr := bson.Marshal(current)
	if sizeErr != nil {
		return false, sizeErr
	}
	if len(encoded) > 8<<20 {
		current = previous
		current.Refresh.Phase = tools.CatalogFailed
		current.Refresh.Failures++
		current.Refresh.Failure = &tools.CatalogFailure{Provider: current.Key.Source, Stage: "discovery", Code: "catalog_incomplete", Message: "The version history exceeded its size limit. Saved versions remain available.", OccurredAt: now}
		next := now.Add(tools.ArtifactRetryCooldown)
		current.Refresh.NextAttemptAt = &next
		current.Refresh.Claimant = ""
		current.Refresh.LeaseUntil = nil

	}
	result, err := collection.ReplaceOne(ctx, filter, current)
	if err != nil {
		read, readErr := s.ReadComponentCatalog(ctx, current.Key)
		if readErr == nil && read.Revision == current.Revision && read.Refresh.Generation == current.Refresh.Generation && read.Refresh.Fence == current.Refresh.Fence && read.Refresh.Phase == current.Refresh.Phase && read.Refresh.Failures == current.Refresh.Failures && read.Refresh.Continuation.Page == current.Refresh.Continuation.Page {
			return true, nil
		}
	}
	return err == nil && result.MatchedCount == 1, err
}

func (s *Store) FailComponentCatalog(ctx context.Context, claim tools.ComponentCatalog, failure tools.CatalogFailure, now time.Time) (bool, error) {
	return s.PublishComponentCatalogChunk(ctx, claim, tools.CatalogChunk{Continuation: claim.Refresh.Continuation, Failure: &failure}, now)
}

func componentCatalogValidator() bson.M {
	number := bson.M{"bsonType": bson.A{"int", "long"}, "minimum": 0}
	date := bson.M{"bsonType": "date"}
	text := bson.M{"bsonType": "string", "minLength": 1, "maxLength": 2048}
	release := bson.M{"bsonType": "object", "required": bson.A{"version"}, "properties": bson.M{"version": text, "backend": text, "source_identity": text, "integrity": text, "index_digest": text, "platform_digest": text}}
	catalog := jsonSchema([]string{"key", "revision", "releases", "complete", "refresh"}, bson.M{
		"key":            bson.M{"bsonType": "object", "required": bson.A{"kind", "component_id", "source", "platform"}, "properties": bson.M{"kind": bson.M{"enum": bson.A{"tools", "services", "browser"}}, "component_id": text, "source": text, "platform": text}},
		"failed_targets": bson.M{"bsonType": "array", "maxItems": tools.CatalogMaxFailedTargets},
		"revision":       number, "releases": bson.M{"bsonType": "array", "maxItems": tools.CatalogMaxRecords, "items": release}, "complete": bson.M{"bsonType": "bool"}, "published_at": date, "full_scan_at": date,
		"latest": bson.M{"bsonType": "object", "required": bson.A{"release", "observed_at", "valid_until"}, "properties": bson.M{"release": release, "observed_at": date, "valid_until": date}},
		"refresh": bson.M{"bsonType": "object", "required": bson.A{"phase", "generation", "fence", "attempts", "failures", "started_at", "deadline", "continuation"}, "properties": bson.M{
			"phase": bson.M{"enum": bson.A{tools.CatalogIdle, tools.CatalogQueued, tools.CatalogRunning, tools.CatalogRetryWait, tools.CatalogFailed}}, "generation": number, "fence": number, "attempts": number, "failures": number, "started_at": date, "deadline": date, "next_attempt_at": date, "retry_available_at": date, "lease_until": date, "claimant": text,
			"continuation": bson.M{"bsonType": "object", "required": bson.A{"page", "visited", "releases"}, "properties": bson.M{"page": bson.M{"bsonType": bson.A{"int", "long"}, "minimum": 0, "maximum": tools.CatalogMaxPages}, "visited": bson.M{"bsonType": "array", "maxItems": tools.CatalogMaxPages, "items": text}, "releases": bson.M{"bsonType": "array", "maxItems": tools.CatalogMaxRecords, "items": release}}},
		}},
	})
	registry := jsonSchema([]string{"entries", "revision", "checked_at"}, bson.M{"_id": bson.M{"enum": bson.A{tools.MiseRegistryID}}, "entries": bson.M{"bsonType": "array"}, "revision": number, "checked_at": date})
	return bson.M{"$or": bson.A{catalog, registry}}
}
