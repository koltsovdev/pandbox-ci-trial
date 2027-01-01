package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/koltsovdev/pandbox/internal/auth"
	"github.com/koltsovdev/pandbox/internal/conversation"
	"github.com/koltsovdev/pandbox/internal/environment"
	"github.com/koltsovdev/pandbox/internal/session"
)

const mobileSecret = "MOBILE-ROUTE-SECRET-MARKER"

// deviceID is the device part of a mobile token.
func deviceID(token string) string {
	id, _, _ := strings.Cut(strings.TrimPrefix(token, auth.MobileTokenPrefix), ".")
	return id
}

// Every open route admits a valid device, with a private answer, and
// refuses a revoked one with 401 before any handler runs.
func TestMobileOpenRoutesAdmitOnlyAValidDevice(t *testing.T) {
	f := newMobileHTTPFixture(t, true, nil)
	_, full, err := newRouter(fullHandlerConfig(t, f.service))
	if err != nil {
		t.Fatal(err)
	}
	token, revoked := f.signIn(), f.signIn()
	if err := f.service.RevokeMobileDevice(context.Background(), auth.OwnerID, deviceID(revoked)); err != nil {
		t.Fatal(err)
	}
	reached := 0
	gate := mobileGate{service: f.service, mux: full.mux, available: true, next: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		reached++
		// next stands for the ServeMux here, so only the gate's own values
		// are checked; mobileCaller also needs the routed pattern.
		if _, ok := mobilePrincipalFrom(r.Context()); !ok || requestAuthKind(r.Context()) != authMobile {
			t.Errorf("%s reached the handler without the mobile principal and kind", r.URL.Path)
		}
	})}
	open := 0
	for _, pattern := range full.patterns {
		if mobileRoutePolicy[pattern] != mobileOpen {
			continue
		}
		open++
		method, target := samplePath(pattern)
		before := reached
		result := httptest.NewRecorder()
		gate.ServeHTTP(result, withBearer(httptest.NewRequest(method, target, nil), token))
		if reached != before+1 || result.Header().Get("Cache-Control") != "no-store" {
			t.Fatalf("%s: reached=%d cache=%q", pattern, reached-before, result.Header().Get("Cache-Control"))
		}
		result = httptest.NewRecorder()
		gate.ServeHTTP(result, withBearer(httptest.NewRequest(method, target, nil), revoked))
		if reached != before+1 {
			t.Fatalf("%s: a revoked device reached the handler", pattern)
		}
		wantMobile401(t, result, "revoked")
	}
	if open != 101 {
		t.Fatalf("%d routes open to a device token, want 101", open)
	}
}

// A handler takes the mobile principal only together with the mobile kind
// on an open route; any other combination is refused.
func TestMobileCallerRefusesAnInconsistentContext(t *testing.T) {
	f := newMobileHTTPFixture(t, true, nil)
	principal, err := f.service.AuthenticateMobile(context.Background(), f.signIn())
	if err != nil {
		t.Fatal(err)
	}
	called := 0
	authorize := sessionAPI{auth: authAPI{service: f.service}}.authorize("sessions:read", func(http.ResponseWriter, *http.Request, string) { called++ })
	request := func(pattern string, values map[any]any) *http.Request {
		r := httptest.NewRequest(http.MethodGet, "/v1/sessions", nil)
		ctx := r.Context()
		for key, value := range values {
			ctx = context.WithValue(ctx, key, value)
		}
		r = r.WithContext(ctx)
		r.Pattern = pattern
		return r
	}
	for name, r := range map[string]*http.Request{
		"principal without kind": request("GET /v1/sessions", map[any]any{mobilePrincipalKey{}: principal}),
		"kind without principal": request("GET /v1/sessions", map[any]any{requestAuthKindKey{}: authMobile}),
		"browser kind":           request("GET /v1/sessions", map[any]any{mobilePrincipalKey{}: principal, requestAuthKindKey{}: authBrowser}),
		"closed route":           request("POST /v1/sessions", map[any]any{mobilePrincipalKey{}: principal, requestAuthKindKey{}: authMobile}),
		"not a mobile principal": request("GET /v1/sessions", map[any]any{mobilePrincipalKey{}: auth.Principal{Type: auth.CredentialMobile}, requestAuthKindKey{}: authMobile}),
	} {
		result := httptest.NewRecorder()
		authorize(result, r)
		if called != 0 {
			t.Fatalf("%s reached the handler", name)
		}
		wantError(t, result, http.StatusForbidden, "mobile_route_forbidden")
	}
	result := httptest.NewRecorder()
	authorize(result, request("GET /v1/sessions", map[any]any{mobilePrincipalKey{}: principal, requestAuthKindKey{}: authMobile}))
	if called != 1 {
		t.Fatalf("a consistent mobile request was refused: %d %s", result.Code, result.Body.String())
	}
}

// mobileConversationFixture serves the conversation API over a secret
// conversation for the browser, a service token and a device.
func mobileConversationFixture(t *testing.T) (*mobileHTTPFixture, *pairServiceFixture, string, string) {
	t.Helper()
	sessions, err := session.NewService(secretSessions{}, &unusedSandboxRuntime{}, unusedProvisioner{}, unavailableVersionResolver{})
	if err != nil {
		t.Fatal(err)
	}
	fixture := newPairServiceFixture()
	secretPair(fixture)
	f := newMobileHTTPFixture(t, true, func(cfg *HandlerConfig) { cfg.Sessions, cfg.Conversations = sessions, fixture })
	_, serviceToken, _ := f.service.CreateServiceToken(context.Background(), "automation", []string{"sessions:read"})
	return f, fixture, f.signIn(), serviceToken
}

// The raw history is the browser's only: a service token keeps its
// refusal and a device is refused by its route policy. A device downloads
// an exported file as the browser does; a service token cannot.
func TestMobileHistoryIsClosedAndExportedFilesOpen(t *testing.T) {
	f, _, token, serviceToken := mobileConversationFixture(t)
	history := "/v1/conversations/p1/history"
	wantError(t, f.serve(withBearer(httptest.NewRequest(http.MethodGet, history, nil), serviceToken)), http.StatusForbidden, "browser_owner_required")
	wantError(t, f.serve(withBearer(httptest.NewRequest(http.MethodGet, history, nil), token)), http.StatusForbidden, "mobile_route_forbidden")
	if result := f.serve(withBrowser(httptest.NewRequest(http.MethodGet, history, nil), f.browser, false)); result.Code != http.StatusOK {
		t.Fatalf("browser history = %d %s", result.Code, result.Body.String())
	}
	file := "/v1/conversations/p1/history/1/file"
	if result := f.serve(withBearer(httptest.NewRequest(http.MethodGet, file, nil), token)); result.Code != http.StatusOK || result.Body.String() != "verified content" {
		t.Fatalf("device file = %d %s", result.Code, result.Body.String())
	}
	wantError(t, f.serve(withBearer(httptest.NewRequest(http.MethodGet, file, nil), serviceToken)), http.StatusForbidden, "browser_owner_required")
}

// A device reads a conversation, its messages and a session's
// conversations only in their mobile views; the browser and a service
// token read them as before.
func TestMobileConversationsAreServedAsTheMobileView(t *testing.T) {
	f, fixture, token, serviceToken := mobileConversationFixture(t)
	fixture.pair.Configuration = &conversation.Configuration{AskQuestions: true}
	fixture.pair.MessengerScope = "project"
	reason := mobileSecret
	turn := "turn-1"
	fixture.message = conversation.Message{ID: "m1", To: conversation.Primary, State: conversation.MessageFailed, StateReason: &reason, Delivery: "steer",
		Revision: 1, Text: "hello\n\n[Attached files — read them to see the content]\n- /workspace/attachments/a.png\n", TurnID: &turn,
		Attachments: []conversation.FileAttachment{{File: "a.png", Path: "/workspace/attachments/a.png"}}}
	for _, tc := range []struct{ target, want string }{
		{"/v1/conversations/p1", `"actions":{"can_send":true,"can_stop":true}`},
		{"/v1/conversations/p1/messages/m1", `"text":"hello","attachments":[{"file":"a.png","name":"a.png"}]`},
		{"/v1/sessions/s1/conversations", `"current":{"id":"p1","status":"active"`},
	} {
		device := f.serve(withBearer(httptest.NewRequest(http.MethodGet, tc.target, nil), token))
		body := device.Body.String()
		if device.Code != http.StatusOK || device.Header().Get("Cache-Control") != "no-store" || !strings.Contains(body, tc.want) {
			t.Fatalf("device %s = %d %s", tc.target, device.Code, body)
		}
		if tc.target == "/v1/conversations/p1" && (!strings.Contains(body, `"asks_questions":true`) || !strings.Contains(body, `"messenger":"project"`)) {
			t.Fatal(body)
		}
		for _, marker := range []string{mobileSecret, "/workspace/attachments", "execution_id", "native_conversation_id", "active_tools", "inbox",
			"usage_totals", "integration", "Attached files"} {
			if strings.Contains(body, marker) {
				t.Fatalf("device %s carries %q: %s", tc.target, marker, body)
			}
		}
		requests := map[string]*http.Request{"browser": withBrowser(httptest.NewRequest(http.MethodGet, tc.target, nil), f.browser, false)}
		if !strings.HasPrefix(tc.target, "/v1/sessions/") {
			requests["service"] = withBearer(httptest.NewRequest(http.MethodGet, tc.target, nil), serviceToken)
		}
		for name, r := range requests {
			result := f.serve(r)
			if result.Code != http.StatusOK || strings.Contains(result.Body.String(), `"can_send"`) || strings.Contains(result.Body.String(), `"linked_chat"`) {
				t.Fatalf("%s %s changed: %d %s", name, tc.target, result.Code, result.Body.String())
			}
		}
	}
	// A refusal about a message carries the mobile view too.
	fixture.messageErr = conversation.ErrMessageNotPending
	refused := f.serve(withBearer(httptest.NewRequest(http.MethodGet, "/v1/conversations/p1/messages/m1", nil), token))
	if refused.Code != http.StatusConflict || strings.Contains(refused.Body.String(), "/workspace/attachments") || !strings.Contains(refused.Body.String(), `"text":"hello"`) {
		t.Fatalf("refusal = %d %s", refused.Code, refused.Body.String())
	}
}

func (f *mobileHTTPFixture) authAPI() authAPI {
	return authAPI{service: f.service, publicOrigin: mobileHTTPOrigin}
}

// secretSessions is a session repository whose records carry a marker in
// every field a device must not receive.
type secretSessions struct{ session.Repository }

func secretSession() session.Record {
	now := time.Date(2026, 12, 2, 12, 0, 0, 0, time.UTC)
	return session.Record{ID: "s1", OwnerID: auth.OwnerID, Title: "Title", Status: session.StateReady, CreatedAt: now, UpdatedAt: now,
		Environment:    &environment.Resolution{BaseImage: mobileSecret, Services: []environment.Service{{ID: "mongo", Version: "8", Image: mobileSecret}}},
		RepositoryPath: "group/" + mobileSecret + "/../x", Failure: mobileSecret, APIConnectionIDs: []string{mobileSecret},
		InitialTerminal: &session.InitialTerminalIntent{Argv: []string{"sh", "-c", mobileSecret}, WorkingDir: "/" + mobileSecret,
			Environment: []string{"TOKEN=" + mobileSecret}}}
}

func (secretSessions) SessionByID(_ context.Context, id string) (session.Record, error) {
	if id != "s1" {
		return session.Record{}, session.ErrNotFound
	}
	return secretSession(), nil
}
func (secretSessions) ListSessions(context.Context, string) ([]session.Record, error) {
	return []session.Record{secretSession()}, nil
}

// A device receives sessions only in the mobile view; the browser and
// service tokens receive the record as before.
func TestMobileSessionsAreServedAsTheMobileView(t *testing.T) {
	sessions, err := session.NewService(secretSessions{}, &unusedSandboxRuntime{}, unusedProvisioner{}, unavailableVersionResolver{})
	if err != nil {
		t.Fatal(err)
	}
	f := newMobileHTTPFixture(t, true, func(cfg *HandlerConfig) { cfg.Sessions = sessions })
	token := f.signIn()
	_, serviceToken, _ := f.service.CreateServiceToken(context.Background(), "automation", []string{"sessions:read"})
	for _, target := range []string{"/v1/sessions", "/v1/sessions/s1"} {
		device := f.serve(withBearer(httptest.NewRequest(http.MethodGet, target, nil), token))
		if device.Code != http.StatusOK || device.Header().Get("Cache-Control") != "no-store" {
			t.Fatalf("device %s = %d %v", target, device.Code, device.Header())
		}
		body := device.Body.String()
		if strings.Contains(body, mobileSecret) || strings.Contains(body, "initial_terminal") || strings.Contains(body, "api_connection_ids") ||
			!strings.Contains(body, `"id":"s1"`) || !strings.Contains(body, `"tools":[]`) {
			t.Fatalf("device %s = %s", target, body)
		}
		if strings.Contains(body, `"state":"preparing"`) != (target == "/v1/sessions/s1") {
			t.Fatalf("unexpected service details: %s", body)
		}
		for name, r := range map[string]*http.Request{
			"browser": withBrowser(httptest.NewRequest(http.MethodGet, target, nil), f.browser, false),
			"service": withBearer(httptest.NewRequest(http.MethodGet, target, nil), serviceToken),
		} {
			result := f.serve(r)
			if result.Code != http.StatusOK || !strings.Contains(result.Body.String(), `"initial_terminal"`) {
				t.Fatalf("%s %s changed: %d %s", name, target, result.Code, result.Body.String())
			}
		}
	}
	wantError(t, f.serve(withBearer(httptest.NewRequest(http.MethodGet, "/v1/sessions/other", nil), token)), http.StatusNotFound, "not_found")
}

// secretProfiles serves one live and one archived profile.
type secretProfiles struct{ ProfileRepository }

func secretProfile(id string, archived bool) environment.Profile {
	now := time.Date(2026, 12, 2, 12, 0, 0, 0, time.UTC)
	profile := environment.Profile{ID: id, OwnerID: auth.OwnerID, Active: true, Name: id, Revision: 1, Status: "failed", Failure: mobileSecret,
		APIConnectionIDs: []string{"api-1"}, Definition: environment.DefaultDefinition(), CreatedAt: now, UpdatedAt: now,
		Ready: &environment.Resolution{BaseImage: mobileSecret, Tools: []environment.Tool{{ID: "go", Version: "1.26", SourceIdentity: mobileSecret}}}}
	if archived {
		profile.ArchivedAt = &now
	}
	return profile
}

func (secretProfiles) ListEnvironmentProfiles(context.Context, string) ([]environment.Profile, error) {
	return []environment.Profile{secretProfile("live", false), secretProfile("archived", true)}, nil
}
func (secretProfiles) EnvironmentProfile(_ context.Context, _, id string) (environment.Profile, error) {
	return secretProfile(id, id == "archived"), nil
}

// A device receives profiles only in the mobile view and never an archived
// one; the browser's answer is unchanged.
func TestMobileProfilesAreServedAsTheMobileView(t *testing.T) {
	sessions, err := session.NewService(secretSessions{}, &unusedSandboxRuntime{}, unusedProvisioner{}, unavailableVersionResolver{})
	if err != nil {
		t.Fatal(err)
	}
	f := newMobileHTTPFixture(t, true, func(cfg *HandlerConfig) { cfg.Sessions, cfg.Profiles = sessions, secretProfiles{} })
	token := f.signIn()
	list := f.serve(withBearer(httptest.NewRequest(http.MethodGet, "/v1/environment-profiles", nil), token))
	var body struct {
		Profiles []map[string]json.RawMessage `json:"profiles"`
	}
	if err := json.Unmarshal(list.Body.Bytes(), &body); err != nil || list.Code != http.StatusOK {
		t.Fatalf("list = %d %s", list.Code, list.Body.String())
	}
	if len(body.Profiles) != 1 || string(body.Profiles[0]["id"]) != `"live"` || strings.Contains(list.Body.String(), mobileSecret) ||
		!strings.Contains(list.Body.String(), `"api_connection_ids":["api-1"]`) || strings.Contains(list.Body.String(), `"failure"`) {
		t.Fatalf("device list = %s", list.Body.String())
	}
	one := f.serve(withBearer(httptest.NewRequest(http.MethodGet, "/v1/environment-profiles/live", nil), token))
	if one.Code != http.StatusOK || strings.Contains(one.Body.String(), mobileSecret) || !strings.Contains(one.Body.String(), `"definition"`) {
		t.Fatalf("device profile = %d %s", one.Code, one.Body.String())
	}
	wantError(t, f.serve(withBearer(httptest.NewRequest(http.MethodGet, "/v1/environment-profiles/archived", nil), token)), http.StatusNotFound, "profile_not_found")
	browser := f.serve(withBrowser(httptest.NewRequest(http.MethodGet, "/v1/environment-profiles", nil), f.browser, false))
	if !strings.Contains(browser.Body.String(), `"archived"`) || !strings.Contains(browser.Body.String(), `"api_connection_ids"`) {
		t.Fatalf("browser list changed: %s", browser.Body.String())
	}
}

// failingProfiles cannot be read.
type failingProfiles struct{ ProfileRepository }

func (failingProfiles) ListEnvironmentProfiles(context.Context, string) ([]environment.Profile, error) {
	return nil, errors.New("server selection timeout")
}

// A device receives recent configurations in the shape of a mobile create,
// repeated on the profile's current state: no release or stored revision;
// a configuration with a profile that is archived or gone is marked as not
// repeatable. A failed profile read is 503, never a refusal. The browser's answer is unchanged.
func TestMobileRecentConfigurationsAreServedAsTheMobileView(t *testing.T) {
	sessions, err := session.NewService(secretSessions{}, &unusedSandboxRuntime{}, unusedProvisioner{}, unavailableVersionResolver{})
	if err != nil {
		t.Fatal(err)
	}
	fixture := newPairServiceFixture()
	at := time.Date(2026, 12, 2, 12, 0, 0, 0, time.UTC)
	primary := []conversation.ConfiguredParticipant{{Role: conversation.Primary, Agent: conversation.AgentSpec{Kind: "codex", Model: "gpt", Effort: "high", ServiceTier: "fast"}}}
	configuration := func(profile string, messenger bool, scope string) conversation.RecentConfiguration {
		return conversation.RecentConfiguration{OwnerID: auth.OwnerID, Key: mobileSecret, ConversationID: mobileSecret, SucceededAt: at,
			Configuration: conversation.Configuration{ProfileID: profile, ProfileRevision: 7, ReleaseID: mobileSecret, AgentFullAccess: true,
				RepositoryID: "42", Messenger: messenger, MessengerScope: scope, AskQuestions: scope != "", Participants: primary}}
	}
	fixture.recent = []conversation.RecentConfiguration{configuration("archived", true, ""), configuration("live", false, "project"),
		configuration("archived", false, ""), configuration("missing", false, ""), configuration("live", false, "")}
	want := []string{`{"allowed":false,"reason_code":"profile_unavailable"}`, `{"allowed":true,"profile_revision":1}`,
		`{"allowed":false,"reason_code":"profile_unavailable"}`, `{"allowed":false,"reason_code":"profile_unavailable"}`, `{"allowed":true,"profile_revision":1}`}
	f := newMobileHTTPFixture(t, true, func(cfg *HandlerConfig) {
		cfg.Sessions, cfg.Conversations, cfg.Profiles = sessions, fixture, secretProfiles{}
	})
	token := f.signIn()
	device := f.serve(withBearer(httptest.NewRequest(http.MethodGet, "/v1/conversations/recent-configurations", nil), token))
	var body struct {
		Configurations []map[string]json.RawMessage `json:"configurations"`
	}
	if err := json.Unmarshal(device.Body.Bytes(), &body); err != nil || device.Code != http.StatusOK || len(body.Configurations) != len(want) {
		t.Fatalf("device = %d %s", device.Code, device.Body.String())
	}
	for _, marker := range []string{mobileSecret, "release_id", "\"profile_revision\":7"} {
		if strings.Contains(device.Body.String(), marker) {
			t.Fatalf("device answer carries %s: %s", marker, device.Body.String())
		}
	}
	for index, configuration := range body.Configurations {
		if string(configuration["repeat"]) != want[index] {
			t.Errorf("configuration %d repeat = %s, want %s", index, configuration["repeat"], want[index])
		}
	}
	if first, second := body.Configurations[0], body.Configurations[1]; string(first["messenger"]) != "true" || first["messenger_scope"] != nil ||
		string(second["messenger"]) != "false" || string(second["messenger_scope"]) != `"project"` || string(second["ask_questions"]) != "true" || first["ask_questions"] != nil {
		t.Fatalf("options of the sandbox = %s", device.Body.String())
	}
	if !strings.Contains(device.Body.String(), `"service_tier":"fast"`) || !strings.Contains(device.Body.String(), `"agent_full_access":true`) {
		t.Fatalf("a repeatable field is missing: %s", device.Body.String())
	}
	browser := f.serve(withBrowser(httptest.NewRequest(http.MethodGet, "/v1/conversations/recent-configurations", nil), f.browser, false))
	if browser.Code != http.StatusOK || !strings.Contains(browser.Body.String(), `"messenger":true`) || strings.Contains(browser.Body.String(), `"repeat"`) {
		t.Fatalf("browser answer changed: %d %s", browser.Code, browser.Body.String())
	}

	unreadable := newMobileHTTPFixture(t, true, func(cfg *HandlerConfig) {
		cfg.Sessions, cfg.Conversations, cfg.Profiles = sessions, fixture, failingProfiles{}
	})
	unreadableToken := unreadable.signIn()
	wantError(t, unreadable.serve(withBearer(httptest.NewRequest(http.MethodGet, "/v1/conversations/recent-configurations", nil), unreadableToken)),
		http.StatusServiceUnavailable, "profiles_unavailable")
	// Without configurations the profiles are not read.
	fixture.recent = nil
	if result := unreadable.serve(withBearer(httptest.NewRequest(http.MethodGet, "/v1/conversations/recent-configurations", nil), unreadableToken)); result.Code != http.StatusOK {
		t.Fatalf("no configurations = %d %s", result.Code, result.Body.String())
	}
}
