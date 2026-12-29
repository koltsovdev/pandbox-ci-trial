package auth

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/koltsovdev/pandbox/internal/cryptoutil"
	"github.com/pquerna/otp/totp"
)

func TestTokenActionFactorConfirmationDoesNotRefreshPasswordOrExpiry(t *testing.T) {
	ctx := context.Background()
	repository := newMemoryRepository()
	cipher, _ := cryptoutil.NewAEAD(make([]byte, 32))
	service, _ := NewServiceWithCipher(repository, cipher)
	useTestPasswords(service)
	now := time.Date(2026, 10, 8, 12, 0, 0, 0, time.UTC)
	service.now = func() time.Time { return now }
	bootstrap, _ := service.Bootstrap(ctx, "alice")
	limited, _ := service.Login(ctx, "alice", bootstrap.TemporaryPassword)
	login, err := service.SetInitialPassword(ctx, limited.GrantToken, "correct horse battery staple", "correct horse battery staple")
	if err != nil {
		t.Fatal(err)
	}
	request := httptest.NewRequest(http.MethodPost, "/", nil)
	request.AddCookie(sessionCookie(login.Token))
	principal, _ := service.AuthenticatePrincipal(ctx, request)
	setup, err := service.BeginMFASetup(ctx, principal)
	if err != nil {
		t.Fatal(err)
	}
	code, _ := totp.GenerateCode(setup.ManualKey, now)
	activation, err := service.ConfirmMFASetup(ctx, principal, code)
	if err != nil {
		t.Fatal(err)
	}
	request = httptest.NewRequest(http.MethodPost, "/", nil)
	request.AddCookie(sessionCookie(activation.Token))
	now = now.Add(RecentAuthTTL + time.Minute)
	principal, err = service.AuthenticatePrincipal(ctx, request)
	if err != nil {
		t.Fatal(err)
	}
	oldPasswordAt := principal.Session.PasswordVerifiedAt
	if err := service.RequireTokenActionFresh(principal); !errors.Is(err, ErrRecentAuthRequired) {
		t.Fatalf("stale factor: %v", err)
	}
	if _, err := service.Recheck(ctx, request, "wrong-code"); !errors.Is(err, ErrInvalidCredentials) {
		t.Fatalf("wrong factor: %v", err)
	}
	code, _ = totp.GenerateCode(setup.ManualKey, now)
	rechecked, err := service.Recheck(ctx, request, code)
	if err != nil {
		t.Fatal(err)
	}
	rotated := httptest.NewRequest(http.MethodPost, "/", nil)
	rotated.AddCookie(sessionCookie(rechecked.Token))
	principal, err = service.AuthenticatePrincipal(ctx, rotated)
	if err != nil {
		t.Fatal(err)
	}
	if !principal.Session.PasswordVerifiedAt.Equal(oldPasswordAt) || !principal.Session.ExpiresAt.Equal(activation.Expires) {
		t.Fatal("factor confirmation altered password freshness or lifetime")
	}
	if err := service.RequireTokenActionFresh(principal); err != nil {
		t.Fatalf("fresh factor with old password: %v", err)
	}
	if principal.TokenActionUntil == nil || !principal.TokenActionUntil.After(now) || principal.RecentUntil.After(now) {
		t.Fatal("auth DTO did not distinguish factor freshness from password freshness")
	}
	if err := service.RequireRecent(principal); !errors.Is(err, ErrRecentAuthRequired) {
		t.Fatalf("unrelated action weakened: %v", err)
	}
	if _, err := service.RegenerateRecoveryCodes(ctx, principal); !errors.Is(err, ErrRecentAuthRequired) {
		t.Fatalf("recovery policy weakened: %v", err)
	}
	if _, _, err := service.CreateServiceToken(ctx, "automation", []string{"sessions:read"}); err != nil {
		t.Fatal(err)
	}
	if _, err := service.Recheck(ctx, rotated, code); !errors.Is(err, ErrInvalidCredentials) {
		t.Fatalf("replayed factor: %v", err)
	}
	if _, err := service.AuthenticatePrincipal(ctx, request); !errors.Is(err, ErrInvalidSession) {
		t.Fatalf("pre-rotation session still valid: %v", err)
	}
	now = now.Add(30 * time.Second)
	recovery, err := service.Recheck(ctx, rotated, activation.RecoveryCodes[0])
	if err != nil {
		t.Fatal(err)
	}
	rotated = httptest.NewRequest(http.MethodPost, "/", nil)
	rotated.AddCookie(sessionCookie(recovery.Token))
	if _, err := service.Recheck(ctx, rotated, activation.RecoveryCodes[0]); !errors.Is(err, ErrInvalidCredentials) {
		t.Fatalf("replayed recovery factor: %v", err)
	}
	principal, _ = service.AuthenticatePrincipal(ctx, rotated)
	principal.Session.FactorGeneration++
	if err := service.RequireTokenActionFresh(principal); !errors.Is(err, ErrMFARequired) {
		t.Fatalf("stale generation: %v", err)
	}
	now = activation.Expires.Add(time.Second)
	if _, err := service.Recheck(ctx, rotated, activation.RecoveryCodes[1]); !errors.Is(err, ErrInvalidSession) {
		t.Fatalf("absolute expiry: %v", err)
	}
}

func TestTokenActionWithoutMFAStillRequiresRecentPassword(t *testing.T) {
	service, _ := NewService(newMemoryRepository())
	now := time.Date(2026, 10, 8, 12, 0, 0, 0, time.UTC)
	service.now = func() time.Time { return now }
	for _, test := range []struct {
		name string
		age  time.Duration
		want error
	}{
		{"fresh password", time.Minute, nil}, {"stale password", RecentAuthTTL + time.Second, ErrRecentAuthRequired},
	} {
		t.Run(test.name, func(t *testing.T) {
			principal := principalFor(Owner{}, WebSession{PasswordVerifiedAt: now.Add(-test.age), ExpiresAt: now.Add(time.Hour)}, now)
			if err := service.RequireTokenActionFresh(principal); !errors.Is(err, test.want) {
				t.Fatalf("policy: %v", err)
			}
		})
	}
}
