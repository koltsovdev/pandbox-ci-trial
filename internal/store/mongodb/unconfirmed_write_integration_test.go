//go:build integration

package mongodb

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/koltsovdev/pandbox/internal/auth"
	"github.com/koltsovdev/pandbox/internal/installation"
	"github.com/koltsovdev/pandbox/internal/recap"
	"github.com/koltsovdev/pandbox/internal/session"
	"github.com/koltsovdev/pandbox/internal/writeoutcome"
	"go.mongodb.org/mongo-driver/v2/event"
)

// The writers of the Account page tell a write whose answer never came from a
// refusal: only the first may have been saved.
func TestAccountSettingWritesTellAnUnconfirmedOne(t *testing.T) {
	store, _ := providerMongoStore(t)
	if _, err := store.InstallationID(t.Context()); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC().Truncate(time.Millisecond)
	owner := auth.Owner{ID: auth.OwnerID, Username: "owner", PasswordHash: "hash", SetupState: auth.SetupActive, SessionVersion: 1, Revision: 1, CreatedAt: now, UpdatedAt: now}
	if err := store.CreateOwner(t.Context(), owner); err != nil {
		t.Fatal(err)
	}
	// The request ends as the driver sends its write.
	var end context.CancelFunc
	interrupted := storeWith(t, store, "interrupted-write", &event.CommandMonitor{Started: func(_ context.Context, e *event.CommandStartedEvent) {
		if e.CommandName == "update" && end != nil {
			end()
		}
	}})
	fencedCtx, fence := context.WithCancel(t.Context())
	fence()
	fenced := storeWith(t, store, "fenced-write", nil)
	fenced.mutationCtx = fencedCtx

	const stale = 7
	for name, test := range map[string]struct {
		save     func(*Store, context.Context, int64) error
		conflict error
	}{
		"updates": {func(s *Store, ctx context.Context, expected int64) error {
			_, err := s.SaveReleaseUpdatePreference(ctx, auth.OwnerID, expected, false)
			return err
		}, installation.ErrReleaseUpdatePreferenceConflict},
		"time zone": {func(s *Store, ctx context.Context, expected int64) error {
			_, err := s.SaveTimeZone(ctx, auth.OwnerID, expected, "UTC")
			return err
		}, installation.ErrTimeZoneConflict},
		"recap": {func(s *Store, ctx context.Context, expected int64) error {
			_, err := s.SaveRecapDefault(ctx, auth.OwnerID, expected, true)
			return err
		}, recap.ErrRevisionConflict},
		"names": {func(s *Store, ctx context.Context, expected int64) error {
			_, err := s.SaveSandboxNames(ctx, auth.OwnerID, expected, "space")
			return err
		}, session.ErrNameSettingConflict},
		"git identity": {func(s *Store, ctx context.Context, expected int64) error {
			_, err := s.SaveGitIdentity(ctx, auth.OwnerID, expected, "Name", "name@example.com")
			return err
		}, installation.ErrGitIdentityConflict},
		"theme": {func(s *Store, ctx context.Context, expected int64) error {
			_, err := s.SaveTheme(ctx, auth.OwnerID, expected, installation.LightTheme, installation.SandboxNameText)
			return err
		}, installation.ErrThemeConflict},
	} {
		t.Run(name, func(t *testing.T) {
			if err := test.save(store, t.Context(), stale); !errors.Is(err, test.conflict) || writeoutcome.MayHaveSaved(err) {
				t.Fatalf("stale revision = %v", err)
			}
			if err := test.save(fenced, t.Context(), 0); err == nil || writeoutcome.MayHaveSaved(err) {
				t.Fatalf("fenced store = %v", err)
			}
			ctx, cancel := context.WithCancel(t.Context())
			end = cancel
			if err := test.save(interrupted, ctx, 0); err == nil || !writeoutcome.MayHaveSaved(err) || !errors.Is(err, context.Canceled) {
				t.Fatalf("interrupted write = %v", err)
			}
		})
	}

	// A theme without a style is read first: a failed read is no write.
	ended, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := store.SaveTheme(ended, auth.OwnerID, 1, installation.DarkTheme, ""); err == nil || writeoutcome.MayHaveSaved(err) {
		t.Fatalf("failed read = %v", err)
	}

	// The last-tab choice through the service that tells the devices.
	heard := 0
	service := func(s *Store) *auth.Service {
		service, err := auth.NewService(s)
		if err != nil {
			t.Fatal(err)
		}
		service.SetAccountNotifier(func(string) { heard++ })
		return service
	}
	if err := service(fenced).SetDeleteOnLastTab(t.Context(), auth.OwnerID, nil, true); err == nil || heard != 0 {
		t.Fatalf("fenced choice = %v, heard %d times", err, heard)
	}
	revision, err := service(store).ClosePreferenceRevision(t.Context(), auth.OwnerID)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	end = cancel
	if err := service(interrupted).RememberClose(ctx, auth.OwnerID, revision); !errors.Is(err, context.Canceled) || heard != 1 {
		t.Fatalf("interrupted answer = %v, heard %d times", err, heard)
	}
	heard = 0
	if err := service(store).SetDeleteOnLastTab(t.Context(), auth.OwnerID, nil, false); err != nil || heard != 1 {
		t.Fatalf("choice = %v, heard %d times", err, heard)
	}
}
