package tools

import (
	"context"
	"errors"
	"fmt"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/koltsovdev/pandbox/internal/artifact"
	"github.com/koltsovdev/pandbox/internal/environment"
	appRuntime "github.com/koltsovdev/pandbox/internal/runtime"
)

var prefetchTestBase = artifact.ToolUnitVerification{
	Base:    artifact.LocalImage{EngineID: "engine", ImageID: "sha256:" + strings.Repeat("c", 64), Platform: "linux/amd64"},
	Runtime: "runtime", Policy: "policy",
}

type prefetchTestBuilder struct{ unitBuilder }

func (prefetchTestBuilder) toolUnitBase(context.Context, string) (artifact.ToolUnitVerification, string, error) {
	return prefetchTestBase, "abi", nil
}

// prefetchTestRepository keeps profiles, catalogs and the stored Worker
// observation in memory, and records every publication.
type prefetchTestRepository struct {
	WorkerRepository
	unitProfileRepository
	mu        sync.Mutex
	profiles  []environment.Profile
	catalogs  map[string]ComponentCatalog
	published map[string]environment.Resolution
	report    *ServiceImageReport
	writeErr  error
	// refusals answers that many report writes like a store whose Worker
	// state another instance still owns; writes counts every attempt.
	refusals int
	writes   int
	events   []string
	// scans counts the profile listings made by the service image prefetch.
	scans int
}

func (r *prefetchTestRepository) event(format string, args ...any) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.events = append(r.events, fmt.Sprintf(format, args...))
}

func (r *prefetchTestRepository) ListDesiredEnvironmentProfiles(context.Context) ([]environment.Profile, error) {
	scan := calledFrom("listServiceImageNeeds")
	r.mu.Lock()
	defer r.mu.Unlock()
	if scan {
		r.scans++
	}
	return slices.Clone(r.profiles), nil
}

func (r *prefetchTestRepository) scanCount() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.scans
}

// calledFrom tells the prefetch's profile listing from the other Worker jobs'.
func calledFrom(function string) bool {
	pc := make([]uintptr, 32)
	frames := runtime.CallersFrames(pc[:runtime.Callers(2, pc)])
	for {
		frame, more := frames.Next()
		if strings.HasSuffix(frame.Function, "."+function) {
			return true
		}
		if !more {
			return false
		}
	}
}

func (r *prefetchTestRepository) MarkEnvironmentRetryScheduledCAS(context.Context, string, int64, int64, string, time.Time) (bool, error) {
	return false, errors.New("no retry in this fixture")
}

func (r *prefetchTestRepository) ListToolUnits(context.Context, []string) (map[string]ToolUnitJob, error) {
	return map[string]ToolUnitJob{}, nil
}

func (r *prefetchTestRepository) ReadComponentCatalog(_ context.Context, key ComponentCatalogKey) (ComponentCatalog, error) {
	return r.catalogs[key.Kind+":"+key.ID], nil
}

func (r *prefetchTestRepository) RequestComponentCatalog(_ context.Context, key ComponentCatalogKey, _ CatalogRequest, _ time.Time) (ComponentCatalog, error) {
	return r.catalogs[key.Kind+":"+key.ID], nil
}

func (r *prefetchTestRepository) SetToolCompositionDesired(_ context.Context, profile environment.Profile, desired environment.Resolution, _ time.Time) (bool, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for i := range r.profiles {
		if r.profiles[i].ID == profile.ID {
			r.profiles[i].UnitDesired = &desired
		}
	}
	return true, nil
}

func (r *prefetchTestRepository) ConfirmToolUnitUse(context.Context, []artifact.ToolUnit) (bool, error) {
	return true, nil
}

func (r *prefetchTestRepository) PublishToolComposition(_ context.Context, profile environment.Profile, release environment.Resolution, _ time.Time) (bool, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for i := range r.profiles {
		if r.profiles[i].ID == profile.ID {
			r.profiles[i].UnitReady = &release
		}
	}
	r.published[profile.ID] = release
	r.events = append(r.events, "publish "+profile.ID)
	return true, nil
}

func (r *prefetchTestRepository) RecordServiceImageReport(_ context.Context, report ServiceImageReport) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.writes++
	if r.refusals > 0 {
		r.refusals--
		return ErrWorkerOwnership
	}
	if r.writeErr != nil {
		return r.writeErr
	}
	report.Images = slices.Clone(report.Images)
	r.report = &report
	return nil
}

func (r *prefetchTestRepository) storedState(image string) string {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.report == nil {
		return ""
	}
	for _, observed := range r.report.Images {
		if observed.Image == image {
			return observed.State
		}
	}
	return ""
}

func (r *prefetchTestRepository) admitted(t *testing.T, id string, now time.Time) bool {
	t.Helper()
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, profile := range r.profiles {
		if profile.ID == id {
			return profile.DecideAdmission(now).State == environment.AdmissionAdmitted
		}
	}
	t.Fatalf("profile %s is missing", id)
	return false
}

func serviceTestRelease(version, seed string) ComponentRelease {
	return ComponentRelease{Version: version, IndexDigest: "sha256:" + strings.Repeat(seed, 64), PlatformDigest: "sha256:" + strings.Repeat(seed+"f", 32)}
}

// newPrefetchFixture builds profiles that each select one exact service and
// whose desired composition is already frozen, as after an upgrade.
func newPrefetchFixture(t *testing.T, now time.Time, services map[string]string) (*prefetchTestRepository, map[string]string) {
	t.Helper()
	repo := &prefetchTestRepository{catalogs: map[string]ComponentCatalog{}, published: map[string]environment.Resolution{}}
	images := map[string]string{}
	ids := slices.Sorted(func(yield func(string) bool) {
		for id := range services {
			if !yield(id) {
				return
			}
		}
	})
	for i, profileID := range ids {
		service := services[profileID]
		release := serviceTestRelease("7.0.29", string(rune('a'+i)))
		repo.catalogs["services:"+service] = ComponentCatalog{Releases: []ComponentRelease{release},
			Latest: &ComponentLatest{Release: release, ObservedAt: now, ValidUntil: now.Add(time.Hour)}}
		definition := environment.Definition{Tools: []environment.ToolChoice{}, Services: []environment.ServiceChoice{
			{ID: service, Selector: environment.Selector{Kind: environment.SelectExact, Version: release.Version}}}}
		profile := environment.Profile{ID: profileID, Active: true, Revision: 1, Definition: definition, Status: "preparing"}
		catalogs := map[string]ComponentCatalog{"services:" + service: repo.catalogs["services:"+service]}
		desired, _, err := resolveToolComposition(definition, catalogs, unitProfileBase{Verification: prefetchTestBase, ABI: "abi"}, now)
		if err != nil {
			t.Fatal(err)
		}
		profile.UnitDesired = &desired
		repo.profiles = append(repo.profiles, profile)
		images[profileID] = desired.Services[0].Image
	}
	return repo, images
}

func newPrefetchWorker(repo *prefetchTestRepository, materializer ServiceImageResolver, clock func() time.Time) *Worker {
	return &Worker{repository: repo, builder: prefetchTestBuilder{}, id: "worker-current", now: clock,
		config: WorkerConfig{UnitVolumes: true, ServiceImages: materializer, Service: ServiceConfig{Platform: "linux/amd64"}}}
}

// A held pull of one profile's image does not delay that profile or another
// one. The Worker still downloads only one image at a time.
func TestHeldServicePullDoesNotDelayProfilePublication(t *testing.T) {
	now := time.Now().UTC()
	repo, images := newPrefetchFixture(t, now, map[string]string{"profile-a": "mongo", "profile-b": "redis"})
	entered, release := make(chan string, 4), make(chan struct{})
	var mu sync.Mutex
	active, maxActive := 0, 0
	materializer := ServiceImageResolver{
		EnsureCachedImage: func(context.Context, string, string) (string, error) {
			return "", &appRuntime.ProvisioningFault{Reason: appRuntime.ServiceImagePrefetchMissing}
		},
		EnsureImage: func(ctx context.Context, image, _ string) (string, error) {
			mu.Lock()
			active++
			maxActive = max(maxActive, active)
			mu.Unlock()
			defer func() { mu.Lock(); active--; mu.Unlock() }()
			entered <- image
			select {
			case <-release:
				return image, nil
			case <-ctx.Done():
				return "", ctx.Err()
			}
		},
	}
	worker := newPrefetchWorker(repo, materializer, func() time.Time { return now })
	done := make(chan struct{})
	go func() {
		defer close(done)
		worker.prefetchServiceImages(t.Context())
	}()
	held := <-entered
	if held != images["profile-a"] {
		t.Fatalf("the first pull was %s, want profile-a's image", held)
	}
	// The observation says what is happening while the call is still open.
	if got := repo.storedState(images["profile-a"]); got != ServiceImagePulling {
		t.Fatalf("held pull stored as %q, want pulling", got)
	}
	if got := repo.storedState(images["profile-b"]); got != ServiceImageWaitingForDownload {
		t.Fatalf("second image stored as %q, want waiting_for_download", got)
	}
	// A second pass cannot start another download while one is held.
	worker.prefetchServiceImages(t.Context())
	published := make(chan error, 1)
	go func() { published <- worker.reconcileComponentProfiles(t.Context(), false) }()
	select {
	case err := <-published:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(10 * time.Second):
		close(release)
		t.Fatal("profile publication waited for the held service pull")
	}
	for _, id := range []string{"profile-a", "profile-b"} {
		if !repo.admitted(t, id, now) {
			t.Fatalf("%s was not admissible while a service pull was held", id)
		}
	}
	select {
	case image := <-entered:
		t.Fatalf("a second pull of %s started while one was held", image)
	default:
	}
	close(release)
	<-done
	if maxActive != 1 {
		t.Fatalf("%d Worker pulls ran at once", maxActive)
	}
	if got := repo.storedState(images["profile-a"]); got != ServiceImageAvailable {
		t.Fatalf("finished pull stored as %q", got)
	}
}

// The stored observation is display only. Deleting it, failing to write it,
// or finding a future next attempt left by an earlier Worker changes neither
// the inspections, nor the pulls, nor the publication.
func TestServiceImageObservationIsNeverAGate(t *testing.T) {
	run := func(t *testing.T, variant string) []string {
		start := time.Now().UTC()
		now := start
		repo, images := newPrefetchFixture(t, now, map[string]string{"profile-a": "mongo"})
		image := images["profile-a"]
		outage, cached := true, false
		materializer := ServiceImageResolver{
			EnsureCachedImage: func(context.Context, string, string) (string, error) {
				repo.event("inspect at +%s", now.Sub(start))
				if cached {
					return image, nil
				}
				return "", &appRuntime.ProvisioningFault{Reason: appRuntime.ServiceImagePrefetchMissing}
			},
			EnsureImage: func(context.Context, string, string) (string, error) {
				repo.event("pull at +%s", now.Sub(start))
				if outage {
					return "", errors.New("HTTP 503 Service Unavailable")
				}
				cached = true
				return image, nil
			},
		}
		worker := newPrefetchWorker(repo, materializer, func() time.Time { return now })
		switch variant {
		case "write fails":
			repo.writeErr = errors.New("storage unavailable")
		case "future next attempt from a previous Worker":
			later := start.Add(time.Hour)
			repo.report = &ServiceImageReport{InstanceID: "worker-previous", UpdatedAt: start, Images: []ServiceImageObservation{
				{Service: "mongo", Version: "7.0.29", Image: image, Platform: "linux/amd64", State: ServiceImageWaiting,
					ReasonCode: "service_registry_unavailable", NextAttemptAt: &later, ObservedAt: start}}}
		}
		pass := func(at time.Duration) {
			now = start.Add(at)
			worker.prefetchServiceImages(t.Context())
			if variant == "observation deleted" {
				repo.mu.Lock()
				repo.report = nil
				repo.mu.Unlock()
			}
			if err := worker.reconcileComponentProfiles(t.Context(), false); err != nil {
				t.Fatal(err)
			}
		}
		pass(0)
		pass(time.Second) // before the paced retry: no inspection, no pull
		outage = false
		pass(10 * time.Second)
		pass(11 * time.Second) // available: rechecked only after its interval
		pass(45 * time.Second)
		if !repo.admitted(t, "profile-a", now) {
			t.Fatal("the profile was not admissible")
		}
		return repo.events
	}
	baseline := run(t, "stored")
	want := []string{"inspect at +0s", "pull at +0s", "publish profile-a", "inspect at +10s", "pull at +10s", "inspect at +45s"}
	if !slices.Equal(baseline, want) {
		t.Fatalf("baseline work = %q, want %q", baseline, want)
	}
	for _, variant := range []string{"observation deleted", "write fails", "future next attempt from a previous Worker"} {
		t.Run(variant, func(t *testing.T) {
			if got := run(t, variant); !slices.Equal(got, baseline) {
				t.Fatalf("the observation changed the Worker's work:\n got  %q\n want %q", got, baseline)
			}
		})
	}
}

// Every failure gets a fixed reason and a paced recheck. Only a scheduled
// retry shows a next attempt. Profiles that share a digest share its state.
// The registry limit, the per-digest failures and a cached image of another
// platform go through the real Docker runtime in service_image_registry_test.go.
func TestServiceImageFailuresGetSafeReasonsAndPacedRechecks(t *testing.T) {
	for _, tc := range []struct {
		name      string
		inspect   error
		pull      error
		state     string
		code      string
		next      bool
		minimum   time.Duration
		pullCount int
	}{
		{name: "cache inspection fails", inspect: errors.New("Cannot connect to the Docker daemon at unix:///secret/path"),
			state: ServiceImageWaiting, code: "service_image_inspection_failed", next: true, minimum: 2 * time.Second},
		{name: "unclassified pull error", pull: errors.New("unexpected token at https://user:secret@registry.example"),
			state: ServiceImageWaiting, code: "service_image_unavailable", next: true, minimum: 2 * time.Second, pullCount: 1},
		{name: "registry unavailable with Retry-After", pull: &appRuntime.ProvisioningFault{Reason: "dependency_unavailable", RetryAfter: 10 * time.Minute, Cause: errors.New("HTTP 503")},
			state: ServiceImageWaiting, code: "service_registry_unavailable", next: true, minimum: 10 * time.Minute, pullCount: 1},
		{name: "credentials cannot be used", pull: &appRuntime.ProvisioningFault{Reason: appRuntime.RegistryCredentialsInvalid, Cause: errors.New("bad config")},
			state: ServiceImageBlocked, code: appRuntime.RegistryCredentialsInvalid, minimum: 2 * time.Second, pullCount: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			now := time.Now().UTC()
			repo, images := newPrefetchFixture(t, now, map[string]string{"profile-a": "mongo"})
			// A second profile needs the same digest.
			second := repo.profiles[0]
			second.ID = "profile-b"
			repo.profiles = append(repo.profiles, second)
			inspections, pulls := 0, 0
			materializer := ServiceImageResolver{
				EnsureCachedImage: func(context.Context, string, string) (string, error) {
					inspections++
					if tc.inspect != nil {
						return "", tc.inspect
					}
					return "", &appRuntime.ProvisioningFault{Reason: appRuntime.ServiceImagePrefetchMissing}
				},
				EnsureImage: func(context.Context, string, string) (string, error) {
					pulls++
					return "", tc.pull
				},
			}
			worker := newPrefetchWorker(repo, materializer, func() time.Time { return now })
			worker.prefetchServiceImages(t.Context())
			if inspections != 1 || pulls != tc.pullCount {
				t.Fatalf("shared digest: %d inspections, %d pulls", inspections, pulls)
			}
			if len(repo.report.Images) != 1 {
				t.Fatalf("the shared digest was reported %d times", len(repo.report.Images))
			}
			observed := repo.report.Images[0]
			if observed.Image != images["profile-a"] || observed.State != tc.state || observed.ReasonCode != tc.code || observed.Reason == "" ||
				strings.Contains(observed.Reason, "secret") || (observed.NextAttemptAt != nil) != tc.next || !observed.ObservedAt.Equal(now) {
				t.Fatalf("observation = %+v", observed)
			}
			entry := worker.serviceImages.entries[images["profile-a"]+" linux/amd64"]
			if entry.due.Sub(now) < tc.minimum {
				t.Fatalf("recheck after %s, want at least %s", entry.due.Sub(now), tc.minimum)
			}
			worker.prefetchServiceImages(t.Context())
			if inspections != 1 || pulls != tc.pullCount {
				t.Fatal("the failure was rechecked before its paced time")
			}
			now = entry.due
			worker.prefetchServiceImages(t.Context())
			if inspections != 2 {
				t.Fatal("the failure was not rechecked at its paced time")
			}
		})
	}
}

// A report the store refused because this Worker does not own its state
// yet (the pulling row and the failure, before the first heartbeat claims
// the state) is published by the next pass once ownership is established,
// without another download. Any other failed write keeps its pacing: it is
// tried again on the next change or refresh, not on every pass.
func TestRefusedServiceImageReportIsPublishedOnceTheWorkerOwnsTheState(t *testing.T) {
	for _, tc := range []struct {
		name    string
		refuse  func(*prefetchTestRepository)
		publish time.Duration
	}{
		{name: "refused for ownership", refuse: func(r *prefetchTestRepository) { r.refusals = 2 }},
		{name: "store unavailable", refuse: func(r *prefetchTestRepository) { r.writeErr = errors.New("storage unavailable") }, publish: serviceImageReportRefresh},
	} {
		t.Run(tc.name, func(t *testing.T) {
			now := time.Now().UTC()
			repo, images := newPrefetchFixture(t, now, map[string]string{"profile-a": "mongo"})
			pulls := 0
			materializer := ServiceImageResolver{
				EnsureCachedImage: func(context.Context, string, string) (string, error) {
					return "", &appRuntime.ProvisioningFault{Reason: appRuntime.ServiceImagePrefetchMissing}
				},
				EnsureImage: func(context.Context, string, string) (string, error) {
					pulls++
					return "", &appRuntime.ProvisioningFault{Reason: "dependency_unavailable", RetryAfter: 10 * time.Minute, Cause: errors.New("HTTP 503")}
				},
			}
			worker := newPrefetchWorker(repo, materializer, func() time.Time { return now })
			tc.refuse(repo)
			worker.prefetchServiceImages(t.Context())
			if pulls != 1 || repo.writes != 2 || repo.report != nil {
				t.Fatalf("fixture: %d pulls, %d writes, report %+v", pulls, repo.writes, repo.report)
			}
			// The store accepts writes again; the failure is unchanged and
			// its recheck is not due.
			repo.writeErr = nil
			worker.prefetchServiceImages(t.Context())
			if tc.publish > 0 {
				if repo.writes != 2 || repo.report != nil {
					t.Fatalf("a failed write was retried on the next pass: %d writes", repo.writes)
				}
				now = now.Add(tc.publish)
				worker.prefetchServiceImages(t.Context())
			}
			if pulls != 1 {
				t.Fatalf("publishing the failure downloaded the image again: %d pulls", pulls)
			}
			got := repo.report
			if got == nil || len(got.Images) != 1 || got.Images[0].Image != images["profile-a"] ||
				got.Images[0].State != ServiceImageWaiting || got.Images[0].ReasonCode != "service_registry_unavailable" {
				t.Fatalf("the refused failure report was not published: %+v", got)
			}
		})
	}
}

// Publication no longer touches service images at all.
func TestToolCompositionPublishesWithoutTouchingServiceImages(t *testing.T) {
	now := time.Now().UTC()
	repo, _ := newPrefetchFixture(t, now, map[string]string{"profile-a": "mongo"})
	materializer := ServiceImageResolver{
		EnsureCachedImage: func(context.Context, string, string) (string, error) {
			t.Error("the profile pass inspected a service image")
			return "", nil
		},
		EnsureImage: func(context.Context, string, string) (string, error) {
			t.Error("the profile pass pulled a service image")
			return "", nil
		},
	}
	worker := newPrefetchWorker(repo, materializer, func() time.Time { return now })
	if err := worker.reconcileComponentProfiles(t.Context(), false); err != nil {
		t.Fatal(err)
	}
	if _, ok := repo.published["profile-a"]; !ok || !repo.admitted(t, "profile-a", now) {
		t.Fatal("the profile was not published without its service image")
	}
}

func TestServiceImageProjectionShowsOnlyTheLiveWorker(t *testing.T) {
	now := time.Now().UTC()
	repo, images := newPrefetchFixture(t, now, map[string]string{"profile-a": "mongo"})
	profile := repo.profiles[0]
	next := now.Add(time.Minute)
	report := &ServiceImageReport{InstanceID: "worker-current", UpdatedAt: now, Images: []ServiceImageObservation{{Service: "mongo", Version: "7.0.29",
		Image: images["profile-a"], Platform: "linux/amd64", State: ServiceImageWaiting, ReasonCode: "service_registry_unavailable",
		Reason: "The service image registry is unavailable.", NextAttemptAt: &next, ObservedAt: now}}}
	live := WorkerState{InstanceID: "worker-current", HeartbeatAt: now}
	got := ProjectServiceImages(profile, report, live, now)
	if len(got) != 1 || got[0].State != ServiceImageWaiting || got[0].NextAttemptAt == nil || got[0].ObservedAt == nil || got[0].ID != "mongo" {
		t.Fatalf("live projection = %+v", got)
	}
	for name, worker := range map[string]WorkerState{
		"another instance": {InstanceID: "worker-next", HeartbeatAt: now},
		"stale heartbeat":  {InstanceID: "worker-current", HeartbeatAt: now.Add(-time.Minute)},
	} {
		got := ProjectServiceImages(profile, report, worker, now)
		if len(got) != 1 || got[0].State != ServiceImageUnknown || got[0].NextAttemptAt != nil || got[0].Reason != "" {
			t.Fatalf("%s: projection = %+v", name, got)
		}
	}
	if got := ProjectServiceImages(profile, nil, live, now); len(got) != 1 || got[0].State != ServiceImageUnknown {
		t.Fatalf("missing report: projection = %+v", got)
	}
}

// A live Worker whose report writes start failing must not show its last
// state for ever, while a legitimate pull, held for its whole timeout, still
// reads as pulling.
func TestServiceImageReaderExpiresAReportTheWorkerStoppedWriting(t *testing.T) {
	start := time.Now().UTC()
	var clock sync.Mutex
	now := start
	at := func(when time.Time) {
		clock.Lock()
		defer clock.Unlock()
		now = when
	}
	repo, images := newPrefetchFixture(t, start, map[string]string{"profile-a": "mongo"})
	profile := repo.profiles[0]
	entered, release := make(chan struct{}), make(chan struct{})
	materializer := ServiceImageResolver{
		EnsureCachedImage: func(context.Context, string, string) (string, error) {
			return "", &appRuntime.ProvisioningFault{Reason: appRuntime.ServiceImagePrefetchMissing}
		},
		EnsureImage: func(_ context.Context, image, _ string) (string, error) {
			close(entered)
			<-release
			return image, nil
		},
	}
	worker := newPrefetchWorker(repo, materializer, func() time.Time {
		clock.Lock()
		defer clock.Unlock()
		return now
	})
	done := make(chan struct{})
	go func() {
		defer close(done)
		worker.prefetchServiceImages(t.Context())
	}()
	<-entered
	read := func(when time.Time) []environment.ServiceImageStatus {
		repo.mu.Lock()
		defer repo.mu.Unlock()
		// The heartbeat goes on while the pass is held or its writes fail.
		return ProjectServiceImages(profile, repo.report, WorkerState{InstanceID: "worker-current", HeartbeatAt: when}, when)
	}
	longest := start.Add(serviceImagePullTimeout)
	if got := read(longest); len(got) != 1 || got[0].State != ServiceImagePulling {
		t.Fatalf("a pull still inside its timeout reads as %+v", got)
	}
	// From now on the Worker cannot store its report. The pull ends and the
	// stored row still says pulling.
	repo.mu.Lock()
	repo.writeErr = errors.New("storage unavailable")
	repo.mu.Unlock()
	at(longest)
	close(release)
	<-done
	if got := repo.storedState(images["profile-a"]); got != ServiceImagePulling {
		t.Fatalf("fixture: stored state %q, want the stale pulling row", got)
	}
	if got := read(start.Add(ServiceImageReportLiveWindow)); len(got) != 1 || got[0].State != ServiceImagePulling {
		t.Fatalf("a report at the edge of its window reads as %+v", got)
	}
	stale := start.Add(ServiceImageReportLiveWindow + time.Second)
	got := read(stale)
	if len(got) != 1 || got[0].State != ServiceImageUnknown || got[0].Reason != "" || got[0].NextAttemptAt != nil || got[0].ObservedAt != nil {
		t.Fatalf("a report the live Worker stopped renewing reads as %+v", got)
	}
	repo.mu.Lock()
	queue := PublicServiceImages(repo.report, WorkerState{InstanceID: "worker-current", HeartbeatAt: stale}, stale)
	repo.mu.Unlock()
	if len(queue) != 0 {
		t.Fatalf("the queue shows a stale report: %+v", queue)
	}
}

// One hung Engine read cannot hold the other observations: each inspection
// has its own deadline, and a timed-out one is a paced inspection failure.
func TestServiceImageInspectionHasADeadline(t *testing.T) {
	start := time.Now().UTC()
	now := start
	repo, images := newPrefetchFixture(t, now, map[string]string{"profile-a": "mongo", "profile-b": "redis"})
	materializer := ServiceImageResolver{
		EnsureCachedImage: func(ctx context.Context, image, _ string) (string, error) {
			deadline, ok := ctx.Deadline()
			if !ok || time.Until(deadline) > serviceImageInspectTimeout {
				t.Errorf("the inspection of %s has no deadline within %s", image, serviceImageInspectTimeout)
			}
			if image == images["profile-a"] {
				// The Engine read hangs until its deadline, then returns
				// what a Docker read returns once that deadline passes.
				now = now.Add(serviceImageInspectTimeout)
				return "", fmt.Errorf("inspect image: %w", context.DeadlineExceeded)
			}
			return image, nil
		},
		EnsureImage: func(context.Context, string, string) (string, error) {
			t.Error("no image is missing")
			return "", nil
		},
	}
	worker := newPrefetchWorker(repo, materializer, func() time.Time { return now })
	worker.prefetchServiceImages(t.Context())
	timedOut := start.Add(serviceImageInspectTimeout)
	hung := repo.report.Images[0]
	if hung.Image != images["profile-a"] || hung.State != ServiceImageWaiting || hung.ReasonCode != "service_image_inspection_failed" ||
		hung.NextAttemptAt == nil || !hung.NextAttemptAt.After(timedOut) || !hung.ObservedAt.Equal(timedOut) {
		t.Fatalf("the timed-out inspection = %+v, want its outcome and next attempt after %s", hung, timedOut)
	}
	if got := repo.storedState(images["profile-b"]); got != ServiceImageAvailable {
		t.Fatalf("the next image after a timed-out inspection = %q", got)
	}
}

// The release that admission authorizes decides which service images a
// profile shows and the Worker checks. A retained legacy release still
// serves sessions while its unit candidate, with another service version, is
// prepared.
func TestServiceImagesFollowTheAdmittedRelease(t *testing.T) {
	now := time.Now().UTC()
	repo, images := newPrefetchFixture(t, now, map[string]string{"profile-a": "mongo"})
	candidate := images["profile-a"]
	profile := repo.profiles[0]
	legacyImage := "docker.io/library/mongo@sha256:" + strings.Repeat("9", 64)
	local := artifact.LocalImage{EngineID: "engine", ImageID: "sha256:" + strings.Repeat("b", 64), Platform: "linux/amd64"}
	legacy := environment.Resolution{LocalImage: local, WorkspaceImage: local.ImageID, Platform: local.Platform, BaseImage: prefetchTestBase.Base.ImageID,
		BuildContract: environment.LegacyWorkspaceBuildContract, BuildInputDigest: strings.Repeat("d", 64), ResolvedAt: now, ValidUntil: now.Add(time.Hour),
		Tools: []environment.Tool{}, Services: []environment.Service{{ID: "mongo", Version: "6.0.20", Image: legacyImage}}}
	var err error
	if legacy.WorkspaceBuildKey, legacy.EnvironmentFingerprint, err = legacy.Identity(); err != nil {
		t.Fatal(err)
	}
	profile.Ready, profile.PublishedDefinition, profile.Status = &legacy, profile.Definition.PublicationDefinition(), "ready"
	if _, admitted := profile.Admit(now); admitted == nil || admitted.ReleaseID() != legacy.ReleaseID() {
		t.Fatal("fixture: the legacy release is not admitted")
	}
	report := &ServiceImageReport{InstanceID: "worker-current", UpdatedAt: now, Images: []ServiceImageObservation{
		{Service: "mongo", Version: "7.0.29", Image: candidate, Platform: "linux/amd64", State: ServiceImagePulling, ObservedAt: now},
		{Service: "mongo", Version: "6.0.20", Image: legacyImage, Platform: "linux/amd64", State: ServiceImageAvailable, ObservedAt: now}}}
	live := WorkerState{InstanceID: "worker-current", HeartbeatAt: now}
	if got := ProjectServiceImages(profile, report, live, now); len(got) != 1 || got[0].Version != "6.0.20" || got[0].Image != legacyImage || got[0].State != ServiceImageAvailable {
		t.Fatalf("with the legacy release admitted: %+v", got)
	}
	var checked []string
	for _, need := range serviceImageNeeds([]environment.Profile{profile}, now) {
		checked = append(checked, need.service.Image)
	}
	if !slices.Equal(checked, []string{candidate, legacyImage}) {
		t.Fatalf("the Worker checks %q, want the candidate and the admitted release", checked)
	}
	profile.Ready = nil
	if got := ProjectServiceImages(profile, report, live, now); len(got) != 1 || got[0].Version != "7.0.29" || got[0].State != ServiceImagePulling {
		t.Fatalf("with nothing admitted: %+v", got)
	}
}

// tickPrefetch runs the supervisor's gate for the service image prefetch: one
// ordinary poll per second, a pass only once its returned time has come.
func tickPrefetch(t *testing.T, worker *Worker, start time.Time, now *time.Time, until time.Duration, before func(time.Duration)) {
	t.Helper()
	var next time.Time
	for at := time.Duration(0); at <= until; at += time.Second {
		*now = start.Add(at)
		if before != nil {
			before(at)
		}
		if now.Before(next) {
			continue
		}
		next = worker.prefetchServiceImages(t.Context())
	}
}

// An idle Worker lists the profiles at most every five seconds, inspects each
// image at its own due time, and notices a newly added profile's first
// service within that bound.
func TestIdleServiceImageScanWaitsForTheNextDueImageOrNewProfiles(t *testing.T) {
	start := time.Now().UTC()
	now := start
	repo, images := newPrefetchFixture(t, now, map[string]string{"profile-a": "mongo", "profile-b": "redis"})
	names := map[string]string{images["profile-a"]: "mongo", images["profile-b"]: "redis"}
	added := repo.profiles[1]
	repo.profiles = repo.profiles[:1]
	materializer := ServiceImageResolver{
		EnsureCachedImage: func(_ context.Context, image, _ string) (string, error) {
			repo.event("inspect %s at +%s", names[image], now.Sub(start))
			return image, nil
		},
		EnsureImage: func(context.Context, string, string) (string, error) {
			t.Error("every image is cached")
			return "", nil
		},
	}
	worker := newPrefetchWorker(repo, materializer, func() time.Time { return now })
	tickPrefetch(t, worker, start, &now, time.Minute, func(at time.Duration) {
		if at == 12*time.Second {
			repo.mu.Lock()
			repo.profiles = append(repo.profiles, added)
			repo.mu.Unlock()
		}
	})
	want := []string{"inspect mongo at +0s", "inspect redis at +15s", "inspect mongo at +30s", "inspect redis at +45s", "inspect mongo at +1m0s"}
	if !slices.Equal(repo.events, want) {
		t.Fatalf("inspections = %q, want %q", repo.events, want)
	}
	// 0, 5, ..., 60 s: thirteen listings in a minute instead of sixty-one.
	if got := repo.scanCount(); got != 13 {
		t.Fatalf("%d profile listings in a minute, want 13", got)
	}
}

// A known short retry is honoured at the first poll after it, and a missing
// sibling is fetched on the next ordinary poll, not after the idle bound.
func TestServiceImageScanHonoursAShortRetryAndAMissingSibling(t *testing.T) {
	start := time.Now().UTC()
	now := start
	repo, images := newPrefetchFixture(t, now, map[string]string{"profile-a": "mongo", "profile-b": "redis"})
	names := map[string]string{images["profile-a"]: "mongo", images["profile-b"]: "redis"}
	cached := map[string]bool{}
	failed := false
	materializer := ServiceImageResolver{
		EnsureCachedImage: func(_ context.Context, image, _ string) (string, error) {
			if cached[image] {
				return image, nil
			}
			return "", &appRuntime.ProvisioningFault{Reason: appRuntime.ServiceImagePrefetchMissing}
		},
		EnsureImage: func(_ context.Context, image, _ string) (string, error) {
			repo.event("pull %s at +%s", names[image], now.Sub(start))
			if image == images["profile-a"] && !failed {
				failed = true
				return "", errors.New("unexpected registry answer")
			}
			cached[image] = true
			return image, nil
		},
	}
	worker := newPrefetchWorker(repo, materializer, func() time.Time { return now })
	tickPrefetch(t, worker, start, &now, 6*time.Second, nil)
	retry := worker.serviceImages.entries[images["profile-a"]+" linux/amd64"]
	if retry.failures != 0 {
		t.Fatalf("the retried image did not succeed: %+v", retry.observation)
	}
	if len(repo.events) != 3 || repo.events[0] != "pull mongo at +0s" || repo.events[1] != "pull redis at +1s" {
		t.Fatalf("pulls = %q", repo.events)
	}
	// The first retry is 2 s plus at most 10 % jitter: the poll at 3 s at
	// the latest, well before the five-second idle bound.
	if third := repo.events[2]; third != "pull mongo at +2s" && third != "pull mongo at +3s" {
		t.Fatalf("the two-second retry ran as %q", third)
	}
}

// The supervisor wiring: with nothing due, the Worker loop lists the profiles
// for the prefetch once, not on every poll.
func TestWorkerLoopPacesTheIdleServiceImageScan(t *testing.T) {
	now := time.Now().UTC()
	repo, images := newPrefetchFixture(t, now, map[string]string{"profile-a": "mongo"})
	inspections := make(chan string, 16)
	materializer := ServiceImageResolver{
		EnsureCachedImage: func(_ context.Context, image, _ string) (string, error) {
			inspections <- image
			return image, nil
		},
		EnsureImage: func(context.Context, string, string) (string, error) {
			t.Error("the image is cached")
			return "", nil
		},
	}
	worker := newPrefetchWorker(repo, materializer, time.Now)
	worker.config.PollEvery, worker.config.RefreshEvery = 10*time.Millisecond, time.Hour
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- worker.Run(ctx) }()
	if got := <-inspections; got != images["profile-a"] {
		t.Fatalf("first inspection of %s", got)
	}
	// Forty polls go by; the next pass is due only after five seconds.
	time.Sleep(400 * time.Millisecond)
	cancel()
	<-done
	if got := repo.scanCount(); got != 1 {
		t.Fatalf("%d prefetch listings in 400 ms of 10 ms polls, want 1", got)
	}
}
