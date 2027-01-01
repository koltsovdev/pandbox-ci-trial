package httpapi

import (
	"context"
	"net/http"
	"net/http/httptest"
	"slices"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/koltsovdev/pandbox/internal/apiconnections"
	"github.com/koltsovdev/pandbox/internal/auth"
	"github.com/koltsovdev/pandbox/internal/chatintegrations/mattermost"
	"github.com/koltsovdev/pandbox/internal/chatintegrations/telegram"
	"github.com/koltsovdev/pandbox/internal/credentials"
	"github.com/koltsovdev/pandbox/internal/environment"
	"github.com/koltsovdev/pandbox/internal/execution"
	"github.com/koltsovdev/pandbox/internal/integrationicons"
	"github.com/koltsovdev/pandbox/internal/integrations"
	"github.com/koltsovdev/pandbox/internal/observability"
	"github.com/koltsovdev/pandbox/internal/openai"
	"github.com/koltsovdev/pandbox/internal/resources"
	"github.com/koltsovdev/pandbox/internal/session"
	"github.com/koltsovdev/pandbox/internal/terminal"
	"github.com/koltsovdev/pandbox/internal/tools"
	"github.com/koltsovdev/pandbox/internal/workspace"
)

// Stubs that only make an optional dependency non-nil. Registration never
// calls them; the inventory test needs every conditional route registered.
type (
	stubDependencies   struct{}
	stubRepositories   struct{ RepositoryCatalog }
	stubOutputStorage  struct{ OutputStoragePolicy }
	stubHistory        struct{ ConversationHistory }
	stubTimeZone       struct{ TimeZoneSettingsStore }
	stubGitIdentity    struct{ GitIdentitySettingsStore }
	stubSandboxCount   struct{ SandboxCountStore }
	stubSandboxNames   struct{ SandboxNamesStore }
	stubLimits         struct{ WorkspaceLimitsService }
	stubRecap          struct{ RecapDefaultsStore }
	stubTheme          struct{ ThemeSettingsStore }
	stubOwnerView      struct{ OwnerViewSettingsStore }
	stubSessionGroups  struct{ SessionGroupsStore }
	stubReleaseUpdates struct{ ReleaseUpdates }
	stubStorage        struct{ StorageService }
	stubConversations  struct {
		ConversationService
		QuestionService
	}
	stubIconStore   struct{ integrationicons.Store }
	stubAssignments interface {
		UpdateProfileAPIConnectionsCAS(context.Context, string, string, int64, []string) (environment.Profile, error)
	}
	stubProfiles struct {
		ProfileRepository
		tools.PreparationStatusReader
		stubAssignments
	}
	stubToolCatalog interface {
		Catalog(context.Context, string) ([]tools.PublicTool, error)
		Search(context.Context, string, string, int, int) (tools.SearchResult, error)
	}
	stubTools      struct{ stubToolCatalog }
	stubToolWorker interface {
		WorkerState(context.Context) (tools.WorkerState, error)
	}
	stubToolDiagnostic struct{ stubToolWorker }
)

func (stubDependencies) Check(context.Context) error { return nil }

// minimalHandlerConfig is what NewHandler requires, with the given auth.
func minimalHandlerConfig(t *testing.T, service *auth.Service) HandlerConfig {
	t.Helper()
	lifecycle, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	return HandlerConfig{LifecycleContext: lifecycle, Readiness: &Readiness{}, Dependencies: stubDependencies{},
		DependencyCheckTimeout: time.Second, Auth: service, PublicOrigin: "https://pandbox.example", CookieSecure: true}
}

// fullHandlerConfig sets every optional dependency, so that every route
// NewHandler can register is registered.
func fullHandlerConfig(t *testing.T, service *auth.Service) HandlerConfig {
	t.Helper()
	cfg := minimalHandlerConfig(t, service)
	cfg.WebDir = t.TempDir()
	cfg.Sessions = &session.Service{}
	cfg.Executions = &execution.Service{}
	cfg.Terminals = &terminal.Service{}
	cfg.Workspace = &workspace.Manager{}
	cfg.Repositories = stubRepositories{}
	cfg.OutputStorage = stubOutputStorage{}
	cfg.ConversationHistory = stubHistory{}
	cfg.TimeZoneSettings = stubTimeZone{}
	cfg.GitIdentitySettings = stubGitIdentity{}
	cfg.SandboxCount = stubSandboxCount{}
	cfg.SandboxNames = stubSandboxNames{}
	cfg.WorkspaceLimits = stubLimits{}
	cfg.RecapDefaults = stubRecap{}
	cfg.ThemeSettings = stubTheme{}
	cfg.OwnerViewSettings = stubOwnerView{}
	cfg.SessionGroups = stubSessionGroups{}
	cfg.ReleaseUpdates = stubReleaseUpdates{}
	cfg.IntegrationIcons = integrationicons.New(stubIconStore{}, nil, auth.OwnerID)
	cfg.Storage = stubStorage{}
	cfg.Conversations = stubConversations{}
	cfg.Mattermost = &mattermost.Service{}
	cfg.Telegram = &telegram.Service{}
	cfg.Resources = &resources.Service{}
	cfg.Integrations = &integrations.Service{}
	cfg.APIConnections = &apiconnections.Service{}
	cfg.Credentials = &credentials.Service{}
	cfg.OpenAI = &openai.Client{}
	cfg.Tools = stubTools{}
	cfg.Profiles = stubProfiles{}
	cfg.Diagnostics = &observability.Recorder{}
	cfg.PIDHistory = &observability.PIDHistory{}
	cfg.ToolDiagnostics = stubToolDiagnostic{}
	return cfg
}

func sortedKeys(set map[string]bool) []string {
	keys := make([]string, 0, len(set))
	for key := range set {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	return keys
}

// Every registered route is classified for mobile credentials, and the
// policy names no route that is not registered.
func TestMobileRoutePolicyCoversEveryRegisteredRoute(t *testing.T) {
	f := newMobileHTTPFixture(t, true, nil)
	_, full, err := newRouter(fullHandlerConfig(t, f.service))
	if err != nil {
		t.Fatal(err)
	}
	registered := map[string]bool{}
	for _, pattern := range full.patterns {
		if registered[pattern] {
			t.Fatalf("pattern %q registered twice", pattern)
		}
		registered[pattern] = true
	}
	var unclassified, stale []string
	for pattern := range registered {
		if _, ok := mobileRoutePolicy[pattern]; !ok {
			unclassified = append(unclassified, pattern)
		}
	}
	for pattern := range mobileRoutePolicy {
		if !registered[pattern] {
			stale = append(stale, pattern)
		}
	}
	sort.Strings(unclassified)
	sort.Strings(stale)
	if len(unclassified) != 0 || len(stale) != 0 {
		t.Fatalf("mobile route policy is out of date:\nunclassified (add to mobileRoutePolicy): %q\nstale (remove): %q", unclassified, stale)
	}
	if len(mobileClosedRoutes)+len(mobileOpenRoutes)+9 != len(mobileRoutePolicy) {
		t.Fatal("a pattern is listed twice in the mobile route policy")
	}

	// With optional dependencies off, the routes registered are still a
	// classified subset.
	for name, cfg := range map[string]HandlerConfig{"minimal": minimalHandlerConfig(t, f.service), "no auth": minimalHandlerConfig(t, nil)} {
		_, routes, err := newRouter(cfg)
		if err != nil {
			t.Fatal(err)
		}
		for _, pattern := range routes.patterns {
			if !registered[pattern] {
				t.Fatalf("%s: %q is registered but not in the full inventory", name, pattern)
			}
		}
	}

	open := map[string]bool{}
	for pattern, access := range mobileRoutePolicy {
		if access != mobileClosed {
			open[pattern] = true
		}
	}
	// The routes a device may use, by exact pattern. Changing this list is a
	// change of the mobile contract.
	want := []string{"GET " + mobileConfigPath, "GET " + mobileSessionPath, "POST " + mobileLoginPath, "POST " + mobileLogoutPath,
		"POST " + mobileLoginStartPath, "POST " + mobileLoginCompletePath,
		"GET /v1/settings/view", "PUT /v1/settings/view",
		"GET /v1/settings/session-groups", "PUT /v1/settings/session-groups", "GET /v1/settings/sandbox-count", "PUT /v1/settings/sandbox-count",
		"GET /v1/settings/execution-output", "PUT /v1/settings/execution-output", "GET /v1/settings/conversation-history", "PUT /v1/settings/conversation-history", "GET /v1/preparation",
		"GET /v1/settings/sandbox-limits", "GET /v1/settings/statistics", "GET /v1/settings/statistics/events", "GET /v1/settings/storage", "POST /v1/settings/storage/refresh",
		"GET /v1/settings/updates", "PUT /v1/settings/updates", "GET /v1/settings/time-zone", "PUT /v1/settings/time-zone",
		"GET /v1/settings/session-recap", "PUT /v1/settings/session-recap", "GET /v1/settings/sandbox-names", "PUT /v1/settings/sandbox-names",
		"GET /v1/settings/git-identity", "PUT /v1/settings/git-identity", "GET /v1/settings/theme", "PUT /v1/settings/theme",
		"GET /api/v1/auth/close-preferences", "PUT /api/v1/auth/close-preferences",
		"GET /v1/settings/integration-icons", "GET /v1/settings/integration-icons/{service}/image", "GET /v1/settings/owner-avatar",
		"PUT /v1/settings/integration-icons/{service}", "DELETE /v1/settings/integration-icons/{service}",
		"GET /v1/questions",
		"GET /v1/conversations/{id}/questions/{number}/images/{index}",
		"POST /v1/conversations/{id}/questions/{number}/answer",
		"POST /v1/conversations/{id}/questions/{number}/undo",
		"POST /v1/conversations/{id}/question-actions/{action_id}/undo",
		"POST /v1/conversations/{id}/merge-requests/{number}/decision",
		"POST /v1/conversations/{id}/merge-requests/{number}/undo",
		"GET /v1/conversations/{id}/merge-requests/{number}/pipeline",
		"GET /v1/sessions", "GET /v1/sessions/{id}", "GET /v1/sessions/{id}/close-check", "GET /v1/sessions/{id}/files/{name}",
		"PATCH /v1/sessions/{id}", "GET /v1/sessions/{id}/resources/events",
		"GET /v1/sessions/{id}/conversations", "DELETE /v1/sessions/{id}", "POST /v1/conversations", "PUT /v1/sessions/{id}/files/{name}", "GET /v1/instance", "GET /v1/conversations/{id}", "GET /v1/conversations/{id}/events",
		"GET /v1/conversations/{id}/feed", "GET /v1/conversations/{id}/feed/changes", "GET /v1/conversations/{id}/feed/tools/{origin_seq}",
		"GET /v1/conversations/{id}/messages/{message_id}", "POST /v1/conversations/{id}/messages",
		"POST /v1/conversations/{id}/participants/{role}/cancel", "POST /v1/conversations/{id}/stop", "PUT /v1/conversations/{id}/read",
		"GET /v1/conversations/{id}/history/{seq}/file", "GET /v1/conversations/recent-configurations",
		"GET /v1/environment-profiles", "GET /v1/environment-profiles/{id}",
		"POST /v1/environment-profiles", "PUT /v1/environment-profiles/{id}", "DELETE /v1/environment-profiles/{id}",
		"POST /v1/environment-profiles/{id}/retry", "DELETE /v1/environment-profiles/{id}/candidate",
		"GET /api/v1/api-connections", "POST /api/v1/api-connections", "PUT /api/v1/api-connections/{id}", "DELETE /api/v1/api-connections/{id}", "DELETE /api/v1/api-connections/{id}/token",
		"PUT /api/v1/environment-profiles/{id}/api-connections", "GET /v1/agents", "GET /v1/repositories",
		"GET /v1/repositories/recent", "GET /v1/repositories/{id}", "GET /v1/components/search",
		"GET /v1/components/{kind}/{id}/versions", "POST /v1/components/{kind}/{id}/versions/refresh", "GET /v1/tools", "GET /v1/tools/search", "GET /v1/tools/{name}/versions",
		"GET /v1/workspace/stream", "POST /api/v1/voice/transcriptions",
		"GET /api/v1/integrations", "POST /api/v1/integrations/codex/check", "POST /api/v1/integrations/claude/check",
		"PUT /api/v1/integrations/claude/context", "PUT /api/v1/integrations/claude", "PUT /api/v1/integrations/gitlab", "PUT /api/v1/integrations/github", "DELETE /api/v1/integrations/{kind}",
		"GET /api/v1/integrations/mattermost", "PUT /api/v1/integrations/mattermost", "PATCH /api/v1/integrations/mattermost/presentation", "DELETE /api/v1/integrations/mattermost",
		"GET /api/v1/integrations/telegram", "PUT /api/v1/integrations/telegram", "PATCH /api/v1/integrations/telegram/presentation", "DELETE /api/v1/integrations/telegram", "POST /api/v1/integrations/telegram/retry",
		"GET /api/v1/service-tokens", "DELETE /api/v1/service-tokens/{id}"}
	sort.Strings(want)
	if got := sortedKeys(open); !slices.Equal(got, want) {
		t.Fatalf("routes not closed to mobile credentials = %q, want %q", got, want)
	}
	if len(open) != 116 {
		t.Fatalf("%d routes are open to mobile credentials, want 116", len(open))
	}
}

// samplePath turns a pattern into a concrete request path.
func samplePath(pattern string) (string, string) {
	method, route, _ := strings.Cut(pattern, " ")
	segments := strings.Split(route, "/")
	for i, segment := range segments {
		if strings.HasPrefix(segment, "{") {
			segments[i] = "0123456789abcdef0123456789abcdef"
		}
	}
	return method, strings.Join(segments, "/")
}

// A valid mobile token on any closed route, and HEAD on any route, is
// refused by the gate; the ServeMux and its handlers never see it.
func TestMobileGateRefusesClosedRoutesBeforeAnyHandler(t *testing.T) {
	f := newMobileHTTPFixture(t, true, nil)
	_, full, err := newRouter(fullHandlerConfig(t, f.service))
	if err != nil {
		t.Fatal(err)
	}
	token := f.signIn()
	reached := 0
	gate := mobileGate{service: f.service, mux: full.mux, available: true, next: http.HandlerFunc(func(http.ResponseWriter, *http.Request) { reached++ })}
	for _, pattern := range full.patterns {
		method, target := samplePath(pattern)
		access := mobileRoutePolicy[pattern]
		if access == mobileClosed {
			result := httptest.NewRecorder()
			gate.ServeHTTP(result, withBearer(httptest.NewRequest(method, target, nil), token))
			if reached != 0 {
				t.Fatalf("%s reached the handler", pattern)
			}
			wantError(t, result, http.StatusForbidden, "mobile_route_forbidden")
		}
		if method == http.MethodGet && access != mobileIgnoresCredentials {
			result := httptest.NewRecorder()
			gate.ServeHTTP(result, withBearer(httptest.NewRequest(http.MethodHead, target, nil), token))
			if reached != 0 || (result.Code != http.StatusForbidden && result.Code != http.StatusBadRequest) {
				t.Fatalf("HEAD %s = %d, reached=%d", target, result.Code, reached)
			}
		}
	}
	// Unregistered paths, non-canonical paths and the public images that are
	// served before the ServeMux are closed too.
	for _, target := range []string{"/v1/nothing-here", "/api/v1/mobile/auth//session", "/api/v1/mobile/auth/./session", "/api/v1/mobile/auth/session/",
		"/api/v1/mobile/../mobile/auth/session", integrationicons.AgentPath("claude"), "/"} {
		result := httptest.NewRecorder()
		gate.ServeHTTP(result, withBearer(httptest.NewRequest(http.MethodGet, target, nil), token))
		if reached != 0 {
			t.Fatalf("%s reached the handler", target)
		}
		wantError(t, result, http.StatusForbidden, "mobile_route_forbidden")
	}
	for _, method := range []string{http.MethodPost, http.MethodPut, http.MethodDelete, http.MethodPatch, http.MethodOptions} {
		result := httptest.NewRecorder()
		gate.ServeHTTP(result, withBearer(httptest.NewRequest(method, mobileSessionPath, nil), token))
		if reached != 0 {
			t.Fatalf("%s session reached the handler", method)
		}
		wantError(t, result, http.StatusForbidden, "mobile_route_forbidden")
	}

	// The open session route is reached with the principal, and only then.
	result := httptest.NewRecorder()
	gate.ServeHTTP(result, withBearer(httptest.NewRequest(http.MethodGet, mobileSessionPath, nil), token))
	if reached != 1 {
		t.Fatalf("open route reached %d times (%d %s)", reached, result.Code, result.Body.String())
	}
	// Requests without a mobile credential pass through untouched.
	gate.ServeHTTP(httptest.NewRecorder(), withBearer(httptest.NewRequest(http.MethodGet, "/v1/sessions", nil), "service-token-value"))
	gate.ServeHTTP(httptest.NewRecorder(), withBrowser(httptest.NewRequest(http.MethodGet, "/v1/sessions", nil), f.browser, false))
	if reached != 3 {
		t.Fatalf("non-mobile requests were stopped: reached=%d", reached)
	}
}
