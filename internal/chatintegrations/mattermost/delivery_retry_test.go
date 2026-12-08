package mattermost

import (
	"encoding/json"
	"errors"
	"net/http"
	"testing"
	"testing/synctest"
	"time"
)

func TestMattermostUncertainPostStopsAtTheRetryDeadlineWithTheSameID(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		started := time.Now()
		var attempts []time.Duration
		var pendingID string
		client := newClient("https://mattermost.invalid", "fixture")
		client.http.Transport = fileTestTransport(func(req *http.Request) (*http.Response, error) {
			var sent post
			if err := json.NewDecoder(req.Body).Decode(&sent); err != nil {
				t.Fatalf("decode retry body: %v", err)
			}
			attempts = append(attempts, time.Since(started))
			if len(attempts) == 1 {
				pendingID = sent.PendingPostID
				return &http.Response{StatusCode: http.StatusServiceUnavailable, Body: http.NoBody}, nil
			}
			if sent.PendingPostID != pendingID {
				t.Fatalf("retry changed pending_post_id from %q to %q", pendingID, sent.PendingPostID)
			}
			return nil, errors.New("connection closed before the response")
		})
		sender := testEventSender(&worker{client: client}, "channel")
		result := sender.create(t.Context(), post{Message: "possibly committed"})
		const budget = 25 * time.Second
		if result.outcome != deliveryUnconfirmed || !errors.Is(result.err, errTransport) ||
			time.Since(started) != budget || len(attempts) < 3 || attempts[len(attempts)-1] >= budget || pendingID == "" {
			t.Fatalf("retry result=%+v elapsed=%s attempts=%v pending_post_id=%q", result, time.Since(started), attempts, pendingID)
		}
	})
}
