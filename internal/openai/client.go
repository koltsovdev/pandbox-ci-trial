// Package openai is the small OpenAI API client behind V1 voice input. It
// checks a user's API key and forwards one audio file for transcription. It
// never retries a request, never returns an upstream body and never logs.
package openai

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
)

const (
	// BaseURL is the only production endpoint. Tests substitute a fake server.
	BaseURL = "https://api.openai.com"
	// TranscriptionModel is fixed by the server; clients cannot select it.
	TranscriptionModel = "gpt-transcribe"
	// MaxAudioBytes is OpenAI's documented upload limit (decimal megabytes).
	MaxAudioBytes = 25_000_000

	maxResponseBytes = 1 << 20
	maxKeyLength     = 4096
)

// KeyCheck is the outcome of a successful key check.
type KeyCheck string

const (
	// KeyVerified means OpenAI accepted the key for GET /v1/models.
	KeyVerified KeyCheck = "verified"
	// KeyRestricted means OpenAI recognized the key but it may not read models.
	// A restricted key can still be allowed to transcribe.
	KeyRestricted KeyCheck = "restricted"
)

var (
	ErrInvalidKey       = errors.New("OpenAI API key is malformed")
	ErrKeyRejected      = errors.New("OpenAI rejected the API key")
	ErrCheckUnavailable = errors.New("OpenAI could not check the API key")
)

type Client struct {
	baseURL string
	http    *http.Client
}

// NewClient uses http.DefaultTransport without a client timeout: every call
// receives an explicit deadline from its context.
func NewClient(baseURL string) *Client {
	return &Client{baseURL: strings.TrimRight(baseURL, "/"), http: &http.Client{
		// The key is a bearer credential; never forward it to another location.
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}}
}

// ValidKey reports whether key can be sent as a bearer credential.
func ValidKey(key string) bool {
	if key == "" || len(key) > maxKeyLength {
		return false
	}
	for i := 0; i < len(key); i++ {
		if key[i] <= ' ' || key[i] > '~' {
			return false
		}
	}
	return true
}

// CheckKey reads the model list. Only 200 proves the key; 403 means the key
// is known but restricted. Network errors and other statuses are unknown.
func (c *Client) CheckKey(ctx context.Context, key string) (KeyCheck, error) {
	if !ValidKey(key) {
		return "", ErrInvalidKey
	}
	status, err := c.status(ctx, key, "/v1/models")
	if err != nil {
		return "", fmt.Errorf("%w: %w", ErrCheckUnavailable, err)
	}
	return keyCheck(status)
}

func keyCheck(status int) (KeyCheck, error) {
	switch status {
	case http.StatusOK:
		return KeyVerified, nil
	case http.StatusUnauthorized:
		return "", ErrKeyRejected
	case http.StatusForbidden:
		return KeyRestricted, nil
	}
	return "", fmt.Errorf("%w: HTTP %d", ErrCheckUnavailable, status)
}

// status performs an authorized GET and returns only the response status.
func (c *Client) status(ctx context.Context, key, path string) (int, error) {
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, c.baseURL+path, nil)
	if err != nil {
		return 0, err
	}
	request.Header.Set("Authorization", "Bearer "+key)
	response, err := c.http.Do(request)
	if err != nil {
		return 0, contextOr(ctx, errors.New("request failed"))
	}
	defer response.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(response.Body, maxResponseBytes))
	return response.StatusCode, nil
}

func contextOr(ctx context.Context, fallback error) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	return fallback
}
