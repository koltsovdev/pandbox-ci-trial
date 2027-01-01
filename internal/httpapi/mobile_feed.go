package httpapi

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/koltsovdev/pandbox/internal/auth"
	"github.com/koltsovdev/pandbox/internal/conversation"
	"github.com/koltsovdev/pandbox/internal/diagnostics"
	"github.com/koltsovdev/pandbox/internal/mobilefeed"
	"github.com/koltsovdev/pandbox/internal/mobileview"
)

const (
	mobileFeedPage    = "GET /v1/conversations/{id}/feed"
	mobileFeedChanges = mobileFeedPage + "/changes"
	mobileFeedTool    = mobileFeedPage + "/tools/{origin_seq}"
)

// All three routes share these slots. Never queue a read behind a large
// tool response, and release the slot only after writing the response.
const (
	mobileFeedPerDevice               = 2
	mobileFeedTotal                   = 4
	mobileFeedWriteTimeout            = 30 * time.Second
	mobileFeedWriteBlock              = 16 << 10
	mobileFeedBusyRetrySeconds        = 2
	mobileFeedUnavailableRetrySeconds = 30
)

// The JSON encoder can hand us the whole 4 MiB response in one Write.
// Renew the deadline after each successful block so a slow reader can
// make progress without leaving a stalled connection holding a read slot.
type mobileFeedWriter struct{ http.ResponseWriter }

func (w mobileFeedWriter) Write(p []byte) (int, error) {
	controller := http.NewResponseController(w.ResponseWriter)
	written := 0
	for len(p) > 0 {
		err := controller.SetWriteDeadline(time.Now().Add(mobileFeedWriteTimeout))
		if errors.Is(err, http.ErrNotSupported) {
			n, err := w.ResponseWriter.Write(p)
			return written + n, err
		}
		if err != nil {
			return written, err
		}
		size := min(len(p), mobileFeedWriteBlock)
		n, err := w.ResponseWriter.Write(p[:size])
		written += n
		if err != nil {
			return written, err
		}
		if n != size {
			return written, io.ErrShortWrite
		}
		p = p[n:]
	}
	return written, nil
}

func mobileFeedFailure(err error) string {
	switch {
	case errors.Is(err, mobilefeed.ErrIndexesPending):
		return "indexes_pending"
	case errors.Is(err, context.DeadlineExceeded):
		return "timeout"
	case errors.Is(err, mobilefeed.ErrBudget):
		return "read_budget"
	default:
		return "storage"
	}
}

type mobileFeedSlots struct {
	mu      sync.Mutex
	active  int
	devices map[string]int
}

func (s *mobileFeedSlots) acquire(id string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.active >= mobileFeedTotal || s.devices[id] >= mobileFeedPerDevice {
		return false
	}
	s.devices[id]++
	s.active++
	return true
}

func (s *mobileFeedSlots) release(id string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.active--
	s.devices[id]--
	if s.devices[id] == 0 {
		delete(s.devices, id)
	}
}

func registerMobileFeed(mux routes, reader mobilefeed.Reader) {
	slots := mobileFeedSlots{devices: make(map[string]int)}
	failures := diagnostics.Window{QuietPeriod: time.Minute}
	logFailure := func(r *http.Request, reason string) {
		logger, _ := r.Context().Value(loggerContextKey{}).(*slog.Logger)
		if logger == nil || r.Context().Err() != nil {
			return
		}
		// Only fixed classes are safe to log. Journal errors can contain
		// message text, tool output and continuation cursors.
		if allowed, skipped, _ := failures.Allow(reason, reason); allowed {
			logger.WarnContext(r.Context(), "Mobile feed unavailable", "event", "mobile_feed_unavailable", "reason_code", reason, "suppressed", skipped)
		}
	}
	get := func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		principal, call := mobileCaller(r)
		switch call {
		case mobileCallInconsistent:
			refuseInconsistentMobile(w, r)
			return
		case notMobileCall:
			writeMobileUnauthorized(w, auth.MobileInvalid)
			return
		}
		q, ok := parseMobileFeed(r)
		if !ok {
			writeAPIError(w, http.StatusBadRequest, "invalid_request", "Invalid feed request")
			return
		}
		if !slots.acquire(principal.Device.ID) {
			logFailure(r, "read_limit")
			w.Header().Set("Retry-After", strconv.Itoa(mobileFeedBusyRetrySeconds))
			writeAPIError(w, http.StatusServiceUnavailable, "feed_unavailable", "The conversation feed is busy.")
			return
		}
		defer slots.release(principal.Device.ID)
		result, err := reader.Read(r.Context(), principal.Owner.ID, r.PathValue("id"), q)
		w = mobileFeedWriter{w}
		switch {
		case err == nil:
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(result)
		case errors.Is(err, mobilefeed.ErrCursor):
			writeAPIError(w, http.StatusBadRequest, "invalid_cursor", "Invalid feed cursor")
		case errors.Is(err, mobilefeed.ErrPosition):
			writeAPIError(w, http.StatusBadRequest, "invalid_request", "around_seq is not published")
		case errors.Is(err, conversation.ErrNotFound):
			writeAPIError(w, http.StatusNotFound, "not_found", "Not found")
		case errors.Is(err, mobilefeed.ErrStale):
			writeAPIError(w, http.StatusConflict, "tool_detail_stale", "The tool is still open or has changed. Reload its details after the feed updates.")
		default:
			logFailure(r, mobileFeedFailure(err))
			w.Header().Set("Retry-After", strconv.Itoa(mobileFeedUnavailableRetrySeconds))
			writeAPIError(w, http.StatusServiceUnavailable, "feed_unavailable", "The conversation feed is temporarily unavailable.")
		}
	}
	mux.HandleFunc(mobileFeedPage, get)
	mux.HandleFunc(mobileFeedChanges, get)
	mux.HandleFunc(mobileFeedTool, get)
}

func parseMobileFeed(r *http.Request) (mobilefeed.Query, bool) {
	var q mobilefeed.Query
	values, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil {
		return q, false
	}
	for _, args := range values {
		if len(args) != 1 || args[0] == "" {
			return q, false
		}
	}
	take := func(key string) string {
		value := values.Get(key)
		delete(values, key)
		return value
	}
	positive := func(s string) uint64 {
		n, err := strconv.ParseUint(s, 10, 63)
		if err != nil {
			return 0
		}
		return n
	}
	switch r.Pattern {
	case mobileFeedPage:
		if len(values) > 1 {
			return q, false
		}
		q.Before, q.After = take("before"), take("after")
		if s := take("around_question"); s != "" {
			q.AroundQuestion = int64(positive(s))
			if q.AroundQuestion == 0 {
				return q, false
			}
		}
		if s := take("around_seq"); s != "" {
			if q.AroundSeq = positive(s); q.AroundSeq == 0 {
				return q, false
			}
		}
	case mobileFeedChanges:
		q.Changes, q.After = true, take("after")
		if q.After == "" {
			return q, false
		}
		if open := take("open"); open != "" {
			if strings.Count(open, ",") >= mobileview.FeedOpenMax {
				return q, false
			}
			q.Open = strings.Split(open, ",")
			for _, id := range q.Open {
				if id == "" {
					return q, false
				}
			}
		}
	case mobileFeedTool:
		q.ToolOrigin = positive(r.PathValue("origin_seq"))
		q.Revision = positive(take("rev"))
		if q.ToolOrigin == 0 || q.Revision == 0 {
			return q, false
		}
		q.Cursor = take("cursor")
	default:
		return q, false
	}
	return q, len(values) == 0
}
