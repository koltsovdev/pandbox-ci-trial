package mongodb

import (
	"context"
	"time"

	"github.com/koltsovdev/pandbox/internal/environment"
	"github.com/koltsovdev/pandbox/internal/session"
	"github.com/koltsovdev/pandbox/internal/tools"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
)

// serviceStartProjection reads only what a start mark needs from a sandbox.
var serviceStartProjection = bson.M{
	"owner_id": 1, "profile_id": 1, "release_id": 1, "created_at": 1, "status": 1,
	"environment.services": 1, "lifecycle.provision.spec.service_steps": 1,
	"lifecycle.pending_delete.operation_id": 1, "lifecycle.delete.operation_id": 1,
}

// AttachServiceStarts marks each projected service image with the viewer's
// own last sandbox start of it in the release the image belongs to. It reads
// at most session.ServiceStartSessions of the viewer's newest sandboxes per
// profile through owner_profile_release_history, and writes nothing.
// Sandboxes where Retry is not open (still starting, failed, closing or
// deleted) stay in that range and are skipped after the read, so the bound
// holds; they mark nothing.
func (s *Store) AttachServiceStarts(ctx context.Context, ownerID string, profiles []environment.Profile, now time.Time) ([]environment.Profile, error) {
	marked := append([]environment.Profile(nil), profiles...)
	for index := range marked {
		profile := &marked[index]
		if ownerID == "" || len(profile.ServiceImages) == 0 {
			continue
		}
		release := tools.ServiceImageRelease(*profile, now)
		if release == nil {
			continue
		}
		cursor, err := s.database.Collection(SessionsCollection).Find(ctx,
			bson.M{"owner_id": ownerID, "profile_id": profile.ID, "release_id": release.ReleaseID()},
			options.Find().SetSort(bson.D{{Key: "created_at", Value: -1}}).SetLimit(session.ServiceStartSessions).SetProjection(serviceStartProjection))
		if err != nil {
			return nil, err
		}
		var records []session.Record
		if err := cursor.All(ctx, &records); err != nil {
			return nil, err
		}
		profile.ServiceImages = session.MarkServiceStarts(profile.ServiceImages, profile.ID, release, records)
	}
	return marked, nil
}
