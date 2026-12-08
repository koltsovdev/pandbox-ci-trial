package httpapi

import (
	"context"
	"net/http"
	"strings"
	"time"

	"github.com/koltsovdev/pandbox/internal/execution"
)

type executionSSE struct {
	api                      executionAPI
	request                  *http.Request
	ownerID, id, incarnation string
	cursor                   uint64
	write                    func(string, any, uint64) error
	started                  func() bool
	authDeadline, revalidate <-chan time.Time
}

type executionDelivery struct {
	frame execution.StreamFrame
	ack   chan error
}

// One owner serializes writes, deadlines and revocation, even while the runtime
// is quiet. Canceling this attachment never cancels the accepted execution.
func (s executionSSE) run(parent context.Context) error {
	ctx, cancel := context.WithCancel(parent)
	frames := make(chan executionDelivery)
	result := make(chan error, 1)
	finished := make(chan struct{})
	go func() {
		defer close(finished)
		result <- s.api.service.Stream(execution.WithStreamPurpose(ctx, s.request.Header.Get("X-Pandbox-Stream-Purpose")), s.ownerID, s.id, s.cursor, func(frame execution.StreamFrame) error {
			item := executionDelivery{frame: frame, ack: make(chan error, 1)}
			select {
			case frames <- item:
			case <-ctx.Done():
				return ctx.Err()
			}
			select {
			case err := <-item.ack:
				return err
			case <-ctx.Done():
				return ctx.Err()
			}
		})
	}()
	defer func() { cancel(); <-finished }()
	keepalive := time.NewTicker(10 * time.Second)
	defer keepalive.Stop()
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-s.authDeadline:
			return context.Canceled
		case <-s.revalidate:
			if !s.authorized(ctx) {
				return context.Canceled
			}
		case err := <-result:
			return err
		case <-keepalive.C:
			if s.started() && s.incarnation != "" {
				if err := s.write("keepalive", execution.StreamKeepalive{ID: s.id, RuntimeIncarnation: s.incarnation}, 0); err != nil {
					return err
				}
			}
		case item := <-frames:
			err := s.deliver(item.frame)
			item.ack <- err
			if err != nil {
				return err
			}
		}
	}
}

func (s executionSSE) authorized(ctx context.Context) bool {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	authorization := strings.TrimSpace(s.request.Header.Get("Authorization"))
	if strings.HasPrefix(authorization, "Bearer ") {
		_, err := s.api.sessions.auth.service.AuthenticateService(ctx, strings.TrimSpace(strings.TrimPrefix(authorization, "Bearer ")), "executions:read")
		return err == nil
	}
	_, err := s.api.sessions.auth.service.AuthenticatePrincipal(ctx, s.request)
	return err == nil
}

func (s *executionSSE) deliver(frame execution.StreamFrame) error {
	if frame.Kind == "keepalive" {
		return nil
	}
	if frame.Output != nil {
		return s.write(frame.Kind, frame.Output, frame.Output.Sequence)
	}
	if frame.Gap != nil {
		return s.write(frame.Kind, frame.Gap, 0)
	}
	if frame.State != nil && s.incarnation == "" {
		s.incarnation = frame.State.RuntimeIncarnation
	}
	return s.write(frame.Kind, frame.State, 0)
}
