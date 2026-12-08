package httpapi

import (
	"log/slog"
	"net/http"
	"strconv"

	"github.com/koltsovdev/pandbox/internal/diagnostics"
	"github.com/koltsovdev/pandbox/internal/tools"
)

// Debug reads carry projection decisions, never queries or provider contents.
func (api toolAPI) observeCatalogRead(r *http.Request, result tools.ComponentVersionResult) {
	logger := catalogRequestLogger(r)
	if logger == nil || !logger.Enabled(r.Context(), slog.LevelDebug) || api.readLog == nil {
		return
	}
	kind, id := diagnostics.ID(r.PathValue("kind")), diagnostics.ID(r.PathValue("id"))
	signature := result.Refresh.Phase + ":" + strconv.FormatInt(result.Refresh.Generation, 10) + ":" + strconv.FormatInt(result.Revision, 10) + ":" + strconv.FormatBool(result.Fresh)
	allowed, suppressed, _ := api.readLog.Allow(kind+":"+id, signature)
	if !allowed {
		return
	}
	logger.Debug("Component catalog projection read", "event", "catalog_projection_read", "component_kind", kind, "component_id", id, "generation", result.Refresh.Generation, "snapshot_revision", result.Revision, "phase", result.Refresh.Phase, "fresh", result.Fresh, "saved_release_count", result.SavedReleaseCount, "suppressed_count", suppressed)
}
