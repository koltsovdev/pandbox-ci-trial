package httpapi

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"github.com/koltsovdev/pandbox/internal/diagnostics"
	"github.com/koltsovdev/pandbox/internal/session"
	"github.com/koltsovdev/pandbox/internal/tools"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

type componentCatalogFixture struct {
	toolCatalog
	query, kind, id string
	page            int
	err             error
	versionResult   tools.ComponentVersionResult
}

func (c *componentCatalogFixture) SearchComponents(_ context.Context, q string, p, n int, excluded ...string) (tools.ComponentSearchResult, error) {
	c.query = q
	c.page = p
	return tools.ComponentSearchResult{Components: []tools.Component{{Kind: "tools", ID: "go", Name: "Go"}}}, c.err
}
func (c *componentCatalogFixture) SearchComponentVersions(_ context.Context, kind, id, q string, p, n int, revision ...int64) (tools.ComponentVersionResult, error) {
	c.kind = kind
	c.id = id
	c.query = q
	c.page = p
	if c.versionResult.Refresh.Phase != "" {
		return c.versionResult, c.err
	}
	latest := "1.26.2"
	return tools.ComponentVersionResult{LatestVersion: &latest, Versions: []tools.MiseVersion{{Version: "1.6.4"}}}, c.err
}

func TestFailedCatalogGETIsHTTP200AndLogsOneCorrelatedPersistedOutcome(t *testing.T) {
	var output bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&output, nil))
	failure := tools.CatalogFailure{Code: "executor_dependency_missing", Message: "Python versions are unavailable because the catalog worker is missing a required dependency."}
	result := tools.ComponentVersionResult{SavedReleaseCount: 0, Refresh: tools.CatalogRefresh{Phase: tools.CatalogFailed, Generation: 8, Failure: &failure}}
	catalog := &componentCatalogFixture{versionResult: result}
	api := toolAPI{catalog: catalog, failureLog: &diagnostics.Window{QuietPeriod: 10 * time.Minute, MaxKeys: 2048}}
	serve := func(requestID string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, "/v1/components/tools/python/versions", nil)
		req.SetPathValue("kind", "tools")
		req.SetPathValue("id", "python")
		req = req.WithContext(context.WithValue(req.Context(), loggerContextKey{}, logger.With("request_id", requestID)))
		response := httptest.NewRecorder()
		api.componentVersions(response, req, "owner")
		return response
	}
	for i := 0; i < 3; i++ {
		response := serve(fmt.Sprintf("catalog-request-%d", i))
		if response.Code != http.StatusOK || !strings.Contains(response.Body.String(), `"phase":"failed"`) || strings.Contains(response.Body.String(), "tool_catalog_unavailable") {
			t.Fatalf("failed catalog GET returned %d: %s", response.Code, response.Body.String())
		}
	}
	lines := strings.Split(strings.TrimSpace(output.String()), "\n")
	if len(lines) != 1 {
		t.Fatalf("unchanged failure generated %d log events: %s", len(lines), output.String())
	}
	var event map[string]any
	if err := json.Unmarshal([]byte(lines[0]), &event); err != nil {
		t.Fatal(err)
	}
	if event["event"] != "catalog_failure_observed" || event["request_id"] != "catalog-request-0" || event["component_kind"] != "tools" || event["component_id"] != "python" || event["generation"] != float64(8) || event["error_code"] != failure.Code {
		t.Fatalf("catalog observation lost its safe correlation fields: %#v", event)
	}
	catalog.versionResult.Refresh.Generation++
	_ = serve("catalog-request-next-generation")
	if got := strings.Count(output.String(), "catalog_failure_observed"); got != 2 {
		t.Fatalf("new generation was not logged: %s", output.String())
	}
}

func TestCatalogAcceptedEventRequiresDurableQueuedWork(t *testing.T) {
	var output bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&output, nil))
	request := httptest.NewRequest(http.MethodPost, "/", nil)
	request = request.WithContext(context.WithValue(request.Context(), loggerContextKey{}, logger.With("request_id", "retry-request")))
	logCatalogRefreshAccepted(request, "tools", "python", tools.CatalogRequest{Action: "retry", ExpectedGeneration: 7}, tools.ComponentVersionResult{Refresh: tools.CatalogRefresh{Phase: tools.CatalogQueued, Generation: 8}})
	logCatalogRefreshAccepted(request, "tools", "python", tools.CatalogRequest{Action: "retry", ExpectedGeneration: 7}, tools.ComponentVersionResult{Refresh: tools.CatalogRefresh{Phase: tools.CatalogFailed, Generation: 7}})
	lines := strings.Split(strings.TrimSpace(output.String()), "\n")
	if len(lines) != 1 {
		t.Fatalf("nonaccepted Retry emitted a refresh-accepted event: %s", output.String())
	}
	var event map[string]any
	if err := json.Unmarshal([]byte(lines[0]), &event); err != nil {
		t.Fatal(err)
	}
	if event["event"] != "catalog_refresh_accepted" || event["outcome"] != "accepted" || event["action"] != "retry" || event["component_id"] != "python" || event["generation"] != float64(8) || event["request_id"] != "retry-request" {
		t.Fatalf("accepted Retry event is incomplete: %#v", event)
	}
}

func TestCatalogReadDebugUsesProductionHandlerAndBoundedSafeProjection(t *testing.T) {
	for _, level := range []slog.Level{slog.LevelInfo, slog.LevelDebug} {
		var logs bytes.Buffer
		logger := slog.New(slog.NewJSONHandler(&logs, &slog.HandlerOptions{Level: level}))
		api := toolAPI{catalog: &componentCatalogFixture{}, readLog: &diagnostics.Window{}}
		for range 3 {
			req := httptest.NewRequest("GET", "/v1/components/tools/python/versions?search=PRIVATE_CANARY", nil)
			req.SetPathValue("kind", "tools")
			req.SetPathValue("id", "python")
			req = req.WithContext(context.WithValue(req.Context(), loggerContextKey{}, logger.With("request_id", "read-request")))
			api.componentVersions(httptest.NewRecorder(), req, "owner")
		}
		want := 0
		if level == slog.LevelDebug {
			want = 1
		}
		if strings.Count(logs.String(), "catalog_projection_read") != want || strings.Contains(logs.String(), "PRIVATE_CANARY") {
			t.Fatal(logs.String())
		}
		if want == 1 && !strings.Contains(logs.String(), `"request_id":"read-request"`) {
			t.Fatal(logs.String())
		}
	}
}

func (c *componentCatalogFixture) RequestComponentVersions(_ context.Context, kind, id string, request tools.CatalogRequest) (tools.ComponentVersionResult, error) {
	c.kind = kind
	c.id = id
	return tools.ComponentVersionResult{Refresh: tools.CatalogRefresh{Phase: tools.CatalogQueued}}, c.err
}
func TestComponentHandlersPreserveQueriesAndMapDiscoveryFailures(t *testing.T) {
	for _, tc := range []struct {
		name   string
		err    error
		status int
		code   string
	}{{"ready", nil, 200, "1.6.4"}, {"unsupported", tools.ErrComponentUnsupported, 404, "component_not_found"}, {"invalid", session.ErrInvalidInput, 400, "invalid_request"}, {"unavailable", tools.ErrCatalogUnavailable, 503, "tool_catalog_unavailable"}} {
		t.Run(tc.name, func(t *testing.T) {
			catalog := &componentCatalogFixture{err: tc.err}
			request := httptest.NewRequest("GET", "/v1/components/tools/go/versions?search=Go%201.6&page=2", nil)
			request.SetPathValue("kind", "tools")
			request.SetPathValue("id", "go")
			response := httptest.NewRecorder()
			toolAPI{catalog: catalog}.componentVersions(response, request, "owner")
			if response.Code != tc.status || !strings.Contains(response.Body.String(), tc.code) || catalog.query != "Go 1.6" || catalog.kind != "tools" || catalog.id != "go" || catalog.page != 2 {
				t.Fatalf("response %d %s, request %+v", response.Code, response.Body.String(), catalog)
			}
		})
	}
	catalog := &componentCatalogFixture{}
	response := httptest.NewRecorder()
	toolAPI{catalog: catalog}.searchComponents(response, httptest.NewRequest("GET", "/v1/components/search?search=golang&page=3", nil), "owner")
	if response.Code != 200 || catalog.query != "golang" || catalog.page != 3 {
		t.Fatalf("search = %d %+v", response.Code, catalog)
	}
	request := httptest.NewRequest("POST", "/v1/components/services/mongo/versions/refresh", strings.NewReader(`{"action":"ensure"}`))
	request.SetPathValue("kind", "services")
	request.SetPathValue("id", "mongo")
	response = httptest.NewRecorder()
	toolAPI{catalog: catalog}.refreshComponentVersions(response, request, "owner")
	if response.Code != 202 || catalog.kind != "services" || catalog.id != "mongo" {
		t.Fatalf("refresh = %d %+v", response.Code, catalog)
	}
}
