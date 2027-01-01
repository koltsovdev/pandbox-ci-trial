package tools

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/koltsovdev/pandbox/internal/artifact"
	"github.com/koltsovdev/pandbox/internal/environment"
)

// preparationFixture is one profile with a PostgreSQL "latest" service. Its
// repository fails on demand at each call of the preparation path, and its
// Retry consumption applies the store's fingerprint rule.
type preparationFixture struct {
	demandCatalogFixture
	unitProfileRepository
	profile   environment.Profile
	fail      map[string]error
	records   []environment.PreparationFailure
	consumed  []bool
	cleared   int
	published int
}

func (r *preparationFixture) ListDesiredEnvironmentProfiles(context.Context) ([]environment.Profile, error) {
	if err := r.fail["list"]; err != nil {
		return nil, err
	}
	return []environment.Profile{r.profile}, nil
}
func (r *preparationFixture) ListToolUnits(context.Context, []string) (map[string]ToolUnitJob, error) {
	return nil, r.fail["units"]
}
func (r *preparationFixture) ReadComponentCatalog(ctx context.Context, key ComponentCatalogKey) (ComponentCatalog, error) {
	if err := r.fail["read"]; err != nil {
		return ComponentCatalog{}, err
	}
	return r.demandCatalogFixture.ReadComponentCatalog(ctx, key)
}
func (r *preparationFixture) RequestComponentCatalog(ctx context.Context, key ComponentCatalogKey, request CatalogRequest, now time.Time) (ComponentCatalog, error) {
	if err := r.fail["request"]; err != nil {
		return ComponentCatalog{}, err
	}
	return r.demandCatalogFixture.RequestComponentCatalog(ctx, key, request, now)
}

// MarkEnvironmentRetryScheduledCAS applies the store filter: an empty
// fingerprint requires Desired to be absent, any other must match a target.
func (r *preparationFixture) MarkEnvironmentRetryScheduledCAS(_ context.Context, _ string, revision, sequence int64, fingerprint string, _ time.Time) (bool, error) {
	if err := r.fail["retry"]; err != nil {
		return false, err
	}
	p := r.profile
	matches := fingerprint == "" && p.Desired == nil ||
		fingerprint != "" && (p.Desired != nil && p.Desired.EnvironmentFingerprint == fingerprint || p.UnitDesired != nil && p.UnitDesired.EnvironmentFingerprint == fingerprint)
	if revision != p.Revision || sequence != p.RetrySequence || !p.RetryRequested || !matches {
		return false, nil
	}
	r.profile.RetryRequested = false
	return true, nil
}
func (r *preparationFixture) SetToolCompositionDesired(_ context.Context, _ environment.Profile, target environment.Resolution, _ time.Time) (bool, error) {
	if err := r.fail["desired"]; err != nil {
		return false, err
	}
	r.profile.UnitDesired = &target
	return true, nil
}
func (r *preparationFixture) ConfirmToolUnitUse(context.Context, []artifact.ToolUnit) (bool, error) {
	return true, r.fail["confirm"]
}
func (r *preparationFixture) PublishToolComposition(context.Context, environment.Profile, environment.Resolution, time.Time) (bool, error) {
	if err := r.fail["publish"]; err != nil {
		return false, err
	}
	r.published++
	return true, nil
}
func (r *preparationFixture) RecordProfilePreparationFailureCAS(_ context.Context, profile environment.Profile, failure environment.PreparationFailure, consumeRetry bool) (bool, error) {
	r.records = append(r.records, failure)
	r.consumed = append(r.consumed, consumeRetry)
	r.profile.PreparationFailure = &failure
	if consumeRetry {
		r.profile.RetryRequested = false
	}
	return true, nil
}
func (r *preparationFixture) ClearProfilePreparationFailureCAS(context.Context, environment.Profile) (bool, error) {
	r.cleared++
	r.profile.PreparationFailure = nil
	return true, nil
}

type failingUnitBase struct{ unitBuilder }

func (failingUnitBase) toolUnitBase(context.Context, string) (artifact.ToolUnitVerification, string, error) {
	return artifact.ToolUnitVerification{}, "", errors.New("raw docker text")
}

func postgresDefinition() environment.Definition {
	return environment.Definition{Tools: []environment.ToolChoice{}, Services: []environment.ServiceChoice{{ID: "postgres", Selector: environment.Selector{Kind: environment.SelectLatest}}}}
}

func postgresRelease(index, platform string) ComponentRelease {
	return ComponentRelease{Version: "18.1", Backend: "docker", SourceIdentity: "docker.io/library/postgres@" + index, IndexDigest: index, PlatformDigest: platform}
}

func newPreparationFixture(now time.Time, latest *ComponentRelease, refresh CatalogRefresh) (*preparationFixture, *Worker) {
	config := WorkerConfig{UnitVolumes: true, Service: ServiceConfig{BaseImage: "base"}}
	key := config.Service.ComponentKey("services", "postgres")
	c := ComponentCatalog{ID: key.StorageID(), Key: key, Revision: 1, Complete: true, Releases: []ComponentRelease{}, Refresh: refresh}
	if latest != nil {
		c.Releases = []ComponentRelease{*latest}
		c.Latest = &ComponentLatest{Release: *latest, ObservedAt: now.Add(-time.Minute), ValidUntil: now.Add(time.Hour)}
	}
	fixture := &preparationFixture{demandCatalogFixture: demandCatalogFixture{catalogs: map[string]ComponentCatalog{key.StorageID(): c}}, fail: map[string]error{},
		profile: environment.Profile{ID: "profile", Revision: 3, Status: "preparing", Definition: postgresDefinition()}}
	clock := now
	worker := &Worker{repository: fixture, builder: &catalogRetryUnitBuilder{}, now: func() time.Time { return clock }, config: config}
	return fixture, worker
}

// captureWarnings records the structured warnings of one test.
func captureWarnings(t *testing.T) func() []map[string]any {
	t.Helper()
	var buffer bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&buffer, &slog.HandlerOptions{Level: slog.LevelWarn})))
	t.Cleanup(func() { slog.SetDefault(previous) })
	return func() []map[string]any {
		var records []map[string]any
		for _, line := range strings.Split(strings.TrimSpace(buffer.String()), "\n") {
			if line == "" {
				continue
			}
			var record map[string]any
			if err := json.Unmarshal([]byte(line), &record); err != nil {
				t.Fatal(err)
			}
			records = append(records, record)
		}
		buffer.Reset()
		return records
	}
}

func TestProfilePreparationBackoffIsOneFiveFifteenSixtyThenHourly(t *testing.T) {
	want := []time.Duration{time.Minute, 5 * time.Minute, 15 * time.Minute, time.Hour, time.Hour, time.Hour}
	for i, delay := range want {
		if got := ProfilePreparationRetryDelay(int64(i + 1)); got != delay {
			t.Fatalf("attempt %d delay=%s want %s", i+1, got, delay)
		}
	}
	if ProfilePreparationRetryDelay(0) != time.Minute {
		t.Fatal("a first failure must wait one minute")
	}
}

// Guard: every failure the preparation path can produce carries a known code,
// its stage, a fixed message and an owner, and never the raw error text.
func TestEveryProfilePreparationFailureIsClassified(t *testing.T) {
	now := time.Now().UTC()
	healthy := postgresRelease("sha256:"+strings.Repeat("a", 64), "sha256:"+strings.Repeat("b", 64))
	expired := CatalogRefresh{Phase: CatalogFailed, Generation: 4, Failure: &CatalogFailure{Code: "upstream_denied", Message: "The version provider rejected the refresh. Saved versions remain available.", OccurredAt: now.Add(-time.Hour)}}
	raw := errors.New("raw provider secret text")
	for _, tc := range []struct {
		name      string
		latest    *ComponentRelease
		refresh   CatalogRefresh
		fail      map[string]error
		selector  *environment.Selector
		builder   any
		code      string
		owner     string
		component string
	}{
		{name: "catalog failure", refresh: expired, code: "upstream_denied", owner: preparationOwnerCatalog, component: "services:postgres"},
		{name: "service digest missing", latest: &ComponentRelease{Version: "18.1", Backend: "docker"}, code: "service_identity_incomplete", owner: preparationOwnerProfile, component: "services:postgres"},
		{name: "invalid selector", latest: &healthy, selector: &environment.Selector{Kind: "pinned"}, code: "invalid_version_selector", owner: preparationOwnerProfile, component: "services:postgres"},
		{name: "catalog read", latest: &healthy, fail: map[string]error{"read": raw}, code: "store_unavailable", owner: preparationOwnerInfrastructure, component: "services:postgres"},
		{name: "catalog target limit", refresh: CatalogRefresh{Phase: CatalogIdle}, fail: map[string]error{"request": fmt.Errorf("%w: failed targets", ErrCatalogTargetLimit)}, code: "catalog_target_limit", owner: preparationOwnerProfile, component: "services:postgres"},
		{name: "catalog request", refresh: CatalogRefresh{Phase: CatalogIdle}, fail: map[string]error{"request": raw}, code: "store_unavailable", owner: preparationOwnerInfrastructure, component: "services:postgres"},
		{name: "target write", latest: &healthy, fail: map[string]error{"desired": raw}, code: "store_unavailable", owner: preparationOwnerInfrastructure},
		{name: "target write deadline", latest: &healthy, fail: map[string]error{"desired": fmt.Errorf("write: %w", context.DeadlineExceeded)}, code: "preparation_timeout", owner: preparationOwnerProfile},
		{name: "publication", latest: &healthy, fail: map[string]error{"publish": raw}, code: "store_unavailable", owner: preparationOwnerInfrastructure},
		{name: "profile listing", fail: map[string]error{"list": raw}, code: "store_unavailable", owner: preparationOwnerInfrastructure},
		{name: "unit listing", fail: map[string]error{"units": raw}, code: "store_unavailable", owner: preparationOwnerInfrastructure},
		{name: "unit base", builder: failingUnitBase{}, code: "unit_base_unavailable", owner: preparationOwnerInfrastructure},
	} {
		t.Run(tc.name, func(t *testing.T) {
			warnings := captureWarnings(t)
			fixture, worker := newPreparationFixture(now, tc.latest, tc.refresh)
			for site, err := range tc.fail {
				fixture.fail[site] = err
			}
			if tc.selector != nil {
				fixture.profile.Definition.Services[0].Selector = *tc.selector
			}
			if tc.builder != nil {
				worker.builder = tc.builder
			}
			passErr := worker.reconcileComponentProfiles(t.Context(), false)
			var failure *PreparationError
			if passErr != nil {
				failure = classifyPreparationError(passErr)
			} else {
				logged := warnings()
				if len(logged) != 1 {
					t.Fatalf("warnings=%v records=%+v", logged, fixture.records)
				}
				record := logged[0]
				failure = &PreparationError{Code: fmt.Sprint(record["error_code"]), Stage: fmt.Sprint(record["stage"]), Owner: fmt.Sprint(record["failure_owner"])}
				if component, ok := record["component"]; ok {
					failure.Component = fmt.Sprint(component)
				}
				if strings.Contains(fmt.Sprint(record), "raw provider secret") {
					t.Fatalf("raw error text logged: %v", record)
				}
			}
			if failure.Code == "preparation_internal" || failure.Code != tc.code || failure.Owner != tc.owner || failure.Stage == "" || failure.Component != tc.component {
				t.Fatalf("failure=%+v want code=%s owner=%s component=%s", failure, tc.code, tc.owner, tc.component)
			}
			if known, ok := preparationCodes[failure.Code]; ok && known.message == "" || !ok && failure.Owner != preparationOwnerCatalog {
				t.Fatalf("code %q has no fixed message", failure.Code)
			}
			if wantRecord := tc.owner == preparationOwnerProfile; (len(fixture.records) == 1) != wantRecord {
				t.Fatalf("records=%+v", fixture.records)
			}
		})
	}
	if classifyPreparationError(errors.New("unwrapped")).Code != "preparation_internal" {
		t.Fatal("an unclassified error must stay visible to this guard")
	}
}

func TestProfileOwnedFailureBacksOffAndRetryStartsAgain(t *testing.T) {
	now := time.Now().UTC()
	fixture, worker := newPreparationFixture(now, &ComponentRelease{Version: "18.1", Backend: "docker"}, CatalogRefresh{Phase: CatalogIdle})
	clock := now
	worker.now = func() time.Time { return clock }
	warnings := captureWarnings(t)
	pass := func(at time.Time) {
		t.Helper()
		clock = at
		if err := worker.reconcileComponentProfiles(t.Context(), false); err != nil {
			t.Fatal(err)
		}
	}
	pass(now)
	first := fixture.records[0]
	if first.Code != "service_identity_incomplete" || first.Attempts != 1 || !first.NextAttemptAt.Equal(now.Add(time.Minute)) || first.Component != "services:postgres" {
		t.Fatalf("first=%+v", first)
	}
	pass(now.Add(30 * time.Second))
	if len(fixture.records) != 1 || len(warnings()) != 1 {
		t.Fatalf("backoff did not hold the next attempt: %+v", fixture.records)
	}
	pass(now.Add(61 * time.Second))
	if second := fixture.records[1]; second.Attempts != 2 || !second.NextAttemptAt.Equal(now.Add(61*time.Second+5*time.Minute)) {
		t.Fatalf("second=%+v", second)
	}
	// Retry: a new sequence starts the ladder again and the failed attempt
	// consumes the profile-owned Retry instead of leaving it pending.
	fixture.profile.RetryRequested, fixture.profile.RetrySequence = true, fixture.profile.RetrySequence+1
	pass(now.Add(2 * time.Minute))
	third := fixture.records[2]
	if third.Attempts != 1 || !fixture.consumed[2] || fixture.profile.RetryRequested || third.RetrySequence != fixture.profile.RetrySequence {
		t.Fatalf("retry did not restart the backoff: %+v consumed=%v requested=%t", third, fixture.consumed, fixture.profile.RetryRequested)
	}
	// An edit that changes the target ends the record too.
	edited := fixture.profile
	edited.Definition.Services = []environment.ServiceChoice{{ID: "postgres", Selector: environment.Selector{Kind: environment.SelectExact, Version: "17.2"}}}
	if edited.PreparationFailureFor() != nil || preparationBackingOff(edited, now.Add(2*time.Minute)) {
		t.Fatal("an edited target is still held back")
	}
	// Success clears the record.
	key := worker.config.Service.ComponentKey("services", "postgres")
	healthy := fixture.catalogs[key.StorageID()]
	release := postgresRelease("sha256:"+strings.Repeat("a", 64), "sha256:"+strings.Repeat("b", 64))
	healthy.Releases, healthy.Latest = []ComponentRelease{release}, &ComponentLatest{Release: release, ObservedAt: now, ValidUntil: now.Add(2 * time.Hour)}
	fixture.catalogs[key.StorageID()] = healthy
	pass(now.Add(4 * time.Minute))
	if fixture.cleared != 1 || fixture.profile.PreparationFailure != nil || fixture.published != 1 {
		t.Fatalf("success kept the record: cleared=%d published=%d", fixture.cleared, fixture.published)
	}
}

// A catalog failure belongs to the catalog: the profile keeps evaluating it
// every pass, records nothing, and logs it once per change.
func TestCatalogOwnedFailureIsLoggedOncePerChange(t *testing.T) {
	now := time.Now().UTC()
	refresh := CatalogRefresh{Phase: CatalogFailed, Generation: 4, Failure: &CatalogFailure{Code: "upstream_denied", Message: "denied", OccurredAt: now.Add(-time.Hour)}}
	fixture, worker := newPreparationFixture(now, nil, refresh)
	warnings := captureWarnings(t)
	for range 3 {
		if err := worker.reconcileComponentProfiles(t.Context(), false); err != nil {
			t.Fatal(err)
		}
	}
	if logged := warnings(); len(logged) != 1 || logged[0]["error_code"] != "upstream_denied" || len(fixture.records) != 0 {
		t.Fatalf("warnings=%v records=%v", logged, fixture.records)
	}
	key := worker.config.Service.ComponentKey("services", "postgres")
	c := fixture.catalogs[key.StorageID()]
	c.Refresh.Failure = &CatalogFailure{Code: "catalog_incomplete", Message: "incomplete"}
	fixture.catalogs[key.StorageID()] = c
	if err := worker.reconcileComponentProfiles(t.Context(), false); err != nil {
		t.Fatal(err)
	}
	if logged := warnings(); len(logged) != 1 || logged[0]["error_code"] != "catalog_incomplete" {
		t.Fatalf("changed failure not logged: %v", logged)
	}
}

// A legacy profile carries only the Desired fingerprint. Its catalog Retry
// must be consumed, or Retry stays pending and disabled.
func TestLegacyDesiredCatalogRetryIsConsumed(t *testing.T) {
	now := time.Now().UTC()
	refresh := CatalogRefresh{Phase: CatalogFailed, Generation: 5, Failure: &CatalogFailure{Code: "upstream_denied", Message: "denied", OccurredAt: now.Add(-time.Hour)}}
	fixture, worker := newPreparationFixture(now, nil, refresh)
	fixture.profile.Desired = &environment.Resolution{EnvironmentFingerprint: "legacy-fingerprint"}
	fixture.profile.RetryRequested, fixture.profile.RetrySequence = true, 2
	fixture.profile.RetryFingerprint = "legacy-fingerprint"
	fixture.profile.RetryCatalogGenerations = map[string]int64{"services:postgres": 4}
	captureWarnings(t)
	if err := worker.reconcileComponentProfiles(t.Context(), false); err != nil {
		t.Fatal(err)
	}
	if fixture.profile.RetryRequested {
		t.Fatal("legacy Desired fingerprint left the catalog Retry pending")
	}
}

func TestPreparationProjectsTheProfileFailureRecord(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	failedAt, next := now.Add(-time.Minute), now.Add(4*time.Minute)
	profile := environment.Profile{ID: "profile", Revision: 3, Status: "preparing", Definition: postgresDefinition(), RetrySequence: 2}
	profile.PreparationFailure = &environment.PreparationFailure{Definition: profile.Definition.PublicationDefinition(), RetrySequence: 2, Code: "service_identity_incomplete",
		Stage: preparationStageResolving, Component: "services:postgres", Message: preparationCodes["service_identity_incomplete"].message, Attempts: 2, FailedAt: failedAt, NextAttemptAt: next}
	key := ServiceConfig{}.ComponentKey("services", "postgres")
	release := postgresRelease("sha256:"+strings.Repeat("a", 64), "")
	catalogs := map[string]ComponentCatalog{"services:postgres": {Key: key, Latest: &ComponentLatest{Release: release, ObservedAt: now, ValidUntil: now.Add(time.Hour)}}}
	projected := ProjectProfilePreparation(profile, nil, catalogs, WorkerState{HeartbeatAt: now}, now)
	p := projected.Preparation
	if p.State != "retry_wait" || p.ReasonCode != "service_identity_incomplete" || p.Component != "PostgreSQL" || p.Attempt != 2 || !p.CanRetry ||
		p.NextAttemptAt == nil || !p.NextAttemptAt.Equal(next) || p.FailedAt == nil || !p.FailedAt.Equal(failedAt) {
		t.Fatalf("preparation=%+v", p)
	}
	if projected.Admission == nil || projected.Admission.NextAttemptAt == nil || !projected.Admission.NextAttemptAt.Equal(next) {
		t.Fatalf("admission did not see the next attempt: %+v", projected.Admission)
	}
	encoded, _ := json.Marshal(p)
	if !strings.Contains(string(encoded), `"component":"PostgreSQL"`) || !strings.Contains(string(encoded), `"failed_at"`) {
		t.Fatalf("API fields missing: %s", encoded)
	}
	// After a Retry the old record no longer applies.
	profile.RetrySequence = 3
	if again := ProjectProfilePreparation(profile, nil, catalogs, WorkerState{HeartbeatAt: now}, now).Preparation; again.State == "retry_wait" || again.FailedAt != nil {
		t.Fatalf("stale record projected: %+v", again)
	}
	// A catalog failure reports its component and time.
	failed := ComponentCatalog{Key: key, Refresh: CatalogRefresh{Phase: CatalogFailed, Generation: 4, Failure: &CatalogFailure{Code: "upstream_denied", Message: "denied", OccurredAt: failedAt}}}
	catalogFailure := ProjectProfilePreparation(environment.Profile{ID: "profile", Revision: 3, Definition: postgresDefinition()}, nil, map[string]ComponentCatalog{"services:postgres": failed}, WorkerState{HeartbeatAt: now}, now).Preparation
	if catalogFailure.State != "failed" || catalogFailure.Component != "PostgreSQL" || catalogFailure.FailedAt == nil || !catalogFailure.FailedAt.Equal(failedAt) {
		t.Fatalf("catalog failure=%+v", catalogFailure)
	}
}

// A pending catalog decides nothing. When Latest expires between attempts, the
// failure record, its attempt count and the owner's view stay until a real
// outcome: the next failed attempt counts on, and only a recorded target
// clears the record.
func TestPendingCatalogKeepsTheProfileFailureRecord(t *testing.T) {
	now := time.Now().UTC()
	incomplete := ComponentRelease{Version: "18.1", Backend: "docker"}
	fixture, worker := newPreparationFixture(now, &incomplete, CatalogRefresh{Phase: CatalogIdle})
	clock := now
	worker.now = func() time.Time { return clock }
	warnings := captureWarnings(t)
	pass := func(at time.Time) {
		t.Helper()
		clock = at
		if err := worker.reconcileComponentProfiles(t.Context(), false); err != nil {
			t.Fatal(err)
		}
	}
	key := worker.config.Service.ComponentKey("services", "postgres")
	observe := func(release ComponentRelease, validUntil time.Time) {
		c := fixture.catalogs[key.StorageID()]
		c.Releases, c.Latest = []ComponentRelease{release}, &ComponentLatest{Release: release, ObservedAt: clock, ValidUntil: validUntil}
		fixture.catalogs[key.StorageID()] = c
	}
	pass(now)
	if len(fixture.records) != 1 || fixture.records[0].Attempts != 1 {
		t.Fatalf("first attempt not recorded: %+v", fixture.records)
	}
	// Latest expires before the next attempt, which then waits on a refresh.
	observe(incomplete, now.Add(30*time.Second))
	pass(now.Add(61 * time.Second))
	if record := fixture.profile.PreparationFailure; fixture.cleared != 0 || record == nil || record.Attempts != 1 || len(fixture.records) != 1 || len(warnings()) != 1 {
		t.Fatalf("a pending catalog decided the attempt: cleared=%d record=%+v warnings=%d", fixture.cleared, record, len(warnings()))
	}
	// Meanwhile the owner still sees the failure. The attempt is due, so no
	// next attempt time is promised.
	waiting := ProjectProfilePreparation(fixture.profile, nil, map[string]ComponentCatalog{"services:postgres": fixture.catalogs[key.StorageID()]}, WorkerState{HeartbeatAt: clock}, clock).Preparation
	if waiting.State != "retry_wait" || waiting.ReasonCode != "service_identity_incomplete" || waiting.Attempt != 1 || waiting.NextAttemptAt != nil || waiting.FailedAt == nil || !waiting.FailedAt.Equal(now) {
		t.Fatalf("waiting preparation=%+v", waiting)
	}
	// The refresh brings the same unusable release: the ladder goes on.
	observe(incomplete, now.Add(time.Hour))
	pass(now.Add(2 * time.Minute))
	if len(fixture.records) != 2 || fixture.records[1].Attempts != 2 || !fixture.records[1].NextAttemptAt.Equal(now.Add(7*time.Minute)) {
		t.Fatalf("the count did not survive the pending catalog: %+v", fixture.records)
	}
	// A usable release is the real outcome that clears the record.
	observe(postgresRelease("sha256:"+strings.Repeat("a", 64), "sha256:"+strings.Repeat("b", 64)), now.Add(2*time.Hour))
	pass(now.Add(8 * time.Minute))
	if fixture.cleared != 1 || fixture.profile.PreparationFailure != nil || fixture.published != 1 {
		t.Fatalf("a recorded target kept the record: cleared=%d published=%d", fixture.cleared, fixture.published)
	}
}

// The owner of an exact pin is not told to pin a version: the projection says
// how the failing component is selected.
func TestPreparationReportsTheFailingSelectorKind(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	key := ServiceConfig{}.ComponentKey("services", "postgres")
	exact := environment.Definition{Tools: []environment.ToolChoice{}, Services: []environment.ServiceChoice{{ID: "postgres", Selector: environment.Selector{Kind: environment.SelectExact, Version: "17.2"}}}}
	failure := &CatalogFailure{Code: "invalid_metadata", Message: "unusable", OccurredAt: now.Add(-time.Minute)}
	failed := ComponentCatalog{Key: key, Refresh: CatalogRefresh{Phase: CatalogFailed, Generation: 4, Continuation: CatalogContinuation{Exact: "17.2"}, Failure: failure}}
	pinned := ProjectProfilePreparation(environment.Profile{ID: "profile", Revision: 3, Definition: exact}, nil, map[string]ComponentCatalog{"services:postgres": failed}, WorkerState{HeartbeatAt: now}, now).Preparation
	if pinned.State != "failed" || pinned.ReasonCode != "invalid_metadata" || pinned.SelectorKind != "exact" {
		t.Fatalf("exact pin=%+v", pinned)
	}
	failed.Refresh.Continuation.Exact = ""
	latest := ProjectProfilePreparation(environment.Profile{ID: "profile", Revision: 3, Definition: postgresDefinition()}, nil, map[string]ComponentCatalog{"services:postgres": failed}, WorkerState{HeartbeatAt: now}, now).Preparation
	if latest.State != "failed" || latest.SelectorKind != "latest" {
		t.Fatalf("latest=%+v", latest)
	}
	// A profile-owned record names the selector of its component too.
	profile := environment.Profile{ID: "profile", Revision: 3, Status: "preparing", Definition: exact}
	profile.PreparationFailure = &environment.PreparationFailure{Definition: exact.PublicationDefinition(), Code: "service_identity_incomplete", Component: "services:postgres",
		Message: preparationCodes["service_identity_incomplete"].message, Attempts: 1, FailedAt: now, NextAttemptAt: now.Add(time.Minute)}
	release := postgresRelease("sha256:"+strings.Repeat("a", 64), "")
	release.Version = "17.2"
	owned := ProjectProfilePreparation(profile, nil, map[string]ComponentCatalog{"services:postgres": {Key: key, Releases: []ComponentRelease{release}}}, WorkerState{HeartbeatAt: now}, now).Preparation
	if owned.State != "retry_wait" || owned.SelectorKind != "exact" {
		t.Fatalf("profile-owned=%+v", owned)
	}
}

// A due record is "trying again now" only while a live worker can try. When
// the builder is not responding, or resumes after an expired claim, the
// projection says so; the record adds only its attempt count and time.
func TestUnavailableBuilderIsNotReportedAsRetrying(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	failedAt := now.Add(-2 * time.Minute)
	record := func(definition environment.Definition, component string) *environment.PreparationFailure {
		return &environment.PreparationFailure{Definition: definition.PublicationDefinition(), Code: "service_identity_incomplete", Stage: preparationStageResolving,
			Component: component, Message: preparationCodes["service_identity_incomplete"].message, Attempts: 3, FailedAt: failedAt, NextAttemptAt: now.Add(-time.Minute)}
	}
	live, stale := WorkerState{HeartbeatAt: now}, WorkerState{HeartbeatAt: now.Add(-time.Hour)}
	unavailable := func(t *testing.T, p *environment.Preparation, code string) {
		t.Helper()
		if p.State != "unknown" || p.ReasonCode != code || strings.Contains(p.Reason, "digest") || p.Attempt != 3 ||
			p.FailedAt == nil || !p.FailedAt.Equal(failedAt) || p.NextAttemptAt != nil {
			t.Fatalf("preparation=%+v", p)
		}
	}

	// Catalog path: Latest expired, so the due attempt waits on a refresh.
	profile := environment.Profile{ID: "profile", Revision: 3, Status: "preparing", Definition: postgresDefinition()}
	profile.PreparationFailure = record(profile.Definition, "services:postgres")
	key := ServiceConfig{}.ComponentKey("services", "postgres")
	release := postgresRelease("sha256:"+strings.Repeat("a", 64), "")
	expired := ComponentCatalog{Key: key, Releases: []ComponentRelease{release}, Latest: &ComponentLatest{Release: release, ObservedAt: now.Add(-2 * time.Hour), ValidUntil: now.Add(-time.Hour)}}
	catalogs := map[string]ComponentCatalog{"services:postgres": expired}
	if p := ProjectProfilePreparation(profile, nil, catalogs, live, now).Preparation; p.State != "retry_wait" || p.ReasonCode != "service_identity_incomplete" || p.NextAttemptAt != nil {
		t.Fatalf("live worker, due attempt=%+v", p)
	}
	unavailable(t, ProjectProfilePreparation(profile, nil, catalogs, stale, now).Preparation, "worker_unavailable")
	lease := now.Add(-time.Minute)
	running := expired
	running.Refresh = CatalogRefresh{Phase: CatalogRunning, Generation: 2, StartedAt: now.Add(-5 * time.Minute), LeaseUntil: &lease}
	unavailable(t, ProjectProfilePreparation(profile, nil, map[string]ComponentCatalog{"services:postgres": running}, live, now).Preparation, "catalog_lease_expired")

	// Unit path: a recorded target whose unit is queued, then building on an
	// expired lease.
	base := artifact.LocalImage{EngineID: "engine", ImageID: "sha256:" + strings.Repeat("a", 64), Platform: "linux/amd64"}
	verification := artifact.ToolUnitVerification{Base: base, Runtime: "runtime", Policy: "policy"}
	definition := environment.Definition{Tools: []environment.ToolChoice{{ID: "codex", Selector: environment.Selector{Kind: environment.SelectExact, Version: "0.174.0"}}}, Services: []environment.ServiceChoice{}}
	input := artifact.ToolInputs{Tool: "codex", Backend: "npm:@openai/codex", Version: "0.174.0", Platform: base.Platform, BaseABI: "abi", Recipe: "recipe"}
	unitKey := input.QueueKey()
	units := environment.Profile{ID: "units", Revision: 1, Definition: definition,
		UnitDesired: &environment.Resolution{Composition: &environment.ToolComposition{Definition: definition.PublicationDefinition(), Verification: verification, Keys: []string{unitKey}}}}
	units.PreparationFailure = record(definition, "tools:codex")
	rows := map[string]ToolUnitJob{unitKey: {Key: unitKey, Input: input, Verification: verification, Status: ArtifactQueued}}
	if p := ProjectToolComposition(units, rows, nil, live, ServiceConfig{}, now).Preparation; p.State != "retry_wait" || p.NextAttemptAt != nil {
		t.Fatalf("live worker, queued unit=%+v", p)
	}
	unavailable(t, ProjectToolComposition(units, rows, nil, stale, ServiceConfig{}, now).Preparation, "worker_unavailable")
	rows[unitKey] = ToolUnitJob{Key: unitKey, Input: input, Verification: verification, Status: ArtifactBuilding, LeaseUntil: &lease}
	unavailable(t, ProjectToolComposition(units, rows, nil, live, ServiceConfig{}, now).Preparation, "unit_lease_expired")
}
