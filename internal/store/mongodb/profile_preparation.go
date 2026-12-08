package mongodb

import (
	"context"
	"maps"
	"slices"
	"time"

	"github.com/koltsovdev/pandbox/internal/environment"
	"github.com/koltsovdev/pandbox/internal/tools"
	"go.mongodb.org/mongo-driver/v2/bson"
)

// List, individual responses and CLI diagnostics share the batched
// reads. Missing documents and a failed storage read are different outcomes.
func (s *Store) ProjectEnvironmentProfiles(ctx context.Context, profiles []environment.Profile, config tools.ServiceConfig, now time.Time) ([]environment.Profile, error) {
	keys := map[string]bool{}
	unitKeys := map[string]struct{}{}
	catalogIDs := map[string]bool{}
	for _, profile := range profiles {
		if profile.Ready != nil {
			keys[profile.Ready.WorkspaceBuildKey] = true
		}
		if profile.Desired != nil {
			keys[profile.Desired.WorkspaceBuildKey] = true
		}
		for _, release := range []*environment.Resolution{profile.UnitDesired, profile.UnitReady} {
			if release != nil && release.Composition != nil {
				for _, key := range release.Composition.Keys {
					unitKeys[key] = struct{}{}
				}
			}
		}
		for selector := range preparationSelectors(profile) {
			catalogIDs[preparationCatalogKey(config, selector).StorageID()] = true
		}
	}
	artifactKeys := []string{}
	for key := range keys {
		artifactKeys = append(artifactKeys, key)
	}
	cursor, err := s.database.Collection(ToolArtifactsCollection).Find(ctx, bson.M{"_id": bson.M{"$in": artifactKeys}})
	if err != nil {
		return nil, err
	}
	var artifacts []tools.Artifact
	if err := cursor.All(ctx, &artifacts); err != nil {
		return nil, err
	}
	byArtifact := map[string]tools.Artifact{}
	for _, a := range artifacts {
		byArtifact[a.BuildKey] = a
	}
	byCatalog, err := s.preparationCatalogs(ctx, catalogIDs)
	if err != nil {
		return nil, err
	}
	worker, serviceImages, err := s.readWorkerObservation(ctx)
	if err != nil {
		return nil, err
	}
	units, err := s.ListToolUnits(ctx, slices.Collect(maps.Keys(unitKeys)))
	if err != nil {
		return nil, err
	}
	unitSources := map[string]struct{}{}
	for _, row := range units {
		if source := row.AcquisitionSource(); source != "" {
			unitSources[source] = struct{}{}
		}
	}
	unitWaits, err := s.toolUnitSourceWaits(ctx, slices.Collect(maps.Keys(unitSources)), now)
	if err != nil {
		return nil, err
	}
	result := make([]environment.Profile, 0, len(profiles))
	for _, profile := range profiles {
		// The first-target rule reads the stored row, as the Worker does: the
		// cleanup below must not make an installation look like a first one.
		if _, _, err := tools.DefaultFirstTarget(profile, config); err != nil {
			projected := tools.ProjectDefaultPinsFailure(profile, err, now)
			projected.ServiceImages = tools.ProjectServiceImages(projected, serviceImages, worker, now)
			result = append(result, projected)
			continue
		}
		profile = profile.WithCompatibleLegacyReady()
		var artifact *tools.Artifact
		if profile.Desired != nil {
			if a, ok := byArtifact[profile.Desired.WorkspaceBuildKey]; ok {
				artifact = &a
			}
		}
		if profile.UnitReady != nil {
			if release := profile.PublishedComposition(); release == nil || !matchingInstalledUnits(release.Composition.Units, units) {
				profile.UnitReady, profile.Ready = nil, nil
			}
		} else if profile.Ready != nil {
			a, exists := byArtifact[profile.Ready.WorkspaceBuildKey]
			if !readyReleaseUsable(profile, a, exists, now) {
				profile.Ready = nil
			}
		}
		var projected environment.Profile
		// Default's shipped first target counts as current, so its first
		// units report their own progress and failures.
		if target := profile.UnitDesired; target != nil && target.Composition != nil &&
			target.Composition.Definition == profile.TargetDefinition().PublicationDefinition() &&
			(!profile.TargetDefinition().HasLatest() || now.Before(target.ValidUntil) || tools.ShippedDefaultTarget(profile, target, config)) {
			projected = tools.ProjectToolComposition(profile, units, unitWaits, worker, config, now)
		} else {
			view := make(map[string]tools.ComponentCatalog)
			for selector := range preparationSelectors(profile) {
				key := preparationCatalogKey(config, selector)
				c, ok := byCatalog[key.StorageID()]
				if !ok {
					c = tools.ComponentCatalog{Key: key, Refresh: tools.CatalogRefresh{Phase: tools.CatalogIdle}}
				}
				view[selector] = c
			}
			projected = tools.ProjectProfilePreparation(profile, artifact, view, worker, now)
		}
		// Either projection: a pending edit or a catalog outage leaves the
		// published release admitting sessions, and its images still matter.
		projected.ServiceImages = tools.ProjectServiceImages(projected, serviceImages, worker, now)
		result = append(result, projected)
	}
	return result, nil
}
