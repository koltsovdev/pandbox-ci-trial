package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"time"

	"github.com/koltsovdev/pandbox/internal/mobileview"
	"github.com/koltsovdev/pandbox/internal/resources"
	"github.com/koltsovdev/pandbox/internal/session"
)

func (api resourceAPI) events(w http.ResponseWriter, r *http.Request, owner string) {
	principal, call := mobileCaller(r)
	ctx, release := api.sessions.auth.openEventStream(w, r, principal, nil)
	if release == nil {
		return
	}
	defer release()
	wake := make(chan struct{}, 1)
	api.feed.watch(wake, true)
	defer api.feed.watch(wake, false)

	id := r.PathValue("id")
	mobile := call == mobileCallVerified
	var write func(string) error
	quiet := api.sessions.auth.newQuietStream(r, mobile, func(frame string) error { return write(frame) })
	defer quiet.stop()
	for {
		view, err := api.sandboxResources(ctx, owner, id)
		if errors.Is(err, session.ErrNotFound) {
			if write == nil {
				writeAPIError(w, http.StatusNotFound, "not_found", "Session not found")
			} else {
				_ = write("event: end\ndata: {}\n\n")
			}
			return
		}
		if write == nil {
			write = eventWriter(ctx, w, mobile)
			w.Header().Set("Cache-Control", "no-store")
		}
		var data []byte
		if err == nil {
			data, err = json.Marshal(view)
		}
		if err != nil {
			if ctx.Err() == nil {
				logRequestError(r, "read sandbox resources", err)
				_ = write(sourceUnavailableEvent)
			}
			return
		}
		if write("event: resources\ndata: "+string(data)+"\n\n") != nil {
			return
		}
		if _, ok := awaitSignal(ctx, quiet, wake); !ok {
			return
		}
	}
}

func (api resourceAPI) sandboxResources(ctx context.Context, owner, id string) (mobileview.SandboxResources, error) {
	ctx, cancel := context.WithTimeout(ctx, statisticsReadBudget)
	defer cancel()
	// Statistics falls back to global readings for an unknown sandbox.
	record, err := api.sessions.service.Get(ctx, owner, id)
	if err != nil {
		return mobileview.SandboxResources{}, err
	}
	if record.ID != id || record.Status == session.StateDeleted || record.Status == session.StateDeleting {
		return mobileview.SandboxResources{}, session.ErrNotFound
	}
	stats, err := api.feed.source.Statistics(ctx, owner, id, resources.Range{Duration: time.Hour})
	if err != nil {
		return mobileview.SandboxResources{}, err
	}
	return mobileview.FromStatistics(record, stats), nil
}
