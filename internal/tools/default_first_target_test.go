package tools

import (
	"context"
	"errors"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"github.com/koltsovdev/pandbox/internal/artifact"
	"github.com/koltsovdev/pandbox/internal/environment"
	"github.com/koltsovdev/pandbox/internal/tools/defaultpinstest"
)

func fixturePinFiles(t *testing.T) fstest.MapFS {
	t.Helper()
	files, err := defaultpinstest.Files(WorkspaceInstallerIdentity)
	if err != nil {
		t.Fatal(err)
	}
	return files
}

func fixturePins(t *testing.T) DefaultPins {
	t.Helper()
	pins, err := LoadDefaultPins(fixturePinFiles(t))
	if err != nil {
		t.Fatal(err)
	}
	return pins
}

// brokenFixturePins ships GitLab CLI's arm64 lock for another version.
func brokenFixturePins(t *testing.T) func() (DefaultPins, error) {
	t.Helper()
	files := fixturePinFiles(t)
	other := defaultpinstest.Selections[3]
	other.Version = "1.79.0"
	files["linux-arm64/gitlab-cli/mise.lock"] = &fstest.MapFile{Data: defaultpinstest.LockFiles(other, "linux/arm64")["mise.lock"]}
	return func() (DefaultPins, error) { return LoadDefaultPins(files) }
}

func shippedFixtureTarget(t *testing.T, pins DefaultPins, platform string, now time.Time) (environment.Resolution, []ToolUnitJob) {
	t.Helper()
	base := unitProfileBase{ABI: "fixture-abi", Verification: artifact.ToolUnitVerification{
		Base: artifact.LocalImage{EngineID: "engine", ImageID: "sha256:" + strings.Repeat("a", 64), Platform: platform}, Runtime: "runtime", Policy: "policy"}}
	resolution, jobs, err := resolveShippedComposition(environment.DefaultDefinition(), pins, base, now)
	if err != nil {
		t.Fatal(err)
	}
	return resolution, jobs
}

func TestShippedFirstTargetUsesTheWorkersRecipeAndABI(t *testing.T) {
	pins := fixturePins(t)
	now := time.Now().UTC()
	for _, platform := range []string{"linux/amd64", "linux/arm64"} {
		resolution, jobs := shippedFixtureTarget(t, pins, platform, now)
		recipe, err := unitRecipeIdentity(platform)
		if err != nil {
			t.Fatal(err)
		}
		tools := len(environment.DefaultDefinition().Tools)
		if !resolution.ValidUntil.IsZero() || len(jobs) != tools || len(resolution.Tools) != tools || len(resolution.Composition.Keys) != tools ||
			resolution.Composition.Definition != environment.DefaultDefinition().PublicationDefinition() || !pins.ShippedTarget(resolution) {
			t.Fatalf("%s: shipped target %+v with %d jobs", platform, resolution, len(jobs))
		}
		for i, job := range jobs {
			selection, ok := pins.ForInputs(job.Input)
			abi := "fixture-abi"
			if strings.HasPrefix(selection.Backend, "npm:") {
				abi += ":node22"
			}
			if !ok || job.Input.Recipe != recipe || job.Input.BaseABI != abi || job.Key != job.Input.QueueKey() ||
				resolution.Composition.Keys[i] != job.Key || resolution.Tools[i] != selection.tool() || resolution.Tools[i].CatalogRev != 0 {
				t.Fatalf("%s: job %+v does not carry its shipped selection %+v", platform, job.Input, selection)
			}
		}
	}
}

func TestDefaultFirstTargetReadsTheStoredRow(t *testing.T) {
	pins := fixturePins(t)
	now := time.Now().UTC()
	shipped, _ := shippedFixtureTarget(t, pins, "linux/amd64", now)
	discovered := shipped
	discovered.ValidUntil = now.Add(time.Hour)
	forged := shipped
	forged.Tools = append([]environment.Tool(nil), shipped.Tools...)
	forged.Tools[1].Version = "0.173.0"
	published := shipped
	edited := environment.DefaultDefinition()
	edited.Tools = edited.Tools[:3]
	fresh := func(change func(*environment.Profile)) environment.Profile {
		p := environment.Profile{ID: environment.DefaultProfileID, Revision: 1, Definition: environment.DefaultDefinition(), Status: "preparing"}
		if change != nil {
			change(&p)
		}
		return p
	}
	public := ServiceConfig{DefaultPins: func() (DefaultPins, error) { return pins, nil }}
	private := public
	private.CatalogSources = map[string]string{"tools": "mise-v1-private"}
	broken := ServiceConfig{DefaultPins: brokenFixturePins(t)}
	for _, test := range []struct {
		name    string
		profile environment.Profile
		config  ServiceConfig
		applies bool
		fails   bool
	}{
		{name: "fresh Default", profile: fresh(nil), config: public, applies: true},
		{name: "its shipped target stored", profile: fresh(func(p *environment.Profile) { p.UnitDesired = &shipped }), config: public, applies: true},
		{name: "a discovered target", profile: fresh(func(p *environment.Profile) { p.UnitDesired = &discovered }), config: public},
		{name: "an undated target that is not shipped", profile: fresh(func(p *environment.Profile) { p.UnitDesired = &forged }), config: public},
		{name: "a unit release, even an unusable one", profile: fresh(func(p *environment.Profile) { p.UnitReady = &published }), config: public},
		{name: "a legacy release", profile: fresh(func(p *environment.Profile) { p.Ready = &discovered }), config: public},
		{name: "a pending edit", profile: fresh(func(p *environment.Profile) { p.PendingDefinition = &edited }), config: public},
		{name: "an edited Default", profile: fresh(func(p *environment.Profile) { p.Definition = edited }), config: public},
		{name: "another profile", profile: fresh(func(p *environment.Profile) { p.ID = "recipe" }), config: public},
		{name: "private catalog sources", profile: fresh(nil), config: private},
		{name: "broken pins, fresh Default", profile: fresh(nil), config: broken, applies: true, fails: true},
		{name: "broken pins, undated stored target", profile: fresh(func(p *environment.Profile) { p.UnitDesired = &shipped }), config: broken, applies: true, fails: true},
		{name: "broken pins, discovered target", profile: fresh(func(p *environment.Profile) { p.UnitDesired = &discovered }), config: broken},
		{name: "broken pins, unit release", profile: fresh(func(p *environment.Profile) { p.UnitReady = &published }), config: broken},
	} {
		t.Run(test.name, func(t *testing.T) {
			got, applies, err := DefaultFirstTarget(test.profile, test.config)
			var defect *DefaultPinsError
			if applies != test.applies || (err != nil) != test.fails || test.fails && !errors.As(err, &defect) ||
				applies && !test.fails && got.selections == nil {
				t.Fatalf("applies=%v err=%v, want applies=%v fails=%v", applies, err, test.applies, test.fails)
			}
		})
	}
}

func TestDefaultPinsFailureIsOnePlainConfigurationError(t *testing.T) {
	now := time.Now().UTC()
	profile := environment.Profile{ID: environment.DefaultProfileID, Revision: 1, Definition: environment.DefaultDefinition(), Status: "preparing"}
	unreadable := fixturePinFiles(t)
	delete(unreadable, "pins.json")
	for _, test := range []struct {
		name   string
		pins   func() (DefaultPins, error)
		reason string
	}{
		{name: "a tool's files", pins: brokenFixturePins(t),
			reason: "This Pandbox build cannot prepare Default: the lock files of the GitLab CLI pin for linux/arm64 (defaultpins/linux-arm64/gitlab-cli) do not belong to it: mise.lock holds another tool or version. Install another Pandbox release."},
		{name: "the index", pins: func() (DefaultPins, error) { return LoadDefaultPins(unreadable) },
			reason: "This Pandbox build cannot prepare Default: defaultpins/pins.json cannot be read: open pins.json: file does not exist. Install another Pandbox release."},
	} {
		t.Run(test.name, func(t *testing.T) {
			_, applies, err := DefaultFirstTarget(profile, ServiceConfig{DefaultPins: test.pins})
			if !applies || err == nil {
				t.Fatalf("applies=%v err=%v", applies, err)
			}
			public := ProjectDefaultPinsFailure(profile, err, now)
			p, admission := public.Preparation, public.Admission
			if public.Status != "failed" || public.Failure != test.reason || p == nil || p.State != "failed" || p.ReasonCode != DefaultPinsInvalid ||
				p.Reason != test.reason || p.CanRetry || p.Identity == "" || admission == nil ||
				admission.State != environment.AdmissionRejected || admission.ReasonCode != DefaultPinsInvalid {
				t.Fatalf("projection = status %q failure %q preparation %+v admission %+v", public.Status, public.Failure, p, admission)
			}
			if again := public.PublicAt(now); again.Status != "failed" || again.Failure != test.reason {
				t.Fatalf("a second public view changed the failure: %q %q", again.Status, again.Failure)
			}
		})
	}
}

// The fixture's GitHub CLI locks are valid only with their attestation.
func TestShippedGitHubCLIPinNeedsItsAttestation(t *testing.T) {
	files := fixturePinFiles(t)
	const name = "linux-amd64/github-cli/mise.lock"
	lock := string(files[name].Data)
	stripped := strings.Replace(lock, "provenance = \"github-attestations\"\n", "", 1)
	if stripped == lock {
		t.Fatal("the fixture's GitHub CLI lock carries no attestation")
	}
	files[name] = &fstest.MapFile{Data: []byte(stripped)}
	_, err := LoadDefaultPins(files)
	var defect *DefaultPinsError
	if !errors.As(err, &defect) || defect.Tool != "github-cli" || defect.Platform != "linux/amd64" || defect.Defect != DefaultPinDefectLock ||
		!strings.Contains(err.Error(), "GitHub CLI pin for linux/amd64") {
		t.Fatalf("a GitHub CLI lock without its attestation loaded: %v", err)
	}
}

func TestShippedDefaultTargetIsRecognisedByItsSelections(t *testing.T) {
	pins := fixturePins(t)
	shipped, _ := shippedFixtureTarget(t, pins, "linux/arm64", time.Now().UTC())
	forged := shipped
	forged.Tools = append([]environment.Tool(nil), shipped.Tools...)
	forged.Tools[3].Version = "1.79.0"
	config := ServiceConfig{DefaultPins: func() (DefaultPins, error) { return pins, nil }}
	broken := ServiceConfig{DefaultPins: brokenFixturePins(t)}
	defaultProfile := environment.Profile{ID: environment.DefaultProfileID, Definition: environment.DefaultDefinition()}
	other := defaultProfile
	other.ID = "recipe"
	for _, test := range []struct {
		name    string
		profile environment.Profile
		target  *environment.Resolution
		config  ServiceConfig
		want    bool
	}{
		{"Default's shipped target", defaultProfile, &shipped, config, true},
		{"another profile", other, &shipped, config, false},
		{"an undated target with another version", defaultProfile, &forged, config, false},
		{"no target", defaultProfile, nil, config, false},
		{"pins that cannot be used", defaultProfile, &shipped, broken, false},
	} {
		if got := ShippedDefaultTarget(test.profile, test.target, test.config); got != test.want {
			t.Errorf("%s: recognised = %v", test.name, got)
		}
	}
}

// reconcileClockRepository holds one published Default and its ready units.
// Confirming the units takes as long as confirm says.
type reconcileClockRepository struct {
	WorkerRepository
	unitProfileRepository
	WorkerControlRepository
	profile      environment.Profile
	rows         map[string]ToolUnitJob
	confirm      func()
	acknowledged []time.Time
}

func (r *reconcileClockRepository) ListDesiredEnvironmentProfiles(context.Context) ([]environment.Profile, error) {
	return []environment.Profile{r.profile}, nil
}

func (r *reconcileClockRepository) ListToolUnits(context.Context, []string) (map[string]ToolUnitJob, error) {
	return r.rows, nil
}

func (r *reconcileClockRepository) ConfirmToolUnitUse(context.Context, []artifact.ToolUnit) (bool, error) {
	r.confirm()
	return true, nil
}

func (r *reconcileClockRepository) CompleteReconcile(_ context.Context, _ string, _ int64, at time.Time) error {
	r.acknowledged = append(r.acknowledged, at)
	return nil
}

// An observation that expires while the units are confirmed does not
// acknowledge the reconcile.
func TestReconcileIsAcknowledgedOnlyWhileTheObservationHolds(t *testing.T) {
	start := time.Now().UTC().Truncate(time.Second)
	base := unitProfileBase{Verification: prefetchTestBase, ABI: "abi"}
	target, jobs, err := resolveShippedComposition(environment.DefaultDefinition(), fixturePins(t), base, start)
	if err != nil {
		t.Fatal(err)
	}
	rows := map[string]ToolUnitJob{}
	release := target
	release.ValidUntil = start.Add(time.Minute)
	composition := *target.Composition
	for _, job := range jobs {
		job.FrozenDigest = strings.Repeat("d", 64)
		install := job.Input.InstalledKey(job.FrozenDigest)
		unit := artifact.ToolUnit{QueueKey: job.Key, InstallKey: install, AttemptID: "attempt-" + job.Input.Tool, EngineID: base.Verification.Base.EngineID,
			Volume: "pandbox-fixture-" + job.Input.Tool, ManifestSHA256: strings.Repeat("b", 64), Verification: base.Verification.Key(install),
			Exports: artifact.ToolExports{BinDirectories: []string{"bin"}, Executables: []string{job.Input.Tool}}}
		job.Status, job.Stage, job.Published = ArtifactReady, "verified", &unit
		rows[job.Key] = job
		composition.Units = append(composition.Units, unit)
	}
	release.Composition = &composition
	release.WorkspaceBuildKey, release.EnvironmentFingerprint, err = release.Identity()
	if err != nil {
		t.Fatal(err)
	}
	desired := release
	pending := composition
	pending.Units = nil
	desired.Composition = &pending
	profile := environment.Profile{ID: environment.DefaultProfileID, Revision: 1, Definition: environment.DefaultDefinition(), UnitDesired: &desired, UnitReady: &release}
	if profile.PublishedComposition() == nil {
		t.Fatal("the fixture release is not published")
	}
	for _, test := range []struct {
		name         string
		confirmation time.Duration
		acknowledged bool
	}{
		{"the observation holds", time.Second, true},
		{"it expires during the confirmation", 2 * time.Minute, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			now := start
			repo := &reconcileClockRepository{profile: profile, rows: rows, confirm: func() { now = now.Add(test.confirmation) }}
			w := &Worker{repository: repo, builder: prefetchTestBuilder{}, id: "worker", now: func() time.Time { return now }}
			if err := w.completeUnitReconcile(context.Background(), repo, WorkerState{RequestedRevision: 2, CompletedRevision: 1}); err != nil {
				t.Fatal(err)
			}
			if acknowledged := len(repo.acknowledged) == 1; acknowledged != test.acknowledged || acknowledged && !repo.acknowledged[0].Equal(now) {
				t.Fatalf("acknowledged at %v, clock %v", repo.acknowledged, now)
			}
		})
	}
}
