//go:build integration

package mongodb

import (
	"errors"
	"strings"
	"testing"

	"github.com/koltsovdev/pandbox/internal/artifact"
	"github.com/koltsovdev/pandbox/internal/environment"
	"github.com/koltsovdev/pandbox/internal/tools"
	"go.mongodb.org/mongo-driver/v2/bson"
)

// publishShippedDefault takes a fresh Default through its first target to a
// published shipped release. The Worker freezes the units from the bundle
// and the fixture builder fails them; once they are verified, the Worker
// publishes.
func publishShippedDefault(f *firstTargetFixture) environment.Resolution {
	f.t.Helper()
	f.store.defaultPins = f.pins
	var rows []tools.ToolUnitJob
	f.run(f.pins, func() bool {
		target := f.stored().UnitDesired
		if target == nil {
			return false
		}
		cursor, err := f.store.toolUnits().Find(f.ctx, bson.M{"_id": bson.M{"$in": target.Composition.Keys}})
		if err != nil || cursor.All(f.ctx, &rows) != nil || len(rows) != 4 {
			return false
		}
		failed := false
		for _, row := range rows {
			if len(row.Frozen) == 0 {
				return false
			}
			failed = failed || row.LastFailure != nil
		}
		return failed
	})
	// A failing first unit shows as itself, not as a catalog wait.
	profile := f.stored()
	if p := f.project(profile, f.pins).Preparation; p == nil || p.DesiredFingerprint != profile.UnitDesired.EnvironmentFingerprint ||
		p.Component == "" || p.Stage == "resolving_versions" {
		f.t.Fatalf("the first target's units are not shown as themselves: %+v", p)
	}
	for _, row := range rows {
		install := row.Input.InstalledKey(row.FrozenDigest)
		unit := artifact.ToolUnit{QueueKey: row.Key, InstallKey: install, AttemptID: "fixture-" + row.Input.Tool, EngineID: f.base.EngineID,
			Volume: "pandbox-first-" + row.Input.Tool, ManifestSHA256: strings.Repeat("b", 64), Verification: row.Verification.Key(install),
			Exports: artifact.ToolExports{BinDirectories: []string{"bin"}, Executables: []string{row.Input.Tool}}}
		if _, err := f.store.toolUnits().UpdateOne(f.ctx, bson.M{"_id": row.Key}, bson.M{
			"$set":   bson.M{"status": tools.ArtifactReady, "stage": "verified", "published": unit},
			"$unset": bson.M{"attempt": "", "claimant": "", "lease_until": "", "next_attempt_at": "", "last_failure": ""}}); err != nil {
			f.t.Fatal(err)
		}
	}
	f.run(f.pins, func() bool { return f.stored().UnitReady != nil })
	release := *f.stored().UnitReady
	if !release.ValidUntil.IsZero() || f.mise.locks.Load() != 0 || f.repository.defaultCatalogs.Load() != 0 {
		f.t.Fatalf("the shipped publication needed a lookup: valid until %s, locks %d, Default catalog requests %d",
			release.ValidUntil, f.mise.locks.Load(), f.repository.defaultCatalogs.Load())
	}
	return release
}

// putShippedCatalogs records an upstream observation of the shipped versions,
// with change applied to each release; a release change empties is left out.
func putShippedCatalogs(f *firstTargetFixture, change func(*tools.ComponentRelease)) {
	f.t.Helper()
	pins, err := f.pins()
	if err != nil {
		f.t.Fatal(err)
	}
	selections, err := pins.Tools(f.base.Platform)
	if err != nil {
		f.t.Fatal(err)
	}
	for _, selection := range selections {
		release := selection.Release()
		if change(&release); release.Version == "" {
			continue
		}
		putFixtureCatalog(f.t, f.store, f.ctx, tools.ServiceConfig{Platform: f.base.Platform}.ComponentKey("tools", selection.Tool), release)
	}
}

// The same stored profile has both outcomes: the published shipped Default
// admits sessions and reads ready, while an explicit reconcile stays
// outstanding until discovery makes a genuine Latest current.
func TestShippedDefaultAdmitsWhileAStrictReconcileWaitsForDiscovery(t *testing.T) {
	f := newFirstTargetFixture(t)
	release := publishShippedDefault(f)
	profile := f.stored()
	view := f.project(profile, f.pins)
	if view.Status != "ready" || view.Preparation == nil || view.Preparation.State != "ready" || view.Preparation.CanRetry ||
		view.Admission == nil || view.Admission.State != environment.AdmissionAdmitted || view.Admission.ReleaseID != release.ReleaseID() || view.Admission.MetadataFresh {
		t.Fatalf("the published shipped Default does not read ready: %q %+v %+v", view.Status, view.Preparation, view.Admission)
	}
	// Recognition needs this build's selections: without them the same row
	// is an expired Latest.
	other := func() (tools.DefaultPins, error) { return tools.DefaultPins{}, errors.New("another build") }
	if p := f.project(profile, other).Preparation; p == nil || p.State == "ready" {
		t.Fatalf("an undated release read ready without the shipped selections: %+v", p)
	}

	revision, err := f.store.RequestToolsReconcile(f.ctx)
	if err != nil {
		t.Fatal(err)
	}
	if state, err := f.store.WorkerState(f.ctx); err != nil || len(state.Targets) != 4 {
		t.Fatalf("the shipped target is not listed for the reconcile: %+v %v", state.Targets, err)
	}
	passes := f.repository.passes.Load()
	f.run(f.pins, func() bool { return f.repository.passes.Load() >= passes+12 })
	if state, err := f.store.WorkerState(f.ctx); err != nil || state.CompletedRevision >= revision {
		t.Fatalf("a reconcile without an upstream observation was acknowledged: %+v %v", state, err)
	}
	if p := f.project(f.stored(), f.pins).Preparation; p == nil || p.State != "ready" {
		t.Fatalf("the waiting reconcile changed Default's row: %+v", p)
	}

	putShippedCatalogs(f, func(*tools.ComponentRelease) {})
	f.run(f.pins, func() bool {
		state, err := f.store.WorkerState(f.ctx)
		return err == nil && state.CompletedRevision >= revision
	})
	after := f.stored()
	if after.UnitReady == nil || after.UnitReady.ValidUntil.IsZero() || after.UnitReady.ReleaseID() != release.ReleaseID() || f.mise.locks.Load() != 0 {
		t.Fatalf("discovery of the same versions did not republish them dated: %+v, locks %d", after.UnitReady, f.mise.locks.Load())
	}
}

// A newer candidate that fails leaves the shipped Default admitting
// sessions and the reconcile outstanding; the row names the candidate.
func TestNewerCandidateFailureKeepsTheShippedDefault(t *testing.T) {
	f := newFirstTargetFixture(t)
	release := publishShippedDefault(f)
	putShippedCatalogs(f, func(r *tools.ComponentRelease) {
		if r.Backend == "aqua:cli/cli" {
			r.Version, r.SourceIdentity = "2.107.0", "aqua:cli/cli@2.107.0"
		}
	})
	revision, err := f.store.RequestToolsReconcile(f.ctx)
	if err != nil {
		t.Fatal(err)
	}
	var view environment.Profile
	f.run(f.pins, func() bool {
		view = f.project(f.stored(), f.pins)
		return view.Preparation != nil && view.Preparation.ReasonCode == "unit_freeze_failed"
	})
	p, admission := view.Preparation, view.Admission
	if p.Component != "GitHub CLI 2.107.0" || admission == nil || admission.State != environment.AdmissionAdmitted ||
		admission.ReleaseID != release.ReleaseID() || view.Status != "ready" {
		t.Fatalf("the failing candidate replaced the shipped Default: %q %+v %+v", view.Status, p, admission)
	}
	if state, err := f.store.WorkerState(f.ctx); err != nil || state.CompletedRevision >= revision {
		t.Fatalf("the failing candidate was acknowledged: %+v %v", state, err)
	}
}

// After the shipped publication, discovery reaches npm and gitlab.com but
// not GitHub. The failed GitHub CLI lookup leaves Default quiet: ready, no
// reason and no Retry.
func TestFailedBackgroundLookupLeavesTheShippedDefaultQuiet(t *testing.T) {
	f := newFirstTargetFixture(t)
	release := publishShippedDefault(f)
	putShippedCatalogs(f, func(r *tools.ComponentRelease) {
		if r.Backend == "aqua:cli/cli" {
			*r = tools.ComponentRelease{}
		}
	})
	key := tools.ServiceConfig{Platform: f.base.Platform}.ComponentKey("tools", "github-cli")
	f.run(f.pins, func() bool {
		catalog, err := f.store.ReadComponentCatalog(f.ctx, key)
		return err == nil && catalog.Refresh.Failure != nil
	})
	view := f.project(f.stored(), f.pins)
	p, admission := view.Preparation, view.Admission
	if view.Status != "ready" || view.Failure != "" || p == nil || p.State != "ready" || p.ReasonCode != "" || p.Reason != "" || p.CanRetry ||
		admission == nil || admission.State != environment.AdmissionAdmitted || admission.ReleaseID != release.ReleaseID() || f.mise.locks.Load() != 0 {
		t.Fatalf("a failed background lookup showed on Default: %q %q %+v %+v", view.Status, view.Failure, p, admission)
	}
}
