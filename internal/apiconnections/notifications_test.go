package apiconnections

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"net/http"
	"strings"
	"testing"

	"github.com/koltsovdev/pandbox/internal/writeoutcome"
)

// failingRepository refuses every write with err.
type failingRepository struct {
	*memoryRepository
	err error
}

func (r *failingRepository) CreateAPIConnection(ctx context.Context, c Connection) error {
	if r.err != nil {
		return r.err
	}
	return r.memoryRepository.CreateAPIConnection(ctx, c)
}
func (r *failingRepository) UpdateAPIConnectionCAS(ctx context.Context, c Connection, revision int64) error {
	if r.err != nil {
		return r.err
	}
	return r.memoryRepository.UpdateAPIConnectionCAS(ctx, c, revision)
}
func (r *failingRepository) DeleteAPIConnectionCAS(ctx context.Context, id string, revision int64) error {
	if r.err != nil {
		return r.err
	}
	return r.memoryRepository.DeleteAPIConnectionCAS(ctx, id, revision)
}

func notedService(t *testing.T) (service *Service, store *failingRepository, saved, observed *int) {
	t.Helper()
	service, memory := fixtureService(t)
	store = &failingRepository{memoryRepository: memory}
	service.store = store
	saved, observed = new(int), new(int)
	service.SetNotifiers(func() { *saved++ }, func() { *observed++ })
	return service, store, saved, observed
}

func TestEveryWriteIsToldAlsoAnUnconfirmedOne(t *testing.T) {
	const token, documentation = "token-canary", "documentation-canary"
	writes := map[string]func(*Service, Connection) error{
		"api_connection_created": func(s *Service, c Connection) error {
			_, err := s.Save(t.Context(), Browser(), "", Input{Name: "name-canary", BaseURL: c.BaseURL, Documentation: documentation, Token: new(token)})
			return err
		},
		"api_connection_updated": func(s *Service, c Connection) error {
			_, err := s.Save(t.Context(), Browser(), c.ID, Input{Name: "name-canary", BaseURL: c.BaseURL, Documentation: documentation, ExpectedRevision: c.Revision})
			return err
		},
		"api_connection_disconnected": func(s *Service, c Connection) error {
			_, err := s.Disconnect(t.Context(), Browser(), c.ID, c.Revision)
			return err
		},
		"api_connection_deleted": func(s *Service, c Connection) error { return s.Delete(t.Context(), Browser(), c.ID, c.Revision) },
	}
	lost := errors.New("the answer never came: " + token)
	for event, write := range writes {
		for name, test := range map[string]struct {
			err     error
			heard   int
			outcome string
		}{
			"saved":       {nil, 1, event},
			"unconfirmed": {&writeoutcome.UnconfirmedError{Err: lost}, 1, `"outcome":"unconfirmed"`},
			"refused":     {lost, 0, ""},
			"conflict":    {ErrConflict, 0, ""},
		} {
			service, store, saved, observed := notedService(t)
			connection := savedConnection(t, service, "https://api.example/")
			var logs bytes.Buffer
			service.logger = slog.New(slog.NewJSONHandler(&logs, nil))
			*saved, store.err = 0, test.err
			if err := write(service, connection); !errors.Is(err, test.err) {
				t.Fatalf("%s %s = %v", event, name, err)
			}
			if *saved != test.heard || *observed != 0 {
				t.Errorf("%s %s: told %d times of a write, %d of a problem", event, name, *saved, *observed)
			}
			line := logs.String()
			if test.outcome == "" && line != "" || !strings.Contains(line, test.outcome) || test.heard == 1 && !strings.Contains(line, event) {
				t.Errorf("%s %s logged %q", event, name, line)
			}
			if strings.Contains(line, "canary") || strings.Contains(line, "api.example") {
				t.Errorf("%s %s logged content: %s", event, name, line)
			}
		}
	}

	// A connection without a token has nothing to disconnect: nothing is written.
	service, _, saved, _ := notedService(t)
	connection := savedConnection(t, service, "https://api.example/")
	connection, err := service.Disconnect(t.Context(), Browser(), connection.ID, connection.Revision)
	if err != nil {
		t.Fatal(err)
	}
	*saved = 0
	if _, err := service.Disconnect(t.Context(), Browser(), connection.ID, connection.Revision); err != nil || *saved != 0 {
		t.Fatalf("a second disconnect = %v, told %d times", err, *saved)
	}
}

func TestAProblemIsToldWhenItChanges(t *testing.T) {
	service, _, saved, observed := notedService(t)
	// A receiver may read the connections, so it is called without the lock.
	service.observed = func() {
		*observed++
		if _, err := service.List(t.Context()); err != nil {
			t.Error(err)
		}
	}
	connection := savedConnection(t, service, "https://api.example/")
	*saved = 0
	answered := func(status int) Response { return Response{Outcome: "upstream_response", Status: status} }
	step := func(name string, c Connection, response Response, want int, problem string) {
		t.Helper()
		*observed = 0
		service.observeResponse(c, response)
		all, err := service.List(t.Context())
		if err != nil || len(all) != 1 || all[0].Problem != problem || *observed != want {
			t.Fatalf("%s: %+v (%v), told %d times, want %d", name, all, err, *observed, want)
		}
	}
	step("no problem yet", connection, answered(http.StatusOK), 0, "")
	step("found", connection, answered(http.StatusTooManyRequests), 1, "upstream_rate_limited")
	step("the same", connection, answered(http.StatusTooManyRequests), 0, "upstream_rate_limited")
	step("another", connection, answered(http.StatusForbidden), 1, "upstream_authentication_failed")
	step("an answer that says nothing", connection, answered(http.StatusNotFound), 0, "upstream_authentication_failed")
	step("cleared", connection, answered(http.StatusOK), 1, "")
	step("still clear", connection, answered(http.StatusOK), 0, "")

	// An edit hides the problem of the former revision, and its own event says so.
	step("found again", connection, answered(http.StatusForbidden), 1, "upstream_authentication_failed")
	edited, err := service.Save(t.Context(), Browser(), connection.ID, Input{Name: "Edited", BaseURL: connection.BaseURL, ExpectedRevision: connection.Revision})
	if err != nil || *saved != 1 {
		t.Fatalf("edit = %v, told %d times", err, *saved)
	}
	step("the edited one works", edited, answered(http.StatusOK), 0, "")
	step("the edited one fails alike", edited, answered(http.StatusForbidden), 1, "upstream_authentication_failed")
	step("a late answer to the former revision", connection, answered(http.StatusOK), 0, "upstream_authentication_failed")

	*saved, *observed = 0, 0
	if err := service.Delete(t.Context(), Browser(), edited.ID, edited.Revision); err != nil || *saved != 1 || *observed != 0 {
		t.Fatalf("delete = %v, told %d times of it and %d of its problem", err, *saved, *observed)
	}
}
