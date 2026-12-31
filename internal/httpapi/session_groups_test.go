package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"testing/synctest"

	"github.com/koltsovdev/pandbox/internal/auth"
	"github.com/koltsovdev/pandbox/internal/installation"
	"github.com/koltsovdev/pandbox/internal/workspace"
)

const (
	groupsPath   = "/v1/settings/session-groups"
	groupID      = "0b8f6c1e-5a57-4d0c-9d0e-0f5f3d1c2a11"
	otherGroupID = "0b8f6c1e-5a57-4d0c-9d0e-0f5f3d1c2a12"
)

type groupsFixture struct {
	settings  installation.SessionGroupSettings
	ids       []string
	readErr   error
	afterRead func()
}

func (s *groupsFixture) LoadSessionGroups(_ context.Context, _ string) (installation.SessionGroupSettings, error) {
	return s.settings, nil
}

func (s *groupsFixture) GroupableSessionIDs(_ context.Context, owner string) ([]string, error) {
	if owner != auth.OwnerID {
		return nil, errors.New("unexpected owner")
	}
	if s.afterRead != nil {
		s.afterRead()
	}
	return s.ids, s.readErr
}

func (s *groupsFixture) SaveSessionGroups(_ context.Context, _ string, revision int64, groups []installation.SessionGroup) (installation.SessionGroupSettings, error) {
	if revision != s.settings.Revision {
		return installation.SessionGroupSettings{}, installation.ErrSessionGroupsConflict
	}
	s.settings = installation.SessionGroupSettings{Revision: revision + 1, Groups: groups}
	return s.settings, nil
}

func putGroups(revision int, groups []installation.SessionGroup) *http.Request {
	return jsonRequest("PUT", groupsPath, map[string]any{"expected_revision": revision, "groups": groups})
}

func TestSessionGroups(t *testing.T) {
	store := &groupsFixture{settings: installation.SessionGroupSettings{Groups: []installation.SessionGroup{}}, ids: []string{"first", "deleting"}}
	f := newMobileHTTPFixture(t, true, func(cfg *HandlerConfig) { cfg.SessionGroups = store })
	token := f.signIn()
	read := func() *http.Request { return withBearer(httptest.NewRequest("GET", groupsPath, nil), token) }
	check := func(req *http.Request, revision int64, groups []installation.SessionGroup) {
		t.Helper()
		response := f.serve(req)
		var got installation.SessionGroupSettings
		if response.Code != 200 || json.Unmarshal(response.Body.Bytes(), &got) != nil || got.Revision != revision || !reflect.DeepEqual(got.Groups, groups) {
			t.Fatalf("%s got %d %s, want revision %d groups %+v", req.Method, response.Code, response.Body, revision, groups)
		}
	}
	empty := []installation.SessionGroup{}
	check(read(), 0, empty)
	input := []installation.SessionGroup{
		{ID: otherGroupID, Name: "  Work ", SessionIDs: []string{"missing", "first", "deleting"}},
		{ID: groupID, Name: "Work", SessionIDs: []string{"foreign"}},
	}
	want := []installation.SessionGroup{
		{ID: otherGroupID, Name: "Work", SessionIDs: []string{"first", "deleting"}},
		{ID: groupID, Name: "Work", SessionIDs: []string{}},
	}
	wantError(t, f.serve(withBrowser(putGroups(0, input), f.browser, false)), 403, "origin_forbidden")
	check(withBrowser(putGroups(0, input), f.browser, true), 1, want)
	check(read(), 1, want)
	wantError(t, f.serve(withBearer(putGroups(0, empty), token)), 409, "revision_conflict")

	store.ids = []string{"deleting"}
	want[0].SessionIDs = []string{"deleting"}
	check(read(), 1, want)
	if !reflect.DeepEqual(store.settings.Groups[0].SessionIDs, []string{"first", "deleting"}) {
		t.Fatal("GET changed stored membership")
	}
	store.readErr = errors.New("sessions unavailable")
	wantError(t, f.serve(read()), 503, "session_groups_unavailable")
	wantError(t, f.serve(withBearer(putGroups(1, input), token)), 503, "session_groups_unavailable")
	store.readErr = nil
	check(withBearer(putGroups(1, empty), token), 2, empty)
	check(withBrowser(httptest.NewRequest("GET", groupsPath, nil), f.browser, false), 2, empty)

	store.afterRead = func() {
		if err := f.service.RevokeMobileDevice(t.Context(), auth.OwnerID, deviceID(token)); err != nil {
			t.Fatal(err)
		}
	}
	wantMobile401(t, f.serve(withBearer(putGroups(2, input), token)), "revoked")
	if store.settings.Revision != 2 {
		t.Fatal("revoked device changed groups")
	}
}

func TestSessionGroupValidation(t *testing.T) {
	store := &groupsFixture{}
	f := newMobileHTTPFixture(t, true, func(cfg *HandlerConfig) { cfg.SessionGroups = store })
	token := f.signIn()
	reject := func(req *http.Request) {
		t.Helper()
		wantError(t, f.serve(withBearer(req, token)), 400, "invalid_groups")
	}
	reject(jsonRequest("PUT", groupsPath, map[string]any{"groups": []string{}}))
	reject(putGroups(-1, []installation.SessionGroup{}))
	reject(putGroups(0, nil))
	group := installation.SessionGroup{ID: groupID, Name: "Work", SessionIDs: []string{"one"}}
	for _, bad := range []installation.SessionGroup{
		{ID: "invalid", Name: "Work", SessionIDs: []string{}},
		{ID: strings.ToUpper(groupID), Name: "Work", SessionIDs: []string{}},
		{ID: otherGroupID, Name: "  ", SessionIDs: []string{}},
		{ID: otherGroupID, Name: strings.Repeat("ø", 81), SessionIDs: []string{}},
		{ID: otherGroupID, Name: "Work"},
		{ID: groupID, Name: "More", SessionIDs: []string{}},
		{ID: otherGroupID, Name: "More", SessionIDs: []string{"one"}},
		{ID: otherGroupID, Name: "More", SessionIDs: []string{"two", "two"}},
	} {
		reject(putGroups(0, []installation.SessionGroup{group, bad}))
	}
	groups := make([]installation.SessionGroup, 51)
	for i := range groups {
		groups[i] = installation.SessionGroup{ID: fmt.Sprintf("00000000-0000-4000-8000-%012d", i), Name: strings.Repeat("ø", 80), SessionIDs: []string{}}
	}
	reject(putGroups(0, groups))
	groups = groups[:50]
	for i := range 1000 {
		groups[0].SessionIDs = append(groups[0].SessionIDs, fmt.Sprintf("%024d", i))
	}
	groups[1].SessionIDs = []string{"extra"}
	reject(putGroups(0, groups))
	groups[1].SessionIDs = []string{}
	if response := f.serve(withBearer(putGroups(0, groups), token)); response.Code != 200 {
		t.Fatal(response.Body)
	}
}

func TestSessionGroupSignalsReachOnlyTheSavingOwner(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		manager, err := workspace.NewManager(t.Context(), &mobileWorkspaceSource{}, workspace.DefaultConfig())
		if err != nil {
			t.Fatal(err)
		}
		defer manager.Close()
		f := newMobileHTTPFixture(t, true, func(cfg *HandlerConfig) {
			cfg.SessionGroups, cfg.Workspace = &groupsFixture{}, manager
		})
		token := f.signIn()
		browser, err := manager.Subscribe(t.Context(), auth.OwnerID)
		if err != nil {
			t.Fatal(err)
		}
		defer browser.Close()
		device, err := manager.SubscribeMobile(t.Context(), auth.OwnerID, deviceID(token))
		if err != nil {
			t.Fatal(err)
		}
		defer device.Close()
		other, err := manager.SubscribeMobile(t.Context(), "other", "other-device")
		if err != nil {
			t.Fatal(err)
		}
		defer other.Close()
		empty := []installation.SessionGroup{}
		for _, req := range []*http.Request{withBrowser(putGroups(0, empty), f.browser, true), withBearer(putGroups(1, empty), token)} {
			if response := f.serve(req); response.Code != 200 {
				t.Fatal(response.Body)
			}
		}
		wantError(t, f.serve(withBearer(putGroups(1, empty), token)), 409, "revision_conflict")

		// Read queued frames only, including the snapshots.
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		for _, sub := range []*workspace.Subscription{browser, device, other} {
			count := 0
			for {
				frame, err := sub.NextFrame(ctx)
				if err != nil {
					break
				}
				if frame.Kind != "session_groups" {
					continue
				}
				count++
				var got deviceFrame
				if sub == other || json.Unmarshal(frame.Payload, &got) != nil || got.Type != "resource.upsert" || got.Kind != "session_groups" || got.ID != "owner" || string(got.Data) != fmt.Sprintf(`{"revision":%d}`, count) {
					t.Fatalf("unexpected group signal %s", frame.Payload)
				}
			}
			if sub != other && count != 2 {
				t.Fatalf("got %d group signals, want 2", count)
			}
		}
	})
}
