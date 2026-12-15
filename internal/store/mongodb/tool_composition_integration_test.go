//go:build integration

package mongodb

import (
	"bytes"
	"testing"
	"time"

	"github.com/koltsovdev/pandbox/internal/environment"
	"go.mongodb.org/mongo-driver/v2/bson"
)

func TestToolCompositionPublicationRefusesStaleTargets(t *testing.T) {
	for _, scenario := range []string{"stale fingerprint", "superseded resolution time", "superseded expiry", "edited revision", "archived profile"} {
		t.Run(scenario, func(t *testing.T) {
			store, ctx := mongoStoreWithCollections(t, EnvironmentProfilesCollection)
			now := time.Now().UTC().Truncate(time.Millisecond)
			profile := fixtureUnitProfile(t, ctx, store, now)
			job := readyUnitFixture(now)
			serving := fixtureUnitRelease(t, profile, job, now.Add(-time.Minute))
			candidate := fixtureUnitRelease(t, profile, job, now)
			query := bson.M{"_id": profile.ID}
			readProfile := func() environment.Profile {
				t.Helper()
				var p environment.Profile
				if err := store.profileCollection().FindOne(ctx, query).Decode(&p); err != nil {
					t.Fatal(err)
				}
				return p
			}
			setDesired := func(p environment.Profile, release environment.Resolution) {
				t.Helper()
				if applied, err := store.SetToolCompositionDesired(ctx, p, fixtureUnitTarget(release), now); err != nil || !applied {
					t.Fatalf("set the current target: applied=%t err=%v", applied, err)
				}
			}
			setDesired(profile, serving)
			if applied, err := store.PublishToolComposition(ctx, profile, serving, now); err != nil || !applied {
				t.Fatalf("seed a genuine publication: applied=%t err=%v", applied, err)
			}
			setDesired(readProfile(), candidate)
			stale := readProfile()
			publisher := stale
			switch scenario {
			case "stale fingerprint", "superseded resolution time", "superseded expiry":
				current := candidate
				switch scenario {
				case "stale fingerprint":
					job.Verification.Policy = "verifier-v2"
					unit := *job.Published
					unit.Verification = job.Verification.Key(unit.InstallKey)
					job.Published = &unit
					current = fixtureUnitRelease(t, profile, job, now)
				case "superseded resolution time":
					current.ResolvedAt = current.ResolvedAt.Add(time.Second)
				case "superseded expiry":
					current.ValidUntil = current.ValidUntil.Add(time.Minute)
				}
				setDesired(stale, current)
				// Use the current profile revision to reach the target fence.
				publisher = readProfile()
			case "edited revision":
				// A rename advances the revision and leaves the desired target
				// intact, isolating the revision check from the target checks.
				if _, err := store.UpdateEnvironmentProfileCAS(ctx, stale.OwnerID, stale.ID, stale.Revision,
					"Renamed Node", stale.Definition, now); err != nil {
					t.Fatal(err)
				}
				current := readProfile()
				if current.Revision != stale.Revision+1 || current.UnitDesired == nil ||
					current.UnitDesired.EnvironmentFingerprint != candidate.EnvironmentFingerprint {
					t.Fatalf("edit should advance revision while preserving the target: %+v", current)
				}
			case "archived profile":
				if err := store.ArchiveEnvironmentProfileCAS(ctx, stale.OwnerID, stale.ID, stale.Revision, now); err != nil {
					t.Fatal(err)
				}
				// Use the archived row's own revision to isolate the active flag.
				publisher = readProfile()
				stale = publisher
			}
			before, err := store.profileCollection().FindOne(ctx, query).Raw()
			if err != nil {
				t.Fatal(err)
			}
			if applied, err := store.SetToolCompositionDesired(ctx, stale, fixtureUnitTarget(candidate), now); err != nil || applied {
				t.Fatalf("stale desired write passed the fence: applied=%t err=%v", applied, err)
			}
			if applied, err := store.PublishToolComposition(ctx, publisher, candidate, now); err != nil || applied {
				t.Fatalf("stale publication passed the fence: applied=%t err=%v", applied, err)
			}
			after, err := store.profileCollection().FindOne(ctx, query).Raw()
			if err != nil || !bytes.Equal(before, after) {
				t.Fatalf("a rejected write changed the persisted profile: %v", err)
			}
		})
	}
}
