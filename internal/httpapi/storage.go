package httpapi

import (
	"context"
	"errors"
	"net/http"

	"github.com/koltsovdev/pandbox/internal/mobileview"
	"github.com/koltsovdev/pandbox/internal/storage"
)

// StorageService serves the Storage page. Every call returns at once; a
// measurement or a removal is only requested.
type StorageService interface {
	statisticsStorage
	View(context.Context) (storage.View, error)
	Refresh(context.Context) (storage.View, error)
	UpdateSettings(context.Context, int64, []string) (storage.Settings, error)
	Images(context.Context, string) (storage.ImagePage, error)
	RequestRemoval(context.Context, string, int64, string) error
}

// storageAPI is owner-only: the inventory of the whole Engine is not given
// to service tokens, and mutations use the browser origin protection. A
// device reads the measurement and asks for a new one.
type storageAPI struct {
	service StorageService
	auth    authAPI
}

func (api storageAPI) register(mux routes) {
	owner := outputStorageAPI{auth: api.auth}
	mux.HandleFunc("GET /v1/settings/storage", ownerOrMobile(owner.authorize(api.view), api.view))
	mux.HandleFunc("PUT /v1/settings/storage", api.auth.mutation(owner.authorize(api.updateSettings)))
	mux.HandleFunc("POST /v1/settings/storage/refresh", ownerOrMobile(api.auth.mutation(owner.authorize(api.refresh)), api.refresh))
	mux.HandleFunc("GET /v1/settings/storage/images", owner.authorize(api.images))
	mux.HandleFunc("POST /v1/settings/storage/images/removals", api.auth.mutation(owner.authorize(api.requestRemoval)))
}

func (api storageAPI) view(w http.ResponseWriter, r *http.Request, _ string) {
	view, err := api.service.View(r.Context())
	api.respond(w, r, http.StatusOK, storageView(r, view), err)
}

func (api storageAPI) refresh(w http.ResponseWriter, r *http.Request, _ string) {
	if writeDeviceRefusal(w, api.auth.deviceMayWrite(r)(r.Context())) {
		return
	}
	view, err := api.service.Refresh(r.Context())
	api.respond(w, r, http.StatusAccepted, storageView(r, view), err)
}

// storageView leaves out for a device what names the server's own things.
func storageView(r *http.Request, view storage.View) any {
	if _, call := mobileCaller(r); call == mobileCallVerified {
		return mobileview.FromStorage(view)
	}
	return view
}

func (api storageAPI) updateSettings(w http.ResponseWriter, r *http.Request, _ string) {
	var input struct {
		Revision   int64     `json:"expected_revision"`
		Companions *[]string `json:"companion_projects"`
	}
	if !decodeJSON(w, r, &input) {
		return
	}
	if input.Companions == nil {
		api.respond(w, r, 0, nil, storage.ErrSettingsInvalid)
		return
	}
	settings, err := api.service.UpdateSettings(r.Context(), input.Revision, *input.Companions)
	api.respond(w, r, http.StatusOK, map[string]any{"settings": settings}, err)
}

func (api storageAPI) images(w http.ResponseWriter, r *http.Request, _ string) {
	page, err := api.service.Images(r.Context(), r.URL.Query().Get("cursor"))
	api.respond(w, r, http.StatusOK, page, err)
}

func (api storageAPI) requestRemoval(w http.ResponseWriter, r *http.Request, _ string) {
	var input struct {
		BuildKey   string `json:"build_key"`
		Generation int64  `json:"generation"`
		ImageID    string `json:"image_id"`
	}
	if !decodeJSON(w, r, &input) {
		return
	}
	err := api.service.RequestRemoval(r.Context(), input.BuildKey, input.Generation, input.ImageID)
	api.respond(w, r, http.StatusAccepted, map[string]any{"build_key": input.BuildKey, "generation": input.Generation, "state": "requested"}, err)
}

func (api storageAPI) respond(w http.ResponseWriter, r *http.Request, status int, value any, err error) {
	switch {
	case errors.Is(err, storage.ErrSelectionStale):
		writeAPIError(w, http.StatusConflict, "selection_stale", "The selected image is no longer the ready generation; reload the list")
	case errors.Is(err, storage.ErrSettingsConflict):
		writeAPIError(w, http.StatusConflict, "revision_conflict", "Storage settings changed; reload before saving")
	case errors.Is(err, storage.ErrRemovalInvalid):
		writeAPIError(w, http.StatusBadRequest, "invalid_removal_request", "A removal names one build key, generation and sha256 image ID")
	case errors.Is(err, storage.ErrSettingsInvalid):
		writeAPIError(w, http.StatusBadRequest, "invalid_storage_settings", "Companion projects must be Docker Compose project names")
	case err != nil:
		logRequestError(r, "storage", err)
		writeAPIError(w, http.StatusServiceUnavailable, "storage_unavailable", "Storage information is unavailable")
	default:
		writeJSON(w, status, value)
	}
}
