package httpapi

import (
	"bytes"
	"errors"
	"io"
	"net/http"
	"path"
	"strconv"
	"strings"
	"time"

	"github.com/koltsovdev/pandbox/internal/integrationicons"
)

const (
	integrationIconsPath = "/v1/settings/integration-icons"
	ownerAvatarPath      = "/v1/settings/owner-avatar"
)

type integrationIconAPI struct {
	icons   *integrationicons.Library
	uploads chan struct{}
	// changed hears of every saved icon.
	changed func(owner string)
}

type integrationIconMetadata struct {
	Service string `json:"service"`
	Custom  bool   `json:"custom"`
	URL     string `json:"url"`
	Version string `json:"version"`
}

func (api integrationIconAPI) register(mux routes, auth authAPI) {
	browser := func(next sessionHandler) http.HandlerFunc {
		return auth.authorizeOwnerBrowser("Integration icons", next)
	}
	read := func(next sessionHandler) http.HandlerFunc {
		return auth.authorizeOwnerBrowserOrMobile("Integration icons", next)
	}
	mux.HandleFunc("GET "+integrationIconsPath, read(api.list))
	mux.HandleFunc("GET "+ownerAvatarPath, read(api.ownerAvatar))
	mux.HandleFunc("GET "+integrationIconsPath+"/{service}/image", read(api.privateImage))
	mux.HandleFunc("PUT "+integrationIconsPath+"/{service}", auth.mutation(browser(api.upload)))
	mux.HandleFunc("DELETE "+integrationIconsPath+"/{service}", auth.mutation(browser(api.reset)))
}

func (api integrationIconAPI) metadata(service, version string) integrationIconMetadata {
	info := integrationIconMetadata{Service: service, Custom: version != ""}
	url := integrationicons.AgentPath(service)
	if !info.Custom {
		version = api.icons.Default(service).Version
	}
	if url == "" && info.Custom {
		url = integrationIconsPath + "/" + service + "/image"
	}
	info.URL, info.Version = url, version
	if url != "" && version != "" {
		info.URL += "?v=" + version
	}
	return info
}

func (api integrationIconAPI) list(w http.ResponseWriter, r *http.Request, owner string) {
	versions, err := api.icons.Store.IntegrationIconVersions(r.Context(), owner)
	if err != nil {
		iconUnavailable(w, r, err)
		return
	}
	services := integrationicons.Services()
	slots := make([]integrationIconMetadata, 0, len(services))
	for _, service := range services {
		slots = append(slots, api.metadata(service, versions[service]))
	}
	w.Header().Set("Cache-Control", "private, no-store")
	writeJSON(w, http.StatusOK, slots)
}

func (api integrationIconAPI) ownerAvatar(w http.ResponseWriter, r *http.Request, owner string) {
	versions, err := api.icons.Store.IntegrationIconVersions(r.Context(), owner)
	if err != nil {
		iconUnavailable(w, r, err)
		return
	}
	w.Header().Set("Cache-Control", "private, no-store")
	writeJSON(w, http.StatusOK, api.metadata(integrationicons.OwnerAvatar, versions[integrationicons.OwnerAvatar]))
}

func (api integrationIconAPI) upload(w http.ResponseWriter, r *http.Request, owner string) {
	service := r.PathValue("service")
	if !integrationicons.ValidSlot(service) {
		apiNotFound(w, r)
		return
	}
	if r.ContentLength > integrationicons.MaxInput {
		writeIconInputError(w, integrationicons.ErrSize)
		return
	}
	select {
	case api.uploads <- struct{}{}:
		defer func() { <-api.uploads }()
	default:
		writeAPIError(w, http.StatusTooManyRequests, "icon_upload_busy", "Wait for another icon upload to finish")
		return
	}
	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, integrationicons.MaxInput))
	if err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			err = integrationicons.ErrSize
		} else {
			err = integrationicons.ErrImage
		}
		writeIconInputError(w, err)
		return
	}
	icon, err := integrationicons.Normalize(raw)
	if err != nil {
		writeIconInputError(w, err)
		return
	}
	if err := api.icons.Save(r.Context(), owner, service, icon); err != nil {
		iconUnavailable(w, r, err)
		return
	}
	api.notify(owner)
	writeJSON(w, http.StatusOK, api.metadata(service, icon.Version))
}

func (api integrationIconAPI) notify(owner string) {
	if api.changed != nil {
		api.changed(owner)
	}
}

func writeIconInputError(w http.ResponseWriter, err error) {
	switch err {
	case integrationicons.ErrSize:
		writeAPIError(w, http.StatusRequestEntityTooLarge, "icon_too_large", err.Error())
	case integrationicons.ErrFormat:
		writeAPIError(w, http.StatusUnsupportedMediaType, "icon_format", err.Error())
	case integrationicons.ErrDimensions:
		writeAPIError(w, http.StatusBadRequest, "icon_dimensions", err.Error())
	default:
		writeAPIError(w, http.StatusBadRequest, "icon_invalid", integrationicons.ErrImage.Error())
	}
}

func (api integrationIconAPI) reset(w http.ResponseWriter, r *http.Request, owner string) {
	service := r.PathValue("service")
	if !integrationicons.ValidSlot(service) {
		apiNotFound(w, r)
		return
	}
	if err := api.icons.Reset(r.Context(), owner, service); err != nil {
		iconUnavailable(w, r, err)
		return
	}
	api.notify(owner)
	writeJSON(w, http.StatusOK, api.metadata(service, ""))
}

func (api integrationIconAPI) privateImage(w http.ResponseWriter, r *http.Request, owner string) {
	service := r.PathValue("service")
	if !integrationicons.ValidSlot(service) || integrationicons.AgentPath(service) != "" {
		apiNotFound(w, r)
		return
	}
	icon, err := api.icons.Store.LoadIntegrationIcon(r.Context(), owner, service)
	if err != nil {
		iconUnavailable(w, r, err)
		return
	}
	if len(icon.PNG) == 0 {
		apiNotFound(w, r)
		return
	}
	serveIcon(w, r, icon, "private, no-cache")
}

// Handle the reserved namespace before ServeMux canonicalizes escaped paths
// or redirects dot segments, and before the static web fallback can respond.
func (api integrationIconAPI) publicImages(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !agentIconNamespace(r.URL.Path) && !agentIconNamespace(path.Clean(r.URL.Path)) {
			next.ServeHTTP(w, r)
			return
		}
		if (r.Method != http.MethodGet && r.Method != http.MethodHead) || r.URL.EscapedPath() != r.URL.Path {
			http.NotFound(w, r)
			return
		}
		switch r.URL.Path {
		case integrationicons.AgentPath("claude"):
			api.publicImage(w, r, "claude")
		case integrationicons.AgentPath("codex"):
			api.publicImage(w, r, "codex")
		default:
			http.NotFound(w, r)
		}
	})
}

func agentIconNamespace(value string) bool {
	value = strings.TrimLeft(value, "/")
	return value == "agent-icons" || strings.HasPrefix(value, "agent-icons/")
}

func (api integrationIconAPI) publicImage(w http.ResponseWriter, r *http.Request, service string) {
	icon, confirmed := api.icons.AgentImage(service)
	if len(icon.PNG) == 0 {
		w.Header().Set("Cache-Control", "no-store")
		http.NotFound(w, r)
		return
	}
	cache := "public, no-cache"
	switch version := r.URL.Query().Get("v"); {
	case !confirmed || (version != "" && version != icon.Version):
		cache = "no-store"
	case version != "":
		cache = "public, max-age=300, must-revalidate"
	}
	serveIcon(w, r, icon, cache)
}

func serveIcon(w http.ResponseWriter, r *http.Request, icon integrationicons.Image, cache string) {
	w.Header().Set("Content-Type", "image/png")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Cache-Control", cache)
	w.Header().Set("ETag", `"`+icon.Version+`"`)
	if cache == "no-store" {
		w.Header().Set("Content-Length", strconv.Itoa(len(icon.PNG)))
		if r.Method != http.MethodHead {
			_, _ = w.Write(icon.PNG)
		}
		return
	}
	http.ServeContent(w, r, "icon.png", time.Time{}, bytes.NewReader(icon.PNG))
}

func iconUnavailable(w http.ResponseWriter, r *http.Request, err error) {
	logRequestError(r, "integration icons", err)
	writeAPIError(w, http.StatusServiceUnavailable, "integration_icons_unavailable", "Integration icons are unavailable")
}
