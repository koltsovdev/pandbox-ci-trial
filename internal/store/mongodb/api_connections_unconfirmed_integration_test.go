//go:build integration

package mongodb

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"slices"
	"testing"

	"github.com/koltsovdev/pandbox/internal/apiconnections"
	"github.com/koltsovdev/pandbox/internal/cryptoutil"
	"github.com/koltsovdev/pandbox/internal/environment"
	"github.com/koltsovdev/pandbox/internal/writeoutcome"
	"go.mongodb.org/mongo-driver/v2/event"
)

// The writers of API connections and of their assignments tell a write whose
// answer never came from a refusal: only the first may have been saved, and
// only the first is told of.
func TestAPIConnectionWritesTellAnUnconfirmedOne(t *testing.T) {
	store, _ := providerMongoStore(t)
	var end context.CancelFunc
	interrupted := storeWith(t, store, "interrupted-api-connection", &event.CommandMonitor{Started: func(_ context.Context, e *event.CommandStartedEvent) {
		if slices.Contains([]string{"insert", "update", "delete", "findAndModify"}, e.CommandName) && end != nil {
			end()
		}
	}})
	fencedCtx, fence := context.WithCancel(t.Context())
	fence()
	fenced := storeWith(t, store, "fenced-api-connection", nil)
	fenced.mutationCtx = fencedCtx

	cipher, err := cryptoutil.NewAEAD(bytes.Repeat([]byte{1}, 32))
	if err != nil {
		t.Fatal(err)
	}
	heard := 0
	service := func(s *Store) *apiconnections.Service {
		service := apiconnections.NewService(s, cipher, slog.New(slog.NewJSONHandler(io.Discard, nil)))
		service.SetNotifiers(func() { heard++ }, func() {})
		return service
	}
	input := apiconnections.Input{Name: "Example", BaseURL: "https://api.example/", Token: new("token")}
	edit := func(c apiconnections.Connection) apiconnections.Input {
		input := input
		input.ExpectedRevision = c.Revision
		return input
	}
	for name, test := range map[string]struct {
		write func(context.Context, *Store, apiconnections.Connection) error
		heard int
		stale error
	}{
		"create": {func(ctx context.Context, s *Store, _ apiconnections.Connection) error {
			_, err := service(s).Save(ctx, apiconnections.Browser(), "", input)
			return err
		}, 1, nil},
		"edit": {func(ctx context.Context, s *Store, c apiconnections.Connection) error {
			_, err := service(s).Save(ctx, apiconnections.Browser(), c.ID, edit(c))
			return err
		}, 1, apiconnections.ErrConflict},
		"disconnect": {func(ctx context.Context, s *Store, c apiconnections.Connection) error {
			_, err := service(s).Disconnect(ctx, apiconnections.Browser(), c.ID, c.Revision)
			return err
		}, 1, apiconnections.ErrConflict},
		"delete": {func(ctx context.Context, s *Store, c apiconnections.Connection) error {
			return service(s).Delete(ctx, apiconnections.Browser(), c.ID, c.Revision)
		}, 1, apiconnections.ErrConflict},
		// The handler tells of an assignment.
		"assign": {func(ctx context.Context, s *Store, c apiconnections.Connection) error {
			_, err := s.UpdateProfileAPIConnectionsCAS(ctx, "owner", environment.DefaultProfileID, c.Revision-1, []string{c.ID})
			return err
		}, 0, environment.ErrProfileConflict},
	} {
		t.Run(name, func(t *testing.T) {
			connection, err := service(store).Save(t.Context(), apiconnections.Browser(), "", input)
			if err != nil {
				t.Fatal(err)
			}
			if test.stale != nil {
				stale := connection
				stale.Revision += 7
				heard = 0
				if err := test.write(t.Context(), store, stale); !errors.Is(err, test.stale) || writeoutcome.MayHaveSaved(err) || heard != 0 {
					t.Fatalf("stale revision = %v, heard %d times", err, heard)
				}
			}
			heard = 0
			if err := test.write(t.Context(), fenced, connection); err == nil || writeoutcome.MayHaveSaved(err) || heard != 0 {
				t.Fatalf("fenced store = %v, heard %d times", err, heard)
			}
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			end = cancel
			if err := test.write(ctx, interrupted, connection); !errors.Is(err, context.Canceled) || !writeoutcome.MayHaveSaved(err) || heard != test.heard {
				t.Fatalf("interrupted write = %v, heard %d times", err, heard)
			}
		})
	}
}
