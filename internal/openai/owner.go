package openai

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/koltsovdev/pandbox/internal/credentials"
)

const (
	CredentialKind = "openai"
	CredentialName = "default"
	// ResponseTimeout bounds one OpenAI transcription request.
	ResponseTimeout = 180 * time.Second
	// MaxRecordingSeconds is the recording limit clients enforce before upload.
	MaxRecordingSeconds = 900
	// AdmissionWait bounds how long a chat message waits for a slot.
	AdmissionWait = 60 * time.Second
)

var (
	ErrNotConnected   = errors.New("OpenAI is not connected")
	ErrKeyUnavailable = errors.New("could not read the OpenAI key")
)

type OwnerKeys interface {
	Get(ctx context.Context, ownerID, kind, name string) ([]byte, error)
}

// OwnerTranscriber transcribes with an owner's saved OpenAI key under the
// shared Admission. The key never leaves it.
type OwnerTranscriber struct {
	Client    *Client
	Keys      OwnerKeys
	Admission *Admission
}

// Connected reports whether the owner saved an OpenAI key.
func (t OwnerTranscriber) Connected(ctx context.Context, ownerID string) (bool, error) {
	_, err := t.key(ctx, ownerID)
	if errors.Is(err, ErrNotConnected) {
		return false, nil
	}
	return err == nil, err
}

// Transcribe waits up to AdmissionWait for the owner's slot, then sends one
// request bounded by ResponseTimeout. It never retries.
func (t OwnerTranscriber) Transcribe(ctx context.Context, ownerID string, audio Audio) (Transcript, error) {
	wait, cancel := context.WithTimeout(ctx, AdmissionWait)
	err := t.Admission.Acquire(wait, ownerID)
	cancel()
	if err != nil {
		return Transcript{}, err
	}
	defer t.Admission.Release(ownerID)
	key, err := t.key(ctx, ownerID)
	if err != nil {
		return Transcript{}, err
	}
	call, cancel := context.WithTimeout(ctx, ResponseTimeout)
	defer cancel()
	return t.Client.Transcribe(call, string(key), audio)
}

func (t OwnerTranscriber) key(ctx context.Context, ownerID string) ([]byte, error) {
	key, err := t.Keys.Get(ctx, ownerID, CredentialKind, CredentialName)
	switch {
	case errors.Is(err, credentials.ErrNotFound):
		return nil, ErrNotConnected
	case err != nil:
		return nil, fmt.Errorf("%w: %w", ErrKeyUnavailable, err)
	}
	return key, nil
}
