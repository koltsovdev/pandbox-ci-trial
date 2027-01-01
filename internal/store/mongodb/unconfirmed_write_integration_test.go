//go:build integration

package mongodb

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/koltsovdev/pandbox/internal/artifact"
	"github.com/koltsovdev/pandbox/internal/auth"
	"github.com/koltsovdev/pandbox/internal/credentials"
	"github.com/koltsovdev/pandbox/internal/cryptoutil"
	"github.com/koltsovdev/pandbox/internal/installation"
	"github.com/koltsovdev/pandbox/internal/integrationicons"
	"github.com/koltsovdev/pandbox/internal/integrations"
	"github.com/koltsovdev/pandbox/internal/recap"
	appRuntime "github.com/koltsovdev/pandbox/internal/runtime"
	"github.com/koltsovdev/pandbox/internal/session"
	"github.com/koltsovdev/pandbox/internal/writeoutcome"
	"go.mongodb.org/mongo-driver/v2/event"
)

// The writers of the Account page and of the icons tell a write whose answer never came from a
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
		if slices.Contains([]string{"insert", "update", "delete", "findAndModify"}, e.CommandName) && end != nil {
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

	// These have no revision, so only an unconfirmed write is told apart.
	for name, save := range map[string]func(*Store, context.Context) error{
		"icon": func(s *Store, ctx context.Context) error {
			return s.SaveIntegrationIcon(ctx, auth.OwnerID, "github", integrationicons.Image{PNG: []byte("png"), Version: "version"})
		},
		"icon reset": func(s *Store, ctx context.Context) error {
			return s.ResetIntegrationIcon(ctx, auth.OwnerID, "github")
		},
		"chat presentation": func(s *Store, ctx context.Context) error {
			_, err := s.SaveChatPresentation(ctx, auth.OwnerID, installation.ChatTelegram, installation.ChatPresentationPatch{AuthorDisplay: installation.ChatAuthorBot})
			return err
		},
		"output limit": func(s *Store, ctx context.Context) error {
			policy, err := store.LoadOutputPolicy(t.Context(), auth.OwnerID, installation.DefaultExecutionOutputStorageLimit)
			if err != nil {
				t.Fatal(err)
			}
			policy.LedgerRevision++
			return s.SaveOutputPolicy(ctx, policy, policy.LedgerRevision-1)
		},
	} {
		if err := save(store, t.Context()); err != nil {
			t.Fatalf("%s = %v", name, err)
		}
		if err := save(fenced, t.Context()); err == nil || writeoutcome.MayHaveSaved(err) {
			t.Fatalf("%s in a fenced store = %v", name, err)
		}
		ctx, cancel := context.WithCancel(t.Context())
		end = cancel
		if err := save(interrupted, ctx); err == nil || !writeoutcome.MayHaveSaved(err) || !errors.Is(err, context.Canceled) {
			t.Fatalf("interrupted %s = %v", name, err)
		}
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

// integrationRuntime is never called: no sign-in runs and Claude's token is
// not delivered.
type integrationRuntime struct {
	appRuntime.SandboxRuntime
	appRuntime.AgentRuntime
	appRuntime.RoleProvisioningRuntime
	appRuntime.RoleProvisioningSpecFreezer
}

type noCodexImage struct{}

func (noCodexImage) ReadyMountedCodex(context.Context) (artifact.LocalImage, *artifact.ToolUnit, error) {
	return artifact.LocalImage{}, nil, errors.New("not used")
}

type anyIntegrationToken struct{}

func (anyIntegrationToken) ValidateToken(context.Context, string) error { return nil }

type anyOwnerVersion struct{}

func (anyOwnerVersion) SessionVersion(context.Context, string) (int64, error) { return 1, nil }

// A credential write whose answer never came is told of, and Claude's
// coordinator is woken. A store that lost its lease wrote nothing: silence.
func TestCredentialWritesTellAnUnconfirmedOne(t *testing.T) {
	store, _ := providerMongoStore(t)
	var end context.CancelFunc
	interrupted := storeWith(t, store, "interrupted-credential", &event.CommandMonitor{Started: func(_ context.Context, e *event.CommandStartedEvent) {
		if slices.Contains([]string{"insert", "update", "delete"}, e.CommandName) && end != nil {
			end()
		}
	}})
	fencedCtx, fence := context.WithCancel(t.Context())
	fence()
	fenced := storeWith(t, store, "fenced-credential", nil)
	fenced.mutationCtx = fencedCtx
	vault, err := cryptoutil.NewAEAD(make([]byte, 32))
	if err != nil {
		t.Fatal(err)
	}
	service := func(s *Store) *credentials.Service {
		service, err := credentials.NewService(s, vault)
		if err != nil {
			t.Fatal(err)
		}
		return service
	}
	saved, err := service(store).Put(t.Context(), auth.OwnerID, "gitlab", "default", []byte("token"))
	if err != nil {
		t.Fatal(err)
	}
	claude := func(ctx context.Context, s *credentials.Service, change func(*integrations.Service) error) error {
		var logs bytes.Buffer
		service, err := integrations.NewServiceWithCatalog(ctx, t.Context(), s, anyIntegrationToken{}, anyOwnerVersion{}, integrationRuntime{}, noCodexImage{}, slog.New(slog.NewJSONHandler(&logs, nil)))
		if err != nil {
			t.Fatal(err)
		}
		err = change(service)
		// The line and the wake are one step.
		if woken := strings.Contains(logs.String(), `"outcome":"unconfirmed"`); woken != writeoutcome.MayHaveSaved(err) {
			t.Errorf("the coordinator was woken = %t after %v: %s", woken, err, &logs)
		}
		return err
	}
	for _, write := range []struct {
		name string
		run  func(context.Context, *credentials.Service) error
	}{
		{"put", func(ctx context.Context, s *credentials.Service) error {
			_, err := s.Put(ctx, auth.OwnerID, "github", "default", []byte("token"))
			return err
		}},
		{"create", func(ctx context.Context, s *credentials.Service) error {
			_, _, err := s.Create(ctx, auth.OwnerID, "openai", "default", []byte("key"))
			return err
		}},
		{"replace", func(ctx context.Context, s *credentials.Service) error {
			_, _, err := s.ReplaceIfCurrent(ctx, auth.OwnerID, saved, []byte("other"))
			return err
		}},
		{"delete if current", func(ctx context.Context, s *credentials.Service) error {
			_, err := s.DeleteIfCurrent(ctx, auth.OwnerID, saved)
			return err
		}},
		{"delete", func(ctx context.Context, s *credentials.Service) error { return s.Delete(ctx, auth.OwnerID, saved.ID) }},
		{"Claude token", func(ctx context.Context, s *credentials.Service) error {
			return claude(ctx, s, func(i *integrations.Service) error { return i.ConnectClaude(ctx, auth.OwnerID, "token") })
		}},
		{"Claude context", func(ctx context.Context, s *credentials.Service) error {
			return claude(ctx, s, func(i *integrations.Service) error {
				return i.SetClaudeContextSettings(ctx, auth.OwnerID, appRuntime.DefaultClaudeContextSettings())
			})
		}},
	} {
		t.Run(write.name, func(t *testing.T) {
			for name, test := range map[string]struct {
				store *Store
				want  int
			}{"fenced": {fenced, 0}, "interrupted": {interrupted, 1}} {
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				end = cancel
				heard := 0
				s := service(test.store)
				s.SetChangeNotifier(func(string) { heard++ })
				err := write.run(ctx, s)
				if err == nil || heard != test.want || writeoutcome.MayHaveSaved(err) != (test.want == 1) || errors.Is(err, credentials.ErrWriteRejected) {
					t.Errorf("%s = %v, heard %d times", name, err, heard)
				}
			}
		})
	}
}
