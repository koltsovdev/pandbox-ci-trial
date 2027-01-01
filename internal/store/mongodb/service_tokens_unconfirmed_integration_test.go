//go:build integration

package mongodb

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/koltsovdev/pandbox/internal/auth"
	"github.com/koltsovdev/pandbox/internal/writeoutcome"
	"go.mongodb.org/mongo-driver/v2/event"
)

// Issuing and revoking a service token tell a write whose answer never came
// from one that was not attempted: only the first is told of.
func TestServiceTokenWritesTellAnUnconfirmedOne(t *testing.T) {
	store, _ := providerMongoStore(t)
	var end context.CancelFunc
	interrupted := storeWith(t, store, "interrupted-service-token", &event.CommandMonitor{Started: func(_ context.Context, e *event.CommandStartedEvent) {
		if slices.Contains([]string{"insert", "update"}, e.CommandName) && end != nil {
			end()
		}
	}})
	fencedCtx, fence := context.WithCancel(t.Context())
	fence()
	fenced := storeWith(t, store, "fenced-service-token", nil)
	fenced.mutationCtx = fencedCtx

	heard := 0
	service := func(s *Store) *auth.Service {
		service, err := auth.NewService(s)
		if err != nil {
			t.Fatal(err)
		}
		service.SetServiceTokenNotifier(func() { heard++ })
		return service
	}
	token, raw, err := service(store).CreateServiceToken(t.Context(), "automation", []string{"sessions:read"})
	if err != nil || heard != 1 {
		t.Fatalf("issue = %v, heard %d times", err, heard)
	}
	for name, write := range map[string]func(context.Context, *Store) error{
		"issue": func(ctx context.Context, s *Store) error {
			_, _, err := service(s).CreateServiceToken(ctx, "another", []string{"sessions:read"})
			return err
		},
		"revoke": func(ctx context.Context, s *Store) error { return service(s).RevokeServiceToken(ctx, token.ID) },
	} {
		t.Run(name, func(t *testing.T) {
			heard = 0
			if err := write(t.Context(), fenced); err == nil || writeoutcome.MayHaveSaved(err) || heard != 0 {
				t.Fatalf("fenced store = %v, heard %d times", err, heard)
			}
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			end = cancel
			if err := write(ctx, interrupted); !errors.Is(err, context.Canceled) || !writeoutcome.MayHaveSaved(err) || heard != 1 {
				t.Fatalf("interrupted write = %v, heard %d times", err, heard)
			}
		})
	}

	// A revocation holds at once, and one that is repeated or names no token is
	// no failure and keeps the first time.
	revoke := func(id string) {
		t.Helper()
		if err := service(store).RevokeServiceToken(t.Context(), id); err != nil {
			t.Fatal(err)
		}
	}
	revokedAt := func() time.Time {
		t.Helper()
		tokens, err := service(store).ListServiceTokens(t.Context())
		index := slices.IndexFunc(tokens, func(saved auth.ServiceToken) bool { return saved.ID == token.ID })
		if err != nil || index < 0 || tokens[index].RevokedAt == nil {
			t.Fatalf("tokens = %+v (%v)", tokens, err)
		}
		return *tokens[index].RevokedAt
	}
	revoke(token.ID)
	first := revokedAt()
	if _, err := service(store).AuthenticateService(t.Context(), raw, "sessions:read"); !errors.Is(err, auth.ErrInvalidCredentials) {
		t.Fatalf("a revoked token = %v", err)
	}
	time.Sleep(5 * time.Millisecond)
	revoke(token.ID)
	revoke("none")
	if again := revokedAt(); !again.Equal(first) {
		t.Fatalf("revoked at %s, then %s", first, again)
	}
}
