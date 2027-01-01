package httpapi

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"maps"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"testing"
	"testing/synctest"

	"github.com/koltsovdev/pandbox/internal/apiconnections"
	"github.com/koltsovdev/pandbox/internal/auth"
	"github.com/koltsovdev/pandbox/internal/cryptoutil"
	"github.com/koltsovdev/pandbox/internal/environment"
	"github.com/koltsovdev/pandbox/internal/workspace"
	"github.com/koltsovdev/pandbox/internal/writeoutcome"
)

const (
	connectionsPath = "/api/v1/api-connections"
	savedAddress    = "https://api.example/v1/"
	otherAddress    = "https://other.example/v1/"
)

// editedConnections stores the connections and three profiles, Default among
// them. A write is named create, update, delete or the id of its profile.
type editedConnections struct {
	*bulkAssignmentFixture
	writes []string
	before map[string]func() // runs once, before the write
	after  map[string]func() // runs once, after the write
	fails  map[string]error
}

func (s *editedConnections) write(name string, run func() error) error {
	if hook := s.before[name]; hook != nil {
		delete(s.before, name)
		hook()
	}
	if err := s.fails[name]; err != nil {
		return err
	}
	err := run()
	if err == nil {
		s.writes = append(s.writes, name)
	}
	if hook := s.after[name]; hook != nil {
		delete(s.after, name)
		hook()
	}
	return err
}

func (s *editedConnections) CreateAPIConnection(ctx context.Context, c apiconnections.Connection) error {
	return s.write("create", func() error { return s.bulkAssignmentFixture.CreateAPIConnection(ctx, c) })
}
func (s *editedConnections) UpdateAPIConnectionCAS(ctx context.Context, c apiconnections.Connection, revision int64) error {
	return s.write("update", func() error { return s.bulkAssignmentFixture.UpdateAPIConnectionCAS(ctx, c, revision) })
}
func (s *editedConnections) DeleteAPIConnectionCAS(ctx context.Context, id string, revision int64) error {
	return s.write("delete", func() error { return s.bulkAssignmentFixture.DeleteAPIConnectionCAS(ctx, id, revision) })
}
func (s *editedConnections) UpdateProfileAPIConnectionsCAS(ctx context.Context, owner, id string, revision int64, ids []string) (profile environment.Profile, err error) {
	err = s.write(id, func() error {
		profile, err = s.bulkAssignmentFixture.UpdateProfileAPIConnectionsCAS(ctx, owner, id, revision, ids)
		return err
	})
	return profile, err
}

func (s *editedConnections) profile(id string) *environment.Profile {
	return &s.profiles[slices.IndexFunc(s.profiles, func(p environment.Profile) bool { return p.ID == id })]
}

// editedProfiles is the profile side of the same store.
type editedProfiles struct {
	ProfileRepository
	store *editedConnections
}

func (p editedProfiles) ListEnvironmentProfiles(ctx context.Context, owner string) ([]environment.Profile, error) {
	return p.store.ListEnvironmentProfiles(ctx, owner)
}
func (p editedProfiles) EnvironmentProfile(ctx context.Context, owner, id string) (environment.Profile, error) {
	return p.store.EnvironmentProfile(ctx, owner, id)
}
func (p editedProfiles) UpdateProfileAPIConnectionsCAS(ctx context.Context, owner, id string, revision int64, ids []string) (environment.Profile, error) {
	return p.store.UpdateProfileAPIConnectionsCAS(ctx, owner, id, revision, ids)
}

type connectionEditFixture struct {
	*mobileHTTPFixture
	t     *testing.T
	store *editedConnections
	logs  bytes.Buffer
	token string
	phone *workspace.Subscription
	seen  bytes.Buffer // everything a device received
}

// newConnectionEditFixture runs inside a synctest bubble.
func newConnectionEditFixture(t *testing.T) *connectionEditFixture {
	t.Helper()
	manager, err := workspace.NewManager(t.Context(), &mobileWorkspaceSource{}, workspace.DefaultConfig())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(manager.Close)
	e := &connectionEditFixture{t: t}
	_, bulk := bulkAPI(t)
	e.store = &editedConnections{bulkAssignmentFixture: bulk, before: map[string]func(){}, after: map[string]func(){}, fails: map[string]error{}}
	e.store.profiles = []environment.Profile{{ID: environment.DefaultProfileID, Name: "Default"}, {ID: "first", Name: "First"}, {ID: "second", Name: "Second"}}
	cipher, err := cryptoutil.NewAEAD(bytes.Repeat([]byte{1}, 32))
	if err != nil {
		t.Fatal(err)
	}
	logger := slog.New(slog.NewJSONHandler(&e.logs, nil))
	service := apiconnections.NewService(e.store, cipher, logger)
	service.SetNotifiers(func() { manager.NotifySettings(auth.OwnerID, workspace.SettingsAPIConnections) },
		func() { manager.NotifySettingsLater(auth.OwnerID, workspace.SettingsAPIConnections) })
	e.mobileHTTPFixture = newMobileHTTPFixture(t, true, func(cfg *HandlerConfig) {
		cfg.Workspace, cfg.Logger, cfg.Profiles, cfg.APIConnections = manager, logger, editedProfiles{store: e.store}, service
	})
	e.token = e.signIn()
	e.phone, err = manager.SubscribeMobile(t.Context(), auth.OwnerID, deviceID(e.token))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(e.phone.Close)
	e.heard()
	return e
}

func (e *connectionEditFixture) device(method, path, body string) *httptest.ResponseRecorder {
	return e.send(jsonRequest(method, path, json.RawMessage(body)))
}
func (e *connectionEditFixture) send(r *http.Request) *httptest.ResponseRecorder {
	result := e.serve(withBearer(r, e.token))
	e.seen.Write(result.Body.Bytes())
	return result
}
func (e *connectionEditFixture) browserSends(method, path, body string) *httptest.ResponseRecorder {
	return e.serve(withBrowser(jsonRequest(method, path, json.RawMessage(body)), e.browser, true))
}

// heard counts the events of the section, which is the only one here.
func (e *connectionEditFixture) heard() int {
	e.t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	count := 0
	for {
		frame, err := e.phone.NextFrame(ctx)
		if err != nil {
			return count
		}
		var got deviceFrame
		if json.Unmarshal(frame.Payload, &got) == nil && got.Kind == "settings" {
			if got.ID != "api_connections" {
				e.t.Fatalf("an event of %q", got.ID)
			}
			count++
		}
	}
}

func (e *connectionEditFixture) wantHeard(what string, count int) {
	e.t.Helper()
	if got := e.heard(); got != count {
		e.t.Fatalf("%s sent %d events, want %d", what, got, count)
	}
}

// wantJournal checks the one line of a change, or its absence for outcome
// "none".
func (e *connectionEditFixture) wantJournal(action, id, outcome string) {
	e.t.Helper()
	lines := changes(e.t, &e.logs)
	if outcome == "none" {
		if len(lines) != 0 {
			e.t.Fatalf("%s left %v", action, lines)
		}
		return
	}
	got := ""
	if len(lines) == 1 && lines[0]["outcome"] != nil {
		got = lines[0]["outcome"].(string)
	}
	if len(lines) != 1 || lines[0]["device_id"] != deviceID(e.token) || lines[0]["action"] != action || lines[0]["resource_type"] != "api-connections" ||
		lines[0]["resource_id"] != id || got != outcome {
		e.t.Fatalf("journal = %v, want %s of %s, outcome %q", lines, action, id, outcome)
	}
}

func (e *connectionEditFixture) answered(result *httptest.ResponseRecorder, status int) map[string]any {
	e.t.Helper()
	var body struct {
		Connection map[string]any `json:"api_connection"`
	}
	if err := json.Unmarshal(result.Body.Bytes(), &body); err != nil || result.Code != status || body.Connection == nil {
		e.t.Fatalf("answer = %d %s (%v), want %d", result.Code, result.Body, err, status)
	}
	return body.Connection
}

// saved stores a connection with a token and forgets its traces.
func (e *connectionEditFixture) saved() (id, path string) {
	e.t.Helper()
	id, _ = e.answered(e.device(http.MethodPost, connectionsPath, `{"name":"Billing","base_url":"`+savedAddress+`","documentation":"Use it","token":"`+mobileSecret+`"}`), http.StatusCreated)["id"].(string)
	e.reset()
	return id, connectionsPath + "/" + id
}

func (e *connectionEditFixture) reset() {
	e.heard()
	e.logs.Reset()
	e.store.writes = nil
}

func (e *connectionEditFixture) revoke() {
	if err := e.service.RevokeMobileDevice(context.Background(), auth.OwnerID, deviceID(e.token)); err != nil {
		e.t.Error(err)
	}
}

const (
	createAction     = "POST /api/v1/api-connections"
	updateAction     = "PUT /api/v1/api-connections/{id}"
	deleteAction     = "DELETE /api/v1/api-connections/{id}"
	disconnectAction = "DELETE /api/v1/api-connections/{id}/token"
)

// A device creates, edits, disconnects and deletes a connection. Every change
// is one event and one line that names nothing but the device, the route and
// the id, and nothing of the token comes back.
func TestMobileAPIConnectionEdit(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		e := newConnectionEditFixture(t)
		created := e.answered(e.device(http.MethodPost, connectionsPath, `{"name":"Billing","base_url":"`+savedAddress+`","documentation":"Use it","token":"`+mobileSecret+`",
			"expected_revision":0,"profile_changes":[{"profile_id":"first","selected":true}]}`), http.StatusCreated)
		id, _ := created["id"].(string)
		want := map[string]any{"id": id, "name": "Billing", "base_url": savedAddress, "documentation": "Use it", "state": "connected", "token_configured": true, "revision": 1.0}
		if !apiconnections.ValidID(id) || !reflect.DeepEqual(created, want) {
			t.Fatalf("created = %v, want %v", created, want)
		}
		if got := e.store.profile("first").APIConnectionIDs; !slices.Equal(got, []string{id}) || !slices.Equal(e.store.writes, []string{"create", "first"}) {
			t.Fatalf("first has %q after %q", got, e.store.writes)
		}
		e.wantHeard("a creation", 1)
		e.wantJournal(createAction, id, "")
		path := connectionsPath + "/" + id

		// The documentation changes under the saved address and token.
		want["name"], want["documentation"], want["revision"] = "Payments", "Use it well", 2.0
		if edited := e.answered(e.device(http.MethodPut, path, `{"name":"Payments","base_url":"`+savedAddress+`","documentation":"Use it well","token":null,"expected_revision":1,
			"profile_changes":[{"profile_id":"first","selected":false},{"profile_id":"second","selected":true}]}`), http.StatusOK); !reflect.DeepEqual(edited, want) {
			t.Fatalf("edited = %v, want %v", edited, want)
		}
		if len(e.store.profile("first").APIConnectionIDs) != 0 || !slices.Equal(e.store.profile("second").APIConnectionIDs, []string{id}) {
			t.Fatalf("profiles = %+v", e.store.profiles)
		}
		e.wantHeard("an edit", 1)
		e.wantJournal(updateAction, id, "")

		want["base_url"], want["revision"] = otherAddress, 3.0
		if moved := e.answered(e.device(http.MethodPut, path, `{"name":"Payments","base_url":"`+otherAddress+`","documentation":"Use it well","token":"`+mobileSecret+`-2","expected_revision":2}`), http.StatusOK); !reflect.DeepEqual(moved, want) {
			t.Fatalf("moved = %v, want %v", moved, want)
		}
		e.wantHeard("a new address", 1)
		e.wantJournal(updateAction, id, "")

		want["state"], want["token_configured"], want["revision"] = "disconnected", false, 4.0
		if disconnected := e.answered(e.device(http.MethodDelete, path+"/token", `{"expected_revision":3}`), http.StatusOK); !reflect.DeepEqual(disconnected, want) {
			t.Fatalf("disconnected = %v, want %v", disconnected, want)
		}
		e.wantHeard("a disconnection", 1)
		e.wantJournal(disconnectAction, id, "")
		if again := e.answered(e.device(http.MethodDelete, path+"/token", `{"expected_revision":4}`), http.StatusOK); !reflect.DeepEqual(again, want) {
			t.Fatalf("disconnected again = %v, want %v", again, want)
		}
		e.wantHeard("a disconnection of nothing", 0)
		e.wantJournal(disconnectAction, id, "")

		list := e.device(http.MethodGet, connectionsPath, `null`)
		var listed struct {
			Connections []map[string]any `json:"api_connections"`
		}
		if err := json.Unmarshal(list.Body.Bytes(), &listed); err != nil || len(listed.Connections) != 1 || !reflect.DeepEqual(listed.Connections[0], want) {
			t.Fatalf("list = %s (%v)", list.Body, err)
		}
		if deleted := e.device(http.MethodDelete, path, `{"expected_revision":4}`); deleted.Code != http.StatusNoContent || deleted.Body.Len() != 0 || len(e.store.records) != 0 {
			t.Fatalf("delete = %d %s", deleted.Code, deleted.Body)
		}
		e.wantHeard("a deletion", 1)
		logged := e.logs.String()
		e.wantJournal(deleteAction, id, "")
		wantError(t, e.device(http.MethodDelete, path, `{"expected_revision":4}`), http.StatusConflict, "api_connection_conflict")
		e.wantHeard("a second deletion", 0)
		e.wantJournal(deleteAction, id, "none")

		if strings.Contains(e.seen.String(), mobileSecret) || strings.Contains(logged, mobileSecret) {
			t.Fatal("a token reached a device or the log")
		}
	})
}

// Nothing of the request is saved when a device asks for more than it may.
func TestMobileAPIConnectionEditRefusals(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		e := newConnectionEditFixture(t)
		id, path := e.saved()
		before := maps.Clone(e.store.records)
		input := func(address, more string) string {
			return `{"name":"SECRET-NAME","base_url":"` + address + `","documentation":"SECRET-DOCUMENTATION"` + more + `}`
		}
		const token = `,"token":"` + mobileSecret + `"`
		missing := connectionsPath + "/" + connectionID("f")
		for _, test := range []struct {
			name, method, path, body string
			status                   int
			code                     string
		}{
			{"create without a token", "POST", connectionsPath, input(savedAddress, ``), 400, "token_required"},
			{"create with a null token", "POST", connectionsPath, input(savedAddress, `,"token":null`), 400, "token_required"},
			{"create with an empty token", "POST", connectionsPath, input(savedAddress, `,"token":""`), 400, "invalid_api_connection"},
			{"create over http", "POST", connectionsPath, input("http://api.example/", token), 400, "invalid_api_connection"},
			{"create in Default", "POST", connectionsPath, input(savedAddress, token+`,"profile_changes":[{"profile_id":"first","selected":true},{"profile_id":"default","selected":true}]`), 403, "default_profile_read_only"},
			{"create with the whole list", "POST", connectionsPath, input(savedAddress, token+`,"profile_ids":["first"]`), 403, "mobile_option_forbidden"},
			{"create with an unknown environment", "POST", connectionsPath, input(savedAddress, token+`,"profile_changes":[{"profile_id":"gone","selected":true}]`), 400, "invalid_api_connection"},
			{"another address", "PUT", path, input(otherAddress, `,"expected_revision":1`), 400, "token_required"},
			{"another address, null token", "PUT", path, input(otherAddress, `,"token":null,"expected_revision":1`), 400, "token_required"},
			{"another path of the address", "PUT", path, input(savedAddress+"admin/", `,"expected_revision":1`), 400, "token_required"},
			{"another address of a former revision", "PUT", path, input(otherAddress, `,"expected_revision":7`), 409, "api_connection_conflict"},
			{"another address of no connection", "PUT", missing, input(otherAddress, `,"expected_revision":1`), 404, "api_connection_not_found"},
			{"out of Default", "PUT", path, input(savedAddress, `,"expected_revision":1,"profile_changes":[{"profile_id":"default","selected":false}]`), 403, "default_profile_read_only"},
			{"an empty whole list", "PUT", path, input(savedAddress, `,"expected_revision":1,"profile_ids":[]`), 403, "mobile_option_forbidden"},
			{"an unknown field", "PUT", path, input(savedAddress, `,"expected_revision":1,"state":"connected"`), 400, "invalid_json"},
			{"create without documentation", "POST", connectionsPath, `{"name":"SECRET-NAME","base_url":"` + savedAddress + `"` + token + `}`, 400, "invalid_api_connection"},
			{"create with null documentation", "POST", connectionsPath, `{"name":"SECRET-NAME","base_url":"` + savedAddress + `","documentation":null` + token + `}`, 400, "invalid_api_connection"},
			{"rename without documentation", "PUT", path, `{"name":"SECRET-NAME","base_url":"` + savedAddress + `","expected_revision":1}`, 400, "invalid_api_connection"},
			{"rename with null documentation", "PUT", path, `{"name":"SECRET-NAME","base_url":"` + savedAddress + `","documentation":null,"expected_revision":1}`, 400, "invalid_api_connection"},
			{"edit without a name", "PUT", path, `{"base_url":"` + savedAddress + `","documentation":"SECRET-DOCUMENTATION","expected_revision":1}`, 400, "invalid_api_connection"},
			{"edit without an address", "PUT", path, `{"name":"SECRET-NAME","documentation":"SECRET-DOCUMENTATION","expected_revision":1}`, 400, "invalid_api_connection"},
			{"disconnect a former revision", "DELETE", path + "/token", `{"expected_revision":7}`, 409, "api_connection_conflict"},
			{"disconnect no connection", "DELETE", missing + "/token", `{"expected_revision":1}`, 404, "api_connection_not_found"},
			{"delete no connection", "DELETE", missing, `{"expected_revision":1}`, 409, "api_connection_conflict"},
			{"delete without a revision", "DELETE", path, `{}`, 400, "invalid_api_connection"},
		} {
			result := e.device(test.method, test.path, test.body)
			if result.Code != test.status {
				t.Errorf("%s = %d %s, want %d %s", test.name, result.Code, result.Body, test.status, test.code)
				continue
			}
			wantError(t, result, test.status, test.code)
			if len(e.store.writes) != 0 || !reflect.DeepEqual(before, e.store.records) || slices.ContainsFunc(e.store.profiles, func(p environment.Profile) bool { return len(p.APIConnectionIDs) != 0 }) {
				t.Fatalf("%s wrote %q", test.name, e.store.writes)
			}
			if logged := e.logs.String(); strings.Contains(logged, "SECRET") || strings.Contains(result.Body.String(), "SECRET") {
				t.Fatalf("%s tells the request's values: %s %s", test.name, result.Body, logged)
			}
			e.wantHeard(test.name, 0)
			e.wantJournal(test.name, id, "none")
		}

		// A disconnected connection keeps the rule: its address is not the device's to move.
		e.answered(e.device(http.MethodDelete, path+"/token", `{"expected_revision":1}`), http.StatusOK)
		wantError(t, e.device(http.MethodPut, path, input(otherAddress, `,"expected_revision":2`)), http.StatusBadRequest, "token_required")

		// The browser keeps its own rules: an address without its token, the whole
		// list, Default, and the answer with every field.
		browser := e.browserSends(http.MethodPut, path, input(otherAddress, `,"expected_revision":2,"profile_ids":["default"]`))
		if moved := e.answered(browser, http.StatusOK); moved["base_url"] != otherAddress || moved["created_at"] == nil || !slices.Equal(e.store.profile(environment.DefaultProfileID).APIConnectionIDs, []string{id}) {
			t.Fatalf("browser = %v", moved)
		}
		wantError(t, e.browserSends(http.MethodPost, connectionsPath, input(savedAddress, ``)), http.StatusBadRequest, "invalid_api_connection")
	})
}

// An empty documentation erases the saved one, for a device and the browser
// alike. The browser may leave the field out for that, as before.
func TestAPIConnectionDocumentationIsErased(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		e := newConnectionEditFixture(t)
		for name, test := range map[string]struct {
			send  func(method, path, body string) *httptest.ResponseRecorder
			field string
		}{
			"device, empty":   {e.device, `,"documentation":""`},
			"browser, empty":  {e.browserSends, `,"documentation":""`},
			"browser, absent": {e.browserSends, ``},
			"browser, null":   {e.browserSends, `,"documentation":null`},
		} {
			id, path := e.saved()
			if e.store.records[id].Documentation != "Use it" {
				t.Fatalf("saved = %+v", e.store.records[id])
			}
			edited := e.answered(test.send(http.MethodPut, path, `{"name":"Renamed","base_url":"`+savedAddress+`","expected_revision":1`+test.field+`}`), http.StatusOK)
			if stored := e.store.records[id]; edited["documentation"] != "" || stored.Documentation != "" || stored.Name != "Renamed" || stored.Revision != 2 {
				t.Errorf("%s: answer %v, stored %+v", name, edited, stored)
			}
		}
	})
}

// The address is compared with the revision the write replaces. A change that
// comes between the comparison and the write wins, and the token stays with it.
func TestMobileAPIConnectionEditLosesToAnotherAddress(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		e := newConnectionEditFixture(t)
		id, path := e.saved()
		e.store.before["update"] = func() {
			moved := e.store.records[id]
			moved.BaseURL, moved.Revision = otherAddress, moved.Revision+1
			e.store.records[id] = moved
		}
		wantError(t, e.device(http.MethodPut, path, `{"name":"Billing","base_url":"`+savedAddress+`","documentation":"","expected_revision":1}`), http.StatusConflict, "api_connection_conflict")
		if got := e.store.records[id]; got.BaseURL != otherAddress || got.Revision != 2 {
			t.Fatalf("stored = %+v", got)
		}
		e.wantHeard("a lost edit", 0)
		e.wantJournal(updateAction, id, "none")
	})
}

// A device is checked before every write. What was saved before its sign-in
// ended stays, and its line says that the rest is not.
func TestMobileAPIConnectionEditOfARevokedDevice(t *testing.T) {
	const edit = `{"name":"Edited","base_url":"` + savedAddress + `","documentation":"","expected_revision":1,
		"profile_changes":[{"profile_id":"first","selected":true},{"profile_id":"second","selected":true}]}`
	type step struct {
		name, method, suffix, body, action string
		moment                             func(*connectionEditFixture, *http.Request, func())
		writes                             []string
		outcome                            string
	}
	body := func(_ *connectionEditFixture, r *http.Request, end func()) {
		r.Body = io.NopCloser(&endedBody{r.Body, end})
	}
	after := func(write string) func(*connectionEditFixture, *http.Request, func()) {
		return func(e *connectionEditFixture, _ *http.Request, end func()) { e.store.after[write] = end }
	}
	// Another client changes the profile, so the assignment is tried again.
	retried := func(e *connectionEditFixture, _ *http.Request, end func()) {
		e.store.before["first"] = func() {
			e.store.profile("first").APIConnectionsRevision++
			end()
		}
	}
	for _, test := range []step{
		{"edit, body", "PUT", "", edit, updateAction, body, nil, "none"},
		{"disconnect, body", "DELETE", "/token", `{"expected_revision":1}`, disconnectAction, body, nil, "none"},
		{"delete, body", "DELETE", "", `{"expected_revision":1}`, deleteAction, body, nil, "none"},
		{"before the environments", "PUT", "", edit, updateAction, after("update"), []string{"update"}, "partial"},
		{"between the environments", "PUT", "", edit, updateAction, after("first"), []string{"update", "first"}, "partial"},
		{"before a repeated write", "PUT", "", edit, updateAction, retried, []string{"update"}, "partial"},
	} {
		for _, unavailable := range []bool{false, true} {
			name := test.name
			if unavailable {
				name += ", the check fails"
			}
			t.Run(name, func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					e := newConnectionEditFixture(t)
					id, path := e.saved()
					ended := false
					request := jsonRequest(test.method, path+test.suffix, json.RawMessage(test.body))
					test.moment(e, request, func() {
						ended = true
						if !unavailable {
							e.revoke()
							return
						}
						e.mobileHTTPFixture.store.mu.Lock()
						e.mobileHTTPFixture.store.deviceReadErr = errors.New("the store is down")
						e.mobileHTTPFixture.store.mu.Unlock()
					})
					result := e.send(request)
					if !ended {
						t.Fatalf("the moment never came: %d %s", result.Code, result.Body)
					}
					switch {
					case !unavailable:
						wantMobile401(t, result, "revoked")
					case len(test.writes) != 0:
						wantError(t, result, http.StatusServiceUnavailable, "api_assignment_failed")
					case result.Code != http.StatusServiceUnavailable:
						t.Fatalf("answer = %d %s", result.Code, result.Body)
					}
					if !slices.Equal(e.store.writes, test.writes) {
						t.Fatalf("wrote %q, want %q", e.store.writes, test.writes)
					}
					outcome := test.outcome
					if unavailable && outcome == "none" {
						outcome = "unconfirmed"
					}
					e.wantJournal(test.action, id, outcome)
				})
			})
		}
	}
}

// A revoked device that has read its body creates nothing.
func TestMobileAPIConnectionCreationOfARevokedDevice(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		e := newConnectionEditFixture(t)
		request := jsonRequest(http.MethodPost, connectionsPath, json.RawMessage(`{"name":"New","base_url":"`+savedAddress+`","documentation":"","token":"`+mobileSecret+`"}`))
		request.Body = io.NopCloser(&endedBody{request.Body, e.revoke})
		wantMobile401(t, e.send(request), "revoked")
		if len(e.store.records) != 0 {
			t.Fatal("a revoked device created a connection")
		}
		e.wantJournal(createAction, "", "none")
	})
}

// A write whose answer was lost is one event, one answer that tells nothing of
// the cause and one line with the id, a created one's too. It is not repeated.
func TestMobileAPIConnectionEditWithAnUnknownResult(t *testing.T) {
	lost := &writeoutcome.UnconfirmedError{Err: errors.New("lost " + mobileSecret)}
	const edit = `{"name":"Edited","base_url":"` + savedAddress + `","documentation":"","expected_revision":1,"profile_changes":[{"profile_id":"first","selected":true},{"profile_id":"second","selected":true}]}`
	for name, test := range map[string]struct {
		method, suffix, body, action, fails string
		err                                 error
		status                              int
		code, outcome                       string
		heard                               int
		writes                              []string
	}{
		"edit":                     {"PUT", "", edit, updateAction, "update", lost, 503, "api_connections_unavailable", "unconfirmed", 1, nil},
		"disconnect":               {"DELETE", "/token", `{"expected_revision":1}`, disconnectAction, "update", lost, 503, "api_connections_unavailable", "unconfirmed", 1, nil},
		"delete":                   {"DELETE", "", `{"expected_revision":1}`, deleteAction, "delete", lost, 503, "api_connections_unavailable", "unconfirmed", 1, nil},
		"environment":              {"PUT", "", edit, updateAction, "second", lost, 503, "api_assignment_failed", "partial", 1, []string{"update", "first"}},
		"environment in conflict":  {"PUT", "", edit, updateAction, "first", environment.ErrProfileConflict, 409, "api_assignment_failed", "partial", 1, []string{"update"}},
		"environment over a limit": {"PUT", "", edit, updateAction, "first", apiconnections.ErrInvalid, 400, "api_assignment_failed", "partial", 1, []string{"update"}},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				e := newConnectionEditFixture(t)
				id, path := e.saved()
				e.store.fails[test.fails] = test.err
				result := e.device(test.method, path+test.suffix, test.body)
				wantError(t, result, test.status, test.code)
				if !slices.Equal(e.store.writes, test.writes) {
					t.Fatalf("wrote %q, want %q", e.store.writes, test.writes)
				}
				if strings.Contains(result.Body.String(), mobileSecret) || strings.Contains(e.logs.String(), mobileSecret) || strings.Contains(e.logs.String(), "Edited") {
					t.Fatalf("the cause or a name was told: %s %s", result.Body, &e.logs)
				}
				if traces := strings.Count(e.logs.String(), `"event":"api_operation_failed"`); (traces == 1) != (test.status == 503) {
					t.Fatalf("%d traces of the failure: %s", traces, &e.logs)
				}
				e.wantHeard(name, test.heard)
				e.wantJournal(test.action, id, test.outcome)
			})
		})
	}

	// The id of a creation is not in the answer, so the line alone has it.
	for name, test := range map[string]struct {
		fails, code, outcome string
	}{
		"create":              {"create", "api_connections_unavailable", "unconfirmed"},
		"create, environment": {"first", "api_assignment_failed", "partial"},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				e := newConnectionEditFixture(t)
				e.store.fails[test.fails] = lost
				created := ""
				wantError(t, e.device(http.MethodPost, connectionsPath, `{"name":"New","base_url":"`+savedAddress+`","documentation":"","token":"`+mobileSecret+`","profile_changes":[{"profile_id":"first","selected":true}]}`), http.StatusServiceUnavailable, test.code)
				for line := range strings.Lines(e.logs.String()) {
					var record map[string]any
					if json.Unmarshal([]byte(line), &record) == nil && record["event"] == "api_connection_created" {
						created, _ = record["api_connection_id"].(string)
					}
				}
				if !apiconnections.ValidID(created) {
					t.Fatalf("the creation left no id: %s", &e.logs)
				}
				e.wantHeard(name, 1)
				e.wantJournal(createAction, created, test.outcome)
			})
		})
	}
}
