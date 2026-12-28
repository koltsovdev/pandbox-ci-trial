package tools

import (
	"context"

	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/koltsovdev/pandbox/internal/artifact"
	"github.com/koltsovdev/pandbox/internal/environment"
)

func TestCoreHTTPProviderPreservesDeniedRateLimitAndInvalidMetadata(t *testing.T) {
	for _, kind := range []string{"codex", "gitlab-cli"} {
		for _, tc := range []struct {
			status     int
			body, code string
			retry      bool
		}{{403, "secret", "upstream_denied", false}, {429, "limited", "upstream_rate_limited", true}, {503, "failure", "upstream_unavailable", true}, {200, "invalid json", "invalid_metadata", false}} {
			t.Run(kind+"/"+tc.code, func(t *testing.T) {
				server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					w.Header().Set("Retry-After", "300")
					w.WriteHeader(tc.status)
					w.Write([]byte(tc.body))
				}))
				defer server.Close()
				var provider ReleaseProvider = NewCodexProvider(server.URL)
				if kind == "gitlab-cli" {
					provider = NewGitLabCLIProvider(server.URL)
				}
				_, _, err := provider.Discover(t.Context())
				var typed *ProviderError
				if !errors.As(err, &typed) || typed.Failure.Code != tc.code || typed.Failure.Retryable != tc.retry {
					t.Fatalf("classification=%v", err)
				}
				if tc.status != 200 && typed.Failure.HTTPStatus != tc.status {
					t.Fatal("HTTP status was lost")
				}
				if tc.status == 429 && typed.Failure.RetryAfter != 5*time.Minute {
					t.Fatal("Retry-After was lost")
				}
			})
		}
	}
}
func TestProductionCatalogSourceConfigurationChangesAuthority(t *testing.T) {
	defaultKey := ServiceConfig{}.ComponentKey("tools", "codex")
	explicit := ServiceConfig{CatalogSources: CatalogSourcesForEndpoints("https://registry.npmjs.org/@openai%2Fcodex", "")}.ComponentKey("tools", "codex")
	changed := ServiceConfig{CatalogSources: CatalogSourcesForEndpoints("https://fixture.example/codex", "")}.ComponentKey("tools", "codex")
	if defaultKey != explicit || defaultKey == changed {
		t.Fatalf("sources: %+v %+v %+v", defaultKey, explicit, changed)
	}
	workerA, _ := NewWorker(workerRepositoryStub{}, []ReleaseProvider{providerStub{}}, builderStub{}, WorkerConfig{Service: ServiceConfig{BaseImage: "base"}})
	workerB, _ := NewWorker(workerRepositoryStub{}, []ReleaseProvider{providerStub{}}, builderStub{}, WorkerConfig{Service: ServiceConfig{BaseImage: "base", CatalogSources: CatalogSourcesForEndpoints("https://fixture.example/codex", "")}})
	if workerA.configurationFingerprint == workerB.configurationFingerprint {
		t.Fatal("provider replacement retained readiness identity")
	}
}

type staleCatalogRetryFixture struct {
	demandCatalogFixture
	unitProfileRepository
	profile  environment.Profile
	consumed bool
}

func (r *staleCatalogRetryFixture) ListDesiredEnvironmentProfiles(context.Context) ([]environment.Profile, error) {
	return []environment.Profile{r.profile}, nil
}
func (r *staleCatalogRetryFixture) MarkEnvironmentRetryScheduledCAS(_ context.Context, _ string, _ int64, sequence int64, _ string, _ time.Time) (bool, error) {
	if sequence != r.profile.RetrySequence {
		return false, nil
	}
	r.profile.RetryRequested = false
	r.consumed = true
	return true, nil
}
func TestStaleCatalogRetryIntentDoesNotResetNewFailureOrDisableRetry(t *testing.T) {
	now := time.Now()
	key := ServiceConfig{}.ComponentKey("tools", "go")
	state := ComponentCatalog{Key: key, Refresh: CatalogRefresh{Phase: CatalogFailed, Generation: 2, Failure: &CatalogFailure{Code: "upstream_denied", Message: "Versions could not be refreshed."}}}
	fixture := &staleCatalogRetryFixture{demandCatalogFixture: demandCatalogFixture{catalogs: map[string]ComponentCatalog{key.StorageID(): state}}, profile: environment.Profile{ID: "profile", Revision: 1, Status: "preparing", Work: &environment.PreparationWork{Phase: "idle", Fence: 7}, Definition: environment.Definition{Tools: []environment.ToolChoice{{ID: "go", Selector: environment.Selector{Kind: environment.SelectLatest}}}}}}
	// Retry captures the previous failed generation. Historical completed
	// preparation must not turn a catalog intent into a work-step intent.
	previous := state
	previous.Refresh.Generation = 1
	captured := ProjectProfilePreparation(fixture.profile, nil, map[string]ComponentCatalog{"tools:go": previous}, WorkerState{}, now).Preparation
	if !captured.CanRetry || captured.WorkFence != 0 || captured.ArtifactGeneration != 0 || captured.CatalogGenerations["tools:go"] != 1 {
		t.Fatalf("catalog Retry captured historical work: %+v", captured)
	}
	fixture.profile.RetryRequested, fixture.profile.RetrySequence = true, 1
	fixture.profile.RetryCatalogGenerations = captured.CatalogGenerations
	fixture.profile.RetryWorkFence = captured.WorkFence
	worker := &Worker{repository: fixture, builder: &catalogRetryUnitBuilder{}, now: func() time.Time { return now }, config: WorkerConfig{UnitVolumes: true, Service: ServiceConfig{BaseImage: "base"}}}
	if err := worker.reconcileComponentProfiles(t.Context(), false); err != nil {
		t.Fatal(err)
	}
	current := fixture.catalogs[key.StorageID()]
	if !fixture.consumed || current.Refresh.Generation != 2 || current.Refresh.Phase != CatalogFailed {
		t.Fatal("stale intent reset failure or remained pending")
	}
	projected := ProjectProfilePreparation(fixture.profile, nil, map[string]ComponentCatalog{"tools:go": current}, WorkerState{}, now)
	if !projected.Preparation.CanRetry {
		t.Fatal("new failed generation cannot be retried")
	}
}

func (r *staleCatalogRetryFixture) ListToolUnits(context.Context, []string) (map[string]ToolUnitJob, error) {
	return nil, nil
}

type catalogRetryUnitBuilder struct {
	unitBuilder
}

func (*catalogRetryUnitBuilder) toolUnitBase(context.Context, string) (artifact.ToolUnitVerification, string, error) {
	return artifact.ToolUnitVerification{Base: artifact.LocalImage{
		EngineID: "test", Platform: "linux/amd64", ImageID: "sha256:" + strings.Repeat("a", 64),
	}, Runtime: "test", Policy: "test"}, "fixture", nil
}

type freezeLaneRepository struct {
	WorkerRepository
	unitProfileRepository
	profile environment.Profile
	job     ToolUnitJob
	frozen  chan string
}

func (r *freezeLaneRepository) ListDesiredEnvironmentProfiles(context.Context) ([]environment.Profile, error) {
	return []environment.Profile{r.profile}, nil
}

func (r *freezeLaneRepository) ClaimToolUnit(_ context.Context, demand map[string]environment.PreparationOrder, stage, _ string, _ time.Time, _ time.Duration) (ToolUnitJob, bool, error) {
	if stage != UnitFreeze || len(r.frozen) != 0 {
		return ToolUnitJob{}, false, nil
	}
	_, requested := demand[r.job.Key]
	return r.job, requested, nil
}

func (r *freezeLaneRepository) SaveToolUnitInput(_ context.Context, job ToolUnitJob, input []byte, digest string, _ time.Time) (bool, error) {
	if job.Key != r.job.Key || len(input) == 0 || digest != sha256Hex(input) {
		return false, errors.New("frozen input did not match the requested tool")
	}
	r.frozen <- digest
	return true, nil
}

func TestWorkerRunFreezesRequestedToolInputs(t *testing.T) {
	input := artifact.ToolInputs{Tool: "go", Version: "1.19.13", Backend: "core:go", Platform: "linux/amd64"}
	profile := environment.Profile{ID: "profile", Active: true}
	profile.UnitDesired = &environment.Resolution{Composition: &environment.ToolComposition{
		Definition: profile.TargetDefinition().PublicationDefinition(), Keys: []string{input.QueueKey()},
	}}
	repository := &freezeLaneRepository{profile: profile, job: ToolUnitJob{Input: input, Key: input.QueueKey()}, frozen: make(chan string, 1)}
	worker := &Worker{repository: repository, now: time.Now, config: WorkerConfig{
		UnitVolumes: true, Mise: fixedMiseInput{}, PollEvery: 10 * time.Millisecond, RefreshEvery: time.Hour,
	}}
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	done := make(chan error, 1)
	go func() { done <- worker.Run(ctx) }()
	defer func() {
		cancel()
		<-done
	}()
	select {
	case <-repository.frozen:
	case <-ctx.Done():
		t.Fatal("the Worker loop never froze the requested tool")
	}
}
