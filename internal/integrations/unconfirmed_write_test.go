package integrations

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/koltsovdev/pandbox/internal/credentials"
	"github.com/koltsovdev/pandbox/internal/cryptoutil"
	appRuntime "github.com/koltsovdev/pandbox/internal/runtime"
	"github.com/koltsovdev/pandbox/internal/writeoutcome"
)

// lossyRepository saves the next write and loses its answer, or refuses it
// with proof.
type lossyRepository struct {
	*credentialRepository
	lose   error
	refuse error
	writes int
}

func (r *lossyRepository) answer(write func() (bool, error)) (bool, error) {
	r.writes++
	if err := r.refuse; err != nil {
		r.refuse = nil
		return false, err
	}
	applied, err := write()
	if r.lose != nil {
		err, r.lose = r.lose, nil
		return false, err
	}
	return applied, err
}

func (r *lossyRepository) InsertCredential(ctx context.Context, record credentials.Record) (bool, error) {
	return r.answer(func() (bool, error) { return r.credentialRepository.InsertCredential(ctx, record) })
}

func (r *lossyRepository) ReplaceCredentialVersion(ctx context.Context, record credentials.Record, previous []byte) (bool, error) {
	return r.answer(func() (bool, error) { return r.credentialRepository.ReplaceCredentialVersion(ctx, record, previous) })
}

func lossyClaude(t *testing.T) (*Service, *lossyRepository, *claudePublisherFixture, *bytes.Buffer) {
	t.Helper()
	repository := &lossyRepository{credentialRepository: &credentialRepository{records: map[string]credentials.Record{}}}
	vault, _ := cryptoutil.NewAEAD(make([]byte, 32))
	store, _ := credentials.NewService(repository, vault)
	runtime := &claudePublisherFixture{fakeRuntime: &fakeRuntime{}}
	var logs bytes.Buffer
	service, err := NewService(t.Context(), store, acceptingGitLab{}, fixedOwnerVersions(1), runtime, "base", "codex", slog.New(slog.NewJSONHandler(&logs, nil)))
	if err != nil {
		t.Fatal(err)
	}
	service.ConfigureClaude("base", nil)
	return service, repository, runtime, &logs
}

// The store took a change of Claude's connection and its answer was lost. The
// caller learns that it is unconfirmed, and the coordinator delivers what the
// store holds without repeating the write.
func TestUnconfirmedClaudeWritesAreDelivered(t *testing.T) {
	lost := &writeoutcome.UnconfirmedError{Err: errors.New("the answer was lost")}
	settings := appRuntime.ClaudeContextSettings{Threshold: 100000, PercentageBase: "window"}
	for name, test := range map[string]struct {
		before    string
		change    func(context.Context, *Service) error
		delivered func(*claudePublisherFixture) bool
	}{
		"first token": {"", func(ctx context.Context, s *Service) error { return s.ConnectClaude(ctx, "owner", "new-secret") },
			func(r *claudePublisherFixture) bool { return r.token == "new-secret" }},
		"disconnect": {"old-secret", func(ctx context.Context, s *Service) error { return s.Disconnect(ctx, "owner", "claude") },
			func(r *claudePublisherFixture) bool { return r.revision == 2 && r.token == "" }},
		"context": {"old-secret", func(ctx context.Context, s *Service) error { return s.SetClaudeContextSettings(ctx, "owner", settings) },
			func(r *claudePublisherFixture) bool { return r.settings == settings && r.token == "old-secret" }},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				s, repository, runtime, logs := lossyClaude(t)
				if test.before != "" {
					if err := s.ConnectClaude(t.Context(), "owner", test.before); err != nil {
						t.Fatal(err)
					}
				}
				s.wg.Add(1)
				go s.runClaudeCoordinator()
				synctest.Wait()
				var heard atomic.Int32
				s.credentials.SetChangeNotifier(func(string) { heard.Add(1) })
				logs.Reset()
				repository.lose, repository.writes = lost, 0
				if err := test.change(t.Context(), s); !errors.Is(err, lost) || errors.Is(err, ErrClaudeContextDeliveryPending) || errors.Is(err, ErrTokenRefused) {
					t.Fatalf("err = %v", err)
				}
				if heard.Load() == 0 {
					t.Fatal("nobody was told to read again")
				}
				synctest.Wait()
				if !test.delivered(runtime) {
					t.Fatalf("delivered revision %d, settings %+v", runtime.revision, runtime.settings)
				}
				// The change itself, and the record of its delivery.
				if repository.writes != 2 {
					t.Fatalf("%d writes, want 2", repository.writes)
				}
				if !strings.Contains(logs.String(), `"outcome":"unconfirmed"`) || strings.Contains(logs.String(), "-secret") {
					t.Fatalf("logs = %s", logs)
				}
				s.cancel()
				synctest.Wait()
			})
		})
	}
}

// A write that the store refused with proof or, having lost its lease, never
// attempted changed nothing: nobody reads again and nothing is delivered.
func TestRefusedClaudeWriteIsNotDelivered(t *testing.T) {
	for name, refusal := range map[string]error{"rejected": credentials.ErrWriteRejected, "fenced": errors.New("the store is fenced")} {
		t.Run(name, func(t *testing.T) { refusedClaudeWrite(t, refusal) })
	}
}

func refusedClaudeWrite(t *testing.T, refusal error) {
	s, repository, runtime, logs := lossyClaude(t)
	if err := s.ConnectClaude(t.Context(), "owner", "old-secret"); err != nil {
		t.Fatal(err)
	}
	select {
	case <-s.claudeWake:
	default:
	}
	s.credentials.SetChangeNotifier(func(string) { t.Error("a refused write was told of") })
	repository.refuse = refusal
	if err := s.Disconnect(t.Context(), "owner", "claude"); !errors.Is(err, refusal) {
		t.Fatal(err)
	}
	if len(s.claudeWake) != 0 || runtime.token != "old-secret" || strings.Contains(logs.String(), `"outcome":"unconfirmed"`) {
		t.Fatal("the coordinator was woken for a refused write")
	}
}

// Only a token that failed its check is refused; a failure to save it is not.
func TestConnectTellsARefusedTokenFromAFailedSave(t *testing.T) {
	s, repository, _, _ := lossyClaude(t)
	s.SetGitHub(fakeGitHubValidator{err: errors.New("GitHub answered 500")})
	if _, err := s.ConnectGitHub(t.Context(), "owner", "token"); !errors.Is(err, ErrTokenRefused) {
		t.Fatalf("a failed check = %v", err)
	}
	if err := s.ConnectClaude(t.Context(), "owner", "two words"); !errors.Is(err, ErrTokenRefused) || repository.writes != 0 {
		t.Fatalf("a malformed token = %v", err)
	}
	if err := s.Disconnect(t.Context(), "owner", "unknown"); !errors.Is(err, ErrUnknownIntegration) {
		t.Fatalf("an unknown integration = %v", err)
	}
	fenced, fence := context.WithCancel(t.Context())
	fence()
	vault, _ := cryptoutil.NewAEAD(make([]byte, 32))
	store, _ := credentials.NewServiceWithMutationContext(fenced, repository, vault)
	s.credentials = store
	s.SetGitHub(fakeGitHubValidator{kind: "classic"})
	if _, err := s.ConnectGitHub(t.Context(), "owner", "token"); err == nil || errors.Is(err, ErrTokenRefused) {
		t.Fatalf("a failed GitHub save = %v", err)
	}
	if err := s.ConnectGitLab(t.Context(), "owner", "token"); err == nil || errors.Is(err, ErrTokenRefused) {
		t.Fatalf("a failed GitLab save = %v", err)
	}
}

// stuckOwnerRuntime cannot remove the container of a sign-in.
type stuckOwnerRuntime struct{ *fakeRuntime }

func (*stuckOwnerRuntime) Delete(context.Context, appRuntime.Sandbox) error {
	return errors.New("the container does not go away")
}

// The disconnect is accepted once its intent is saved: the cleanup goes on
// after the wait runs out, and leaves a trace.
func TestCodexDisconnectIsAcceptedBeforeItsCleanupEnds(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		service := lifecycleRegressionService(t, &stuckOwnerRuntime{&fakeRuntime{}}, fixedOwnerVersions(1))
		var logs bytes.Buffer
		service.logger = slog.New(slog.NewJSONHandler(&logs, nil))
		metadata := lifecycleRegressionMetadata(connectionClosing, stepDeleteOwner)
		metadata.CloseOperationID = "pending-owner-cleanup"
		state := reserveLifecycleRegression(t, service, metadata)
		started := time.Now()
		if err := service.Disconnect(t.Context(), state.ownerID, "codex"); err != nil {
			t.Fatalf("an accepted disconnect = %v", err)
		}
		if waited := time.Since(started); waited != service.disconnectTimeout {
			t.Fatalf("waited %s", waited)
		}
		stored, err := service.connections.load(t.Context(), state.ownerID)
		if err != nil || stored.Metadata.Phase != connectionClosing {
			t.Fatalf("intent = %+v, %v", stored.Metadata, err)
		}
		// The cleanup writes to the same logs until it is stopped.
		if err := service.Shutdown(t.Context()); err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(logs.String(), `"event":"codex_disconnect_wait"`) || !strings.Contains(logs.String(), `"outcome":"unfinished"`) {
			t.Fatalf("no trace: %s", &logs)
		}
	})
}

// blockedReads answers a read only when its context ends.
type blockedReads struct {
	*credentialRepository
	answer func(context.Context) error
}

func (r blockedReads) CredentialByID(ctx context.Context, _ string) (credentials.Record, error) {
	<-ctx.Done()
	return credentials.Record{}, r.answer(ctx)
}

// Only the wait's own end is an accepted disconnect. A lost lease ends the
// parent with the same error, and the store can fail at the same moment.
func TestCodexDisconnectWaitTellsItsOwnEnd(t *testing.T) {
	down := errors.New("the store is down")
	ended := func(ctx context.Context) error { return fmt.Errorf("read: %w", ctx.Err()) }
	for name, test := range map[string]struct {
		lease  time.Duration
		answer func(context.Context) error
		want   error
	}{
		"own end":      {time.Hour, ended, nil},
		"lost lease":   {time.Second, ended, context.DeadlineExceeded},
		"store failed": {time.Hour, func(context.Context) error { return down }, down},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				service := lifecycleRegressionService(t, &fakeRuntime{}, fixedOwnerVersions(1))
				vault, _ := cryptoutil.NewAEAD(make([]byte, 32))
				store, _ := credentials.NewService(blockedReads{&credentialRepository{}, test.answer}, vault)
				service.connections.credentials = store
				lease, end := context.WithTimeout(t.Context(), test.lease)
				defer end()
				service.mutationCtx = lease
				if err := service.awaitCodexDisconnected("owner", "generation"); !errors.Is(err, test.want) {
					t.Fatalf("err = %v, want %v", err, test.want)
				}
			})
		})
	}
}
