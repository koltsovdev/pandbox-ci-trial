package session

import (
	"context"
	"errors"
	"testing"

	"github.com/koltsovdev/pandbox/internal/environment"
)

// The messenger is chosen when a sandbox is created, stored on
// it, and is part of the create identity — without changing the identity of
// a request that does not ask for it.
func TestMessengerIsStoredAndPartOfTheCreateIdentity(t *testing.T) {
	repo := &sessionRepo{records: map[string]Record{}, byKey: map[string]string{}}
	setTestReadyProfile(repo, environment.Tool{ID: "codex", Version: "0.154.0"})
	runtime := &fakeRuntime{repository: repo}
	service, err := NewService(repo, runtime, passProvisioner{}, fixedImages("image"))
	if err != nil {
		t.Fatal(err)
	}
	selection := AgentSelection{Kind: "codex", Model: "gpt-6.1-sol", Effort: "high"}
	request := CreateRequest{OwnerID: "owner", ProfileID: environment.DefaultProfileID, ProfileRevision: 1, IdempotencyKey: "plain", LaunchMode: LaunchHeadless, AgentSelection: &selection}

	// A create accepted before the messenger option was added still replays
	// with the fingerprint of its original request.
	const before = "292abba784b04ae09981b1afd24914343c838ad720f61afa9125339dee3996ef"
	plain, err := createRequestFingerprint(request)
	if err != nil || plain != before {
		t.Fatalf("a request without the messenger has fingerprint %s (%v), a previous release computed %s", plain, err, before)
	}
	without, err := service.Create(context.Background(), request)
	if err != nil || without.Messenger || repo.records[without.ID].Messenger {
		t.Fatalf("a sandbox without the option = %+v, %v", without.Messenger, err)
	}

	request.IdempotencyKey, request.Messenger = "messenger", true
	with, err := service.Create(context.Background(), request)
	if err != nil || !with.Messenger || !repo.records[with.ID].Messenger || with.RequestFingerprint == plain {
		t.Fatalf("a sandbox with the option = %+v, %v", with.Messenger, err)
	}
	replayed, err := service.Create(context.Background(), request)
	if err != nil || replayed.ID != with.ID || !replayed.Messenger || runtime.creates != 2 {
		t.Fatalf("the same create again = %s (%v), creates %d", replayed.ID, err, runtime.creates)
	}
	// The same key with the other choice is another request, in both
	// directions; the stored choice stays.
	request.Messenger = false
	if _, err := service.Create(context.Background(), request); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("the key of a messenger sandbox without the option = %v", err)
	}
	request.IdempotencyKey, request.Messenger = "plain", true
	if _, err := service.Create(context.Background(), request); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("the key of a plain sandbox with the option = %v", err)
	}
	if !repo.records[with.ID].Messenger || repo.records[without.ID].Messenger || runtime.creates != 2 {
		t.Fatal("a conflicting create changed a stored choice")
	}
}
