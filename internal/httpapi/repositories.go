package httpapi

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"strconv"
	"time"

	"github.com/koltsovdev/pandbox/internal/diagnostics"
	"github.com/koltsovdev/pandbox/internal/gitlab"
	"github.com/koltsovdev/pandbox/internal/repositories"
	"github.com/koltsovdev/pandbox/internal/session"
)

// RepositoryCatalog is the V1 repository service over all connected sources.
type RepositoryCatalog interface {
	List(context.Context, string, string, int, int) (repositories.Page, error)
	Get(context.Context, string, string) (repositories.Repository, error)
}

type repositoryAPI struct {
	client   RepositoryCatalog
	sessions sessionAPI
}

func (api repositoryAPI) register(mux *http.ServeMux) {
	mux.HandleFunc("GET /v1/repositories", api.sessions.authorize("repositories:read", api.list))
	mux.HandleFunc("GET /v1/repositories/recent", api.sessions.authorize("repositories:read", api.recent))
	mux.HandleFunc("GET /v1/repositories/{id}", api.sessions.authorize("repositories:read", api.get))
}

// recent reauthorizes the newest repositories from V1 session history through
// the adapter of each repository's own source. Deleted, inaccessible and
// disconnected repositories are skipped; a failing source is reported in
// incomplete_sources. Only when no connected source answered is it 503.
func (api repositoryAPI) recent(w http.ResponseWriter, r *http.Request, ownerID string) {
	limit := 5
	if raw := r.URL.Query().Get("limit"); raw != "" {
		value, err := strconv.Atoi(raw)
		if err != nil || value < 1 || value > 20 {
			writeAPIError(w, http.StatusBadRequest, "invalid_request", "Recent repository limit must be between 1 and 20")
			return
		}
		limit = value
	}
	r = observeRepositoryRequests(r, "repository_recent")
	page, err := session.AuthorizedRecentRepositories(r.Context(), api.sessions.service, api.client, ownerID, limit)
	for _, outcome := range page.Outcomes {
		logRequestError(r, "read recent "+outcome.Source+" repositories", outcome.Err)
	}
	if err != nil {
		api.recentUnavailable(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"repositories": page.Repositories, "incomplete_sources": page.IncompleteSources})
}

func (api repositoryAPI) recentUnavailable(w http.ResponseWriter, r *http.Request, err error) {
	logRequestError(r, "read recent authorized repositories", err)
	w.Header().Set("Retry-After", "1")
	writeAPIError(w, http.StatusServiceUnavailable, "repository_history_unavailable", "Recent repositories are temporarily unavailable; retry the request")
}

func (api repositoryAPI) list(w http.ResponseWriter, r *http.Request, ownerID string) {
	r = observeRepositoryRequests(r, "repository_list")
	page, perPage := queryPositiveInt(r, "page", 1), queryPositiveInt(r, "per_page", 20)
	result, err := api.client.List(r.Context(), ownerID, r.URL.Query().Get("search"), page, perPage)
	if errors.Is(err, repositories.ErrInvalidRequest) {
		writeAPIError(w, http.StatusBadRequest, "invalid_request", "Repository search is invalid; page × per_page must not exceed 1000")
		return
	}
	if errors.Is(r.Context().Err(), context.Canceled) {
		return
	}
	for _, outcome := range result.Outcomes {
		logRepositorySource(r, outcome)
	}
	if err != nil {
		w.Header().Set("Retry-After", "1")
		writeAPIError(w, http.StatusServiceUnavailable, "repositories_unavailable", "Repository sources are temporarily unavailable; retry the request")
		return
	}
	writeJSON(w, http.StatusOK, result)
}

// logRepositorySource keeps a source failure and a reached limit apart; the
// limit is a product bound, not a failure.
func logRepositorySource(r *http.Request, outcome repositories.SourceOutcome) {
	switch outcome.Outcome {
	case repositories.OutcomeFailed:
		logRequestError(r, "list "+outcome.Source+" repositories", outcome.Err)
	case repositories.OutcomeLimited:
		if logger, ok := r.Context().Value(loggerContextKey{}).(*slog.Logger); ok {
			logger.LogAttrs(r.Context(), slog.LevelInfo, "repository source reached its listing limit", slog.String("event", "repository_source_limited"), slog.String("source", diagnostics.ID(outcome.Source)), slog.String("outcome", "limited"))
		}
	}
}

func (api repositoryAPI) get(w http.ResponseWriter, r *http.Request, ownerID string) {
	r = observeRepositoryRequests(r, "repository_get")
	get := api.client.Get
	if requestAuthKind(r.Context()) == authBrowser && r.Header.Get("X-Pandbox-Repository-Purpose") == "display" {
		if metadata, ok := api.client.(interface {
			GetMetadata(context.Context, string, string) (repositories.Repository, error)
		}); ok {
			get = metadata.GetMetadata
		}
	}
	repository, err := get(r.Context(), ownerID, r.PathValue("id"))
	var limited *gitlab.RateLimitError
	switch {
	case errors.Is(err, repositories.ErrInvalidID):
		writeAPIError(w, http.StatusBadRequest, "invalid_request", "Repository ID is invalid")
		return
	case errors.Is(err, repositories.ErrNotFound) || errors.Is(err, repositories.ErrNotConnected):
		writeAPIError(w, http.StatusNotFound, "not_found", "Repository not found")
		return
	case errors.As(err, &limited):
		logRequestError(r, "load repository", err)
		delay := limited.RetryAfter(time.Now())
		seconds := int64(delay / time.Second)
		if delay%time.Second != 0 {
			seconds++
		}
		w.Header().Set("Retry-After", strconv.FormatInt(max(1, seconds), 10))
		writeAPIError(w, http.StatusTooManyRequests, "gitlab_rate_limited", "GitLab is rate limiting repository requests")
		return
	case err != nil:
		if errors.Is(r.Context().Err(), context.Canceled) {
			return
		}
		logRequestError(r, "load repository", err)
		writeAPIError(w, http.StatusBadGateway, "repository_source_unavailable", "The repository source is unavailable")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"repository": repository})
}
