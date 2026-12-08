package mongodb

import (
	"context"
	"errors"
	"time"

	"github.com/koltsovdev/pandbox/internal/environment"
	"github.com/koltsovdev/pandbox/internal/session"
	"github.com/koltsovdev/pandbox/internal/tools"
)

func publishedArtifactMatches(p environment.Profile, a tools.Artifact) bool {
	r := p.Ready
	return r != nil && a.Status == tools.ArtifactReady && a.Kind == tools.ArtifactWorkspaceEnvironment && a.BuildKey == r.WorkspaceBuildKey && a.BuildInputDigest == r.BuildInputDigest && a.LocalImage == r.LocalImage && a.Platform == r.Platform
}

// readyReleaseUsable confirms Ready against its durable artifact record. A
// record that exists must still be the same verified artifact. Without a
// record, Ready is usable only while it is also the current verified
// candidate. Falling back to an older release requires its artifact record.
func readyReleaseUsable(p environment.Profile, a tools.Artifact, recorded bool, now time.Time) bool {
	if recorded {
		return p.ReleaseEligible() && publishedArtifactMatches(p, a)
	}
	return p.CandidateReady(now)
}

// Admission reads durable artifact validity, separately from catalog freshness
// and candidate state. The runtime subsequently verifies the exact local image
// on the current Engine.
func (s *Store) EnvironmentProfileForAdmission(ctx context.Context, owner, id string) (environment.Profile, error) {
	p, err := s.EnvironmentProfile(ctx, owner, id)
	if err != nil {
		return p, err
	}
	p = p.WithCompatibleLegacyReady()
	if p.UnitReady != nil {
		if release := p.PublishedComposition(); release != nil {
			usable, err := s.availableUnitRelease(ctx, release)
			if err != nil || usable {
				return p, err
			}
		}
		p.UnitReady, p.Ready = nil, nil
		return p, nil
	}
	if p.Ready == nil {
		return p, nil
	}
	a, err := s.Artifact(ctx, p.Ready.WorkspaceBuildKey)
	if err != nil && !errors.Is(err, session.ErrToolUnavailable) {
		return p, err
	}
	if !readyReleaseUsable(p, a, err == nil, time.Now()) {
		// Candidate state alone decides whether the creation waits or fails.
		p.Ready = nil
	}
	return p, nil
}
