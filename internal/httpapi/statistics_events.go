package httpapi

import (
	"net/http"
)

const sourceUnavailableEvent = "event: error\ndata: {\"code\":\"source_unavailable\",\"retryable\":true}\n\n"

// readings streams the live numbers of the Resources page, without graphs.
func (api resourceAPI) readings(w http.ResponseWriter, r *http.Request, _ string) {
	principal, call := mobileCaller(r)
	ctx, release := api.sessions.auth.openEventStream(w, r, principal, nil)
	if release == nil {
		return
	}
	defer release()
	frames, leave := api.latest.watch()
	defer leave()
	mobile := call == mobileCallVerified
	write := eventWriter(ctx, w, mobile)
	w.Header().Set("Cache-Control", "no-store")
	quiet := api.sessions.auth.newQuietStream(r, mobile, write)
	defer quiet.stop()
	for {
		frame, ok := awaitSignal(ctx, quiet, frames)
		if !ok {
			return
		}
		if frame.failed {
			_ = write(sourceUnavailableEvent)
			return
		}
		if write("event: readings\ndata: "+string(frame.data)+"\n\n") != nil {
			return
		}
	}
}
