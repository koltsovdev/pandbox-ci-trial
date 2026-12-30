package httpapi

import (
	"net/http"

	"github.com/koltsovdev/pandbox/internal/mobileview"
	"github.com/koltsovdev/pandbox/internal/session"
)

// sessionForCaller is the session a response carries: the mobile view for
// a verified mobile request, the record as before for everyone else.
func sessionForCaller(r *http.Request, record session.Record) any {
	if _, call := mobileCaller(r); call == mobileCallVerified {
		return mobileview.FromSession(record, true)
	}
	return record
}

func sessionsForCaller(r *http.Request, records []session.Record) any {
	if _, call := mobileCaller(r); call != mobileCallVerified {
		return records
	}
	views := make([]mobileview.Session, 0, len(records))
	for _, record := range records {
		views = append(views, mobileview.FromSession(record, false))
	}
	return views
}
