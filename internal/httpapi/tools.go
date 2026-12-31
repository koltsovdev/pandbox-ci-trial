package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"strconv"
	"strings"

	"github.com/koltsovdev/pandbox/internal/diagnostics"
	"github.com/koltsovdev/pandbox/internal/session"
	"github.com/koltsovdev/pandbox/internal/tools"
	"github.com/koltsovdev/pandbox/internal/workspace"
)

type toolCatalog interface {
	Catalog(context.Context, string) ([]tools.PublicTool, error)
	Search(context.Context, string, string, int, int) (tools.SearchResult, error)
}

type toolAPI struct {
	catalog    toolCatalog
	sessions   sessionAPI
	failureLog *diagnostics.Window
	readLog    *diagnostics.Window
}

func catalogRequestLogger(r *http.Request) *slog.Logger {
	logger, _ := r.Context().Value(loggerContextKey{}).(*slog.Logger)
	return logger
}

func (api toolAPI) observeCatalogFailure(r *http.Request, kind, id string, result tools.ComponentVersionResult) {
	failure := result.Refresh.Failure
	if result.Refresh.Phase != tools.CatalogFailed || failure == nil || api.failureLog == nil {
		return
	}
	key := strings.Join([]string{kind, id}, "\x00")
	signature := strconv.FormatInt(result.Refresh.Generation, 10) + "\x00" + failure.Code
	if allowed, _, _ := api.failureLog.Allow(key, signature); !allowed {
		return
	}
	if logger := catalogRequestLogger(r); logger != nil {
		logger.Warn("Component catalog failure served", "event", "catalog_failure_observed", "outcome", "failed", "component_kind", kind, "component_id", id, "generation", result.Refresh.Generation, "error_code", failure.Code, "saved_release_count", result.SavedReleaseCount, "phase", result.Refresh.Phase)
	}
}

func logCatalogRefreshAccepted(r *http.Request, kind, id string, request tools.CatalogRequest, result tools.ComponentVersionResult) {
	switch result.Refresh.Phase {
	case tools.CatalogQueued, tools.CatalogRunning, tools.CatalogRetryWait:
	default:
		return
	}
	if logger := catalogRequestLogger(r); logger != nil {
		logger.Info("Component catalog refresh accepted", "event", "catalog_refresh_accepted", "outcome", "accepted", "action", request.Action, "component_kind", kind, "component_id", id, "generation", result.Refresh.Generation, "phase", result.Refresh.Phase)
	}
}

func (api toolAPI) register(mux routes) {
	mux.HandleFunc("GET /v1/components/search", api.sessions.authorize("sessions:read", api.searchComponents))
	mux.HandleFunc("GET /v1/components/{kind}/{id}/versions", api.sessions.authorize("sessions:read", api.componentVersions))
	mux.HandleFunc("POST /v1/components/{kind}/{id}/versions/refresh", api.sessions.authorize("sessions:write", api.refreshComponentVersions))
	mux.HandleFunc("GET /v1/tools", api.sessions.authorize("sessions:read", api.list))
	mux.HandleFunc("GET /v1/tools/search", api.sessions.authorize("sessions:read", api.searchTools))
	mux.HandleFunc("GET /v1/tools/{name}/versions", api.sessions.authorize("sessions:read", api.search))
}

func (api toolAPI) searchTools(w http.ResponseWriter, r *http.Request, _ string) {
	catalog, ok := api.catalog.(interface {
		SearchMiseTools(context.Context, string, int, int) (tools.MiseToolSearchResult, error)
	})
	if !ok {
		writeAPIError(w, http.StatusServiceUnavailable, "tool_catalog_unavailable", "Tool catalog is unavailable")
		return
	}
	result, err := catalog.SearchMiseTools(r.Context(), r.URL.Query().Get("search"), queryPositiveInt(r, "page", 1), queryPositiveInt(r, "per_page", 20))
	if errors.Is(err, session.ErrInvalidInput) {
		writeAPIError(w, http.StatusBadRequest, "invalid_request", "Tool search is invalid")
		return
	}
	if err != nil {
		logRequestError(r, "search mise catalog", err)
		writeAPIError(w, http.StatusServiceUnavailable, "tool_catalog_unavailable", "Tool catalog is unavailable")
		return
	}
	writeJSON(w, http.StatusOK, result)
}

func (api toolAPI) list(w http.ResponseWriter, r *http.Request, ownerID string) {
	items, err := api.catalog.Catalog(r.Context(), ownerID)
	if errors.Is(err, tools.ErrCatalogUnavailable) {
		writeAPIError(w, http.StatusServiceUnavailable, "tool_catalog_unavailable", "Tool catalog is unavailable")
		return
	}
	if err != nil {
		logRequestError(r, "load tool catalog", err)
		writeAPIError(w, http.StatusServiceUnavailable, "tool_catalog_unavailable", "Tool catalog is unavailable")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"tools": items})
}

func (api toolAPI) search(w http.ResponseWriter, r *http.Request, _ string) {
	page, perPage := queryPositiveInt(r, "page", 1), queryPositiveInt(r, "per_page", 20)
	result, err := api.catalog.Search(r.Context(), strings.TrimSpace(r.PathValue("name")), r.URL.Query().Get("search"), page, perPage)
	if errors.Is(err, session.ErrInvalidInput) {
		writeAPIError(w, http.StatusBadRequest, "invalid_request", "Version search is invalid")
		return
	}
	if err != nil {
		logRequestError(r, "search tool versions", err)
		writeAPIError(w, http.StatusServiceUnavailable, "tool_catalog_unavailable", "Tool catalog is unavailable")
		return
	}
	writeJSON(w, http.StatusOK, result)
}

func queryPositiveInt(r *http.Request, name string, fallback int) int {
	value := strings.TrimSpace(r.URL.Query().Get(name))
	if value == "" {
		return fallback
	}
	parsed, err := strconv.Atoi(value)
	if err != nil {
		return -1
	}
	return parsed
}

func (api toolAPI) searchComponents(w http.ResponseWriter, r *http.Request, _ string) {
	catalog, ok := api.catalog.(interface {
		SearchComponents(context.Context, string, int, int, ...string) (tools.ComponentSearchResult, error)
	})
	if !ok {
		writeAPIError(w, 503, "tool_catalog_unavailable", "Component catalog is unavailable")
		return
	}
	result, err := catalog.SearchComponents(r.Context(), r.URL.Query().Get("search"), queryPositiveInt(r, "page", 1), queryPositiveInt(r, "per_page", 20), strings.Split(r.URL.Query().Get("exclude"), ",")...)
	if errors.Is(err, session.ErrInvalidInput) {
		writeAPIError(w, 400, "invalid_request", "Component search is invalid")
		return
	}
	if err != nil {
		logRequestError(r, "search components", err)
		writeAPIError(w, 503, "tool_catalog_unavailable", "Component catalog is unavailable")
		return
	}
	writeJSON(w, 200, result)
}
func (api toolAPI) componentVersions(w http.ResponseWriter, r *http.Request, _ string) {
	catalog, ok := api.catalog.(interface {
		SearchComponentVersions(context.Context, string, string, string, int, int, ...int64) (tools.ComponentVersionResult, error)
	})
	if !ok {
		writeAPIError(w, 503, "tool_catalog_unavailable", "Versions are unavailable")
		return
	}
	var revision []int64
	if value := r.URL.Query().Get("catalog_revision"); value != "" {
		n, err := strconv.ParseInt(value, 10, 64)
		if err != nil || n < 0 {
			writeAPIError(w, 400, "invalid_request", "Catalog revision is invalid")
			return
		}
		revision = append(revision, n)
	}
	result, err := catalog.SearchComponentVersions(r.Context(), r.PathValue("kind"), r.PathValue("id"), r.URL.Query().Get("search"), queryPositiveInt(r, "page", 1), queryPositiveInt(r, "per_page", 20), revision...)
	if errors.Is(err, tools.ErrCatalogRevisionConflict) {
		writeAPIError(w, 409, "catalog_revision_changed", "Saved versions changed; reload the first page")
		return
	}
	if errors.Is(err, tools.ErrComponentUnsupported) {
		writeAPIError(w, 404, "component_not_found", "Component is unsupported")
		return
	}
	if errors.Is(err, session.ErrInvalidInput) {
		writeAPIError(w, 400, "invalid_request", "Version search is invalid")
		return
	}
	if err != nil {
		logRequestError(r, "search component versions", err)
		writeAPIError(w, 503, "tool_catalog_unavailable", "Versions are unavailable")
		return
	}
	api.observeCatalogFailure(r, r.PathValue("kind"), r.PathValue("id"), result)
	api.observeCatalogRead(r, result)
	writeJSON(w, 200, result)
}
func (api toolAPI) refreshComponentVersions(w http.ResponseWriter, r *http.Request, ownerID string) {
	catalog, ok := api.catalog.(interface {
		RequestComponentVersions(context.Context, string, string, tools.CatalogRequest) (tools.ComponentVersionResult, error)
	})
	if !ok {
		writeAPIError(w, 503, "tool_catalog_unavailable", "Versions are unavailable")
		return
	}
	var command tools.CatalogRequest
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1024))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&command); err != nil || (command.Action != "ensure" && command.Action != "retry") || command.ExpectedGeneration < 0 || command.Action == "retry" && command.ExpectedGeneration < 1 {
		writeAPIError(w, 400, "invalid_request", "Refresh command is invalid")
		return
	}
	if err := decoder.Decode(&struct{}{}); err != io.EOF {
		writeAPIError(w, 400, "invalid_request", "Refresh command is invalid")
		return
	}
	result, err := catalog.RequestComponentVersions(r.Context(), r.PathValue("kind"), r.PathValue("id"), command)
	if errors.Is(err, tools.ErrComponentUnsupported) {
		writeAPIError(w, 404, "component_not_found", "Component is unsupported")
		return
	}
	if errors.Is(err, session.ErrInvalidInput) {
		writeAPIError(w, 400, "invalid_request", "Component is unavailable")
		return
	}
	if errors.Is(err, tools.ErrCatalogRevisionConflict) {
		writeAPIError(w, 409, "catalog_revision_changed", "Refresh operation changed; reload versions")
		return
	}
	if err != nil {
		logRequestError(r, "request component versions", err)
		writeAPIError(w, 503, "tool_catalog_unavailable", "Versions could not be requested")
		return
	}
	logCatalogRefreshAccepted(r, r.PathValue("kind"), r.PathValue("id"), command, result)
	api.observeCatalogFailure(r, r.PathValue("kind"), r.PathValue("id"), result)
	if api.sessions.workspace != nil {
		api.sessions.workspace.WatchComponentCatalog(ownerID, workspace.CatalogName{Kind: r.PathValue("kind"), ID: r.PathValue("id")},
			tools.ComponentCatalogState{Revision: result.Revision, Phase: result.Refresh.Phase, Attempts: result.Refresh.Attempts}, result.Refresh.Deadline)
	}
	status := http.StatusOK
	switch result.Refresh.Phase {
	case tools.CatalogQueued, tools.CatalogRunning, tools.CatalogRetryWait:
		status = http.StatusAccepted
	}
	writeJSON(w, status, result)
}
