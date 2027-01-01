package httpapi

import (
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/koltsovdev/pandbox/internal/auth"
	"github.com/koltsovdev/pandbox/internal/resources"
	appRuntime "github.com/koltsovdev/pandbox/internal/runtime"
	"github.com/koltsovdev/pandbox/internal/session"
	"github.com/koltsovdev/pandbox/internal/storage"
)

const (
	statisticsPath    = "/v1/settings/statistics"
	storagePath       = "/v1/settings/storage"
	refreshPath       = storagePath + "/refresh"
	sandboxLimitsPath = "/v1/settings/sandbox-limits"
)

// graphRepository has a day of points, each with its whole coverage.
type graphRepository struct {
	resources.Repository
	err error
}

func (r *graphRepository) StatisticsSandboxIDs(context.Context, string) ([]string, error) {
	return []string{"s1"}, r.err
}

func (*graphRepository) StatisticsCompute(_ context.Context, window resources.SeriesWindow, _ bool, _ string) ([]resources.ComputePoint, error) {
	var points []resources.ComputePoint
	for at := window.From; at.Before(window.To); at = at.Add(window.Step) {
		points = append(points, graphPoint(at))
	}
	points[len(points)-1].ManagerGeneration++
	return points, nil
}

func graphPoint(at time.Time) resources.ComputePoint {
	coverage := &resources.MetricCoverage{Known: 2, Expected: 2, OldestObservedAt: at, LatestObservedAt: at}
	return resources.ComputePoint{At: at, CPUPercent: new(float64), CPUs: 8, MemoryBytes: new(uint64), InventoryAt: at, ManagerGeneration: 4, CPUCoverage: coverage, MemoryCoverage: coverage}
}

func (*graphRepository) LatestStatisticsCompute(_ context.Context, _, to time.Time) (resources.ComputeSample, error) {
	return resources.ComputeSample{Point: graphPoint(to)}, nil
}

func (*graphRepository) LatestResourceSample(context.Context, time.Time, time.Time) (appRuntime.ResourceSnapshot, error) {
	return appRuntime.ResourceSnapshot{}, nil
}

func (*graphRepository) StatisticsDisk(context.Context, resources.SeriesWindow, resources.DiskStream, string) ([]resources.DiskPoint, error) {
	return nil, nil
}

func (*graphRepository) LatestStatisticsDisk(context.Context, resources.DiskStream, time.Time, time.Time) (resources.DiskObservation, time.Time, error) {
	return resources.DiskObservation{}, time.Time{}, nil
}

// secretStorage has names a device must not receive.
type secretStorage struct {
	storageFixture
	err error
}

func (s *secretStorage) View(context.Context) (storage.View, error) {
	return storage.View{Snapshot: &storage.Snapshot{Revision: 1, Engine: storage.Engine{OperatingSystem: mobileSecret}, Categories: []storage.Category{{ID: storage.CategoryLogs, State: storage.NotMeasured, Reason: mobileSecret}}},
		Freshness: storage.Freshness{State: storage.FreshnessCurrent}, Settings: storage.Settings{CompanionProjects: []string{mobileSecret}}}, s.err
}

func (s *secretStorage) Refresh(ctx context.Context) (storage.View, error) {
	s.refreshes++
	return s.View(ctx)
}

type usageFixture struct {
	*mobileHTTPFixture
	token   string
	graphs  *graphRepository
	storage *secretStorage
	limits  *workspaceLimitsFixture
}

func newUsageFixture(t *testing.T) *usageFixture {
	f := &usageFixture{graphs: &graphRepository{}, storage: &secretStorage{}, limits: &workspaceLimitsFixture{state: appRuntime.WorkspaceLimitsState{
		Settings: appRuntime.WorkspaceLimitSettings{Revision: 1},
		Pool: &appRuntime.ResourcePoolView{Outcome: appRuntime.ResourcePoolProtected,
			ResourcePoolStatus: appRuntime.ResourcePoolStatus{State: appRuntime.ResourcePoolActive, ContainerID: mobileSecret}},
	}}}
	sessions, err := session.NewService(secretSessions{}, &unusedSandboxRuntime{}, unusedProvisioner{}, unavailableVersionResolver{})
	if err != nil {
		t.Fatal(err)
	}
	usage, err := resources.NewService(f.graphs, struct{ resources.Runtime }{}, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	f.mobileHTTPFixture = newMobileHTTPFixture(t, true, func(cfg *HandlerConfig) {
		cfg.Sessions, cfg.Resources, cfg.Storage, cfg.WorkspaceLimits = sessions, usage, f.storage, f.limits
	})
	f.token = f.signIn()
	return f
}

func (f *usageFixture) device(method, path string) *httptest.ResponseRecorder {
	return f.serve(withBearer(httptest.NewRequest(method, path, nil), f.token))
}

func (f *usageFixture) inBrowser(method, path string) *httptest.ResponseRecorder {
	return f.serve(withBrowser(httptest.NewRequest(method, path, nil), f.browser, method != http.MethodGet))
}

func TestMobileStatistics(t *testing.T) {
	f := newUsageFixture(t)
	request := httptest.NewRequest(http.MethodGet, statisticsPath+"?range=24h&sandbox=s1", nil)
	request.Header.Set("Accept-Encoding", "gzip")
	result := f.serve(withBearer(request, f.token))
	if result.Code != http.StatusOK || result.Header().Get("Content-Encoding") != "gzip" || result.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("graphs = %d %v", result.Code, result.Header())
	}
	compressed := result.Body.Len()
	reader, err := gzip.NewReader(result.Body)
	if err != nil {
		t.Fatal(err)
	}
	body, err := io.ReadAll(reader)
	if err != nil || len(body) < 5*compressed {
		t.Fatalf("%d bytes in %d: %v", len(body), compressed, err)
	}
	type point map[string]any
	var answer struct {
		Compute struct{ Points []point }
		Current point `json:"current_compute"`
	}
	if err := json.Unmarshal(body, &answer); err != nil {
		t.Fatal(err)
	}
	points := answer.Compute.Points
	if len(points) != 24*60 || points[0]["cpu_coverage"] != nil || points[0]["break_before"] != nil || points[len(points)-1]["break_before"] != true || answer.Current["cpu_coverage"] == nil {
		t.Fatalf("%d points, first %v, last %v, current %v", len(points), points[0], points[len(points)-1], answer.Current)
	}
	for _, internal := range []string{"manager_generation", "collector_shutdown", "inventory_at"} {
		if strings.Contains(string(body), internal) {
			t.Errorf("a device got %s", internal)
		}
	}
	for _, kept := range []string{`"manager_generation":5`, `"inventory_at":`, `"oldest_observed_at":`} {
		if browser := f.inBrowser(http.MethodGet, statisticsPath).Body.String(); !strings.Contains(browser, kept) {
			t.Errorf("the browser lost %s", kept)
		}
	}
	wantError(t, f.device(http.MethodGet, statisticsPath+"?range=2h"), http.StatusBadRequest, "invalid_request")
	f.graphs.err = errors.New(mobileSecret)
	wantError(t, f.device(http.MethodGet, statisticsPath), http.StatusServiceUnavailable, "dependency_unavailable")
}

func TestMobileStorageAndSandboxLimits(t *testing.T) {
	f := newUsageFixture(t)
	const view = `{"snapshot":{"revision":1,"started_at":"0001-01-01T00:00:00Z","observed_at":"0001-01-01T00:00:00Z","duration_ms":0,` +
		`"categories":[{"id":"logs","state":"not_measured","reason":"unknown"}],"images":{"state":""}},"freshness":{"state":"current"},` +
		`"refresh":{"pending":false,"requested_revision":0,"completed_revision":0}}`
	for _, c := range []struct {
		method, path, want string
		status             int
	}{
		{http.MethodGet, storagePath, view, http.StatusOK},
		{http.MethodPost, refreshPath, view, http.StatusAccepted},
		{http.MethodGet, sandboxLimitsPath, `{"settings":{"revision":1},"capacity":null,"pool":{"state":"active","outcome":"protected"}}`, http.StatusOK},
	} {
		result := f.device(c.method, c.path)
		if got := strings.TrimSpace(result.Body.String()); result.Code != c.status || got != c.want || result.Header().Get("Cache-Control") != "no-store" {
			t.Errorf("%s %s = %d %s", c.method, c.path, result.Code, got)
		}
		if result := f.inBrowser(c.method, c.path); result.Code != c.status || !strings.Contains(result.Body.String(), mobileSecret) {
			t.Errorf("the browser's %s %s = %d %s", c.method, c.path, result.Code, result.Body)
		}
	}
	if f.storage.refreshes != 2 {
		t.Fatalf("%d measurements were asked for, want 2", f.storage.refreshes)
	}
	for _, closed := range []string{"PUT " + storagePath, "GET " + storagePath + "/images", "POST " + storagePath + "/images/removals", "PUT " + sandboxLimitsPath, "POST " + sandboxLimitsPath + "/reapply"} {
		method, path, _ := strings.Cut(closed, " ")
		wantError(t, f.device(method, path), http.StatusForbidden, "mobile_route_forbidden")
	}

	f.storage.err, f.limits.err = errors.New(mobileSecret), errors.New(mobileSecret)
	wantError(t, f.device(http.MethodGet, storagePath), http.StatusServiceUnavailable, "storage_unavailable")
	wantError(t, f.device(http.MethodPost, refreshPath), http.StatusServiceUnavailable, "storage_unavailable")
	wantError(t, f.device(http.MethodGet, sandboxLimitsPath), http.StatusServiceUnavailable, "sandbox_limits_unavailable")
}

// A device revoked while its request is being admitted asks for nothing.
func TestMobileRevokedBeforeAMeasurement(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newUsageFixture(t)
		time.Sleep(11 * time.Minute) // the gate records the next use
		f.store.mu.Lock()
		f.store.onTouch = func(ctx context.Context) {
			if err := f.service.RevokeMobileDevice(ctx, auth.OwnerID, deviceID(f.token)); err != nil {
				t.Error(err)
			}
		}
		f.store.mu.Unlock()
		wantMobile401(t, f.device(http.MethodPost, refreshPath), "revoked")
		if f.storage.refreshes != 0 {
			t.Fatal("a revoked device asked for a measurement")
		}
	})
}

// The handler gives the live stream its sources.
func TestMobileResourceStreamIsWired(t *testing.T) {
	f := newUsageFixture(t)
	server := httptest.NewServer(f.handler)
	defer server.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, server.URL+readingsPath, nil)
	if err != nil {
		t.Fatal(err)
	}
	response, err := server.Client().Do(withBearer(request, f.token))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = response.Body.Close() }()
	first := make([]byte, 4096)
	n, err := response.Body.Read(first)
	event := string(first[:n])
	if err != nil || !strings.HasPrefix(event, "event: readings\ndata: {\"compute\":{\"captured_at\"") || !strings.Contains(event, `"limits":{"settings":{"revision":1}`) ||
		!strings.HasSuffix(event, `"storage_revision":1}`+"\n\n") || strings.Contains(event, mobileSecret) {
		t.Fatalf("%v: %s", err, event)
	}
}
