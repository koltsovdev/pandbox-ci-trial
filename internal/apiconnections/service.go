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
}

func NewService(store Repository, cipher *cryptoutil.AEAD, logger *slog.Logger) *Service {
	return &Service{store: store, cipher: cipher, logger: logger, problems: make(map[string]connectionProblem)}
}

// Sandboxes observe connection changes through their Ready context refresh.
func (s *Service) changed(event string, c Connection) {
	s.logger.Info("API connection changed", "event", event, "api_connection_id", c.ID, "api_connection_revision", c.Revision)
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
func (s *Service) Save(ctx context.Context, id string, input Input) (Connection, error) {
	if err := input.Validate(); err != nil {
		return Connection{}, err
	}
	now := time.Now().UTC()
	var c Connection
	if id == "" {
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
	if err != nil {
		return Connection{}, err
	}
	s.changed(event, c)
	return s.public(c), nil
}

func (s *Service) Disconnect(ctx context.Context, id string, revision int64) (Connection, error) {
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
	if err := s.store.UpdateAPIConnectionCAS(ctx, c, revision); err != nil {
		return Connection{}, err
	}
	s.changed("api_connection_disconnected", c)
	return s.public(c), nil
}

func (s *Service) Delete(ctx context.Context, id string, revision int64) error {
	if !ValidID(id) || revision < 1 {
		return ErrInvalid
	}
	if err := s.store.DeleteAPIConnectionCAS(ctx, id, revision); err != nil {
		return err
	}
	s.noteProblem(Connection{ID: id, Revision: revision}, "")
	s.changed("api_connection_deleted", Connection{ID: id, Revision: revision})
	return nil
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
