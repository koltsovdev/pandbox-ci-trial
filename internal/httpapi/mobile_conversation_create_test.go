package httpapi

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/koltsovdev/pandbox/internal/auth"
	"github.com/koltsovdev/pandbox/internal/conversation"
	"github.com/koltsovdev/pandbox/internal/environment"
	"github.com/koltsovdev/pandbox/internal/mobileview"
	appRuntime "github.com/koltsovdev/pandbox/internal/runtime"
	"github.com/koltsovdev/pandbox/internal/session"
	"github.com/koltsovdev/pandbox/internal/tools"
)

const (
	createPath = "/v1/conversations"
	// createAdoptable is the owner's free sandbox; any other is not the
	// owner's.
	createAdoptable = "session-free"
	createBody      = `{"profile_id":"profile-1a2b","profile_revision":3,"repository_id":"gitlab:1234","task_description":"Fix the tests",` +
		`"agent_full_access":true,"participants":[{"role":"primary","agent":{"kind":"claude","model":"claude-opus-5-5","effort":"high"}}]}`
	adoptBody = `{"session_id":"` + createAdoptable + `","participants":[{"role":"primary","agent":{"kind":"claude","model":"claude-opus-5-5","effort":"high"}}]}`
)

// keyedCreates answers creates as the conversation service does with keys
// (conversation/pair_test.go, adopt_test.go): the first request of a key
// creates once, a repeat with the same request answers the conversation it
// created, another request is an idempotency conflict; only the owner's
// free sandbox is adopted.
type keyedCreates struct {
	*pairServiceFixture
	mu        sync.Mutex
	requests  []conversation.CreateRequest
	keys      map[string]conversation.CreateRequest
	sandboxes int
	err       error
}

func newKeyedCreates() *keyedCreates {
	fixture := newPairServiceFixture()
	fixture.pair.ID, fixture.pair.SessionID, fixture.pair.Status = "conversation-5e1d", "session-new", conversation.StatusProvisioning
	fixture.pair.CreatedAt, fixture.pair.UpdatedAt, fixture.pair.EventSeq = commandsTime(0), commandsTime(0), 2
	fixture.pair.Participants = fixture.pair.Participants[:1]
	fixture.pair.Participants[0].State = conversation.AgentIdle
	return &keyedCreates{pairServiceFixture: fixture, keys: map[string]conversation.CreateRequest{}}
}

func (k *keyedCreates) Create(_ context.Context, request conversation.CreateRequest) (conversation.Conversation, error) {
	k.mu.Lock()
	defer k.mu.Unlock()
	k.requests = append(k.requests, request)
	if k.err != nil {
		return conversation.Conversation{}, k.err
	}
	if request.SessionID != "" && (request.OwnerID != auth.OwnerID || request.SessionID != createAdoptable) {
		return conversation.Conversation{}, conversation.ErrNotFound
	}
	if first, seen := k.keys[request.IdempotencyKey]; seen {
		if !reflect.DeepEqual(first, request) {
			return conversation.Conversation{}, conversation.ErrIdempotencyConflict
		}
		return k.pair, nil
	}
	k.keys[request.IdempotencyKey] = request
	if request.SessionID == "" {
		k.sandboxes++
	}
	return k.pair, nil
}

func (k *keyedCreates) seen() ([]conversation.CreateRequest, int) {
	k.mu.Lock()
	defer k.mu.Unlock()
	return append([]conversation.CreateRequest(nil), k.requests...), k.sandboxes
}

func (k *keyedCreates) failWith(err error) {
	k.mu.Lock()
	defer k.mu.Unlock()
	k.err = err
}

func createRequest(key, body string) *http.Request {
	return commandRequest(http.MethodPost, createPath, key, body)
}

// A device's create answers the mobile conversation; the browser and a
// service token get the same bytes as before. The request the service
// receives from a device is the browser's, release_id absent or present.
func TestMobileCreateAnswersTheMobileConversation(t *testing.T) {
	f := newMobileHTTPFixture(t, true, nil)
	token := f.signIn()
	_, serviceToken, err := f.service.CreateServiceToken(context.Background(), "automation", []string{"sessions:write"})
	if err != nil {
		t.Fatal(err)
	}
	service := newKeyedCreates()
	handler, _ := commandsHandler(f, service)
	want := oldAnswer(http.StatusAccepted, map[string]any{"conversation": service.pair.Snapshot()})
	for _, body := range []string{createBody, adoptBody} {
		device := serveWith(handler, withBearer(createRequest("device", body), token))
		if device.Code != http.StatusAccepted {
			t.Fatalf("device = %d %s", device.Code, device.Body.String())
		}
		if fields := mobileOnly(t, device); len(fields) != 1 || string(fields["conversation"]) != jsonOf(t, mobileview.FromConversation(service.pair, "")) {
			t.Fatalf("device body = %s", device.Body.String())
		}
		sameAnswer(t, "browser create", serveWith(handler, withBrowser(createRequest("browser", body), f.browser, true)), want)
		sameAnswer(t, "service create", serveWith(handler, withBearer(createRequest("service", body), serviceToken)), want)
		service.keys = map[string]conversation.CreateRequest{}
	}
	withRelease := strings.Replace(createBody, `"profile_revision":3,`, `"profile_revision":3,"release_id":"release-2026-11-30",`, 1)
	if device := serveWith(handler, withBearer(createRequest("device-release", withRelease), token)); device.Code != http.StatusAccepted {
		t.Fatalf("device with release_id = %d %s", device.Code, device.Body.String())
	}
	requests, _ := service.seen()
	if len(requests) != 7 {
		t.Fatalf("requests = %d", len(requests))
	}
	for _, pair := range [][2]int{{0, 1}, {3, 4}} {
		device, browser := requests[pair[0]], requests[pair[1]]
		if device.OwnerID != auth.OwnerID || device.IdempotencyKey != "device" || device.AgentFullAccess != (pair[0] == 0) || device.ReleaseID != "" {
			t.Fatalf("device request = %+v", device)
		}
		device.IdempotencyKey, browser.IdempotencyKey = "", ""
		if !reflect.DeepEqual(device, browser) {
			t.Fatalf("device request %+v differs from the browser's %+v", device, browser)
		}
	}
	if requests[6].ReleaseID != "release-2026-11-30" || requests[6].ProfileRevision != 3 {
		t.Fatalf("device request with release_id = %+v", requests[6])
	}
}

// A device sets the options of a new sandbox as the browser does: the same
// answer for the same form, and the same request to the service.
func TestMobileCreateTakesTheMessengerOptions(t *testing.T) {
	f := newMobileHTTPFixture(t, true, nil)
	token := f.signIn()
	service := newKeyedCreates()
	handler, _ := commandsHandler(f, service)
	// A project scope is for a repository with a number.
	numbered := strings.Replace(createBody, `"gitlab:1234"`, `"1234"`, 1)
	form := func(option string) string {
		return strings.Replace(numbered, `"agent_full_access":true`, `"agent_full_access":true,`+option, 1)
	}
	both := func(body string) (device, browser *httptest.ResponseRecorder) {
		return serveWith(handler, withBearer(createRequest("device", body), token)), serveWith(handler, withBrowser(createRequest("browser", body), f.browser, true))
	}
	for _, test := range []struct {
		option       string
		messenger    bool
		scope        string
		askQuestions bool
	}{
		{option: `"messenger":true`, messenger: true}, {option: `"messenger":false`}, {option: `"messenger":null`},
		{option: `"messenger_scope":"project"`, scope: "project"},
		{option: `"messenger":false,"messenger_scope":"project","ask_questions":true`, scope: "project", askQuestions: true},
	} {
		service.keys = map[string]conversation.CreateRequest{}
		device, browser := both(form(test.option))
		if device.Code != http.StatusAccepted || browser.Code != http.StatusAccepted {
			t.Fatalf("%s: device %d %s, browser %d", test.option, device.Code, device.Body.String(), browser.Code)
		}
		requests, _ := service.seen()
		sent, want := requests[len(requests)-2], requests[len(requests)-1]
		if sent.Messenger != test.messenger || sent.MessengerScope != test.scope || sent.AskQuestions != test.askQuestions {
			t.Fatalf("%s: request = %+v", test.option, sent)
		}
		sent.IdempotencyKey, want.IdempotencyKey = "", ""
		if !reflect.DeepEqual(sent, want) {
			t.Fatalf("%s: device request %+v differs from the browser's %+v", test.option, sent, want)
		}
	}
	before, _ := service.seen()
	for _, body := range []string{form(`"messenger":true,"messenger_scope":"project"`), form(`"messenger_scope":null`), form(`"messenger_scope":""`), form(`"messenger_scope":"all"`),
		strings.Replace(form(`"messenger_scope":"project"`), `"repository_id":"1234",`, "", 1),
		strings.Replace(adoptBody, `"session_id"`, `"messenger":false,"session_id"`, 1)} {
		device, browser := both(body)
		wantEnvelope(t, device, http.StatusBadRequest, "invalid_request")
		wantError(t, browser, http.StatusBadRequest, "invalid_request")
	}
	wantEnvelope(t, serveWith(handler, withBearer(createRequest("", createBody), token)), http.StatusBadRequest, "idempotency_key_required")
	wantEnvelope(t, serveWith(handler, withBearer(createRequest("k-p", `{"participants":[]}`), token)), http.StatusBadRequest, "invalid_request")
	wantEnvelope(t, serveWith(handler, withBearer(createRequest("k-u", `{"path":"/etc"}`), token)), http.StatusBadRequest, "invalid_json")
	if after, _ := service.seen(); len(after) != len(before) {
		t.Fatalf("a refused form reached the service: %+v", after[len(before):])
	}
}

// A device's key makes the conversation once: a repeat after a lost
// answer is the same mobile conversation and no second sandbox; the same
// key with another body is a conflict.
func TestMobileCreateKeyReplaysAndConflicts(t *testing.T) {
	f := newMobileHTTPFixture(t, true, nil)
	token := f.signIn()
	service := newKeyedCreates()
	handler, _ := commandsHandler(f, service)
	lost := serveWith(handler, withBearer(createRequest("K", createBody), token))
	again := serveWith(handler, withBearer(createRequest("K", createBody), token))
	if lost.Code != http.StatusAccepted || again.Code != http.StatusAccepted || !bytes.Equal(lost.Body.Bytes(), again.Body.Bytes()) {
		t.Fatalf("repeat = %d %s, first %d %s", again.Code, again.Body.String(), lost.Code, lost.Body.String())
	}
	mobileOnly(t, again)
	if _, sandboxes := service.seen(); sandboxes != 1 {
		t.Fatalf("sandboxes = %d", sandboxes)
	}
	other := strings.Replace(createBody, "Fix the tests", "Something else", 1)
	wantEnvelope(t, serveWith(handler, withBearer(createRequest("K", other), token)), http.StatusConflict, "idempotency_conflict")
	if _, sandboxes := service.seen(); sandboxes != 1 {
		t.Fatalf("sandboxes after the conflict = %d", sandboxes)
	}
}

// A revoked device gets 401 with its reason, another owner's sandbox is
// not found, and a device token past the gate is no service token.
func TestMobileCreateRefusesOtherCallers(t *testing.T) {
	f := newMobileHTTPFixture(t, true, nil)
	token, revoked := f.signIn(), f.signIn()
	if err := f.service.RevokeMobileDevice(context.Background(), auth.OwnerID, deviceID(revoked)); err != nil {
		t.Fatal(err)
	}
	service := newKeyedCreates()
	handler, mux := commandsHandler(f, service)
	wantMobile401(t, serveWith(handler, withBearer(createRequest("k", createBody), revoked)), "revoked")
	wantError(t, serveWith(mux, withBearer(createRequest("k", createBody), token)), http.StatusUnauthorized, "unauthorized")
	if requests, _ := service.seen(); len(requests) != 0 {
		t.Fatal("a refused caller reached the service")
	}
	foreign := strings.Replace(adoptBody, createAdoptable, "session-of-another", 1)
	wantEnvelope(t, serveWith(handler, withBearer(createRequest("k", foreign), token)), http.StatusNotFound, "not_found")
	// An adoption takes the sandbox's own access: agent_full_access there
	// is refused by the service (validAdoption) in the same envelope.
	service.failWith(conversation.ErrInvalidInput)
	fullAccess := strings.Replace(adoptBody, `"session_id"`, `"agent_full_access":true,"session_id"`, 1)
	wantEnvelope(t, serveWith(handler, withBearer(createRequest("k-full", fullAccess), token)), http.StatusBadRequest, "invalid_request")
	if requests, _ := service.seen(); !requests[len(requests)-1].AgentFullAccess {
		t.Fatal("the adoption's agent_full_access did not reach the service")
	}
}

// createProfile is a profile not ready for a sandbox, as the session
// service gives it in the refusal: through PublicAt.
func createProfile(status string) environment.Profile {
	profile := secretProfile("profile-1a2b", false)
	profile.Ready.BuildContract = environment.LegacyWorkspaceBuildContract
	profile.Status, profile.Revision = status, 3
	attempt := int64(2)
	profile.Preparation = &environment.Preparation{Identity: "prep-7", ProfileRevision: 3, State: status, Stage: "tools", Attempt: attempt,
		MaxAttempts: 3, ReasonCode: "tool_download_failed", Reason: mobileSecret, DesiredFingerprint: "9d41e07b" + mobileSecret}
	return profile.PublicAt(commandsTime(0))
}

// Every refusal of a create reaches a device without V1's free text or
// records: the envelope, plus only the profile and session in their mobile
// views, the limit, and a coded reason. Where nothing is to hide, the
// device gets the browser's bytes; the browser's answers are as before.
func TestMobileCreateErrorsAreMobile(t *testing.T) {
	f := newMobileHTTPFixture(t, true, nil)
	token := f.signIn()
	service := newKeyedCreates()
	handler, _ := commandsHandler(f, service)
	failed, preparing := createProfile("failed"), createProfile("preparing")
	archived := createProfile("preparing")
	archived.ArchivedAt = &[]time.Time{commandsTime(1)}[0]
	record := secretSession()
	type refusal struct {
		name       string
		err        error
		status     int
		code       string
		retryAfter string
		// extra are the fields a device gets beside error, and in error
		// beside code and message.
		extra, errorExtra []string
		// browser is the browser's answer before devices; nil: the device's
		// bytes.
		browser func() *httptest.ResponseRecorder
		golden  string
	}
	launch := &appRuntime.AgentLaunchError{Kind: "codex", Unavailable: true, Code: "codex_connection_unavailable", Reason: "status unavailable: " + mobileSecret, RetryAfter: 5 * time.Second}
	required := &appRuntime.AgentLaunchError{Kind: "codex", Code: "codex_connection_required", Reason: "reconnect_required"}
	oldLaunch := func(err error) func() *httptest.ResponseRecorder {
		return func() *httptest.ResponseRecorder {
			result := httptest.NewRecorder()
			writeAgentLaunchError(result, err)
			return result
		}
	}
	oldEnvironment := func(code string, profile environment.Profile, err error) func() *httptest.ResponseRecorder {
		return func() *httptest.ResponseRecorder {
			return oldAnswer(http.StatusConflict, map[string]any{"error": map[string]string{"code": code, "message": err.Error()}, "profile": profile})
		}
	}
	oldSession := func(status int, code, message string) func() *httptest.ResponseRecorder {
		return func() *httptest.ResponseRecorder {
			return oldAnswer(status, map[string]any{"error": map[string]string{"code": code, "message": message}, "session": record})
		}
	}
	failedErr, preparingErr := &session.EnvironmentPreparationError{Profile: failed}, &session.EnvironmentPreparationError{Profile: preparing}
	archivedErr := &session.EnvironmentPreparationError{Profile: archived}
	conflict := &session.CreationConflictError{Session: record, Code: "session_deleted"}
	canceled := &session.CreationConflictError{Session: record, Code: "creation_canceled"}
	for _, tc := range []refusal{
		{name: "invalid", err: conversation.ErrInvalidInput, status: 400, code: "invalid_request"},
		{name: "tier", err: conversation.ErrUnsupportedServiceTier, status: 400, code: "unsupported_selection"},
		{name: "key", err: conversation.ErrIdempotencyConflict, status: 409, code: "idempotency_conflict"},
		{name: "not found", err: conversation.ErrNotFound, status: 404, code: "not_found"},
		{name: "closing", err: conversation.ErrSandboxClosing, status: 409, code: "sandbox_closing"},
		{name: "busy", err: conversation.ErrSandboxBusy, status: 409, code: "sandbox_busy", golden: "error_sandbox_busy.json"},
		{name: "check", err: conversation.ErrSandboxCheck, status: 503, code: "sandbox_check_unavailable", retryAfter: "5"},
		{name: "unconfirmed", err: conversation.ErrUnconfirmed, status: 503, code: "conversation_unconfirmed", retryAfter: "2"},
		{name: "selection", err: &session.UnsupportedSelectionError{Kind: "claude", Field: "model", Value: "claude-x"}, status: 400, code: "unsupported_agent_selection"},
		{name: "profile", err: environment.ErrProfileNotFound, status: 404, code: "profile_not_found"},
		{name: "release", err: environment.ErrReleaseConflict, status: 409, code: "environment_release_conflict"},
		{name: "revision", err: environment.ErrProfileConflict, status: 409, code: "profile_revision_conflict", golden: "error_profile_revision_conflict.json"},
		{name: "image", err: &appRuntime.ProvisioningFault{Reason: "local_image_missing"}, status: 409, code: "local_image_missing"},
		{name: "engine", err: &appRuntime.ProvisioningFault{Reason: "engine_mismatch"}, status: 503, code: "engine_mismatch"},
		{name: "env failed", err: failedErr, status: 409, code: "environment_failed", extra: []string{"profile"},
			browser: oldEnvironment("environment_failed", failed, failedErr), golden: "error_environment_failed.json"},
		{name: "env preparing", err: preparingErr, status: 409, code: "environment_preparing", extra: []string{"profile"},
			browser: oldEnvironment("environment_preparing", preparing, preparingErr)},
		{name: "env archived", err: archivedErr, status: 409, code: "environment_preparing",
			browser: oldEnvironment("environment_preparing", archived, archivedErr)},
		{name: "agent unavailable", err: launch, status: 503, code: "codex_connection_unavailable", retryAfter: "5", errorExtra: []string{"reason"}, browser: oldLaunch(launch)},
		{name: "agent required", err: required, status: 409, code: "codex_connection_required", errorExtra: []string{"reason"}},
		{name: "limit", err: &session.SandboxLimitError{Limit: 5}, status: 409, code: "sandbox_limit_reached", errorExtra: []string{"limit"}, golden: "error_sandbox_limit.json"},
		{name: "deleted", err: conflict, status: 409, code: "session_deleted", extra: []string{"session"},
			browser: oldSession(409, "session_deleted", "Session creation cannot be resumed")},
		{name: "canceled", err: canceled, status: 409, code: "creation_canceled", extra: []string{"session"},
			browser: oldSession(409, "creation_canceled", "Session creation cannot be resumed")},
		{name: "capability", err: appRuntime.ErrRuntimeCapabilityUnavailable, status: 503, code: "runtime_capability_unavailable"},
		{name: "provisioning", err: &session.ProvisioningError{Session: record}, status: 503, code: "provisioning_failed", extra: []string{"session"},
			browser: oldSession(503, "provisioning_failed", "Session provisioning failed and requires operator action")},
		{name: "capacity", err: tools.ErrPreparationCapacity, status: 429, code: "preparation_capacity", retryAfter: "5"},
		{name: "session input", err: session.ErrInvalidInput, status: 400, code: "invalid_request"},
		{name: "other", err: errors.New("docker down: " + mobileSecret), status: 503, code: "provisioning_unavailable"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			service.failWith(tc.err)
			device := serveWith(handler, withBearer(createRequest("k-"+tc.name, createBody), token))
			browser := serveWith(handler, withBrowser(createRequest("k-"+tc.name, createBody), f.browser, true))
			service.failWith(nil)
			if device.Code != tc.status || device.Header().Get("Retry-After") != tc.retryAfter {
				t.Fatalf("device = %d Retry-After %q %s", device.Code, device.Header().Get("Retry-After"), device.Body.String())
			}
			if strings.Contains(device.Body.String(), mobileSecret) {
				t.Fatalf("device answer carries V1's text or record: %s", device.Body.String())
			}
			body := mobileOnly(t, device)
			var envelope map[string]json.RawMessage
			if err := json.Unmarshal(body["error"], &envelope); err != nil || len(body) != 1+len(tc.extra) || len(envelope) != 2+len(tc.errorExtra) {
				t.Fatalf("device fields = %s", device.Body.String())
			}
			for _, field := range tc.extra {
				if body[field] == nil {
					t.Fatalf("device answer has no %s: %s", field, device.Body.String())
				}
			}
			for _, field := range tc.errorExtra {
				if envelope[field] == nil {
					t.Fatalf("device error has no %s: %s", field, device.Body.String())
				}
			}
			wantError(t, device, tc.status, tc.code)
			switch {
			case tc.browser == nil:
				// The gate adds no-store to the device's answer.
				if device.Code != browser.Code || !bytes.Equal(device.Body.Bytes(), browser.Body.Bytes()) ||
					device.Header().Get("Retry-After") != browser.Header().Get("Retry-After") {
					t.Fatalf("device %d %s, browser %d %s", device.Code, device.Body.String(), browser.Code, browser.Body.String())
				}
			default:
				sameAnswer(t, "browser", browser, tc.browser())
			}
			if tc.golden != "" {
				goldenMobileError(t, tc.golden, device)
			}
		})
	}
	// The mobile views in the refusals.
	device := serveWithErr(handler, service, failedErr, token)
	if !strings.Contains(device, `"profile":`+jsonOf(t, mobileview.FromProfile(failed))) || !strings.Contains(device, `"message":"Environment profile preparation failed"`) {
		t.Fatalf("environment refusal = %s", device)
	}
	if device := serveWithErr(handler, service, conflict, token); !strings.Contains(device, `"session":`+jsonOf(t, mobileview.FromSession(record, true))) {
		t.Fatalf("creation conflict = %s", device)
	}
	if device := serveWithErr(handler, service, launch, token); !strings.Contains(device, `"reason":"`+mobileview.UnknownCode+`"`) {
		t.Fatalf("free launch reason = %s", device)
	}
	if device := serveWithErr(handler, service, required, token); !strings.Contains(device, `"reason":"reconnect_required"`) {
		t.Fatalf("coded launch reason = %s", device)
	}
	if device := serveWithErr(handler, service, &session.SandboxLimitError{Limit: 5}, token); !strings.Contains(device, `"limit":5`) {
		t.Fatalf("limit = %s", device)
	}
}

func serveWithErr(handler http.Handler, service *keyedCreates, err error, token string) string {
	service.failWith(err)
	defer service.failWith(nil)
	return serveWith(handler, withBearer(createRequest("k-view", createBody), token)).Body.String()
}

// The device's accepted create, produced by the real gate and handler,
// matches the example in testdata.
func TestMobileCreateExampleMatchesTheContract(t *testing.T) {
	f := newMobileHTTPFixture(t, true, nil)
	handler, _ := commandsHandler(f, newKeyedCreates())
	goldenMobileError(t, "conversation_create_accepted.json", serveWith(handler, withBearer(createRequest("k", createBody), f.signIn())))
}
