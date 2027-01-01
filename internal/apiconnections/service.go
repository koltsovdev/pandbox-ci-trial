package apiconnections

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/koltsovdev/pandbox/internal/cryptoutil"
	"github.com/koltsovdev/pandbox/internal/diagnostics"
	"github.com/koltsovdev/pandbox/internal/writeoutcome"
)

type Repository interface {
	CreateAPIConnection(context.Context, Connection) error
	APIConnection(context.Context, string) (Connection, error)
	ListAPIConnections(context.Context) ([]Connection, error)
	UpdateAPIConnectionCAS(context.Context, Connection, int64) error
	DeleteAPIConnectionCAS(context.Context, string, int64) error
}
type Service struct {
	store    Repository
	cipher   *cryptoutil.AEAD
	logger   *slog.Logger
	healthMu sync.Mutex
	problems map[string]connectionProblem
	// saved and observed tell whoever shows the connections to read them
	// again: after a write, and after a request changed what List says of one.
	saved, observed func()
}

func NewService(store Repository, cipher *cryptoutil.AEAD, logger *slog.Logger) *Service {
	return &Service{store: store, cipher: cipher, logger: logger, problems: make(map[string]connectionProblem)}
}

// SetNotifiers is called once, before the service is used. saved follows every
// write, also one whose result is unknown. observed follows a problem that a
// sandbox's request found, changed or cleared: it may come with every request,
// so its receiver limits the rate.
func (s *Service) SetNotifiers(saved, observed func()) { s.saved, s.observed = saved, observed }

// written follows a write of c that returned err, and returns err. Sandboxes
// observe the change through their Ready context refresh.
func (s *Service) written(event string, c Connection, err error) error {
	if !writeoutcome.MayHaveSaved(err) {
		return err
	}
	attrs := []slog.Attr{slog.String("event", event), slog.String("api_connection_id", c.ID), slog.Int64("api_connection_revision", c.Revision)}
	if err == nil {
		s.logger.LogAttrs(context.Background(), slog.LevelInfo, "API connection changed", attrs...)
	} else {
		attrs = append(append(attrs, slog.String("outcome", "unconfirmed")), diagnostics.ErrorAttrs(err)...)
		s.logger.LogAttrs(context.Background(), slog.LevelWarn, "API connection change is not confirmed", attrs...)
	}
	if s.saved != nil {
		s.saved()
	}
	return err
}
func (s *Service) List(ctx context.Context) ([]Connection, error) {
	all, err := s.store.ListAPIConnections(ctx)
	if all == nil {
		all = []Connection{}
	}
	for i := range all {
		all[i] = s.public(all[i])
	}
	return all, err
}

// Save creates a connection or, with an id, replaces one. With an error the
// connection may hold the id alone: of a write whose result is unknown.
func (s *Service) Save(ctx context.Context, id string, input Input, device ...DeviceCheck) (Connection, error) {
	if err := input.Validate(); err != nil {
		return Connection{}, err
	}
	now := time.Now().UTC()
	var c Connection
	if id == "" {
		if tokenRequired(device, c, input) {
			return c, ErrTokenRequired
		}
		if input.Token == nil {
			return c, ErrInvalid
		}
		bytes := make([]byte, 16)
		if _, err := rand.Read(bytes); err != nil {
			return c, err
		}
		c = Connection{ID: "api-" + hex.EncodeToString(bytes), CreatedAt: now}
	} else {
		if !ValidID(id) {
			return c, ErrNotFound
		}
		var err error
		c, err = s.store.APIConnection(ctx, id)
		if err != nil {
			return c, err
		}
		if c.Revision != input.ExpectedRevision {
			return Connection{}, ErrConflict
		}
		if tokenRequired(device, c, input) {
			return Connection{}, ErrTokenRequired
		}
	}
	c.Name = strings.TrimSpace(input.Name)
	c.BaseURL = input.BaseURL
	c.Documentation = input.Documentation
	c.UpdatedAt = now
	c.Revision++
	wasDisconnected := len(c.TokenCiphertext) == 0
	if input.Token != nil {
		encrypted, err := s.cipher.Seal([]byte(*input.Token), aad(c.ID))
		if err != nil {
			return Connection{}, err
		}
		c.TokenCiphertext = encrypted
	}
	if err := mayWrite(ctx, device); err != nil {
		return Connection{}, err
	}
	var err error
	event := "api_connection_updated"
	if id == "" {
		event = "api_connection_created"
		err = s.store.CreateAPIConnection(ctx, c)
	} else {
		err = s.store.UpdateAPIConnectionCAS(ctx, c, input.ExpectedRevision)
		if wasDisconnected && input.Token != nil {
			event = "api_connection_reconnected"
		}
	}
	if err := s.written(event, c, err); err != nil {
		if writeoutcome.MayHaveSaved(err) {
			return Connection{ID: c.ID}, err
		}
		return Connection{}, err
	}
	return s.public(c), nil
}

func (s *Service) Disconnect(ctx context.Context, id string, revision int64, device ...DeviceCheck) (Connection, error) {
	if !ValidID(id) || revision < 1 {
		return Connection{}, ErrInvalid
	}
	c, err := s.store.APIConnection(ctx, id)
	if err != nil {
		return Connection{}, err
	}
	if c.Revision != revision {
		return Connection{}, ErrConflict
	}
	if len(c.TokenCiphertext) == 0 {
		return s.public(c), nil
	}
	// Previous Managers require this field to be BSON binary at startup.
	c.TokenCiphertext = []byte{}
	c.Revision++
	c.UpdatedAt = time.Now().UTC()
	if err := mayWrite(ctx, device); err != nil {
		return Connection{}, err
	}
	if err := s.written("api_connection_disconnected", c, s.store.UpdateAPIConnectionCAS(ctx, c, revision)); err != nil {
		return Connection{}, err
	}
	return s.public(c), nil
}

func (s *Service) Delete(ctx context.Context, id string, revision int64, device ...DeviceCheck) error {
	if !ValidID(id) || revision < 1 {
		return ErrInvalid
	}
	if err := mayWrite(ctx, device); err != nil {
		return err
	}
	deleted := Connection{ID: id, Revision: revision}
	err := s.store.DeleteAPIConnectionCAS(ctx, id, revision)
	if err == nil {
		s.keepProblem(deleted, "")
	}
	return s.written("api_connection_deleted", deleted, err)
}
func aad(id string) []byte { return []byte("pandbox:api-connection:token:" + id) }
func (s *Service) current(ctx context.Context, id string) (Connection, string, error) {
	c, err := s.store.APIConnection(ctx, id)
	if err != nil {
		return Connection{}, "", err
	}
	if len(c.TokenCiphertext) == 0 {
		return c, "", ErrDisconnected
	}
	token, err := s.cipher.Open(c.TokenCiphertext, aad(id))
	if err != nil {
		return c, "", errUnreadableToken
	}
	return c, string(token), nil
}

// ConfirmRevision checks that the credential is still present at the revision
// loaded for dispatch.
func (s *Service) ConfirmRevision(ctx context.Context, id string, revision int64) error {
	latest, err := s.store.APIConnection(ctx, id)
	if err != nil {
		return err
	}
	if len(latest.TokenCiphertext) == 0 {
		return ErrDisconnected
	}
	if latest.Revision != revision {
		return ErrConflict
	}
	return nil
}

// Describe filters deleted IDs without treating stale profile assignments as errors.
func (s *Service) Describe(ctx context.Context, ids []string) ([]Connection, error) {
	if len(ids) > MaxConnections {
		return nil, ErrInvalid
	}
	result := []Connection{}
	seen := map[string]bool{}
	for _, id := range ids {
		if !ValidID(id) || seen[id] {
			continue
		}
		seen[id] = true
		c, err := s.store.APIConnection(ctx, id)
		if err == ErrNotFound {
			continue
		}
		if err != nil {
			return nil, err
		}
		result = append(result, s.public(c))
	}
	return result, nil
}

func ValidateAssignments(ids []string) error {
	if len(ids) > MaxConnections {
		return ErrInvalid
	}
	seen := map[string]bool{}
	for _, id := range ids {
		if !ValidID(id) || seen[id] {
			return ErrInvalid
		}
		seen[id] = true
	}
	return nil
}

func (s *Service) RecordAssignment(profileID string, revision int64) {
	s.logger.Info("API connections assigned", "event", "api_connections_assigned", "profile_id", profileID, "api_connections_revision", revision)
}
