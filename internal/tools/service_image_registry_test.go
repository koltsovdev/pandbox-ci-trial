package tools_test

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/koltsovdev/pandbox/internal/config"
	"github.com/koltsovdev/pandbox/internal/environment"
	dockerRuntime "github.com/koltsovdev/pandbox/internal/runtime/docker"
	"github.com/koltsovdev/pandbox/internal/tools"
)

// These tests send every service image call through the real Docker runtime
// and tools.ServiceImageResolver, wired as cmd/pandbox-tool-worker wires them.
// Only the Docker Engine is a fake, answering over HTTP like the real one.

var engineDigest = regexp.MustCompile(`sha256:[0-9a-f]{64}`)

type pullAnswer func(w http.ResponseWriter)

type fakeEngine struct {
	mu     sync.Mutex
	cached map[string]string // digest -> architecture; absent is not found
	pull   pullAnswer
	pulls  []string
}

func (e *fakeEngine) serve(t *testing.T) *httptest.Server {
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		e.mu.Lock()
		defer e.mu.Unlock()
		path := req.URL.Path
		switch {
		case strings.HasSuffix(path, "/_ping"):
			w.Header().Set("API-Version", "1.52")
			_, _ = io.WriteString(w, "OK")
		case req.Method == http.MethodGet && strings.Contains(path, "/images/") && strings.HasSuffix(path, "/json"):
			digest := engineDigest.FindString(path)
			architecture, ok := e.cached[digest]
			w.Header().Set("Content-Type", "application/json")
			if !ok {
				w.WriteHeader(http.StatusNotFound)
				_ = json.NewEncoder(w).Encode(map[string]string{"message": "No such image: " + digest})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"Id": "sha256:" + strings.Repeat("e", 64), "Os": "linux",
				"Architecture": architecture, "Config": map[string]any{}})
		case req.Method == http.MethodPost && strings.HasSuffix(path, "/images/create"):
			e.pulls = append(e.pulls, req.URL.Query().Get("tag"))
			e.pull(w)
		default:
			t.Errorf("unexpected Docker request: %s %s", req.Method, path)
			w.WriteHeader(http.StatusInternalServerError)
		}
	}))
}

func (e *fakeEngine) pullCount() int {
	e.mu.Lock()
	defer e.mu.Unlock()
	return len(e.pulls)
}

// cache sets what the Engine holds for an image; an empty architecture
// removes it.
func (e *fakeEngine) cache(image, architecture string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if architecture == "" {
		delete(e.cached, engineDigest.FindString(image))
		return
	}
	e.cached[engineDigest.FindString(image)] = architecture
}

func (e *fakeEngine) answer(pull pullAnswer) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.pull = pull
}

func jsonAnswer(status int, message string, header ...string) pullAnswer {
	return func(w http.ResponseWriter) {
		for i := 0; i+1 < len(header); i += 2 {
			w.Header().Set(header[i], header[i+1])
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_ = json.NewEncoder(w).Encode(map[string]string{"message": message})
	}
}

// streamedError is how the Engine reports a registry failure that happens
// after it started answering the pull.
func streamedError(message string) pullAnswer {
	return func(w http.ResponseWriter) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"error": message, "errorDetail": map[string]string{"message": message}})
	}
}

type serviceImageRepo struct {
	tools.WorkerRepository
	mu       sync.Mutex
	profiles []environment.Profile
	report   *tools.ServiceImageReport
}

func (r *serviceImageRepo) ListDesiredEnvironmentProfiles(context.Context) ([]environment.Profile, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.profiles), nil
}

func (r *serviceImageRepo) RecordServiceImageReport(_ context.Context, report tools.ServiceImageReport) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	report.Images = slices.Clone(report.Images)
	r.report = &report
	return nil
}

func (r *serviceImageRepo) observed(t *testing.T, image string) tools.ServiceImageObservation {
	t.Helper()
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.report != nil {
		for _, observation := range r.report.Images {
			if observation.Image == image {
				return observation
			}
		}
	}
	t.Fatalf("no observation of %s in %+v", image, r.report)
	return tools.ServiceImageObservation{}
}

// serviceProfiles returns active profiles whose desired release freezes one
// service image each, in preparation order, and those images.
func serviceProfiles(services ...string) ([]environment.Profile, []string) {
	var profiles []environment.Profile
	var images []string
	for i, service := range services {
		definition := environment.Definition{Tools: []environment.ToolChoice{}, Services: []environment.ServiceChoice{
			{ID: service, Selector: environment.Selector{Kind: environment.SelectExact, Version: "1.0.0"}}}}
		image := "docker.io/library/" + service + "@sha256:" + strings.Repeat(string(rune('1'+i)), 64)
		desired := environment.Resolution{Platform: "linux/amd64", Services: []environment.Service{{ID: service, Version: "1.0.0", Image: image}},
			Composition: &environment.ToolComposition{Definition: definition.PublicationDefinition()}}
		profiles = append(profiles, environment.Profile{ID: "profile-" + string(rune('a'+i)), Active: true, Revision: 1,
			Definition: definition, Status: "preparing", UnitDesired: &desired})
		images = append(images, image)
	}
	return profiles, images
}

type registryFixture struct {
	engine  *fakeEngine
	repo    *serviceImageRepo
	images  []string
	worker  *tools.Worker
	now     time.Time
	ensures int
}

// newRegistryFixture opens the real runtime against the fake Engine. The
// credentials directory is the operator's optional Docker configuration.
func newRegistryFixture(t *testing.T, pull pullAnswer, credentials string, services ...string) *registryFixture {
	t.Helper()
	f := &registryFixture{engine: &fakeEngine{cached: map[string]string{}, pull: pull}, now: time.Now().UTC()}
	server := f.engine.serve(t)
	t.Cleanup(server.Close)
	t.Setenv("DOCKER_HOST", server.URL)
	t.Setenv("DOCKER_API_VERSION", "1.52")
	t.Setenv(config.ResourceLabelsEnvironment, "")
	runtime, err := dockerRuntime.Open("installation-a", slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = runtime.Close() })
	registryCredentials := dockerRuntime.RegistryCredentials{ConfigDir: credentials}
	resolver := tools.ServiceImageResolver{EnsureImage: func(ctx context.Context, image, platform string) (string, error) {
		f.ensures++
		return runtime.EnsureImageWithCredentials(ctx, image, platform, registryCredentials)
	}, EnsureCachedImage: runtime.EnsureCachedImage}
	profiles, images := serviceProfiles(services...)
	f.repo, f.images = &serviceImageRepo{profiles: profiles}, images
	f.worker = tools.NewServiceImageWorker(f.repo, resolver, func() time.Time { return f.now })
	return f
}

func (f *registryFixture) pass(t *testing.T, at time.Time) {
	t.Helper()
	f.now = at
	f.worker.PrefetchServiceImages(t.Context())
}

// A registry limit holds every download on this Worker back, not only the
// digest that met it; cached images are still checked and used meanwhile.
func TestRegistryLimitHoldsEveryDownloadButNotCachedImages(t *testing.T) {
	t.Run("the Engine answers 429 with Retry-After", func(t *testing.T) {
		limited := jsonAnswer(http.StatusTooManyRequests, "toomanyrequests: You have reached your pull rate limit.", "Retry-After", "60")
		f := newRegistryFixture(t, limited, "", "mongo", "redis", "postgres")
		start := f.now
		f.pass(t, start)
		if f.engine.pullCount() != 1 {
			t.Fatalf("%d pulls in the first pass", f.engine.pullCount())
		}
		first := f.repo.observed(t, f.images[0])
		if first.State != tools.ServiceImageWaiting || first.ReasonCode != tools.ServiceRegistryRateLimited ||
			first.NextAttemptAt == nil || first.NextAttemptAt.Sub(start) < time.Minute {
			t.Fatalf("the limited digest = %+v", first)
		}
		var wait time.Time
		for _, image := range f.images[1:] {
			held := f.repo.observed(t, image)
			if held.State != tools.ServiceImageWaiting || held.ReasonCode != "service_registry_wait" || held.NextAttemptAt == nil ||
				held.NextAttemptAt.Sub(start) < time.Minute {
				t.Fatalf("a digest held back by the registry = %+v", held)
			}
			wait = *held.NextAttemptAt
		}
		// Another path puts one held image on the Engine. The Worker checks
		// it before the wait ends and uses it, still without a pull.
		f.engine.cache(f.images[2], "amd64")
		f.pass(t, start.Add(31*time.Second))
		if f.engine.pullCount() != 1 {
			t.Fatalf("a download ran during the registry wait: %d pulls", f.engine.pullCount())
		}
		if got := f.repo.observed(t, f.images[2]).State; got != tools.ServiceImageAvailable {
			t.Fatalf("the cached image during the wait = %q", got)
		}
		if got := f.repo.observed(t, f.images[1]).ReasonCode; got != "service_registry_wait" {
			t.Fatalf("the missing image during the wait = %q", got)
		}
		// After the wait one download is tried, not one per digest.
		f.pass(t, wait)
		if f.engine.pullCount() != 2 {
			t.Fatalf("%d pulls after the wait, want 2", f.engine.pullCount())
		}
		// The registry recovers: downloads continue one at a time.
		f.engine.answer(func(w http.ResponseWriter) {
			// Called under the Engine's lock.
			f.engine.cached[engineDigest.FindString(f.engine.pulls[len(f.engine.pulls)-1])] = "amd64"
			_, _ = io.WriteString(w, `{"status":"Downloaded newer image"}`+"\n")
		})
		next := f.repo.observed(t, f.images[1]).NextAttemptAt
		if next == nil {
			t.Fatal("the held digest shows no next attempt after the second limit")
		}
		f.pass(t, *next)
		f.pass(t, next.Add(time.Second))
		for _, image := range f.images {
			if got := f.repo.observed(t, image).State; got != tools.ServiceImageAvailable {
				t.Fatalf("%s = %q after the registry recovered", image, got)
			}
		}
	})
	t.Run("the pull stream reports toomanyrequests", func(t *testing.T) {
		f := newRegistryFixture(t, streamedError("toomanyrequests: You have reached your pull rate limit."), "", "mongo", "redis")
		start := f.now
		f.pass(t, start)
		if got := f.repo.observed(t, f.images[0]); got.ReasonCode != tools.ServiceRegistryRateLimited || got.NextAttemptAt == nil {
			t.Fatalf("the limited digest = %+v", got)
		}
		held := f.repo.observed(t, f.images[1])
		if held.ReasonCode != "service_registry_wait" || held.NextAttemptAt == nil || !held.NextAttemptAt.After(start) {
			t.Fatalf("the held digest = %+v", held)
		}
		f.pass(t, held.NextAttemptAt.Add(-time.Millisecond))
		if f.engine.pullCount() != 1 {
			t.Fatalf("a download ran before the wait ended: %d pulls", f.engine.pullCount())
		}
		f.pass(t, *held.NextAttemptAt)
		if f.engine.pullCount() != 2 {
			t.Fatalf("%d pulls at the end of the wait, want 2", f.engine.pullCount())
		}
	})
}

// Credential and digest failures stay with their digest: the next missing
// image is downloaded on the next pass.
func TestPerDigestDownloadFailuresDoNotHoldOtherImages(t *testing.T) {
	invalid := t.TempDir()
	if err := os.WriteFile(filepath.Join(invalid, "config.json"), []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, credentials, code, state string
		pull                           pullAnswer
		enginePulls                    int
	}{
		{name: "the Docker credentials cannot be used", credentials: invalid, code: "registry_credentials_invalid", state: tools.ServiceImageBlocked,
			pull: jsonAnswer(http.StatusInternalServerError, "no pull expected")},
		{name: "the registry does not know the digest", code: "service_image_unavailable", state: tools.ServiceImageWaiting, enginePulls: 2,
			pull: jsonAnswer(http.StatusNotFound, "manifest unknown: manifest unknown")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newRegistryFixture(t, tc.pull, tc.credentials, "mongo", "redis")
			start := f.now
			f.pass(t, start)
			if got := f.repo.observed(t, f.images[0]); got.State != tc.state || got.ReasonCode != tc.code {
				t.Fatalf("the failed digest = %+v", got)
			}
			if got := f.repo.observed(t, f.images[1]); got.State != tools.ServiceImageWaitingForDownload {
				t.Fatalf("the other digest = %+v", got)
			}
			f.pass(t, start.Add(time.Second))
			if f.ensures != 2 || f.engine.pullCount() != tc.enginePulls {
				t.Fatalf("%d downloads (%d Engine pulls) after two passes", f.ensures, f.engine.pullCount())
			}
			if got := f.repo.observed(t, f.images[1]); got.State != tc.state || got.ReasonCode != tc.code {
				t.Fatalf("the other digest was not tried on its own: %+v", got)
			}
		})
	}
}

// A cached image of another platform is reported as what it is, without a
// download, and checked again on a paced schedule.
func TestCachedImageOfAnotherPlatformIsReportedAsSuch(t *testing.T) {
	f := newRegistryFixture(t, jsonAnswer(http.StatusInternalServerError, "no pull expected"), "", "mongo")
	f.engine.cache(f.images[0], "arm64")
	start := f.now
	f.pass(t, start)
	got := f.repo.observed(t, f.images[0])
	if got.State != tools.ServiceImageBlocked || got.ReasonCode != "image_platform_mismatch" ||
		got.Reason != "The Docker Engine has this service image for another platform." || got.NextAttemptAt != nil {
		t.Fatalf("observation = %+v", got)
	}
	if f.ensures != 0 || f.engine.pullCount() != 0 {
		t.Fatalf("a download was tried: %d (%d Engine pulls)", f.ensures, f.engine.pullCount())
	}
	// The operator removes the wrong image; the next paced check sees it.
	f.engine.cache(f.images[0], "")
	f.pass(t, start.Add(time.Minute))
	if f.ensures != 1 {
		t.Fatalf("the paced recheck did not try the download: %d", f.ensures)
	}
}
