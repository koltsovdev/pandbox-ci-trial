package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	appRuntime "github.com/koltsovdev/pandbox/internal/runtime"
	"github.com/koltsovdev/pandbox/internal/session"
)

// deleteCall is what a fake deletion saw and answers.
type deleteCall struct {
	checkID        string
	ctxErr         error
	deadline       time.Time
	hasDeadline    bool
	force          bool
	cancelCreation bool
	report         session.CloseReport
	operationID    string
	err            error
}

// mobileSessionHandler serves the session API over the secret session
// repository behind the gate, with the given deletion.
func mobileSessionHandler(t *testing.T, f *mobileHTTPFixture, call *deleteCall, uploads *deviceSlots) http.Handler {
	return mobileSessionHandlerOver(t, f, secretSessions{}, call, uploads)
}

func mobileSessionHandlerOver(t *testing.T, f *mobileHTTPFixture, repository session.Repository, call *deleteCall, uploads *deviceSlots) http.Handler {
	t.Helper()
	sessions, err := session.NewService(repository, &acceptingFiles{}, unusedProvisioner{}, unavailableVersionResolver{})
	if err != nil {
		t.Fatal(err)
	}
	if guard, ok := repository.(session.DeletionGuard); ok {
		sessions.SetDeletionGuard(guard)
	}
	mux := http.NewServeMux()
	sessionAPI{service: sessions, auth: f.authAPI(), mobileUploads: uploads,
		deleteOperation: func(ctx context.Context, _, _ string, opts session.DeleteOptions) (session.CloseReport, string, error) {
			call.checkID = opts.CheckID
			call.ctxErr, call.force, call.cancelCreation = ctx.Err(), opts.Force, opts.CancelCreation
			call.deadline, call.hasDeadline = ctx.Deadline()
			return call.report, call.operationID, call.err
		}}.register(mux)
	return mobileGate{service: f.service, mux: mux, available: true, next: mux}
}

// deletingSessions holds the secret session once its deletion was
// accepted.
type deletingSessions struct{ secretSessions }

func (r deletingSessions) SessionByID(ctx context.Context, id string) (session.Record, error) {
	record, err := r.secretSessions.SessionByID(ctx, id)
	record.Status = session.StateDeleting
	return record, err
}

// acceptingFiles is a runtime that only takes uploaded files.
type acceptingFiles struct{ unusedSandboxRuntime }

func (*acceptingFiles) Run(context.Context, appRuntime.RunRequest) (appRuntime.RunResult, error) {
	return appRuntime.RunResult{}, nil
}

type checkedSessions struct{ secretSessions }

func (checkedSessions) LatestWorkspaceActivity(context.Context, string, string) (session.WorkspaceActivity, error) {
	return session.WorkspaceActivity{}, nil
}

func TestCheckedDeletionMobileCloseReport(t *testing.T) {
	f := newMobileHTTPFixture(t, true, nil)
	handler := mobileSessionHandlerOver(t, f, checkedSessions{}, &deleteCall{}, newDeviceSlots(mobileUploadsPerDevice))
	const path = "/v1/sessions/s1/close-check"
	w := serveWith(handler, withBearer(httptest.NewRequest(http.MethodGet, path, nil), f.signIn()))
	var body struct {
		Report map[string]json.RawMessage `json:"close_check"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil || w.Code != 200 || len(body.Report["check_id"]) <= 2 || string(body.Report["agent_working"]) != "false" || string(body.Report["decision_pending"]) != "false" {
		t.Fatalf("device = %d %s", w.Code, w.Body.String())
	}
	browser := serveWith(handler, withBrowser(httptest.NewRequest(http.MethodGet, path, nil), f.browser, false))
	if browser.Code != 200 || strings.Contains(browser.Body.String(), "check_id") {
		t.Fatalf("browser = %d %s", browser.Code, browser.Body.String())
	}
}

func (*acceptingFiles) PutFile(context.Context, appRuntime.Sandbox, string, []byte, int64) error {
	return nil
}

func serveWith(handler http.Handler, r *http.Request) *httptest.ResponseRecorder {
	result := httptest.NewRecorder()
	handler.ServeHTTP(result, r)
	return result
}

// A device's accepted deletion answers 202 with the mobile view of the
// session and the operation the command was admitted into; the browser's
// answer is the record as before. The deletion runs in the request's
// context, as the web's, bounded by the token's expiry.
func TestMobileDeleteAnswersTheMobileViewAndItsOperation(t *testing.T) {
	f := newMobileHTTPFixture(t, true, nil)
	token := f.signIn()
	call := &deleteCall{operationID: "delete-op-1", err: session.ErrOperationPending}
	handler := mobileSessionHandler(t, f, call, newDeviceSlots(mobileUploadsPerDevice))
	device := serveWith(handler, withBearer(httptest.NewRequest(http.MethodDelete, "/v1/sessions/s1?force=true", nil), token))
	if device.Code != http.StatusAccepted || device.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("device = %d %s", device.Code, device.Body.String())
	}
	var body struct {
		Session             map[string]json.RawMessage `json:"session"`
		DeletionOperationID string                     `json:"deletion_operation_id"`
	}
	if err := json.Unmarshal(device.Body.Bytes(), &body); err != nil || body.DeletionOperationID != "delete-op-1" || string(body.Session["id"]) != `"s1"` {
		t.Fatalf("device body = %s", device.Body.String())
	}
	if strings.Contains(device.Body.String(), mobileSecret) || strings.Contains(device.Body.String(), "initial_terminal") {
		t.Fatalf("device body carries the record: %s", device.Body.String())
	}
	if call.ctxErr != nil || !call.force {
		t.Fatalf("the deletion saw ctx %v, force %v", call.ctxErr, call.force)
	}
	f.store.mu.Lock()
	expires := f.store.devices[deviceID(token)].ExpiresAt
	f.store.mu.Unlock()
	if !call.hasDeadline || !call.deadline.Equal(expires) {
		t.Fatalf("the deletion's deadline = %v %v, want the gate's, the token's expiry %v", call.deadline, call.hasDeadline, expires)
	}
	browser := serveWith(handler, withBrowser(httptest.NewRequest(http.MethodDelete, "/v1/sessions/s1", nil), f.browser, false))
	if browser.Code != http.StatusAccepted || !strings.Contains(browser.Body.String(), "initial_terminal") || strings.Contains(browser.Body.String(), "deletion_operation_id") {
		t.Fatalf("browser answer changed: %d %s", browser.Code, browser.Body.String())
	}
	// A device gone before admission admits nothing: the deletion sees its
	// request canceled, not a context detached from it.
	gone, cancel := context.WithCancel(context.Background())
	cancel()
	serveWith(handler, withBearer(httptest.NewRequest(http.MethodDelete, "/v1/sessions/s1", nil).WithContext(gone), token))
	if call.ctxErr == nil {
		t.Fatal("the deletion of a canceled request saw a live context")
	}
}

// unreadableSessions fails every read of a session.
type unreadableSessions struct{ secretSessions }

func (unreadableSessions) SessionByID(context.Context, string) (session.Record, error) {
	return session.Record{}, errors.New("store unavailable")
}

// A device's 202 always names the admitted deletion, even when the session
// cannot be read back or observing the deletion failed after admission;
// without an id nothing proves the request was applied, and the answer is
// 503. The browser's answers are as before.
func TestMobileDeleteAlwaysNamesAnAdmittedOperation(t *testing.T) {
	f := newMobileHTTPFixture(t, true, nil)
	token := f.signIn()
	for _, tc := range []struct {
		name       string
		repository session.Repository
		call       deleteCall
		device     int
		session    bool
		browser    int
	}{
		{"admitted, read failed", unreadableSessions{}, deleteCall{operationID: "delete-op-3", err: session.ErrOperationPending}, http.StatusAccepted, false, http.StatusServiceUnavailable},
		{"admitted, observation failed", secretSessions{}, deleteCall{operationID: "delete-op-4", err: errors.New("wait failed")}, http.StatusAccepted, true, http.StatusServiceUnavailable},
		{"force not confirmed", secretSessions{}, deleteCall{err: session.ErrOperationPending}, http.StatusServiceUnavailable, false, http.StatusAccepted},
		{"admitted, gone when observed", secretSessions{}, deleteCall{operationID: "delete-op-5", err: session.ErrNotFound}, http.StatusAccepted, true, http.StatusNotFound},
		{"admitted, then busy", secretSessions{}, deleteCall{operationID: "delete-op-6", err: session.ErrSessionBusy}, http.StatusAccepted, true, http.StatusConflict},
	} {
		handler := mobileSessionHandlerOver(t, f, tc.repository, &tc.call, newDeviceSlots(mobileUploadsPerDevice))
		device := serveWith(handler, withBearer(httptest.NewRequest(http.MethodDelete, "/v1/sessions/s1?force=true", nil), token))
		var body struct {
			Session             json.RawMessage `json:"session"`
			DeletionOperationID string          `json:"deletion_operation_id"`
			Error               struct{ Code string }
		}
		if err := json.Unmarshal(device.Body.Bytes(), &body); err != nil || device.Code != tc.device {
			t.Fatalf("%s: device = %d %s", tc.name, device.Code, device.Body.String())
		}
		switch {
		case tc.device == http.StatusAccepted && (body.DeletionOperationID != tc.call.operationID || (body.Session != nil) != tc.session):
			t.Fatalf("%s: device body = %s", tc.name, device.Body.String())
		case tc.device == http.StatusServiceUnavailable && (body.Error.Code != "deletion_unavailable" || body.DeletionOperationID != "" || device.Header().Get("Retry-After") != "1"):
			t.Fatalf("%s: device body = %s, Retry-After %q", tc.name, device.Body.String(), device.Header().Get("Retry-After"))
		}
		if browser := serveWith(handler, withBrowser(httptest.NewRequest(http.MethodDelete, "/v1/sessions/s1?force=true", nil), f.browser, true)); browser.Code != tc.browser ||
			strings.Contains(browser.Body.String(), "deletion_operation_id") {
			t.Fatalf("%s: browser answer changed: %d %s", tc.name, browser.Code, browser.Body.String())
		}
	}
}

// A refused deletion of a session with unsaved work answers a device with
// the bounded mobile close report; the browser keeps the server's report.
func TestMobileDeleteRefusalCarriesTheBoundedReport(t *testing.T) {
	f := newMobileHTTPFixture(t, true, nil)
	token := f.signIn()
	names := make([]string, 20_000)
	for index := range names {
		names[index] = "untracked/file-" + strings.Repeat("x", 8)
	}
	call := &deleteCall{report: session.CloseReport{UntrackedFiles: names, AheadBy: 2, ReasonCode: "workspace_not_clean"}, operationID: "delete-op-2", err: session.ErrUnsafeClose}
	handler := mobileSessionHandler(t, f, call, newDeviceSlots(mobileUploadsPerDevice))
	device := serveWith(handler, withBearer(httptest.NewRequest(http.MethodDelete, "/v1/sessions/s1", nil), token))
	var body struct {
		Error               struct{ Code string }      `json:"error"`
		CloseCheck          map[string]json.RawMessage `json:"close_check"`
		ReportTruncated     bool                       `json:"report_truncated"`
		DeletionOperationID string                     `json:"deletion_operation_id"`
	}
	if err := json.Unmarshal(device.Body.Bytes(), &body); err != nil || device.Code != http.StatusConflict || body.Error.Code != "unsaved_work" ||
		!strings.Contains(device.Body.String(), `"reason_code":"workspace_not_clean"`) || !body.ReportTruncated || body.DeletionOperationID != "delete-op-2" || string(body.CloseCheck["ahead_by"]) != "2" || string(body.CloseCheck["clean"]) != "false" {
		t.Fatalf("device = %d %.300s", device.Code, device.Body.String())
	}
	if len(device.Body.Bytes()) > 70<<10 {
		t.Fatalf("the device's report is %d bytes", len(device.Body.Bytes()))
	}
	call.report.ReasonCode = mobileSecret
	refused := serveWith(handler, withBearer(httptest.NewRequest(http.MethodDelete, "/v1/sessions/s1", nil), token))
	if refused.Code != http.StatusConflict || strings.Contains(refused.Body.String(), mobileSecret) || !strings.Contains(refused.Body.String(), `"reason_code":"unknown"`) {
		t.Fatal("unexpected deletion reason was not redacted")
	}
	browser := serveWith(handler, withBrowser(httptest.NewRequest(http.MethodDelete, "/v1/sessions/s1", nil), f.browser, false))
	if browser.Code != http.StatusConflict || strings.Contains(browser.Body.String(), "report_truncated") || len(browser.Body.Bytes()) < 200<<10 {
		t.Fatalf("browser answer changed: %d, %d bytes", browser.Code, len(browser.Body.Bytes()))
	}
}

// readCounter records whether its body was read.
type readCounter struct{ reads atomic.Int32 }

func (c *readCounter) Read([]byte) (int, error) {
	c.reads.Add(1)
	return 0, io.EOF
}

// A device's uploads in progress are bounded before the body is read;
// another device and the browser are not bound by them.
func TestMobileUploadsAreBoundedBeforeTheBodyIsRead(t *testing.T) {
	f := newMobileHTTPFixture(t, true, nil)
	token, other := f.signIn(), f.signIn()
	uploads := newDeviceSlots(1)
	release, ok := uploads.acquire(deviceID(token))
	if !ok {
		t.Fatal("the first slot was refused")
	}
	handler := mobileSessionHandler(t, f, &deleteCall{}, uploads)
	upload := func(credential func(*http.Request) *http.Request) (*httptest.ResponseRecorder, *readCounter) {
		body := &readCounter{}
		r := credential(httptest.NewRequest(http.MethodPut, "/v1/sessions/s1/files/a.png", body))
		r.Header.Set("Content-Type", "application/octet-stream")
		return serveWith(handler, r), body
	}
	refused, body := upload(func(r *http.Request) *http.Request { return withBearer(r, token) })
	wantError(t, refused, http.StatusTooManyRequests, "too_many_uploads")
	if body.reads.Load() != 0 || refused.Header().Get("Retry-After") == "" {
		t.Fatalf("a refused upload read its body %d times; Retry-After %q", body.reads.Load(), refused.Header().Get("Retry-After"))
	}
	// A device is told the stored file's name, the browser its path.
	for name, tc := range map[string]struct {
		credential func(*http.Request) *http.Request
		answer     string
	}{
		"another device": {func(r *http.Request) *http.Request { return withBearer(r, other) }, `{"file":"a.png"}`},
		"browser":        {func(r *http.Request) *http.Request { return withBrowser(r, f.browser, true) }, `{"path":"/workspace/attachments/a.png"}`},
	} {
		if result, body := upload(tc.credential); result.Code != http.StatusCreated || body.reads.Load() == 0 || strings.TrimSpace(result.Body.String()) != tc.answer {
			t.Fatalf("%s: %d %s, body read %d times", name, result.Code, result.Body.String(), body.reads.Load())
		}
	}
	release()
	if result, body := upload(func(r *http.Request) *http.Request { return withBearer(r, token) }); result.Code != http.StatusCreated || body.reads.Load() == 0 {
		t.Fatalf("a freed slot: %d, body read %d times", result.Code, body.reads.Load())
	}
}

// A device's session commands answer as the examples in testdata.
func TestMobileSessionMutationExamplesMatchTheContract(t *testing.T) {
	f := newMobileHTTPFixture(t, true, nil)
	token := f.signIn()
	full := newDeviceSlots(0)
	for name, call := range map[string]*deleteCall{
		"session_delete_accepted.json": {operationID: "delete-op-1", err: session.ErrOperationPending},
		"session_delete_unsaved_work.json": {operationID: "delete-op-2", err: session.ErrUnsafeClose,
			report: session.CloseReport{UntrackedFiles: []string{"notes.md"}, ModifiedFiles: []string{"main.go"}, AheadBy: 1, ReasonCode: "workspace_not_clean"}},
	} {
		handler := mobileSessionHandlerOver(t, f, deletingSessions{}, call, full)
		goldenMobileError(t, name, serveWith(handler, withBearer(httptest.NewRequest(http.MethodDelete, "/v1/sessions/s1", nil), token)))
	}
	upload := func() *http.Request {
		r := withBearer(httptest.NewRequest(http.MethodPut, "/v1/sessions/s1/files/%20a.png", strings.NewReader("png")), token)
		r.Header.Set("Content-Type", "application/octet-stream")
		return r
	}
	goldenMobileError(t, "error_too_many_uploads.json", serveWith(mobileSessionHandler(t, f, &deleteCall{}, full), upload()))
	goldenMobileError(t, "session_file_uploaded.json", serveWith(mobileSessionHandler(t, f, &deleteCall{}, newDeviceSlots(mobileUploadsPerDevice)), upload()))
}

// The write Origin check lets a device through only on the gate's proof in
// the request context: the same bearer without the gate, or a browser
// without its Origin, is refused.
func TestMobileWriteOriginIsTheGatesProof(t *testing.T) {
	f := newMobileHTTPFixture(t, true, nil)
	token := f.signIn()
	api := sessionAPI{auth: f.authAPI()}
	mux := http.NewServeMux()
	mux.HandleFunc("DELETE /v1/sessions/{id}", func(w http.ResponseWriter, r *http.Request) {
		if api.writeOriginAllowed(w, r) {
			w.WriteHeader(http.StatusNoContent)
		}
	})
	gated := mobileGate{service: f.service, mux: mux, available: true, next: mux}
	request := func() *http.Request { return httptest.NewRequest(http.MethodDelete, "/v1/sessions/s1", nil) }
	if result := serveWith(gated, withBearer(request(), token)); result.Code != http.StatusNoContent {
		t.Fatalf("device through the gate = %d %s", result.Code, result.Body.String())
	}
	wantError(t, serveWith(mux, withBearer(request(), token)), http.StatusForbidden, "origin_forbidden")
	wantError(t, serveWith(gated, withBrowser(request(), f.browser, false)), http.StatusForbidden, "origin_forbidden")
	if result := serveWith(gated, withBrowser(request(), f.browser, true)); result.Code != http.StatusNoContent {
		t.Fatalf("browser with its Origin = %d %s", result.Code, result.Body.String())
	}
}

func TestCancelCreationRefusesAReadySandbox(t *testing.T) {
	f := newMobileHTTPFixture(t, true, nil)
	call := &deleteCall{err: session.ErrCreationAlreadyReady}
	handler := mobileSessionHandler(t, f, call, nil)
	req := httptest.NewRequest(http.MethodDelete, "/v1/sessions/s1?cancel_creation=true", nil)
	response := serveWith(handler, withBrowser(req, f.browser, false))
	if !call.cancelCreation || call.force || response.Code != http.StatusConflict || !strings.Contains(response.Body.String(), "sandbox_already_ready") {
		t.Fatalf("cancel = %+v, %d %s", call, response.Code, response.Body.String())
	}
}

func TestCheckedDeletionBeforeAdmission(t *testing.T) {
	f := newMobileHTTPFixture(t, true, nil)
	token := f.signIn()
	for _, tc := range []struct {
		query  string
		err    error
		status int
		code   string
	}{
		{"check_id=", nil, 400, "invalid_request"},
		{"check_id=token&force=true", nil, 400, "invalid_request"},
		{"check_id=token&cancel_creation=true", nil, 400, "invalid_request"},
		{"check_id=token", session.ErrAgentWorking, 409, "agent_working"},
		{"check_id=token", session.ErrDecisionPending, 409, "decision_pending"},
		{"check_id=token", context.DeadlineExceeded, 503, "deletion_unavailable"},
	} {
		call := &deleteCall{err: tc.err}
		handler := mobileSessionHandler(t, f, call, newDeviceSlots(mobileUploadsPerDevice))
		w := serveWith(handler, withBearer(httptest.NewRequest(http.MethodDelete, "/v1/sessions/s1?"+tc.query, nil), token))
		if w.Code != tc.status || !strings.Contains(w.Body.String(), `"code":"`+tc.code+`"`) || strings.Contains(w.Body.String(), "deletion_operation_id") || (tc.status != 400 && call.checkID != "token") || (tc.status == 400 && call.hasDeadline) {
			t.Fatalf("%s: %d %s, check %q", tc.query, w.Code, w.Body.String(), call.checkID)
		}
	}
}

type recoveringSessions struct {
	checkedSessions
	session.DeletionGuard
}

func (recoveringSessions) DeletionActivity(context.Context, string, string) (session.DeletionActivity, error) {
	return session.DeletionActivity{}, context.DeadlineExceeded
}

func TestMobileCloseCheckDuringConversationRecovery(t *testing.T) {
	f := newMobileHTTPFixture(t, true, nil)
	handler := mobileSessionHandlerOver(t, f, recoveringSessions{}, &deleteCall{}, newDeviceSlots(mobileUploadsPerDevice))
	w := serveWith(handler, withBearer(httptest.NewRequest(http.MethodGet, "/v1/sessions/s1/close-check", nil), f.signIn()))
	if w.Code != http.StatusServiceUnavailable || w.Header().Get("Retry-After") != "5" || !strings.Contains(w.Body.String(), "close_check_unavailable") {
		t.Fatalf("response = %d %v %s", w.Code, w.Header(), w.Body.String())
	}
}
