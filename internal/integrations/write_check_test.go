package integrations

import (
	"bytes"
	"context"
	"errors"
	"maps"
	"testing"

	"github.com/koltsovdev/pandbox/internal/credentials"
	appRuntime "github.com/koltsovdev/pandbox/internal/runtime"
)

var errMayNotWrite = errors.New("the caller may not write")

func sameRecords(a, b map[string]credentials.Record) bool {
	return maps.EqualFunc(a, b, func(x, y credentials.Record) bool { return bytes.Equal(x.Ciphertext, y.Ciphertext) })
}

var checkedWrites = map[string]func(context.Context, *Service, WriteCheck) error{
	"GitLab": func(ctx context.Context, s *Service, check WriteCheck) error {
		return s.ConnectGitLab(ctx, "owner", "new-token", check)
	},
	"GitHub": func(ctx context.Context, s *Service, check WriteCheck) error {
		_, err := s.ConnectGitHub(ctx, "owner", "new-token", check)
		return err
	},
	"Claude": func(ctx context.Context, s *Service, check WriteCheck) error {
		return s.ConnectClaude(ctx, "owner", "new-token", check)
	},
	"Claude context": func(ctx context.Context, s *Service, check WriteCheck) error {
		return s.SetClaudeContextSettings(ctx, "owner", appRuntime.ClaudeContextSettings{Threshold: 100000, PercentageBase: "window"}, check)
	},
	"no GitLab": func(ctx context.Context, s *Service, check WriteCheck) error {
		return s.Disconnect(ctx, "owner", "gitlab", check)
	},
	"no GitHub": func(ctx context.Context, s *Service, check WriteCheck) error {
		return s.Disconnect(ctx, "owner", "github", check)
	},
	"no OpenAI": func(ctx context.Context, s *Service, check WriteCheck) error {
		return s.Disconnect(ctx, "owner", "openai", check)
	},
	"no Claude": func(ctx context.Context, s *Service, check WriteCheck) error {
		return s.Disconnect(ctx, "owner", "claude", check)
	},
}

func connectedService(t *testing.T) (*Service, *lossyRepository) {
	t.Helper()
	s, repository, _, _ := lossyClaude(t)
	s.SetGitHub(fakeGitHubValidator{kind: "classic"})
	for _, kind := range []string{"gitlab", "github", "openai"} {
		if _, err := s.credentials.Put(t.Context(), "owner", kind, "default", []byte("old-token")); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.ConnectClaude(t.Context(), "owner", "old-token"); err != nil {
		t.Fatal(err)
	}
	select {
	case <-s.claudeWake:
	default:
	}
	return s, repository
}

// A caller that may no longer write changes nothing, wakes nobody and learns
// its own refusal, not that the change is unconfirmed or the token bad.
func TestRefusedCallerWritesNothing(t *testing.T) {
	for name, write := range checkedWrites {
		t.Run(name, func(t *testing.T) {
			s, repository := connectedService(t)
			before := maps.Clone(repository.records)
			s.credentials.SetChangeNotifier(func(string) { t.Error("the refusal was told of") })
			s.SetChangeNotifier(func(string) { t.Error("the refusal was told of") })
			err := write(t.Context(), s, func(context.Context) error { return errMayNotWrite })
			if !errors.Is(err, errMayNotWrite) || errors.Is(err, ErrTokenRefused) {
				t.Fatalf("err = %v", err)
			}
			if !sameRecords(before, repository.records) || len(s.claudeWake) != 0 {
				t.Fatal("a refused caller changed something")
			}
		})
	}
}

// A write that lost its race is made again, and so is the check.
func TestEveryClaudeWriteAttemptIsChecked(t *testing.T) {
	for _, name := range []string{"Claude", "Claude context", "no Claude"} {
		t.Run(name, func(t *testing.T) {
			s, repository := connectedService(t)
			var winner credentials.Record
			checks := 0
			err := checkedWrites[name](t.Context(), s, func(ctx context.Context) error {
				if checks++; checks > 1 {
					return errMayNotWrite
				}
				// Another writer replaces the record that was just read.
				value, record, err := s.credentials.GetRecord(ctx, "owner", "claude", "default")
				if err != nil {
					return err
				}
				winner, _, err = s.credentials.ReplaceIfCurrent(ctx, "owner", record, value)
				return err
			})
			if !errors.Is(err, errMayNotWrite) || checks != 2 {
				t.Fatalf("err = %v after %d checks", err, checks)
			}
			if !bytes.Equal(repository.records["claude:default"].Ciphertext, winner.Ciphertext) {
				t.Fatal("the second attempt was written")
			}
		})
	}
}

// The first check of a Codex disconnect comes before its sign-in is canceled,
// the second before the write, under the owner's commit lock.
func TestCodexDisconnectIsCheckedTwice(t *testing.T) {
	for name, legacy := range map[string]bool{"connection": false, "legacy credentials": true} {
		t.Run(name, func(t *testing.T) {
			s := lifecycleRegressionService(t, &fakeRuntime{}, fixedOwnerVersions(1))
			canceled := 0
			if legacy {
				if _, err := s.credentials.Put(t.Context(), "owner", "codex", "default", []byte("{}")); err != nil {
					t.Fatal(err)
				}
				s.flows["flow"] = &flowState{ownerID: "owner"}
			} else {
				s.flows["flow"] = reserveLifecycleRegression(t, s, lifecycleRegressionMetadata(connectionAuthorizing, stepResolveSpec))
			}
			s.flows["flow"].cancel = func() { canceled++ }
			record := func() []byte {
				kind := "connection"
				if legacy {
					kind = "default"
				}
				_, stored, err := s.credentials.GetRecord(t.Context(), "owner", "codex", kind)
				if err != nil {
					t.Fatal(err)
				}
				return stored.Ciphertext
			}
			before := record()

			if err := s.Disconnect(t.Context(), "owner", "codex", func(context.Context) error {
				if !s.mu.TryLock() {
					t.Fatal("the check runs under the service's lock")
				}
				s.mu.Unlock()
				return errMayNotWrite
			}); !errors.Is(err, errMayNotWrite) || canceled != 0 || s.codexGeneration["owner"] != 0 {
				t.Fatalf("err = %v, canceled %d times", err, canceled)
			}

			checks := 0
			if err := s.Disconnect(t.Context(), "owner", "codex", func(context.Context) error {
				if checks++; checks == 1 {
					return nil
				}
				if lock := s.ownerCommitLock("owner"); lock.TryLock() {
					lock.Unlock()
					t.Error("the second check runs without the commit lock")
				}
				return errMayNotWrite
			}); !errors.Is(err, errMayNotWrite) || checks != 2 || canceled != 1 {
				t.Fatalf("err = %v after %d checks, canceled %d times", err, checks, canceled)
			}
			if !bytes.Equal(before, record()) {
				t.Fatal("a refused disconnect was written")
			}
			if lock := s.ownerCommitLock("owner"); !lock.TryLock() {
				t.Fatal("the refusal keeps the commit lock")
			} else {
				lock.Unlock()
			}
			delete(s.flows, "flow")
		})
	}
}
